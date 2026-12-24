// Package limits records the 5-hour and weekly usage windows each service
// reports: Codex in its rollouts, Claude through the official usage endpoint
// and Antigravity through its own local language server.
package limits

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"tokenusage/internal/fspath"
)

// Providers in the order the page shows them.
const (
	Codex       = "codex"
	Claude      = "claude"
	Antigravity = "antigravity"
)

// Reported reset times drift by a few seconds between snapshots of the same
// window, so observations this close together belong to one window.
const resetTolerance = 2 * time.Minute

// resetDrop is how many points a Claude limit has to fall, to a fifth or less,
// for a used reading to follow an early reset. Usage only grows within a
// window: smaller falls are corrections or a raised limit, and a change of
// plan moves the percentage without a reset.
const resetDrop = 10

// Observation is one reading of one limit.
type Observation struct {
	Provider      string
	Account       string
	Plan          string
	Key           string
	Label         string
	WindowMinutes int
	UsedPercent   float64
	ResetsAt      time.Time
	ObservedAt    time.Time
}

// Window is a limit period with the highest and latest usage observed in it.
type Window struct {
	Provider      string    `json:"provider"`
	Account       string    `json:"account"`
	Plan          string    `json:"plan"`
	Key           string    `json:"key"`
	Label         string    `json:"label"`
	WindowMinutes int       `json:"window_minutes"`
	ResetsAt      time.Time `json:"resets_at"`
	FirstSeen     time.Time `json:"first_seen"`
	LastSeen      time.Time `json:"last_seen"`
	MaxPercent    float64   `json:"max_percent"`
	LastPercent   float64   `json:"last_percent"`
	// StartedAt is set when the window began at an early reset rather than a
	// full window before ResetsAt; EndedAt when an early reset cut it short.
	StartedAt time.Time `json:"started_at,omitzero"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
	// GrewAt is when the window's highest usage was first read: every request
	// it counted was written by then.
	GrewAt time.Time `json:"-"`
}

// Account is a signed-in identity seen for a provider. An unknown account is
// one recorded before account tracking began, known only by its plan and the
// reset of its longest window.
type Account struct {
	Provider       string    `json:"provider"`
	ID             string    `json:"id"`
	Email          string    `json:"email"`
	Plan           string    `json:"plan"`
	FirstSeen      time.Time `json:"first_seen"`
	LastSeen       time.Time `json:"last_seen"`
	Unknown        bool      `json:"unknown,omitempty"`
	AnchorResetsAt time.Time `json:"anchor_resets_at,omitzero"`
	// Hidden is set when the account was removed from the current view.
	Hidden bool `json:"hidden,omitempty"`
}

type Store struct {
	db *sql.DB

	// spans is codex_usage_accounts as CodexUsageRanges reads it, by home and
	// time; nil when it has to be read again.
	spansMu sync.Mutex
	spans   []usageSpan
}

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

// Open opens or creates limits.sqlite in directory.
func Open(directory string) (*Store, error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(directory, "limits.sqlite")
	db, err := sql.Open("sqlite", fspath.SQLiteURI(path, "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := migrateColumns(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, err
	}
	// Only a Claude early reset starts a window; 1.1.16 and 1.1.17 also took a
	// start from a limit that briefly left another provider's readings.
	if _, err := db.ExecContext(ctx, `UPDATE windows SET started_at=0 WHERE provider<>? AND started_at<>0`, Claude); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db}
	if err := s.repair(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// migrateColumns brings the tables of an earlier version to the schema's
// columns. Before 1.1.24 the account that used Codex was kept per minute, in
// a column named after it; rows written then still stand for their minute.
func migrateColumns(ctx context.Context, db *sql.DB) error {
	columns := func(table string) (map[string]bool, error) {
		rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			out[name] = true
		}
		return out, rows.Err()
	}
	accounts, err := columns("codex_usage_accounts")
	if err != nil {
		return err
	}
	if accounts["minute"] {
		if _, err := db.ExecContext(ctx, `ALTER TABLE codex_usage_accounts RENAME COLUMN minute TO at`); err != nil {
			return err
		}
	}
	cursors, err := columns("file_cursors")
	if err != nil {
		return err
	}
	for _, column := range []struct{ name, definition string }{
		{"boundary", `TEXT NOT NULL DEFAULT ''`}, {"modified", `INTEGER NOT NULL DEFAULT 0`}, {"flat", `INTEGER NOT NULL DEFAULT 0`},
		{"counter_input", `INTEGER NOT NULL DEFAULT 0`}, {"counter_output", `INTEGER NOT NULL DEFAULT 0`}, {"counter_told", `INTEGER NOT NULL DEFAULT 0`},
	} {
		if len(cursors) == 0 || cursors[column.name] {
			continue
		}
		if _, err := db.ExecContext(ctx, `ALTER TABLE file_cursors ADD COLUMN `+column.name+` `+column.definition); err != nil {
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
		[]any{int64(resetTolerance.Seconds()), int64(resetTolerance.Seconds())}},
}

// repair runs the repairs not yet done.
func (s *Store) repair(ctx context.Context) error {
	for _, r := range repairs {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		var done string
		err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, r.key).Scan(&done)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err = tx.ExecContext(ctx, r.stmt, r.args...); err == nil {
				_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,'1')`, r.key)
			}
			if err == nil {
				err = tx.Commit()
			}
		}
		tx.Rollback()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// wins is the condition for a new reading to take the place of the one table
// has of the same second, whichever of the two is written first: of one window
// the higher, as use only grows, and of two the one that resets later.
func wins(table string) string {
	return fmt.Sprintf(`CASE WHEN ABS(excluded.resets_at-%[1]s.resets_at)<=%[2]d THEN excluded.used_percent>%[1]s.used_percent
		ELSE excluded.resets_at>%[1]s.resets_at END`, table, int64(resetTolerance.Seconds()))
}

// The conflict clauses with which a reading joins the chart's and the latest.
var (
	readingWins = ` ON CONFLICT(provider,account,limit_key,observed_at) DO UPDATE SET plan=excluded.plan,label=excluded.label,
		window_minutes=excluded.window_minutes,used_percent=excluded.used_percent,resets_at=excluded.resets_at WHERE ` + wins("readings")
	latestWins = ` ON CONFLICT(provider,account,limit_key) DO UPDATE SET plan=excluded.plan,label=excluded.label,
		window_minutes=excluded.window_minutes,used_percent=excluded.used_percent,resets_at=excluded.resets_at,observed_at=excluded.observed_at
		WHERE excluded.observed_at>latest.observed_at OR (excluded.observed_at=latest.observed_at AND ` + wins("latest") + `)`
)

