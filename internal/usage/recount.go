package usage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// A conversation in several files is counted right when they are read in the
// order they were written. When that was not so, because an earlier one turned
// up late or an earlier version went by other rules, the whole conversation is
// counted again from its files at the end of the scan.
//
// Until that is done the file that asked for it has no mark of the backfill
// that did, so it asks again in the next scan when this one is cut short or a
// file of the conversation is missing for now.

// backfillHistory asks for the conversation of a file that an earlier version
// read to be counted again, when it is in several files or this one goes on from
// another one.
func (f *fileScan) backfillHistory(ctx context.Context) (done bool, err error) {
	files, err := f.store.SessionFileCursors(ctx, f.cursor.SessionID)
	if err != nil {
		return false, err
	}
	if len(files) < 2 {
		if meta, found, err := f.ownSessionMeta(ctx); err != nil || !found || !meta.historyElsewhere() {
			return found, err
		}
	}
	f.recount = true
	return false, nil
}

// checkPlace asks for the conversation to be counted again when what this file
// adds, written at a time or all of it, comes before a file of it that was read
// already, or can: that one can have repeated it or gone on from it.
func (f *fileScan) checkPlace(ctx context.Context, at time.Time) error {
	if f.placed || f.recounting || f.cursor.SessionID == "" {
		return nil
	}
	f.placed = true
	files, err := f.store.SessionFileCursors(ctx, f.cursor.SessionID)
	if err != nil {
		return err
	}
	files = slices.DeleteFunc(files, func(file store.SessionFileCursor) bool { return fspath.Same(file.Path, f.path) })
	if len(files) == 0 {
		return nil
	}
	files = append(files, store.SessionFileCursor{Path: f.path})
	missing, err := f.order.sort(ctx, files)
	if err != nil {
		return err
	}
	// Another copy of the same file is no later one. The times do not compare
	// when the file a conversation starts with has a later one than another.
	last := files[len(files)-1].Path
	own, end := f.order[fspath.Key(f.path)].at, f.order[fspath.Key(last)].at
	later := f.order.compare(last, f.path) != 0 && (at.IsZero() || !at.After(end) || own.After(end))
	f.recount = f.recount || missing || later
	return nil
}

// fileBefore returns the turn and the thread's service tier where the session's
// file written just before this one left off.
func (f *fileScan) fileBefore(ctx context.Context) (turn, tier string, err error) {
	files, err := f.store.SessionFileCursors(ctx, f.cursor.SessionID)
	if err != nil || len(files) < 2 {
		return "", "", err
	}
	if _, err := f.order.sort(ctx, files); err != nil {
		return "", "", err
	}
	at := slices.IndexFunc(files, func(file store.SessionFileCursor) bool { return fspath.Same(file.Path, f.path) })
	if at < 1 {
		return "", "", nil
	}
	before, _, err := f.store.GetCursor(ctx, files[at-1].Path)
	return before.TurnID, before.ServiceTier, err
}

// rolloutOrder tells the files of a conversation in the order they were
// written, as far as one scan has looked at them.
type rolloutOrder map[string]writing

// writing is when a rollout was written, and whether it goes on from another
// one of its conversation.
type writing struct {
	at      time.Time
	resumes bool
	missing bool
}

// sort puts the files of a conversation in the order they were written. The
// one that a conversation starts with comes before those that go on from it,
// whatever their times say. It reports whether one of them is missing.
func (o rolloutOrder) sort(ctx context.Context, files []store.SessionFileCursor) (missing bool, err error) {
	for _, file := range files {
		key := fspath.Key(file.Path)
		if _, known := o[key]; !known {
			w, err := readWriting(ctx, file.Path)
			if err != nil {
				return false, err
			}
			o[key] = w
		}
		missing = missing || o[key].missing
	}
	slices.SortStableFunc(files, func(a, b store.SessionFileCursor) int { return o.compare(a.Path, b.Path) })
	first := slices.IndexFunc(files, func(file store.SessionFileCursor) bool { return !o[fspath.Key(file.Path)].resumes })
	if first > 0 {
		root := files[first]
		copy(files[1:first+1], files[:first])
		files[0] = root
	}
	return missing, nil
}

func (o rolloutOrder) compare(a, b string) int {
	if c := o[fspath.Key(a)].at.Compare(o[fspath.Key(b)].at); c != 0 {
		return c
	}
	return strings.Compare(rolloutName(a), rolloutName(b))
}

