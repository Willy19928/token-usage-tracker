package usage

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// counted and requested are a token count and the record of a request in units
// that keep every category whole, and forkFile the lines of a fork's file that
// goes on from its parent.

const unit = 20

func counted(at string, total, last int64) string { return historyCount(at, total*unit, last*unit) }

func requested(session, turn, id, at string, usage, total int64) string {
	return recordOf(session, turn, id, at, usage*unit, total*unit)
}

func forkFile(at, turn string, lines ...string) []string {
	head := []string{historyMeta("2026-11-20T"+at+":00Z", historyChild, historyParent, historyParent)}
	if turn != "" {
		head = append(head, startOf(at, turn))
	}
	return append(head, lines...)
}

// checkCounted reads the files and checks what they count, also when they are
// read again and by a rebuild, and that nothing was unclear unless warned.
func (l *historyLedger) checkCounted(t *testing.T, want int64, warned bool) {
	t.Helper()
	l.check(t, "read", false, want*unit)
	l.check(t, "read again", false, want*unit)
	l.checkRebuilt(t, want*unit)
	if n := countRows(t, l.st, "warnings"); (n > 0) != warned {
		t.Errorf("%d warnings", n)
	}
}

// A fork's file opens on its parent's history whatever its other files counted:
// also after another one that was forked too, or whose counter restarted.
func TestForkedFilesEachOpenOnTheirParent(t *testing.T) {
	for name, c := range map[string]struct {
		first []string
		want  int64
	}{
		"after a file with a counter of its own": {forkFile("02:00", "t2", counted("02:01", 150, 150)), 1200},
		"after a counter that restarted":         {forkFile("02:00", "t2", counted("02:01", 1200, 200), startOf("02:02", "t2b"), counted("02:03", 500, 500)), 1750},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, firstFile(startOf("01:00", "t1"), counted("01:01", 500, 500), counted("01:02", 1000, 500))...)
			l.write(t, 0, "02", historyChild, c.first...)
			l.write(t, 0, "03", historyChild+"_"+historySecond, forkFile("03:00", "t3", counted("03:01", 1000, 500), counted("03:02", 1050, 50))...)
			l.checkCounted(t, c.want, false)
		})
	}
}

// Whatever a turn's first token count comes after, the counter is known to have
// begun where it did: on another file's history, where a file before left it, or
// anew. Requests without a record are then found missing.
func TestCounterOfATurnBeginsWhereItDid(t *testing.T) {
	record := func(session, turn string) func(id, at string, usage, total int64) string {
		return func(id, at string, usage, total int64) string { return requested(session, turn, id, at, usage, total) }
	}
	fork, back, own := record(historyChild, "t2"), record(historyParent, "t2"), record(historyParent, "t1")
	whole := firstFile(startOf("01:00", "t1"), counted("01:01", 1000, 1000))
	restarted := firstFile(startOf("01:00", "t0"), counted("01:01", 400, 400), startOf("01:02", "t1"), counted("01:03", 600, 600), counted("01:04", 1000, 400))
	begun := firstFile(startOf("01:00", "t0"), counted("01:01", 1000, 1000), startOf("01:02", "t1"), own("r1", "01:03", 250, 250))
	const forked = historyChild
	for name, c := range map[string]struct {
		first  []string
		name   string
		second []string
		want   int64
		warned bool
	}{
		"a fork's request with a record, then one without": {whole, forked,
			forkFile("02:00", "t2", fork("r1", "02:01", 250, 250), counted("02:01", 1250, 250), counted("02:02", 1300, 50)), 1300, false},
		"a fork's two requests told as one": {whole, forked,
			forkFile("02:00", "t2", fork("r1", "02:01", 250, 250), fork("r2", "02:02", 100, 350), counted("02:02", 1350, 350)), 1350, false},
		"a fork's last two of three told as one": {whole, forked,
			forkFile("02:00", "t2", fork("r1", "02:01", 250, 250), fork("r2", "02:02", 100, 350), fork("r3", "02:03", 80, 430), counted("02:03", 1430, 180)), 1430, false},
		"a fork's second request, then one without a record": {whole, forked,
			forkFile("02:00", "t2", fork("r1", "02:01", 250, 250), fork("r2", "02:02", 100, 350), counted("02:02", 1350, 100), counted("02:03", 1400, 50)), 1400, false},
		"a fork's request without a record, then one with it": {whole, forked,
			forkFile("02:00", "t2", counted("02:01", 1250, 250), fork("r2", "02:02", 100, 350), counted("02:03", 1400, 50)), 1400, false},
		"a fork's request of which nothing tells": {whole, forked,
			forkFile("02:00", "t2", fork("r1", "02:01", 250, 250), counted("02:03", 1350, 50)), 1250, true},
		"a request after a counter that restarted": {restarted, historyBack,
			backFile("t2", back("r1", "02:01", 250, 250), counted("02:01", 1250, 250), counted("02:02", 1300, 50)), 1700, false},
		"a record after a counter that restarted": {restarted, historyBack,
			backFile("t2", counted("02:01", 1200, 200), back("r1", "02:02", 50, 250), counted("02:02", 1250, 50), counted("02:03", 1310, 60)), 1710, false},
		"it restarts once more at the same total": {restarted, historyBack,
			backFile("t2", counted("02:01", 1000, 1000), counted("02:02", 1200, 200)), 2600, false},
		"it restarts once more in one file": {append(slices.Clone(restarted), startOf("02:00", "t2"), counted("02:01", 1000, 1000), counted("02:02", 1200, 200)), "", nil, 2600, false},
		"it restarts with two requests":     {append(slices.Clone(begun), own("r2", "01:04", 100, 350), counted("01:04", 350, 100), counted("01:05", 400, 50)), "", nil, 1400, false},
		"it restarts in the file before":    {begun, historyBack, backFile("t1", counted("02:01", 350, 100)), 1350, false},
		"it goes on after a request of the same size": {firstFile(startOf("01:00", "t0"), counted("01:01", 100, 100), startOf("01:02", "t1"),
			own("r1", "01:03", 100, 100), counted("01:03", 200, 100)), "", nil, 200, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, c.first...)
			if c.second != nil {
				l.write(t, 0, "02", c.name, c.second...)
			}
			l.checkCounted(t, c.want, c.warned)
		})
	}
}

