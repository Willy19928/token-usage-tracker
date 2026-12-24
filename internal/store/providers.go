package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"

	"modernc.org/sqlite"

	"tokenusage/internal/pricing"
)

// Billing splits Codex usage into subscription and API requests. Each
// response's rate limits name the ChatGPT plan it was served under; a
// response whose rate limits name no plan was billed through an API (a relay
// or an API key). Turns record what their responses named in turn_plans: the
// plan, or "-" for none. Requests of turns without rate limits fall back to
// the session's provider and the model name: Codex records the provider a
// session was started with ("openai", or the id of a configured provider such
// as a relay), and relays name models with routing parts.
const relaySessionsSQL = `SELECT session_id FROM sessions WHERE lower(model_provider) NOT IN ('','openai')`

const planUnset = "-"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("tu_relay_model", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		name, _ := args[0].(string)
		if pricing.CodexRelayName(name) {
			return int64(1), nil
		}
		return int64(0), nil
	})
}

// Version 2 reads every rollout's metadata once more: a rebuild by earlier
// versions emptied the sessions but kept the marks of files whose provider
// was read, and a fork's first read skipped its own metadata, so forks rebuilt
// then lost their provider for good.
const providerBackfillVersion = "2"

// Version 2 reads every rollout's turn plans once more: earlier versions took
// a subscription's review agent, whose rate limits name no plan beside the
// plan's windows, for an API request. Version 3 reads them again as the live
// scan does: a request record moves the file to its turn, and a token count
// with no usage names no plan. Version 4 reads them again because a turn's
// start moves the file to it too: a compaction's token count can follow
// before the turn's own context. Version 5 reads them again from a fork's
// first turn on, and without the turns a rewrite adds. Version 6 drops the
// plans a fork was given for its parent's turns.
const planBackfillVersion = "6"

func migrateProviders(ctx context.Context, tx *sql.Tx) error {
	if err := execMigration(ctx, tx,
		`ALTER TABLE sessions ADD COLUMN model_provider TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS provider_backfills(path TEXT PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS turn_plans(session_id TEXT NOT NULL, turn_id TEXT NOT NULL, plan TEXT NOT NULL, PRIMARY KEY(session_id,turn_id))`,
		`CREATE TABLE IF NOT EXISTS plan_backfills(path TEXT PRIMARY KEY)`,
	); err != nil {
		return err
	}
	if err := resetBackfills(ctx, tx, "provider_backfill_version", providerBackfillVersion, "provider_backfills"); err != nil {
		return err
	}
	return resetBackfills(ctx, tx, "plan_backfill_version", planBackfillVersion, "plan_backfills")
}

// resetBackfills forgets which files a backfill checked when its version
// changed, so each is read again.
func resetBackfills(ctx context.Context, tx *sql.Tx, key, version, table string) error {
	var saved string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, key).Scan(&saved)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if saved == version {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, version)
	return err
}

// billingWhere restricts events to subscription or API requests.
func billingWhere(billing, alias string) string {
	api := "COALESCE((SELECT p.plan='" + planUnset + "' FROM turn_plans p WHERE p.session_id=" + alias + ".session_id AND p.turn_id=" + alias + ".turn_id)," +
		"(" + alias + ".session_id IN (" + relaySessionsSQL + ") OR tu_relay_model(" + alias + ".model)=1))"
	switch billing {
	case "subscription":
		return api + "=0"
	case "api":
		return api + "=1"
	}
	return ""
}

// PutModelProvider records the model provider a session's metadata names.
func (s *Store) PutModelProvider(ctx context.Context, id, provider string) error {
	provider = strings.TrimSpace(provider)
	if id == "" || provider == "" {
		return nil
	}
	_, err := s.writer().ExecContext(ctx, `UPDATE sessions SET model_provider=? WHERE session_id=? AND model_provider<>?`, provider, id, provider)
	return err
}

func (s *Store) ProviderChecked(ctx context.Context, path string) (bool, error) {
	var count int
	err := s.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM provider_backfills WHERE path=?`, path).Scan(&count)
	return count > 0, err
}

func (s *Store) MarkProviderChecked(ctx context.Context, path string) error {
	_, err := s.writer().ExecContext(ctx, `INSERT OR IGNORE INTO provider_backfills VALUES(?)`, path)
	return err
}

// TurnPlan is the plan a turn's responses named: a plan name, or "" when the
// rate limits named none.
type TurnPlan struct {
	SessionID, TurnID, Plan string
}

// PutTurnPlans records turn plans. A named plan wins over none, so a turn
// that ever named its plan counts as a subscription turn.
func (s *Store) PutTurnPlans(ctx context.Context, items []TurnPlan) error {
	return s.ReplaceTurnPlans(ctx, "", nil, items)
}

// ReplaceTurnPlans records turn plans after dropping the "no plan" recorded
// for the given turns of a session, which were read again in full.
func (s *Store) ReplaceTurnPlans(ctx context.Context, session string, turns []string, items []TurnPlan) error {
	if len(items) == 0 && len(turns) == 0 {
		return nil
	}
	tx, commit, rollback, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer rollback()
	for _, turn := range turns {
		if _, err := tx.ExecContext(ctx, `DELETE FROM turn_plans WHERE session_id=? AND turn_id=? AND plan='`+planUnset+`'`, session, turn); err != nil {
			return err
		}
	}
	for _, item := range items {
		if item.SessionID == "" || item.TurnID == "" {
			continue
		}
		plan := strings.TrimSpace(item.Plan)
		if plan == "" {
			plan = planUnset
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO turn_plans VALUES(?,?,?)
			ON CONFLICT(session_id,turn_id) DO UPDATE SET plan=excluded.plan
			WHERE turn_plans.plan='`+planUnset+`' AND excluded.plan<>'`+planUnset+`'`, item.SessionID, item.TurnID, plan); err != nil {
			return err
		}
	}
	return commit()
}

// DeleteTurnPlans removes the plans of turns that are not the session's own.
func (s *Store) DeleteTurnPlans(ctx context.Context, session string, turns map[string]bool) error {
	for turn := range turns {
		if _, err := s.writer().ExecContext(ctx, `DELETE FROM turn_plans WHERE session_id=? AND turn_id=?`, session, turn); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) PlanFileChecked(ctx context.Context, path string) (bool, error) {
	var count int
	err := s.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_backfills WHERE path=?`, path).Scan(&count)
	return count > 0, err
}

func (s *Store) MarkPlanFileChecked(ctx context.Context, path string) error {
	_, err := s.writer().ExecContext(ctx, `INSERT OR IGNORE INTO plan_backfills VALUES(?)`, path)
	return err
}
