package usage

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// A fork's counter goes on from that of the session it was forked from, whose
// own can go on from another one. What those counted is not the fork's.

// eachOrigin visits a session, the one it was forked from and so on.
func eachOrigin(ctx context.Context, st *store.Store, session string, visit func(origin string) (more bool, err error)) error {
	for seen := map[string]bool{}; session != "" && !seen[session]; {
		seen[session] = true
		more, err := visit(session)
		if err != nil || !more {
			return err
		}
		if session, err = st.ForkedFrom(ctx, session); err != nil {
			return err
		}
	}
	return nil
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

// stateCounted reports whether a session, or one it was forked from, counted its
// usage up to state, and whether any state is known of them.
func (f *fileScan) stateCounted(ctx context.Context, session string, state model.TokenUsage) (counted, any bool, err error) {
	err = eachOrigin(ctx, f.store, session, func(origin string) (more bool, err error) {
		if err := f.ensureSessionPoints(ctx, origin); err != nil {
			return false, err
		}
		if counted, err = f.store.SessionStateKnown(ctx, origin, state); err != nil || counted {
			any = any || counted
			return false, err
		}
		has, err := f.store.HasSessionPoints(ctx, origin)
		any = any || has
		return err == nil, err
	})
	return counted, any, err
}

// counterAt is where the counter of a session was at a time: at its own last
// token count before then or, when it had none yet, where it began. It is zero
// when nothing tells.
func (f *fileScan) counterAt(ctx context.Context, session string, at time.Time) (state model.TokenUsage, err error) {
	err = eachOrigin(ctx, f.store, session, func(origin string) (more bool, err error) {
		told := false
		if state, told, err = f.countedAt(ctx, origin, at); err != nil || told {
			return false, err
		}
		began := uuidV7Time(origin)
		if began.Before(at) {
			at = began
		}
		return !began.IsZero(), nil
	})
	return state, err
}

// countedAt is the state of a session's own last token count before a time. Its
// files tell that to the fraction of a second; the ledger does to the second,
// also for what is no longer in them.
func (f *fileScan) countedAt(ctx context.Context, session string, at time.Time) (state model.TokenUsage, told bool, err error) {
	files, err := f.store.SessionFileCursors(ctx, session)
	if err != nil {
		return state, false, err
	}
	whole, latest := true, time.Time{}
	for _, file := range files {
		cursor, _, err := f.store.GetCursor(ctx, file.Path)
		if err != nil {
			return state, false, err
		}
		if cursor.Rewrite.Flat {
			whole = false // Its records no longer tell their own times.
			continue
		}
		last, when, err := lastCountBefore(ctx, file, session, at)
		if errors.Is(err, fs.ErrNotExist) {
			whole = false
		} else if err != nil {
			return state, false, err
		}
		if when.After(latest) {
			state, latest, told = last, when, true
		}
	}
	if whole && told {
		return state, true, nil
	}
	if err := f.ensureSessionPoints(ctx, session); err != nil {
		return state, false, err
	}
	const enough = 64 // Only requests alike have to be told apart by those before.
	events, err := f.store.EventsBefore(ctx, session, at, enough)
	if err != nil || len(events) == 0 {
		return state, told, err
	}
	requests, err := f.store.CountedRequests(ctx, session)
	if err != nil {
		return state, told, err
	}
	if after, ok := stateAfter(session, events, requests); ok {
		return after, true, nil
	}
	return state, told, nil
}

// lastCountBefore reads the last token count that a file told before a time, of
// what was counted of it.
func lastCountBefore(ctx context.Context, file store.SessionFileCursor, session string, at time.Time) (last model.TokenUsage, when time.Time, err error) {
	records, err := OpenRecords(ctx, file.Path, max(file.ReplayOffset, 0), file.Offset)
	if err != nil {
		return last, when, err
	}
	defer records.Close()
	var state store.FileCursor
	for records.Next() {
		env, ok := records.envelope()
		if !ok || !follow(&state, env, session) {
			continue
		}
		written, err := parseTimestamp(env.Timestamp)
		if err != nil {
			continue
		}
		if !written.Before(at) {
			break
		}
		last, when = state.Cumulative, written
	}
	return last, when, records.Err
}

// stateAfter is the state of a session's counter after the first of events, its
// last ones, the latest first: that of the only request counted which is this
// event's or, of several alike, which goes on from the state before it.
func stateAfter(session string, events []store.CountedEvent, requests []store.CountedRequest) (state model.TokenUsage, ok bool) {
	if len(events) == 0 {
		return state, false
	}
	event := events[0]
	cursor := store.FileCursor{TurnID: event.Turn, Segment: event.Segment}
	var alike []model.TokenUsage
	for _, request := range requests {
		if event.ID == scopedEventID(session, &cursor, request.State) || event.ID == branchEventID(session, request.State) {
			return request.State, true
		}
		if request.Last.Equal(event.Usage) && !slices.Contains(alike, request.State) {
			alike = append(alike, request.State)
		}
	}
	if len(alike) == 1 {
		return alike[0], true
	}
	before, ok := stateAfter(session, events[1:], requests)
	if len(alike) == 0 {
		return before, ok // The counter leaves out a compaction.
	}
	for _, state := range alike {
		if ok && state.Sub(event.Usage).Equal(before) {
			return state, true
		}
	}
	return model.TokenUsage{}, false
}
