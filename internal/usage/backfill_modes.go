package usage

import (
	"context"
	"encoding/json"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// modeBackfill reads a file counted by an earlier version once, up to its
// offset, and brings what that version recorded to the current rules: the
// turns' service modes, the turn and model of the requests a turn made before
// its turn_context, the times of a file Codex rewrote with one time on every
// record, and the file's state at the offset. It also removes the copies that
// earlier versions counted: before 1.1.19 another thread's counter, for a
// thread opening on that thread's compacted context, and before 1.1.27 the last
// turn's, repeated by a new turn.
type modeBackfill struct {
	*fileScan
	// state follows the live scan's turn, models, tier, times and counter,
	// whose categories a token count that leaves some out keeps.
	state store.FileCursor
	// A turn that goes on from the session's earlier file keeps the tier
	// that file applied to it until this one applies another.
	carryTurn, carryTier string
	// before are the turns earlier versions were in: until 1.1.24 a turn's
	// start did not enter it, and 1.1.25 also entered the turns a rewrite adds.
	before [2]string
	// at is the time of the record read last. A rollout Codex rewrote has one
	// time on every record; there the clock tells a tier's time by its turn,
	// once the whole file is read.
	at    time.Time
	clock TurnClock
	// opening is set while nothing but metadata was read, and inherited is the
	// other thread's counter this one opens on, until its first token count.
	opening   bool
	inherited *model.TokenUsage

	turns  map[string]bool             // the turns the file names
	modes  []store.TurnMode            // the tiers applied to them
	events []store.EventMode           // the tiers of the requests
	known  map[string]bool             // the requests met so far
	fixes  []store.EventFix            // the requests of another turn or model
	copies map[string]model.TokenUsage // the events that only repeat a counter
}

// backfillModes reports whether it read the file.
func (f *fileScan) backfillModes(ctx context.Context) (bool, error) {
	cursor := &f.cursor
	if cursor.Offset <= 0 {
		return false, nil
	}
	if done, err := f.store.Backfilled(ctx, store.BackfillModes, f.path); err != nil || done {
		return false, err
	}
	b := &modeBackfill{fileScan: f, turns: map[string]bool{}, known: map[string]bool{}, copies: map[string]model.TokenUsage{}}
	start := int64(0)
	if cursor.ForkedFromID != "" {
		// The fork inspector supplies the physical child boundary; where that
		// moved, so does what the fork counted.
		in, err := f.inspect(ctx)
		if err != nil || in.ReplayOffset <= 0 {
			return false, err
		}
		start = in.ReplayOffset
		if err := f.moveReplayBoundary(ctx, in); err != nil {
			return false, err
		}
		cursor.ReplayOffset = in.persistedReplayOffset()
		b.state.ServiceTier, b.state.SettingsModel = in.settingsBefore(start)
		b.state.Rewrite.MetaAt = in.MetaAt
	} else {
		var err error
		if b.carryTurn, b.carryTier, err = f.store.SessionFileBefore(ctx, cursor.SessionID, f.path); err != nil {
			return false, err
		}
	}
	if err := b.read(ctx, start); err != nil {
		return false, err
	}
	if err := b.save(ctx); err != nil {
		return false, err
	}
	return true, f.store.MarkBackfilled(ctx, f.path, store.BackfillModes)
}

func (b *modeBackfill) read(ctx context.Context, start int64) error {
	records, err := OpenRecords(ctx, b.path, start, b.cursor.Offset)
	if err != nil {
		return err
	}
	defer records.Close()
	b.opening = start == 0
	for records.Next() {
		if env, ok := records.envelope(); ok {
			b.clock.Observe(records.Line)
			b.at, _ = parseTimestamp(env.Timestamp)
			b.record(env, records.Start)
		}
	}
	return records.Err
}

func (b *modeBackfill) record(env envelope, offset int64) {
	state := &b.state
	switch env.Type {
	case "session_meta":
		if offset == 0 {
			state.Rewrite.MetaAt = env.Timestamp
		}
	case "turn_context":
		var p turnContextPayload
		if json.Unmarshal(env.Payload, &p) != nil {
			return
		}
		b.enter(p.TurnID, true)
		enterContext(state, p)
		b.applyTier(p.TurnID, tierName(p.ServiceTier), modeTurnContext)
		b.applyThreadTier(p.TurnID)
	case "compacted":
		var p compactedPayload
		if json.Unmarshal(env.Payload, &p) != nil {
			return
		}
		foreign := p.Record.foreignTo(b.cursor.SessionID)
		if base, ok := p.Record.inheritedBase(); ok && b.opening && foreign {
			b.inherited = &base
			// Versions before 1.1.19 marked this opening a rewrite of the
			// file's own thread; keep the inherited counter instead.
			b.cursor.Rewrite = store.RolloutRewrite{Inherited: &base}
		}
		b.opening = false
		if !foreign {
			settleTimes(state, env.Timestamp)
			if p.Record != nil {
				b.applyThreadTier(p.Record.TurnID)
			}
		}
		state.Model = firstNonEmpty(state.Model, p.previousModel())
		b.request(p.Record)
	case "token_usage_record":
		b.opening = false
		var r responseUsageRecord
		if json.Unmarshal(env.Payload, &r) != nil || r.TurnID == "" || r.ThreadID != b.cursor.SessionID {
			return
		}
		settleTimes(state, env.Timestamp)
		b.enter(r.TurnID, true)
		b.applyThreadTier(r.TurnID)
		b.request(&r)
	case "event_msg":
		var e eventPayload
		if json.Unmarshal(env.Payload, &e) != nil {
			return
		}
		switch e.Type {
		case "thread_settings_applied":
			if e.appliesTo(b.cursor.SessionID) {
				applySettings(state, e.ThreadSettings)
			}
		case "task_started":
			b.enter(e.TurnID, false)
			if !rewriteTurn(e.TurnID) {
				b.applyThreadTier(e.TurnID)
			}
		case "token_count":
			// As in the live scan, a count without usage belongs to no turn.
			if info, ok, err := countedInfo(e.Info); err == nil && ok {
				b.tokenCount(info, e.TurnID, env.Timestamp)
			}
		}
	}
}

// enter moves the state to a turn as enterTurn does, and what earlier versions
// took for the file's turn with it. named is unset for a turn's start.
func (b *modeBackfill) enter(turn string, named bool) {
	enterTurn(&b.state, turn)
	if turn != "" && named {
		b.before[0] = turn
	}
	b.before[1] = firstNonEmpty(turn, b.before[1])
}

// tierFor is the thread's tier at the current record for a turn.
func (b *modeBackfill) tierFor(turn string) string {
	if b.state.ServiceTier == "" && turn != "" && turn == b.carryTurn {
		return b.carryTier
	}
	return b.state.ServiceTier
}

// applyThreadTier notes the thread's tier for a turn.
func (b *modeBackfill) applyThreadTier(turn string) {
	b.applyTier(turn, b.tierFor(turn), modeThreadSettings)
}

// applyTier notes a tier a turn had, given by source.
func (b *modeBackfill) applyTier(turn, tier, source string) {
	if turn == "" {
		return
	}
	b.turns[turn] = true
	if tier == "" {
		return
	}
	mode := store.TurnMode{Home: b.home.path, SessionID: b.cursor.SessionID, TurnID: turn, Mode: model.ModeFromTier(tier, source)}
	if n := len(b.modes); n > 0 && b.modes[n-1].TurnID == turn && b.modes[n-1].Mode == mode.Mode {
		return
	}
	if source == modeThreadSettings {
		mode.Since = b.at
	}
	b.modes = append(b.modes, mode)
}

// counted gives an event the tier in effect where the file first counts
// it, or none: the turn's own tier is only for events no record names.
func (b *modeBackfill) counted(id, turn string) {
	if b.known[id] {
		return
	}
	b.known[id] = true
	event := store.EventMode{ID: id}
	if tier := b.tierFor(turn); tier != "" {
		event.Mode = model.ModeFromTier(tier, modeThreadSettings)
	}
	b.events = append(b.events, event)
}

// openingModel is the model of a request a turn makes before its turn_context.
func (b *modeBackfill) openingModel(turn string) string {
	if b.state.ContextTurn == turn {
		return ""
	}
	state := b.state
	state.TurnID = turn
	return turnModel(&state, model.SessionInfo{})
}

// fix corrects the turn and model of a request not met before, which an earlier
// version read under oldTurn with the ID from.
func (b *modeBackfill) fix(from, id, oldTurn, turn, modelName string) {
	if !b.known[from] && !b.known[id] && (oldTurn != turn || modelName != "") {
		b.fixes = append(b.fixes, store.EventFix{From: from, ID: id, OldTurn: oldTurn, Turn: turn, Model: modelName})
	}
}

func (b *modeBackfill) request(r *responseUsageRecord) {
	if r == nil || r.ThreadID != b.cursor.SessionID || r.ResponseID == "" {
		return
	}
	id := responseEventID(r.ThreadID, r.ResponseID)
	if r.Model == "" {
		b.fix(id, id, r.TurnID, r.TurnID, b.openingModel(r.TurnID))
	}
	b.counted(id, r.TurnID)
}

func (b *modeBackfill) tokenCount(info tokenInfo, turn, at string) {
	state, total := &b.state, info.Total.usage()
	b.opening = false
	copied := b.inherited != nil && total.Equal(*b.inherited)
	if !copied {
		settleTimes(state, at)
	}
	b.enter(turn, true)
	b.applyThreadTier(state.TurnID)
	if resentSnapshot(state, info) {
		for _, turn := range b.turnsBefore() {
			id := scopedEventID(b.cursor.SessionID, &store.FileCursor{TurnID: turn}, total)
			if turn != "" && turn != state.Accounting.LastTurnID && !b.known[id] {
				b.copies[id] = total
			}
		}
		return
	}
	followCount(state, info)
	if state.TurnID != "" {
		b.count(total, info.Last.usage())
	}
	if copied {
		b.copies[scopedEventID(b.cursor.SessionID, state, total)] = total
	}
	b.inherited = nil
}

// turnsBefore are the turns a version could have counted the current record in.
func (b *modeBackfill) turnsBefore() []string {
	return []string{b.before[0], b.before[1], b.state.TurnID}
}

// count follows a token count's possible events: of its own total, on a
// branch, or for a gap before it.
func (b *modeBackfill) count(total, last model.TokenUsage) {
	session, turn := b.cursor.SessionID, b.state.TurnID
	opened := b.openingModel(turn)
	var ids []string
	for _, usage := range []model.TokenUsage{total, b.state.Cumulative} {
		id := scopedEventID(session, &b.state, usage)
		ids = append(ids, id)
		for _, old := range b.turnsBefore() {
			b.fix(scopedEventID(session, &store.FileCursor{TurnID: old}, usage), id, old, turn, opened)
		}
	}
	named := []string{stableJSONLEventID(session+"\x00branch", 0, total)}
	if base, ok := requestOf(total, last); ok {
		named = append(named, stableJSONLEventID(session+"\x00gap", 0, base))
	}
	for _, id := range named {
		for _, old := range b.turnsBefore() {
			b.fix(id, id, old, turn, opened)
		}
	}
	for _, id := range append(ids, named...) {
		b.counted(id, turn)
	}
}

// save corrects the ledger. Events take their turn first and then their time,
// which tells which of them a tier applied within a turn reaches.
func (b *modeBackfill) save(ctx context.Context) error {
	cursor, state := &b.cursor, &b.state
	if err := b.store.FixEvents(ctx, b.path, b.fixes); err != nil {
		return err
	}
	for _, fix := range b.fixes {
		if cursor.LastEventID == fix.From {
			cursor.LastEventID = fix.ID
			break
		}
	}
	var flat time.Time
	if state.Rewrite.Flat {
		var err error
		if flat, err = parseTimestamp(state.Rewrite.MetaAt); err != nil {
			return err
		}
		if state.Rewrite.TurnStarts, err = b.retimeTurns(ctx, &b.clock, flat); err != nil {
			return err
		}
	}
	for i, mode := range b.modes {
		b.modes[i].Since = b.clock.TimeOf(mode.TurnID, mode.Since, flat)
	}
	if err := b.store.ReplaceThreadSettingsModes(ctx, b.home.path, cursor.SessionID, b.path, b.turns, b.modes, b.events); err != nil {
		return err
	}
	b.lastTurnMode = turnTier{}
	for id, usage := range b.copies {
		event, found, err := b.countedAs(ctx, id)
		if err != nil {
			return err
		}
		if found && b.isOwn(event) && event.is(usage) {
			if err := b.store.SetEventUsage(ctx, id, model.TokenUsage{}); err != nil {
				return err
			}
		}
	}
	cursor.ServiceTier, cursor.SettingsModel, cursor.ContextTurn = state.ServiceTier, state.SettingsModel, state.ContextTurn
	cursor.TurnID = firstNonEmpty(state.TurnID, cursor.TurnID)
	if last := state.Accounting; last.LastTurnID != "" {
		cursor.Accounting.LastTurnID, cursor.Accounting.OneRequest = last.LastTurnID, last.OneRequest
	}
	cursor.Rewrite.MetaAt, cursor.Rewrite.Flat, cursor.Rewrite.TurnStarts = state.Rewrite.MetaAt, state.Rewrite.Flat, state.Rewrite.TurnStarts
	return nil
}

// moveReplayBoundary brings what a fork counted to where its own records
// begin. Versions before 1.1.26 knew a child's first turn only by a UUIDv7:
// they skipped the turns with other IDs before it as the parent's, or with no
// such turn at all, counted the parent's replay as the child's.
func (f *fileScan) moveReplayBoundary(ctx context.Context, in *rolloutInspection) error {
	session, before, start := f.cursor.SessionID, f.cursor.ReplayOffset, in.ReplayOffset
	record := func(state, last model.TokenUsage) error { return f.store.RecordSessionPoint(ctx, session, state, last) }
	forget := func(state, last model.TokenUsage) error { return f.store.ForgetSessionPoint(ctx, session, state, last) }
	if before == implicitForkReplayOffset && !in.Implicit {
		if err := f.store.DeleteTurnEvents(ctx, f.path, session, in.copied); err != nil {
			return err
		}
		// The first request's base is a state of both.
		if err := eachFilePoint(ctx, f.path, 0, start, forget); err != nil {
			return err
		}
		return eachFilePoint(ctx, f.path, start, f.cursor.Offset, record)
	}
	if before <= start || f.cursor.Offset < before {
		return nil
	}
	// Versions before 1.1.26 could note the part they skipped as counted.
	if err := eachFilePoint(ctx, f.path, start, before, forget); err != nil {
		return err
	}
	return f.readAsFirst(ctx, in, start, before)
}

// readAsFirst counts the records between two offsets as if they were the first of
// the file's own. The session's progress is already past them and stays.
func (f *fileScan) readAsFirst(ctx context.Context, in *rolloutInspection, start, end int64) error {
	session := f.cursor.SessionID
	progress, segment, _, err := f.store.GetSessionProgress(ctx, session)
	if err != nil {
		return err
	}
	accounting, err := f.store.SessionAccounting(ctx, session)
	if err != nil {
		return err
	}
	after := f.cursor
	f.cursor.Accounting, f.cursor.Cumulative, f.cursor.InheritedBaseline = store.AccountingState{}, in.Baseline, false
	f.cursor.TurnID, f.cursor.ContextTurn, f.cursor.LastEventID, f.cursor.Segment = "", "", "", 0
	f.cursor.Rewrite = store.RolloutRewrite{MetaAt: in.MetaAt}
	f.cursor.ServiceTier, f.cursor.SettingsModel = in.settingsBefore(start)
	if _, err := f.readRecords(ctx, start, end); err != nil {
		return err
	}
	f.cursor = after
	return f.store.PutSessionProgress(ctx, session, segment, progress, accounting)
}
