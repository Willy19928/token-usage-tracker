package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// processRecord follows the file's turns, models and tiers through a record at
// an offset, and counts the usage it reports.
func (f *fileScan) processRecord(ctx context.Context, line []byte, offset int64) error {
	var env envelope
	if err := json.Unmarshal(line, &env); err != nil {
		return &recordError{fmt.Errorf("損壞 JSON: %w", err)}
	}
	switch env.Type {
	case "session_meta":
		return f.sessionMeta(ctx, env, offset)
	case "turn_context":
		return f.turnContext(ctx, env)
	case "token_usage_record":
		f.cursor.Rewrite.Opening = false
		var record responseUsageRecord
		if err := json.Unmarshal(env.Payload, &record); err != nil {
			return &recordError{err}
		}
		return f.request(ctx, record, env.Timestamp)
	case "compacted":
		return f.compacted(ctx, env)
	case "event_msg":
		return f.event(ctx, env, offset)
	}
	return nil
}

func (f *fileScan) sessionMeta(ctx context.Context, env envelope, offset int64) error {
	cursor := &f.cursor
	var payload sessionMetaPayload
	if err := json.Unmarshal(env.Payload, &payload); err != nil {
		return &recordError{err}
	}
	thread := payload.thread()
	if cursor.SessionID == "" {
		cursor.SessionID = firstNonEmpty(thread, f.meta.SessionID)
		cursor.ForkedFromID = payload.ForkedFromID
	} else if thread != "" && thread != cursor.SessionID {
		// Fork rollouts can embed a copied parent session_meta after the
		// child's own metadata. Ownership is immutable per physical file.
		// If an implicit single-metadata fork later grows such a boundary,
		// discard its provisional interpretation and rebuild from the now
		// explicit replay boundary.
		if cursor.ReplayOffset == implicitForkReplayOffset &&
			(cursor.ForkedFromID == "" || thread == cursor.ForkedFromID) {
			return &RebuildRequiredError{Kind: "fork_replay_detected", Path: f.path,
				Detail: "單 metadata fork 後續補全了父對話串歷史重放邊界"}
		}
		return nil
	}
	if err := f.inheritSessionProgress(ctx); err != nil {
		return err
	}
	if offset == 0 {
		cursor.Rewrite = store.RolloutRewrite{MetaAt: env.Timestamp, Opening: true}
	}
	source := rawText(payload.Source)
	cursor.ProjectPath = firstNonEmpty(payload.Cwd, cursor.ProjectPath, f.meta.ProjectPath)
	cursor.Source = firstNonEmpty(payload.Originator, source, payload.ThreadSource, cursor.Source, f.meta.Source)
	cursor.AgentType = model.ClassifyAgent(cursor.Source, source, payload.ThreadSource, f.meta.ThreadSource)
	return f.recordOwner(ctx, payload)
}

func (f *fileScan) turnContext(ctx context.Context, env envelope) error {
	cursor := &f.cursor
	var payload turnContextPayload
	if err := json.Unmarshal(env.Payload, &payload); err != nil {
		return &recordError{err}
	}
	enterContext(cursor, payload)
	cursor.Model = firstNonEmpty(cursor.Model, f.meta.Model)
	cursor.ProjectPath = firstNonEmpty(payload.Cwd, cursor.ProjectPath, f.meta.ProjectPath)
	if payload.TurnID != "" && payload.Model != "" {
		corrected, err := f.store.ResolveUnknownTurnModel(ctx, cursor.SessionID, payload.TurnID, payload.Model)
		if err != nil {
			return err
		}
		f.result.Corrections += corrected
	}
	if tier := tierName(payload.ServiceTier); tier != "" && payload.TurnID != "" {
		if err := f.store.PutTurnModes(ctx, []store.TurnMode{{Home: f.home.path, SessionID: cursor.SessionID,
			TurnID: payload.TurnID, Mode: model.ModeFromTier(tier, modeTurnContext)}}); err != nil {
			return err
		}
	}
	at, _ := parseTimestamp(env.Timestamp)
	return f.applyThreadTier(ctx, payload.TurnID, recordTime(cursor, payload.TurnID, at))
}

