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
// already: that one can have repeated it or gone on from it.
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
	// Another copy of the same file is no later one.
	last := files[len(files)-1].Path
	later := f.order.compare(last, f.path) != 0 && (at.IsZero() || at.Before(f.order[fspath.Key(last)].at))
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
// repeats the time of a rewrite on every record.
func readWriting(ctx context.Context, path string) (w writing, err error) {
	records, err := OpenRecords(ctx, path, 0, -1)
	if errors.Is(err, fs.ErrNotExist) {
		return writing{at: namedTime(path), missing: true}, nil
	}
	if err != nil {
		return w, err
	}
	defer records.Close()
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
		if started := time.Unix(event.StartedAt, 0).UTC(); event.Type == "task_started" && event.StartedAt > 0 && started.Before(w.at) {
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
// each after the one it was forked from.
func (p *scanPass) recountAll(ctx context.Context) error {
	sessions := slices.Sorted(maps.Keys(p.recounts))
	for len(sessions) > 0 {
		next := slices.IndexFunc(sessions, func(session string) bool { return !slices.Contains(sessions, p.recounts[session]) })
		// Those forked from each other are counted as they come.
		next = max(next, 0)
		if err := p.recount(ctx, sessions[next]); err != nil {
			return err
		}
		sessions = slices.Delete(sessions, next, next+1)
	}
	return nil
}

// errUsageGone says that the files of a conversation no longer hold all that
// was counted of it.
var errUsageGone = errors.New("the conversation's files no longer hold what was counted")

// recount counts a conversation again from its files. It waits while one of
// them is missing or refused, and leaves a conversation as it is that its files
// no longer tell whole. Only an end of ctx is an error.
func (p *scanPass) recount(ctx context.Context, session string) error {
	path := session
	err := func() error {
		files, err := p.Store.SessionFileCursors(ctx, session)
		if err != nil {
			return err
		}
		names := map[string]bool{}
		for _, file := range files {
			key := fspath.Key(file.Path)
			_, found := p.found[key]
			if _, refused := p.refused[key]; refused || !found {
				return nil
			}
			names[rolloutName(file.Path)] = true
		}
		from, err := p.Store.EventPaths(ctx, session)
		if err != nil || slices.ContainsFunc(from, func(path string) bool { return !names[rolloutName(path)] }) {
			return err
		}
		if missing, err := p.order.sort(ctx, files); err != nil || missing {
			return err
		}
		err = p.Store.Ingest(ctx, func(tx *store.Store) error { return p.readAgain(ctx, tx, session, files, &path) })
		if !errors.Is(err, errUsageGone) {
			return err
		}
		for _, file := range files {
			if err := p.Store.MarkBackfilled(ctx, file.Path, store.BackfillModes, store.BackfillHistories); err != nil {
				return err
			}
		}
		return nil
	}()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		p.fail(ctx, path, err)
	}
	return nil
}

// readAgain forgets what was counted of a conversation and reads its files as
// new ones. reading is the one it is at.
func (p *scanPass) readAgain(ctx context.Context, tx *store.Store, session string, files []store.SessionFileCursor, reading *string) error {
	recorded, err := tx.SessionResponses(ctx, session)
	if err != nil {
		return err
	}
	var paths []string
	cut := map[string]bool{} // the files that began at a later window when they were counted
	for _, file := range files {
		cursor, _, err := tx.GetCursor(ctx, file.Path)
		if err != nil {
			return err
		}
		paths, cut[file.Path] = append(paths, file.Path), cursor.Rewrite.Rewritten
	}
	if err := tx.ForgetSession(ctx, session, paths); err != nil {
		return err
	}
	for _, path := range paths {
		*reading = path
		f := p.newFileScan(p.found[fspath.Key(path)])
		f.store, f.recounting = tx, true
		if f.info, err = StatRollout(path); err != nil {
			return err
		}
		if err := f.scan(ctx); err != nil {
			return err
		}
		if f.pending || f.cursor.Rewrite.Rewritten && !cut[path] {
			return errUsageGone
		}
	}
	now, err := tx.SessionResponses(ctx, session)
	if err != nil {
		return err
	}
	for _, response := range recorded {
		if _, still := slices.BinarySearch(now, response); !still {
			return errUsageGone
		}
	}
	return nil
}
