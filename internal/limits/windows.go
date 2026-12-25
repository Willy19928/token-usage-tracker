package limits

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/sqlitedb"
)

// resetDrop is how many points a limit has to fall, to a fifth or less, for a
// used reading to follow an early reset. Smaller falls within a window are
// corrections, a raised limit or, with Antigravity, use it gives back bit by
// bit, and a change of plan moves the percentage without a reset.
const resetDrop = 10

// fellFar reports whether a limit read at percent, last read at before, was
// reset in between.
func fellFar(before, percent float64) bool {
	return before-percent >= resetDrop && percent*5 <= before
}

// readingColumns are the columns of a reading, in the chart's table readings
// and in latest.
const readingColumns = `provider,account,limit_key,plan,label,window_minutes,used_percent,resets_at,observed_at`

// joins are the clauses with which a reading joins those tables.
var joins = map[string]string{
	"readings": ` ON CONFLICT(provider,account,limit_key,observed_at) DO UPDATE SET plan=excluded.plan,label=excluded.label,
		window_minutes=excluded.window_minutes,used_percent=excluded.used_percent,resets_at=excluded.resets_at WHERE ` + wins("readings"),
	"latest": ` ON CONFLICT(provider,account,limit_key) DO UPDATE SET plan=excluded.plan,label=excluded.label,
		window_minutes=excluded.window_minutes,used_percent=excluded.used_percent,resets_at=excluded.resets_at,observed_at=excluded.observed_at
		WHERE (excluded.observed_at>latest.observed_at OR (excluded.observed_at=latest.observed_at AND ` + wins("latest") + `))
		AND NOT (` + late("excluded") + ` AND latest.resets_at>excluded.resets_at+` + strconv.FormatInt(toleranceSeconds, 10) + `)`,
}

// late is the condition for a reading of table to have been made after its
// own window's reset: a window that is over, still reported for a while.
func late(table string) string {
	return fmt.Sprintf(`%[1]s.observed_at>%[1]s.resets_at+%[2]d`, table, toleranceSeconds)
}

// wins is the condition for a new reading to take the place of the one table
// has of the same second, whichever of the two is written first: of one window
// the higher, as use only grows, and of two the one that resets later.
func wins(table string) string {
	return fmt.Sprintf(`CASE WHEN ABS(excluded.resets_at-%[1]s.resets_at)<=%[2]d THEN excluded.used_percent>%[1]s.used_percent
		ELSE excluded.resets_at>%[1]s.resets_at END`, table, toleranceSeconds)
}

