package usage

import (
	"context"
	"errors"
	"fmt"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// A token count reports a running total, so what it adds is told from the
// totals before it: the file's own, the session's (points.go) or its turn's.

// tokenSnapshot is what a token count reports, seen from the file's counter.
type tokenSnapshot struct {
	// total is the counter as reported; state is the same with the categories
	// left out kept from the counter before.
	total, state model.TokenUsage
	// last is the request the total ends with, and base the state before it.
	// request is unset when last cannot be one request of the total.
	last, base model.TokenUsage
	request    bool
	previous   model.TokenUsage // the file's counter before
	at         string           // when the record was written
	offset     int64            // where it is in the file
}

func (f *fileScan) snapshot(info tokenInfo, at string, offset int64) tokenSnapshot {
	snap := tokenSnapshot{total: info.Total.usage(), last: info.Last.usage(), previous: f.cursor.Cumulative, at: at, offset: offset}
	snap.state = info.Total.withMissingSubsets(snap.previous)
	snap.base, snap.request = requestOf(snap.total, snap.last)
	return snap
}

// requestOf returns the request a snapshot reports: the state before it and
// its size. ok is false when last_token_usage cannot be one request of total.
func requestOf(total, last model.TokenUsage) (base model.TokenUsage, ok bool) {
	if last.IsZero() || !total.Consistent() || !last.Consistent() || !total.MonotonicFrom(last) {
		return model.TokenUsage{}, false
	}
	base = total.Sub(last)
	return base, base.Consistent()
}

// tokenCount counts what a token count at an offset adds.
func (f *fileScan) tokenCount(ctx context.Context, payload eventPayload, at string, offset int64) error {
	info, counted, err := countedInfo(payload.Info)
	if err != nil || !counted {
		return err
	}
	cursor := &f.cursor
	cursor.Rewrite.Opening = false
	// The counter a thread opens on is copied with it, not a request.
	if inherited := cursor.Rewrite.Inherited; inherited == nil || !info.Total.usage().Equal(*inherited) {
		settleTimes(cursor, at)
	}
	trimmed, trimmedID := cursor.Rewrite.Trimmed, cursor.Rewrite.TrimmedID
	cursor.Rewrite.Trimmed, cursor.Rewrite.TrimmedID = nil, ""
	enterTurn(cursor, payload.TurnID)
	when, _ := parseTimestamp(at)
	if err := f.applyThreadTier(ctx, cursor.TurnID, recordTime(cursor, cursor.TurnID, when)); err != nil {
		return err
	}
	if err := f.recordPlan(ctx, payload.RateLimits); err != nil {
		return err
	}
	// The turn's first request still tells whether its counter restarted.
	if resentSnapshot(cursor, info) {
		f.result.Duplicates++
		return nil
	}
	// A turn whose counter restarted can report the total of the one before.
	total, restarts := info.Total.usage(), info.oneRequest() && cursor.TurnID != cursor.Accounting.LastTurnID
	if !total.Equal(f.reported) || restarts {
		f.reported = total
		if err := f.checkPlace(ctx, f.written(cursor.TurnID, when)); err != nil {
			return err
		}
	}
	if err := f.followSession(ctx, info); err != nil {
		return err
	}
	cursor.Accounting.OneRequest = info.oneRequest()
	opens := cursor.Cumulative.IsZero()
	unverified := selectCounterScope(cursor, info)
	if detailed, err := f.store.ResponseTurn(ctx, cursor.SessionID, cursor.TurnID); err != nil {
		return err
	} else if detailed {
		return f.countedByRequests(ctx, f.snapshot(info, at, offset))
	}
	if opens {
		if err := f.resumeRestartedCounter(ctx, info); err != nil {
			return err
		}
	}
	if opens && cursor.Cumulative.IsZero() {
		if err := f.openOnHistory(ctx, info); err != nil {
			return err
		}
	}
	if err := f.inheritTurnProgress(ctx); err != nil {
		return err
	}
	snap := f.snapshot(info, at, offset)
	switch {
	case snap.state.Equal(snap.previous):
		return f.repeated(ctx, snap)
	case snap.state.Total > 0 && snap.state.Total == snap.previous.Total:
		return f.reclassified(ctx, snap)
	}
	if handled, err := f.reconcileSessionSnapshot(ctx, snap); err != nil || handled {
		return err
	}
	return f.count(ctx, snap, unverified, trimmed, trimmedID)
}

// followSession gives a file's first token count what the session's files before
// it told of its turn: when that began, or that it is a new one, whose counter
// can have restarted. It has not when they counted the same request.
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
	if !cursor.InheritedBaseline || !info.oneRequest() {
		return nil
	}
	if err := f.ensureSessionPoints(ctx, cursor.SessionID); err != nil {
		return err
	}
	known, err := f.store.SessionSnapshotKnown(ctx, cursor.SessionID, info.Total.usage(), info.Last.usage())
	if err == nil && !known {
		cursor.Accounting.LastTurnID = session.LastTurnID
	}
	return err
}

