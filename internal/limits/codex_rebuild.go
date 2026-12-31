package limits

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"

	"tokenusage/internal/sqlitedb"
	"tokenusage/internal/usage"
)

// codexReadingsRebuilt marks rebuildReadings done, by the version of its rules.
const (
	codexReadingsRebuilt = "codex_readings_rebuilt"
	codexReadingsRules   = "6"
	// codexReadingsRetries counts the passes in a row that could not read
	// some rollout again; after the last one, what it told stays.
	codexReadingsRetries = "codex_readings_retries"
	maxReadingsRetries   = 3
)

// seenSnapshot is a snapshot already recorded, with the account signed in
// then and the one it is recorded under.
type seenSnapshot struct {
	usagePoint
	signedIn, recorded string
}

// codexRebuild is what the rollouts on disk tell of the recorded readings.
type codexRebuild struct {
	// seen are the snapshots recorded, wrong the readings earlier versions
	// took from copies of another thread's records or at a time they were not
	// made, and right the ones a rollout really has.
	seen         []seenSnapshot
	wrong, right map[reading]bool
	// copied are the forks of which only the copied history was read; they are
	// read from their start.
	copied []string
}

// homeTimes is what the rollouts of one home tell of its times: the account
// that used each, the ones whose account is still to be told, and the ones
// earlier versions took wrongly.
type homeTimes struct {
	home           string
	account        map[int64]string
	pending, wrong map[int64]bool
}

// rebuildReadings runs once for each version of its rules, and after a turn of
// a rewritten rollout whose readings were kept told its end. Earlier versions
// gave some requests the account before a switch, recorded the history a fork
// copies as read at the copy's time, until 1.1.24 read a rewritten rollout at
// the one time on all its records, and until 1.1.27 took all of a turn that
// was interrupted, or never told its end, as read when it started. Until 1.2.0
// that also stayed once a turn did end, and the token count copied with another
// thread's compaction was a reading, which until 1.2.2 it still was when a pass
// ended between the two. Until 1.2.3 what a turn that told no start had used
// stayed at the rollout's opening once it ended, and until 1.3.5 a fork whose
// first turn told no start was read from a later one. Each rollout already read
// is read again up to where it was, its times are recorded afresh by the current
// rules, and what only those readings told is removed; what follows is read with
// the current rules anyway. What rollouts that are gone told stays; one that
// comes back is read from its start. While one that is there cannot be read, for example
// because another program holds it, nothing is removed, as it may have told the
// same: all are read again in the next passes, and what it told alone stays when
// it still cannot be read then.
func (c *CodexCollector) rebuildReadings(ctx context.Context, homes []string, tracked, now time.Time) error {
	done, err := sqlitedb.Meta(ctx, c.Store.db, codexReadingsRebuilt)
	if err != nil || done == codexReadingsRules {
		return err
	}
	r := codexRebuild{wrong: map[reading]bool{}, right: map[reading]bool{}}
	var told []homeTimes
	there, unread := map[string]bool{}, false
	for _, home := range homes {
		log, err := c.signIns(ctx, home, tracked)
		if err != nil {
			return err
		}
		times := homeTimes{home, map[int64]string{}, map[int64]bool{}, map[int64]bool{}}
		for _, path := range usage.WalkRollouts(home) {
			there[path] = true
			err := c.rebuildFile(ctx, path, log, now, &r, times)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.As(err, new(unreadRollout)) {
				unread = true
			} else if err != nil {
				return err
			}
		}
		if err := c.Store.putUsageAccounts(ctx, home, times.account); err != nil {
			return err
		}
		told = append(told, times)
	}
	if unread {
		tried, err := sqlitedb.Meta(ctx, c.Store.db, codexReadingsRetries)
		if err != nil {
			return err
		}
		if n, _ := strconv.Atoi(tried); n+1 < maxReadingsRetries {
			return sqlitedb.SetMeta(ctx, c.Store.db, codexReadingsRetries, strconv.Itoa(n+1))
		}
	}
	for _, times := range told {
		if err := c.Store.dropUsageAccounts(ctx, times); err != nil {
			return err
		}
	}
	if err := c.correctReadings(ctx, r); err != nil {
		return err
	}
	if err := c.Store.dropCursors(ctx, func(path string) bool { return !there[path] || slices.Contains(r.copied, path) }); err != nil {
		return err
	}
	if err := sqlitedb.SetMeta(ctx, c.Store.db, codexReadingsRetries, ""); err != nil {
		return err
	}
	return sqlitedb.SetMeta(ctx, c.Store.db, codexReadingsRebuilt, codexReadingsRules)
}

// unreadRollout is the failure to read a rollout that is there.
type unreadRollout struct{ error }

func (e unreadRollout) Unwrap() error { return e.error }