// A fork can go back to before it was one: to a request of its parent, or to one
// sent from there anew.
func TestForkGoesBackToItsParentsRequests(t *testing.T) {
	parent := firstFile(startOf("01:00", "t1"), counted("01:01", 500, 500), counted("01:02", 800, 300), counted("01:03", 1000, 200))
	restarted := firstFile(startOf("01:00", "t0"), counted("01:01", 900, 900), startOf("01:02", "t1"), counted("01:03", 500, 500), counted("01:04", 800, 300), counted("01:05", 1000, 200))
	for name, c := range map[string]struct {
		back []string
		want int64
	}{
		"the first":            {[]string{counted("03:01", 500, 500), counted("03:02", 570, 70)}, 70},
		"a later one":          {[]string{counted("03:01", 800, 300), counted("03:02", 870, 70)}, 70},
		"a new one from there": {[]string{counted("03:01", 870, 70), counted("03:02", 900, 30)}, 100},
	} {
		for _, first := range [][]string{parent, restarted} {
			for _, late := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, restarted %v, late %v", name, len(first) > len(parent), late), func(t *testing.T) {
					l := newHistoryLedger(t, 1)
					if !late {
						l.write(t, 0, "01", historyParent, first...)
					}
					l.write(t, 0, "02", historyChild, forkFile("02:00", "t2", counted("02:02", 1100, 100))...)
					l.write(t, 0, "03", historyChild+"_"+historySecond, append([]string{historyMeta("2026-11-20T03:00:00Z", historyChild, "", historyChild), startOf("03:00", "t3")}, c.back...)...)
					want := int64(1000) + 100 + c.want
					if len(first) > len(parent) {
						want += 900
					}
					if late {
						l.scan(t, &Scanner{Store: l.st})
						l.write(t, 0, "01", historyParent, first...)
						l.check(t, "with the parent", false, want*unit)
						if name != "a new one from there" { // Its notice of a gap stays; nothing it counted was the parent's.
							l.checkRebuilt(t, want*unit)
						}
						return
					}
					l.checkCounted(t, want, false)
				})
			}
		}
	}
}

// A turn that goes back to an earlier state begins there, not at the most that
// the conversation had.
func TestTurnBeginsWhereItWentBackTo(t *testing.T) {
	first := firstFile(startOf("01:00", "t1"), counted("01:01", 500, 500), counted("01:02", 800, 300), counted("01:03", 1000, 200))
	record := requested(historyParent, "t2", "r1", "02:02", 60, 130)
	for name, lines := range map[string][]string{
		"with a request":            {counted("02:01", 870, 70), record, counted("02:02", 930, 60), counted("02:03", 970, 40)},
		"with what it goes back to": {counted("02:01", 800, 300), counted("02:01", 870, 70), record, counted("02:02", 930, 60), counted("02:03", 970, 40)},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, first...)
			l.write(t, 0, "02", historyBack, backFile("t2", lines...)...)
			l.checkCounted(t, 1170, false)
		})
	}
}

