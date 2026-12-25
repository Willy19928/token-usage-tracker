package limits

import (
	"context"
	"database/sql"

	"tokenusage/internal/sqlitedb"
)

const schema = `
CREATE TABLE IF NOT EXISTS windows (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	provider TEXT NOT NULL,
	account TEXT NOT NULL DEFAULT '',
	plan TEXT NOT NULL DEFAULT '',
	limit_key TEXT NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	window_minutes INTEGER NOT NULL DEFAULT 0,
	resets_at INTEGER NOT NULL,
	first_seen INTEGER NOT NULL,
	last_seen INTEGER NOT NULL,
	max_percent REAL NOT NULL DEFAULT 0,
	last_percent REAL NOT NULL DEFAULT 0,
	started_at INTEGER NOT NULL DEFAULT 0,
	ended_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS windows_lookup ON windows(provider, account, limit_key, resets_at);
CREATE TABLE IF NOT EXISTS readings (
	provider TEXT NOT NULL,
	account TEXT NOT NULL DEFAULT '',
	limit_key TEXT NOT NULL,
	plan TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL DEFAULT '',
	window_minutes INTEGER NOT NULL DEFAULT 0,
	used_percent REAL NOT NULL,
	resets_at INTEGER NOT NULL,
	observed_at INTEGER NOT NULL,
	PRIMARY KEY(provider, account, limit_key, observed_at)
);
CREATE INDEX IF NOT EXISTS readings_time ON readings(observed_at);
CREATE TABLE IF NOT EXISTS latest (
	provider TEXT NOT NULL,
	account TEXT NOT NULL DEFAULT '',
	limit_key TEXT NOT NULL,
	plan TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL DEFAULT '',
	window_minutes INTEGER NOT NULL DEFAULT 0,
	used_percent REAL NOT NULL DEFAULT 0,
	resets_at INTEGER NOT NULL,
	observed_at INTEGER NOT NULL,
	PRIMARY KEY(provider, account, limit_key)
);
CREATE TABLE IF NOT EXISTS accounts (
	provider TEXT NOT NULL,
	id TEXT NOT NULL,
	email TEXT NOT NULL DEFAULT '',
	plan TEXT NOT NULL DEFAULT '',
	first_seen INTEGER NOT NULL,
	last_seen INTEGER NOT NULL,
	PRIMARY KEY(provider, id)
);
CREATE TABLE IF NOT EXISTS account_log (
	provider TEXT NOT NULL,
	scope TEXT NOT NULL DEFAULT '',
	observed_at INTEGER NOT NULL,
	account TEXT NOT NULL,
	PRIMARY KEY(provider, scope, observed_at)
);
CREATE TABLE IF NOT EXISTS file_cursors (
	path TEXT PRIMARY KEY,
	offset INTEGER NOT NULL,
	size INTEGER NOT NULL,
	boundary TEXT NOT NULL DEFAULT '',
	modified INTEGER NOT NULL DEFAULT 0,
	flat INTEGER NOT NULL DEFAULT 0,
	counter_input INTEGER NOT NULL DEFAULT 0,
	counter_output INTEGER NOT NULL DEFAULT 0,
	counter_told INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS codex_usage_accounts (
	home TEXT NOT NULL,
	at INTEGER NOT NULL,
	account TEXT NOT NULL,
	PRIMARY KEY(home, at)
);
DROP INDEX IF EXISTS codex_usage_accounts_time;
CREATE INDEX IF NOT EXISTS codex_usage_accounts_account ON codex_usage_accounts(account);
CREATE TABLE IF NOT EXISTS hidden_accounts (
	provider TEXT NOT NULL,
	account TEXT NOT NULL,
	hidden_at INTEGER NOT NULL,
	PRIMARY KEY(provider, account)
);`

