package limits

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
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

// joins are the clauses with which a reading joins those tables, to the same
// end whichever of two readings is written first.
//
// Of one second, the chart keeps the higher reading of a window, as use only
// grows, and of two windows the one that resets later. The latest reading is
// the one of the highest rank, which orders any number of them.
var joins = map[string]string{
	"readings": ` ON CONFLICT(provider,account,limit_key,observed_at) DO UPDATE SET plan=excluded.plan,label=excluded.label,
		window_minutes=excluded.window_minutes,used_percent=excluded.used_percent,resets_at=excluded.resets_at
		WHERE CASE WHEN ` + oneWindow("readings") + ` THEN (excluded.used_percent,readings.resets_at)>(readings.used_percent,excluded.resets_at)
			ELSE excluded.resets_at>readings.resets_at END`,
	"latest": ` ON CONFLICT(provider,account,limit_key) DO UPDATE SET plan=excluded.plan,label=excluded.label,
		window_minutes=excluded.window_minutes,used_percent=excluded.used_percent,resets_at=excluded.resets_at,observed_at=excluded.observed_at
		WHERE (` + rank("excluded") + `,excluded.resets_at,excluded.used_percent)>(` + rank("latest") + `,latest.resets_at,latest.used_percent)`,
}

// rank is what the readings of table are ordered by in time: when each was
// made. A window can be reported for a while after its reset, and such a
// reading counts as of the window's start, before any of a later window, or
// before all others when the window's length is not known.
func rank(table string) string {
	return fmt.Sprintf(`CASE WHEN %[1]s.resets_at=0 OR %[1]s.observed_at<%[1]s.resets_at THEN %[1]s.observed_at
		WHEN %[1]s.window_minutes>0 THEN %[1]s.resets_at-%[1]s.window_minutes*60 ELSE 0 END`, table)
}

// compareLatest orders two readings of one limit like the join of latest does.
func (o Observation) compareLatest(other Observation) int {
	rank := func(o Observation) int64 {
		switch {
		case o.ResetsAt.IsZero() || o.ObservedAt.Unix() < o.ResetsAt.Unix():
			return o.ObservedAt.Unix()
		case o.WindowMinutes > 0:
			return o.ResetsAt.Unix() - int64(o.WindowMinutes)*60
		}
		return 0
	}
	return cmp.Or(cmp.Compare(rank(o), rank(other)), o.ResetsAt.Compare(other.ResetsAt), cmp.Compare(o.UsedPercent, other.UsedPercent))
}

// oneWindow is the condition for a new reading and the one table has to be of
// the same window.
func oneWindow(table string) string {
	return fmt.Sprintf(`ABS(excluded.resets_at-%s.resets_at)<=%d`, table, toleranceSeconds)
}

