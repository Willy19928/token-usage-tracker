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
}

// serverID names a language server without telling the token it is asked with.
func (h antigravityHub) serverID() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d:%s", h.HTTPPort, h.CSRFToken))
	return hex.EncodeToString(sum[:8])
}

// moved reports whether a server's copy was read anew between two readings: use
// grows, and falls this far only at a reset. Use given back moves it less.
func moved(before, now float64) bool { return now > before || before-now >= resetDrop }

// caughtUp reports whether a copy left in an earlier round, at before, knows of
// the latest one, which is at latest: it fell far or to what was used since, or
// use since has passed what it was at. One that grows or gives back some use at
// its old height does not know yet.
func caughtUp(before, now, latest float64) bool {
	return fellFar(before, now) || min(before, now) <= latest
}

// latestCopy tells which of the readings of one bucket, one per server, is the
// latest, or -1 when all of them are older than what was already read. before
// is what the servers said last, next what to keep of them for the next time,
// and running the servers there are. The order of the readings makes no
// difference.
func latestCopy(before, readings []serverCopy, running map[string]bool) (latest int, next []serverCopy) {
	from, to := latestReset(readings)
	inWindow := func(c serverCopy) bool { return c.resets >= from && c.resets <= to }
	said := map[string]serverCopy{}
	round, used := 1, 0.0
	for _, c := range before {
		if c.resets < from-toleranceSeconds || c.resets > to+toleranceSeconds {
			continue
		}
		said[c.server] = c
		if c.round > round {
			round, used = c.round, 0
		}
		if c.round == round {
			used = max(used, c.used)
		}
	}
	first, opened := len(said) == 0, false
	rounds := make([]int, len(readings))
	for i, r := range readings {
		if !inWindow(r) {
			continue
		}
		last, known := said[r.server]
		rounds[i] = round
		switch {
		case first:
		case known && last.round < round:
			if !caughtUp(last.used, r.used, used) {
				rounds[i] = last.round
			}
		case (!known || moved(last.used, r.used)) && fellFar(used, r.used):
			// A server that just started has just asked.
			rounds[i], opened = round+1, true
		}
	}
	if opened {
		round++
	}
	latest = -1
	fresh, answered := false, map[string]bool{}
	for i, r := range readings {
		if !inWindow(r) {
			continue
		}
		answered[r.server] = true
		last, known := said[r.server]
		c := r
		if c.round = rounds[i]; c.round < round {
			// How high it was stays, so that a fall in steps is seen as one.
			c.used = max(c.used, last.used)
		} else {
			fresh = fresh || !known || moved(last.used, r.used)
			if latest < 0 || cmp.Or(cmp.Compare(r.used, readings[latest].used), cmp.Compare(r.resets, readings[latest].resets), cmp.Compare(r.server, readings[latest].server)) > 0 {
				latest = i
			}
		}
		said[r.server] = c
	}
	if latest >= 0 {
		// A server that is gone may have read more than the rest, which lag
		// behind it until one of them is read anew.
		got := readings[latest].used
		for server, c := range said {
			switch {
			case answered[server] || c.round < round || c.used <= got:
			case !fresh:
				latest = -1
			case !running[server]:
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

// latestReset is the range of the resets of the latest window readings tell of.
// Resets drift, so those of one window lie close to the one before.
func latestReset(readings []serverCopy) (from, to int64) {
	resets := make([]int64, len(readings))
	for i, r := range readings {
		resets[i] = r.resets
	}
	slices.Sort(resets)
	i := len(resets) - 1
	for i > 0 && sameReset(resets[i-1], resets[i]) {
		i--
	}
	return resets[i], resets[len(resets)-1]
}

// forgetGone drops the copies of servers that are gone, except the one that
// tells how far the latest round got.
func forgetGone(copies []serverCopy, running map[string]bool) []serverCopy {
	kept := -1
	for i, c := range copies {
		if !running[c.server] && (kept < 0 || cmp.Or(cmp.Compare(c.round, copies[kept].round), cmp.Compare(c.used, copies[kept].used)) > 0) {
			kept = i
		}
	}
	out := []serverCopy{}
	for i, c := range copies {
		if running[c.server] || i == kept {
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
			return rows.Scan(&c.server, &c.bucket, &c.resets, &c.used, &c.round)
		}, `SELECT server,bucket,resets_at,used_percent,round FROM antigravity_copies WHERE account=? ORDER BY server`, account)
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
				if _, err := tx.ExecContext(ctx, `INSERT INTO antigravity_copies(account,bucket,server,resets_at,used_percent,round) VALUES(?,?,?,?,?,?)`,
					account, bucket, c.server, c.resets, c.used, c.round); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return latest, err
}