// A context boundary alone is insufficient: legacy writers keep a session
// counter across turns. Exact total==last at a NEW turn proves a fresh counter
// even when it equals or exceeds the previous turn's total. A reset only proves
// the current boundary: the next turn may continue that same cumulative series
// or initially repeat its last snapshot. Never reset from the saved scope alone.
// The result marks a boundary where preserving the baseline is conservative,
// but missing snapshots prevent distinguishing a continuation from a new reset.
func selectCounterScope(cursor *store.FileCursor, info tokenInfo) (unverified bool) {
	current, last := info.Total.usage(), info.Last.usage()
	newTurn := cursor.TurnID != "" && cursor.Accounting.LastTurnID != "" && cursor.TurnID != cursor.Accounting.LastTurnID
	reset := newTurn && !current.IsZero() && !last.IsZero() && current.Equal(last)
	if reset {
		cursor.Accounting.Scope = "turn"
		cursor.Segment++
		cursor.Cumulative = model.TokenUsage{}
		cursor.LastEventID = ""
		cursor.InheritedBaseline = false
	} else if newTurn {
		continued := info.Total.withMissingSubsets(cursor.Cumulative)
		unverified = cursor.Accounting.Scope == "turn" && current.Total > cursor.Cumulative.Total &&
			continued.MonotonicFrom(cursor.Cumulative) && !continued.Sub(cursor.Cumulative).Equal(last)
		// Preserve the preceding baseline for a continuing series, a repeated
		// snapshot, or a boundary without enough evidence to prove a reset.
		// count still handles an actual regression conservatively and warns
		// when last_token_usage cannot explain the whole reset.
		cursor.Accounting.Scope = "session"
	}
	if cursor.TurnID != cursor.Accounting.LastTurnID {
		opened := cursor.Cumulative
		cursor.Accounting.LastTurnID, cursor.Accounting.Opened = cursor.TurnID, &opened
	}
	return unverified
}

// resentSnapshot reports a new turn's token count that only repeats the last
// snapshot, of a counter that holds one request. A turn can write it before its
// first request, or without making one, as at a usage limit. A new request of
// the thread has more to read than the one before it, so it cannot have the
// same counts.
func resentSnapshot(cursor *store.FileCursor, info tokenInfo) bool {
	last := cursor.Accounting
	return last.LastTurnID != "" && last.LastTurnID != cursor.TurnID && last.OneRequest && info.oneRequest() &&
		!cursor.Cumulative.IsZero() && info.Total.usage().Equal(cursor.Cumulative)
}

// inheritTurnProgress starts a turn's counter from what the ledger has of the
// turn. Copied/restored files need not contain an identical snapshot before
// their new tail. For a proven turn counter, the turn's existing ledger is its
// high-water mark. Check once per turn per file transaction, including when
// another writer has advanced this turn since this physical cursor last
// committed.
func (f *fileScan) inheritTurnProgress(ctx context.Context) error {
	cursor := &f.cursor
	if cursor.Accounting.Scope != "turn" || cursor.TurnID == "" || cursor.SessionID == "" || f.turnBaselines[cursor.TurnID] {
		return nil
	}
	usage, err := f.store.LegacyTurnUsage(ctx, cursor.SessionID, cursor.TurnID)
	if err != nil {
		return err
	}
	f.turnBaselines[cursor.TurnID] = true
	if usage.Total > cursor.Cumulative.Total {
		cursor.Cumulative = usage
		cursor.LastEventID = ""
		cursor.InheritedBaseline = true
	}
	return nil
}

