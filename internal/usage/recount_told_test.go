package usage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
)

func startOf(at, turn string) string { return taskStarted("2026-11-20T"+at+":00Z", turn) }

func windowAt(number int) string {
	return fmt.Sprintf(`{"timestamp":"2026-11-20T01:00:01Z","type":"compacted","payload":{"message":"","window_number":%d}}`, number)
}

func recordOf(session, turn, id, at string, usage, total int64) string {
	return strings.TrimSpace(responseLine(session, turn, id, "2026-11-20T"+at+":00Z", state(usage).json(), state(total).json()))
}

// idle checks that scans which find nothing new write nothing.
func (l *historyLedger) idle(t *testing.T, scanner *Scanner) {
	t.Helper()
	before, err := l.st.DataRevision(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := scanner.Scan(context.Background(), l.homes, false); err != nil {
			t.Fatal(err)
		}
	}
	if after, err := l.st.DataRevision(context.Background()); err != nil || after != before {
		t.Errorf("idle scans moved the revision from %d to %d: %v", before, after, err)
	}
}

// A conversation is not counted again from files that a request was cut out of,
// also when an earlier version read them on after that and kept no note of it,
// and whatever the requests left are like.
func TestConversationThatLostARequestStaysCounted(t *testing.T) {
	head := historyMeta("2026-11-20T01:00:00Z", historyParent, "", "")
	for name, c := range map[string]struct {
		cutAway, left []string
		windows       [2]int
		back          []string
	}{
		"a turn before a counter restarted": {[]string{startOf("01:00", "t0"), historyCount("01:01", 1000, 1000)},
			[]string{startOf("01:02", "t1"), historyCount("01:03", 500, 500), startOf("01:04", "t2"), historyCount("01:05", 700, 200)}, [2]int{}, backFile("t3", historyCount("02:01", 800, 100))},
		"cut to one more window": {[]string{startOf("01:00", "t0"), historyCount("01:01", 1000, 1000)},
			[]string{startOf("01:02", "t1"), historyCount("01:03", 500, 500), startOf("01:04", "t2"), historyCount("01:05", 700, 200)}, [2]int{2, 3}, backFile("t3", historyCount("02:01", 800, 100))},
		"the next request makes up for it": {[]string{startOf("01:00", "t0"), historyCount("01:01", 1000, 1000)},
			[]string{startOf("01:02", "t1"), historyCount("01:03", 1200, 200)}, [2]int{}, backFile("t2", historyCount("02:01", 1300, 100))},
		"it did not tell its last request": {[]string{startOf("01:00", "t0"), historyCount("01:01", 1000, 0)},
			[]string{startOf("01:02", "t1"), historyCount("01:03", 1200, 200)}, [2]int{}, backFile("t2", historyCount("02:01", 1300, 100))},
		"another turn has the same": {[]string{startOf("01:00", "t0"), historyCount("01:01", 1000, 1000)},
			[]string{startOf("01:02", "t1"), historyCount("01:03", 600, 600), startOf("01:04", "t2"), historyCount("01:05", 1000, 1000)}, [2]int{}, backFile("t3", historyCount("02:01", 1100, 100))},
		"in the middle of a turn": {[]string{startOf("01:00", "t0"), historyCount("01:01", 1000, 1000)},
			[]string{startOf("01:02", "t0"), historyCount("01:03", 1200, 200)}, [2]int{}, backFile("t2", historyCount("02:01", 1300, 100))},
	} {
		for _, noted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, noted %v", name, noted), func(t *testing.T) {
				l := newHistoryLedger(t, 1)
				open := func(window int) []string {
					if window == 0 {
						return []string{head}
					}
					return []string{head, windowAt(window)}
				}
				l.write(t, 0, "01", historyParent, slices.Concat(open(c.windows[0]), c.cutAway, c.left)...)
				l.write(t, 0, "02", historyBack, c.back...)
				if _, err := (&Scanner{Store: l.st}).Scan(context.Background(), l.homes, false); err != nil {
					t.Fatal(err)
				}
				want, before := accountingSum(t, l.st), l.told(t)
				l.write(t, 0, "01", historyParent, append(open(c.windows[1]), c.left...)...)
				l.check(t, "cut", false, want)
				if !noted {
					execLedger(t, l.st, `UPDATE file_cursors SET rewrite_json=json_remove(rewrite_json,'$.window','$.reanchored')`)
				}
				l.upgrade(t, "")
				for range 2 {
					l.check(t, "after an upgrade", false, want)
					if after := l.told(t); !slices.Equal(before, after) {
						t.Errorf("the ledger had %+v, now %+v", before, after)
					}
				}
				if n := countRows(t, l.st, "history_backfills"); n != 2 {
					t.Errorf("%d files are done with, want 2", n)
				}
			})
		}
	}
	t.Run("a fork counted by records", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		fork := historyMeta("2026-11-20T01:00:00Z", historyChild, historyParent, historyParent)
		left := []string{startOf("01:02", "t1"), recordOf(historyChild, "t1", "r1", "01:03", 2300, 2300), historyCount("01:03", 2300, 2300)}
		l.write(t, 0, "01", historyChild, slices.Concat([]string{fork, startOf("01:00", "t0"), historyCount("01:01", 1000, 1000)}, left)...)
		l.check(t, "read", false, 3300)
		l.write(t, 0, "01", historyChild, append([]string{fork}, left...)...)
		l.check(t, "cut", false, 3300)
		l.upgrade(t, "")
		l.check(t, "after an upgrade", false, 3300)
	})
}