// A total without its categories that no request record tells of is not passed
// over in silence.
func TestTotalWithoutCategoriesBesideRecords(t *testing.T) {
	const total = `{"input_tokens":0,"output_tokens":0,"total_tokens":500}`
	for _, last := range []string{total, `{"input_tokens":0,"output_tokens":0,"total_tokens":0}`, `{"input_tokens":30,"output_tokens":20,"total_tokens":50}`} {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "01", historyParent, firstFile(startOf("01:00", "t1"), requested(historyParent, "t1", "r1", "01:01", 0, 0),
			tokenLine("2026-11-20T01:02:00Z", total, last))...)
		l.check(t, "read", false, 0)
		if n := countRows(t, l.st, "warnings WHERE kind='"+unmatchedUsage+"'"); n != 1 {
			t.Errorf("%s: %d warnings", last, n)
		}
	}
}

// Reading a file again for its modes tells what its last turn began with, which
// earlier versions did not keep, but not when the file does not show it.
func TestReadingModesAgainTellsWhatATurnBeganWith(t *testing.T) {
	for name, c := range map[string]struct {
		session, name string
		lines, more   []string
		want          int64
	}{
		"in the file": {historyParent, historyParent, firstFile(startOf("01:00", "t1"), counted("01:01", 1000, 1000), startOf("01:02", "t2"), counted("01:03", 1250, 250)), nil, 1400},
		"in another":  {historyChild, historyChild, forkFile("02:00", "t2", counted("02:01", 1250, 250)), firstFile(startOf("01:00", "t1"), counted("01:01", 1000, 1000)), 1400},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			if c.more != nil {
				l.write(t, 0, "01", historyParent, c.more...)
			}
			path := l.write(t, 0, "02", c.name, c.lines...)
			l.check(t, "read", false, 1250*unit)
			for _, table := range []string{"file_cursors", "session_cursors"} {
				execLedger(t, l.st, `UPDATE `+table+` SET accounting_json=json_remove(accounting_json,'$.opened')`)
			}
			execLedger(t, l.st, `DELETE FROM mode_file_backfills`)
			l.check(t, "after an upgrade", false, 1250*unit)
			cursor, _, err := l.st.GetCursor(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			if opened := cursor.Accounting.Opened; (opened != nil) != (c.more == nil) || opened != nil && opened.Total != 1000*unit {
				t.Errorf("the turn began with %+v", opened)
			}
			appendAccounting(t, path, requested(c.session, "t2", "r2", "02:02", 100, 350)+"\n"+counted("02:03", 1400, 50)+"\n")
			if c.more == nil {
				l.check(t, "gone on", false, c.want*unit)
				if n := countRows(t, l.st, "warnings"); n != 0 {
					t.Errorf("%d warnings", n)
				}
			}
			l.check(t, "rebuilt", true, c.want*unit)
		})
	}
}

// A single file that version 1.3.4 counted too low, and warned of, is counted
// again by an upgrade.
func TestUpgradeCountsAFileWithUnmatchedUsageAgain(t *testing.T) {
	own := func(id, at string, usage, total int64) string {
		return requested(historyParent, "t1", id, at, usage, total)
	}
	for _, warned := range []bool{true, false} {
		l := newHistoryLedger(t, 1)
		path := l.write(t, 0, "01", historyParent, firstFile(startOf("01:00", "t0"), counted("01:01", 1000, 1000), startOf("01:02", "t1"),
			own("r1", "01:03", 250, 250), own("r2", "01:04", 100, 350), counted("01:04", 350, 100), counted("01:05", 400, 50))...)
		l.check(t, "read", false, 1400*unit)
		want := l.told(t)
		execLedger(t, l.st, fmt.Sprintf(`DELETE FROM usage_events WHERE total_tokens=%d`, 50*unit))
		if warned {
			if err := l.st.AddWarning(context.Background(), unmatchedUsage, path, "1.3.4"); err != nil {
				t.Fatal(err)
			}
		}
		execLedger(t, l.st, `UPDATE meta SET value='4' WHERE key='history_backfill_version'`)
		reopened := &historyLedger{homes: l.homes, st: openLedger(t, dbPath(t, l.st))}
		if !warned {
			reopened.check(t, "without a warning", false, 1350*unit)
			continue
		}
		reopened.check(t, "after an upgrade", false, 1400*unit)
		if got := reopened.told(t); !slices.Equal(got, want) {
			t.Errorf("the ledger has %+v, want %+v", got, want)
		}
		if n := countRows(t, l.st, "warnings"); n != 0 {
			t.Errorf("%d warnings are left", n)
		}
	}
}