// rebuildFile adds what one rollout tells to r, and to its home's times.
func (c *CodexCollector) rebuildFile(ctx context.Context, path string, log signInLog, now time.Time, r *codexRebuild, times homeTimes) error {
	cursor, err := c.Store.cursor(ctx, path)
	if err != nil {
		return err
	}
	if cursor.offset == 0 {
		if cursor, err = c.movedCursor(ctx, times.home, path); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if cursor.offset == 0 {
			return nil
		}
	}
	start := int64(0)
	opening, err := usage.ReadRolloutOpening(ctx, path)
	if err == nil && opening.Fork {
		if start, err = usage.ForkStart(ctx, path); err == nil && start <= 0 {
			start = math.MaxInt64
		}
	}
	var read rolloutRead
	if err == nil {
		read, err = readRecords(ctx, path, opening, fileCursor{}, start)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return unreadRollout{err}
	}
	for _, p := range read.foreign {
		if p.written.Before(opening.At) {
			// Copied with its own time.
			continue
		}
		for _, at := range []time.Time{p.written, p.begun, p.at} {
			times.wrong[at.Unix()] = true
			p.addReadings(at, r.wrong)
		}
	}
	for _, p := range read.points {
		if p.undated {
			p.addReadings(p.at, r.wrong)
		} else {
			p.addReadings(p.at, r.right)
		}
		for _, at := range []time.Time{p.written, p.begun} {
			if !at.IsZero() && !at.Equal(p.at) {
				times.wrong[at.Unix()] = true
				p.addReadings(at, r.wrong)
			}
		}
	}
	points := read.points
	if end := slices.IndexFunc(points, func(p usagePoint) bool { return p.start >= cursor.offset }); end >= 0 {
		points = points[:end]
	}
	attribution := attribute(points, log)
	for i := range points {
		if points[i].snapshot == nil {
			continue
		}
		signedIn, _, err := attribution.account(ctx, c.Store, i)
		if err != nil {
			return err
		}
		var recorded string
		if recorded, points[i].account, err = c.identify(ctx, *points[i].snapshot, points[i].at, signedIn); err != nil {
			return err
		}
		if !points[i].undated {
			r.seen = append(r.seen, seenSnapshot{points[i], signedIn, recorded})
		}
	}
	found, waiting, _ := attribution.usageAccounts(points, now)
	maps.Copy(times.account, found)
	for _, p := range read.points[waiting:] {
		times.pending[p.at.Unix()] = true
	}
	if cursor.offset < start {
		r.copied = append(r.copied, path)
		return nil
	}
	cursor.flat, cursor.counter = read.flat, read.counterAt(cursor.offset)
	return c.Store.putCursor(ctx, path, cursor)
}

// addReadings adds the limits the point's snapshot reports to set, as read at
// at.
func (p usagePoint) addReadings(at time.Time, set map[reading]bool) {
	if p.snapshot == nil {
		return
	}
	for _, window := range p.snapshot.windows {
		set[reading{p.snapshot.key(window), window.UsedPercent, window.ResetsAt, at.Unix()}.recorded()] = true
	}
}

// correctReadings makes the readings, the windows and the latest readings tell
// what the rollouts do, where these are still there, and removes what only the
// wrong readings told.
func (c *CodexCollector) correctReadings(ctx context.Context, r codexRebuild) error {
	maps.DeleteFunc(r.wrong, func(k reading, _ bool) bool { return r.right[k] })
	slices.SortStableFunc(r.seen, func(a, b seenSnapshot) int { return a.at.Compare(b.at) })
	type limit struct{ account, key string }
	real, newest := map[limit][]Observation{}, map[limit][]seenSnapshot{}
	reported := map[limit][]limitSnapshot{}
	for _, s := range r.seen {
		for _, window := range s.snapshot.windows {
			k := limit{s.recorded, s.snapshot.key(window)}
			of, o := real[k], s.snapshot.observation(window, s.recorded, s.at)
			if window.UsedPercent > 0 {
				of = append(of, o)
			}
			real[k] = of
			reported[k] = append(reported[k], limitSnapshot{o, s})
		}
		k := limit{s.recorded, s.snapshot.limitID}
		if last := newest[k]; len(last) > 0 && last[0].at.Unix() != s.at.Unix() {
			newest[k] = nil
		}
		newest[k] = append(newest[k], s)
	}
	wrong := map[string][]reading{}
	for k := range r.wrong {
		wrong[k.key] = append(wrong[k.key], k)
	}
	windows, err := c.Store.Windows(ctx, Codex)
	if err != nil {
		return err
	}
	// The accounts something is recorded of; the others were removed, or never
	// used what they read.
	known := map[string]bool{}
	done := map[limit]bool{}
	for _, w := range windows {
		known[w.Account] = true
		k := limit{w.Account, w.Key}
		if done[k] {
			continue
		}
		done[k] = true
		if err := c.Store.correctLimit(ctx, Codex, w.Account, w.Key, wrong[w.Key], real[k]); err != nil {
			return err
		}
	}
	if err := c.Store.dropLatest(ctx, Codex, func(_ *sql.Tx, account string, k reading) (bool, error) {
		known[account] = true
		_, told := real[limit{account, k.key}]
		return told && r.wrong[k.recorded()], nil
	}); err != nil {
		return err
	}
	// The newest snapshot has the limits the account reports now, but a
	// conversation left idle can still tell of a window that is over in it. What
	// each limit is at is told by the latest reading of a recorded window.
	var last []seenSnapshot
	for k, of := range newest {
		if known[k.account] {
			last = append(last, of...)
		}
	}
	for k, of := range reported {
		if !known[k.account] {
			continue
		}
		slices.SortStableFunc(of, func(a, b limitSnapshot) int { return b.compareLatest(a.Observation) })
		for _, r := range of {
			recorded, err := c.recordedWindow(ctx, r.Observation)
			if err != nil {
				return err
			}
			if recorded {
				last = append(last, r.seenSnapshot)
				break
			}
		}
	}
	slices.SortStableFunc(last, func(a, b seenSnapshot) int { return a.at.Compare(b.at) })
	for _, s := range last {
		if _, err := c.observe(ctx, *s.snapshot, s.at, s.signedIn, true); err != nil {
			return err
		}
	}
	return nil
}

// limitSnapshot is what a snapshot tells of one limit.
type limitSnapshot struct {
	Observation
	seenSnapshot
}

// recordedWindow reports whether o adds no window that is not recorded yet.
func (c *CodexCollector) recordedWindow(ctx context.Context, o Observation) (bool, error) {
	if o.UsedPercent <= 0 {
		return true, nil
	}
	return c.Store.hasWindow(ctx, Codex, o.Account, o.Key, o.ResetsAt)
}
