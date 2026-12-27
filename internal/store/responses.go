package store

import (
	"context"
	"encoding/json"
	"fmt"

	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

// Response records persist identity independently of the ledger: an overlapping
// record may confirm already-ingested legacy usage without inserting an event.
func (s *Store) RecordResponse(ctx context.Context, session, turn, response string, usage, cumulative model.TokenUsage) (bool, error) {
	recorded, same, err := s.ResponseMatches(ctx, session, turn, response, usage, cumulative)
	if err != nil || recorded {
		if err == nil && !same {
			err = fmt.Errorf("response_id %q has conflicting usage", response)
		}
		return false, err
	}
	_, err = s.writer().ExecContext(ctx, `INSERT INTO response_records(session_id,turn_id,response_id,usage_json,cumulative_json) VALUES(?,?,?,?,?)`,
		session, turn, response, usageJSON(usage), usageJSON(cumulative))
	return err == nil, err
}

func usageJSON(usage model.TokenUsage) string {
	data, _ := json.Marshal(usage)
	return string(data)
}

// ResponseMatches reports whether a response identity is recorded, and
// whether with exactly this turn, usage and turn total.
func (s *Store) ResponseMatches(ctx context.Context, session, turn, response string, usage, cumulative model.TokenUsage) (recorded, same bool, err error) {
	recorded, err = sqlitedb.Row(ctx, s.reader(), []any{&same}, `SELECT turn_id=? AND usage_json=? AND cumulative_json=? FROM response_records WHERE session_id=? AND response_id=?`,
		turn, usageJSON(usage), usageJSON(cumulative), session, response)
	return recorded, same, err
}

// ResponseRecorded reports whether a response identity is already recorded.
func (s *Store) ResponseRecorded(ctx context.Context, session, response string) (bool, error) {
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM response_records WHERE session_id=? AND response_id=?`, session, response)
}

// SessionResponses lists the requests recorded of a session, sorted.
func (s *Store) SessionResponses(ctx context.Context, session string) ([]string, error) {
	return sqlitedb.Column[string](ctx, s.reader(), `SELECT response_id FROM response_records WHERE session_id=? ORDER BY response_id`, session)
}

// LastResponse is the request of the session recorded last, "" when none is.
func (s *Store) LastResponse(ctx context.Context, session string) (response string, err error) {
	_, err = sqlitedb.Row(ctx, s.reader(), []any{&response},
		`SELECT response_id FROM response_records WHERE session_id=? ORDER BY rowid DESC LIMIT 1`, session)
	return response, err
}

// ResponseTurn reports whether a turn has request records.
func (s *Store) ResponseTurn(ctx context.Context, session, turn string) (bool, error) {
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM response_records WHERE session_id=? AND turn_id=?`, session, turn)
}

// ResponseUsageKnown reports whether a request of the turn has this usage.
func (s *Store) ResponseUsageKnown(ctx context.Context, session, turn string, usage model.TokenUsage) (bool, error) {
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM response_records WHERE session_id=? AND turn_id=? AND usage_json=?`, session, turn, usageJSON(usage))
}