func (f *fileScan) event(ctx context.Context, env envelope, offset int64) error {
	cursor := &f.cursor
	var payload eventPayload
	if err := json.Unmarshal(env.Payload, &payload); err != nil {
		return &recordError{err}
	}
	switch payload.Type {
	case "task_started", "task_complete", "turn_aborted":
		// The turn's start, once known, times the tier applied at it.
		if rewriteTurn(payload.TurnID) {
			return nil
		}
		if err := f.observeTurnTime(ctx, payload, env.Timestamp); err != nil || payload.Type != "task_started" {
			return err
		}
		enterTurn(cursor, payload.TurnID)
		f.began[payload.TurnID] = payload.StartedAt
		at, _ := parseTimestamp(env.Timestamp)
		return f.applyThreadTier(ctx, payload.TurnID, recordTime(cursor, payload.TurnID, at))
	case "thread_settings_applied":
		if payload.appliesTo(cursor.SessionID) {
			applySettings(cursor, payload.ThreadSettings)
		}
	case "token_count":
		return f.tokenCount(ctx, payload, env.Timestamp, offset)
	}
	return nil
}

// enterTurn moves the file to the turn a record names, if it names one. A
// turn can start, and a compaction opening it can write requests, before its
// own turn_context: until then the file's model is still the earlier turn's.
func enterTurn(cursor *store.FileCursor, turn string) {
	if turn == "" || rewriteTurn(turn) || turn == cursor.TurnID {
		return
	}
	cursor.ContextTurn = firstNonEmpty(cursor.ContextTurn, cursor.TurnID)
	cursor.TurnID = turn
}

// enterContext takes in a turn's own context.
func enterContext(cursor *store.FileCursor, context turnContextPayload) {
	enterTurn(cursor, context.TurnID)
	cursor.Model = firstNonEmpty(context.Model, cursor.Model)
	if context.TurnID != "" && context.Model != "" {
		cursor.ContextTurn = context.TurnID
	}
}

// applySettings takes in the settings applied to the file's thread. A model
// switch takes effect at the next turn, whose compaction can write requests
// before that turn's own turn_context.
func applySettings(cursor *store.FileCursor, settings *threadSettings) {
	cursor.Model = firstNonEmpty(cursor.Model, settings.Model)
	cursor.SettingsModel = firstNonEmpty(settings.Model, cursor.SettingsModel)
	cursor.ServiceTier = tierName(settings.ServiceTier)
}

// rewriteTurn reports a turn that Codex names itself when it rewrites a
// rollout, around the records of the turn it cut into.
func rewriteTurn(turn string) bool { return strings.HasPrefix(turn, "rollout-") }

// turnModel is the model serving the file's turn: its turn_context's, or for a
// turn that has none yet, the model last applied to the thread. A turn already
// running keeps its model even if the thread switched since.
func turnModel(cursor *store.FileCursor, meta model.SessionInfo) string {
	if cursor.TurnID != "" && cursor.ContextTurn != cursor.TurnID {
		return firstNonEmpty(cursor.SettingsModel, cursor.Model, meta.Model)
	}
	return firstNonEmpty(cursor.Model, meta.Model)
}

const (
	modeTurnContext    = "jsonl_turn_context"
	modeThreadSettings = "jsonl_thread_settings"
)

// applyThreadTier records the thread's applied service tier as the one its turn
// had last. Each request keeps the tier in effect at its own record
// (recordMode); the turn's tier reaches only requests read with none, and an
// explicit turn_context tier outranks both.
func (f *fileScan) applyThreadTier(ctx context.Context, turn string, at time.Time) error {
	applied := turnTier{turn, f.cursor.ServiceTier}
	if applied.tier == "" || turn == "" || f.cursor.SessionID == "" || applied == f.lastTurnMode {
		return nil
	}
	if err := f.store.PutTurnModes(ctx, []store.TurnMode{{Home: f.home.path, SessionID: f.cursor.SessionID, TurnID: turn,
		Mode: model.ModeFromTier(applied.tier, modeThreadSettings), Since: at}}); err != nil {
		return err
	}
	f.lastTurnMode = applied
	return nil
}

// recordMode is the mode the thread settings in effect at a record give its
// request. Without a tier in effect the request takes its turn's mode.
func recordMode(cursor *store.FileCursor) model.ServiceMode {
	if cursor.ServiceTier == "" {
		return model.ServiceMode{}
	}
	return model.ModeFromTier(cursor.ServiceTier, modeThreadSettings)
}

