package store

import (
	"context"
	"database/sql"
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
	return fmt.Sprintf(pointFormat, tokenValues(usage)...)
}

const pointFormat = "%d,%d,%d,%d,%d,%d"

// CountedRequest is a request that was counted, by the state it ended at.
type CountedRequest struct{ State, Last model.TokenUsage }

// CountedRequests lists the requests of a session whose token counts were
// counted.
func (s *Store) CountedRequests(ctx context.Context, session string) ([]CountedRequest, error) {
	return sqlitedb.Collect(ctx, s.reader(), func(rows *sql.Rows, c *CountedRequest) error {
		var state, last string
		if err := rows.Scan(&state, &last); err != nil {
			return err
		}
		_, err := fmt.Sscanf(state, pointFormat, tokenDest(&c.State)...)
		if err == nil {
			_, err = fmt.Sscanf(last, pointFormat, tokenDest(&c.Last)...)
		}
		return err
	}, `SELECT point,last FROM session_points WHERE session_id=? AND last<>''`, session)
}

// TurnEvidence, EventEvidence and RequestEvidence spell a turn, an event and a
// request that ended at state as SessionEvidence does.
func TurnEvidence(turn string) string { return "turn " + turn }

func EventEvidence(id string) string { return "event " + id }

func RequestEvidence(state, last model.TokenUsage) string {
	return "request " + pointKey(state) + " " + pointKey(last)
}

// SessionEvidence is what the ledger has of a session that its files tell too:
// the requests counted, by their token counts and their records, the turns they
// were made in, and with the tokens of each the events of the token counts and
// of what a cut-off window left out.
func (s *Store) SessionEvidence(ctx context.Context, session string) (map[string]int64, error) {
	out := map[string]int64{}
	err := sqlitedb.Each(ctx, s.reader(), func(rows *sql.Rows) error {
		var evidence string
		var tokens int64
		err := rows.Scan(&evidence, &tokens)
		out[evidence] = tokens
		return err
	}, `SELECT 'request '||point||' '||last,0 FROM session_points WHERE session_id=?1 AND last<>''
		UNION ALL SELECT 'response '||response_id,0 FROM response_records WHERE session_id=?1
		UNION ALL SELECT DISTINCT 'turn '||turn_id,0 FROM usage_events WHERE provenance='session_jsonl' AND session_id=?1 AND turn_id<>''
		UNION ALL SELECT 'event '||id,total_tokens FROM usage_events WHERE provenance='session_jsonl' AND session_id=?1 AND (id LIKE 'jsonl:%' OR id LIKE 'jsonl-trimmed:%')`, session)
	return out, err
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
	if state.IsZero() || last.IsZero() {
		return false, nil // That is a state, or nothing at all.
	}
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

// HasSessionPoints reports whether any state of a session was counted.
func (s *Store) HasSessionPoints(ctx context.Context, sessionID string) (bool, error) {
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM session_points WHERE session_id=?`, sessionID)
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