// The first request of a new turn in a file that goes on tells by itself that
// the counter restarted, unless it is one that was counted already.
func TestCounterRestartsWithAFileThatGoesOn(t *testing.T) {
	first := []string{startOf("01:00", "t0"), historyCount("01:01", 600, 600), historyCount("01:02", 1000, 400)}
	for name, c := range map[string]struct {
		next []string
		want int64
	}{
		"at the same total":         {[]string{historyCount("02:01", 1000, 1000), historyCount("02:02", 1200, 200)}, 2200},
		"above it":                  {[]string{historyCount("02:01", 1500, 1500), historyCount("02:02", 1700, 200)}, 2700},
		"below it":                  {[]string{historyCount("02:01", 300, 300), historyCount("02:02", 500, 200)}, 1500},
		"repeats the first request": {[]string{historyCount("02:01", 600, 600), historyCount("02:02", 700, 100)}, 1100},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, firstFile(first...)...)
			l.write(t, 0, "02", historyBack, backFile("t1", c.next...)...)
			l.check(t, "read", false, c.want)
			l.checkRebuilt(t, c.want)
			if name == "repeats the first request" {
				return
			}
			l = newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, append(firstFile(first...), append([]string{startOf("02:00", "t1")}, c.next...)...)...)
			l.check(t, "in one file", false, c.want)
		})
	}
}

// Whichever file asks for it, a fork is counted again after the conversation it
// was forked from.
func TestForkOfAnUpgradeWaitsForItsParent(t *testing.T) {
	const parent, fork = historyChild, historyParent // the fork's ID sorts first
	l := newHistoryLedger(t, 1)
	l.write(t, 0, "01", parent, historyMeta("2026-11-20T01:00:00Z", parent, "", ""), startOf("01:00", "t1"), historyCount("01:01", 1000, 1000))
	l.write(t, 0, "02", parent+"_"+historySecond, historyMeta("2026-11-20T02:00:00Z", parent, "", parent), startOf("02:00", "t2"), historyCount("02:01", 1150, 150))
	l.write(t, 0, "03", fork, historyMeta("2026-11-20T03:00:00Z", fork, parent, parent), startOf("03:00", "t3"), historyCount("03:01", 1150, 150), historyCount("03:02", 1250, 100))
	l.write(t, 0, "04", fork+"_"+historySecond, historyMeta("2026-11-20T04:00:00Z", fork, "", fork), startOf("04:00", "t4"), historyCount("04:01", 1300, 50))
	l.check(t, "read", false, 1300)
	l.upgrade(t, `DELETE FROM session_points`)
	l.check(t, "after an upgrade", false, 1300)
	l.checkRebuilt(t, 1300)
}

