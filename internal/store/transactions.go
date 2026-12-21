package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"tokenusage/internal/model"
)

type database interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Store) writer() database {
	if s.tx != nil {
		return s.tx
	}
	return s.db
}

// ResolveUnknownTurnModel handles context metadata arriving after a response.
// Explicit identities are required; known models and other turns stay intact.
func (s *Store) ResolveUnknownTurnModel(ctx context.Context, sessionID, turnID, modelName string) (int64, error) {
	modelName = strings.TrimSpace(modelName)
	if sessionID == "" || turnID == "" || modelName == "" {
		return 0, nil
	}
	result, err := s.writer().ExecContext(ctx, `UPDATE usage_events SET model=?
		WHERE session_id=? AND turn_id=? AND model='' AND provenance='session_jsonl' AND source<>'legacy_tracker_import'`,
		modelName, sessionID, turnID)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// beginWrite reuses the file transaction when an operation has several writes.
func (s *Store) beginWrite(ctx context.Context) (database, func() error, func(), error) {
	if s.tx != nil {
		return s.tx, func() error { return nil }, func() {}, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	return tx, tx.Commit, func() { _ = tx.Rollback() }, nil
}

// Ingest serializes cursor reads across processes with BEGIN IMMEDIATE. Events,
// classification corrections, turn modes, progress and file offsets commit as
// one unit. A failed file can be retried without losing or duplicating usage.
func (s *Store) Ingest(ctx context.Context, fn func(*Store) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	bound := &Store{db: s.db, tx: tx, path: s.path, machine: s.machine, location: s.location}
	if err = fn(bound); err != nil {
		return err
	}
	return tx.Commit()
}

// ReadSnapshot keeps rows, costs and their revision in the same WAL snapshot.
func (s *Store) ReadSnapshot(ctx context.Context, fn func(*Store) error) error {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(&Store{db: s.db, tx: tx, path: s.path, machine: s.machine, location: s.location})
}

func (s *Store) DataRevision(ctx context.Context) (uint64, error) {
	var revision uint64
	err := s.reader().QueryRowContext(ctx, `SELECT value FROM meta WHERE key='data_revision'`).Scan(&revision)
	return revision, err
}

func (s *Store) SessionAccounting(ctx context.Context, sessionID string) (AccountingState, error) {
	var raw string
	err := s.reader().QueryRowContext(ctx, `SELECT accounting_json FROM session_cursors WHERE session_id=?`, sessionID).Scan(&raw)
	if err == sql.ErrNoRows {
		return AccountingState{}, nil
	}
	if err != nil {
		return AccountingState{}, err
	}
	var state AccountingState
	err = json.Unmarshal([]byte(raw), &state)
	return state, err
}

func (s *Store) TurnUsage(ctx context.Context, sessionID, turnID string) (model.TokenUsage, error) {
	return s.turnUsage(ctx, sessionID, turnID, "")
}

func (s *Store) LegacyTurnUsage(ctx context.Context, sessionID, turnID string) (model.TokenUsage, error) {
	return s.turnUsage(ctx, sessionID, turnID, " AND id NOT LIKE 'jsonl-response:%'")
}

func (s *Store) turnUsage(ctx context.Context, sessionID, turnID, extra string) (model.TokenUsage, error) {
	var usage model.TokenUsage
	err := s.reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(input_tokens),0),COALESCE(SUM(cached_input_tokens),0),
		COALESCE(SUM(cache_write_input_tokens),0),COALESCE(SUM(output_tokens),0),COALESCE(SUM(reasoning_output_tokens),0),COALESCE(SUM(total_tokens),0)
		FROM usage_events WHERE provenance='session_jsonl' AND session_id=? AND turn_id=?`+extra, sessionID, turnID).Scan(
		&usage.Input, &usage.CachedInput, &usage.CacheWriteInput, &usage.Output, &usage.ReasoningOutput, &usage.Total)
	return usage, err
}

// SessionUsage verifies a thread-wide cumulative boundary when a producer
// restarts turn_token_usage without assigning a new turn identity.
func (s *Store) SessionUsage(ctx context.Context, sessionID string) (model.TokenUsage, error) {
	var usage model.TokenUsage
	err := s.reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(input_tokens),0),COALESCE(SUM(cached_input_tokens),0),
		COALESCE(SUM(cache_write_input_tokens),0),COALESCE(SUM(output_tokens),0),COALESCE(SUM(reasoning_output_tokens),0),COALESCE(SUM(total_tokens),0)
		FROM usage_events WHERE provenance='session_jsonl' AND session_id=?`, sessionID).Scan(
		&usage.Input, &usage.CachedInput, &usage.CacheWriteInput, &usage.Output, &usage.ReasoningOutput, &usage.Total)
	return usage, err
}

