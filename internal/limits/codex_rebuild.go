package limits

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"time"

	"tokenusage/internal/usage"
)

// codexReadingsRebuilt marks rebuildReadings done.
const codexReadingsRebuilt = "codex_readings_rebuilt"

// reading is one limit as a snapshot reported it at one second.
type reading struct {
	key        string
	percent    float64
	resets, at int64
}

// seenSnapshot is a snapshot already recorded, with the account signed in
// then and the one it is recorded under.
type seenSnapshot struct {
	usagePoint
	signedIn, recorded string
}

// codexRebuild is what the rollouts on disk tell of the recorded readings.
type codexRebuild struct {
	// seen are the snapshots recorded, wrong the readings earlier versions
	// took from copies of another thread's records or at the one time Codex
	// put on a rewritten rollout, and right the ones a rollout really has.
	seen         []seenSnapshot
	wrong, right map[reading]bool
	// again are the seconds of seen snapshots earlier versions did not record.
	again map[int64]bool
}

// rebuildReadings runs once. Earlier versions gave some requests the account
// before a switch, recorded the history a fork copies as read at the copy's
// time, and until 1.1.24 read a rewritten rollout at the one time on all its
// records. Each rollout already read is read again up to where it was, its
// times are recorded afresh by the current rules, and what only those copies
// told is removed; what follows is read with the current rules anyway. What
// rollouts that are gone told stays.
func (c *CodexCollector) rebuildReadings(ctx context.Context, homes []string, tracked, now time.Time) error {
	done, err := c.Store.meta(ctx, codexReadingsRebuilt)
	if err != nil || done != "" {
		return err
	}
	r := codexRebuild{wrong: map[reading]bool{}, right: map[reading]bool{}, again: map[int64]bool{}}
	for _, home := range homes {
		log, err := c.signIns(ctx, home, tracked)
		if err != nil {
			return err
		}
		times, right, wrong := map[int64]string{}, map[int64]bool{}, map[int64]bool{}
		for _, path := range usage.WalkRollouts(home) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := c.rebuildFile(ctx, path, log, now, &r, times, right, wrong); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := c.Store.putUsageAccounts(ctx, home, times); err != nil {
			return err
		}
		if err := c.Store.dropUsageAccounts(ctx, home, times, right, wrong); err != nil {
			return err
		}
	}
	if err := c.correctReadings(ctx, r); err != nil {
		return err
	}
	return c.Store.setMeta(ctx, codexReadingsRebuilt, "1")
}

