package usage

import (
	"context"
	"errors"
	"fmt"
	"slices"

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
	enters     bool             // whether it is the first one of its turn
	opens      bool             // whether it is the file's first one
	guessed    bool             // whether where the file's counter began is not known
	at         string           // when the record was written
	offset     int64            // where it is in the file
}

// since takes the file's counter as the one before a snapshot.
func (s tokenSnapshot) since(cursor *store.FileCursor, info tokenInfo) tokenSnapshot {
	s.previous, s.state = cursor.Cumulative, info.Total.withMissingSubsets(cursor.Cumulative)
	return s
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

// tokenCount counts what a token count at an offset adds, and with a file's
// first one what the window that was cut off it left out.
func (f *fileScan) tokenCount(ctx context.Context, payload eventPayload, at string, offset int64) error {
	info, counted, err := countedInfo(payload.Info)
	if err != nil || !counted {
		return err
	}
	rewrite := &f.cursor.Rewrite
	rewrite.Opening = false
	trimmed, response := rewrite.Trimmed, rewrite.TrimmedID
	if trimmed == nil && !f.opens() {
		return f.addCount(ctx, payload, info, at, offset)
	}
	rewrite.Trimmed, rewrite.TrimmedID = nil, ""
	before, err := f.store.SessionUsage(ctx, f.cursor.SessionID)
	if err != nil {
		return err
	}
	if err := f.addCount(ctx, payload, info, at, offset); err != nil {
		return err
	}
	after, err := f.store.SessionUsage(ctx, f.cursor.SessionID)
	if err != nil {
		return err
	}
	added := after.Sub(before)
	if f.opens() {
		total := info.Total.usage()
		rewrite.Opens = &store.CounterOpening{Total: total, Last: info.Last.usage(), Before: total.Sub(added)}
	}
	if trimmed == nil {
		return nil
	}
	return f.bookTrimmedWindow(ctx, trimmed.Sub(added), response, at)
}

// opens reports whether how the file's counter began is to be kept with its
// first token count.
func (f *fileScan) opens() bool {
	opens := f.cursor.Rewrite.Opens
	return opens != nil && opens.Total.IsZero()
}

func (f *fileScan) addCount(ctx context.Context, payload eventPayload, info tokenInfo, at string, offset int64) error {
	cursor := &f.cursor
	// The counter a thread opens on is copied with it, not a request.
	if inherited := cursor.Rewrite.Inherited; inherited == nil || !info.Total.usage().Equal(*inherited) {
		settleTimes(cursor, at)
	}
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
	snap := tokenSnapshot{total: total, last: info.Last.usage(), opens: cursor.Cumulative.IsZero(), at: at, offset: offset}
	snap.base, snap.request = requestOf(snap.total, snap.last)
	var err error
	if snap.guessed, err = f.openCounter(ctx, info); err != nil {
		return err
	}
	cursor.Accounting.OneRequest = info.oneRequest()
	snap.enters = cursor.TurnID != cursor.Accounting.LastTurnID
	unverified := selectCounterScope(cursor, info)
	if detailed, err := f.store.ResponseTurn(ctx, cursor.SessionID, cursor.TurnID); err != nil {
		return err
	} else if detailed {
		return f.countedByRequests(ctx, snap.since(cursor, info))
	}
	if err := f.inheritTurnProgress(ctx); err != nil {
		return err
	}
	snap = snap.since(cursor, info)
	switch {
	case snap.state.Equal(snap.previous):
		return f.repeated(ctx, snap)
	case snap.state.Total > 0 && snap.state.Total == snap.previous.Total:
		return f.reclassified(ctx, snap)
	}
	if handled, err := f.reconcileSessionSnapshot(ctx, snap); err != nil || handled {
		return err
	}
	return f.count(ctx, snap, unverified)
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
	cursor.LastEventID = ""
	counted, err := false, error(nil)
	if snap.request {
		if counted, _, err = f.requestCounted(ctx, cursor.SessionID, snap.total, snap.last); err != nil {
			return err
		}
	}
	// A counter that restarted can come to where it was before.
	if !snap.state.Equal(snap.previous) || snap.request && !counted {
		if err := f.matchRequests(ctx, snap, counted); err != nil {
			return err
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
	cursor.Cumulative, cursor.InheritedBaseline = snap.state, false
	if f.result.EventsInserted == inserted {
		f.result.Duplicates++
	}
	return f.saveProgress(ctx)
}

// turnUse is what was counted of a turn up to one of its requests that has a
// record. ends is set when that request, alone or with some just before it, is
// the last one that a token count tells.
type turnUse struct {
	model.TokenUsage
	ends bool
}

// turnUses tells what was counted of the file's turn up to each of its requests,
// the latest first: a token count can come after the records of later ones.
func (f *fileScan) turnUses(ctx context.Context, snap tokenSnapshot, turn model.TokenUsage) ([]turnUse, error) {
	records, err := f.store.TurnResponses(ctx, f.cursor.SessionID, f.cursor.TurnID)
	if err != nil {
		return nil, err
	}
	uses := make([]turnUse, len(records))
	for i, record := range records {
		uses[i].TokenUsage = turn
		turn = turn.Sub(record)
		var told model.TokenUsage
		for _, earlier := range records[i:] {
			if told = told.Add(earlier); told.Total >= snap.last.Total {
				uses[i].ends = snap.namesRequest() && sameTokens(told, snap.last)
				break
			}
		}
	}
	return uses, nil
}

// matchRequests compares a token count with what was counted of its turn: it
// counts the one request missing there, and notes any other usage. counted is
// set when the token count's request was counted by one like it.
func (f *fileScan) matchRequests(ctx context.Context, snap tokenSnapshot, counted bool) error {
	cursor := &f.cursor
	turn, err := f.store.TurnUsage(ctx, cursor.SessionID, cursor.TurnID)
	if err != nil {
		return err
	}
	if opened := cursor.Accounting.Opened; !snap.enters && (counted || opened != nil && sameTokens(snap.state, opened.Add(turn))) {
		return nil
	}
	uses, err := f.turnUses(ctx, snap, turn)
	if err != nil {
		return err
	}
	if snap.enters {
		if err := f.settleOpening(ctx, snap, uses, counted); err != nil {
			return err
		}
	}
	if counted {
		return nil
	}
	recorded := slices.ContainsFunc(uses, func(use turnUse) bool { return use.ends })
	opened, left := cursor.Accounting.Opened, snap.state.Sub(uses[0].TokenUsage)
	if opened != nil {
		left = left.Sub(*opened)
		missing := false
		for i, use := range uses {
			rest := snap.state.Sub(use.TokenUsage).Sub(*opened)
			if sameTokens(rest, model.TokenUsage{}) {
				return nil // It is several requests.
			}
			// One that is like a request with a record can still lack its own.
			missing = missing || (i == 0 || !recorded) && snap.namesRequest() && sameTokens(rest, snap.last)
		}
		if missing {
			_, err := f.insertCount(ctx, snap, scopedEventID(f.sessionID(), cursor, snap.state), snap.last, model.ConfidenceExact)
			return err
		}
	}
	if recorded || snap.state.Equal(snap.previous) || !snap.namesRequest() && (opened == nil || left.Total <= 0) {
		return nil // It tells of none.
	}
	return f.warn(ctx, unmatchedUsage,
		"turn=%s：舊通知含未比對的請求用量；保留獨立請求累計，可能缺少尾部明細", cursor.TurnID)
}

// unmatchedUsage warns of usage that matches no request record.
const unmatchedUsage = "response_usage_unmatched"

// settleOpening corrects the counter that a turn began with, once its first
// token count comes after request records of it: that one tells only of the last
// request. uses is what was counted of the turn, that request with it when it
// has a record or counted is set. The counter began at a state known otherwise,
// so none is made up when requests are missing.
func (f *fileScan) settleOpening(ctx context.Context, snap tokenSnapshot, uses []turnUse, counted bool) error {
	cursor := &f.cursor
	var possible []model.TokenUsage
	for _, use := range uses {
		if use.ends {
			possible = append(possible, snap.state.Sub(use.TokenUsage))
		}
	}
	before := snap.state.Sub(uses[0].TokenUsage)
	recorded := counted || len(possible) > 0
	switch {
	case snap.request && !counted:
		possible = append(possible, before.Sub(snap.last))
	case len(possible) == 0:
		possible = append(possible, before)
	}
	began := func(state model.TokenUsage) bool {
		return slices.ContainsFunc(possible, func(opened model.TokenUsage) bool { return sameTokens(opened, state) })
	}
	if !snap.guessed && began(*cursor.Accounting.Opened) {
		return nil
	}
	if !sameTokens(possible[0], model.TokenUsage{}) {
		for _, opened := range possible {
			if known, _, err := f.stateCounted(ctx, cursor.SessionID, opened); err != nil {
				return err
			} else if known {
				cursor.Accounting.Scope, cursor.Accounting.Opened = "session", &opened
				return nil
			}
		}
	}
	if began(model.TokenUsage{}) {
		// The counter restarted with the turn.
		cursor.Accounting.Scope, cursor.Accounting.Opened = "turn", &model.TokenUsage{}
		cursor.Segment++
		return nil
	}
	if !snap.request || !recorded || !possible[0].Consistent() {
		return nil
	}
	if !snap.guessed {
		// Nothing is known of what came before when the files that tell are gone.
		if _, points, err := f.stateCounted(ctx, cursor.SessionID, possible[0]); err != nil || points {
			return err
		}
	}
	cursor.Accounting.Opened = &possible[0]
	return nil
}

// sameTokens compares usage without the parts of its categories, which a token
// count can leave out.
func sameTokens(a, b model.TokenUsage) bool {
	return a.Input == b.Input && a.Output == b.Output && a.Total == b.Total
}

// namesRequest reports whether a token count tells the usage of a last request.
func (s tokenSnapshot) namesRequest() bool { return !s.last.IsZero() && s.last.Consistent() }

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
// be told from a reset.
func (f *fileScan) count(ctx context.Context, snap tokenSnapshot, unverified bool) error {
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
		f.beganAt(snap, state.Sub(delta))
	}
	if _, err := f.insertCount(ctx, snap, scopedEventID(f.sessionID(), cursor, state), delta, confidence); err != nil {
		return err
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

// beganAt keeps the state that a turn's counter began at, once its first token
// count shows that it did not go on from the file's.
func (f *fileScan) beganAt(snap tokenSnapshot, state model.TokenUsage) {
	if snap.enters {
		f.cursor.Accounting.Opened = &state
	}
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

// branchEventID is the identity of a request sent from a state counted before.
func branchEventID(sessionID string, state model.TokenUsage) string {
	return stableJSONLEventID(sessionID+"\x00branch", 0, state)
}

// gapEventID is that of the usage before a request that was counted already.
func gapEventID(sessionID string, state model.TokenUsage) string {
	return stableJSONLEventID(sessionID+"\x00gap", 0, state)
}

func stableJSONLEventID(sessionID string, segment int64, state model.TokenUsage) string {
	return "jsonl:" + hashBytes(fmt.Appendf(nil, "jsonl\x00%s\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d",
		sessionID, segment, state.Input, state.CachedInput, state.CacheWriteInput, state.Output, state.ReasoningOutput, state.Total))
}