// What a fork repeats of the conversation it was forked from is taken back once
// that is read so far, and what forks of the fork repeat with it.
func TestForkReadBeforeWhatItRepeats(t *testing.T) {
	const third = "01a0b400-0000-7000-8000-000000000005"
	parent := firstFile(startOf("01:00", "t1"), historyCount("01:01", 500, 500))
	grown := append(slices.Clone(parent), startOf("01:02", "tp"), historyCount("01:03", 1000, 500))
	fork := func(id, of, at, turn string, counts ...string) []string {
		return append([]string{historyMeta("2026-11-20T"+at+":00Z", id, of, of), startOf(at, turn)}, counts...)
	}
	child := fork(historyChild, historyParent, "02:00", "t2", historyCount("02:01", 1000, 500), historyCount("02:02", 1050, 50))
	for name, c := range map[string]struct {
		before []string // of the parent
		third  []string
		want   int64
	}{
		"the parent turns up":                     {nil, nil, 1050},
		"the parent grows":                        {parent, nil, 1050},
		"with a fork of its own":                  {nil, fork(third, historyChild, "03:00", "t3", historyCount("03:01", 1050, 50), historyCount("03:02", 1120, 70)), 1120},
		"with a fork that repeats the parent too": {parent, fork(third, historyChild, "03:00", "t3", historyCount("03:01", 1000, 500), historyCount("03:02", 1070, 70)), 1120},
	} {
		t.Run(name, func(t *testing.T) {
			l, scanner := newHistoryLedger(t, 1), &Scanner{}
			scanner.Store = l.st
			if c.before != nil {
				l.write(t, 0, "01", historyParent, c.before...)
			}
			l.write(t, 0, "02", historyChild, child...)
			if c.third != nil {
				l.write(t, 0, "03", third, c.third...)
			}
			if _, err := scanner.Scan(context.Background(), l.homes, false); err != nil {
				t.Fatal(err)
			}
			l.write(t, 0, "01", historyParent, grown...)
			if _, err := scanner.Scan(context.Background(), l.homes, false); err != nil {
				t.Fatal(err)
			}
			if got := accountingSum(t, l.st); got != c.want {
				t.Errorf("counted %d, want %d", got, c.want)
			}
			l.idle(t, scanner)
			l.checkRebuilt(t, c.want)
		})
	}
	t.Run("a fork of a fork that made no request", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "01", historyParent, grown...)
		l.write(t, 0, "02", historyChild, fork(historyChild, historyParent, "02:00", "t2")...)
		l.write(t, 0, "03", third, fork(third, historyChild, "03:00", "t3", historyCount("03:01", 1000, 500), historyCount("03:02", 1070, 70))...)
		l.check(t, "read", false, 1070)
	})
}

// A fork is not counted again while its parent cannot tell what it repeats.
func TestForkWaitsForAParentThatCannotBeRead(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused %v", refused), func(t *testing.T) {
			l, scanner := newHistoryLedger(t, 1), &Scanner{}
			scanner.Store = l.st
			parent := firstFile(startOf("01:00", "t1"), historyCount("01:01", 300, 300))
			path := l.write(t, 0, "01", historyParent, parent...)
			l.write(t, 0, "02", historyChild, historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, historyParent), startOf("02:00", "t2"), historyCount("02:01", 300, 300), historyCount("02:02", 350, 50))
			l.check(t, "read", false, 350)
			forgetSessionPoints(t, l.st)
			l.upgrade(t, "")
			if refused {
				l.write(t, 0, "01", historyParent, firstFile()...)
			} else if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := scanner.Scan(context.Background(), l.homes, false); (err != nil) != refused {
					t.Fatal(err)
				}
				if got := accountingSum(t, l.st); got != 350 {
					t.Errorf("counted %d, want 350", got)
				}
			}
			if refused {
				return
			}
			l.write(t, 0, "01", historyParent, parent...)
			l.check(t, "with the parent back", false, 350)
			if n := countRows(t, l.st, "history_backfills"); n != 2 {
				t.Errorf("%d files are done with, want 2", n)
			}
		})
	}
}

