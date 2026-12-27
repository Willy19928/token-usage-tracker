package limits

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"time"

	"tokenusage/internal/sqlitedb"
)

// Each running language server keeps its own copy of the quota summary, and
// some lag behind the others. In one window the copy with more used is the
// later one, until the limit is reset early: then the copies that do not know
// yet read more. Which is which shows only in how each copy changes, so what
// every server last said is kept, with the round it belongs to. A round is the
// time between two early resets of a window, counted from 1.

// serverCopy is what one language server says of a bucket, or last said.
type serverCopy struct {
	server, bucket string
	// resets is when the server says that the window resets, the latest it told,
	// and window when the window does, the same for all of its copies.
	resets, window int64
	used           float64
	round          int
	// height is the most it told of that round.
	height float64
}

// serverID names a language server without telling the token it is asked with.
func (h antigravityHub) serverID() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d:%s", h.HTTPPort, h.CSRFToken))
	return hex.EncodeToString(sum[:8])
}

// knows reports whether a server that was left in an earlier round, and says
// now, has learned of the latest one, in which latest was used so far. It has
// said something new by then: half of what it told of its round or less, unless
// it had fallen that far before and must halve again, or no more than latest,
// or near it when it never told of more. What else it says can still be of the
// earlier round, late or with some use given back, and would look like one more
// reset once it learns.
func (c serverCopy) knows(now, latest float64) bool {
	switch {
	case now == c.used:
		return false
	case now*2 <= c.used, now <= latest:
		return true
	case c.used*2 > c.height && now*2 <= c.height:
		return true
	}
	return c.height <= latest && !fellFar(now, latest)
}

// silentUse is the use of a server that runs and told nothing of the window yet:
// less than any it can tell.
const silentUse = -1

// latestCopy tells which of the readings of one bucket, one per server, is the
// latest, or -1 when all of them are older than what was already read, and when
// its window resets. before is what the servers said last, next what to keep of
// them for the next time, and running the servers there are. The order of the
// readings makes no difference.
func latestCopy(before, readings []serverCopy, running map[string]bool) (latest int, window int64, next []serverCopy) {
	inWindow := latestWindow(before, readings)
	if !slices.ContainsFunc(readings, inWindow) {
		return -1, 0, before
	}
	said := map[string]serverCopy{}
	round, used := 1, 0.0
	for _, c := range before {
		if !inWindow(c) {
			continue
		}
		// 1.2.5 kept only the height, as the use.
		c.height = max(c.height, c.used)
		said[c.server] = c
		if c.round > round {
			round, used = c.round, 0
		}
		if c.round == round {
			used = max(used, c.used)
		}
	}
	// The limit was reset again if a server reads it far below what was used of
	// it and falls far below what it read itself, or has just started and so just
	// asked.
	resets := func(r serverCopy) bool {
		last, known := said[r.server]
		return inWindow(r) && fellFar(used, r.used) && (!known || (r.used < last.used && fellFar(last.height, r.used)))
	}
	opens := map[string]bool{}
	for _, r := range readings {
		if resets(r) {
			opens[r.server] = true
		}
	}
	current := slices.DeleteFunc(slices.Clone(readings), func(r serverCopy) bool { return !inWindow(r) })
	earlier := maps.Clone(said)
	window = windowReset(earlier, current, round, opens)
	if len(opens) > 0 {
		round, used = round+1, 0
	}
	latest = -1
	pick := func(i int) {
		if latest < 0 || cmp.Or(cmp.Compare(readings[i].used, readings[latest].used), cmp.Compare(readings[i].resets, readings[latest].resets),
			cmp.Compare(readings[i].server, readings[latest].server)) > 0 {
			latest = i
		}
	}
	var anew []int // the readings that are of the limit as it is now
	answered := map[string]bool{}
	for i, r := range readings {
		if !inWindow(r) {
			continue
		}
		answered[r.server] = true
		last, known := said[r.server]
		r.round, r.height = round, r.used
		behind := known && last.round < round && !opens[r.server] && !last.knows(r.used, used)
		if behind {
			r.round = last.round
		}
		if known && r.round == last.round {
			r.height = max(last.height, r.used)
		}
		if !behind {
			// Use grows, and falls this far only when it is read anew.
			if !known || last.used == silentUse || last.used-r.used >= resetDrop {
				anew = append(anew, i)
			}
			pick(i)
		}
		// One that goes back and forth does not move on.
		r.resets = max(r.resets, last.resets)
		said[r.server] = r
	}
	if latest >= 0 {
		// One that did not answer may have read more than the rest, which lag
		// behind it. It still counts while it runs, and once it is gone until
		// one of them is read anew.
		got := readings[latest].used
		var further []string
		for server, c := range said {
			if !answered[server] && c.round == round && c.used > got {
				further = append(further, server)
			}
		}
		if slices.ContainsFunc(further, func(server string) bool { return running[server] || len(anew) == 0 }) {
			latest = -1
		} else {
			for _, server := range further {
				delete(said, server)
			}
			// Without them the limit is seen to have been reset before. Only what
			// was read anew is known to be of the time since.
			most := 0.0
			for _, i := range anew {
				most = max(most, readings[i].used)
			}
			if len(further) > 0 && fellFar(used, most) {
				round, latest = round+1, -1
				for _, i := range anew {
					opens[readings[i].server] = true
					c := said[readings[i].server]
					c.round, c.height = round, c.used
					said[c.server] = c
					pick(i)
				}
				window = windowReset(earlier, current, round, opens)
			}
		}
	}
	// What a server tells first can be of a round that is over by then.
	for server := range running {
		if _, told := said[server]; !told {
			said[server] = serverCopy{server: server, bucket: readings[0].bucket, resets: window, used: silentUse, round: round}
		}
	}
	for _, c := range said {
		c.window = window
		next = append(next, c)
	}
	slices.SortFunc(next, func(a, b serverCopy) int { return cmp.Compare(a.server, b.server) })
	return latest, window, forgetGone(next, running)
}