// put adds a reading to readings or latest.
func put(ctx context.Context, tx *sql.Tx, table string, o Observation) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(`+readingColumns+`) VALUES(?,?,?,?,?,?,?,?,?)`+joins[table],
		o.Provider, o.Account, o.Key, o.Plan, o.Label, o.WindowMinutes, o.UsedPercent, o.ResetsAt.Unix(), o.ObservedAt.Unix())
	return err
}

// Observe folds a reading into its window, creating the window on first sight.
func (s *Store) Observe(ctx context.Context, o Observation) error {
	if o.ResetsAt.IsZero() || o.Key == "" {
		return nil
	}
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		// The latest reading of every limit is kept, untouched ones included.
		if err := put(ctx, tx, "latest", o); err != nil {
			return err
		}
		if o.ObservedAt.Unix() > o.ResetsAt.Unix()+toleranceSeconds {
			// It says how far the window got, not that the window was still
			// counting. When nothing else tells of the window, it is known as
			// of its reset.
			id, _, found, err := windowOf(ctx, tx, o)
			if err != nil {
				return err
			}
			if found {
				_, err = tx.ExecContext(ctx, `UPDATE windows SET max_percent=MAX(max_percent,?) WHERE id=?`, o.UsedPercent, id)
				return err
			}
			o.ObservedAt = o.ResetsAt
		}
		if err := endAtReset(ctx, tx, o); err != nil {
			return err
		}
		// An untouched quota reports a reset one window from now, which slides
		// with every reading; a window only exists once something used it.
		if o.UsedPercent <= 0 {
			return nil
		}
		charted, err := chart(ctx, tx, o)
		if err != nil {
			return err
		}
		if err := foldIntoWindow(ctx, tx, o); err != nil || !charted {
			return err
		}
		return thinChart(ctx, tx, o)
	})
}

// endAtReset ends a window at an early reset that zeroes the limit but keeps
// its reset time, as Claude's reset cards do and Antigravity can: a used window
// ends once it is read far below its last reading, and a Claude one also once
// it is read at 0%. Codex moves the reset time, and its conversations can
// report an older percentage at any time.
func endAtReset(ctx context.Context, tx *sql.Tx, o Observation) error {
	if o.Provider == Codex {
		return nil
	}
	resets, observed := o.ResetsAt.Unix(), o.ObservedAt.Unix()
	var id, seen int64
	var percent float64
	var plan string
	open, err := sqlitedb.Row(ctx, tx, []any{&id, &percent, &seen, &plan}, `SELECT id,last_percent,last_seen,plan FROM windows
		WHERE provider=? AND account=? AND limit_key=? AND resets_at BETWEEN ? AND ? AND NOT reset_early ORDER BY started_at DESC LIMIT 1`,
		o.Provider, o.Account, o.Key, resets-toleranceSeconds, resets+toleranceSeconds)
	if err != nil || !open || observed <= seen {
		return err
	}
	ended := observed
	switch {
	case o.Provider == Claude && o.UsedPercent <= 0 && percent > 0:
	case plan != o.Plan || !fellFar(percent, o.UsedPercent):
		return nil
	case o.Provider == Antigravity:
		// It can only be used while its language server runs, which is read
		// all the while, so nothing it counted came after the last reading.
		ended = seen
	default:
		// The use read now came after the reset, some time since the last
		// reading; the reading interval bounds how long before.
		ended = max(seen, observed-int64(claudeInterval.Seconds()))
	}
	_, err = tx.ExecContext(ctx, `UPDATE windows SET ended_at=?,reset_early=1 WHERE id=?`, ended, id)
	return err
}

// chart adds a reading to the chart's series, and reports whether it did: one
// like the reading before it in time adds nothing.
func chart(ctx context.Context, tx *sql.Tx, o Observation) (bool, error) {
	var percent float64
	var resets, at int64
	found, err := sqlitedb.Row(ctx, tx, []any{&percent, &resets, &at}, `SELECT used_percent,resets_at,observed_at FROM readings
		WHERE provider=? AND account=? AND limit_key=? AND observed_at<=? ORDER BY observed_at DESC LIMIT 1`,
		o.Provider, o.Account, o.Key, o.ObservedAt.Unix())
	if err != nil {
		return false, err
	}
	if found && at != o.ObservedAt.Unix() && percent == o.UsedPercent && sameReset(resets, o.ResetsAt.Unix()) {
		return false, nil
	}
	return true, put(ctx, tx, "readings", o)
}

// thinChart drops the reading just added, or the one after it when it was read
// out of order, if it now says the same as the one before.
func thinChart(ctx context.Context, tx *sql.Tx, o Observation) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM readings AS n WHERE provider=? AND account=? AND limit_key=? AND observed_at IN (?,(
		SELECT MIN(observed_at) FROM readings WHERE provider=? AND account=? AND limit_key=? AND observed_at>?))
		AND (SELECT r.used_percent=n.used_percent AND ABS(r.resets_at-n.resets_at)<=? FROM readings AS r WHERE r.provider=n.provider
		AND r.account=n.account AND r.limit_key=n.limit_key AND r.observed_at<n.observed_at ORDER BY r.observed_at DESC LIMIT 1)`,
		o.Provider, o.Account, o.Key, o.ObservedAt.Unix(), o.Provider, o.Account, o.Key, o.ObservedAt.Unix(), toleranceSeconds)
	return err
}

// windowOf finds the window a reading is of. One that ended without an early
// reset is a limit that left the readings for a while; back with the same
// reset, it is the same window going on.
func windowOf(ctx context.Context, tx *sql.Tx, o Observation) (id, ended int64, found bool, err error) {
	resets := o.ResetsAt.Unix()
	found, err = sqlitedb.Row(ctx, tx, []any{&id, &ended}, `SELECT id,ended_at FROM windows
		WHERE provider=? AND account=? AND limit_key=? AND resets_at BETWEEN ? AND ? AND NOT reset_early
		ORDER BY ended_at>0, ended_at DESC, ABS(resets_at-?) LIMIT 1`,
		o.Provider, o.Account, o.Key, resets-toleranceSeconds, resets+toleranceSeconds, resets)
	return id, ended, found, err
}