// put adds a reading to readings or latest.
func put(ctx context.Context, tx *sql.Tx, table string, o Observation) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(`+readingColumns+`) VALUES(?,?,?,?,?,?,?,?,?)`+joins[table],
		o.Provider, o.Account, o.Key, o.Plan, o.Label, o.WindowMinutes, o.UsedPercent, sqlitedb.Seconds(o.ResetsAt), o.ObservedAt.Unix())
	return err
}

// Observe folds a reading into its window, creating the window on first sight.
func (s *Store) Observe(ctx context.Context, o Observation) error {
	if o.ResetsAt.IsZero() || o.Key == "" {
		return nil
	}
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		w, err := windowOf(ctx, tx, o)
		if err != nil {
			return err
		}
		if min(o.ResetsAt.Unix(), o.ObservedAt.Unix()) <= w.started {
			// It is of the window before, which has already ended.
			return reported(ctx, tx, o.Provider, o.Account, o.Key, o.ObservedAt)
		}
		// The latest reading of every limit is kept, untouched ones included.
		if err := putLatest(ctx, tx, o); err != nil {
			return err
		}
		o = o.recordedIn(w)
		if ended, err := endAtReset(ctx, tx, w, o); err != nil {
			return err
		} else if ended > 0 {
			w = foundWindow{started: ended}
		}
		// An untouched quota reports a reset one window from now, which slides
		// with every reading; a window only exists once something used it.
		if o.UsedPercent <= 0 {
			return nil
		}
		if w.id != 0 && o.ResetsAt.Unix() < w.resets {
			if err := lowerReset(ctx, tx, w.id, o); err != nil {
				return err
			}
		}
		charted, err := chart(ctx, tx, o)
		if err != nil {
			return err
		}
		if err := foldIntoWindow(ctx, tx, w, o); err != nil || !charted {
			return err
		}
		return thinChart(ctx, tx, o, o.ObservedAt.Unix())
	})
}

// ObserveUnused records that a limit was read with no window running: the one
// that ran until then was reset, whether that was due or not.
func (s *Store) ObserveUnused(ctx context.Context, o Observation) error {
	o.UsedPercent, o.ResetsAt = 0, time.Time{}
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		// Not only the one latest tells of, which a limit that was missing from
		// a reading is no longer in.
		running, err := sqlitedb.Collect(ctx, tx, func(rows *sql.Rows, w *foundWindow) error {
			return rows.Scan(&w.id, &w.resets, &w.seen, &w.ended, &w.percent, &w.plan)
		}, `SELECT `+foundColumns+` FROM windows WHERE provider=? AND account=? AND limit_key=? AND resets_at>? AND ended_at=0`,
			o.Provider, o.Account, o.Key, o.ObservedAt.Unix())
		if err != nil {
			return err
		}
		for _, w := range running {
			ran := o
			ran.ResetsAt = time.Unix(w.resets, 0)
			if _, err := endAtReset(ctx, tx, w, ran); err != nil {
				return err
			}
		}
		return putLatest(ctx, tx, o)
	})
}

// StillReported notes that a limit was reported at at, with nothing to tell of
// its use.
func (s *Store) StillReported(ctx context.Context, provider, account, key string, at time.Time) error {
	return reported(ctx, s.db, provider, account, key, at)
}

// putLatest adds a reading to latest. The limit was reported then, also when
// the reading tells nothing newer.
func putLatest(ctx context.Context, tx *sql.Tx, o Observation) error {
	if err := put(ctx, tx, "latest", o); err != nil {
		return err
	}
	return reported(ctx, tx, o.Provider, o.Account, o.Key, o.ObservedAt)
}

func reported(ctx context.Context, db sqlitedb.Querier, provider, account, key string, at time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE latest SET reported_at=MAX(reported_at,?) WHERE provider=? AND account=? AND limit_key=?`,
		at.Unix(), provider, account, key)
	return err
}

// endAtReset ends the window w of a reading at an early reset that zeroes the
// limit but keeps its reset time, as Claude's reset cards do and Antigravity
// can, and returns when, or 0 when it goes on: a used window ends once it is
// read far below its last reading, and a Claude one also once it is read at 0%.
// A window read at its reset has just ended there. Codex moves the reset time,
// and its conversations can report an older percentage at any time.
func endAtReset(ctx context.Context, tx *sql.Tx, w foundWindow, o Observation) (int64, error) {
	observed := o.ObservedAt.Unix()
	if o.Provider == Codex || w.id == 0 || observed <= w.seen || observed >= min(w.resets, o.ResetsAt.Unix()) {
		return 0, nil
	}
	ended := observed
	switch {
	case o.Provider == Claude && o.UsedPercent <= 0 && w.percent > 0:
	case w.plan != o.Plan || !fellFar(w.percent, o.UsedPercent):
		return 0, nil
	case o.Provider == Antigravity:
		// It can only be used while its language server runs, which is read
		// all the while, so nothing it counted came after the last reading.
		ended = w.seen
	default:
		// The use read now came after the reset, some time since the last
		// reading; the reading interval bounds how long before.
		ended = max(w.seen, observed-int64(claudeInterval.Seconds()))
	}
	_, err := tx.ExecContext(ctx, `UPDATE windows SET ended_at=?,reset_early=1 WHERE id=?`, ended, w.id)
	return ended, err
}