// windowReset tells when the window of readings resets, of which the servers
// said that before: when it first was to, however the servers differ. An unused
// limit resets one window from now, though. Before any use that is what the
// readings tell, and after an early reset, which opens tells of, the window
// moves on with the furthest of the servers: the others only catch up with it.
func windowReset(said map[string]serverCopy, readings []serverCopy, round int, opens map[string]bool) (window int64) {
	started, inUse, furthest := round > 1, false, int64(0)
	for _, c := range said {
		if window == 0 || c.window < window {
			window = c.window
		}
		started = started || c.height > 0
		inUse = inUse || (c.round == round && c.height > 0)
		furthest = max(furthest, c.resets, c.window)
	}
	if !started {
		return slices.MinFunc(readings, func(a, b serverCopy) int { return cmp.Compare(a.resets, b.resets) }).resets
	}
	moved := int64(0)
	for _, r := range readings {
		if last, known := said[r.server]; opens[r.server] || (known && !inUse && last.round == round) {
			moved = max(moved, r.resets-furthest)
		}
	}
	return window + moved
}

// latestWindow tells which readings, and what was said before, are of the latest
// window there is: that the readings tell of, or a server that did not answer now
// told of before. Resets drift, so those of one window lie close to another one
// of it.
func latestWindow(before, readings []serverCopy) (of func(serverCopy) bool) {
	latest := int64(0)
	for _, r := range readings {
		latest = max(latest, r.resets)
	}
	for _, c := range before {
		if !slices.ContainsFunc(readings, func(r serverCopy) bool { return r.server == c.server }) {
			latest = max(latest, c.window)
		}
	}
	resets := []int64{latest}
	of = func(c serverCopy) bool {
		return slices.ContainsFunc(resets, func(at int64) bool { return sameReset(at, c.resets) || sameReset(at, c.window) })
	}
	left := slices.Concat(before, readings)
	for found := true; found; {
		found = false
		left = slices.DeleteFunc(left, func(c serverCopy) bool {
			if !of(c) {
				return false
			}
			resets, found = append(resets, c.resets, c.window), true
			return true
		})
	}
	return of
}

// forgetGone drops the copies of servers that are gone, except the one that
// tells how far the latest round got when none that runs got as far.
func forgetGone(copies []serverCopy, running map[string]bool) []serverCopy {
	further := func(a, b serverCopy) int { return cmp.Or(cmp.Compare(a.round, b.round), cmp.Compare(a.used, b.used)) }
	furthest := 0
	for i, c := range copies {
		if order := further(c, copies[furthest]); order > 0 || (order == 0 && running[c.server]) {
			furthest = i
		}
	}
	out := []serverCopy{}
	for i, c := range copies {
		if running[c.server] || i == furthest {
			out = append(out, c)
		}
	}
	return out
}

// latestReading is the latest of some readings, by its index, and when its window
// resets.
type latestReading struct {
	index  int
	resets time.Time
}

// followCopies picks the latest of the readings of each bucket and keeps what the
// servers said. running are the servers there are.
// A window can be reported for a while after its reset; what was said of one
// that reset a day before now has no more use.
func (s *Store) followCopies(ctx context.Context, account string, readings []serverCopy, running map[string]bool, now time.Time) (latest map[string]latestReading, err error) {
	latest = map[string]latestReading{}
	err = sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM antigravity_copies WHERE resets_at<?`, now.Add(-24*time.Hour).Unix()); err != nil {
			return err
		}
		said, err := sqlitedb.Collect(ctx, tx, func(rows *sql.Rows, c *serverCopy) error {
			return rows.Scan(&c.server, &c.bucket, &c.resets, &c.window, &c.used, &c.round, &c.height)
		}, `SELECT server,bucket,resets_at,COALESCE(NULLIF(window_resets_at,0),resets_at),used_percent,round,height
			FROM antigravity_copies WHERE account=? ORDER BY server`, account)
		if err != nil {
			return err
		}
		of := map[string][]int{}
		for i, r := range readings {
			of[r.bucket] = append(of[r.bucket], i)
		}
		for bucket, indexes := range of {
			var before, heard []serverCopy
			for _, c := range said {
				if c.bucket == bucket {
					before = append(before, c)
				}
			}
			for _, i := range indexes {
				heard = append(heard, readings[i])
			}
			i, window, next := latestCopy(before, heard, running)
			if i >= 0 {
				latest[bucket] = latestReading{indexes[i], time.Unix(window, 0)}
			}
			if slices.Equal(next, before) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM antigravity_copies WHERE account=? AND bucket=?`, account, bucket); err != nil {
				return err
			}
			for _, c := range next {
				if _, err := tx.ExecContext(ctx, `INSERT INTO antigravity_copies(account,bucket,server,resets_at,window_resets_at,used_percent,round,height) VALUES(?,?,?,?,?,?,?,?)`,
					account, bucket, c.server, c.resets, c.window, c.used, c.round, c.height); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return latest, err
}