// rebuildFile adds what one rollout tells to r, and to its home's times: the
// account that used each, the seconds a record really has, and the ones
// earlier versions took wrongly.
func (c *CodexCollector) rebuildFile(ctx context.Context, path string, log signInLog, now time.Time, r *codexRebuild,
	times map[int64]string, right, wrong map[int64]bool) error {
	cursor, err := c.Store.cursor(ctx, path)
	if err != nil || cursor.offset == 0 {
		return err
	}
	opening, start := usage.ReadRolloutOpening(path), int64(0)
	if opening.Fork {
		if start, err = usage.ForkStart(ctx, path); err != nil {
			return err
		}
		if start <= 0 {
			start = math.MaxInt64
		}
	}
	read, err := readRecords(path, opening, 0, start, false)
	if err != nil {
		return err
	}
	for _, p := range read.foreign {
		if p.written.Before(opening.At) {
			// Copied with its own time.
			continue
		}
		for _, at := range []time.Time{p.written, p.at} {
			wrong[at.Unix()] = true
			p.addReadings(at, r.wrong)
		}
	}
	for _, p := range read.points {
		right[p.at.Unix()] = true
		p.addReadings(p.at, r.right)
		if !p.at.Equal(p.written) {
			wrong[p.written.Unix()] = true
			p.addReadings(p.written, r.wrong)
			r.again[p.at.Unix()] = true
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
		r.seen = append(r.seen, seenSnapshot{points[i], signedIn, recorded})
	}
	found, _, _ := attribution.usageAccounts(points, now)
	maps.Copy(times, found)
	switch {
	case cursor.offset < start:
		// Only the copied history was read.
		return c.Store.putCursor(ctx, path, fileCursor{})
	case read.flat != cursor.flat:
		cursor.flat = read.flat
		return c.Store.putCursor(ctx, path, cursor)
	}
	return nil
}

// addReadings adds the limits the point's snapshot reports to set, as read at
// at.
func (p usagePoint) addReadings(at time.Time, set map[reading]bool) {
	if p.snapshot == nil {
		return
	}
	for _, window := range p.snapshot.windows {
		if window != nil {
			set[reading{p.snapshot.key(window), window.UsedPercent, window.ResetsAt, at.Unix()}] = true
		}
	}
}

// key names one of the snapshot's windows.
func (s *codexSnapshot) key(window *codexWindow) string {
	return s.limitID + ":" + strconv.Itoa(window.WindowMinutes)
}

// correctReadings removes the wrong readings and records again the snapshots
// that take their place.
func (c *CodexCollector) correctReadings(ctx context.Context, r codexRebuild) error {
	maps.DeleteFunc(r.wrong, func(k reading, _ bool) bool { return r.right[k] })
	if len(r.wrong) == 0 && len(r.again) == 0 {
		return nil
	}
	slices.SortStableFunc(r.seen, func(a, b seenSnapshot) int { return a.at.Compare(b.at) })
	type limit struct{ account, key string }
	seen := map[limit][]int{}
	for i, s := range r.seen {
		for _, window := range s.snapshot.windows {
			if window != nil {
				k := limit{s.recorded, s.snapshot.key(window)}
				seen[k] = append(seen[k], i)
			}
		}
	}
	wrongAt := map[string][]reading{}
	for k := range r.wrong {
		wrongAt[k.key] = append(wrongAt[k.key], k)
	}
	windows, err := c.Store.Windows(ctx, Codex)
	if err != nil {
		return err
	}
	tolerance := int64(resetTolerance.Seconds())
	redo := map[int]bool{}
	for _, w := range windows {
		var mistaken []reading
		for _, k := range wrongAt[w.Key] {
			if k.percent > 0 && abs64(k.resets-w.ResetsAt.Unix()) <= tolerance {
				mistaken = append(mistaken, k)
			}
		}
		if len(mistaken) == 0 {
			continue
		}
		own := seen[limit{w.Account, w.Key}]
		var real []reading
		for _, i := range own {
			for _, window := range r.seen[i].snapshot.windows {
				if window != nil && window.UsedPercent > 0 && r.seen[i].snapshot.key(window) == w.Key && abs64(window.ResetsAt-w.ResetsAt.Unix()) <= tolerance {
					real = append(real, reading{w.Key, window.UsedPercent, window.ResetsAt, r.seen[i].at.Unix()})
				}
			}
		}
		if err := c.Store.dropReadings(ctx, w, mistaken, real); err != nil {
			return err
		}
		// A reading equal to the one before it was not kept; the first after
		// a removed one may have been equal to that.
		for _, k := range mistaken {
			next, _ := slices.BinarySearchFunc(own, k.at, func(i int, at int64) int { return cmp.Compare(r.seen[i].at.Unix(), at) })
			if next < len(own) {
				redo[own[next]] = true
			}
		}
	}
	if err := c.Store.dropLatest(ctx, Codex, func(account string, k reading) bool {
		own := seen[limit{account, k.key}]
		if !r.wrong[k] || len(own) == 0 {
			return false
		}
		redo[own[len(own)-1]] = true
		return true
	}); err != nil {
		return err
	}
	newest := map[limit]int{}
	for i, s := range r.seen {
		if r.again[s.at.Unix()] {
			redo[i] = true
		}
		newest[limit{s.recorded, s.snapshot.limitID}] = i
	}
	// The newest snapshot of an account whose readings change goes last: it has
	// the limits the account reports now.
	for i := range maps.Clone(redo) {
		redo[newest[limit{r.seen[i].recorded, r.seen[i].snapshot.limitID}]] = true
	}
	for _, i := range slices.Sorted(maps.Keys(redo)) {
		s := r.seen[i]
		// A window that is not there was removed, and stays so.
		snapshot := *s.snapshot
		snapshot.windows = slices.Clone(snapshot.windows)
		for j, window := range snapshot.windows {
			if window == nil || window.UsedPercent <= 0 {
				continue
			}
			known, err := c.Store.hasWindow(ctx, Codex, s.recorded, snapshot.key(window), time.Unix(window.ResetsAt, 0))
			if err != nil {
				return err
			}
			if !known {
				snapshot.windows[j] = nil
			}
		}
		if _, err := c.observe(ctx, snapshot, s.at, s.signedIn); err != nil {
			return err
		}
	}
	return nil
}
