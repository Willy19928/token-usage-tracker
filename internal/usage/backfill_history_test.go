package usage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

const historyBack = historyParent + "_" + historySecond // names a file the conversation was taken back in

// firstFile and backFile are the lines of a conversation's first file and of one
// it was taken back in, which opens in a turn unless that is empty.
func firstFile(lines ...string) []string {
	return append([]string{historyMeta("2026-11-20T01:00:00Z", historyParent, "", "")}, lines...)
}

func backFile(turn string, lines ...string) []string {
	head := []string{historyMeta("2026-11-20T02:00:00Z", historyParent, "", historyParent)}
	if turn != "" {
		head = append(head, taskStarted("2026-11-20T02:00:01Z", turn))
	}
	return append(head, lines...)
}

func inTurn(turn string, lines ...string) []string {
	return append([]string{taskStarted("2026-11-20T01:00:01Z", turn)}, lines...)
}

// upgrade has the files read again as an earlier version left them, after query
// changed what it counted.
func (l *historyLedger) upgrade(t *testing.T, query string, args ...any) {
	t.Helper()
	if query != "" {
		execLedger(t, l.st, fmt.Sprintf(query, args...))
	}
	execLedger(t, l.st, `DELETE FROM history_backfills`)
}

// What a file repeats of another one is only taken back when the ledger has it
// from there, and what version 1.3.1 took back beyond that is counted again.
func TestUpgradeCountsWhatNoOtherFileHas(t *testing.T) {
	const takeAll, takeRest = `DELETE FROM usage_events WHERE turn_id='%s'`,
		`UPDATE usage_events SET input_tokens=%d,cached_input_tokens=%d,output_tokens=%d,reasoning_output_tokens=%d,total_tokens=%d WHERE turn_id='%s'`
	request := historyCount("02:01", 1200, 200)
	t.Run("counted before the other file came", func(t *testing.T) {
		for _, taken := range []string{"", takeAll} {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "02", historyBack, backFile(historyTurn, forkContext("2026-11-20T02:00:02Z", historyTurn), request, historyCount("02:02", 1260, 60))...)
			l.check(t, "alone", false, 260)
			l.write(t, 0, "01", historyParent, firstFile(inTurn("t1", historyCount("01:01", 1000, 1000), historyCount("01:02", 1200, 200))...)...)
			l.check(t, "with the first file", false, 1260)
			before := listEvents(t, l.st)
			if taken != "" {
				taken = fmt.Sprintf(taken+" AND total_tokens=200", historyTurn)
			}
			l.upgrade(t, "%s", taken)
			l.check(t, "after an upgrade", false, 1260)
			l.check(t, "and later", false, 1260)
			l.upgrade(t, "")
			l.check(t, "after one more", false, 1260)
			after := listEvents(t, l.st)
			if len(after) != len(before) {
				t.Fatalf("%d events, want %d", len(after), len(before))
			}
			for i := range before {
				a, b := after[i], before[i]
				if a.TurnID != b.TurnID || a.Model != b.Model || !a.Timestamp.Equal(b.Timestamp) || a.Usage != b.Usage || a.ProjectPath != b.ProjectPath || a.ServiceMode != b.ServiceMode {
					t.Errorf("counted again as %+v, want %+v", a, b)
				}
			}
			l.check(t, "rebuilt", true, 1260)
		}
	})
	for name, c := range map[string]struct {
		first, back []string
		turn        string
	}{
		"in one turn":   {inTurn(historyTurn, historyCount("01:01", 1000, 200)), backFile(historyTurn, historyCount("02:01", 1000, 200)), historyTurn},
		"in no turn":    {[]string{historyCount("01:01", 1000, 200)}, backFile("", historyCount("02:01", 1000, 200)), ""},
		"without usage": {inTurn(historyTurn, historyCount("01:01", 1000, 0)), backFile(historyTurn, historyCount("02:01", 1000, 0)), historyTurn},
	} {
		t.Run("the same token count "+name, func(t *testing.T) {
			part := state(200)
			for i, taken := range []string{"", fmt.Sprintf(takeAll, c.turn), fmt.Sprintf(takeRest, part.in, part.cached, part.out, part.reasoning, part.total, c.turn)} {
				if i == 2 && name == "without usage" {
					continue
				}
				l := newHistoryLedger(t, 1)
				l.write(t, 0, "01", historyParent, firstFile(c.first...)...)
				l.write(t, 0, "02", historyBack, append(c.back, historyCount("02:02", 1100, 100))...)
				l.check(t, "read", false, 1100)
				if taken != "" {
					taken += " AND total_tokens=1000"
				}
				l.upgrade(t, "%s", taken)
				l.check(t, "after an upgrade", false, 1100)
				l.upgrade(t, "")
				l.check(t, "after one more", false, 1100)
			}
		})
	}
	// These opened from a counter that was counted elsewhere.
	const part = historyParent + "_" + historyChild
	for name, write := range map[string]func(l *historyLedger){
		"after an earlier file": func(l *historyLedger) {
			l.write(t, 0, "00", historyParent, firstFile(inTurn("t0", historyCount("00:01", 800, 800))...)...)
			l.write(t, 0, "01", part, firstFile(inTurn(historyTurn, historyCount("01:01", 1000, 200))...)...)
			l.write(t, 0, "02", historyBack, backFile(historyTurn, historyCount("02:01", 1000, 200))...)
		},
		"a fork with its parent's records": func(l *historyLedger) {
			l.write(t, 0, "00", historyParent, firstFile(inTurn("t0", historyCount("00:01", 800, 800))...)...)
			l.write(t, 0, "01", historyChild, historyMeta("2026-11-20T01:00:00Z", historyChild, historyParent, ""), historyMeta("2026-11-20T00:00:00Z", historyParent, "", ""),
				taskStarted("2026-11-20T00:00:01Z", "t0"), historyCount("00:01", 800, 800), taskStarted("2026-11-20T01:00:01Z", historyTurn), historyCount("01:01", 1000, 200))
			l.write(t, 0, "02", historyChild+"_"+historySecond, historyMeta("2026-11-20T02:00:00Z", historyChild, "", historyChild), taskStarted("2026-11-20T02:00:01Z", historyTurn), historyCount("02:01", 1000, 200))
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			write(l)
			l.check(t, "read", false, 1000)
			l.upgrade(t, "")
			l.check(t, "after an upgrade", false, 1000)
		})
	}
}

