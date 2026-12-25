package limits

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/sqlitedb"
	"tokenusage/internal/usage"
)

// codexAccountsSince marks when account tracking began. Windows observed
// before it have no recorded account and are shown as history of their plan.
const codexAccountsSince = "codex_accounts_since"

// CodexCollector reads the rate-limit snapshots Codex writes with each token
// count and the account signed in to each Codex home.
type CodexCollector struct {
	Store *Store
	Homes func() ([]string, error)
	Now   func() time.Time

	// unstarted are the forks that held nothing of their own when last read,
	// as they were then.
	unstarted map[string]fileState
}

// fileState is the size and modification time of a file.
type fileState struct{ size, modified int64 }

func (c *CodexCollector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Collect records the current accounts and any snapshots written since the
// previous pass. A rollout that cannot be read is left for the next pass; the
// others are still read and the first failure is returned at the end.
func (c *CodexCollector) Collect(ctx context.Context) error {
	homes, err := c.Homes()
	if err != nil {
		return err
	}
	now := c.now().UTC()
	since, err := sqlitedb.Meta(ctx, c.Store.db, codexAccountsSince)
	if err != nil {
		return err
	}
	if since == "" {
		since = now.Format(time.RFC3339)
		if err := sqlitedb.SetMeta(ctx, c.Store.db, codexAccountsSince, since); err != nil {
			return err
		}
	}
	tracked, _ := time.Parse(time.RFC3339, since)
	if err := c.rebuildReadings(ctx, homes, tracked, now); err != nil {
		return err
	}
	var failed error
	for _, home := range homes {
		if account, changed, ok := codexAccount(home); ok {
			// Codex can write a new account's first snapshot before this pass
			// notices the switch; the file's write time is when it happened.
			if err := c.Store.RecordAccountChange(ctx, Codex, home, account, now, changed); err != nil {
				return err
			}
		}
		log, err := c.signIns(ctx, home, tracked)
		if err != nil {
			return err
		}
		for _, path := range usage.WalkRollouts(home) {
			err := c.collectFile(ctx, home, path, log, now)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil && !errors.Is(err, fs.ErrNotExist) && failed == nil {
				failed = fmt.Errorf("%s: %w", path, err)
			}
		}
	}
	return failed
}

// signIns is the log of the accounts signed in to home, whose entries say
// nothing about the time before tracking began.
func (c *CodexCollector) signIns(ctx context.Context, home string, tracked time.Time) (signInLog, error) {
	entries, err := c.Store.accountLogEntries(ctx, Codex, home)
	return signInLog{entries: entries, tracked: tracked}, err
}

func (c *CodexCollector) collectFile(ctx context.Context, home, path string, log signInLog, now time.Time) error {
	info, err := usage.StatRollout(path)
	if err != nil {
		return err
	}
	cursor, err := c.Store.cursor(ctx, path)
	if err != nil {
		return err
	}
	size, modified := info.Size(), info.ModTime().UnixNano()
	if size == cursor.size && cursor.offset == size && (cursor.modified == modified || usage.IsCompressedRollout(info)) {
		return nil
	}
	if cursor.offset == 0 {
		if c.unstarted[path] == (fileState{size, modified}) {
			return nil
		}
		if cursor, err = c.movedCursor(ctx, home, path); err != nil {
			return err
		}
	}
	from := cursor
	if size < from.offset {
		from = fileCursor{}
	}
	if from.offset > 0 {
		// Readings are idempotent: a rollout whose read part was rewritten or
		// cut is read again from the start, and so is one that changed since a
		// version that kept nothing to tell by.
		boundary, err := usage.HashBoundary(path, from.offset)
		if err != nil {
			return err
		}
		if boundary != from.boundary {
			from = fileCursor{}
		}
	}
	read, err := readRollout(ctx, path, from)
	if err != nil {
		return err
	}
	if read.unstarted {
		if c.unstarted == nil {
			c.unstarted = map[string]fileState{}
		}
		c.unstarted[path] = fileState{size, modified}
		return nil
	}
	delete(c.unstarted, path)
	times, committed, complete, err := c.usageTimes(ctx, read, log, now)
	if err != nil {
		return err
	}
	// The turns whose end the part read before could not tell; nil when that
	// part itself is not the same any more, so they may be any.
	var ended map[string]bool
	if from.offset > 0 && (read.partial || !complete) {
		ended, from = read.ended, fileCursor{}
		if read, err = readRollout(ctx, path, from); err != nil {
			return err
		}
		if times, committed, _, err = c.usageTimes(ctx, read, log, now); err != nil {
			return err
		}
	}
	retimed, err := c.retimed(ctx, home, read.points, cursor, from, ended)
	if err != nil {
		return err
	}
	if err := c.Store.putUsageAccounts(ctx, home, times); err != nil {
		return err
	}
	boundary, err := usage.HashBoundary(path, committed)
	if err != nil {
		return err
	}
	if retimed {
		// What an earlier pass recorded at the turn's start is only told apart
		// from the readings other rollouts have then by reading them all again,
		// which the next pass does.
		if err := sqlitedb.SetMeta(ctx, c.Store.db, codexReadingsRebuilt, ""); err != nil {
			return err
		}
	}
	return c.Store.putCursor(ctx, path, fileCursor{offset: committed, size: size, modified: modified, boundary: boundary,
		flat: read.flat || from.flat, counter: read.counterAt(committed)})
}

// retimed reports whether an earlier pass took part of a rewritten rollout as
// used when its turn began, or when the rollout opened if the turn told no later
// start, which its end, told since, has now moved. from is where the rollout was
// read from now, and ended are the turns that ended since the earlier pass, or
// nil when the part read then is not the same any more.
func (c *CodexCollector) retimed(ctx context.Context, home string, points []usagePoint, cursor, from fileCursor, ended map[string]bool) (bool, error) {
	if !cursor.flat || from.offset > 0 {
		return false, nil
	}
	for _, p := range points {
		if ended != nil && (p.start >= cursor.offset || !ended[p.turn]) {
			continue
		}
		taken := p.written
		if p.begun.After(taken) {
			taken = p.begun
		}
		if p.at.Equal(taken) {
			continue
		}
		if found, err := c.Store.usedAt(ctx, home, taken); found || err != nil {
			return found, err
		}
	}
	return false, nil
}

// movedCursor gives a rollout found at a new path the cursor of the one that
// moved there within its home, if there is one. A rollout from another home is
// read from its start: its times there are that home's. A failure to read the
// rollout is an unreadRollout.
func (c *CodexCollector) movedCursor(ctx context.Context, home, path string) (fileCursor, error) {
	info, err := usage.StatRollout(path)
	if err != nil {
		return fileCursor{}, unreadRollout{err}
	}
	name := filepath.Base(path)
	paths, err := sqlitedb.Column[string](ctx, c.Store.db, `SELECT path FROM file_cursors
		WHERE path<>?1 AND lower(substr(path,-length(?2)))=lower(?2) AND offset BETWEEN 1 AND ?3 AND boundary<>'' ORDER BY offset DESC`,
		path, name, info.Size())
	if err != nil {
		return fileCursor{}, err
	}
	for _, old := range paths {
		if !strings.EqualFold(filepath.Base(old), name) || !fspath.Within(home, old) {
			continue
		}
		if _, err := usage.StatRollout(old); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		cursor, err := c.Store.cursor(ctx, old)
		if err != nil {
			return fileCursor{}, err
		}
		if boundary, err := usage.HashBoundary(path, cursor.offset); err != nil {
			return fileCursor{}, unreadRollout{err}
		} else if boundary != cursor.boundary {
			continue
		}
		_, err = c.Store.db.ExecContext(ctx, `UPDATE OR REPLACE file_cursors SET path=? WHERE path=?`, path, old)
		return cursor, err
	}
	return fileCursor{}, nil
}

// usageTimes records the snapshots of a read rollout and returns which
// account used Codex at each of its times, and the offset up to which the
// rollout is done with: a record that has to wait is read again next pass.
// complete is false when a time's account may be told by what comes before the
// part read.
func (c *CodexCollector) usageTimes(ctx context.Context, read rolloutRead, log signInLog, now time.Time) (times map[int64]string, committed int64, complete bool, err error) {
	if read.partial {
		return nil, read.committed, false, nil
	}
	committed = read.committed
	points := read.points
	attribution := attribute(points, log)
	for i := range points {
		snapshot := points[i].snapshot
		if snapshot == nil {
			continue
		}
		account, decided, err := attribution.account(ctx, c.Store, i)
		if err != nil {
			return nil, 0, false, err
		}
		if !decided && now.Sub(points[i].at) < switchLag {
			// Written just before a switch, with nothing yet to tell whose it
			// is: read it again next pass, when the snapshots after the switch
			// show which windows the new account is in.
			committed = points[i].start
			points = points[:i]
			break
		}
		if points[i].undated {
			_, points[i].account, err = c.identify(ctx, *snapshot, points[i].at, account)
		} else {
			points[i].account, err = c.observe(ctx, *snapshot, points[i].at, account, false)
		}
		if err != nil {
			return nil, 0, false, err
		}
	}
	times, waiting, complete := attribution.usageAccounts(points, now)
	if waiting < len(points) {
		committed = points[waiting].start
	}
	return times, committed, complete, nil
}

// identify names the account a snapshot taken at at is recorded under, given
// the one signed in then ("" before account tracking began), and the account
// that used the token count on the same line, or none when that is not known.
func (c *CodexCollector) identify(ctx context.Context, snapshot codexSnapshot, at time.Time, signedIn string) (account, used string, err error) {
	if signedIn != "" {
		return signedIn, signedIn, nil
	}
	// Before tracking, the account is unknown but still distinct: name it
	// after its window until a tracked reading of that window claims it.
	if account, err = c.Store.historyAccount(ctx, snapshot.plan, snapshot.anchorKey, snapshot.anchorReset); err != nil {
		return "", "", err
	}
	// An untouched window read at 0% keeps sliding and names no account; the
	// conversation's other snapshots do. A window already counting down is
	// that account's, even while its use still rounds to 0%.
	if snapshot.anchorUsed > 0 || snapshot.counting(at) {
		used = account
	}
	return account, used, nil
}

// observe records a snapshot's windows and returns the account that used its
// token count, as identify does. With recorded set, a used window that is not
// recorded yet stays so.
func (c *CodexCollector) observe(ctx context.Context, snapshot codexSnapshot, at time.Time, signedIn string, recorded bool) (string, error) {
	account, used, err := c.identify(ctx, snapshot, at, signedIn)
	if err != nil {
		return "", err
	}
	if signedIn != "" {
		if err := c.Store.adoptHistory(ctx, account, snapshot.plan, snapshot.anchorKey, snapshot.anchorReset); err != nil {
			return "", err
		}
	}
	current := map[string]bool{}
	for _, window := range snapshot.windows {
		key := snapshot.key(window)
		current[key] = true
		if recorded && window.UsedPercent > 0 {
			known, err := c.Store.hasWindow(ctx, Codex, account, key, time.Unix(window.ResetsAt, 0))
			if err != nil {
				return "", err
			}
			if !known {
				continue
			}
		}
		if err := c.Store.Observe(ctx, snapshot.observation(window, account, at)); err != nil {
			return "", err
		}
	}
	// A snapshot lists every window of its limit the account has, so a limit
	// it no longer reports, like a 5-hour one after a change of plan, is gone.
	return used, c.Store.retireLatest(ctx, Codex, account, snapshot.limitID+":", current, at)
}