// What an earlier file grows by is told to come before a later one also when
// their times do not compare, when a turn repeats the total of the one before
// and when it has only request records.
func TestEarlierFileGrowsByWhatALaterOneHas(t *testing.T) {
	started := func(at, turn string) string {
		when, err := parseTimestamp("2026-11-20T" + at + ":00Z")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Replace(startOf(at, turn), `"turn_id"`, fmt.Sprintf(`"started_at":%d,"turn_id"`, when.Unix()), 1)
	}
	// One time on every record, later than when it was written.
	flat := func(lines ...string) (out []string) {
		for _, line := range lines {
			at := strings.Index(line, `"timestamp":"`) + len(`"timestamp":"`)
			out = append(out, line[:at]+"2026-11-20T09:00:00Z"+line[at+len("2026-11-20T09:00:00Z"):])
		}
		return out
	}
	restarts := backFile("t2", historyCount("02:01", 250, 250), historyCount("02:02", 300, 50))
	meta := func(at string) string { return historyMeta("2026-11-20T"+at+":00Z", historyParent, "", "") }
	record := recordOf(historyParent, "t2", "r1", "01:05", 250, 250)
	for name, c := range map[string]struct {
		hour              string
		first, tail, back []string
		want              int64
	}{
		"one time on every record": {"01", flat(timedMeta("2026-11-20T01:00:00Z", ""), started("01:00", "t1"), historyCount("01:01", 1000, 1000)),
			flat(started("01:05", "t2"), historyCount("01:05", 250, 250)), restarts, 1300},
		"by a clock that is ahead": {"04", []string{meta("04:00"), startOf("04:00", "t1"), historyCount("04:01", 1000, 1000)}, []string{startOf("04:04", "t2"), historyCount("04:05", 250, 250)}, restarts, 1300},
		"at the same time":         {"02", []string{meta("02:00"), startOf("02:00", "t1"), historyCount("02:00", 1000, 1000)}, []string{startOf("02:00", "t2"), historyCount("02:00", 250, 250)}, restarts, 1300},
		"by a turn at the same total": {"01", firstFile(startOf("01:00", "t0"), historyCount("01:01", 600, 600), historyCount("01:02", 1000, 400)),
			[]string{startOf("01:04", "t1"), historyCount("01:05", 1000, 1000)}, backFile("t1", historyCount("02:01", 1050, 50)), 2050},
		"by a record alone": {"01", firstFile(startOf("01:00", "t1"), historyCount("01:01", 1000, 1000)),
			[]string{startOf("01:04", "t2"), record}, backFile("t2", historyCount("02:01", 1250, 250), historyCount("02:02", 1300, 50)), 1300},
		"by a record the later file does not repeat": {"01", firstFile(startOf("01:00", "t1"), historyCount("01:01", 1000, 1000)),
			[]string{startOf("01:04", "t2"), record}, backFile("t2", historyCount("02:02", 1300, 50)), 1300},
		"by all the later file has": {"01", firstFile(startOf("01:00", "t1"), historyCount("01:01", 1000, 1000)),
			[]string{startOf("01:04", "t2"), record, recordOf(historyParent, "t2", "r2", "01:06", 50, 300)}, backFile("t2", historyCount("02:01", 1250, 250), historyCount("02:02", 1300, 50)), 1300},
	} {
		t.Run(name, func(t *testing.T) {
			l, scanner := newHistoryLedger(t, 1), &Scanner{}
			scanner.Store = l.st
			l.write(t, 0, c.hour, historyParent, c.first...)
			l.write(t, 0, "02", historyBack, c.back...)
			if _, err := scanner.Scan(context.Background(), l.homes, false); err != nil {
				t.Fatal(err)
			}
			l.write(t, 0, c.hour, historyParent, append(slices.Clone(c.first), c.tail...)...)
			if _, err := scanner.Scan(context.Background(), l.homes, false); err != nil {
				t.Fatal(err)
			}
			if got := accountingSum(t, l.st); got != c.want {
				t.Errorf("grown: counted %d, want %d", got, c.want)
			}
			l.idle(t, scanner)
			l.checkRebuilt(t, c.want)
		})
	}
}

// The modes of a conversation that stays as it was counted are still brought to
// the current rules, once, also in a fork whose own records begin elsewhere now.
func TestModesOfAConversationThatStaysCountedAreRead(t *testing.T) {
	l := newHistoryLedger(t, 1)
	settings := `{"timestamp":"2026-11-20T01:00:03Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"` + historyParent + `","thread_settings":{"service_tier":"priority"}}}`
	path := l.write(t, 0, "01", historyParent, historyMeta("2026-11-20T01:00:00Z", historyParent, historyChild, ""), historyMeta("2026-11-20T00:00:00Z", historyChild, "", ""),
		historyCount("00:01", 800, 800), startOf("01:00", historyTurn), settings, historyCount("01:01", 1000, 200))
	l.check(t, "read", false, 200)
	want := l.told(t)
	execLedger(t, l.st, `UPDATE file_cursors SET replay_offset=1`)
	execLedger(t, l.st, `UPDATE usage_events SET service_mode='unknown',mode_source=''`)
	execLedger(t, l.st, `INSERT INTO response_records(session_id,turn_id,response_id,usage_json,cumulative_json) VALUES('`+historyParent+`','t','gone','{}','{}')`)
	execLedger(t, l.st, `DELETE FROM mode_file_backfills`)
	l.upgrade(t, "")
	l.check(t, "after an upgrade", false, 200)
	if got := l.told(t); !slices.Equal(got, want) {
		t.Errorf("the ledger has %+v, want %+v", got, want)
	}
	for _, table := range []string{"mode_file_backfills", "history_backfills"} {
		if n := countRows(t, l.st, table+` WHERE path='`+path+`'`); n != 1 {
			t.Errorf("%s: %d marks", table, n)
		}
	}
}