// lowerReset gives the window with id the earlier reset that o reports: what
// was read of it since that reset is as of the reset.
func lowerReset(ctx context.Context, tx *sql.Tx, id int64, o Observation) error {
	resets := o.ResetsAt.Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE windows SET resets_at=? WHERE id=?`, resets, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, endAtTheirReset(`w.id=?2`), toleranceSeconds, id); err != nil {
		return err
	}
	return thinChart(ctx, tx, o, resets)
}

// endAtTheirReset brings what was read of the windows w that which selects
// after their reset back to it, the highest of it. ?1 is toleranceSeconds.
func endAtTheirReset(which string) string {
	late := `windows AS w JOIN readings AS r ON ` + ofWindow + ` WHERE ` + which + ` AND r.observed_at>w.resets_at`
	return `INSERT INTO readings(` + readingColumns + `)
			SELECT r.provider,r.account,r.limit_key,r.plan,r.label,r.window_minutes,r.used_percent,r.resets_at,w.resets_at FROM ` + late + joins["readings"] + `;
		DELETE FROM readings WHERE rowid IN (SELECT r.rowid FROM ` + late + `);
		UPDATE windows AS w SET first_seen=MIN(first_seen,resets_at), last_seen=resets_at,
			last_percent=MAX(last_percent,COALESCE((SELECT r.used_percent FROM readings AS r WHERE ` + ofWindow + ` AND r.observed_at=w.resets_at),0))
			WHERE ` + which + ` AND last_seen>resets_at`
}

// ofWindow is the condition for a reading r to be of the window w; ?1 is
// toleranceSeconds. The second a window starts at is still that of the last
// reading of the window before it.
const ofWindow = `r.provider=w.provider AND r.account=w.account AND r.limit_key=w.limit_key
	AND r.resets_at BETWEEN w.resets_at-?1 AND w.resets_at+?1 AND r.observed_at>w.started_at`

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

// thinChart drops the reading of o's limit just added at at, or the one after
// it when it was read out of order, if it now says the same as the one before.
func thinChart(ctx context.Context, tx *sql.Tx, o Observation, at int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM readings AS n WHERE provider=? AND account=? AND limit_key=? AND observed_at IN (?,(
		SELECT MIN(observed_at) FROM readings WHERE provider=? AND account=? AND limit_key=? AND observed_at>?))
		AND (SELECT r.used_percent=n.used_percent AND ABS(r.resets_at-n.resets_at)<=? FROM readings AS r WHERE r.provider=n.provider
		AND r.account=n.account AND r.limit_key=n.limit_key AND r.observed_at<n.observed_at ORDER BY r.observed_at DESC LIMIT 1)`,
		o.Provider, o.Account, o.Key, at, o.Provider, o.Account, o.Key, at, toleranceSeconds)
	return err
}

// foundWindow is a window as it was before a reading of it; id is 0 for none.
// started is when the one before it ended at an early reset, or 0.
type foundWindow struct {
	id, resets, seen, ended, started int64
	percent                          float64
	plan                             string
}

// foundColumns are the columns of windows a foundWindow is read from.
const foundColumns = `id,resets_at,last_seen,ended_at,last_percent,plan`

// windowOf finds the window a reading is of, or when it would start. One that
// ended without an early reset is a limit that left the readings for a while;
// back with the same reset, it is the same window going on.
func windowOf(ctx context.Context, tx *sql.Tx, o Observation) (w foundWindow, err error) {
	resets := o.ResetsAt.Unix()
	_, err = sqlitedb.Row(ctx, tx, []any{&w.id, &w.resets, &w.seen, &w.ended, &w.percent, &w.plan}, `SELECT `+foundColumns+`
		FROM windows WHERE provider=? AND account=? AND limit_key=? AND resets_at BETWEEN ? AND ? AND NOT reset_early
		ORDER BY ended_at>0, ended_at DESC, ABS(resets_at-?) LIMIT 1`,
		o.Provider, o.Account, o.Key, resets-toleranceSeconds, resets+toleranceSeconds, resets)
	if err != nil {
		return w, err
	}
	_, err = sqlitedb.Row(ctx, tx, []any{&w.started}, `SELECT COALESCE(MAX(ended_at),0) FROM windows
		WHERE provider=? AND account=? AND limit_key=? AND resets_at BETWEEN ? AND ? AND reset_early`,
		o.Provider, o.Account, o.Key, resets-toleranceSeconds, resets+toleranceSeconds)
	return w, err
}