// openOnHistory starts the counter of a file that goes on from another one from
// where that one's was: before the request its first token count reports or,
// when that one was counted already, as at a usage limit, after it.
func (f *fileScan) openOnHistory(ctx context.Context, info tokenInfo) error {
	in, err := f.inspect(ctx)
	if err != nil || !in.Owner.historyElsewhere() {
		return err
	}
	base, err := f.historyBefore(ctx, firstNonEmpty(in.ForkedFromID, f.cursor.SessionID), info.Total.usage(), info.Last.usage())
	f.cursor.Cumulative, f.cursor.InheritedBaseline = base, !base.IsZero()
	return err
}

// historyBefore is the state of the counter that the first token count of a
// file adds to that goes on from one of session's, or of one that was forked
// from. Those are to be read before.
func (f *fileScan) historyBefore(ctx context.Context, session string, total, last model.TokenUsage) (model.TokenUsage, error) {
	base, request := requestOf(total, last)
	if !request {
		// Nothing tells that any of it is new.
		return total, nil
	}
	if f.putsOff {
		return base, &putOffError{f.cursor.SessionID, session}
	}
	known := false
	err := eachOrigin(ctx, f.store, session, func(origin string) (more bool, err error) {
		if err := f.ensureSessionPoints(ctx, origin); err != nil {
			return false, err
		}
		known, err = f.store.SessionSnapshotKnown(ctx, origin, total, last)
		return !known, err
	})
	if known {
		base = total
	}
	return base, err
}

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

