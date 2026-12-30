package usage

import (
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
// read to be counted again, when it is in several files, this one goes on from
// another one, or some of its usage matched no request record.
func (f *fileScan) backfillHistory(ctx context.Context) (done bool, err error) {
	files, err := f.store.SessionFileCursors(ctx, f.cursor.SessionID)
	if err != nil {
		return false, err
	}
	if len(files) < 2 {
		unmatched, err := f.store.Warned(ctx, unmatchedUsage, f.path)
		if err != nil {
			return false, err
		}
		if meta, found, err := f.ownSessionMeta(ctx); err != nil || !found || !unmatched && !meta.historyElsewhere() {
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
		if err := p.recount(ctx, next); err != nil {
			return err
		}
	}
}

func (p *scanPass) askedFor(sessions []string) {
	for _, session := range sessions {
		p.recounts[session] = true
	}
}

// askForks asks for the forks of a session to be counted again, and theirs,
// that counted as their own what it or one it was forked from has as well: it
// was read after them, or had not got that far. It is asked in the transaction
// that adds to the session, and the forks' files lose their marks in it, so
// that a scan cut short or a fork that has to wait forgets nothing.
func (f *fileScan) askForks(ctx context.Context, session string, seen map[string]bool) error {
	seen[session] = true
	forks, err := f.store.Forks(ctx, session)
	if err != nil {
		return err
	}
	for _, fork := range forks {
		if seen[fork] {
			continue
		}
		files, err := f.store.SessionFileCursors(ctx, fork)
		if err != nil {
			return err
		}
		if repeats, err := f.repeatsOrigin(ctx, session, fork, files); err != nil {
			return err
		} else if repeats {
			f.forks = append(f.forks, fork)
			for _, file := range files {
				if err := f.store.UnmarkBackfilled(ctx, file.Path, store.BackfillHistories); err != nil {
					return err
				}
			}
		}
		// Its own can repeat the session's whether it did or not.
		if err := f.askForks(ctx, fork, seen); err != nil {
			return err
		}
	}
	return nil
}

// repeatsOrigin reports whether a fork of session, in files, counted a first
// request that is one of session's, or of one that was forked from. So it does
// while that cannot be told, as a file is missing.
func (f *fileScan) repeatsOrigin(ctx context.Context, session, fork string, files []store.SessionFileCursor) (repeats bool, err error) {
	segment, err := f.store.LastSegment(ctx, fork)
	if err != nil {
		return false, err
	}
	unsure := false
	for _, file := range files {
		first, err := firstOwnRequest(ctx, file.Path, fork, segment)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			unsure = true
			continue
		}
		own := false
		for _, id := range first.events {
			if own, err = f.store.EventExists(ctx, id); err != nil {
				return false, err
			} else if own {
				break
			}
		}
		if !own {
			continue
		}
		known, whole, err := f.requestCounted(ctx, session, first.total, first.last)
		if err != nil || known {
			return known, err
		}
		unsure = unsure || !whole
	}
	return unsure, nil
}

// requestCounted reports whether a session, or one it was forked from, counted
// the request last that ended at total. whole is unset when files of them that
// could tell are missing.
func (f *fileScan) requestCounted(ctx context.Context, session string, total, last model.TokenUsage) (known, whole bool, err error) {
	whole = true
	err = eachOrigin(ctx, f.store, session, func(origin string) (more bool, err error) {
		if err := f.ensureSessionPoints(ctx, origin); err != nil {
			return false, err
		}
		whole = whole && len(f.pointsUnreadable[origin]) == 0
		known, err = f.store.SessionSnapshotKnown(ctx, origin, total, last)
		return !known, err
	})
	return known, whole, err
}

// toldRequest is what a token count of a file tells: the state it ends at, its
// last request, and the events that a version can have counted it as.
type toldRequest struct {
	total, last model.TokenUsage
	events      []string
}

// tell reads the token count that state was just moved to. turns are those
// that a version can have counted it in, and segment the last one of thread.
func tell(env envelope, state *store.FileCursor, thread string, turns []string, segment int64) (told toldRequest) {
	var count eventPayload
	var info tokenInfo
	if json.Unmarshal(env.Payload, &count) != nil || json.Unmarshal(count.Info, &info) != nil {
		return told
	}
	told.total, told.last = info.Total.usage(), info.Last.usage()
	states := []model.TokenUsage{told.total, state.Cumulative}
	named := []string{stableJSONLEventID(thread+"\x00branch", 0, told.total)}
	if base, request := requestOf(told.total, told.last); request {
		// It can leave out categories that the request it follows had.
		states = append(states, info.Total.withMissingSubsets(base))
		named = append(named, stableJSONLEventID(thread+"\x00gap", 0, base))
	}
	for i, usage := range states {
		if slices.Contains(states[:i], usage) {
			continue
		}
		for _, turn := range turns {
			told.events = append(told.events, scopedEventID(thread, &store.FileCursor{TurnID: turn}, usage))
		}
		for at := (store.FileCursor{}); at.Segment <= segment; at.Segment++ {
			told.events = append(told.events, scopedEventID(thread, &at, usage))
		}
	}
	told.events = append(told.events, named...)
	return told
}

// firstOwnRequest reads the first request of a fork's file that goes on from
// another one, of its parent or its own. There is none in any other file.
func firstOwnRequest(ctx context.Context, path, fork string, segment int64) (first toldRequest, err error) {
	records, err := OpenRecords(ctx, path, 0, -1)
	if err != nil {
		return first, err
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
			if env.Type != "session_meta" || json.Unmarshal(env.Payload, &meta) != nil || !meta.historyElsewhere() {
				return first, nil
			}
			opened = true
			continue
		}
		if follow(&state, env, fork) {
			first = tell(env, &state, fork, turnsNamed(state.TurnID), segment)
			if _, request := requestOf(first.total, first.last); !request {
				first.events = nil
			}
			return first, nil
		}
	}
	return first, records.Err
}

