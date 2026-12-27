package usage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

// told is what the ledger has of a request, apart from when it was read.
type told struct {
	id, turn, model, project, mode string
	at                             time.Time
	usage                          model.TokenUsage
}

func (l *historyLedger) told(t *testing.T) (out []told) {
	t.Helper()
	for _, e := range listEvents(t, l.st) {
		out = append(out, told{e.ID, e.TurnID, e.Model, e.ProjectPath, e.ServiceMode.ServiceMode, e.Timestamp, e.Usage})
	}
	slices.SortFunc(out, func(a, b told) int { return strings.Compare(a.id, b.id) })
	return out
}

// checkRebuilt checks that a rebuild finds just what the ledger has already.
func (l *historyLedger) checkRebuilt(t *testing.T, want int64) {
	t.Helper()
	before, warnings := l.told(t), countRows(t, l.st, "warnings")
	l.check(t, "rebuilt", true, want)
	if after := l.told(t); !slices.Equal(before, after) {
		t.Errorf("the ledger had %+v, a rebuild finds %+v", before, after)
	}
	if after := countRows(t, l.st, "warnings"); warnings != after {
		t.Errorf("%d warnings, a rebuild finds %d", warnings, after)
	}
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
		for i, want := range []int64{2650, 2650, 1400, 1400} {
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
			if done := countRows(t, l.st, "history_backfills"); (done == 0) != (i < 2) {
				t.Errorf("scan %d: %d files are done with", i, done)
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

// timedMeta is the metadata of a file that tells when it was written itself.
func timedMeta(at, base string) string {
	return strings.Replace(historyMeta("2026-11-20T09:00:00Z", historyParent, "", base), `"cwd"`, `"timestamp":"`+at+`","cwd"`, 1)
}

// The files of a conversation count the same in whatever order they turn up,
// one scan after the other, and in whatever home they are.
func TestFilesTurnUpInAnyOrder(t *testing.T) {
	const third = historyParent + "_" + historyChild
	restarted := firstFile(append(inTurn("t1", historyCount("01:01", 1000, 1000)), taskStarted("2026-11-20T01:02:00Z", "t2"), forkContext("2026-11-20T01:02:01Z", "t2"),
		historyCount("01:03", 150, 150), historyCount("01:04", 400, 250))...)
	plain := func(lines ...string) []string {
		return append([]string{historyMeta("2026-11-20T03:00:00Z", historyParent, "", ""), taskStarted("2026-11-20T03:00:01Z", "t3")}, lines...)
	}
	record := strings.TrimSpace(responseLine(historyParent, "t2", "r1", "2026-11-20T01:02:00Z", state(200).json(), state(200).json()))
	type file struct {
		hour, name string
		lines      []string
	}
	for name, c := range map[string]struct {
		files []file
		want  int64
	}{
		"the last request repeated": {[]file{{"01", historyParent, restarted}, {"02", historyBack, backFile(historyTurn, historyCount("02:01", 400, 250))}}, 1400},
		"a request sent again":      {[]file{{"01", historyParent, restarted}, {"02", historyBack, backFile(historyTurn, historyCount("02:01", 500, 100))}}, 1500},
		"three files": {[]file{{"01", historyParent, firstFile(inTurn("t1", historyCount("01:01", 1000, 1000))...)}, {"02", historyBack, backFile(historyTurn, historyCount("02:01", 1150, 150))},
			{"03", third, plain(historyCount("03:01", 1250, 100))}}, 1250},
		"nothing tells that they go on": {[]file{{"01", historyParent, firstFile(inTurn("t1", historyCount("01:01", 1000, 1000))...)}, {"03", third, plain(historyCount("03:01", 1250, 250))}}, 1250},
		"counted by its record":         {[]file{{"01", historyParent, firstFile(inTurn("t1", historyCount("01:01", 1000, 1000), taskStarted("2026-11-20T01:01:30Z", "t2"), record, historyCount("01:02", 1200, 200))...)}, {"02", historyBack, backFile(historyTurn, historyCount("02:01", 1200, 200))}}, 1200},
		"named and timed before the one it goes on from": {[]file{{"04", historyParent, append([]string{historyMeta("2026-11-20T04:00:00Z", historyParent, "", "")}, inTurn("t1", historyCount("04:01", 1000, 800))...)},
			{"02", historyBack, backFile(historyTurn, historyCount("02:01", 1000, 200))}}, 1000},
		"named by other clocks": {[]file{{"09", historyParent, append([]string{timedMeta("2026-11-20T01:00:00Z", "")}, inTurn("t1", historyCount("01:01", 1000, 1000))...)},
			{"03", historyBack, append([]string{timedMeta("2026-11-20T02:00:00Z", "")}, historyCount("02:01", 1300, 300))}}, 1300},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, homes := range []int{1, 2} {
				for start := range c.files {
					for _, back := range []bool{false, true}[:len(c.files)-1] {
						l := newHistoryLedger(t, homes)
						for i := range c.files {
							at := (start + i) % len(c.files)
							if back {
								at = (start + len(c.files) - i) % len(c.files)
							}
							l.write(t, at%homes, c.files[at].hour, c.files[at].name, c.files[at].lines...)
							if _, err := (&Scanner{Store: l.st}).Scan(context.Background(), l.homes, false); err != nil {
								t.Fatal(err)
							}
						}
						when := fmt.Sprintf("%d homes, from %d, back %v", homes, start, back)
						l.check(t, when, false, c.want)
						l.checkRebuilt(t, c.want)
						l.upgrade(t, `UPDATE usage_events SET total_tokens=total_tokens+7`)
						l.check(t, when+", after an upgrade", false, c.want)
					}
				}
			}
		})
	}
}

// A file that grows by a request that was counted from a later one, which came
// first in full, has the conversation counted again. Nothing else does.
func TestEarlierFileGrowsAfterALaterOneWasRead(t *testing.T) {
	record := strings.TrimSpace(responseLine(historyParent, "t2", "r1", "2026-11-20T01:03:00Z", state(250).json(), state(250).json()))
	for name, tail := range map[string][]string{
		"a counter that restarted": {historyCount("01:03", 250, 250)},
		"counted by its record":    {record, historyCount("01:03", 1250, 250)},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			first := append(firstFile(inTurn("t1", historyCount("01:01", 1000, 1000))...), taskStarted("2026-11-20T01:02:00Z", "t2"))
			l.write(t, 0, "01", historyParent, first...)
			total := int64(1250)
			if name == "a counter that restarted" {
				total = 250
			}
			l.write(t, 0, "02", historyBack, backFile(historyTurn, historyCount("02:01", total, 250), historyCount("02:02", total+50, 50))...)
			l.check(t, "read", false, 1300)
			l.write(t, 0, "01", historyParent, append(first, tail...)...)
			l.check(t, "grown", false, 1300)
			l.checkRebuilt(t, 1300)
			revision, err := l.st.DataRevision(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			l.check(t, "read again", false, 1300)
			if after, err := l.st.DataRevision(context.Background()); err != nil || after != revision {
				t.Errorf("an idle scan moved the revision from %d to %d, %v", revision, after, err)
			}
		})
	}
}