func migrateAccounting(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 9 {
		if err := execMigration(ctx, tx,
			`ALTER TABLE usage_events ADD COLUMN hour_start INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE file_cursors ADD COLUMN accounting_json TEXT NOT NULL DEFAULT '{}'`,
			`ALTER TABLE session_cursors ADD COLUMN accounting_json TEXT NOT NULL DEFAULT '{}'`,
		); err != nil {
			return err
		}
		// Preserve existing history. Only newly read records use the new parser;
		// an explicit scan --rebuild can recalculate retained source files.
		if version > 0 {
			for _, table := range []string{"file_cursors", "session_cursors"} {
				if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET accounting_json='{"legacy_history":true}'`); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO meta VALUES('accounting_upgrade_note','v2.6.0 preserves existing history; scan --rebuild explicitly recalculates retained JSONL sources')`); err != nil {
				return err
			}
		}
	}
	if version == 9 {
		var hasHistory bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_events WHERE provenance='session_jsonl')`).Scan(&hasHistory); err != nil {
			return err
		}
		if hasHistory {
			// v2.6.0-v2.6.2 could repeat an entire cumulative baseline after a
			// turn change. New parser code cannot correct those existing deltas.
			// Keep the ledger and cursors until an explicit rebuild is requested,
			// and expose the issue before any background scan has run.
			reason := "v2.6.0–v2.6.2 可能在新 Turn 重複累計歷史用量。現有統計已保留；請先備份並核對原始 JSONL，再確認重建以修正。已刪除原始檔案的歷史無法透過重建恢復。"
			if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value`, historicalRebuildReasonKey, reason); err != nil {
				return err
			}
			if err := (&Store{tx: tx}).AddWarning(ctx, "schema_upgrade_rebuild", "", reason); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO meta VALUES('data_revision','1')`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_events_provenance_session_turn ON usage_events(provenance,session_id,turn_id)`); err != nil {
		return err
	}
	// turn_plans decides which requests the billing filter keeps.
	for _, table := range []string{"usage_events", "sessions", "turn_plans"} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			if _, err := tx.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS revision_`+table+`_`+op+` AFTER `+op+` ON `+table+` BEGIN UPDATE meta SET value=CAST(value AS INTEGER)+1 WHERE key='data_revision'; END`); err != nil {
				return err
			}
		}
	}
	return migrateUsageHours(ctx, tx)
}

// migrateUsageHours counts the changes to each hour's usage, so a total of an
// earlier time stays known to be right while new usage is written. The
// triggers add a missing hour without a conflict clause: the one of the
// statement that fired the trigger would replace it.
func migrateUsageHours(ctx context.Context, tx *sql.Tx) error {
	statements := []string{`CREATE TABLE IF NOT EXISTS usage_hours(hour INTEGER PRIMARY KEY, revision INTEGER NOT NULL)`}
	trigger := func(name, event, hours string) {
		statements = append(statements, `CREATE TRIGGER IF NOT EXISTS hours_`+name+` AFTER `+event+` BEGIN
			INSERT INTO usage_hours SELECT DISTINCT hour,0 FROM (`+hours+`) WHERE hour NOT IN (SELECT hour FROM usage_hours);
			UPDATE usage_hours SET revision=revision+1 WHERE hour IN (`+hours+`); END`)
	}
	trigger("event_insert", `INSERT ON usage_events`, `SELECT NEW.usage_at/3600 AS hour`)
	trigger("event_delete", `DELETE ON usage_events`, `SELECT OLD.usage_at/3600 AS hour`)
	trigger("event_update", `UPDATE ON usage_events`, `SELECT OLD.usage_at/3600 AS hour UNION SELECT NEW.usage_at/3600`)
	// Billing depends on the turn's plan and the session's provider.
	turn := func(row string) string {
		return `SELECT usage_at/3600 AS hour FROM usage_events WHERE session_id=` + row + `.session_id AND turn_id=` + row + `.turn_id`
	}
	trigger("plan_insert", `INSERT ON turn_plans`, turn("NEW"))
	trigger("plan_delete", `DELETE ON turn_plans`, turn("OLD"))
	trigger("plan_update", `UPDATE OF plan ON turn_plans`, turn("NEW"))
	provider := func(row string) string {
		return `SELECT usage_at/3600 AS hour FROM usage_events WHERE session_id=` + row + `.session_id`
	}
	trigger("session_insert", `INSERT ON sessions WHEN lower(NEW.model_provider) NOT IN ('','openai')`, provider("NEW"))
	trigger("session_delete", `DELETE ON sessions WHEN lower(OLD.model_provider) NOT IN ('','openai')`, provider("OLD"))
	trigger("session_update", `UPDATE OF model_provider ON sessions WHEN NEW.model_provider<>OLD.model_provider`, provider("NEW"))
	return execMigration(ctx, tx, statements...)
}

// UsageRevision changes whenever the usage recorded in the hours of
// [since, until) does.
func (s *Store) UsageRevision(ctx context.Context, since, until time.Time) (uint64, error) {
	var revision uint64
	err := s.reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(revision),0) FROM usage_hours WHERE hour BETWEEN ? AND ?`,
		since.Unix()/3600, until.Unix()/3600).Scan(&revision)
	return revision, err
}
