package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"tokenusage/internal/sqlitedb"
)

// schemaVersion is the schema every release has had since 1.0.0. What later
// releases added is laterColumns, laterTables and their triggers, which are
// told by what the database holds.
const schemaVersion = 11

// baseSchema is the schema of 1.0.0.
var baseSchema = []string{
	`CREATE TABLE IF NOT EXISTS meta (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS sessions (
		session_id TEXT PRIMARY KEY,
		rollout_path TEXT NOT NULL DEFAULT '',
		codex_home TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL DEFAULT '',
		project_path TEXT NOT NULL DEFAULT '',
		model TEXT NOT NULL DEFAULT '',
		source TEXT NOT NULL DEFAULT '',
		thread_source TEXT NOT NULL DEFAULT '',
		agent_type TEXT NOT NULL DEFAULT 'main',
		cli_version TEXT NOT NULL DEFAULT '',
		tokens_used INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL DEFAULT 0,
		archived INTEGER NOT NULL DEFAULT 0,
		parent_session_id TEXT NOT NULL DEFAULT '',
		forked_from_id TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_session_id)`,
	`CREATE TABLE IF NOT EXISTS usage_events (
		id TEXT PRIMARY KEY,
		usage_at INTEGER NOT NULL DEFAULT 0,
		local_date TEXT NOT NULL DEFAULT '',
		local_hour TEXT NOT NULL DEFAULT '',
		segment INTEGER NOT NULL DEFAULT 0,
		observed_at INTEGER NOT NULL,
		machine_id TEXT NOT NULL,
		session_id TEXT NOT NULL DEFAULT '',
		turn_id TEXT NOT NULL DEFAULT '',
		model TEXT NOT NULL DEFAULT '',
		source TEXT NOT NULL DEFAULT '',
		agent_type TEXT NOT NULL DEFAULT 'main',
		project_path TEXT NOT NULL DEFAULT '',
		thread_title TEXT NOT NULL DEFAULT '',
		input_tokens INTEGER NOT NULL DEFAULT 0,
		cached_input_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_input_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		reasoning_output_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER NOT NULL DEFAULT 0,
		provenance TEXT NOT NULL,
		confidence TEXT NOT NULL,
		codex_home TEXT NOT NULL DEFAULT '',
		origin_path TEXT NOT NULL DEFAULT '',
		service_mode TEXT NOT NULL DEFAULT 'unknown',
		service_tier TEXT NOT NULL DEFAULT '',
		mode_source TEXT NOT NULL DEFAULT 'unavailable',
		hour_start INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE INDEX IF NOT EXISTS idx_events_usage_at ON usage_events(usage_at)`,
	`CREATE INDEX IF NOT EXISTS idx_events_session ON usage_events(session_id)`,
	`CREATE INDEX IF NOT EXISTS idx_events_turn_mode ON usage_events(session_id,turn_id,codex_home)`,
	`CREATE INDEX IF NOT EXISTS idx_events_provenance ON usage_events(provenance)`,
	`CREATE INDEX IF NOT EXISTS idx_events_provenance_local_date ON usage_events(provenance,local_date)`,
	`CREATE INDEX IF NOT EXISTS idx_events_provenance_usage_at ON usage_events(provenance,usage_at)`,
	`CREATE INDEX IF NOT EXISTS idx_events_provenance_session_usage ON usage_events(provenance,session_id,usage_at)`,
	`CREATE INDEX IF NOT EXISTS idx_events_provenance_session_turn ON usage_events(provenance,session_id,turn_id)`,
	`CREATE TABLE IF NOT EXISTS response_records (
		session_id TEXT NOT NULL,
		turn_id TEXT NOT NULL,
		response_id TEXT NOT NULL,
		usage_json TEXT NOT NULL,
		cumulative_json TEXT NOT NULL,
		PRIMARY KEY(session_id,response_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_response_turn ON response_records(session_id,turn_id)`,
	`CREATE TABLE IF NOT EXISTS file_cursors (
		path TEXT PRIMARY KEY,
		codex_home TEXT NOT NULL,
		size INTEGER NOT NULL DEFAULT 0,
		modified_nanos INTEGER NOT NULL DEFAULT 0,
		offset INTEGER NOT NULL DEFAULT 0,
		session_id TEXT NOT NULL DEFAULT '',
		forked_from_id TEXT NOT NULL DEFAULT '',
		replay_offset INTEGER NOT NULL DEFAULT 0,
		model TEXT NOT NULL DEFAULT '',
		turn_id TEXT NOT NULL DEFAULT '',
		project_path TEXT NOT NULL DEFAULT '',
		source TEXT NOT NULL DEFAULT '',
		agent_type TEXT NOT NULL DEFAULT 'main',
		segment INTEGER NOT NULL DEFAULT 0,
		prefix_hash TEXT NOT NULL DEFAULT '',
		last_event_id TEXT NOT NULL DEFAULT '',
		cumulative_json TEXT NOT NULL DEFAULT '{}',
		accounting_json TEXT NOT NULL DEFAULT '{}'
	)`,
	`CREATE TABLE IF NOT EXISTS session_cursors (
		session_id TEXT PRIMARY KEY,
		segment INTEGER NOT NULL DEFAULT 0,
		cumulative_json TEXT NOT NULL DEFAULT '{}',
		updated_at INTEGER NOT NULL DEFAULT 0,
		accounting_json TEXT NOT NULL DEFAULT '{}'
	)`,
	`CREATE TABLE IF NOT EXISTS turn_service_modes (
		codex_home TEXT NOT NULL, session_id TEXT NOT NULL, turn_id TEXT NOT NULL,
		service_mode TEXT NOT NULL, service_tier TEXT NOT NULL, mode_source TEXT NOT NULL,
		PRIMARY KEY(codex_home,session_id,turn_id)
	)`,
	`CREATE TABLE IF NOT EXISTS diagnostic_cursors (
		path TEXT PRIMARY KEY,
		last_id INTEGER NOT NULL DEFAULT 0,
		last_ts INTEGER NOT NULL DEFAULT 0,
		target_id INTEGER NOT NULL DEFAULT 0,
		state TEXT NOT NULL DEFAULT 'pending'
	)`,
	`CREATE TABLE IF NOT EXISTS mode_file_backfills (path TEXT PRIMARY KEY)`,
	`CREATE TABLE IF NOT EXISTS relationship_backfills (path TEXT PRIMARY KEY)`,
	`CREATE TABLE IF NOT EXISTS warnings (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at INTEGER NOT NULL,
		first_seen INTEGER NOT NULL DEFAULT 0,
		occurrences INTEGER NOT NULL DEFAULT 1,
		kind TEXT NOT NULL,
		path TEXT NOT NULL DEFAULT '',
		detail TEXT NOT NULL,
		fingerprint TEXT NOT NULL UNIQUE
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_warnings_kind_path ON warnings(kind,path)`,
	`CREATE TABLE IF NOT EXISTS scan_state (
		codex_home TEXT PRIMARY KEY,
		last_scan INTEGER NOT NULL DEFAULT 0,
		state_db TEXT NOT NULL DEFAULT '',
		files_scanned INTEGER NOT NULL DEFAULT 0,
		warning TEXT NOT NULL DEFAULT ''
	)`,
}