// turnsNamed leaves out the turns that are not told.
func turnsNamed(turns ...string) (named []string) {
	for _, turn := range turns {
		if turn != "" && !slices.Contains(named, turn) {
			named = append(named, turn)
		}
	}
	return named
}

// errUsageGone says that the files of a conversation no longer hold all that
// was counted of it.
var errUsageGone = errors.New("the conversation's files no longer hold what was counted")

// recount counts a conversation again from its files. It waits while one of
// them, or of those it was forked from, is missing or refused, and leaves a
// conversation as it is that its files no longer tell whole. Only an end of ctx
// is an error.
func (p *scanPass) recount(ctx context.Context, session string) error {
	path := session
	err := func() error {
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
		again := recounting{scanPass: p, session: session, files: files, results: map[string]fileScanResult{}, reading: &path}
		err = p.Store.Ingest(ctx, func(tx *store.Store) error { again.tx = tx; return again.read(ctx) })
		if errors.Is(err, errUsageGone) {
			return p.Store.Ingest(ctx, func(tx *store.Store) error { return p.keepCounted(ctx, tx, files, &path) })
		}
		if err == nil {
			maps.Copy(p.results, again.results)
			p.askedFor(again.forks)
		}
		return err
	}()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		p.fail(ctx, path, err)
	}
	return nil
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

// recounting is a conversation that is counted again within one transaction.
type recounting struct {
	*scanPass
	tx      *store.Store
	session string
	files   []store.SessionFileCursor // in the order they were written
	results map[string]fileScanResult
	reading *string // the file it is at
	// from is where what a file tells of the conversation begins, and segment
	// the last one it was counted in.
	from    map[string]int64
	segment int64
	last    *fileScan
	forks   []string
}