// What a file repeats is found wherever the one that has it is, however that is
// named, and in every segment of a session without turns.
func TestUpgradeFindsWhatAFileRepeats(t *testing.T) {
	first := firstFile(inTurn("t1", historyCount("01:01", 1000, 1000), historyCount("01:02", 1250, 250))...)
	back := backFile(historyTurn, historyCount("02:01", 1250, 250), historyCount("02:02", 1400, 150))
	for name, c := range map[string]struct {
		home    int
		moves   bool
		earlier bool
	}{
		"in its home": {}, "moved": {0, true, false}, "in another home": {1, false, false}, "moved in another home": {1, true, false}, "named later": {0, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			l, hour := newHistoryLedger(t, 2), "02"
			if c.earlier {
				hour = "00"
			}
			firstPath := l.write(t, c.home, "01", historyParent, first...)
			l.check(t, "the first file", false, 1250)
			backPath := l.write(t, 0, hour, historyBack, back...)
			l.check(t, "both", false, 1400)
			l.book(t, backPath, historyParent, historyTurn, 1250, 250)
			if c.moves {
				l.archive(t, c.home, firstPath)
			}
			l.check(t, "after an upgrade", false, 1400)
			l.check(t, "and later", false, 1400)
		})
	}
	t.Run("gone for now", func(t *testing.T) {
		l := newHistoryLedger(t, 2)
		firstPath := l.write(t, 1, "01", historyParent, first...)
		backPath := l.write(t, 0, "02", historyBack, back...)
		l.check(t, "read", false, 1400)
		l.book(t, backPath, historyParent, historyTurn, 1250, 1250) // all of the counter
		away := filepath.Join(t.TempDir(), filepath.Base(firstPath))
		if err := os.Rename(firstPath, away); err != nil {
			t.Fatal(err)
		}
		scanner := &Scanner{Store: l.st}
		// The scan that finds it can have passed the file that waits.
		for i, want := range []int64{1650, 1650, 1650, 1400} {
			if i == 2 {
				if err := os.Rename(away, firstPath); err != nil {
					t.Fatal(err)
				}
				l.archive(t, 1, firstPath)
			}
			if _, err := scanner.Scan(context.Background(), l.homes, false); err != nil {
				t.Fatal(err)
			}
			if got := accountingSum(t, l.st); got != want {
				t.Errorf("scan %d: counted %d, want %d", i, got, want)
			}
			if open := len(scanner.historyOpen); (open == 1) != (i < 2) {
				t.Errorf("scan %d: %d files wait", i, open)
			}
		}
	})
	t.Run("without turns", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "01", historyParent, firstFile(taskStarted("2026-11-20T01:00:01Z", "t1"), historyCount("01:01", 1000, 1000),
			taskStarted("2026-11-20T01:02:00Z", "t2"), historyCount("01:03", 100, 100), historyCount("01:04", 250, 150),
			taskStarted("2026-11-20T01:05:00Z", "t3"), historyCount("01:06", 300, 50))...)
		path := l.write(t, 0, "02", historyBack, backFile("", historyCount("02:01", 250, 150))...)
		l.check(t, "read", false, 1300)
		last := state(150)
		usage := model.TokenUsage{Input: last.in, CachedInput: last.cached, Output: last.out, ReasoningOutput: last.reasoning, Total: last.total}
		total := state(250)
		id := scopedEventID(historyParent, &store.FileCursor{Segment: 1}, model.TokenUsage{Input: total.in, CachedInput: total.cached, Output: total.out, ReasoningOutput: total.reasoning, Total: total.total})
		if inserted, err := l.st.InsertEvent(context.Background(), model.UsageEvent{ID: id, SessionID: historyParent, Segment: 1, Usage: usage,
			Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact}, path); err != nil || !inserted {
			t.Fatal(inserted, err)
		}
		l.upgrade(t, "")
		l.check(t, "after an upgrade", false, 1300)
	})
}