// prepare brings the database to the current schema and repairs what earlier
// versions recorded wrongly.
func prepare(ctx context.Context, db *sql.DB) error {
	return sqlitedb.Tx(ctx, db, func(tx *sql.Tx) error {
		if err := migrateColumns(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return err
		}
		for _, r := range repairs {
			if done, err := sqlitedb.Meta(ctx, tx, r.key); err != nil {
				return err
			} else if done != "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, r.stmt, r.args...); err != nil {
				return err
			}
			if err := sqlitedb.SetMeta(ctx, tx, r.key, "1"); err != nil {
				return err
			}
		}
		return nil
	})
}

// migrateColumns brings the tables of an earlier version to the schema's
// columns. Before 1.1.24 the account that used Codex was kept per minute, in
// a column named after it; rows written then still stand for their minute.
func migrateColumns(ctx context.Context, tx *sql.Tx) error {
	accounts, err := sqlitedb.Columns(ctx, tx, "codex_usage_accounts")
	if err != nil {
		return err
	}
	if accounts["minute"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE codex_usage_accounts RENAME COLUMN minute TO at`); err != nil {
			return err
		}
	}
	cursors, err := sqlitedb.Columns(ctx, tx, "file_cursors")
	if err != nil || len(cursors) == 0 {
		return err
	}
	for _, column := range []struct{ name, definition string }{
		{"boundary", `TEXT NOT NULL DEFAULT ''`}, {"modified", `INTEGER NOT NULL DEFAULT 0`}, {"flat", `INTEGER NOT NULL DEFAULT 0`},
		{"counter_input", `INTEGER NOT NULL DEFAULT 0`}, {"counter_output", `INTEGER NOT NULL DEFAULT 0`}, {"counter_told", `INTEGER NOT NULL DEFAULT 0`},
	} {
		if cursors[column.name] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE file_cursors ADD COLUMN `+column.name+` `+column.definition); err != nil {
			return err
		}
	}
	return nil
}

// repairs run once each, in order, on an existing database. Each is named by
// the meta key that marks it done.
var repairs = []struct {
	key  string
	stmt string
	args []any
}{
	// Only a Claude early reset starts a window; 1.1.16 and 1.1.17 also took a
	// start from a limit that briefly left another provider's readings.
	{"window_starts_claude_only", `UPDATE windows SET started_at=0 WHERE provider<>? AND started_at<>0`, []any{Claude}},
	// Before 1.1.20 an Antigravity window ended at its last reading whenever
	// its bucket was missing from a summary: while a disabled bucket reported
	// no reset, or once the bucket left after its reset. A bucket read again
	// after that end had not gone, so its window runs to its reset; one never
	// read again is a bucket that is gone, and keeps its end.
	{"antigravity_reported_windows_reopened", `UPDATE windows SET ended_at=0 WHERE provider=? AND ended_at>0 AND ended_at=last_seen
		AND (EXISTS (SELECT 1 FROM readings AS r WHERE r.provider=windows.provider AND r.account=windows.account
			AND r.limit_key=windows.limit_key AND r.observed_at>windows.ended_at)
		OR EXISTS (SELECT 1 FROM latest AS l WHERE l.provider=windows.provider AND l.account=windows.account
			AND l.limit_key=windows.limit_key AND l.observed_at>windows.ended_at))`, []any{Antigravity}},
	// Before 1.1.24 a window kept the reset of its first reading, which can
	// be rounded up a second; the earliest reading of the window is its reset.
	{"window_resets_earliest", `UPDATE windows SET resets_at=(SELECT MIN(r.resets_at) FROM readings AS r
		WHERE r.provider=windows.provider AND r.account=windows.account AND r.limit_key=windows.limit_key
		AND r.resets_at BETWEEN windows.resets_at-? AND windows.resets_at)
		WHERE EXISTS (SELECT 1 FROM readings AS r WHERE r.provider=windows.provider AND r.account=windows.account
		AND r.limit_key=windows.limit_key AND r.resets_at BETWEEN windows.resets_at-? AND windows.resets_at-1)`,
		[]any{toleranceSeconds, toleranceSeconds}},
}