// foldIntoWindow brings the window w of a used reading up to date, or starts it.
func foldIntoWindow(ctx context.Context, tx *sql.Tx, w foundWindow, o Observation) error {
	resets, observed := o.ResetsAt.Unix(), o.ObservedAt.Unix()
	if w.id == 0 {
		// After an early reset the window goes on from where the last one ended.
		_, err := tx.ExecContext(ctx, `INSERT INTO windows(provider,account,plan,limit_key,label,window_minutes,
			resets_at,first_seen,last_seen,max_percent,last_percent,started_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			o.Provider, o.Account, o.Plan, o.Key, o.Label, o.WindowMinutes, resets, observed, observed, o.UsedPercent, o.UsedPercent, w.started)
		return err
	}
	if observed > w.ended {
		w.ended = 0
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
		max_percent=MAX(max_percent, ?), ended_at=? WHERE id=?`,
		observed, o.Plan, o.Plan, observed, o.Label, o.Label, o.WindowMinutes,
		observed, o.UsedPercent, observed, o.UsedPercent, observed, observed, o.UsedPercent, w.ended, w.id); err != nil {
		return err
	}
	return chartLastReadings(ctx, tx, o.Provider, o.Account, w.id)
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

// recorded is the reading as it is kept. One made after its own window's reset
// tells how far the window got, and is kept as of that reset.
func (r reading) recorded() reading {
	r.at = min(r.at, r.resets)
	return r
}

// recordedIn is the reading as the window w keeps it. The reset of a window is
// the earliest one reported of it.
func (o Observation) recordedIn(w foundWindow) Observation {
	resets := o.ResetsAt
	if w.id != 0 && w.resets < resets.Unix() {
		resets = time.Unix(w.resets, 0)
	}
	if o.ObservedAt.After(resets) {
		o.ObservedAt = resets
	}
	return o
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
		id, resets, first, last, started int64
		peak, percent                    float64
		plan, label                      string
		minutes                          int
		// had are its readings, wrong the mistaken ones among them, and told
		// what else tells of it.
		had, wrong, told []Observation
	}
	var windows []*window
	if err := sqlitedb.Each(ctx, tx, func(rows *sql.Rows) error {
		w := &window{}
		windows = append(windows, w)
		return rows.Scan(&w.id, &w.resets, &w.first, &w.last, &w.started, &w.peak, &w.percent, &w.plan, &w.label, &w.minutes)
	}, `SELECT id,resets_at,first_seen,last_seen,started_at,max_percent,last_percent,plan,label,window_minutes FROM windows
		WHERE provider=? AND account=? AND limit_key=? ORDER BY ended_at>0,id`, provider, account, key); err != nil {
		return err
	}
	// The window a reset belongs to, or nil. None resets before it starts.
	nearest := func(resets int64) *window {
		var found *window
		for _, w := range windows {
			if off := abs64(w.resets - resets); off <= toleranceSeconds && resets > w.started && (found == nil || off < abs64(found.resets-resets)) {
				found = w
			}
		}
		return found
	}
	wrongAt := map[int64][]reading{}
	for _, r := range mistaken {
		if r.percent > 0 {
			// The window has it no later than its own reset.
			if w := nearest(r.resets); w != nil {
				r.at = min(r.at, w.resets)
			}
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
		if w := nearest(o.ResetsAt.Unix()); w != nil {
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
		resets := w.resets
		for _, o := range all {
			resets = min(resets, o.ResetsAt.Unix())
		}
		first, peak, last := resets, 0.0, Observation{}
		for i, o := range all {
			if o = o.recordedIn(foundWindow{id: w.id, resets: resets}); i >= len(w.had) {
				if err := put(ctx, tx, "readings", o); err != nil {
					return err
				}
			}
			first, peak = min(first, o.ObservedAt.Unix()), max(peak, o.UsedPercent)
			// Of one second the highest, like Observe.
			if i == 0 || cmp.Or(cmp.Compare(o.ObservedAt.Unix(), last.ObservedAt.Unix()), cmp.Compare(o.UsedPercent, last.UsedPercent)) > 0 {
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
		if resets < w.resets {
			if _, err := tx.ExecContext(ctx, endAtTheirReset(`w.id=?2`), toleranceSeconds, w.id); err != nil {
				return err
			}
		}
	}
	// A reading like the one before it adds nothing.
	_, err := tx.ExecContext(ctx, `DELETE FROM readings WHERE rowid IN (SELECT id FROM (SELECT rowid AS id,
		used_percent=LAG(used_percent) OVER series AND ABS(resets_at-LAG(resets_at) OVER series)<=? AS same FROM readings
		WHERE provider=? AND account=? AND limit_key=? WINDOW series AS (ORDER BY observed_at)) WHERE same)`,
		toleranceSeconds, provider, account, key)
	return err
}
