package usage

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// historyThird is one more thread, which sorts after the others.
const historyThird = "01a0b400-0000-7000-8000-000000000005"

// parentFile is the file of a conversation with one request, and grownParent the
// same once it has one more, which forks can have counted before.
var (
	parentFile  = firstFile(startOf("01:00", "t1"), counted("01:01", 500, 500))
	grownParent = append(slices.Clone(parentFile), startOf("01:02", "tp"), counted("01:03", 1000, 500))
)

func (l *historyLedger) scan(t *testing.T, scanner *Scanner) ScanResult {
	t.Helper()
	result, err := scanner.Scan(context.Background(), l.homes, false)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// A fork that counted what its parent has only now is counted again, also when
// one of its files is missing at the time or the scan is cut short.
func TestForkIsCountedAgainOnceItCanBe(t *testing.T) {
	l, scanner := newHistoryLedger(t, 1), &Scanner{}
	scanner.Store = l.st
	l.write(t, 0, "01", historyParent, parentFile...)
	l.write(t, 0, "02", historyChild, forkFile("02:00", "t2", counted("02:01", 1000, 500), counted("02:02", 1050, 50))...)
	second := l.write(t, 0, "03", historyChild+"_"+historySecond, historyMeta("2026-11-20T03:00:00Z", historyChild, "", historyChild), startOf("03:00", "t3"), counted("03:01", 1100, 50))
	l.scan(t, scanner)
	if got := accountingSum(t, l.st); got != 1100*unit {
		t.Fatalf("counted %d", got)
	}
	data, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	l.write(t, 0, "01", historyParent, grownParent...)
	l.scan(t, scanner)
	l.idle(t, scanner)
	if err := os.WriteFile(second, data, 0o600); err != nil {
		t.Fatal(err)
	}
	l.scan(t, &Scanner{Store: l.st}) // The service was started again meanwhile.
	l.check(t, "with its file back", false, 1100*unit)
	l.checkRebuilt(t, 1100*unit)
}

// Which file of a fork repeats its parent, and how that was counted, makes no
// difference.
func TestForkIsCountedAgainWhicheverFileRepeats(t *testing.T) {
	for name, c := range map[string]struct {
		early, late   []string // by when they are written
		grown         []string // the parent with what the second one repeats
		before, after int64
	}{
		"the second": {forkFile("02:00", "t2", counted("02:01", 500, 500), counted("02:02", 530, 30)),
			forkFile("03:00", "t3", counted("03:01", 1000, 500), counted("03:02", 1100, 100)), grownParent, 1130, 1130},
		"the second, told as a branch": {forkFile("02:00", "t2", counted("02:01", 700, 200)),
			forkFile("03:00", "t3", counted("03:01", 1000, 500), counted("03:02", 1050, 50)), grownParent, 1250, 1250},
		"the second, in a later segment": {forkFile("02:00", "", counted("02:01", 690, 190), counted("02:02", 480, 480)),
			forkFile("03:00", "", counted("03:01", 1000, 300), counted("03:02", 1050, 50)),
			append(slices.Clone(parentFile), startOf("01:02", "tp"), counted("01:03", 700, 200), counted("01:04", 1000, 300)), 1520, 1720},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, parentFile...)
			l.write(t, 0, "02", historyChild, c.early...)
			l.write(t, 0, "03", historyChild+"_"+historySecond, c.late...)
			l.check(t, "read", false, c.before*unit)
			l.write(t, 0, "01", historyParent, c.grown...)
			l.check(t, "once the parent has it", false, c.after*unit)
			l.checkRebuilt(t, c.after*unit)
		})
	}
}