// resumeRestartedCounter starts the counter of a file from where the session's
// file before it left one that had restarted, when its first token count
// repeats exactly that state or adds one request to it. A new turn that goes on
// from there makes it the session's counter again, as within one file.
func (f *fileScan) resumeRestartedCounter(ctx context.Context, info tokenInfo) error {
	cursor := &f.cursor
	if cursor.Accounting.Scope != "turn" || !cursor.Cumulative.IsZero() {
		return nil
	}
	left, segment, ok, err := f.store.GetSessionProgress(ctx, cursor.SessionID)
	if err != nil || !ok || left.IsZero() {
		return err
	}
	total := info.Total.withMissingSubsets(left)
	if base, request := requestOf(total, info.Last.usage()); !total.Equal(left) && !(request && base.Equal(left)) {
		return nil
	}
	accounting, err := f.store.SessionAccounting(ctx, cursor.SessionID)
	if err != nil {
		return err
	}
	cursor.Cumulative, cursor.Segment, cursor.LastEventID = left, segment, ""
	if accounting.LastTurnID != cursor.TurnID {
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

// saveProgress keeps the file's counter as the session's.
func (f *fileScan) saveProgress(ctx context.Context) error {
	return f.store.PutSessionProgress(ctx, f.sessionID(), f.cursor.Segment, f.cursor.Cumulative, f.cursor.Accounting)
}

// countedByRequests keeps the file's counter in sync when the turn's request
// records own its usage, and counts a request that none of them is of: another
// file of the session can go on in the turn without any. A later turn without
// them may resume the same session-wide cumulative counter.
func (f *fileScan) countedByRequests(ctx context.Context, snap tokenSnapshot) error {
	cursor, inserted := &f.cursor, f.result.EventsInserted
	known, err := f.requestKnown(ctx, snap)
	if err != nil {
		return err
	}
	cursor.LastEventID = ""
	if !known {
		turn, err := f.store.TurnUsage(ctx, cursor.SessionID, cursor.TurnID)
		if err != nil {
			return err
		}
		opened, left := cursor.Accounting.Opened, snap.state.Sub(turn)
		if opened != nil {
			// What the turn used beyond what was counted of it.
			left = left.Sub(*opened)
		}
		switch {
		case opened != nil && left.Input == 0 && left.Output == 0: // It is several requests.
		case opened != nil && left.Input == snap.last.Input && left.Output == snap.last.Output:
			if _, err := f.insertCount(ctx, snap, scopedEventID(f.sessionID(), cursor, snap.state), snap.last, model.ConfidenceExact); err != nil {
				return err
			}
		default:
			if err := f.warn(ctx, "response_usage_unmatched",
				"turn=%s：舊通知含未比對的請求用量；保留獨立請求累計，可能缺少尾部明細", cursor.TurnID); err != nil {
				return err
			}
		}
	}
	// The request is counted; remember its state so that an undo back to it is
	// recognized as already counted.
	if err := f.recordCounted(ctx, snap); err != nil {
		return err
	}
	if snap.request {
		if err := f.store.RecordSessionPoint(ctx, cursor.SessionID, snap.base, model.TokenUsage{}); err != nil {
			return err
		}
	}
	cursor.Cumulative = snap.state
	if f.result.EventsInserted == inserted {
		f.result.Duplicates++
	}
	return f.saveProgress(ctx)
}

// requestKnown reports whether a request a token count ends with was counted
// already, by its own record or by a token count.
func (f *fileScan) requestKnown(ctx context.Context, snap tokenSnapshot) (bool, error) {
	if snap.last.IsZero() || !snap.last.Consistent() {
		return true, nil // It tells of none.
	}
	known, err := f.store.ResponseUsageKnown(ctx, f.cursor.SessionID, f.cursor.TurnID, snap.last)
	if err != nil || known || !snap.request {
		return known, err
	}
	return f.store.SessionSnapshotKnown(ctx, f.cursor.SessionID, snap.total, snap.last)
}

// repeated takes a snapshot that adds nothing to the counter.
func (f *fileScan) repeated(ctx context.Context, snap tokenSnapshot) error {
	f.result.Duplicates++
	f.cursor.InheritedBaseline = false
	if err := f.recordCounted(ctx, snap); err != nil {
		return err
	}
	// A repeated snapshot can establish that a new turn continued the
	// prior counter. Persist that interpretation even without a new event;
	// otherwise the next scan can inherit the previous turn's stale scope.
	return f.saveProgress(ctx)
}

// reclassified takes a snapshot with the same total in other categories: it
// corrects what was counted.
func (f *fileScan) reclassified(ctx context.Context, snap tokenSnapshot) error {
	cursor := &f.cursor
	turn := ""
	if cursor.Accounting.Scope == "turn" {
		turn = cursor.TurnID
	}
	corrected, err := f.store.CorrectEventUsage(ctx, cursor.LastEventID, cursor.SessionID, cursor.Segment, snap.state.Sub(snap.previous), turn)
	if errors.Is(err, store.ErrCorrectionConflict) {
		return &recordError{err}
	}
	if err != nil {
		return err
	}
	cursor.Cumulative = snap.state
	if corrected {
		f.result.Corrections++
	} else {
		f.result.Duplicates++
	}
	return f.saveProgress(ctx)
}

// count books what a snapshot adds to the file's counter. A file that starts
// mid-counter with no counted state before it (for example a subagent whose
// earlier turns Codex compacted away) keeps its whole cumulative: that usage is
// real and appears nowhere else. unverified marks a turn boundary that cannot
// be told from a reset, and trimmed what a cut-off window's compaction left out.
func (f *fileScan) count(ctx context.Context, snap tokenSnapshot, unverified bool, trimmed *model.TokenUsage, trimmedID string) error {
	cursor := &f.cursor
	continues := snap.state.MonotonicFrom(snap.previous)
	// A restored/resumed rollout can replay an older prefix. Keep the
	// session-wide high-water mark and wait until the file catches up.
	// Session-wide requests were checked against the counted states
	// already; one that matches none is counted once below as a flagged
	// fallback, and the recorded state keeps it from counting twice.
	if cursor.InheritedBaseline && !continues && !(sessionScoped(cursor) && snap.request) &&
		snap.state.Total <= snap.previous.Total {
		f.result.Duplicates++
		return nil
	}
	confidence := model.ConfidenceExact
	if unverified {
		confidence = model.ConfidenceGapFallback
		if err := f.warn(ctx, "cumulative_boundary_unverified",
			"offset=%d：新 Turn 的首個快照無法證明累計是否重置；保留此前基線按差值計量，可能缺少用量", snap.offset); err != nil {
			return err
		}
	}
	delta, state := snap.state.Sub(snap.previous), snap.state
	if !continues {
		gap, err := f.restarted(ctx, snap)
		if err != nil {
			return err
		}
		delta = snap.last
		if gap {
			confidence = model.ConfidenceGapFallback
		}
		if snap.total.Equal(snap.last) {
			state = snap.total
		}
	}
	event, err := f.insertCount(ctx, snap, scopedEventID(f.sessionID(), cursor, state), delta, confidence)
	if err != nil {
		return err
	}
	if snap.previous.IsZero() && trimmed != nil {
		if err := f.bookTrimmedWindow(ctx, event, *trimmed, trimmedID, snap.total); err != nil {
			return err
		}
	}
	cursor.Cumulative = state
	cursor.InheritedBaseline = false
	if err := f.recordCounted(ctx, snap); err != nil {
		return err
	}
	if continues && snap.request && snap.base.MonotonicFrom(snap.previous) {
		// All that came before the request was counted with it.
		if err := f.store.RecordSessionPoint(ctx, cursor.SessionID, snap.base, model.TokenUsage{}); err != nil {
			return err
		}
	}
	return f.saveProgress(ctx)
}

// restarted moves the cursor to the segment of a snapshot below the file's
// counter, whose last request is all that is known to be new. It reports a gap
// when the counter's boundary cannot be told whole.
func (f *fileScan) restarted(ctx context.Context, snap tokenSnapshot) (gap bool, err error) {
	if snap.last.IsZero() || !snap.last.NonNegative() {
		return false, &recordError{fmt.Errorf("累計 Token 回退且 last_token_usage 不可用: previous=(%s), current=(%s)", snap.previous, snap.state)}
	}
	// Modern Codex JSONL restarts total_token_usage at each new turn while
	// thread_token_usage remains session-wide. When the restarted total exactly
	// equals last_token_usage, the complete increment is known and remains exact
	// rather than a data gap.
	exact := snap.total.Equal(snap.last)
	state := snap.state
	if exact {
		state = snap.total
	}
	// A snapshot already counted, as when a file is read again from an earlier
	// point, keeps the segment it was counted in and is no gap.
	cursor := &f.cursor
	next := *cursor
	next.Segment++
	for _, candidate := range []*store.FileCursor{cursor, &next} {
		counted, err := f.store.EventExists(ctx, scopedEventID(f.sessionID(), candidate, state))
		if err != nil {
			return false, err
		}
		if counted {
			cursor.Segment = candidate.Segment
			return false, nil
		}
	}
	cursor.Segment++
	if exact {
		return false, nil
	}
	return true, f.warn(ctx, "cumulative_gap_fallback",
		"offset=%d previous=(%s) current=(%s) last=(%s)，累計邊界無法完整核對，使用 last_token_usage 保守補位",
		snap.offset, snap.previous, snap.state, snap.last)
}

// insertCount books the usage a token count adds, under the event ID given,
// and leaves the cursor on that event.
func (f *fileScan) insertCount(ctx context.Context, snap tokenSnapshot, id string, delta model.TokenUsage, confidence string) (model.UsageEvent, error) {
	if !delta.NonNegative() {
		return model.UsageEvent{}, &recordError{errors.New("計算出負 Token 增量: " + delta.String())}
	}
	when, err := parseTimestamp(snap.at)
	if err == nil {
		when = recordTime(&f.cursor, f.cursor.TurnID, when)
	} else {
		confidence = model.ConfidenceGapFallback
		if err := f.warn(ctx, "timestamp", "offset=%d: %v；事件保留為未歸屬時間", snap.offset, err); err != nil {
			return model.UsageEvent{}, err
		}
	}
	event := f.fileEvent()
	event.ID, event.Timestamp, event.Segment = id, when, f.cursor.Segment
	event.Usage, event.Confidence = delta, confidence
	if err := f.insertEvent(ctx, event); err != nil {
		return event, err
	}
	f.cursor.LastEventID = event.ID
	return event, nil
}

// scopedEventID is the ledger identity of a token count: its state, in its turn
// or, without one, in the session's segment.
func scopedEventID(sessionID string, cursor *store.FileCursor, state model.TokenUsage) string {
	if cursor.TurnID != "" {
		return stableJSONLEventID(sessionID+"\x00turn:"+cursor.TurnID, 0, state)
	}
	return stableJSONLEventID(sessionID, cursor.Segment, state)
}

func stableJSONLEventID(sessionID string, segment int64, state model.TokenUsage) string {
	return "jsonl:" + hashBytes(fmt.Appendf(nil, "jsonl\x00%s\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d",
		sessionID, segment, state.Input, state.CachedInput, state.CacheWriteInput, state.Output, state.ReasoningOutput, state.Total))
}