// readWriting reads when a rollout was written from its session_meta. One that
// does not tell there was not written after its first turn started: Codex
// repeats the time of a rewrite on every record. The name tells when nothing
// else does.
func readWriting(ctx context.Context, path string) (w writing, err error) {
	records, err := OpenRecords(ctx, path, 0, -1)
	if errors.Is(err, fs.ErrNotExist) {
		return writing{at: namedTime(path), missing: true}, nil
	}
	if err != nil {
		return w, err
	}
	defer records.Close()
	defer func() {
		if w.at.IsZero() {
			w.at = namedTime(path)
		}
	}()
	for found := false; records.Next(); {
		env, ok := records.envelope()
		if !ok {
			continue
		}
		if env.Type == "session_meta" && !found {
			var meta sessionMetaPayload
			if json.Unmarshal(env.Payload, &meta) != nil {
				break
			}
			w.resumes = meta.historyElsewhere() && meta.ForkedFromID == ""
			if at, err := parseTimestamp(meta.Timestamp); err == nil {
				w.at = at
				return w, nil
			}
			found = true
			w.at, _ = parseTimestamp(env.Timestamp)
			if meta.ForkedFromID != "" {
				return w, nil // Its first turn can be a copy of its parent's.
			}
		}
		var event eventPayload
		if env.Type != "event_msg" || json.Unmarshal(env.Payload, &event) != nil {
			continue
		}
		if rewriteTurn(event.TurnID) {
			continue
		}
		if started := time.Unix(event.StartedAt, 0).UTC(); event.Type == "task_started" && event.StartedAt > 0 && (w.at.IsZero() || started.Before(w.at)) {
			w.at = started
		}
		if event.Type == "task_started" || event.Type == "token_count" {
			break
		}
	}
	return w, records.Err
}

// namedTime is the time in a rollout's name, which Codex writes in local time.
func namedTime(path string) time.Time {
	const layout = "rollout-2006-01-02t15-04-05"
	name := rolloutName(path)
	at, _ := time.ParseInLocation(layout, name[:min(len(name), len(layout))], time.Local)
	return at
}