// foldIntoWindow brings the window of a used reading up to date.
func foldIntoWindow(ctx context.Context, tx *sql.Tx, o Observation) error {
	resets, observed := o.ResetsAt.Unix(), o.ObservedAt.Unix()
	id, ended, found, err := windowOf(ctx, tx, o)
	if err != nil {
		return err
	}
	if !found {
		// After an early reset the window goes on from where the last one ended.
		_, err := tx.ExecContext(ctx, `INSERT INTO windows(provider,account,plan,limit_key,label,window_minutes,
			resets_at,first_seen,last_seen,max_percent,last_percent,started_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,
			(SELECT COALESCE(MAX(ended_at),0) FROM windows WHERE provider=? AND account=? AND limit_key=? AND resets_at BETWEEN ? AND ? AND reset_early))`,
			o.Provider, o.Account, o.Plan, o.Key, o.Label, o.WindowMinutes, resets, observed, observed, o.UsedPercent, o.UsedPercent,
			o.Provider, o.Account, o.Key, resets-toleranceSeconds, resets+toleranceSeconds)
		return err
	}
	if observed > ended {
		ended = 0
	}
	// Readings can arrive out of order during a backfill: the latest
	// percentage is the one observed last, never simply the last written, and
	// the highest of its second.
	if _, err := tx.ExecContext(ctx, `UPDATE windows SET
		plan=CASE WHEN ?>=last_seen AND ?<>'' THEN ? ELSE plan END,
		label=CASE WHEN ?>=last_seen AND ?<>'' THEN ? ELSE label END,
		window_minutes=MAX(window_minutes, ?),
		last_percent=CASE WHEN ?>last_seen THEN ? WHEN ?=last_seen THEN MAX(last_percent, ?) ELSE last_percent END,
		first_seen=MIN(first_seen, ?), last_seen=MAX(last_seen, ?),
		max_percent=MAX(max_percent, ?), resets_at=MIN(resets_at, ?), ended_at=? WHERE id=?`,
		observed, o.Plan, o.Plan, observed, o.Label, o.Label, o.WindowMinutes,
		observed, o.UsedPercent, observed, o.UsedPercent, observed, observed, o.UsedPercent, resets, ended, id); err != nil {
		return err
	}
	return chartLastReadings(ctx, tx, o.Provider, o.Account, id)
}

// chartLastReadings gives each window of an account, or only the one with id,
// the reading its last use needs: one like the reading before it is not kept,
// until a reading recorded later turns out to come between the two.
func chartLastReadings(ctx context.Context, tx *sql.Tx, provider, account string, id int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO readings(`+readingColumns+`)
		SELECT provider,account,limit_key,plan,label,window_minutes,last_percent,resets_at,last_seen FROM windows AS w
		WHERE provider=? AND account=? AND (?=0 OR id=?) AND last_percent>0 AND NOT COALESCE((
			SELECT r.used_percent=w.last_percent AND ABS(r.resets_at-w.resets_at)<=? FROM readings AS r WHERE r.provider=w.provider
			AND r.account=w.account AND r.limit_key=w.limit_key AND r.observed_at<=w.last_seen ORDER BY r.observed_at DESC LIMIT 1),0)`+joins["readings"],
		provider, account, id, id, toleranceSeconds)
	return err
}

// reading is one limit as it was read at one second.
type reading struct {
	key        string
	percent    float64
	resets, at int64
}

// recorded is the reading as Observe records one made after its own window's
// reset: as of that reset.
func (r reading) recorded() reading {
	if r.at > r.resets+toleranceSeconds {
		r.at = r.resets
	}
	return r
}

// dropLatest removes the latest readings of a provider that pick names. pick
// can also change what else depends on one, in the same transaction.
func (s *Store) dropLatest(ctx context.Context, provider string, pick func(tx *sql.Tx, account string, r reading) (bool, error)) error {
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		type latest struct {
			account string
			reading
		}
		readings, err := sqlitedb.Collect(ctx, tx, func(rows *sql.Rows, l *latest) error {
			return rows.Scan(&l.account, &l.key, &l.percent, &l.resets, &l.at)
		}, `SELECT account,limit_key,used_percent,resets_at,observed_at FROM latest WHERE provider=?`, provider)
		if err != nil {
			return err
		}
		for _, l := range readings {
			gone, err := pick(tx, l.account, l.reading)
			if err != nil {
				return err
			}
			if !gone {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM latest WHERE provider=? AND account=? AND limit_key=?`, provider, l.account, l.key); err != nil {
				return err
			}
		}
		return nil
	})
}