func putReading(ctx context.Context, tx *sql.Tx, o Observation) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO readings(provider,account,limit_key,plan,label,window_minutes,used_percent,resets_at,observed_at)
		VALUES(?,?,?,?,?,?,?,?,?)`+readingWins, o.Provider, o.Account, o.Key, o.Plan, o.Label, o.WindowMinutes, o.UsedPercent, o.ResetsAt.Unix(), o.ObservedAt.Unix())
	return err
}

// keepLastReadings gives each window of an account, or only the one with id,
// the reading its last use needs: one like the reading before it is not kept,
// until a reading recorded later turns out to come between the two.
func keepLastReadings(ctx context.Context, tx *sql.Tx, provider, account string, id int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO readings(provider,account,limit_key,plan,label,window_minutes,used_percent,resets_at,observed_at)
		SELECT provider,account,limit_key,plan,label,window_minutes,last_percent,resets_at,last_seen FROM windows AS w
		WHERE provider=? AND account=? AND (?=0 OR id=?) AND last_percent>0 AND NOT COALESCE((
			SELECT r.used_percent=w.last_percent AND ABS(r.resets_at-w.resets_at)<=? FROM readings AS r WHERE r.provider=w.provider
			AND r.account=w.account AND r.limit_key=w.limit_key AND r.observed_at<=w.last_seen ORDER BY r.observed_at DESC LIMIT 1),0)`+readingWins,
		provider, account, id, id, int64(resetTolerance.Seconds()))
	return err
}

// Observe folds a reading into its window, creating the window on first sight.
func (s *Store) Observe(ctx context.Context, o Observation) error {
	if o.ResetsAt.IsZero() || o.Key == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	resets, observed := o.ResetsAt.Unix(), o.ObservedAt.Unix()
	// The latest reading of every limit is kept, untouched ones included.
	if _, err := tx.ExecContext(ctx, `INSERT INTO latest(provider,account,limit_key,plan,label,window_minutes,used_percent,resets_at,observed_at)
		VALUES(?,?,?,?,?,?,?,?,?)`+latestWins,
		o.Provider, o.Account, o.Key, o.Plan, o.Label, o.WindowMinutes, o.UsedPercent, resets, observed); err != nil {
		return err
	}
	// An early reset (a reset card) zeroes Claude's limits but keeps their
	// reset times: a used window ends once it is read at 0%, or far below its
	// last reading when the limit was already used again by then.
	tolerance := int64(resetTolerance.Seconds())
	if o.Provider == Claude {
		var open int64
		var lastPercent float64
		var lastSeen int64
		var plan string
		err := tx.QueryRowContext(ctx, `SELECT id,last_percent,last_seen,plan FROM windows WHERE provider=? AND account=? AND limit_key=?
			AND resets_at BETWEEN ? AND ? AND ended_at=0 ORDER BY started_at DESC LIMIT 1`,
			o.Provider, o.Account, o.Key, resets-tolerance, resets+tolerance).Scan(&open, &lastPercent, &lastSeen, &plan)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		ended := observed
		reset := o.UsedPercent <= 0 && lastPercent > 0
		if !reset && plan == o.Plan && lastPercent-o.UsedPercent >= resetDrop && o.UsedPercent*5 <= lastPercent {
			// The use read now came after the reset, some time since the last
			// reading; the reading interval bounds how long before.
			reset, ended = true, max(lastSeen, observed-int64(claudeInterval.Seconds()))
		}
		if err == nil && observed > lastSeen && reset {
			if _, err := tx.ExecContext(ctx, `UPDATE windows SET ended_at=? WHERE id=?`, ended, open); err != nil {
				return err
			}
		}
	}
	// An untouched quota reports a reset one window from now, which slides
	// with every reading; a window only exists once something used it.
	if o.UsedPercent <= 0 {
		return tx.Commit()
	}
	// The chart series keeps a reading whenever it differs from the one
	// before it in time; repeated identical polls add nothing.
	var prevPercent float64
	var prevResets, prevAt int64
	err = tx.QueryRowContext(ctx, `SELECT used_percent,resets_at,observed_at FROM readings WHERE provider=? AND account=? AND limit_key=?
		AND observed_at<=? ORDER BY observed_at DESC LIMIT 1`, o.Provider, o.Account, o.Key, observed).Scan(&prevPercent, &prevResets, &prevAt)
	changed := errors.Is(err, sql.ErrNoRows) || (err == nil && (prevAt == observed || prevPercent != o.UsedPercent || abs64(prevResets-resets) > tolerance))
	if changed {
		err = putReading(ctx, tx, o)
	}
	if err != nil {
		return err
	}
	var id int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM windows WHERE provider=? AND account=? AND limit_key=?
		AND resets_at BETWEEN ? AND ? AND ended_at=0 ORDER BY ABS(resets_at-?) LIMIT 1`,
		o.Provider, o.Account, o.Key, resets-tolerance, resets+tolerance, resets).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) && o.Provider != Claude {
		// Only Claude ends a window at an early reset. Any other window that
		// ended was a limit that left the readings for a while; back with the
		// same reset, it is the same window going on.
		var ended int64
		err = tx.QueryRowContext(ctx, `SELECT id,ended_at FROM windows WHERE provider=? AND account=? AND limit_key=?
			AND resets_at BETWEEN ? AND ? ORDER BY ended_at DESC, ABS(resets_at-?) LIMIT 1`,
			o.Provider, o.Account, o.Key, resets-tolerance, resets+tolerance, resets).Scan(&id, &ended)
		if err == nil && observed > ended {
			_, err = tx.ExecContext(ctx, `UPDATE windows SET ended_at=0 WHERE id=?`, id)
		}
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// After an early reset the window goes on from where the last one ended.
		// Only Claude ends a window at an early reset; any other ending is a
		// limit that left the readings for a while, not a new start.
		_, err = tx.ExecContext(ctx, `INSERT INTO windows(provider,account,plan,limit_key,label,window_minutes,
			resets_at,first_seen,last_seen,max_percent,last_percent,started_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,
			(SELECT COALESCE(MAX(ended_at),0) FROM windows WHERE provider=? AND provider=? AND account=? AND limit_key=? AND resets_at BETWEEN ? AND ?))`,
			o.Provider, o.Account, o.Plan, o.Key, o.Label, o.WindowMinutes, resets, observed, observed, o.UsedPercent, o.UsedPercent,
			Claude, o.Provider, o.Account, o.Key, resets-tolerance, resets+tolerance)
	case err == nil:
		// Readings can arrive out of order during a backfill: the latest
		// percentage is the one observed last, never simply the last written,
		// and the highest of its second.
		_, err = tx.ExecContext(ctx, `UPDATE windows SET
			plan=CASE WHEN ?>=last_seen AND ?<>'' THEN ? ELSE plan END,
			label=CASE WHEN ?>=last_seen AND ?<>'' THEN ? ELSE label END,
			window_minutes=MAX(window_minutes, ?),
			last_percent=CASE WHEN ?>last_seen THEN ? WHEN ?=last_seen THEN MAX(last_percent, ?) ELSE last_percent END,
			first_seen=MIN(first_seen, ?), last_seen=MAX(last_seen, ?),
			max_percent=MAX(max_percent, ?), resets_at=MIN(resets_at, ?) WHERE id=?`,
			observed, o.Plan, o.Plan, observed, o.Label, o.Label, o.WindowMinutes,
			observed, o.UsedPercent, observed, o.UsedPercent, observed, observed, o.UsedPercent, resets, id)
		if err == nil {
			err = keepLastReadings(ctx, tx, o.Provider, o.Account, id)
		}
	}
	if err == nil && changed {
		// This reading, or the one after it when it was read out of order, can
		// now say the same as the one before.
		_, err = tx.ExecContext(ctx, `DELETE FROM readings AS n WHERE provider=? AND account=? AND limit_key=? AND observed_at IN (?,(
			SELECT MIN(observed_at) FROM readings WHERE provider=? AND account=? AND limit_key=? AND observed_at>?))
			AND (SELECT r.used_percent=n.used_percent AND ABS(r.resets_at-n.resets_at)<=? FROM readings AS r WHERE r.provider=n.provider
			AND r.account=n.account AND r.limit_key=n.limit_key AND r.observed_at<n.observed_at ORDER BY r.observed_at DESC LIMIT 1)`,
			o.Provider, o.Account, o.Key, observed, o.Provider, o.Account, o.Key, observed, tolerance)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// retireLimits drops an account's limits that are not in current from the
// current view. A window still running at now ends when its limit was last
// seen, so usage after that counts toward whichever limit took over its
// models; one already past its reset ended on its own.
func (s *Store) retireLimits(ctx context.Context, provider, account string, current map[string]bool, now time.Time) error {
	type limit struct {
		key              string
		resets, observed int64
	}
	rows, err := s.db.QueryContext(ctx, `SELECT limit_key,resets_at,observed_at FROM latest WHERE provider=? AND account=?`, provider, account)
	if err != nil {
		return err
	}
	var gone []limit
	for rows.Next() {
		var l limit
		if err := rows.Scan(&l.key, &l.resets, &l.observed); err != nil {
			rows.Close()
			return err
		}
		if !current[l.key] {
			gone = append(gone, l)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(gone) == 0 {
		return err
	}
	tolerance := int64(resetTolerance.Seconds())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, l := range gone {
		if l.resets > now.Unix() {
			if _, err := tx.ExecContext(ctx, `UPDATE windows SET ended_at=? WHERE provider=? AND account=? AND limit_key=?
				AND resets_at BETWEEN ? AND ? AND ended_at=0`, l.observed, provider, account, l.key, l.resets-tolerance, l.resets+tolerance); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM latest WHERE provider=? AND account=? AND limit_key=?`, provider, account, l.key); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Windows lists a provider's windows, most recent reset first. Codex and
