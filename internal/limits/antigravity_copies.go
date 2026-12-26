package limits

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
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
	resets         int64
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

// latestCopy tells which of the readings of one bucket, one per server, is the
// latest, or -1 when all of them are older than what was already read. before
// is what the servers said last, next what to keep of them for the next time,
// and running the servers there are. The order of the readings makes no
// difference.
func latestCopy(before, readings []serverCopy, running map[string]bool) (latest int, next []serverCopy) {
	from, to := latestWindow(before, readings)
	inWindow := func(c serverCopy) bool { return c.resets >= from && c.resets <= to }
	if !slices.ContainsFunc(readings, inWindow) {
		return -1, before
	}
	said := map[string]serverCopy{}
	round, used := 1, 0.0
	for _, c := range before {
		if c.resets < from-toleranceSeconds || c.resets > to+toleranceSeconds {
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
	reset := func(r serverCopy) bool {
		last, known := said[r.server]
		return inWindow(r) && fellFar(used, r.used) && (!known || (r.used < last.used && fellFar(last.height, r.used)))
	}
	if slices.ContainsFunc(readings, reset) {
		round, used = round+1, 0
	}
	latest = -1
	fresh, answered := false, map[string]bool{}
	for i, r := range readings {
		if !inWindow(r) {
			continue
		}
		answered[r.server] = true
		last, known := said[r.server]
		r.round, r.height = round, r.used
		behind := known && last.round < round && !last.knows(r.used, used)
		if behind {
			r.round = last.round
		}
		if known && r.round == last.round {
			r.height = max(last.height, r.used)
		}
		if !behind {
			// Use grows, and falls this far only when it is read anew.
			fresh = fresh || !known || last.used-r.used >= resetDrop
			if latest < 0 || cmp.Or(cmp.Compare(r.used, readings[latest].used), cmp.Compare(r.resets, readings[latest].resets), cmp.Compare(r.server, readings[latest].server)) > 0 {
				latest = i
			}
		}
		said[r.server] = r
	}
	if latest >= 0 {
		// One that did not answer may have read more than the rest, which lag
		// behind it. It still counts while it runs, and once it is gone until
		// one of them is read anew.
		got := readings[latest].used
		for server, c := range said {
			switch {
			case answered[server] || c.round < round || c.used <= got:
			case running[server] || !fresh:
				latest = -1
			default:
				delete(said, server)
			}
		}
	}
	for _, c := range said {
		next = append(next, c)
	}
	slices.SortFunc(next, func(a, b serverCopy) int { return cmp.Compare(a.server, b.server) })
	return latest, forgetGone(next, running)
}

// latestWindow is the range of the resets of the latest window there is: that
// the readings tell of, or a server that did not answer now told of before.
// Resets drift, so those of one window lie close to the one before.
func latestWindow(before, readings []serverCopy) (from, to int64) {
	resets := make([]int64, 0, len(before)+len(readings))
	for _, r := range readings {
		resets = append(resets, r.resets)
	}
	for _, c := range before {
		if !slices.ContainsFunc(readings, func(r serverCopy) bool { return r.server == c.server }) {
			resets = append(resets, c.resets)
		}
	}
	slices.Sort(resets)
	i := len(resets) - 1
	for i > 0 && sameReset(resets[i-1], resets[i]) {
		i--
	}
	return resets[i], resets[len(resets)-1]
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

// followCopies picks the latest of the readings of each bucket, by the index in
// readings, and keeps what the servers said. running are the servers there are.
// A window can be reported for a while after its reset; what was said of one
// that reset a day before now has no more use.
func (s *Store) followCopies(ctx context.Context, account string, readings []serverCopy, running map[string]bool, now time.Time) (latest map[string]int, err error) {
	latest = map[string]int{}
	err = sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM antigravity_copies WHERE resets_at<?`, now.Add(-24*time.Hour).Unix()); err != nil {
			return err
		}
		said, err := sqlitedb.Collect(ctx, tx, func(rows *sql.Rows, c *serverCopy) error {
			return rows.Scan(&c.server, &c.bucket, &c.resets, &c.used, &c.round, &c.height)
		}, `SELECT server,bucket,resets_at,used_percent,round,height FROM antigravity_copies WHERE account=? ORDER BY server`, account)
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
			i, next := latestCopy(before, heard, running)
			if i >= 0 {
				latest[bucket] = indexes[i]
			}
			if slices.Equal(next, before) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM antigravity_copies WHERE account=? AND bucket=?`, account, bucket); err != nil {
				return err
			}
			for _, c := range next {
				if _, err := tx.ExecContext(ctx, `INSERT INTO antigravity_copies(account,bucket,server,resets_at,used_percent,round,height) VALUES(?,?,?,?,?,?,?)`,
					account, bucket, c.server, c.resets, c.used, c.round, c.height); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return latest, err
}