// What was counted while a file of the conversation was missing is counted
// again once that is back where it was.
func TestMissingFileComesBack(t *testing.T) {
	l := newHistoryLedger(t, 1)
	path := l.write(t, 0, "01", historyParent, firstFile(inTurn("t1", historyCount("01:01", 1000, 1000), historyCount("01:02", 1500, 500), historyCount("01:03", 1800, 300))...)...)
	l.check(t, "read", false, 1800)
	forgetSessionPoints(t, l.st)
	away := filepath.Join(t.TempDir(), "away.jsonl")
	if err := os.Rename(path, away); err != nil {
		t.Fatal(err)
	}
	scanner := &Scanner{Store: l.st}
	scan := func(when string, want int64) {
		t.Helper()
		if _, err := scanner.Scan(context.Background(), l.homes, false); err != nil {
			t.Fatal(err)
		}
		if got := accountingSum(t, l.st); got != want {
			t.Errorf("%s: counted %d, want %d", when, got, want)
		}
	}
	l.write(t, 0, "02", historyBack, backFile(historyTurn, historyCount("02:01", 1500, 500))...)
	scan("while it is missing", 2300)
	scan("still", 2300)
	if err := os.Rename(away, path); err != nil {
		t.Fatal(err)
	}
	scan("back", 1800)
	l.checkRebuilt(t, 1800)
}