// laterColumns are the columns releases after 1.0.0 added.
var laterColumns = []struct{ table, column, definition string }{
	{"sessions", "model_provider", "TEXT NOT NULL DEFAULT ''"},
	{"file_cursors", "service_tier", "TEXT NOT NULL DEFAULT ''"},
	{"file_cursors", "boundary_hash", "TEXT NOT NULL DEFAULT ''"},
	{"file_cursors", "context_turn", "TEXT NOT NULL DEFAULT ''"},
	{"file_cursors", "settings_model", "TEXT NOT NULL DEFAULT ''"},
	{"file_cursors", "inherited_baseline", "INTEGER NOT NULL DEFAULT 0"},
	{"file_cursors", "rewrite_json", "TEXT NOT NULL DEFAULT '{}'"},
	{"turn_service_modes", "since", "INTEGER NOT NULL DEFAULT 0"},
}

// laterTables are the tables releases after 1.0.0 added.
var laterTables = []string{
	`CREATE TABLE IF NOT EXISTS session_points (
		session_id TEXT NOT NULL,
		point TEXT NOT NULL,
		last TEXT NOT NULL DEFAULT '',
		PRIMARY KEY(session_id, point, last)
	)`,
	`CREATE TABLE IF NOT EXISTS session_point_backfills (session_id TEXT PRIMARY KEY)`,
	`CREATE TABLE IF NOT EXISTS turn_plans (
		session_id TEXT NOT NULL,
		turn_id TEXT NOT NULL,
		plan TEXT NOT NULL,
		PRIMARY KEY(session_id,turn_id)
	)`,
	`CREATE TABLE IF NOT EXISTS plan_backfills (path TEXT PRIMARY KEY)`,
	`CREATE TABLE IF NOT EXISTS provider_backfills (path TEXT PRIMARY KEY)`,
	`CREATE TABLE IF NOT EXISTS history_backfills (path TEXT PRIMARY KEY)`,
	`CREATE TABLE IF NOT EXISTS usage_hours (hour INTEGER PRIMARY KEY, revision INTEGER NOT NULL)`,
}