// retireLimits drops an account's limits that are not in current from the
// current view. A window still running at now ends when its limit was last
// seen, so usage after that counts toward whichever limit took over its
// models; one already past its reset ended on its own.
func (s *Store) retireLimits(ctx context.Context, provider, account string, current map[string]bool, now time.Time) error {
	return s.dropLatest(ctx, provider, func(tx *sql.Tx, of string, r reading) (bool, error) {
		if of != account || current[r.key] {
			return false, nil
		}
		if r.resets <= now.Unix() {
			return true, nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE windows SET ended_at=? WHERE provider=? AND account=? AND limit_key=?
			AND resets_at BETWEEN ? AND ? AND ended_at=0`, r.at, provider, account, r.key, r.resets-toleranceSeconds, r.resets+toleranceSeconds)
		return true, err
	})
}

// retireLatest drops an account's current readings under prefix that a
// complete reading taken at at no longer reports. Their windows are kept as
// they are: a limit missing from one reading has not necessarily reset.
func (s *Store) retireLatest(ctx context.Context, provider, account, prefix string, current map[string]bool, at time.Time) error {
	return s.dropLatest(ctx, provider, func(_ *sql.Tx, of string, r reading) (bool, error) {
		return of == account && r.at < at.Unix() && strings.HasPrefix(r.key, prefix) && !current[r.key], nil
	})
}

// correctLimit makes the readings and windows of one of an account's limits
// tell what they would without the mistaken readings and with the real ones,
// oldest first, which only the windows still there take. A window that nothing
// but mistaken readings tell of stays as it is.
func (s *Store) correctLimit(ctx context.Context, provider, account, key string, mistaken []reading, real []Observation) error {
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error { return correctLimit(ctx, tx, provider, account, key, mistaken, real) })
}

func correctLimit(ctx context.Context, tx *sql.Tx, provider, account, key string, mistaken []reading, real []Observation) error {
	type window struct {
		id, resets, first, last int64
		peak, percent           float64
		plan, label             string
		minutes                 int
		// had are its readings, wrong the mistaken ones among them, and told
		// what else tells of it; late is the most a reading after its reset
		// says it got to.
		had, wrong, told []Observation
		late             float64
	}
	var windows []*window
	if err := sqlitedb.Each(ctx, tx, func(rows *sql.Rows) error {
		w := &window{}
		windows = append(windows, w)
		return rows.Scan(&w.id, &w.resets, &w.first, &w.last, &w.peak, &w.percent, &w.plan, &w.label, &w.minutes)
	}, `SELECT id,resets_at,first_seen,last_seen,max_percent,last_percent,plan,label,window_minutes FROM windows
		WHERE provider=? AND account=? AND limit_key=? ORDER BY ended_at>0,id`, provider, account, key); err != nil {
		return err
	}
	// The window a reset belongs to, or nil.
	nearest := func(resets int64) *window {
		var found *window
		for _, w := range windows {
			if off := abs64(w.resets - resets); off <= toleranceSeconds && (found == nil || off < abs64(found.resets-resets)) {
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
		return slices.ContainsFunc(wrongAt[at], func(r reading) bool { return r.percent == percent && sameReset(r.resets, w.resets) })
	}
	if err := eachReading(ctx, tx, func(o Observation) {
		if w := nearest(o.ResetsAt.Unix()); w == nil {
			return
		} else if isWrong(w, o.UsedPercent, o.ObservedAt.Unix()) {
			w.wrong = append(w.wrong, o)
		} else {
			w.had = append(w.had, o)
		}
	}, `provider=? AND account=? AND limit_key=?`, provider, account, key); err != nil {
		return err
	}
	for _, o := range real {
		if w := nearest(o.ResetsAt.Unix()); w == nil {
			continue
		} else if o.ObservedAt.Unix() > o.ResetsAt.Unix()+toleranceSeconds {
			w.late = max(w.late, o.UsedPercent)
		} else {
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
			if err := put(ctx, tx, "readings", o); err != nil {
				return err
			}
		}
		resets, first, peak, last := w.resets, all[0].ObservedAt.Unix(), w.late, all[0]
		for _, o := range all {
			resets, first, peak = min(resets, o.ResetsAt.Unix()), min(first, o.ObservedAt.Unix()), max(peak, o.UsedPercent)
			// Of one second the highest, like Observe.
			if cmp.Or(cmp.Compare(o.ObservedAt.Unix(), last.ObservedAt.Unix()), cmp.Compare(o.UsedPercent, last.UsedPercent)) > 0 {
				last = o
			}
		}
		// What a mistaken reading does not tell comes from a reading that was
		// not kept, or whose rollout is gone.
		if !slices.ContainsFunc(wrongAt[w.first], func(r reading) bool { return sameReset(r.resets, w.resets) }) {
			first = min(first, w.first)
		}
		if !slices.ContainsFunc(mistaken, func(r reading) bool { return r.percent == w.peak && sameReset(r.resets, w.resets) }) {
			peak = max(peak, w.peak)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE windows SET plan=?,resets_at=?,first_seen=?,last_seen=?,max_percent=?,last_percent=? WHERE id=?`,
			cmp.Or(last.Plan, w.plan), resets, first, last.ObservedAt.Unix(), peak, last.UsedPercent, w.id); err != nil {
			return err
		}
	}
	// A reading like the one before it adds nothing.
	_, err := tx.ExecContext(ctx, `DELETE FROM readings WHERE rowid IN (SELECT id FROM (SELECT rowid AS id,
		used_percent=LAG(used_percent) OVER series AND ABS(resets_at-LAG(resets_at) OVER series)<=? AS same FROM readings
		WHERE provider=? AND account=? AND limit_key=? WINDOW series AS (ORDER BY observed_at)) WHERE same)`,
		toleranceSeconds, provider, account, key)
	return err
}