// recountAll counts the conversations again that files asked for in this scan,
// each after those it was forked from, and then its forks when they have what
// it was found to have only now.
func (p *scanPass) recountAll(ctx context.Context) error {
	for session, grown := range p.grown {
		if !grown {
			continue
		}
		if err := p.askForks(ctx, session, map[string]bool{}); err != nil {
			return err
		}
	}
	counted := map[string]bool{}
	for {
		var waiting []string
		for _, session := range slices.Sorted(maps.Keys(p.recounts)) {
			if p.recounts[session] && !counted[session] {
				waiting = append(waiting, session)
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		next := waiting[0] // Those forked from each other are counted as they come.
		for _, session := range waiting {
			first := true
			err := eachOrigin(ctx, p.Store, session, func(origin string) (more bool, err error) {
				first = origin == session || !slices.Contains(waiting, origin)
				return first, nil
			})
			if err != nil {
				return err
			}
			if first {
				next = session
				break
			}
		}
		counted[next] = true
		if done, err := p.recount(ctx, next); err != nil {
			return err
		} else if done {
			if err := p.askForks(ctx, next, map[string]bool{}); err != nil {
				return err
			}
		}
	}
}

// askForks asks for the forks of a session to be counted again, and theirs,
// that counted as their own what it or one it was forked from has as well: it
// was read after them, or had not got that far.
func (p *scanPass) askForks(ctx context.Context, session string, seen map[string]bool) error {
	seen[session] = true
	forks, err := p.Store.Forks(ctx, session)
	if err != nil {
		return err
	}
	for _, fork := range forks {
		if seen[fork] || p.recounts[fork] {
			continue // It asks its own once it was counted.
		}
		if repeats, err := p.repeatsOrigin(ctx, session, fork); err != nil {
			return err
		} else if repeats {
			p.recounts[fork] = true
		} else if err := p.askForks(ctx, fork, seen); err != nil {
			return err
		}
	}
	return nil
}

// repeatsOrigin reports whether a fork of session counted a first request that
// is one of session's, or of one that was forked from.
func (p *scanPass) repeatsOrigin(ctx context.Context, session, fork string) (bool, error) {
	files, err := p.Store.SessionFileCursors(ctx, fork)
	if err != nil {
		return false, err
	}
	for _, file := range files {
		if _, found := p.found[fspath.Key(file.Path)]; !found {
			continue
		}
		event, total, last, err := firstOwnRequest(ctx, file.Path, fork)
		if errors.Is(err, fs.ErrNotExist) || err == nil && event == "" {
			continue
		}
		if err != nil {
			return false, ctx.Err() // Reading the file on tells what is wrong.
		}
		if counted, err := p.Store.EventExists(ctx, event); err != nil || !counted {
			return false, err
		}
		repeats := false
		err = eachOrigin(ctx, p.Store, session, func(origin string) (more bool, err error) {
			repeats, err = p.Store.SessionSnapshotKnown(ctx, origin, total, last)
			return !repeats, err
		})
		return repeats, err
	}
	return false, nil
}

// firstOwnRequest reads the first request of a fork whose file goes on from another
// session's, and the event it is counted as when it is the fork's own. event is
// "" for any other file, and while there is no such request.
func firstOwnRequest(ctx context.Context, path, fork string) (event string, total, last model.TokenUsage, err error) {
	records, err := OpenRecords(ctx, path, 0, -1)
	if err != nil {
		return "", total, last, err
	}
	defer records.Close()
	var state store.FileCursor
	for opened := false; records.Next(); {
		env, ok := records.envelope()
		if !ok {
			continue
		}
		if !opened {
			var meta sessionMetaPayload
			if env.Type != "session_meta" || json.Unmarshal(env.Payload, &meta) != nil || !meta.historyElsewhere() || meta.ForkedFromID == "" {
				return "", total, last, nil
			}
			opened = true
			continue
		}
		if !follow(&state, env, fork) {
			continue
		}
		var count eventPayload
		var info tokenInfo
		if err := json.Unmarshal(env.Payload, &count); err != nil {
			return "", total, last, err
		}
		if err := json.Unmarshal(count.Info, &info); err != nil {
			return "", total, last, err
		}
		total, last = info.Total.usage(), info.Last.usage()
		if base, request := requestOf(total, last); request {
			event = scopedEventID(fork, &state, info.Total.withMissingSubsets(base))
		}
		return event, total, last, nil
	}
	return "", total, last, records.Err
}

// errUsageGone says that the files of a conversation no longer hold all that
// was counted of it.
var errUsageGone = errors.New("the conversation's files no longer hold what was counted")

// recount counts a conversation again from its files and reports whether it did.
// It waits while one of them, or of those it was forked from, is missing or
// refused, and leaves a conversation as it is that its files no longer tell
// whole. Only an end of ctx is an error.
func (p *scanPass) recount(ctx context.Context, session string) (done bool, err error) {
	path := session
	err = func() error {
		files, err := p.Store.SessionFileCursors(ctx, session)
		if err != nil || !p.readable(files) {
			return err
		}
		names := map[string]bool{"": true} // An event can lack its path.
		for _, file := range files {
			names[rolloutName(file.Path)] = true
		}
		from, err := p.Store.EventPaths(ctx, session)
		if err != nil || slices.ContainsFunc(from, func(path string) bool { return !names[rolloutName(path)] }) {
			return err
		}
		if missing, err := p.order.sort(ctx, files); err != nil || missing {
			return err
		}
		if told, err := p.originsTold(ctx, session); err != nil || !told {
			return err
		}
		results := map[string]fileScanResult{}
		err = p.Store.Ingest(ctx, func(tx *store.Store) error { return p.readAgain(ctx, tx, session, files, results, &path) })
		if errors.Is(err, errUsageGone) {
			return p.Store.Ingest(ctx, func(tx *store.Store) error { return p.keepCounted(ctx, tx, files, &path) })
		}
		if done = err == nil; done {
			maps.Copy(p.results, results)
		}
		return err
	}()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		p.fail(ctx, path, err)
	}
	return done, nil
}

// readable reports whether all of files are there and none is refused.
func (p *scanPass) readable(files []store.SessionFileCursor) bool {
	return !slices.ContainsFunc(files, func(file store.SessionFileCursor) bool {
		key := fspath.Key(file.Path)
		_, found := p.found[key]
		_, refused := p.refused[key]
		return !found || refused
	})
}

// originsTold reports whether it can be told what the sessions that one was
// forked from have counted.
func (p *scanPass) originsTold(ctx context.Context, session string) (told bool, err error) {
	told = true
	err = eachOrigin(ctx, p.Store, session, func(origin string) (more bool, err error) {
		if origin == session {
			return true, nil
		}
		if told, err = p.Store.SessionPointsBackfilled(ctx, origin); err != nil || told {
			return told, err
		}
		files, err := p.Store.SessionFileCursors(ctx, origin)
		told = p.readable(files)
		return told, err
	})
	return told, err
}

// readAgain forgets what was counted of a conversation and reads its files as
// new ones. reading is the one it is at. It fails when something that was
// counted is no longer there: a sum that falls does not tell, as what was
// counted twice goes rightly.
func (p *scanPass) readAgain(ctx context.Context, tx *store.Store, session string, files []store.SessionFileCursor, results map[string]fileScanResult, reading *string) error {
	had, err := tx.SessionEvidence(ctx, session)
	if err != nil {
		return err
	}
	before, err := tx.SessionUsage(ctx, session)
	if err != nil {
		return err
	}
	events, err := tx.EventCount(ctx, session)
	if err != nil {
		return err
	}
	var paths []string
	was, reanchored := map[string]store.RolloutRewrite{}, false
	for _, file := range files {
		cursor, _, err := tx.GetCursor(ctx, file.Path)
		if err != nil {
			return err
		}
		paths, was[file.Path] = append(paths, file.Path), cursor.Rewrite
		reanchored = reanchored || cursor.Rewrite.Reanchored
	}
	if err := tx.ForgetSession(ctx, session, paths); err != nil {
		return err
	}
	for _, path := range paths {
		*reading = path
		key := fspath.Key(path)
		f := p.newFileScan(p.found[key])
		f.store, f.recounting = tx, true
		if f.info, err = StatRollout(path); err != nil {
			return err
		}
		if err := f.scan(ctx); err != nil {
			return err
		}
		if now := f.cursor.Rewrite; f.pending || now.Rewritten && !was[path].Rewritten || was[path].Window > 0 && now.Window > was[path].Window {
			return errUsageGone
		}
		// The scan added what it read first, and the events there are more.
		f.result.Records, f.result.EventsInserted = p.results[key].Records, p.results[key].EventsInserted
		results[key] = f.result
	}
	now, err := tx.EventCount(ctx, session)
	if err != nil {
		return err
	}
	if len(paths) > 0 {
		key := fspath.Key(paths[0])
		first := results[key]
		first.EventsInserted += now - events
		results[key] = first
	}
	if reanchored {
		// Not all that was cut away need have left a trace.
		if after, err := tx.SessionUsage(ctx, session); err != nil || after.Total < before.Total {
			return cmp.Or(err, errUsageGone)
		}
	}
	return p.stillTold(ctx, tx, session, paths, had)
}

// stillTold fails with errUsageGone unless all that the ledger had of a session
// is in it still or, but for its request records, at least in the files: one
// that only repeats another has no request of its own.
func (p *scanPass) stillTold(ctx context.Context, tx *store.Store, session string, paths, had []string) error {
	now, err := tx.SessionEvidence(ctx, session)
	if err != nil {
		return err
	}
	gone := map[string]bool{}
	for _, evidence := range had {
		gone[evidence] = true
	}
	for _, evidence := range now {
		delete(gone, evidence)
	}
	for _, path := range paths {
		if len(gone) == 0 {
			return nil
		}
		if err := eachEvidence(ctx, path, func(evidence string) { delete(gone, evidence) }); err != nil {
			return err
		}
	}
	if len(gone) > 0 {
		return errUsageGone
	}
	return nil
}

// eachEvidence visits the turns and token counts that a file tells of.
func eachEvidence(ctx context.Context, path string, visit func(evidence string)) error {
	records, err := OpenRecords(ctx, path, 0, -1)
	if err != nil {
		return err
	}
	defer records.Close()
	for records.Next() {
		env, ok := records.envelope()
		if !ok {
			continue
		}
		if request := env.request(); request != nil {
			visit(store.TurnEvidence(request.TurnID))
		}
		var payload eventPayload
		if json.Unmarshal(env.Payload, &payload) != nil {
			continue
		}
		visit(store.TurnEvidence(payload.TurnID))
		var info tokenInfo
		if payload.Type == "token_count" && json.Unmarshal(payload.Info, &info) == nil {
			visit(store.RequestEvidence(info.Total.usage(), info.Last.usage()))
		}
	}
	return records.Err
}

// keepCounted leaves a conversation as it was counted, and marks its files done
// with. Those read by other rules for where a fork begins are read again for
// their modes only.
func (p *scanPass) keepCounted(ctx context.Context, tx *store.Store, files []store.SessionFileCursor, reading *string) error {
	for _, file := range files {
		*reading = file.Path
		f := p.newFileScan(p.found[fspath.Key(file.Path)])
		f.store, f.keeps = tx, true
		var err error
		if f.cursor, _, err = tx.GetCursor(ctx, file.Path); err != nil {
			return err
		}
		if read, err := f.backfillModes(ctx); err != nil {
			return err
		} else if read {
			if err := tx.PutCursor(ctx, f.cursor); err != nil {
				return err
			}
		}
		if err := tx.MarkBackfilled(ctx, file.Path, store.BackfillHistories); err != nil {
			return err
		}
	}
	return nil
}