// repairs bring what earlier versions recorded to the current rules, once each.
// The meta key that marks one done names it.
var repairs = []struct {
	key        string
	statements []string
}{
	// Events without a time had an hour far in the past.
	{"timeless_hours", []string{`UPDATE usage_events SET hour_start=0 WHERE usage_at=0 AND hour_start<>0`}},
	// Sessions had the path of the compressed copy of their rollout, and the
	// extended-length prefix, where Codex's state database has them.
	{"rollout_paths", []string{
		`UPDATE sessions SET rollout_path=substr(rollout_path,1,length(rollout_path)-4) WHERE rollout_path LIKE '%.jsonl.zst'`,
		`UPDATE sessions SET rollout_path='\\'||substr(rollout_path,9) WHERE rollout_path LIKE '\\?\UNC\%'`,
		`UPDATE sessions SET rollout_path=substr(rollout_path,5) WHERE rollout_path LIKE '\\?\%'`,
	}},
	// A project went by each spelling of its folder.
	{"project_paths", slices.Concat(
		eachTable(`UPDATE $ SET project_path='\\'||substr(project_path,9) WHERE project_path LIKE '\\?\UNC\%'`, "usage_events", "sessions"),
		eachTable(`UPDATE $ SET project_path=substr(project_path,5) WHERE project_path LIKE '\\?\%'`, "usage_events", "sessions"),
		eachTable(`UPDATE $ SET project_path=upper(substr(project_path,1,1))||substr(project_path,2)
			WHERE project_path GLOB '[a-z]:[\/]*'`, "usage_events", "sessions"))},
	// Conversations whose files were not all found passed for read.
	{"session_points_complete", []string{`DELETE FROM session_point_backfills`}},
	// Until 1.2.5 the tier of Ultrafast was not known.
	{"ultrafast_mode", eachTable(`UPDATE $ SET service_mode='ultrafast'
		WHERE service_mode='unknown' AND lower(trim(service_tier))='ultrafast'`, "usage_events", "turn_service_modes")},
}

// eachTable writes a statement for every table, whose name $ stands for.
func eachTable(statement string, tables ...string) (out []string) {
	for _, table := range tables {
		out = append(out, strings.ReplaceAll(statement, "$", table))
	}
	return out
}

