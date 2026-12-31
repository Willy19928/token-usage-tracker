package store

import (
	"context"
	"database/sql"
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

// TurnResponses lists what the requests of a turn that have records used, the
// latest first.
func (s *Store) TurnResponses(ctx context.Context, session, turn string) ([]model.TokenUsage, error) {
	return sqlitedb.Collect(ctx, s.reader(), func(rows *sql.Rows, usage *model.TokenUsage) error {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		return json.Unmarshal(data, usage)
	}, `SELECT usage_json FROM response_records WHERE session_id=? AND turn_id=? ORDER BY rowid DESC`, session, turn)
}
