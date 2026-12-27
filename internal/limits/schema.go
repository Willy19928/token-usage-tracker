package limits

import (
	"context"
	"database/sql"
	"strings"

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
	ended_at INTEGER NOT NULL DEFAULT 0,
	reset_early INTEGER NOT NULL DEFAULT 0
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
	reported_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(provider, account, limit_key)
);
CREATE TABLE IF NOT EXISTS antigravity_copies (
	account TEXT NOT NULL,
	bucket TEXT NOT NULL,
	server TEXT NOT NULL,
	resets_at INTEGER NOT NULL,
	window_resets_at INTEGER NOT NULL DEFAULT 0,
	used_percent REAL NOT NULL,
	round INTEGER NOT NULL,
	height REAL NOT NULL DEFAULT 0,
	PRIMARY KEY(account, bucket, server)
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
	counter_told INTEGER NOT NULL DEFAULT 0,
	copied_input INTEGER NOT NULL DEFAULT 0,
	copied_output INTEGER NOT NULL DEFAULT 0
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
			var err error
			if r.run != nil {
				err = r.run(ctx, tx)
			} else {
				_, err = tx.ExecContext(ctx, r.stmt, r.args...)
			}
			if err != nil {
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
	const number, text = `INTEGER NOT NULL DEFAULT 0`, `TEXT NOT NULL DEFAULT ''`
	for _, column := range []struct{ table, name, definition string }{
		{"windows", "reset_early", number}, {"latest", "reported_at", number}, {"antigravity_copies", "height", `REAL NOT NULL DEFAULT 0`},
		{"antigravity_copies", "window_resets_at", number},
		{"file_cursors", "boundary", text}, {"file_cursors", "modified", number}, {"file_cursors", "flat", number},
		{"file_cursors", "counter_input", number}, {"file_cursors", "counter_output", number}, {"file_cursors", "counter_told", number},
		{"file_cursors", "copied_input", number}, {"file_cursors", "copied_output", number},
	} {
		columns, err := sqlitedb.Columns(ctx, tx, column.table)
		if err != nil {
			return err
		}
		if len(columns) == 0 || columns[column.name] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE `+column.table+` ADD COLUMN `+column.name+` `+column.definition); err != nil {
			return err
		}
	}
	return nil
}

// repairs run once each, in order, on an existing database. Each is named by
// the meta key that marks it done, and is a statement or a function.
var repairs = []struct {
	key  string
	stmt string
	args []any
	run  func(ctx context.Context, tx *sql.Tx) error
}{
	// Only a Claude early reset starts a window; 1.1.16 and 1.1.17 also took a
	// start from a limit that briefly left another provider's readings.
	{"window_starts_claude_only", `UPDATE windows SET started_at=0 WHERE provider<>? AND started_at<>0`, []any{Claude}, nil},
	// Before 1.1.20 an Antigravity window ended at its last reading whenever
	// its bucket was missing from a summary: while a disabled bucket reported
	// no reset, or once the bucket left after its reset. A bucket read again
	// after that end had not gone, so its window runs to its reset; one never
	// read again is a bucket that is gone, and keeps its end.
	{"antigravity_reported_windows_reopened", `UPDATE windows SET ended_at=0 WHERE provider=? AND ended_at>0 AND ended_at=last_seen
		AND (EXISTS (SELECT 1 FROM readings AS r WHERE r.provider=windows.provider AND r.account=windows.account
			AND r.limit_key=windows.limit_key AND r.observed_at>windows.ended_at)
		OR EXISTS (SELECT 1 FROM latest AS l WHERE l.provider=windows.provider AND l.account=windows.account
			AND l.limit_key=windows.limit_key AND l.observed_at>windows.ended_at))`, []any{Antigravity}, nil},
	// Before 1.1.24 a window kept the reset of its first reading, which can
	// be rounded up a second; the earliest reading of the window is its reset.
	{"window_resets_earliest", `UPDATE windows SET resets_at=(SELECT MIN(r.resets_at) FROM readings AS r
		WHERE r.provider=windows.provider AND r.account=windows.account AND r.limit_key=windows.limit_key
		AND r.resets_at BETWEEN windows.resets_at-? AND windows.resets_at)
		WHERE EXISTS (SELECT 1 FROM readings AS r WHERE r.provider=windows.provider AND r.account=windows.account
		AND r.limit_key=windows.limit_key AND r.resets_at BETWEEN windows.resets_at-? AND windows.resets_at-1)`,
		[]any{toleranceSeconds, toleranceSeconds}, nil},
	// Until 1.2.2 a model's xhigh variant had a limit of its own next to the
	// one its other variants share.
	{"antigravity_xhigh_shared", sharedVariant("-xhigh:"), []any{Antigravity, toleranceSeconds}, nil},
	// Until 1.2.2 a quota summary that failed had the quota per model recorded
	// in its place: the same limits again, under other names. Those windows
	// were first read while a summary's window ran; the ones reported before
	// Antigravity had a summary were not.
	{"antigravity_summary_stand_ins_dropped", `DELETE FROM readings AS r WHERE provider=?1 AND EXISTS (SELECT 1 FROM ` + summaryStandIns + ` AS g
			WHERE g.account=r.account AND g.limit_key=r.limit_key AND ABS(g.resets_at-r.resets_at)<=?2);
		DELETE FROM latest AS r WHERE provider=?1 AND ` + modelKey("limit_key") + ` AND (EXISTS (SELECT 1 FROM ` + summaryStandIns + ` AS g
			WHERE g.account=r.account AND g.limit_key=r.limit_key AND ABS(g.resets_at-r.resets_at)<=?2)
			OR EXISTS (SELECT 1 FROM windows AS s WHERE s.provider=r.provider AND s.account=r.account AND NOT ` + modelKey("s.limit_key") + `
			AND r.observed_at BETWEEN s.first_seen AND ` + summaryEnd + `));
		DELETE FROM windows WHERE id IN (SELECT id FROM ` + summaryStandIns + `)`, []any{Antigravity, toleranceSeconds}, nil},
	// Until 1.2.3 a window still reported after its reset was read past it, by
	// some versions for two minutes only, and 1.2.2 kept no reading of what it
	// got to by then. 1.2.3 ended a reading at the reset it told itself, which
	// can be seconds after its window's, missed what a window split at an early
	// reset had got to, and gave one still running a reading at its reset. 1.2.4
	// took the last reading before an early reset for one of the window since,
	// which could then be last seen before it was first, and left some of the
	// readings at a reset to come. 1.2.5 left those more than two minutes past
	// the reset that an account's copies of one window came to share.
	{"readings_end_by_their_windows_reset", `DELETE FROM readings AS r WHERE observed_at>unixepoch() AND (observed_at=resets_at
			OR EXISTS (SELECT 1 FROM windows AS w WHERE ` + ofWindow + ` AND w.resets_at=r.observed_at));
		UPDATE windows AS w SET (last_seen,last_percent)=(SELECT observed_at,used_percent FROM (
				SELECT r.observed_at,r.used_percent FROM readings AS r WHERE ` + ofWindow + `
				UNION ALL SELECT MIN(w.first_seen,unixepoch()),MIN(w.last_percent,w.max_percent) WHERE NOT EXISTS (SELECT 1 FROM readings AS r WHERE ` + ofWindow + `))
				ORDER BY observed_at DESC LIMIT 1)
			WHERE ended_at=0 AND (last_seen<first_seen OR last_seen=resets_at AND resets_at>unixepoch());
		INSERT INTO readings(` + readingColumns + `)
			SELECT provider,account,limit_key,plan,label,window_minutes,used_percent,resets_at,resets_at FROM readings WHERE observed_at>resets_at` + joins["readings"] + `;
		DELETE FROM readings WHERE observed_at>resets_at;
		` + endAtTheirReset(`w.ended_at=0`) + `;
		UPDATE windows AS w SET last_seen=w.resets_at, last_percent=r.used_percent ` + readAtReset + `;
		INSERT INTO readings(` + readingColumns + `)
			SELECT provider,account,limit_key,plan,label,window_minutes,max_percent,resets_at,resets_at FROM windows AS w WHERE ` + lostPeak + joins["readings"] + `;
		UPDATE windows AS w SET last_seen=w.resets_at ` + readAtReset,
		[]any{toleranceSeconds}, nil},
	// Until 1.2.2 only Claude's windows ended at an early reset that kept the
	// reset time, and one of Antigravity's ran on through it.
	{"windows_reset_early", `UPDATE windows SET reset_early=1 WHERE provider=? AND ended_at>0`, []any{Claude}, nil},
	{"antigravity_early_resets_split", "", nil, splitAtEarlyResets},
	// Until 1.2.4 a model's extra-high variant had a limit of its own too, and
	// until 1.2.2 its extra-low one, both under the name before "high" and "low".
	{"antigravity_extra_shared", sharedVariant("-extra:"), []any{Antigravity, toleranceSeconds}, nil},
}

// sharedVariant gives the Antigravity limits whose key has suffix, with the
// colon after it, the key of the model without it, where that has no window of
// the same period yet; ?1 is Antigravity and ?2 toleranceSeconds.
func sharedVariant(suffix string) string {
	return strings.ReplaceAll(`DELETE FROM windows AS x WHERE provider=?1 AND limit_key LIKE '%$:%' AND EXISTS (SELECT 1 FROM windows AS w
			WHERE w.provider=x.provider AND w.account=x.account AND w.limit_key=replace(x.limit_key,'$:',':') AND ABS(w.resets_at-x.resets_at)<=?2);
		UPDATE windows SET limit_key=replace(limit_key,'$:',':') WHERE provider=?1 AND limit_key LIKE '%$:%';
		UPDATE OR IGNORE readings SET limit_key=replace(limit_key,'$:',':') WHERE provider=?1 AND limit_key LIKE '%$:%';
		DELETE FROM readings WHERE provider=?1 AND limit_key LIKE '%$:%';
		UPDATE OR IGNORE latest SET limit_key=replace(limit_key,'$:',':') WHERE provider=?1 AND limit_key LIKE '%$:%';
		DELETE FROM latest WHERE provider=?1 AND limit_key LIKE '%$:%'`, "$:", suffix)
}

// readAtReset selects the windows w that a reading r at their reset is later
// than their last; ?1 is toleranceSeconds.
const readAtReset = `FROM readings AS r WHERE w.ended_at=0 AND w.last_seen<w.resets_at AND ` + ofWindow + ` AND r.observed_at=w.resets_at`

// lostPeak is the condition for a window w that is over to have got further
// than any of its readings tells; ?1 is toleranceSeconds. That may have been
// after its last reading or, with use given back, before it, so what it was
// last at stays.
const lostPeak = `ended_at=0 AND resets_at<=unixepoch()
	AND max_percent>COALESCE((SELECT MAX(r.used_percent) FROM readings AS r WHERE ` + ofWindow + `),0)`

// splitAtEarlyResets ends the Antigravity windows whose readings fell far with
// the same reset time there, and gives what was read since a window of its own.
func splitAtEarlyResets(ctx context.Context, tx *sql.Tx) error {
	type window struct {
		id, resets, first, last int64
		account, key            string
	}
	windows, err := sqlitedb.Collect(ctx, tx, func(rows *sql.Rows, w *window) error {
		return rows.Scan(&w.id, &w.account, &w.key, &w.resets, &w.first, &w.last)
	}, `SELECT id,account,limit_key,resets_at,first_seen,last_seen FROM windows WHERE provider=?`, Antigravity)
	if err != nil {
		return err
	}
	for _, w := range windows {
		var readings []Observation
		if err := eachReading(ctx, tx, func(o Observation) { readings = append(readings, o) },
			`provider=? AND account=? AND limit_key=? AND observed_at BETWEEN ? AND ? AND resets_at BETWEEN ? AND ? ORDER BY observed_at`,
			Antigravity, w.account, w.key, w.first, w.last, w.resets-toleranceSeconds, w.resets+toleranceSeconds); err != nil {
			return err
		}
		id, peak := w.id, 0.0
		for i, o := range readings {
			if i > 0 && o.ObservedAt.Before(o.ResetsAt) && readings[i-1].Plan == o.Plan && fellFar(readings[i-1].UsedPercent, o.UsedPercent) {
				before := readings[i-1]
				at := before.ObservedAt.Unix()
				added, err := tx.ExecContext(ctx, `INSERT INTO windows(provider,account,plan,limit_key,label,window_minutes,resets_at,first_seen,
					last_seen,max_percent,last_percent,started_at,ended_at) SELECT provider,account,plan,limit_key,label,window_minutes,resets_at,?,
					last_seen,?,last_percent,?,ended_at FROM windows WHERE id=?`, o.ObservedAt.Unix(), o.UsedPercent, at, id)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE windows SET plan=?,label=?,last_seen=?,last_percent=?,max_percent=?,ended_at=?,reset_early=1 WHERE id=?`,
					before.Plan, before.Label, at, before.UsedPercent, peak, at, id); err != nil {
					return err
				}
				if id, err = added.LastInsertId(); err != nil {
					return err
				}
				peak = 0
			}
			peak = max(peak, o.UsedPercent)
			if id != w.id {
				if _, err := tx.ExecContext(ctx, `UPDATE windows SET max_percent=MAX(max_percent,?) WHERE id=?`, o.UsedPercent, id); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// summaryEnd is when the summary window s stopped counting.
const summaryEnd = `(CASE WHEN s.ended_at>0 THEN s.ended_at ELSE s.resets_at END)`

// summaryStandIns are the per-model Antigravity windows first read while a
// window of the same account's quota summary ran.
var summaryStandIns = `(SELECT m.id,m.account,m.limit_key,m.resets_at FROM windows AS m WHERE m.provider=?1 AND ` + modelKey("m.limit_key") + `
	AND EXISTS (SELECT 1 FROM windows AS s WHERE s.provider=m.provider AND s.account=m.account AND NOT ` + modelKey("s.limit_key") + `
	AND m.first_seen BETWEEN s.first_seen AND ` + summaryEnd + `))`
