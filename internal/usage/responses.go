package usage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

type responseUsageRecord struct {
	ThreadID    string      `json:"thread_id"`
	TurnID      string      `json:"turn_id"`
	ResponseID  string      `json:"response_id"`
	Model       string      `json:"model"`
	Usage       tokenVector `json:"usage"`
	TurnUsage   tokenVector `json:"turn_token_usage"`
	ThreadUsage tokenVector `json:"thread_token_usage"`
}

func (s *Scanner) processResponse(ctx context.Context, env envelope, path, home string, meta model.SessionInfo, cursor *store.FileCursor, result *fileScanResult) error {
	var record responseUsageRecord
	if err := json.Unmarshal(env.Payload, &record); err != nil {
		return &recordError{err}
	}
	// session_id is a runtime identity; thread_id proves ownership of the
	// persisted conversation, including copied parent records in fork files.
	if record.ThreadID != "" && record.ThreadID != cursor.SessionID {
		return nil
	}
	// A request can report no usage at all; its record still names its turn
	// and carries the turn's running total.
	u, total := record.Usage.usage(), record.TurnUsage.usage()
	if record.ThreadID == "" || record.TurnID == "" || record.ResponseID == "" ||
		!validTokenUsage(u) || !validTokenUsage(total) || !total.MonotonicFrom(u) {
		return &recordError{fmt.Errorf("獨立請求用量缺少身分、分類或有效 turn_token_usage")}
	}
	at, err := parseTimestamp(env.Timestamp)
	if err != nil {
		return &recordError{err}
	}
	settleTimes(cursor, env.Timestamp)
	at = s.recordTime(cursor, record.TurnID, at)
	// The record names the turn it belongs to. A turn that opens with a
	// compaction writes this record and its token_count before its own
	// turn_context, so the record is the first sign of the new turn.
	enterTurn(cursor, record.TurnID)
	if err := s.applyThreadTier(ctx, home, cursor, record.TurnID, at); err != nil {
		return err
	}
	before, err := s.Store.TurnUsage(ctx, record.ThreadID, record.TurnID)
	if err != nil {
		return err
	}
	delta := total.Sub(before)
	threadReconciled := false
	if total.Total <= before.Total || !validTokenUsage(delta) {
		threadTotal := record.ThreadUsage.usage()
		if validTokenUsage(threadTotal) && !threadTotal.IsZero() {
			accounted := before
			// Some producers restart the thread counter when resuming an
			// existing thread, so older durable turns may precede its scope.
			// Try the persisted current-turn boundary first, then the full
			// durable thread boundary. Both require exact category equality.
			if !threadTotal.MonotonicFrom(accounted) || !threadTotal.Sub(accounted).Equal(u) {
				var queryErr error
				accounted, queryErr = s.Store.SessionUsage(ctx, record.ThreadID)
				if queryErr != nil {
					return queryErr
				}
				// A thread that opened on another thread's compacted context
				// counts on from that thread's counter, which it never used.
				if inherited := cursor.Rewrite.Inherited; inherited != nil &&
					(!threadTotal.MonotonicFrom(accounted) || !threadTotal.Sub(accounted).Equal(u)) {
					accounted = accounted.Add(*inherited)
				}
			}
			// Accept a reset only when every category at the independent
			// thread boundary proves exactly this request's contribution.
			// Late records already covered by a higher cumulative total do
			// not satisfy this equality and retain the duplicate behavior.
			if threadTotal.MonotonicFrom(accounted) && threadTotal.Sub(accounted).Equal(u) {
				delta = u
				threadReconciled = true
			}
		}
	}
	if !threadReconciled && total.Total > before.Total && !validTokenUsage(delta) {
		return &recordError{fmt.Errorf("獨立請求累計與已入帳分類衝突: current=(%s) accounted=(%s)", total, before)}
	}
	inserted, err := s.Store.RecordResponse(ctx, record.ThreadID, record.TurnID, record.ResponseID, u, total)
	if err != nil {
		return err
	} // Roll back the file transaction on identity conflicts.
	if !inserted || delta.IsZero() || (!threadReconciled && total.Total <= before.Total) {
		result.Duplicates++
		return nil
	}
	confidence := model.ConfidenceExact
	if !delta.Equal(u) {
		// A later cumulative record can recover a missing prefix, but its
		// original request timestamps/model boundaries are no longer known.
		confidence = model.ConfidenceGapFallback
		result.Warnings++
		if err := s.Store.AddWarning(ctx, "response_usage_gap", path,
			fmt.Sprintf("turn=%s：獨立請求累計補足 %d tokens，目前請求為 %d；缺失明細的時間歸屬不確定", record.TurnID, delta.Total, u.Total)); err != nil {
			return err
		}
	}
	event := s.fileEvent(cursor, meta, path, home)
	event.ID, event.SessionID, event.TurnID = responseEventID(record.ThreadID, record.ResponseID), record.ThreadID, record.TurnID
	event.Timestamp, event.Model = at, firstNonEmpty(record.Model, event.Model)
	event.Usage, event.Confidence = delta, confidence
	return s.insertEvent(ctx, event, path, result)
}

// responseEventID is the ledger identity of a request's usage record.
func responseEventID(thread, response string) string {
	return fmt.Sprintf("jsonl-response:%x", sha256.Sum256([]byte(thread+"\x00"+response)))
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

// Keep the legacy cursor in sync even when detailed records own this turn. A
// later legacy-only turn may resume the same session-wide cumulative counter.
func (s *Scanner) observeLegacyResponseTurn(ctx context.Context, info tokenInfo, path string, cursor *store.FileCursor, result *fileScanResult) error {
	last := info.Last.usage()
	if validTokenUsage(last) && !last.IsZero() {
		known, err := s.Store.ResponseUsageKnown(ctx, cursor.SessionID, cursor.TurnID, last)
		if err != nil {
			return err
		}
		if !known {
			result.Warnings++
			if err := s.Store.AddWarning(ctx, "response_usage_unmatched", path,
				fmt.Sprintf("turn=%s：舊通知含未比對的請求用量；保留獨立請求累計，可能缺少尾部明細", cursor.TurnID)); err != nil {
				return err
			}
		}
	}
	// The records counted this request; remember its state so that an undo
	// back to it is recognized as already counted.
	rawCurrent := info.Total.usage()
	if err := s.recordCounted(ctx, cursor, cursor.Cumulative, rawCurrent, last); err != nil {
		return err
	}
	if base, ok := requestOf(rawCurrent, last); ok && sessionScoped(cursor) {
		if err := s.Store.RecordSessionPoint(ctx, cursor.SessionID, base, model.TokenUsage{}); err != nil {
			return err
		}
	}
	cursor.Cumulative = info.Total.withMissingSubsets(cursor.Cumulative)
	cursor.LastEventID = ""
	result.Duplicates++
	return s.Store.PutSessionProgress(ctx, cursor.SessionID, cursor.Segment, cursor.Cumulative, cursor.Accounting)
}