// Files that no longer hold what was counted of them are not counted again:
// neither one that Codex cut to a later window, nor one that lost a request.
func TestConversationThatIsNoLongerWholeStaysCounted(t *testing.T) {
	record := func(id string, total int64) string {
		return strings.TrimSpace(responseLine(historyParent, "t1", id, "2026-11-20T01:01:00Z", state(100).json(), state(total).json()))
	}
	window := `{"timestamp":"2026-11-20T01:00:01Z","type":"compacted","payload":{"message":"","window_number":3}}`
	head := historyMeta("2026-11-20T01:00:00Z", historyParent, "", "")
	turn := taskStarted("2026-11-20T01:00:01Z", "t1")
	for name, c := range map[string]struct{ whole, cut []string }{
		"cut to a later window": {[]string{head, turn, historyCount("01:01", 1000, 1000), historyCount("01:02", 1250, 250)}, []string{head, window, turn, historyCount("01:02", 1250, 250)}},
		"without a request":     {[]string{head, turn, record("r1", 100), record("r2", 200), historyCount("01:02", 200, 100)}, []string{head, turn, record("r2", 200), historyCount("01:02", 200, 100)}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, c.whole...)
			l.write(t, 0, "02", historyBack, backFile(historyTurn, historyCount("02:01", 5000, 70))...)
			if _, err := (&Scanner{Store: l.st}).Scan(context.Background(), l.homes, false); err != nil {
				t.Fatal(err)
			}
			want, before := accountingSum(t, l.st), l.told(t)
			l.write(t, 0, "01", historyParent, c.cut...)
			l.check(t, "cut", false, want)
			l.upgrade(t, "")
			for range 2 {
				l.check(t, "after an upgrade", false, want)
				if after := l.told(t); !slices.Equal(before, after) {
					t.Errorf("the ledger had %+v, now %+v", before, after)
				}
				if n := countRows(t, l.st, "history_backfills"); n != 2 {
					t.Errorf("%d files are done with, want 2", n)
				}
			}
		})
	}
}

// A fork is counted again after its parent, whose states tell what it repeats.
func TestForkIsCountedAgainAfterItsParent(t *testing.T) {
	const parent, fork = historyChild, historyParent // the fork's ID sorts first
	l := newHistoryLedger(t, 1)
	l.write(t, 0, "01", parent, append([]string{historyMeta("2026-11-20T01:00:00Z", parent, "", "")}, inTurn("t1", historyCount("01:01", 1000, 1000))...)...)
	l.write(t, 0, "02", parent+"_"+historySecond, historyMeta("2026-11-20T02:00:00Z", parent, "", parent), taskStarted("2026-11-20T02:00:01Z", "t2"), historyCount("02:01", 1150, 150))
	l.write(t, 0, "03", fork, historyMeta("2026-11-20T03:00:00Z", fork, parent, parent), taskStarted("2026-11-20T03:00:01Z", historyTurn), historyCount("03:01", 1150, 150), historyCount("03:02", 1250, 100))
	l.check(t, "read", false, 1250)
	l.upgrade(t, `DELETE FROM session_points`)
	l.check(t, "after an upgrade", false, 1250)
	l.checkRebuilt(t, 1250)
}

// A file that starts in the middle of a counter counts all of it, so one that
// goes on from before its first request adds only its own.
func TestStateBeforeTheFirstRequestIsCounted(t *testing.T) {
	l := newHistoryLedger(t, 1)
	l.write(t, 0, "01", historyParent, firstFile(inTurn("t1", historyCount("01:01", 1000, 200))...)...)
	l.write(t, 0, "02", historyBack, backFile(historyTurn, historyCount("02:01", 1050, 250))...)
	l.check(t, "read", false, 1250)
	if n := countRows(t, l.st, "warnings"); n != 0 {
		t.Errorf("%d warnings", n)
	}
	l.checkRebuilt(t, 1250)
}