// read forgets what was counted of the conversation and reads its files as new
// ones. It fails when something that was counted is no longer there: a sum that
// falls does not tell, as what was counted twice goes rightly.
func (r *recounting) read(ctx context.Context) error {
	had, err := r.tx.SessionEvidence(ctx, r.session)
	if err != nil {
		return err
	}
	before, err := r.tx.SessionUsage(ctx, r.session)
	if err != nil {
		return err
	}
	events, err := r.tx.EventCount(ctx, r.session)
	if err != nil {
		return err
	}
	if r.segment, err = r.tx.LastSegment(ctx, r.session); err != nil {
		return err
	}
	var paths []string
	was, reanchored := map[string]store.RolloutRewrite{}, false
	for _, file := range r.files {
		cursor, _, err := r.tx.GetCursor(ctx, file.Path)
		if err != nil {
			return err
		}
		paths, was[file.Path] = append(paths, file.Path), cursor.Rewrite
		reanchored = reanchored || cursor.Rewrite.Reanchored
	}
	if err := r.tx.ForgetSession(ctx, r.session, paths); err != nil {
		return err
	}
	r.from = map[string]int64{}
	inserted := -events
	for _, file := range r.files {
		*r.reading = file.Path
		key := fspath.Key(file.Path)
		f := r.newFileScan(r.found[key])
		f.store, f.recounting, r.last = r.tx, true, f
		if f.info, err = StatRollout(file.Path); err != nil {
			return err
		}
		if err := f.scan(ctx); err != nil {
			return err
		}
		if now := f.cursor.Rewrite; f.pending || now.Rewritten && !was[file.Path].Rewritten || was[file.Path].Window > 0 && now.Window > was[file.Path].Window {
			return errUsageGone
		}
		// The file told only what follows where its own records were taken to
		// begin, by an earlier version or now.
		if file.ReplayOffset > 0 && f.cursor.ReplayOffset > 0 {
			r.from[file.Path] = min(file.ReplayOffset, f.cursor.ReplayOffset)
		}
		inserted += r.scanPass.results[key].EventsInserted
		f.result.Records, f.result.EventsInserted = r.scanPass.results[key].Records, 0
		r.results[key] = f.result
	}
	if r.last == nil {
		return nil
	}
	now, err := r.tx.EventCount(ctx, r.session)
	if err != nil {
		return err
	}
	// What the scan added is what the conversation has more than before it.
	// Counting again can leave fewer.
	key := fspath.Key(paths[0])
	first := r.results[key]
	first.EventsInserted = max(0, inserted+now)
	r.results[key] = first
	after, err := r.tx.SessionUsage(ctx, r.session)
	if err != nil {
		return err
	}
	lost := int64(0)
	if reanchored {
		// Not all that was cut away need have left a trace.
		lost = before.Total - after.Total
	}
	if err := r.stillTold(ctx, had, lost); err != nil {
		return err
	}
	err = r.last.askForks(ctx, r.session, map[string]bool{})
	r.forks = r.last.forks
	return err
}

// stillTold fails with errUsageGone unless all that the ledger had of the
// conversation is in it still or, but for its request records, at least in the
// files: one that only repeats another has no request of its own. No more than
// what one it was forked from has may be lost.
func (r *recounting) stillTold(ctx context.Context, had map[string]int64, lost int64) error {
	now, err := r.tx.SessionEvidence(ctx, r.session)
	if err != nil {
		return err
	}
	maps.DeleteFunc(had, func(evidence string, _ int64) bool { _, still := now[evidence]; return still })
	origin, err := r.tx.ForkedFrom(ctx, r.session)
	if err != nil {
		return err
	}
	for _, file := range r.files {
		if len(had) == 0 {
			break
		}
		err := eachEvidence(ctx, file.Path, r.session, r.from[file.Path], r.segment, func(turns []string, told toldRequest) error {
			for _, turn := range turns {
				delete(had, store.TurnEvidence(turn))
			}
			delete(had, store.RequestEvidence(told.total, told.last))
			for _, id := range told.events {
				tokens, gone := had[store.EventEvidence(id)]
				if !gone {
					continue
				}
				delete(had, store.EventEvidence(id))
				if lost > 0 && origin != "" {
					known, _, err := r.last.requestCounted(ctx, origin, told.total, told.last)
					if err != nil {
						return err
					}
					if known {
						lost -= tokens
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if len(had) > 0 || lost > 0 {
		return errUsageGone
	}
	return nil
}

// eachEvidence visits what the records of a file from an offset on tell of a
// session: the turns they name, and a token count.
func eachEvidence(ctx context.Context, path, session string, from, segment int64, visit func(turns []string, told toldRequest) error) error {
	records, err := OpenRecords(ctx, path, from, -1)
	if err != nil {
		return err
	}
	defer records.Close()
	var state store.FileCursor
	var turns []string // the last ones named, which versions took for the file's
	for records.Next() {
		env, ok := records.envelope()
		if !ok {
			continue
		}
		var named struct {
			TurnID string `json:"turn_id"`
		}
		_ = json.Unmarshal(env.Payload, &named)
		if request := env.request(); request != nil {
			named.TurnID = request.TurnID
		}
		if named.TurnID != "" {
			turns = turnsNamed(append([]string{named.TurnID}, turns...)...)
			turns = turns[:min(len(turns), 3)]
		}
		var told toldRequest
		if follow(&state, env, session) {
			told = tell(env, &state, session, turnsNamed(append(turns, state.TurnID)...), segment)
		}
		if err := visit(turns, told); err != nil {
			return err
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