// revisionTriggers move data_revision with every change the pages show;
// turn_plans decides which requests the billing filter keeps.
func revisionTriggers() (statements []string) {
	for _, table := range []string{"usage_events", "sessions", "turn_plans"} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			statements = append(statements, `CREATE TRIGGER IF NOT EXISTS revision_`+table+`_`+op+` AFTER `+op+` ON `+table+
				` BEGIN UPDATE meta SET value=CAST(value AS INTEGER)+1 WHERE key='data_revision'; END`)
		}
	}
	return statements
}

// hourTriggers count the changes to each hour's usage, so a total of an
// earlier time stays known to be right while new usage is written. They add a
// missing hour without a conflict clause: the one of the statement that fired
// the trigger would replace it.
func hourTriggers() (statements []string) {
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
	return statements
}

// migrate creates the schema, or brings the one of an earlier release to it.
func (s *Store) migrate(ctx context.Context) error {
	return s.write(ctx, func(tx sqlitedb.Querier) error {
		run := func(statements []string) error {
			for _, statement := range statements {
				if _, err := tx.ExecContext(ctx, statement); err != nil {
					return err
				}
			}
			return nil
		}
		if err := run(baseSchema[:1]); err != nil {
			return err
		}
		if err := checkSchemaVersion(ctx, tx); err != nil {
			return err
		}
		if err := run(baseSchema[1:]); err != nil {
			return err
		}
		for _, c := range laterColumns {
			columns, err := sqlitedb.Columns(ctx, tx, c.table)
			if err != nil {
				return err
			}
			if !columns[c.column] {
				if _, err := tx.ExecContext(ctx, `ALTER TABLE `+c.table+` ADD COLUMN `+c.column+` `+c.definition); err != nil {
					return err
				}
			}
		}
		for _, statements := range [][]string{laterTables, revisionTriggers(), hourTriggers()} {
			if err := run(statements); err != nil {
				return err
			}
		}
		for _, backfill := range []Backfill{BackfillModes, BackfillProviders, BackfillPlans, BackfillHistories} {
			if err := backfill.reset(ctx, tx); err != nil {
				return err
			}
		}
		for _, repair := range repairs {
			if done, err := sqlitedb.Meta(ctx, tx, repair.key); err != nil {
				return err
			} else if done != "" {
				continue
			}
			if err := cmp.Or(run(repair.statements), sqlitedb.SetMeta(ctx, tx, repair.key, "1")); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO meta VALUES('data_revision','1'),('schema_version',?)`, strconv.Itoa(schemaVersion))
		return err
	})
}

// checkSchemaVersion refuses a database this version cannot read rightly.
func checkSchemaVersion(ctx context.Context, tx sqlitedb.Querier) error {
	raw, err := sqlitedb.Meta(ctx, tx, "schema_version")
	if err != nil || raw == "" {
		return err
	}
	version, err := strconv.Atoi(raw)
	switch {
	case err != nil:
		return fmt.Errorf("無效 Token Usage schema_version %q", raw)
	case version > schemaVersion:
		return fmt.Errorf("資料庫 schema v%d 來自更高版本；目前程式僅支援到 v%d", version, schemaVersion)
	case version < schemaVersion:
		return fmt.Errorf("資料庫 schema v%d 早於 1.0.0，無法直接升級；資料未變更，請先用 v1.1.27 開啟並完成它要求的重建", version)
	}
	return nil
}

// ResetHistorical empties everything derived from rollouts and diagnostic
// logs, per-file marks included, so a rebuild reads every source afresh. Only
// meta settings such as the machine and the accounting timezone stay.
func (s *Store) ResetHistorical(ctx context.Context) error {
	return s.write(ctx, func(tx sqlitedb.Querier) error {
		tables := []string{"usage_events", "response_records", "file_cursors", "session_cursors", "session_points",
			"session_point_backfills", "sessions", "scan_state", "warnings", "turn_service_modes", "turn_plans", "diagnostic_cursors"}
		for _, backfill := range backfills {
			tables = append(tables, backfill.table)
		}
		for _, table := range tables {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
				return err
			}
		}
		return nil
	})
}