// fileEvent is an event with what the file has told so far about a request:
// whose it is, its turn, and the model and tier in effect.
func (f *fileScan) fileEvent() model.UsageEvent {
	cursor, meta := &f.cursor, f.meta
	return model.UsageEvent{
		ObservedAt:  f.now(),
		SessionID:   f.sessionID(),
		TurnID:      cursor.TurnID,
		Model:       turnModel(cursor, meta),
		Source:      firstNonEmpty(cursor.Source, meta.Source, meta.ThreadSource),
		AgentType:   firstNonEmpty(cursor.AgentType, meta.AgentType, "main"),
		ProjectPath: firstNonEmpty(cursor.ProjectPath, meta.ProjectPath),
		ThreadTitle: meta.Title,
		Provenance:  model.ProvenanceSessionJSONL,
		CodexHome:   f.home.path,
		ServiceMode: recordMode(cursor),
	}
}

// sessionID is the session the file's usage belongs to; a file that names none
// is one of its own.
func (f *fileScan) sessionID() string {
	return firstNonEmpty(f.cursor.SessionID, f.meta.SessionID, "unknown-"+hashBytes([]byte(f.path))[:12])
}

// insertEvent stores an event and counts it as new or as already known.
func (f *fileScan) insertEvent(ctx context.Context, event model.UsageEvent) error {
	inserted, err := f.store.InsertEvent(ctx, event, f.path)
	if err != nil {
		return err
	}
	if inserted {
		if f.result.EventsInserted == 0 || event.Timestamp.Before(f.earliest) {
			f.earliest = event.Timestamp
		}
		f.result.EventsInserted++
	} else {
		f.result.Duplicates++
	}
	return nil
}

// request counts a request's own usage record, written at.
func (f *fileScan) request(ctx context.Context, record responseUsageRecord, at string) error {
	cursor := &f.cursor
	// session_id is a runtime identity; thread_id proves ownership of the
	// persisted conversation, including copied parent records in fork files.
	if record.ThreadID != "" && record.ThreadID != cursor.SessionID {
		return nil
	}
	// A request can report no usage at all; its record still names its turn
	// and carries the turn's running total.
	u, total := record.Usage.usage(), record.TurnUsage.usage()
	if record.ThreadID == "" || record.TurnID == "" || record.ResponseID == "" ||
		!u.Consistent() || !total.Consistent() || !total.MonotonicFrom(u) {
		return &recordError{errors.New("獨立請求用量缺少身分、分類或有效 turn_token_usage")}
	}
	when, err := parseTimestamp(at)
	if err != nil {
		return &recordError{err}
	}
	settleTimes(cursor, at)
	written := f.written(record.TurnID, when)
	when = recordTime(cursor, record.TurnID, when)
	// The record names the turn it belongs to. A turn that opens with a
	// compaction writes this record and its token_count before its own
	// turn_context, so the record is the first sign of the new turn.
	enterTurn(cursor, record.TurnID)
	if err := f.applyThreadTier(ctx, record.TurnID, when); err != nil {
		return err
	}
	before, err := f.store.TurnUsage(ctx, record.ThreadID, record.TurnID)
	if err != nil {
		return err
	}
	delta, reconciled := total.Sub(before), false
	if total.Total <= before.Total || !delta.Consistent() {
		if reconciled, err = f.threadProves(ctx, u, record.ThreadUsage.usage(), before); err != nil {
			return err
		}
		if reconciled {
			delta = u
		} else if total.Total > before.Total {
			return &recordError{fmt.Errorf("獨立請求累計與已入帳分類衝突: current=(%s) accounted=(%s)", total, before)}
		}
	}
	// An identity conflict rolls back the file's transaction.
	inserted, err := f.store.RecordResponse(ctx, record.ThreadID, record.TurnID, record.ResponseID, u, total)
	if err != nil {
		return err
	}
	if inserted {
		if err := f.checkPlace(ctx, written); err != nil {
			return err
		}
	}
	if !inserted || delta.IsZero() || (!reconciled && total.Total <= before.Total) {
		f.result.Duplicates++
		return nil
	}
	confidence := model.ConfidenceExact
	if !delta.Equal(u) {
		// A later cumulative record can recover a missing prefix, but its
		// original request timestamps/model boundaries are no longer known.
		confidence = model.ConfidenceGapFallback
		if err := f.warn(ctx, "response_usage_gap",
			"turn=%s：獨立請求累計補足 %d tokens，目前請求為 %d；缺失明細的時間歸屬不確定", record.TurnID, delta.Total, u.Total); err != nil {
			return err
		}
	}
	event := f.fileEvent()
	event.ID, event.SessionID, event.TurnID = responseEventID(record.ThreadID, record.ResponseID), record.ThreadID, record.TurnID
	event.Timestamp, event.Model = when, firstNonEmpty(record.Model, event.Model)
	event.Usage, event.Confidence = delta, confidence
	return f.insertEvent(ctx, event)
}

