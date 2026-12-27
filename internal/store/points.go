package store

import (
	"context"
	"fmt"

	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

// Session points record the cumulative states of a session-wide counter whose
// usage is already in the ledger, so one conversation spread over several
// rollout files (resume, undo, restore checkpoint) is counted once per request
// whatever the order the files are read in.
//
// A row (point, last) means the request of size last that ended at point has
// been counted. A row (point, "") only says the usage up to point is accounted
// for. Both prove that point is a counted state of the session.

// pointKey is a state as a point spells it, "" for none.
func pointKey(usage model.TokenUsage) string {
	if usage.IsZero() {
		return ""
	}
	return fmt.Sprintf("%d,%d,%d,%d,%d,%d", usage.Input, usage.CachedInput, usage.CacheWriteInput,
		usage.Output, usage.ReasoningOutput, usage.Total)
}

// TurnEvidence and RequestEvidence spell a turn and a request that ended at
// state as SessionEvidence does.
func TurnEvidence(turn string) string { return "turn " + turn }

func RequestEvidence(state, last model.TokenUsage) string {
	return "request " + pointKey(state) + " " + pointKey(last)
}

// SessionEvidence is what the ledger has of a session that its files tell too:
// the requests counted, by their token counts and their records, and the turns
// they were made in.
func (s *Store) SessionEvidence(ctx context.Context, session string) ([]string, error) {
	return sqlitedb.Column[string](ctx, s.reader(), `SELECT 'request '||point||' '||last FROM session_points WHERE session_id=?1 AND last<>''
		UNION SELECT 'response '||response_id FROM response_records WHERE session_id=?1
		UNION SELECT 'turn '||turn_id FROM usage_events WHERE provenance='session_jsonl' AND session_id=?1 AND turn_id<>''`, session)
}

// RecordSessionPoint marks state as counted, and the request last that ended
// there when last is not zero.
func (s *Store) RecordSessionPoint(ctx context.Context, sessionID string, state, last model.TokenUsage) error {
	if sessionID == "" || state.IsZero() {
		return nil
	}
	_, err := s.writer().ExecContext(ctx, `INSERT OR IGNORE INTO session_points(session_id,point,last) VALUES(?,?,?)`,
		sessionID, pointKey(state), pointKey(last))
	return err
}

// SessionSnapshotKnown reports whether the request last ending at state was
// counted already.
func (s *Store) SessionSnapshotKnown(ctx context.Context, sessionID string, state, last model.TokenUsage) (bool, error) {
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM session_points WHERE session_id=? AND point=? AND last=?`,
		sessionID, pointKey(state), pointKey(last))
}

// SessionStateKnown reports whether the usage up to state was counted already.
func (s *Store) SessionStateKnown(ctx context.Context, sessionID string, state model.TokenUsage) (bool, error) {
	if state.IsZero() {
		return false, nil
	}
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM session_points WHERE session_id=? AND point=?`,
		sessionID, pointKey(state))
}

// SessionPointsBackfilled reports whether the points of a session's files
// read before this table existed have been recorded.
func (s *Store) SessionPointsBackfilled(ctx context.Context, sessionID string) (bool, error) {
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM session_point_backfills WHERE session_id=?`, sessionID)
}

func (s *Store) MarkSessionPointsBackfilled(ctx context.Context, sessionID string) error {
	_, err := s.writer().ExecContext(ctx, `INSERT OR IGNORE INTO session_point_backfills(session_id) VALUES(?)`, sessionID)
	return err
}
