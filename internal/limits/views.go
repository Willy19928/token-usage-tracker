package limits

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"tokenusage/internal/sqlitedb"
)

// Windows lists a provider's windows, most recent reset first. Codex and
// Antigravity move the reset time on an early reset, so a window overlapped by
// a later window of the same limit ended when that one began. Only a window on
// the same plan can end one, and never before that one was first seen: a
// window that contradicts the readings like that was read under the wrong
// account, not reset into. It may begin before the earlier window was last
// seen, though: a conversation still running can report the old window for
// minutes after the reset.
func (s *Store) Windows(ctx context.Context, provider string) ([]Window, error) {
	return sqlitedb.Collect(ctx, s.db, func(rows *sql.Rows, w *Window) error {
		err := rows.Scan(&w.Provider, &w.Account, &w.Plan, &w.Key, &w.Label, &w.WindowMinutes, sqlitedb.Unix(&w.ResetsAt),
			sqlitedb.Unix(&w.FirstSeen), sqlitedb.Unix(&w.LastSeen), &w.MaxPercent, &w.LastPercent,
			sqlitedb.Unix(&w.StartedAt), sqlitedb.Unix(&w.EndedAt), sqlitedb.Unix(&w.GrewAt))
		if !w.EndedAt.IsZero() && w.EndedAt.Before(w.FirstSeen) {
			// Reported resets drift by seconds; a window ran when first seen.
			w.EndedAt = w.FirstSeen
		}
		return err
	}, `SELECT w.provider,w.account,w.plan,w.limit_key,w.label,w.window_minutes,w.resets_at,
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
		toleranceSeconds, toleranceSeconds, toleranceSeconds, toleranceSeconds, toleranceSeconds, provider)
}

// Latest lists the most recent reading of each of a provider's limits, as
// windows whose maximum is that reading. A limit that has not reset stays; one
// past its reset stays at 0% while it was part of the account's most recent
// reading, and goes once a newer reading no longer has it. Accounts removed
// from the current view are left out until a reading newer than their removal.
// A limit that reset early and kept its reset time starts where the window
// before it ended: the window length alone would reach back into usage the
// reset already cleared. A window that ended because its limit left the
// readings starts nothing. A limit resets when its
// running window does, whatever second the last reading rounded that to.
func (s *Store) Latest(ctx context.Context, provider string, now time.Time) ([]Window, error) {
	return sqlitedb.Collect(ctx, s.db, func(rows *sql.Rows, w *Window) error {
		err := rows.Scan(&w.Provider, &w.Account, &w.Plan, &w.Key, &w.Label, &w.WindowMinutes, sqlitedb.Unix(&w.ResetsAt),
			sqlitedb.Unix(&w.LastSeen), &w.LastPercent, sqlitedb.Unix(&w.StartedAt))
		if w.ResetsAt.Unix() <= now.Unix() {
			w.LastPercent = 0
		}
		w.FirstSeen, w.MaxPercent = w.LastSeen, w.LastPercent
		return err
	}, `WITH newest AS (SELECT account, MAX(observed_at) AS at FROM latest WHERE provider=? GROUP BY account)
		SELECT l.provider,l.account,l.plan,l.limit_key,l.label,l.window_minutes,
			COALESCE((SELECT w.resets_at FROM windows AS w WHERE w.provider=l.provider AND w.account=l.account AND w.limit_key=l.limit_key
				AND w.resets_at BETWEEN l.resets_at-? AND l.resets_at+? AND w.ended_at=0 ORDER BY ABS(w.resets_at-l.resets_at) LIMIT 1),l.resets_at),
			l.observed_at,l.used_percent,
			COALESCE((SELECT MAX(CASE WHEN w.reset_early THEN w.ended_at ELSE w.started_at END) FROM windows AS w WHERE w.provider=l.provider
				AND w.account=l.account AND w.limit_key=l.limit_key AND w.resets_at BETWEEN l.resets_at-? AND l.resets_at+?),0)
		FROM latest AS l JOIN newest AS n ON n.account=l.account
		WHERE l.provider=? AND (l.resets_at>? OR l.observed_at>=n.at-?) AND NOT EXISTS (SELECT 1 FROM hidden_accounts AS h
			WHERE h.provider=l.provider AND h.account=l.account AND h.hidden_at>=n.at)
		ORDER BY l.account, l.resets_at, l.limit_key`, provider, toleranceSeconds, toleranceSeconds, toleranceSeconds, toleranceSeconds, provider, now.Unix(), toleranceSeconds)
}

// Readings lists the readings observed from since through until, oldest first.
func (s *Store) Readings(ctx context.Context, since, until time.Time) ([]Observation, error) {
	var out []Observation
	err := eachReading(ctx, s.db, func(o Observation) { out = append(out, o) },
		`observed_at>=? AND observed_at<=? ORDER BY observed_at`, since.Unix(), until.Unix())
	return out, err
}

// eachReading hands the chart's readings that a condition selects to fn.
func eachReading(ctx context.Context, db sqlitedb.Querier, fn func(Observation), where string, args ...any) error {
	return sqlitedb.Each(ctx, db, func(rows *sql.Rows) error {
		var o Observation
		if err := rows.Scan(&o.Provider, &o.Account, &o.Key, &o.Plan, &o.Label, &o.WindowMinutes, &o.UsedPercent,
			sqlitedb.Unix(&o.ResetsAt), sqlitedb.Unix(&o.ObservedAt)); err != nil {
			return err
		}
		fn(o)
		return nil
	}, `SELECT `+readingColumns+` FROM readings WHERE `+where, args...)
}

// hasWindow reports whether a window with this key resets at reset.
func (s *Store) hasWindow(ctx context.Context, provider, account, key string, reset time.Time) (bool, error) {
	r := reset.Unix()
	return sqlitedb.Exists(ctx, s.db, `SELECT 1 FROM windows WHERE provider=? AND account=? AND limit_key=?
		AND resets_at BETWEEN ? AND ?`, provider, account, key, r-toleranceSeconds, r+toleranceSeconds)
}

// hasSummaryLimits reports whether an Antigravity account has had limits of the
// quota summary, whose keys do not name a window length as those of a model do.
func (s *Store) hasSummaryLimits(ctx context.Context, account string) (bool, error) {
	return sqlitedb.Exists(ctx, s.db, `SELECT 1 FROM windows WHERE provider=?1 AND account=?2 AND NOT `+modelKey("limit_key")+`
		UNION ALL SELECT 1 FROM latest WHERE provider=?1 AND account=?2 AND NOT `+modelKey("limit_key"), Antigravity, account)
}

// The key of one Antigravity model's limit ends in its window's length; that
// of a limit of the quota summary does not.
var modelKeyEnds = []string{":300", ":10080"}

// OfModel reports whether the window is one model's view of a quota that other
// models can share.
func (w Window) OfModel() bool {
	return w.Provider == Antigravity && slices.ContainsFunc(modelKeyEnds, func(end string) bool { return strings.HasSuffix(w.Key, end) })
}

// modelKey is the condition for column to be such a key.
func modelKey(column string) string {
	return `(` + column + ` LIKE '%` + strings.Join(modelKeyEnds, `' OR `+column+` LIKE '%`) + `')`
}

// runningReset is when the window of the latest reading of a limit resets, or
// zero when it has by now or there is none.
func (s *Store) runningReset(ctx context.Context, provider, account, key string, now time.Time) (time.Time, error) {
	var resets time.Time
	_, err := sqlitedb.Row(ctx, s.db, []any{sqlitedb.Unix(&resets)}, `SELECT resets_at FROM latest
		WHERE provider=? AND account=? AND limit_key=? AND resets_at>?`, provider, account, key, now.Unix())
	return resets, err
}

// ownsReset reports whether account has used a window of key that resets at
// reset. Readings at 0% are left out: their reset slides with the clock, so
// two untouched accounts can report the same one.
func (s *Store) ownsReset(ctx context.Context, provider, account, key string, reset time.Time) (bool, error) {
	r := reset.Unix()
	return sqlitedb.Exists(ctx, s.db, `SELECT 1 FROM windows WHERE provider=? AND account=? AND limit_key=? AND resets_at BETWEEN ? AND ?
		UNION ALL SELECT 1 FROM latest WHERE provider=? AND account=? AND limit_key=? AND used_percent>0 AND resets_at BETWEEN ? AND ?`,
		provider, account, key, r-toleranceSeconds, r+toleranceSeconds, provider, account, key, r-toleranceSeconds, r+toleranceSeconds)
}
