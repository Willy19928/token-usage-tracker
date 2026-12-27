package usage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// One conversation can be spread over several rollout files that share its
// session id: Codex writes a new file when a conversation is resumed, when an
// action is undone and when a checkpoint is restored. The first snapshot of
// such a file is either the restored state again (already counted) or a new
// request sent from an earlier state (new usage on a branch). A single
// session-wide high-water mark cannot tell these apart, so the ledger keeps
// the cumulative states it has counted (store.RecordSessionPoint) and checks
// each snapshot against them. Counters that restart every turn identify their
// requests by turn instead and are left to that logic.

func sessionScoped(cursor *store.FileCursor) bool {
	return cursor.SessionID != "" && cursor.Accounting.Scope != "turn"
}

// reconcileSessionSnapshot handles a snapshot whose file does not simply
// continue from its own previous snapshot, and any snapshot that another file
// already counted. It reports whether it handled the snapshot; otherwise the
// ordinary cumulative logic runs.
func (f *fileScan) reconcileSessionSnapshot(ctx context.Context, snap tokenSnapshot) (bool, error) {
	cursor := &f.cursor
	if !sessionScoped(cursor) || !snap.request {
		return false, nil
	}
	if err := f.ensureSessionPoints(ctx, cursor.SessionID); err != nil {
		return false, err
	}
	detached := cursor.InheritedBaseline || snap.previous.IsZero() || !snap.state.MonotonicFrom(snap.previous)
	known, err := f.store.SessionSnapshotKnown(ctx, cursor.SessionID, snap.total, snap.last)
	if err != nil || !known && !detached {
		return false, err
	}
	// The same request may be counted from another file already. Only usage
	// between this file's own previous snapshot and that request can then
	// still be new.
	gap := !detached && !snap.previous.Equal(snap.base) && snap.base.MonotonicFrom(snap.previous)
	if known && !gap {
		f.result.Duplicates++
		return true, f.followSnapshot(ctx, snap.state)
	}
	baseKnown, err := f.store.SessionStateKnown(ctx, cursor.SessionID, snap.base)
	if err != nil {
		return false, err
	}
	switch {
	case known && baseKnown:
		f.result.Duplicates++
	case known:
		id := stableJSONLEventID(cursor.SessionID+"\x00gap", 0, snap.base)
		if _, err := f.insertCount(ctx, snap, id, snap.base.Sub(snap.previous), model.ConfidenceExact); err != nil {
			return false, err
		}
		if err := f.store.RecordSessionPoint(ctx, cursor.SessionID, snap.base, model.TokenUsage{}); err != nil {
			return false, err
		}
	case baseKnown:
		// A new request sent from a state already counted: an undone action
		// re-sent, or a conversation continued from a restored checkpoint.
		id := stableJSONLEventID(cursor.SessionID+"\x00branch", 0, snap.total)
		if _, err := f.insertCount(ctx, snap, id, snap.last, model.ConfidenceExact); err != nil {
			return false, err
		}
		if err := f.store.RecordSessionPoint(ctx, cursor.SessionID, snap.total, snap.last); err != nil {
			return false, err
		}
	default:
		return false, nil
	}
	return true, f.followSnapshot(ctx, snap.state)
}

// followSnapshot makes this file continue from its own latest snapshot. The
// session-wide high-water mark only rises.
func (f *fileScan) followSnapshot(ctx context.Context, state model.TokenUsage) error {
	cursor := &f.cursor
	cursor.Cumulative = state
	cursor.InheritedBaseline = false
	progress, segment, ok, err := f.store.GetSessionProgress(ctx, cursor.SessionID)
	if err != nil {
		return err
	}
	if ok && progress.Total >= state.Total {
		if segment > cursor.Segment {
			// The event just counted stays in the earlier segment.
			cursor.Segment = segment
			cursor.LastEventID = ""
		}
		return nil
	}
	return f.saveProgress(ctx)
}

// recordCounted remembers a snapshot that the ordinary logic counted or found
// already counted, with the state it was counted from. A thread forked from the
// session can repeat it, whatever its counter covers.
func (f *fileScan) recordCounted(ctx context.Context, snap tokenSnapshot) error {
	last := snap.last
	if !snap.request {
		last = model.TokenUsage{}
	}
	return cmp.Or(f.store.RecordSessionPoint(ctx, f.cursor.SessionID, snap.total, last),
		f.store.RecordSessionPoint(ctx, f.cursor.SessionID, snap.previous, model.TokenUsage{}))
}

// ensureSessionPoints records, once per session, the snapshots of the
// session's files that were read before session points existed.
func (f *fileScan) ensureSessionPoints(ctx context.Context, session string) error {
	if f.pointsReady[session] {
		return nil
	}
	done, err := f.store.SessionPointsBackfilled(ctx, session)
	if err != nil {
		return err
	}
	if !done && !f.pointsUnreadable[session] {
		files, err := f.store.SessionFileCursors(ctx, session)
		if err != nil {
			return err
		}
		complete, err := f.backfillSessionPoints(ctx, session, files)
		switch {
		case err != nil:
			return err
		case !complete:
			f.pointsUnreadable[session] = true
		case len(files) > 0 || session == f.cursor.SessionID:
			// Of another session nothing was read yet; its files can still come.
			if err := f.store.MarkSessionPointsBackfilled(ctx, session); err != nil {
				return err
			}
		}
	}
	f.pointsReady[session] = true
	return nil
}

// backfillSessionPoints records the snapshots of the session's files read before
// as far as they were counted. It is incomplete when a file is found nowhere: that leaves
// the session open for when it turns up.
func (f *fileScan) backfillSessionPoints(ctx context.Context, session string, files []store.SessionFileCursor) (complete bool, err error) {
	record := func(state, last model.TokenUsage) error { return f.store.RecordSessionPoint(ctx, session, state, last) }
	complete = true
	for _, file := range files {
		from := max(file.ReplayOffset, 0)
		err := eachFilePoint(ctx, file.Path, from, file.Offset, record)
		if errors.Is(err, fs.ErrNotExist) {
			// The file may have moved.
			moved, findErr := f.home.movedTo(file)
			if findErr != nil {
				return false, findErr
			}
			if moved != "" {
				err = eachFilePoint(ctx, moved, from, file.Offset, record)
			}
		}
		if errors.Is(err, fs.ErrNotExist) {
			complete = false
		} else if err != nil {
			return false, err
		}
	}
	return complete, nil
}

// eachFilePoint visits the session points the token counts between two offsets
// of a file stand for.
func eachFilePoint(ctx context.Context, path string, from, to int64, visit func(state, last model.TokenUsage) error) error {
	records, err := OpenRecords(ctx, path, from, to)
	if err != nil {
		return err
	}
	defer records.Close()
	for records.Next() {
		env, ok := records.envelope()
		var payload eventPayload
		var info tokenInfo
		if !ok || env.Type != "event_msg" || json.Unmarshal(env.Payload, &payload) != nil || payload.Type != "token_count" ||
			isNull(payload.Info) || json.Unmarshal(payload.Info, &info) != nil {
			continue
		}
		total, last := info.Total.usage(), info.Last.usage()
		if base, ok := requestOf(total, last); ok {
			err = cmp.Or(visit(total, last), visit(base, model.TokenUsage{}))
		} else if total.Consistent() {
			err = visit(total, model.TokenUsage{})
		}
		if err != nil {
			return err
		}
	}
	return records.Err
}