// threadProves reports whether the thread's counter shows that a request whose
// turn counter went back, or does not fit what was counted, is u more than what
// was. It accepts a reset only when every category at the independent thread
// boundary proves exactly this request's contribution. Late records already
// covered by a higher cumulative total do not satisfy this equality and retain
// the duplicate behavior.
func (f *fileScan) threadProves(ctx context.Context, u, thread, turn model.TokenUsage) (bool, error) {
	if !thread.Consistent() || thread.IsZero() {
		return false, nil
	}
	proves := func(accounted model.TokenUsage) bool {
		return thread.MonotonicFrom(accounted) && thread.Sub(accounted).Equal(u)
	}
	// Some producers restart the thread counter when resuming an
	// existing thread, so older durable turns may precede its scope.
	// Try the persisted current-turn boundary first, then the full
	// durable thread boundary. Both require exact category equality.
	if proves(turn) {
		return true, nil
	}
	session, err := f.store.SessionUsage(ctx, f.cursor.SessionID)
	if err != nil || proves(session) {
		return err == nil, err
	}
	// A thread that opened on another thread's compacted context
	// counts on from that thread's counter, which it never used.
	inherited := f.cursor.Rewrite.Inherited
	return inherited != nil && proves(session.Add(*inherited)), nil
}

// responseEventID is the ledger identity of a request's usage record.
func responseEventID(thread, response string) string {
	return "jsonl-response:" + hashBytes([]byte(thread+"\x00"+response))
}

// compacted counts the compaction request a compacted record embeds.
// A normal rollout writes the same record just before it, so the response
// identity keeps it from counting twice. A rollout Codex rewrote to start at a
// later window has lost that earlier line, and this copy is the only one.
func (f *fileScan) compacted(ctx context.Context, env envelope) error {
	cursor := &f.cursor
	var payload compactedPayload
	if err := json.Unmarshal(env.Payload, &payload); err != nil {
		return &recordError{err}
	}
	opening, record := cursor.Rewrite.Opening, payload.Record
	cursor.Rewrite.Opening = false
	foreign := record.foreignTo(cursor.SessionID)
	if cursor.Model == "" {
		// The rewrite puts this record before the turn's own settings.
		cursor.Model = payload.previousModel()
	}
	if foreign {
		// A thread that opens on another thread's compacted context (a new
		// guardian takes over its predecessor's) first repeats that thread's
		// counter, which the other thread's own rollout counted.
		if base, ok := record.inheritedBase(); ok && opening {
			// Its own thread counter goes on from there, also past a turn
			// counter that restarts.
			cursor.Rewrite.Inherited = &base
			if cursor.Cumulative.IsZero() {
				cursor.Cumulative, cursor.InheritedBaseline = base, true
			}
		}
		return nil
	}
	if opening && payload.WindowNumber > 1 {
		cursor.Rewrite.Rewritten, cursor.Rewrite.Window = true, payload.WindowNumber
	}
	settleTimes(cursor, env.Timestamp)
	if record == nil || record.ResponseID == "" {
		return nil
	}
	if known, err := f.store.ResponseRecorded(ctx, cursor.SessionID, record.ResponseID); err != nil {
		return err
	} else if known {
		f.result.Duplicates++
		return nil
	}
	if opening && cursor.Rewrite.Rewritten && record.ThreadID == cursor.SessionID {
		// The thread total before this compaction includes the compaction of
		// the window that was cut off, which no token count of this file has.
		// Another file can tell part of it by now that the ledger had from here.
		accounted, err := f.store.SessionUsage(ctx, cursor.SessionID)
		if err != nil {
			return err
		}
		_, had := f.had[store.EventEvidence(trimmedEventID(cursor.SessionID, record.ResponseID))]
		thread, before := record.ThreadUsage.usage(), accounted.Add(record.Usage.usage())
		if (accounted.IsZero() || had) && thread.Consistent() && thread.MonotonicFrom(before) && !thread.Equal(before) {
			trimmed := thread.Sub(before)
			cursor.Rewrite.Trimmed, cursor.Rewrite.TrimmedID = &trimmed, record.ResponseID
		}
	}
	// The record belongs to the turn it names, but the file's turn and token
	// counter stay where they are: the first token count may still follow.
	turn, contextTurn := cursor.TurnID, cursor.ContextTurn
	err := f.request(ctx, *record, env.Timestamp)
	cursor.TurnID, cursor.ContextTurn = turn, contextTurn
	return err
}