// A fork of a fork is counted again as well when the one between them is not:
// a file of it is missing, or it no longer holds what was counted.
func TestForkOfAForkThatStaysCounted(t *testing.T) {
	for _, missing := range []bool{true, false} {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "01", historyParent, parentFile...)
		l.write(t, 0, "02", historyChild, forkFile("02:00", "t2", counted("02:01", 1000, 500), counted("02:02", 1050, 50))...)
		second := l.write(t, 0, "03", historyChild+"_"+historySecond, historyMeta("2026-11-20T03:00:00Z", historyChild, "", historyChild), startOf("03:00", "t2b"), counted("03:01", 1080, 30))
		l.write(t, 0, "04", historyThird, historyMeta("2026-11-20T04:00:00Z", historyThird, historyChild, historyChild), startOf("04:00", "t3"), counted("04:01", 1100, 100), counted("04:02", 1170, 70))
		l.check(t, "read", false, 1250*unit)
		if !missing {
			execLedger(t, l.st, fmt.Sprintf(`INSERT INTO response_records(session_id,turn_id,response_id,usage_json,cumulative_json) VALUES('%s','t','gone','{}','{}')`, historyChild))
		} else if err := os.Remove(second); err != nil {
			t.Fatal(err)
		}
		l.write(t, 0, "01", historyParent, append(slices.Clone(grownParent), counted("01:04", 1100, 100))...)
		if _, err := (&Scanner{Store: l.st}).Scan(context.Background(), l.homes, false); err != nil {
			t.Fatal(err)
		}
		if own := sessionTotal(t, l.st, historyThird); own != 70*unit {
			t.Errorf("missing %v: the fork's fork has %d", missing, own)
		}
	}
}

// What a conversation counted is told from its files before its points are
// used, also when it grows by a record that counts nothing.
func TestForkOfAConversationWithoutPoints(t *testing.T) {
	l := newHistoryLedger(t, 1)
	fork := l.write(t, 0, "02", historyChild, forkFile("02:00", "t2", counted("02:01", 1000, 500), counted("02:02", 1050, 50))...)
	l.check(t, "alone", false, 550*unit)
	data, err := os.ReadFile(fork)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fork); err != nil {
		t.Fatal(err)
	}
	parent := l.write(t, 0, "01", historyParent, firstFile(startOf("01:00", "t1"), counted("01:01", 500, 500), counted("01:02", 1000, 500))...)
	l.check(t, "with its parent", false, 1550*unit)
	if err := os.WriteFile(fork, data, 0o600); err != nil {
		t.Fatal(err)
	}
	forgetSessionPoints(t, l.st)
	appendAccounting(t, parent, `{"timestamp":"2026-11-20T01:05:00Z","type":"turn_context","payload":{"turn_id":"t9","model":"m"}}`+"\n")
	l.check(t, "once the parent grew", false, 1050*unit)
}

// What one conversation loses by being counted again is not taken from what
// another one gained in the same scan.
func TestScanReportsWhatOthersGained(t *testing.T) {
	l := newHistoryLedger(t, 1)
	l.write(t, 0, "01", historyParent, parentFile...)
	l.write(t, 0, "02", historyChild, forkFile("02:00", "t2", counted("02:01", 1000, 500), counted("02:02", 1050, 50))...)
	l.check(t, "read", false, 1050*unit)
	l.write(t, 0, "01", historyParent, grownParent...)
	l.write(t, 0, "05", historyThird, historyMeta("2026-11-20T05:00:00Z", historyThird, "", ""), startOf("05:00", "t9"), counted("05:01", 100, 100))
	if got := l.scan(t, &Scanner{Store: l.st}).EventsInserted; got != 2 {
		t.Errorf("%d events, want the parent's and another conversation's", got)
	}
	l.check(t, "after it", false, 1150*unit)
}