// Antigravity move the reset time on an early reset, so a window overlapped by
// a later window of the same limit ended when that one began. Only a window on
// the same plan can end one, and never before that one was first seen: a
// window that contradicts the readings like that was read under the wrong
// account, not reset into. It may begin before the earlier window was last
// seen, though: a conversation still running can report the old window for
// minutes after the reset.
func (s *Store) Windows(ctx context.Context, provider string) ([]Window, error) {
	tolerance := int64(resetTolerance.Seconds())
	rows, err := s.db.QueryContext(ctx, `SELECT w.provider,w.account,w.plan,w.limit_key,w.label,w.window_minutes,w.resets_at,
		w.first_seen,w.last_seen,w.max_percent,w.last_percent,w.started_at,
		CASE WHEN w.ended_at>0 THEN w.ended_at ELSE COALESCE((SELECT MIN(n.resets_at-n.window_minutes*60) FROM windows n
			WHERE n.provider=w.provider AND n.account=w.account AND n.limit_key=w.limit_key AND n.window_minutes>0
			AND n.resets_at>w.resets_at+? AND n.resets_at-n.window_minutes*60<w.resets_at-?
			AND n.resets_at-n.window_minutes*60>=w.first_seen-?
			AND (n.plan=w.plan OR n.plan='' OR w.plan='')),0) END,
		COALESCE((SELECT MIN(r.observed_at) FROM readings r WHERE r.provider=w.provider AND r.account=w.account AND r.limit_key=w.limit_key
			AND r.observed_at BETWEEN w.first_seen AND w.last_seen AND r.used_percent>=w.max_percent
			AND r.resets_at BETWEEN w.resets_at-? AND w.resets_at+?),w.last_seen)
		FROM windows w WHERE w.provider=? ORDER BY w.resets_at DESC, w.started_at DESC, w.limit_key`,
		tolerance, tolerance, tolerance, tolerance, tolerance, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Window
	for rows.Next() {
		var w Window
		var resets, first, last, started, ended, grew int64
		if err := rows.Scan(&w.Provider, &w.Account, &w.Plan, &w.Key, &w.Label, &w.WindowMinutes, &resets,
			&first, &last, &w.MaxPercent, &w.LastPercent, &started, &ended, &grew); err != nil {
			return nil, err
		}
		w.ResetsAt, w.FirstSeen, w.LastSeen = time.Unix(resets, 0).UTC(), time.Unix(first, 0).UTC(), time.Unix(last, 0).UTC()
		w.GrewAt = time.Unix(grew, 0).UTC()
		if started > 0 {
			w.StartedAt = time.Unix(started, 0).UTC()
		}
		if ended > 0 {
			// Reported resets drift by seconds; a window ran when first seen.
			w.EndedAt = time.Unix(max(ended, first), 0).UTC()
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Latest lists the most recent reading of each of a provider's limits, as
// windows whose maximum is that reading. A limit that has not reset stays; one
// past its reset stays at 0% while it was part of the account's most recent
// reading, and goes once a newer reading no longer has it. Accounts removed
// from the current view are left out until a reading newer than their removal.
// A Claude limit that reset early starts where the window before it ended:
// Claude keeps the reset time then, so the window length alone would reach back
// into usage the reset already cleared. Other providers end windows only when a
// limit leaves the readings, which starts nothing. A limit resets when its
// running window does, whatever second the last reading rounded that to.
func (s *Store) Latest(ctx context.Context, provider string, now time.Time) ([]Window, error) {
	tolerance := int64(resetTolerance.Seconds())
	rows, err := s.db.QueryContext(ctx, `WITH newest AS (SELECT account, MAX(observed_at) AS at FROM latest WHERE provider=? GROUP BY account)
		SELECT l.provider,l.account,l.plan,l.limit_key,l.label,l.window_minutes,
			COALESCE((SELECT w.resets_at FROM windows AS w WHERE w.provider=l.provider AND w.account=l.account AND w.limit_key=l.limit_key
				AND w.resets_at BETWEEN l.resets_at-? AND l.resets_at+? AND w.ended_at=0 ORDER BY ABS(w.resets_at-l.resets_at) LIMIT 1),l.resets_at),
			l.observed_at,l.used_percent,
			COALESCE((SELECT MAX(MAX(w.started_at,w.ended_at)) FROM windows AS w WHERE w.provider=? AND w.provider=l.provider
				AND w.account=l.account AND w.limit_key=l.limit_key AND w.resets_at BETWEEN l.resets_at-? AND l.resets_at+?),0)
		FROM latest AS l JOIN newest AS n ON n.account=l.account
		WHERE l.provider=? AND (l.resets_at>? OR l.observed_at>=n.at-?) AND NOT EXISTS (SELECT 1 FROM hidden_accounts AS h
			WHERE h.provider=l.provider AND h.account=l.account AND h.hidden_at>=n.at)
		ORDER BY l.account, l.resets_at, l.limit_key`, provider, tolerance, tolerance, Claude, tolerance, tolerance, provider, now.Unix(), tolerance)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Window
	for rows.Next() {
		var w Window
		var resets, observed, started int64
		if err := rows.Scan(&w.Provider, &w.Account, &w.Plan, &w.Key, &w.Label, &w.WindowMinutes, &resets, &observed, &w.LastPercent, &started); err != nil {
			return nil, err
		}
		w.ResetsAt = time.Unix(resets, 0).UTC()
		if started > 0 {
			w.StartedAt = time.Unix(started, 0).UTC()
		}
		w.FirstSeen, w.LastSeen = time.Unix(observed, 0).UTC(), time.Unix(observed, 0).UTC()
		if resets <= now.Unix() {
			w.LastPercent = 0
		}
		w.MaxPercent = w.LastPercent
		out = append(out, w)
	}
	return out, rows.Err()
}

// HideAccount removes an account from the current view until a reading newer
// than at arrives; its windows and readings are kept.
func (s *Store) HideAccount(ctx context.Context, provider, account string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO hidden_accounts(provider,account,hidden_at) VALUES(?,?,?)
		ON CONFLICT(provider,account) DO UPDATE SET hidden_at=excluded.hidden_at`, provider, account, at.Unix())
	return err
}

// ShowAccount returns a removed account to the current view.
func (s *Store) ShowAccount(ctx context.Context, provider, account string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM hidden_accounts WHERE provider=? AND account=?`, provider, account)
	return err
}

// HiddenAccounts lists the accounts currently removed from the current view:
// those with no reading since their removal.
func (s *Store) HiddenAccounts(ctx context.Context, provider string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT h.account FROM hidden_accounts AS h WHERE h.provider=?
		AND h.hidden_at>=COALESCE((SELECT MAX(observed_at) FROM latest AS l WHERE l.provider=h.provider AND l.account=h.account),0)`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var account string
		if err := rows.Scan(&account); err != nil {
			return nil, err
		}
		out[account] = true
	}
	return out, rows.Err()
}

// Readings lists the readings observed from since through until, oldest first.
func (s *Store) Readings(ctx context.Context, since, until time.Time) ([]Observation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT provider,account,plan,limit_key,label,window_minutes,used_percent,resets_at,observed_at
		FROM readings WHERE observed_at>=? AND observed_at<=? ORDER BY observed_at`, since.Unix(), until.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Observation
	for rows.Next() {
		var r Observation
		var resets, observed int64
		if err := rows.Scan(&r.Provider, &r.Account, &r.Plan, &r.Key, &r.Label, &r.WindowMinutes, &r.UsedPercent, &resets, &observed); err != nil {
			return nil, err
		}
		r.ResetsAt, r.ObservedAt = time.Unix(resets, 0).UTC(), time.Unix(observed, 0).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// hasWindow reports whether a window with this key resets at reset.
func (s *Store) hasWindow(ctx context.Context, provider, account, key string, reset time.Time) (bool, error) {
	r := reset.Unix()
	tolerance := int64(resetTolerance.Seconds())
	var found int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM windows WHERE provider=? AND account=? AND limit_key=?
		AND resets_at BETWEEN ? AND ? LIMIT 1`, provider, account, key, r-tolerance, r+tolerance).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// HistoryPrefix marks an account recorded before account tracking began. It
// is named after its plan and the reset of its longest window.
const HistoryPrefix = "history:"

// historyAccount returns the account of a snapshot taken before account
// tracking began. A window that already belongs to a known account (adopted
// earlier, or assigned directly) keeps that account, so reading old
// conversations again, as when Codex rewrites them, does not split it off.
// Otherwise it is the unknown account whose window anchorKey resets at reset,
// reusing an existing one when the reset drifted by a few seconds.
func (s *Store) historyAccount(ctx context.Context, plan, anchorKey string, reset time.Time) (string, error) {
	account, err := s.windowAccount(ctx, plan, anchorKey, reset)
	if err != nil || account != "" {
		return account, err
	}
	// A window still at 0% has no row in windows yet, but its minutes may
	// already be recorded under the reset Codex reported then.
	used, err := s.historyUsers(ctx, plan, reset.Unix())
	if err != nil || len(used) > 0 {
		return cmp.Or(used...), err
	}
	return HistoryPrefix + plan + ":" + strconv.FormatInt(reset.Unix(), 10), nil
}

// windowAccount returns the account whose recorded window anchorKey resets at
// reset, preferring a known account to an unknown one, or "" when no account
// has that window.
func (s *Store) windowAccount(ctx context.Context, plan, anchorKey string, reset time.Time) (string, error) {
	var account string
	r := reset.Unix()
	tolerance := int64(resetTolerance.Seconds())
	err := s.db.QueryRowContext(ctx, `SELECT account FROM windows WHERE provider=? AND account<>'' AND account NOT LIKE ?
		AND limit_key=? AND resets_at BETWEEN ? AND ? AND (plan=? OR plan='' OR ?='')
		ORDER BY ABS(resets_at-?) LIMIT 1`,
		Codex, HistoryPrefix+"%", anchorKey, r-tolerance, r+tolerance, plan, plan, r).Scan(&account)
	if err == nil {
		return account, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	// A snapshot that names no plan (a subscription's review agent) is in
	// the window of any plan, and one that names a plan in the window of none.
	err = s.db.QueryRowContext(ctx, `SELECT account FROM windows WHERE provider=? AND limit_key=? AND resets_at BETWEEN ? AND ?
		AND (account LIKE ? OR account LIKE ? OR (?='' AND account LIKE ?))
		ORDER BY account LIKE ? DESC, ABS(resets_at-?) LIMIT 1`,
		Codex, anchorKey, r-tolerance, r+tolerance, HistoryPrefix+plan+":%", HistoryPrefix+":%", plan, HistoryPrefix+"%",
		HistoryPrefix+plan+":%", r).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return account, err
}

// historyUsers returns the unknown accounts that used Codex in some minute
// and are named after a reset within resetTolerance of r, closest first, whose
// plan can be plan.
func (s *Store) historyUsers(ctx context.Context, plan string, r int64) ([]string, error) {
	// A range rather than LIKE, so the account index is used.
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT account FROM codex_usage_accounts WHERE account>=? AND account<?`,
		HistoryPrefix, HistoryPrefix[:len(HistoryPrefix)-1]+";")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type candidate struct {
		id       string
		distance int64
	}
	var found []candidate
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		rest := strings.TrimPrefix(id, HistoryPrefix)
		cut := strings.LastIndexByte(rest, ':')
		if cut < 0 || !historyFitsPlan(id, plan) {
			continue
		}
		reset, err := strconv.ParseInt(rest[cut+1:], 10, 64)
		if err != nil || abs64(reset-r) > int64(resetTolerance.Seconds()) {
			continue
		}
		found = append(found, candidate{id, abs64(reset - r)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(found, func(a, b candidate) int { return cmp.Compare(a.distance, b.distance) })
	out := make([]string, len(found))
	for i, c := range found {
		out[i] = c.id
	}
	return out, nil
}

// historyFitsPlan reports whether an unknown account can be one on plan: named
// after the same plan, or either of the two not known.
func historyFitsPlan(id, plan string) bool {
	named, _, _ := strings.Cut(strings.TrimPrefix(id, HistoryPrefix), ":")
	return plan == "" || named == "" || named == plan
}

// adoptHistory gives a known account on plan the unknown history whose longest
// window is the one this account is in now.
func (s *Store) adoptHistory(ctx context.Context, account, plan, anchorKey string, reset time.Time) error {
	r := reset.Unix()
	tolerance := int64(resetTolerance.Seconds())
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT account FROM windows WHERE provider=? AND account LIKE ? AND limit_key=?
		AND resets_at BETWEEN ? AND ?`, Codex, HistoryPrefix+"%", anchorKey, r-tolerance, r+tolerance)
	if err != nil {
		return err
	}
	var unknown []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if historyFitsPlan(id, plan) {
			unknown = append(unknown, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// Minutes recorded while the window still read 0% are adopted with it.
	used, err := s.historyUsers(ctx, plan, r)
	if err != nil {
		return err
	}
	for _, id := range used {
		if !slices.Contains(unknown, id) {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range unknown {
		for table, onConflict := range map[string]string{"readings": readingWins, "latest": latestWins} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(provider,account,limit_key,plan,label,window_minutes,used_percent,resets_at,observed_at)
				SELECT provider,?,limit_key,plan,label,window_minutes,used_percent,resets_at,observed_at FROM `+table+`
				WHERE provider=? AND account=?`+onConflict, account, Codex, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE provider=? AND account=?`, Codex, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE windows SET account=? WHERE provider=? AND account=?`, account, Codex, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE codex_usage_accounts SET account=? WHERE account=?`, account, id); err != nil {
			return err
		}
	}
	// The adopted window may already exist under the known account too, more
	// than once: the first copy takes in all the others.
	// What a window says now is what the copy read last says.
	if _, err := tx.ExecContext(ctx, `WITH copies AS (SELECT k.id AS keep, x.*
			FROM windows AS k JOIN windows AS x ON x.provider=k.provider AND x.account=k.account AND x.limit_key=k.limit_key
			AND x.started_at=k.started_at AND x.id>=k.id AND ABS(x.resets_at-k.resets_at)<=?
			WHERE k.provider=? AND k.account=?)
		UPDATE windows AS w SET first_seen=d.first_seen, last_seen=d.last_seen, max_percent=d.max_percent,
		resets_at=d.resets_at, window_minutes=d.window_minutes, last_percent=d.last_percent, ended_at=d.ended_at,
		plan=COALESCE(d.plan, w.plan), label=COALESCE(d.label, w.label)
		FROM (SELECT keep, MIN(first_seen) AS first_seen, MAX(last_seen) AS last_seen, MAX(max_percent) AS max_percent,
			MIN(resets_at) AS resets_at, MAX(window_minutes) AS window_minutes,
			(SELECT c.last_percent FROM copies AS c WHERE c.keep=g.keep ORDER BY c.last_seen DESC, c.last_percent DESC LIMIT 1) AS last_percent,
			(SELECT c.ended_at FROM copies AS c WHERE c.keep=g.keep ORDER BY c.last_seen DESC, c.id LIMIT 1) AS ended_at,
			(SELECT c.plan FROM copies AS c WHERE c.keep=g.keep AND c.plan<>'' ORDER BY c.last_seen DESC, c.id LIMIT 1) AS plan,
			(SELECT c.label FROM copies AS c WHERE c.keep=g.keep AND c.label<>'' ORDER BY c.last_seen DESC, c.id LIMIT 1) AS label
			FROM copies AS g GROUP BY keep HAVING COUNT(*)>1) AS d WHERE w.id=d.keep`, tolerance, Codex, account); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM windows WHERE provider=? AND account=? AND EXISTS (
		SELECT 1 FROM windows AS keep WHERE keep.provider=windows.provider AND keep.account=windows.account
		AND keep.limit_key=windows.limit_key AND keep.started_at=windows.started_at AND keep.id<windows.id
		AND ABS(keep.resets_at-windows.resets_at)<=?)`,
		Codex, account, tolerance); err != nil {
		return err
	}
	if err := keepLastReadings(ctx, tx, Codex, account, 0); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.forgetSpans()
	return nil
}

// putUsageAccounts records which account used Codex at each time (Unix
// seconds) in a home.
func (s *Store) putUsageAccounts(ctx context.Context, home string, times map[int64]string) error {
	if len(times) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for at, account := range times {
		if _, err := tx.ExecContext(ctx, `INSERT INTO codex_usage_accounts(home,at,account) VALUES(?,?,?)
			ON CONFLICT(home,at) DO UPDATE SET account=excluded.account WHERE account<>excluded.account`, home, at, account); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.forgetSpans()
	return nil
}

// dropUsageAccounts removes the times of a home that its rollouts, read again,
// do not have: those in wrong, and a minute written before 1.1.24 that times
// or wrong now tell to the second. Those in times stay, and so do those in
// pending, whose account is still to be told.
func (s *Store) dropUsageAccounts(ctx context.Context, home string, times map[int64]string, pending, wrong map[int64]bool) error {
	gone := map[int64]bool{}
	for at := range wrong {
		gone[at], gone[at-at%60] = true, true
	}
	for at := range times {
		gone[at-at%60] = true
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for at := range gone {
		if times[at] != "" || pending[at] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM codex_usage_accounts WHERE home=? AND at=?`, home, at); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.forgetSpans()
	return nil
}

// correctLimit makes the readings and windows of one of an account's limits
// tell what they would without the mistaken readings and with the real ones,
// oldest first, which only the windows still there take. A window that nothing
// but mistaken readings tell of stays as it is.
func (s *Store) correctLimit(ctx context.Context, provider, account, key string, mistaken []reading, real []Observation) error {
	tolerance := int64(resetTolerance.Seconds())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	type window struct {
		id, resets, first, last int64
		peak, percent           float64
		plan, label             string
		minutes                 int
		// had are its readings, wrong the mistaken ones among them, and told
		// what else tells of it.
		had, wrong, told []Observation
	}
	var windows []*window
	rows, err := tx.QueryContext(ctx, `SELECT id,resets_at,first_seen,last_seen,max_percent,last_percent,plan,label,window_minutes FROM windows
		WHERE provider=? AND account=? AND limit_key=? ORDER BY ended_at>0,id`, provider, account, key)
	if err != nil {
		return err
	}
	for rows.Next() {
		w := &window{}
		if err := rows.Scan(&w.id, &w.resets, &w.first, &w.last, &w.peak, &w.percent, &w.plan, &w.label, &w.minutes); err != nil {
			rows.Close()
			return err
		}
		windows = append(windows, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// The window a reset belongs to, or nil.
	windowOf := func(resets int64) *window {
		var found *window
		for _, w := range windows {
			if off := abs64(w.resets - resets); off <= tolerance && (found == nil || off < abs64(found.resets-resets)) {
				found = w
			}
		}
		return found
	}
	wrongAt := map[int64][]reading{}
	for _, r := range mistaken {
		if r.percent > 0 {
			wrongAt[r.at] = append(wrongAt[r.at], r)
		}
	}
	isWrong := func(w *window, percent float64, at int64) bool {
		return slices.ContainsFunc(wrongAt[at], func(r reading) bool { return r.percent == percent && abs64(r.resets-w.resets) <= tolerance })
	}
	rows, err = tx.QueryContext(ctx, `SELECT plan,label,window_minutes,used_percent,resets_at,observed_at FROM readings
		WHERE provider=? AND account=? AND limit_key=?`, provider, account, key)
	if err != nil {
		return err
	}
	for rows.Next() {
		o := Observation{Provider: provider, Account: account, Key: key}
		var resets, at int64
		if err := rows.Scan(&o.Plan, &o.Label, &o.WindowMinutes, &o.UsedPercent, &resets, &at); err != nil {
			rows.Close()
			return err
		}
		o.ResetsAt, o.ObservedAt = time.Unix(resets, 0), time.Unix(at, 0)
		if w := windowOf(resets); w == nil {
			continue
		} else if isWrong(w, o.UsedPercent, at) {
			w.wrong = append(w.wrong, o)
		} else {
			w.had = append(w.had, o)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, o := range real {
		if w := windowOf(o.ResetsAt.Unix()); w != nil {
			w.told = append(w.told, o)
		}
	}
	for _, w := range windows {
		if !isWrong(w, w.percent, w.last) {
			w.told = append(w.told, Observation{Provider: provider, Account: account, Plan: w.plan, Key: key, Label: w.label,
				WindowMinutes: w.minutes, UsedPercent: w.percent, ResetsAt: time.Unix(w.resets, 0), ObservedAt: time.Unix(w.last, 0)})
		}
		all := slices.Concat(w.had, w.told)
		if len(all) == 0 {
			continue
		}
		for _, o := range w.wrong {
			if _, err := tx.ExecContext(ctx, `DELETE FROM readings WHERE provider=? AND account=? AND limit_key=? AND observed_at=?`,
				provider, account, key, o.ObservedAt.Unix()); err != nil {
				return err
			}
		}
		for _, o := range w.told {
			if err := putReading(ctx, tx, o); err != nil {
				return err
			}
		}
		resets, first, peak, last := w.resets, all[0].ObservedAt.Unix(), 0.0, all[0]
		for _, o := range all {
			resets, first, peak = min(resets, o.ResetsAt.Unix()), min(first, o.ObservedAt.Unix()), max(peak, o.UsedPercent)
			// Of one second the highest, like Observe.
			if cmp.Or(cmp.Compare(o.ObservedAt.Unix(), last.ObservedAt.Unix()), cmp.Compare(o.UsedPercent, last.UsedPercent)) > 0 {
				last = o
			}
		}
		// What a mistaken reading does not tell comes from a reading that was
		// not kept, or whose rollout is gone.
		if !slices.ContainsFunc(wrongAt[w.first], func(r reading) bool { return abs64(r.resets-w.resets) <= tolerance }) {
			first = min(first, w.first)
		}
		if !slices.ContainsFunc(mistaken, func(r reading) bool { return r.percent == w.peak && abs64(r.resets-w.resets) <= tolerance }) {
			peak = max(peak, w.peak)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE windows SET plan=?,resets_at=?,first_seen=?,last_seen=?,max_percent=?,last_percent=? WHERE id=?`,
			cmp.Or(last.Plan, w.plan), resets, first, last.ObservedAt.Unix(), peak, last.UsedPercent, w.id); err != nil {
			return err
		}
	}
	// A reading like the one before it adds nothing.
	if _, err := tx.ExecContext(ctx, `DELETE FROM readings WHERE rowid IN (SELECT id FROM (SELECT rowid AS id,
		used_percent=LAG(used_percent) OVER series AND ABS(resets_at-LAG(resets_at) OVER series)<=? AS same FROM readings
		WHERE provider=? AND account=? AND limit_key=? WINDOW series AS (ORDER BY observed_at)) WHERE same)`,
		tolerance, provider, account, key); err != nil {
		return err
	}
	return tx.Commit()
}

// dropLatest removes a provider's latest readings that mistaken picks.
func (s *Store) dropLatest(ctx context.Context, provider string, mistaken func(account string, r reading) bool) error {
	rows, err := s.db.QueryContext(ctx, `SELECT account,limit_key,used_percent,resets_at,observed_at FROM latest WHERE provider=?`, provider)
	if err != nil {
		return err
	}
	type limit struct{ account, key string }
	var gone []limit
	for rows.Next() {
		var account string
		var r reading
		if err := rows.Scan(&account, &r.key, &r.percent, &r.resets, &r.at); err != nil {
			rows.Close()
			return err
		}
		if mistaken(account, r) {
			gone = append(gone, limit{account, r.key})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range gone {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM latest WHERE provider=? AND account=? AND limit_key=?`, provider, l.account, l.key); err != nil {
			return err
		}
	}
	return nil
}

// usageSpan is a run of recorded times in one home that all name the same
// account, from the first to the last of them.
type usageSpan struct {
	home, account string
	first, last   time.Time
}

// usageSpans returns every home's runs, oldest first.
func (s *Store) usageSpans(ctx context.Context) ([]usageSpan, error) {
	s.spansMu.Lock()
	defer s.spansMu.Unlock()
	if s.spans != nil {
		return s.spans, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT home,at,account FROM codex_usage_accounts ORDER BY home,at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	spans := []usageSpan{}
	for rows.Next() {
		var home, account string
		var unix int64
		if err := rows.Scan(&home, &unix, &account); err != nil {
			return nil, err
		}
		at := time.Unix(unix, 0).UTC()
		if n := len(spans); n > 0 && spans[n-1].home == home && spans[n-1].account == account {
			spans[n-1].last = at
			continue
		}
		spans = append(spans, usageSpan{home: home, account: account, first: at, last: at})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.spans = spans
	return spans, nil
}

// forgetSpans has the runs read again after the recorded times changed.
func (s *Store) forgetSpans() {
	s.spansMu.Lock()
	defer s.spansMu.Unlock()
	s.spans = nil
}

// TimeRange is a half-open span of time.
type TimeRange struct{ Since, Until time.Time }

// HomeRange is a span of time in one Codex home.
type HomeRange struct {
	Home string
	TimeRange
}

// CodexUsageRanges returns the spans within [since, until) in which account
// was the one counting Codex usage, each in the home where it did: two homes
// signed in to different accounts at once count each to its own account.
// Each recorded time holds until the home's next one: up to a minute when it
// is another account's, as a time written before 1.1.24 stands for its whole
// minute, and on to the next time when it is the same account's.
func (s *Store) CodexUsageRanges(ctx context.Context, account string, since, until time.Time) ([]HomeRange, error) {
	spans, err := s.usageSpans(ctx)
	if err != nil {
		return nil, err
	}
	var out []HomeRange
	for i, span := range spans {
		if span.account != account {
			continue
		}
		start, end := span.first, span.last.Add(time.Minute)
		if i+1 < len(spans) && spans[i+1].home == span.home && spans[i+1].first.Before(end) {
			end = spans[i+1].first
		}
		if start.Before(since) {
			start = since
		}
		if end.After(until) {
			end = until
		}
		if end.After(start) {
			out = append(out, HomeRange{Home: span.home, TimeRange: TimeRange{Since: start, Until: end}})
		}
	}
	return out, nil
}

func abs64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

// RecordAccount notes that account was signed in at observedAt within scope
// (a Codex home, for example) and keeps its latest email and plan.
func (s *Store) RecordAccount(ctx context.Context, provider, scope string, account Account, observedAt time.Time) error {
	return s.RecordAccountChange(ctx, provider, scope, account, observedAt, time.Time{})
}

// RecordAccountChange is RecordAccount for a sign-in whose file was last
// written at changedAt. When the account differs from the one before, the
// switch is logged at changedAt rather than when it was noticed, provided it
// falls after the previous entry and no later than observedAt: a restored
// file can keep an old modification time, which must not rewrite history.
func (s *Store) RecordAccountChange(ctx context.Context, provider, scope string, account Account, observedAt, changedAt time.Time) error {
	if account.ID == "" {
		return nil
	}
	at := observedAt.Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO accounts(provider,id,email,plan,first_seen,last_seen) VALUES(?,?,?,?,?,?)
		ON CONFLICT(provider,id) DO UPDATE SET email=CASE WHEN excluded.email<>'' THEN excluded.email ELSE email END,
		plan=CASE WHEN excluded.plan<>'' THEN excluded.plan ELSE plan END,
		first_seen=MIN(first_seen, excluded.first_seen), last_seen=MAX(last_seen, excluded.last_seen)`,
		provider, account.ID, account.Email, account.Plan, at, at); err != nil {
		return err
	}
	var current string
	var previous int64
	err = tx.QueryRowContext(ctx, `SELECT account,observed_at FROM account_log WHERE provider=? AND scope=? ORDER BY observed_at DESC LIMIT 1`,
		provider, scope).Scan(&current, &previous)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO account_log(provider,scope,observed_at,account) VALUES(?,?,?,?)`,
			provider, scope, at, account.ID)
	case err == nil && current != account.ID:
		switched := at
		if changed := changedAt.Unix(); !changedAt.IsZero() && changed > previous && changed <= at {
			switched = changed
		}
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO account_log(provider,scope,observed_at,account) VALUES(?,?,?,?)`,
			provider, scope, switched, account.ID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// signIn is one entry of the log of accounts signed in within a scope.
type signIn struct {
	at      time.Time
	account string
}

// accountLogEntries lists who signed in within scope and when, oldest first.
func (s *Store) accountLogEntries(ctx context.Context, provider, scope string) ([]signIn, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT observed_at,account FROM account_log WHERE provider=? AND scope=? ORDER BY observed_at`,
		provider, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []signIn
	for rows.Next() {
		var at int64
		var e signIn
		if err := rows.Scan(&at, &e.account); err != nil {
			return nil, err
		}
		e.at = time.Unix(at, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// AccountRanges returns the spans within [since, until) in which account was
// the one signed in within scope. Time before the first recorded sign-in
// belongs to the first account recorded. With nothing recorded, ok is false.
func (s *Store) AccountRanges(ctx context.Context, provider, scope, account string, since, until time.Time) (ranges []TimeRange, ok bool, err error) {
	log, err := s.accountLogEntries(ctx, provider, scope)
	if err != nil || len(log) == 0 {
		return nil, false, err
	}
	for i, e := range log {
		if e.account != account {
			continue
		}
		start, end := e.at, until
		if i == 0 {
			start = since
		}
		if i+1 < len(log) {
			end = log[i+1].at
		}
		if start.Before(since) {
			start = since
		}
		if end.After(until) {
			end = until
		}
		if !end.After(start) {
			continue
		}
		if n := len(ranges); n > 0 && !ranges[n-1].Until.Before(start) {
			ranges[n-1].Until = end
		} else {
			ranges = append(ranges, TimeRange{Since: start, Until: end})
		}
	}
	return ranges, true, nil
}

// accountPlan returns the plan last recorded for an account, or "".
func (s *Store) accountPlan(ctx context.Context, provider, id string) (string, error) {
	var plan string
	err := s.db.QueryRowContext(ctx, `SELECT plan FROM accounts WHERE provider=? AND id=?`, provider, id).Scan(&plan)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return plan, err
}

// ownsReset reports whether account has used a window of key that resets at
// reset. Readings at 0% are left out: their reset slides with the clock, so
// two untouched accounts can report the same one.
func (s *Store) ownsReset(ctx context.Context, provider, account, key string, reset time.Time) (bool, error) {
	r, tolerance := reset.Unix(), int64(resetTolerance.Seconds())
	var found int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM windows WHERE provider=? AND account=? AND limit_key=? AND resets_at BETWEEN ? AND ?
		UNION ALL SELECT 1 FROM latest WHERE provider=? AND account=? AND limit_key=? AND used_percent>0 AND resets_at BETWEEN ? AND ? LIMIT 1`,
		provider, account, key, r-tolerance, r+tolerance, provider, account, key, r-tolerance, r+tolerance).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// retireLatest drops an account's current readings under prefix that a
// complete reading taken at at no longer reports. Their windows are kept as
// they are: a limit missing from one reading has not necessarily reset.
func (s *Store) retireLatest(ctx context.Context, provider, account, prefix string, current map[string]bool, at time.Time) error {
	rows, err := s.db.QueryContext(ctx, `SELECT limit_key FROM latest WHERE provider=? AND account=? AND observed_at<?`,
		provider, account, at.Unix())
	if err != nil {
		return err
	}
	var gone []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		if strings.HasPrefix(key, prefix) && !current[key] {
			gone = append(gone, key)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, key := range gone {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM latest WHERE provider=? AND account=? AND limit_key=? AND observed_at<?`,
			provider, account, key, at.Unix()); err != nil {
			return err
		}
	}
	return nil
}

// HistoryAccounts lists the unknown accounts that still own windows.
func (s *Store) HistoryAccounts(ctx context.Context, provider string) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT account, MAX(plan), MIN(first_seen), MAX(last_seen) FROM windows
		WHERE provider=? AND account LIKE ? GROUP BY account ORDER BY MAX(last_seen) DESC`, provider, HistoryPrefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		a := Account{Provider: provider, Unknown: true}
		var first, last int64
		if err := rows.Scan(&a.ID, &a.Plan, &first, &last); err != nil {
			return nil, err
		}
		a.FirstSeen, a.LastSeen = time.Unix(first, 0).UTC(), time.Unix(last, 0).UTC()
		parts := strings.Split(strings.TrimPrefix(a.ID, HistoryPrefix), ":")
		if len(parts) == 2 {
			// A name without a plan keeps the plan its windows report.
			a.Plan = cmp.Or(parts[0], a.Plan)
			if unix, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
				a.AnchorResetsAt = time.Unix(unix, 0).UTC()
			}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Accounts lists the accounts seen for a provider.
func (s *Store) Accounts(ctx context.Context, provider string) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT provider,id,email,plan,first_seen,last_seen FROM accounts WHERE provider=? ORDER BY last_seen DESC`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var first, last int64
		if err := rows.Scan(&a.Provider, &a.ID, &a.Email, &a.Plan, &first, &last); err != nil {
			return nil, err
		}
		a.FirstSeen, a.LastSeen = time.Unix(first, 0).UTC(), time.Unix(last, 0).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// fileCursor is how far a rollout was read: offset into it, its size and
// modification time then (0 when not known), a hash of the bytes before offset
// ("" when not known), whether that part has records at the rollout's opening
// time, and its token counter there.
type fileCursor struct {
	offset, size, modified int64
	boundary               string
	flat                   bool
	counter                tokenCounter
}

func (s *Store) cursor(ctx context.Context, path string) (fileCursor, error) {
	var c fileCursor
	err := s.db.QueryRowContext(ctx, `SELECT offset,size,modified,boundary,flat,counter_input,counter_output,counter_told
		FROM file_cursors WHERE path=?`, path).
		Scan(&c.offset, &c.size, &c.modified, &c.boundary, &c.flat, &c.counter.Input, &c.counter.Output, &c.counter.told)
	if errors.Is(err, sql.ErrNoRows) {
		return fileCursor{}, nil
	}
	return c, err
}

func (s *Store) putCursor(ctx context.Context, path string, c fileCursor) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO file_cursors(path,offset,size,modified,boundary,flat,counter_input,counter_output,counter_told)
		VALUES(?,?,?,?,?,?,?,?,?)`,
		path, c.offset, c.size, c.modified, c.boundary, c.flat, c.counter.Input, c.counter.Output, c.counter.told)
	return err
}

func (s *Store) meta(ctx context.Context, key string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

func (s *Store) setMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}