func (l *historyLedger) archive(t *testing.T, home int, path string) {
	t.Helper()
	to := filepath.Join(l.homes[home], "archived_sessions", filepath.Base(path))
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, to); err != nil {
		t.Fatal(err)
	}
}

// A conversation's files are read in the order they were written, whatever home
// each is in, also when only some name the one they go on from.
func TestFilesOfAConversationAreReadInOrder(t *testing.T) {
	plain := func(id, turn, at string, lines ...string) []string {
		return append([]string{historyMeta("2026-11-20T03:00:00Z", id, "", ""), taskStarted("2026-11-20T03:00:01Z", turn)}, lines...)
	}
	const third = historyParent + "_" + historyChild
	for name, c := range map[string]struct {
		first       []string // in the other home
		name        string
		next, later []string
		want        int64
	}{
		"a counter that restarted": {firstFile(append(inTurn("t1", historyCount("01:01", 400, 400)), taskStarted("2026-11-20T01:02:00Z", "t2"), historyCount("01:03", 1000, 1000), historyCount("01:04", 1150, 150))...),
			historyBack, backFile(historyTurn, historyCount("02:01", 1150, 150)), nil, 1550},
		"opened without a request": {firstFile(inTurn("t1", historyCount("01:01", 1000, 0), historyCount("01:04", 1150, 150))...),
			historyBack, backFile(historyTurn, historyCount("02:01", 1150, 150)), nil, 1150},
		"gone on from": {firstFile(inTurn("t1", historyCount("01:01", 1000, 1000))...),
			historyBack, backFile(historyTurn, historyCount("02:01", 1150, 150)), plain(historyParent, "t3", "03", historyCount("03:01", 1250, 100)), 1250},
		"taken back": {firstFile(inTurn("t1", historyCount("01:01", 1000, 1000), historyCount("01:02", 1150, 150))...),
			historyBack, backFile(historyTurn, historyCount("02:01", 1060, 60)), plain(historyParent, "t3", "03", historyCount("03:01", 1110, 50)), 1260},
		"forked": {firstFile(historyCount("01:01", 1000, 1000), historyCount("01:02", 1150, 150)), historyChild,
			[]string{historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, historyParent), taskStarted("2026-11-20T02:00:01Z", historyTurn), historyCount("02:01", 1150, 150), historyCount("02:02", 1250, 100)},
			plain(historyChild, "t3", "03", historyCount("03:01", 1310, 60)), 1310},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 2)
			l.write(t, 1, "01", historyParent, c.first...)
			l.write(t, 0, "02", c.name, c.next...)
			if c.later != nil {
				later := third
				if c.name == historyChild {
					later = historyChild + "_" + historySecond
				}
				l.write(t, 0, "03", later, c.later...)
			}
			l.check(t, "read", false, c.want)
			l.check(t, "rebuilt", true, c.want)
		})
	}
}

// What a file counted repeats of one that is put off is only told once that is
// read.
func TestUpgradeWaitsForAFilePutOff(t *testing.T) {
	l := newHistoryLedger(t, 2)
	next := []string{historyMeta("2026-11-20T03:00:00Z", historyChild, "", historyChild), taskStarted("2026-11-20T03:00:01Z", historyTurn), historyCount("03:01", 200, 200),
		taskStarted("2026-11-20T03:02:00Z", "t4"), historyCount("03:03", 130, 130)}
	l.write(t, 0, "03", historyChild+"_"+historySecond, next...)
	l.check(t, "alone", false, 330)
	l.upgrade(t, "")
	l.write(t, 0, "02", historyChild, historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, historyParent), taskStarted("2026-11-20T02:00:01Z", "t2"), historyCount("02:01", 200, 200))
	l.write(t, 1, "01", historyParent, firstFile(inTurn("t1", historyCount("01:01", 1000, 1000))...)...)
	l.check(t, "after an upgrade", false, 1330)
	l.check(t, "and later", false, 1330)
}