// The turns a rewrite adds do not tell when a file was written, nor does one
// without any time: its name does.
func TestWhenAFileWasWritten(t *testing.T) {
	dir := t.TempDir()
	turn := func(id, at string) string {
		when, err := parseTimestamp(at)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"type":"event_msg","payload":{"type":"task_started","turn_id":%q,"started_at":%d}}`, id, when.Unix())
	}
	const name = "rollout-2026-11-20T03-00-00-" + historyParent + ".jsonl"
	named := namedTime(filepath.Join(dir, name)).UTC().Format("2006-01-02T15:04:05Z")
	untimed := `{"type":"session_meta","payload":{"id":"` + historyParent + `"}}`
	for label, c := range map[string]struct {
		lines []string
		want  string
	}{
		"after a rewrite's own turn": {[]string{historyMeta("2026-11-20T09:00:00Z", historyParent, "", ""), turn("rollout-1", "2026-11-20T10:00:00Z"), turn("t1", "2026-11-20T01:00:01Z")}, "2026-11-20T01:00:01Z"},
		"by its first turn alone":    {[]string{untimed, turn("t1", "2026-11-20T01:00:01Z")}, "2026-11-20T01:00:01Z"},
		"by its name":                {[]string{untimed}, named},
	} {
		path := writeRollout(t, dir, rolloutFile{name, c.lines}, len(c.lines))
		w, err := readWriting(context.Background(), path)
		if got := w.at.UTC().Format("2006-01-02T15:04:05Z"); err != nil || got != c.want {
			t.Errorf("%s: %s, %v; want %s", label, got, err, c.want)
		}
	}
}

// An event without the path it was counted from keeps no conversation from
// being counted again; one from a file that is not of it any more does.
func TestEventsThatDoNotTellTheirFile(t *testing.T) {
	write := func(l *historyLedger) {
		l.write(t, 0, "01", historyParent, firstFile(startOf("01:00", "t1"), historyCount("01:01", 200, 200))...)
		l.write(t, 0, "02", historyBack, backFile("t2", historyCount("02:01", 240, 40))...)
	}
	t.Run("without a path", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		write(l)
		l.check(t, "read", false, 240)
		l.upgrade(t, `UPDATE usage_events SET origin_path='',total_tokens=total_tokens+7`)
		l.check(t, "after an upgrade", false, 240)
		if n := countRows(t, l.st, "history_backfills"); n != 2 {
			t.Errorf("%d files are done with, want 2", n)
		}
	})
	t.Run("from another home's file of that name", func(t *testing.T) {
		l := newHistoryLedger(t, 2)
		write(l)
		other := l.write(t, 1, "01", historyParent, firstFile(startOf("01:00", "other"), historyCount("01:01", 600, 600))...)
		if _, err := (&Scanner{Store: l.st}).Scan(context.Background(), l.homes, false); err != nil {
			t.Fatal(err)
		}
		want := accountingSum(t, l.st)
		if err := os.Remove(other); err != nil {
			t.Fatal(err)
		}
		execLedger(t, l.st, `DELETE FROM file_cursors WHERE path='`+other+`'`)
		l.upgrade(t, "")
		l.check(t, "after an upgrade", false, want)
	})
}

// The points of a conversation are read again when any of its missing files is
// back, not only the last one.
func TestOneOfTwoMissingFilesComesBack(t *testing.T) {
	const third = historyParent + "_" + historyChild
	l := newHistoryLedger(t, 1)
	paths := []string{
		l.write(t, 0, "01", historyParent, firstFile(startOf("01:00", "t1"), historyCount("01:01", 1000, 1000), historyCount("01:02", 1200, 200))...),
		l.write(t, 0, "02", historyBack, backFile("t2", historyCount("02:01", 1300, 100))...),
	}
	l.check(t, "read", false, 1300)
	forgetSessionPoints(t, l.st)
	scanner := &Scanner{Store: l.st}
	away := t.TempDir()
	for _, path := range paths {
		if err := os.Rename(path, filepath.Join(away, filepath.Base(path))); err != nil {
			t.Fatal(err)
		}
	}
	next := append([]string{historyMeta("2026-11-20T03:00:00Z", historyParent, "", historyParent), startOf("03:00", "t3")}, historyCount("03:01", 1010, 10))
	l.write(t, 0, "03", third, next...)
	if _, err := scanner.Scan(context.Background(), l.homes, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(away, filepath.Base(paths[0])), paths[0]); err != nil {
		t.Fatal(err)
	}
	l.write(t, 0, "03", third, append(next, historyCount("03:02", 1200, 200))...)
	if _, err := scanner.Scan(context.Background(), l.homes, false); err != nil {
		t.Fatal(err)
	}
	total, last := state(1200), state(200)
	usage := func(v vec) model.TokenUsage {
		return model.TokenUsage{Input: v.in, CachedInput: v.cached, Output: v.out, ReasoningOutput: v.reasoning, Total: v.total}
	}
	if known, err := l.st.SessionSnapshotKnown(context.Background(), historyParent, usage(state(1000)), usage(state(1000))); err != nil || !known {
		t.Errorf("the file that is back was not read for its points: %v, %v", known, err)
	}
	if n := countRows(t, l.st, fmt.Sprintf(`usage_events WHERE turn_id='t3' AND total_tokens=%d`, last.total)); n != 0 {
		t.Errorf("a request that ended at %d was counted twice", total.total)
	}
}

// The files of a conversation that are put off are read in the order they were
// written, and what a recount finds is what the scan reports.
func TestScanReportsWhatACountingAgainFound(t *testing.T) {
	l := newHistoryLedger(t, 1)
	l.write(t, 0, "02", historyBack, backFile("t2", historyCount("02:01", 1000, 1000))...)
	l.check(t, "the later file", false, 1000)
	l.write(t, 0, "01", historyParent, firstFile(startOf("01:00", "t1"), historyCount("01:01", 1000, 1000), historyCount("01:02", 1150, 150))...)
	result, err := (&Scanner{Store: l.st}).Scan(context.Background(), l.homes, false)
	if err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, l.st, "warnings"); result.EventsInserted != 1 || result.Warnings != int64(n) {
		t.Errorf("reported %+v; one event more and %d warnings", result, n)
	}
	order := rolloutOrder{}
	pass := &scanPass{order: order}
	for i, at := range []string{"2026-11-20T03:00:00Z", "2026-11-20T02:00:00Z"} {
		name := fmt.Sprintf("rollout-2026-11-20T0%d-00-00-%s.jsonl", i+1, historyParent)
		path := writeRollout(t, t.TempDir(), rolloutFile{name, []string{timedMeta(at, "")}}, 1)
		pass.putOff = append(pass.putOff, putOffRollout{foundRollout{path: path}, putOffError{historyParent, historyParent}})
	}
	later := pass.putOff[0].path
	pass.sortPutOff(context.Background())
	if !fspath.Same(pass.putOff[1].path, later) {
		t.Error("the file written later is read first")
	}
}

// Events of a ledger brought from another system are found by the file's name.
func TestEventsFromAnotherSystemsPathAreAdopted(t *testing.T) {
	l := newHistoryLedger(t, 1)
	path := l.write(t, 0, "01", historyParent, firstFile(startOf("01:00", "t1"), historyCount("01:01", 200, 200))...)
	l.check(t, "read", false, 200)
	for _, before := range []string{"/home/me/.codex/sessions/", `C:\Users\me\.codex\sessions\`} {
		execLedger(t, l.st, `UPDATE usage_events SET origin_path='`+before+filepath.Base(path)+`'`)
		if err := l.st.AdoptEvents(context.Background(), historyParent, path); err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, l.st, `usage_events WHERE origin_path='`+path+`'`); n != 1 {
			t.Errorf("events from %s were not found", before)
		}
	}
}