// A fork that names no boundary opens on its parent's history, whose states are
// not its own when they are looked up later.
func TestStatesOfAForkWithoutABoundaryAreItsOwn(t *testing.T) {
	l := newHistoryLedger(t, 1)
	l.write(t, 0, "01", historyChild, historyMeta("2026-11-20T01:00:00Z", historyChild, historyParent, ""), historyCount("01:01", 1000, 60), historyCount("01:02", 1040, 40))
	l.check(t, "read", false, 100)
	forgetSessionPoints(t, l.st)
	l.write(t, 0, "02", historyChild+"_"+historySecond, historyMeta("2026-11-20T02:00:00Z", historyChild, "", ""), historyCount("02:01", 1066, 26))
	l.check(t, "gone on", false, 126)
	l.checkRebuilt(t, 126)
}

// Reading a file again for its modes corrects the turn and model of every
// request counted from it: after it moved, without a turn after its counter
// restarted, and a fork's first one that leaves out categories.
func TestReadingModesAgainFindsEveryRequest(t *testing.T) {
	tokens := func(v vec) model.TokenUsage {
		return model.TokenUsage{Input: v.in, CachedInput: v.cached, Output: v.out, ReasoningOutput: v.reasoning, Total: v.total}
	}
	first := historyCount("01:01", 1000, 200)
	for _, v := range []vec{state(1000), state(200)} {
		first = strings.Replace(first, fmt.Sprintf(`"cached_input_tokens":%d,"cache_write_input_tokens":0,`, v.cached), "", 1)
		first = strings.Replace(first, fmt.Sprintf(`"reasoning_output_tokens":%d,`, v.reasoning), "", 1)
	}
	forked := state(1000)
	forked.cached, forked.reasoning = state(800).cached, state(800).reasoning
	type old struct {
		turn    string
		segment int64
		state   vec
	}
	for name, c := range map[string]struct {
		lines []string
		moved bool
		had   []old
	}{
		"after it moved": {firstFile(forkContext("2026-11-20T01:00:00Z", "t0"), taskStarted("2026-11-20T01:00:01Z", "t1"), historyCount("01:01", 100, 100)), true, []old{{"t0", 0, state(100)}}},
		"after a counter restarted": {firstFile(taskStarted("2026-11-20T01:00:01Z", "t1"), historyCount("01:01", 1000, 1000), historyCount("01:02", 300, 300)), false,
			[]old{{"", 0, state(1000)}, {"", 1, state(300)}}},
		"a fork's first": {[]string{historyMeta("2026-11-20T01:00:00Z", historyParent, historyChild, ""), historyMeta("2026-11-20T00:00:00Z", historyChild, "", ""),
			historyCount("00:01", 800, 800), taskStarted("2026-11-20T01:00:02Z", historyTurn), first}, false, []old{{"", 0, forked}}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			path := l.write(t, 0, "01", historyParent, c.lines...)
			if _, err := (&Scanner{Store: l.st}).Scan(context.Background(), l.homes, false); err != nil {
				t.Fatal(err)
			}
			want := l.told(t)
			from := path
			if c.moved {
				from = filepath.Join(filepath.Dir(path), "before", filepath.Base(path))
			}
			for _, was := range c.had {
				id := scopedEventID(historyParent, &store.FileCursor{TurnID: want[0].turn}, tokens(was.state))
				before := scopedEventID(historyParent, &store.FileCursor{TurnID: was.turn, Segment: was.segment}, tokens(was.state))
				execLedger(t, l.st, fmt.Sprintf(`UPDATE usage_events SET id='%s',turn_id='%s',origin_path='%s' WHERE id='%s'`, before, was.turn, from, id))
			}
			if changed := l.told(t); slices.Equal(changed, want) {
				t.Fatal("the ledger is not as an earlier version left it")
			}
			execLedger(t, l.st, `DELETE FROM mode_file_backfills`)
			l.check(t, "after an upgrade", false, accountingSum(t, l.st))
			if got := l.told(t); !slices.Equal(got, want) {
				t.Errorf("the ledger has %+v, want %+v", got, want)
			}
			if n := countRows(t, l.st, `usage_events WHERE origin_path<>'`+path+`'`); n != 0 {
				t.Errorf("%d events are not of the file", n)
			}
		})
	}
}
