package usage

import (
	"context"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// A file's counter goes on from one in another file unless a conversation
// starts with it: from the session's own, or from that of the session it was
// forked from. Its first token count tells from where.

// openCounter starts the counter of a file at its first token count from where
// the one it goes on with was: another session's, for a fork, or else that of
// the session's files before it. guessed is set when that is not known.
func (f *fileScan) openCounter(ctx context.Context, info tokenInfo) (guessed bool, err error) {
	cursor := &f.cursor
	opens := cursor.Cumulative.IsZero()
	if opens {
		if another, err := f.opensOnAnother(ctx); err != nil {
			return false, err
		} else if another {
			return f.openOn(ctx, cursor.ForkedFromID, info)
		}
	}
	if err := f.followSession(ctx, info); err != nil || !opens {
		return false, err
	}
	if last := cursor.Accounting.LastTurnID; last != "" && last != cursor.TurnID {
		return false, nil // The counter restarted.
	}
	if err := f.resumeRestartedCounter(ctx, info); err != nil || !cursor.Cumulative.IsZero() {
		return false, err
	}
	if in, err := f.inspect(ctx); err != nil || !in.Owner.historyElsewhere() {
		return false, err
	}
	return f.openOn(ctx, cursor.SessionID, info)
}

// opensOnAnother reports whether the file goes on from another session's
// counter: one that names that session's history, whatever the session's own
// files before it counted, or the first one of a fork that names none.
func (f *fileScan) opensOnAnother(ctx context.Context) (bool, error) {
	if f.cursor.ForkedFromID == "" {
		return false, nil
	}
	in, err := f.inspect(ctx)
	if err != nil || in.Owner.historyOfAnother() {
		return err == nil, err
	}
	if in.forkedUntold().IsZero() {
		return false, nil
	}
	_, _, counted, err := f.store.GetSessionProgress(ctx, f.cursor.SessionID)
	return err == nil && !counted, err
}

// openOn starts the counter of a file that goes on from one of session's, or of
// one that was forked from. Those are to be read before.
func (f *fileScan) openOn(ctx context.Context, session string, info tokenInfo) (guessed bool, err error) {
	if f.putsOff {
		return false, &putOffError{f.cursor.SessionID, session}
	}
	in, err := f.inspect(ctx)
	if err != nil {
		return false, err
	}
	cursor := &f.cursor
	opens := store.CounterOpening{Total: info.Total.usage(), Last: info.Last.usage()}
	if session != cursor.SessionID {
		opens.ForkedAt = in.forkedUntold()
	}
	known, _, err := f.settleBefore(ctx, session, &opens)
	if err != nil {
		return false, err
	}
	cursor.Cumulative, cursor.InheritedBaseline = opens.Before, !opens.Before.IsZero()
	if cursor.InheritedBaseline {
		cursor.Accounting.Scope = "session"
	}
	cursor.Rewrite.Opens = &opens
	return !known, f.inheritSegment(ctx)
}

// settleBefore tells the state of session's counter that a file's first token
// count adds to: that after its request, when that one was counted already, as
// at a usage limit, or before it. A fork that does not name its parent's history
// can have made requests that no token count told of; its counter began at the
// parent's when it was forked. known is unset when the state before the request
// is one that was never counted, and whole when files that could tell are
// missing.
func (f *fileScan) settleBefore(ctx context.Context, session string, opens *store.CounterOpening) (known, whole bool, err error) {
	opens.Before = opens.Total
	if known, whole, err = f.requestCounted(ctx, session, opens.Total, opens.Last); err != nil || known {
		return known, whole, err
	}
	base, request := requestOf(opens.Total, opens.Last)
	if request {
		opens.Before = base
	}
	if known, _, err = f.stateCounted(ctx, session, opens.Before); err != nil || known {
		return known, whole, err
	}
	if opens.ForkedAt.IsZero() {
		return !request, whole, nil // Without one nothing tells that any of it is new.
	}
	parent, err := f.counterAt(ctx, session, opens.ForkedAt)
	if !opens.Before.MonotonicFrom(parent) {
		parent = model.TokenUsage{}
	}
	opens.Before = parent
	return true, whole, err
}

// followSession gives a file's first token count what the session's files before
// it told of its turn: when that began, or that it is a new one, whose counter
// can have restarted. It has not when they, or those of a session it was forked
// from, counted the same request.
func (f *fileScan) followSession(ctx context.Context, info tokenInfo) error {
	cursor := &f.cursor
	if cursor.TurnID == "" || cursor.Accounting.LastTurnID != "" {
		return nil
	}
	session, err := f.store.SessionAccounting(ctx, cursor.SessionID)
	if err != nil || session.LastTurnID == "" {
		return err
	}
	if session.LastTurnID == cursor.TurnID {
		cursor.Accounting.LastTurnID, cursor.Accounting.Opened = session.LastTurnID, session.Opened
		return nil
	}
	if !cursor.InheritedBaseline && cursor.Accounting.Scope != "turn" || !info.oneRequest() {
		return nil
	}
	known, _, err := f.requestCounted(ctx, cursor.SessionID, info.Total.usage(), info.Last.usage())
	if err != nil || known {
		return err
	}
	cursor.Accounting.LastTurnID = session.LastTurnID
	return f.inheritSegment(ctx)
}

// inheritSegment moves the file on to the segment the session is in.
func (f *fileScan) inheritSegment(ctx context.Context) error {
	_, segment, _, err := f.store.GetSessionProgress(ctx, f.cursor.SessionID)
	f.cursor.Segment = max(f.cursor.Segment, segment)
	return err
}

// resumeRestartedCounter starts the counter of a file from where the session's
// file before it left one that had restarted, when its first token count
// repeats exactly that state or adds one request to it, or a new turn goes on
// beyond it. Such a turn makes it the session's counter again, as within one
// file.
func (f *fileScan) resumeRestartedCounter(ctx context.Context, info tokenInfo) error {
	cursor := &f.cursor
	if cursor.Accounting.Scope != "turn" || !cursor.Cumulative.IsZero() {
		return nil
	}
	left, segment, ok, err := f.store.GetSessionProgress(ctx, cursor.SessionID)
	if err != nil || !ok || left.IsZero() {
		return err
	}
	accounting, err := f.store.SessionAccounting(ctx, cursor.SessionID)
	if err != nil {
		return err
	}
	total, newTurn := info.Total.withMissingSubsets(left), accounting.LastTurnID != cursor.TurnID
	if base, request := requestOf(total, info.Last.usage()); !total.Equal(left) && !(request && base.Equal(left)) {
		if !newTurn || info.oneRequest() || !total.MonotonicFrom(left) {
			return nil
		}
		// It can have gone back further, to a state counted before.
		cursor.InheritedBaseline = true
	}
	cursor.Cumulative, cursor.Segment, cursor.LastEventID = left, segment, ""
	if newTurn {
		cursor.Accounting.Scope = "session"
	}
	return nil
}

// inheritSessionProgress starts the file's counter from the session's, which
// its other files may have moved on.
func (f *fileScan) inheritSessionProgress(ctx context.Context) error {
	cursor := &f.cursor
	if cursor.SessionID == "" {
		return nil
	}
	if cursor.Cumulative.IsZero() {
		// Its first token count tells where another session's counter was.
		if another, err := f.opensOnAnother(ctx); err != nil || another {
			return err
		}
	}
	accounting, err := f.store.SessionAccounting(ctx, cursor.SessionID)
	if err != nil {
		return err
	}
	if cursor.Accounting.Scope == "turn" || accounting.Scope == "turn" {
		// Turn counters belong to this physical replay position. Reusing the last
		// turn's value as a session high-water mark would suppress resumed usage.
		cursor.Accounting.Scope = "turn"
		return nil
	}
	usage, segment, ok, err := f.store.GetSessionProgress(ctx, cursor.SessionID)
	if err != nil {
		return err
	}
	if !ok {
		return f.store.PutSessionProgress(ctx, cursor.SessionID, cursor.Segment, cursor.Cumulative)
	}
	// The file's last event stays in the segment it was counted in; a later
	// correction anchors there only while the cursor does too.
	if usage.Equal(cursor.Cumulative) {
		if segment > cursor.Segment {
			cursor.Segment = segment
			cursor.LastEventID = ""
		}
		return nil
	}
	if usage.Total >= cursor.Cumulative.Total {
		cursor.Cumulative = usage
		cursor.Segment = segment
		cursor.LastEventID = ""
		cursor.InheritedBaseline = true
	}
	return nil
}