// A conversation whose files were cut stays counted as it was, whatever is left
// of what was cut away: a file with another window that an earlier version did
// not note, the parent's history in front that has the same request, a later
// request of the turn, or the turn's start.
func TestCutConversationStaysCounted(t *testing.T) {
	const (
		unnoted = `UPDATE file_cursors SET rewrite_json=json_remove(rewrite_json,'$.window','$.reanchored')`
		noPoint = `; DELETE FROM session_points; DELETE FROM session_point_backfills`
	)
	head := historyMeta("2026-11-20T01:00:00Z", historyParent, "", "")
	copied := []string{historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, ""), head, startOf("01:00", "tp"), counted("01:01", 800, 800), counted("01:02", 1000, 200), startOf("02:00", historyTurn)}
	left := []string{startOf("02:05", "t3"), counted("02:06", 300, 300)}
	for name, c := range map[string]struct {
		hour, name      string
		whole, cut      []string
		laterName       string
		later           []string
		want            int64
		earlierVersions string
	}{
		"to one more window": {"01", historyParent, []string{head, windowAt(2), counted("01:01", 1000, 0), counted("01:02", 500, 500)},
			[]string{head, windowAt(3), counted("01:02", 500, 500)}, historyBack, backFile("", counted("02:01", 600, 100)), 1600, unnoted},
		"what the copied history has as well": {"02", historyChild, slices.Concat(copied, []string{counted("02:01", 800, 800)}, left), slices.Concat(copied, left),
			historyChild + "_" + historySecond, []string{historyMeta("2026-11-20T03:00:00Z", historyChild, "", historyChild), startOf("03:00", "t4"), counted("03:01", 300, 300)}, 1100, unnoted},
		"a turn's first request": {"02", historyChild, forkFile("02:00", "t0", counted("02:01", 1000, 1000), counted("02:02", 1200, 200)),
			forkFile("02:00", "t0", counted("02:02", 1200, 200)), "", nil, 1200, unnoted},
		"a turn's first request, without points": {"02", historyChild, forkFile("02:00", "t0", counted("02:01", 1000, 1000), counted("02:02", 1200, 200)),
			forkFile("02:00", "t0", counted("02:02", 1200, 200)), "", nil, 1200, unnoted + noPoint},
		"all but a turn's start": {"01", historyParent, []string{head, startOf("01:00", "t0"), counted("01:01", 1000, 0), startOf("01:02", "t1"), counted("01:03", 200, 200)},
			[]string{head, startOf("01:00", "t0"), startOf("01:02", "t1"), counted("01:03", 200, 200)}, historyBack, backFile("t2", counted("02:01", 300, 100)), 1300, unnoted},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, c.hour, c.name, c.whole...)
			if c.later != nil {
				l.write(t, 0, "03", c.laterName, c.later...)
			}
			l.check(t, "read", false, c.want*unit)
			before := l.told(t)
			l.write(t, 0, c.hour, c.name, c.cut...)
			l.check(t, "cut", false, c.want*unit)
			execLedger(t, l.st, c.earlierVersions)
			l.upgrade(t, "")
			for range 2 {
				l.check(t, "after an upgrade", false, c.want*unit)
			}
			if after := l.told(t); !slices.Equal(before, after) {
				t.Errorf("the ledger had %+v, now %+v", before, after)
			}
		})
	}
}

// A fork that was cut without losing anything still gives back what its parent
// turns out to have.
func TestCutForkGivesBackWhatItsParentHas(t *testing.T) {
	note := `{"timestamp":"2026-11-20T02:00:01Z","type":"event_msg","payload":{"type":"note","text":"` + strings.Repeat("n", 300) + `"}}`
	own := []string{counted("02:01", 1000, 500), counted("02:02", 1050, 50)}
	l := newHistoryLedger(t, 1)
	l.write(t, 0, "01", historyParent, parentFile...)
	l.write(t, 0, "02", historyChild, forkFile("02:00", "t2", slices.Concat([]string{note}, own)...)...)
	l.check(t, "read", false, 1050*unit)
	l.write(t, 0, "02", historyChild, forkFile("02:00", "t2", own...)...)
	l.check(t, "cut", false, 1050*unit)
	l.write(t, 0, "01", historyParent, grownParent...)
	l.check(t, "once the parent has it", false, 1050*unit)
	l.checkRebuilt(t, 1050*unit)
}

// An earlier version that took a fork's own records to begin sooner counted
// its parent's history in it. That goes, as it is nothing of the fork's.
func TestUpgradeTakesBackCopiedHistory(t *testing.T) {
	l := newHistoryLedger(t, 1)
	path := l.write(t, 0, "02", historyChild, historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, ""), historyMeta("2026-11-20T01:00:00Z", historyParent, "", ""),
		startOf("01:00", "tp"), counted("01:01", 800, 800), counted("01:02", 1000, 200), startOf("02:00", historyTurn), counted("02:01", 1050, 50))
	l.write(t, 0, "03", historyChild+"_"+historySecond, historyMeta("2026-11-20T03:00:00Z", historyChild, "", historyChild), startOf("03:00", "t4"), counted("03:01", 1080, 30))
	l.check(t, "read", false, 80*unit)
	l.book(t, path, historyChild, "tp", 800*unit, 800*unit)
	l.book(t, path, historyChild, "tp", 1000*unit, 200*unit)
	execLedger(t, l.st, fmt.Sprintf(`UPDATE file_cursors SET replay_offset=1 WHERE path='%s'`, path))
	l.check(t, "after an upgrade", false, 80*unit)
	l.checkRebuilt(t, 80*unit)
}
