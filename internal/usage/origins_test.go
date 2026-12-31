package usage

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"

	"tokenusage/internal/store"
)

// Turns of the threads that sort after them, by which a copied history ends.
const (
	copiedTurn = "01a0b100-0000-7000-8000-0000000000aa"
	copiedNext = "01a0b100-0000-7000-8000-0000000000ab"
)

// copiedMeta heads the file of a fork that copies records of its parent, without
// what the counter goes on from: only when it was forked.
func copiedMeta(id, parent, at string) string {
	return fmt.Sprintf(`{"timestamp":"2026-11-20T%[1]s:00Z","type":"session_meta","payload":{"id":%[2]q,"timestamp":"2026-11-20T%[1]s:00Z","cwd":"/p","originator":"codex","forked_from_id":%[3]q,"history_mode":"paginated","subagent_history_start_ordinal":9}}`, at, id, parent)
}

func contextOf(at, turn string) string {
	return fmt.Sprintf(`{"timestamp":"2026-11-20T%s:00Z","type":"turn_context","payload":{"turn_id":%q,"cwd":"/p","model":"m"}}`, at, turn)
}

// reopen starts again on the ledger as an earlier version left it.
func (l *historyLedger) reopen(t *testing.T) *historyLedger {
	t.Helper()
	execLedger(t, l.st, `UPDATE meta SET value='5' WHERE key='history_backfill_version'`)
	return &historyLedger{homes: l.homes, st: openLedger(t, dbPath(t, l.st))}
}

var twoRequests = firstFile(startOf("01:00", "t1"), counted("01:01", 500, 500), counted("01:05", 1000, 500))

// A fork that does not say what its counter goes on from does so from where its
// parent's was when it was forked, whenever the parent is read.
func TestForkThatDoesNotSayWhatItGoesOnFrom(t *testing.T) {
	fork := []string{copiedMeta(historyChild, historyParent, "02:00"), startOf("02:00", copiedTurn), counted("02:01", 1200, 200)}
	t.Run("its parent first", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "01", historyParent, twoRequests...)
		l.write(t, 0, "02", historyChild, fork...)
		l.checkCounted(t, 1200, false)
	})
	t.Run("itself first", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "00", historyChild, fork...)
		l.write(t, 0, "01", historyParent, twoRequests...)
		l.checkCounted(t, 1200, false)
	})
	t.Run("its parent later", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "02", historyChild, fork...)
		l.check(t, "alone", false, 1200*unit)
		parent := l.write(t, 0, "01", historyParent, twoRequests...)
		l.checkCounted(t, 1200, false)
		if own := sessionTotal(t, l.st, historyChild); own != 200*unit {
			t.Errorf("the fork has %d", own)
		}
		l.idle(t, &Scanner{Store: l.st})
		if err := os.Remove(parent); err != nil {
			t.Fatal(err)
		}
		l.reopen(t).check(t, "without the parent's file", false, 1200*unit)
	})
	t.Run("as an earlier version counted it", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "01", historyParent, twoRequests...)
		l.write(t, 0, "02", historyChild, fork...)
		l.check(t, "read", false, 1200*unit)
		want := l.told(t)
		execLedger(t, l.st, fmt.Sprintf(`UPDATE usage_events SET total_tokens=%d WHERE session_id='%s'`, 1200*unit, historyChild))
		execLedger(t, l.st, `UPDATE file_cursors SET rewrite_json=json_remove(rewrite_json,'$.opens')`)
		l = l.reopen(t)
		l.check(t, "after an upgrade", false, 1200*unit)
		if got := l.told(t); !slices.Equal(got, want) {
			t.Errorf("the ledger has %+v, want %+v", got, want)
		}
		l.idle(t, &Scanner{Store: l.st})
	})
}

// The parent's counter at the fork is what it was told before that second, also
// when the parent went on, was forked itself, or used as much twice.
func TestForkOpensWhereItsParentWas(t *testing.T) {
	alone := func(at string, lines ...string) []string {
		return append([]string{copiedMeta(historyChild, historyParent, at), startOf("02:00", copiedTurn)}, lines...)
	}
	for name, c := range map[string]struct {
		parent, fork, third []string
		want                int64
	}{
		"compacted, lower than its parent":  {twoRequests, alone("01:03", counted("02:01", 850, 50), counted("02:02", 900, 50)), nil, 1400},
		"a parent that went on":             {twoRequests, alone("01:03", counted("02:01", 1850, 50)), nil, 2350},
		"forked in the second of a request": {twoRequests, alone("01:05", counted("02:01", 700, 200)), nil, 1200},
		"requests alike": {firstFile(startOf("01:00", "t1"), counted("01:01", 200, 200), counted("01:02", 400, 200), counted("01:05", 650, 250)),
			alone("01:03", counted("02:01", 650, 50), counted("02:02", 700, 50)), nil, 950},
		"a fork of the fork": {twoRequests, alone("02:00", counted("02:01", 1200, 200), counted("02:05", 1300, 100)),
			[]string{copiedMeta(historyThird, historyChild, "02:03"), startOf("03:00", "01a0b400-0000-7000-8000-0000000000aa"), counted("03:01", 1270, 70)}, 1370},
	} {
		for _, parent := range []string{"read before", "read later", "gone"} {
			t.Run(name+", its parent "+parent, func(t *testing.T) {
				l := newHistoryLedger(t, 1)
				if parent != "read later" {
					path := l.write(t, 0, "01", historyParent, c.parent...)
					if parent == "gone" {
						l.scan(t, &Scanner{Store: l.st})
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
					}
				}
				l.write(t, 0, "02", historyChild, c.fork...)
				if c.third != nil {
					l.write(t, 0, "03", historyThird, c.third...)
				}
				if parent == "read later" {
					l.scan(t, &Scanner{Store: l.st})
					l.write(t, 0, "01", historyParent, c.parent...)
				}
				l.check(t, "read", false, c.want*unit)
				l.check(t, "read again", false, c.want*unit)
				if parent != "gone" {
					l.checkRebuilt(t, c.want*unit)
				}
			})
		}
	}
}

// A copied history can end within a turn, of which only the context follows, and
// tell its counter in the record it was compacted with.
func TestCopiedHistoryThatEndsWithinATurn(t *testing.T) {
	const compacted = `{"timestamp":"2026-11-20T02:00:00Z","type":"compacted","payload":{"message":"","window_number":1}}`
	l := newHistoryLedger(t, 1)
	l.write(t, 0, "01", historyParent, twoRequests...)
	l.write(t, 0, "02", historyChild, copiedMeta(historyChild, historyParent, "02:00"), compacted, contextOf("02:00", copiedTurn),
		counted("02:01", 1050, 50), counted("02:02", 1100, 50), startOf("02:03", copiedNext), counted("02:04", 1150, 50))
	l.checkCounted(t, 1150, false)
}

// A fork's later file can go on from a request of the parent that is read only
// after both.
func TestForksLaterFileOpensOnAParentReadLate(t *testing.T) {
	fork := func(at, turn string, lines ...string) []string {
		return append([]string{historyMeta("2026-11-20T"+at+":00Z", historyChild, "", historyChild), startOf(at, turn)}, lines...)
	}
	for name, c := range map[string]struct {
		second, third []string
		want          int64
	}{
		"below what the fork counted": {fork("03:00", "t3", counted("03:01", 520, 20)), nil, 1120},
		"above it": {forkFile("03:00", "t3", counted("03:01", 1120, 20), counted("03:02", 1150, 30)),
			fork("04:00", "t4", counted("04:01", 1300, 300)), 1450},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "02", historyChild, forkFile("02:00", "t2", counted("02:01", 1100, 100))...)
			l.write(t, 0, "03", historyChild+"_"+historySecond, c.second...)
			if c.third != nil {
				l.write(t, 0, "04", historyChild+"_"+historyThird, c.third...)
			}
			l.scan(t, &Scanner{Store: l.st})
			l.write(t, 0, "01", historyParent, twoRequests...)
			l.check(t, "with the parent", false, c.want*unit)
			l.check(t, "read again", false, c.want*unit)
			l.idle(t, &Scanner{Store: l.st})
		})
	}
}

// A turn's records tell which request its token count is of, and so where the
// counter began, however the numbers look.
func TestRecordsTellWhereATurnBegan(t *testing.T) {
	record := func(id, at string, usage, total int64) string {
		return requested(historyParent, "t1", id, at, usage, total)
	}
	for name, c := range map[string]struct {
		lines []string
		want  int64
	}{
		"anew, up to the same total": {[]string{counted("01:01", 400, 400), counted("01:02", 1000, 600), startOf("01:03", "t1"),
			record("r1", "01:04", 700, 700), counted("01:05", 1000, 300)}, 2000},
		"anew, not at a state it passed": {[]string{counted("01:01", 400, 400), startOf("01:03", "t1"),
			record("r1", "01:04", 500, 500), counted("01:05", 900, 400)}, 1300},
		"where it was, told late": {[]string{counted("01:01", 850, 850), counted("01:02", 1000, 150), startOf("01:03", "t1"), record("r1", "01:04", 100, 100),
			record("r2", "01:05", 150, 250), counted("01:05", 1100, 100), counted("01:06", 1250, 150), counted("01:07", 1300, 50)}, 1300},
		"where it was, told late, with as much used before": {[]string{counted("01:01", 100, 100), startOf("01:03", "t1"), record("r1", "01:04", 100, 100),
			record("r2", "01:05", 200, 300), counted("01:05", 200, 100), counted("01:06", 400, 200), counted("01:07", 450, 50)}, 450},
		"where it was, with a second request like the first": {[]string{counted("01:01", 1000, 1000), startOf("01:02", "t1"), record("r1", "01:03", 200, 200),
			counted("01:03", 1200, 200), counted("01:04", 1400, 200), counted("01:05", 1450, 50)}, 1450},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, firstFile(append([]string{startOf("01:00", "t0")}, c.lines...)...)...)
			l.checkCounted(t, c.want, false)
		})
	}
	t.Run("on a parent, told by the last of two", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "01", historyParent, twoRequests...)
		l.write(t, 0, "02", historyChild, forkFile("02:00", "t2", requested(historyChild, "t2", "r1", "02:01", 150, 150),
			requested(historyChild, "t2", "r2", "02:02", 50, 200), counted("02:03", 1400, 200))...)
		l.check(t, "read", false, 1400*unit)
		l.check(t, "read again", false, 1400*unit)
	})
}

// A conversation whose counter restarted keeps on counting from there in files
// that follow, whether or not they name what they go on from.
func TestFilesAfterACounterThatRestarted(t *testing.T) {
	restarted := firstFile(startOf("01:00", "t0"), counted("01:01", 1000, 1000), startOf("01:02", "t1"), counted("01:03", 500, 500), counted("01:04", 700, 200))
	own := func(at, base string, lines ...string) []string {
		return append([]string{historyMeta("2026-11-20T"+at+":00Z", historyParent, "", base)}, lines...)
	}
	record := func(id, at string, usage, total int64) string {
		return requested(historyParent, "t2", id, at, usage, total)
	}
	for name, c := range map[string]struct {
		second, third []string
		want          int64
	}{
		"taken back in the same turn": {own("02:00", "", startOf("02:00", "t1"), counted("02:01", 550, 50)), nil, 1750},
		"taken back to what it repeats": {own("02:00", "", counted("02:00", 500, 500), startOf("02:00", "t2"), counted("02:01", 550, 50)),
			nil, 1750},
		"gone on, with a request missing": {own("02:00", historyParent, startOf("02:00", "t2"), counted("02:01", 750, 50), startOf("02:02", "t3"), counted("02:03", 900, 80)),
			own("03:00", historyParent, startOf("03:00", "t4"), counted("03:01", 1000, 60)), 2000},
		"gone on after one request": {own("02:00", historyParent, startOf("02:00", "t2"), counted("02:01", 750, 50)),
			own("03:00", historyParent, startOf("03:00", "t4"), counted("03:01", 900, 60)), 1900},
		"gone on with records": {own("02:00", historyParent, startOf("02:00", "t2"), record("r1", "02:01", 50, 50), record("r2", "02:02", 30, 80), counted("02:02", 780, 30),
			startOf("02:03", "t3"), counted("02:04", 900, 80)), own("03:00", historyParent, startOf("03:00", "t4"), counted("03:01", 1000, 60)), 2000},
		"gone on without naming it": {own("02:00", historyParent, counted("02:01", 750, 50), startOf("02:02", "t3"), counted("02:03", 900, 80)),
			own("03:00", "", startOf("03:00", "t4"), counted("03:01", 1000, 100)), 2000},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, restarted...)
			l.write(t, 0, "02", historyBack, c.second...)
			if c.third != nil {
				l.write(t, 0, "03", historyParent+"_"+historyThird, c.third...)
			}
			l.check(t, "read", false, c.want*unit)
			l.check(t, "read again", false, c.want*unit)
			l.check(t, "rebuilt", true, c.want*unit)
		})
	}
}

// A fork's first file is read before one that goes on from it, whatever time
// each was written.
func TestForksFirstFileIsReadFirst(t *testing.T) {
	for _, named := range []string{historyParent, ""} {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "01", historyParent, parentFile...)
		l.write(t, 0, "02", historyChild, historyMeta("2026-11-20T06:00:00Z", historyChild, historyParent, historyParent),
			startOf("02:00", "t2"), counted("02:01", 600, 100), counted("02:02", 700, 100))
		l.write(t, 0, "03", historyChild+"_"+historySecond, historyMeta("2026-11-20T05:00:00Z", historyChild, named, historyChild),
			startOf("05:00", "t3"), counted("05:01", 900, 50))
		l.check(t, "read", false, 900*unit)
		l.check(t, "read again", false, 900*unit)
	}
}

// What a file tells of a request does not depend on where reading it begins.
func TestEvidenceOfARequestAfterACopiedHistory(t *testing.T) {
	line := func(at, total, last string) string { return tokenLine("2026-11-20T"+at+":00Z", total, last) }
	before := usage(1000, 600, 0, 50, 0, 1050)
	l, ctx := newHistoryLedger(t, 1), context.Background()
	path := l.write(t, 0, "02", historyChild, copiedMeta(historyChild, historyParent, "02:00"), line("01:01", before, before),
		historyMeta("2026-11-20T01:00:00Z", historyParent, "", ""), startOf("02:00", "turn-x"),
		// Without the categories, which stay what they were.
		line("02:01", `{"input_tokens":1100,"output_tokens":60,"total_tokens":1160}`, `{"input_tokens":100,"output_tokens":10,"total_tokens":110}`))
	l.scan(t, &Scanner{Store: l.st})
	cursor, _, err := l.st.GetCursor(ctx, path)
	if err != nil || cursor.ReplayOffset == 0 {
		t.Fatalf("the file's own records begin at %d, %v", cursor.ReplayOffset, err)
	}
	had, err := l.st.SessionEvidence(ctx, historyChild)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	if err := eachEvidence(ctx, path, historyChild, cursor.ReplayOffset, 0, func(_ []string, told toldRequest) error {
		for _, id := range told.events {
			_, ok := had[store.EventEvidence(id)]
			found = found || ok
		}
		return nil
	}); err != nil || !found {
		t.Errorf("what was counted is found %v, %v; the ledger has %v", found, err, had)
	}
}

// What a cut-off window used is counted once, whatever else tells part of it:
// the turn's request records, or an earlier file that turns up later.
func TestCutOffWindowThatIsToldInPart(t *testing.T) {
	compacted := func(at, turn, id string, window int, used, thread int64) string {
		return fmt.Sprintf(`{"timestamp":"2026-11-20T%s:00Z","type":"compacted","payload":{"message":"","window_number":%d,"latest_token_usage_record":{"thread_id":%q,"turn_id":%q,"response_id":%q,"usage":%s,"turn_token_usage":%[6]s,"thread_token_usage":%s}}}`,
			at, window, historyParent, turn, id, state(used*unit).json(), state(thread*unit).json())
	}
	first := state(900 * unit)
	for name, c := range map[string]struct {
		lines []string
		want  int64
	}{
		"its counter told at once":     {[]string{tokenLine("2026-11-20T02:00:00Z", first.json(), usage(0, 0, 0, 0, 0, 9000))}, 1000},
		"its counter told by a record": {[]string{startOf("02:00", "t2"), requested(historyParent, "t2", "r1", "02:01", 40, 90), counted("02:01", 940, 40)}, 1040},
	} {
		for earlier, tells := range map[string][]string{
			"a request":                  {counted("01:01", 500, 500)},
			"a request and a compaction": {counted("01:01", 500, 500), compacted("01:02", "t0", "c1", 1, 30, 530)},
		} {
			t.Run(name+", "+earlier, func(t *testing.T) {
				l := newHistoryLedger(t, 1)
				l.write(t, 0, "02", historyBack, append([]string{historyMeta("2026-11-20T02:00:00Z", historyParent, "", ""), compacted("02:00", "t2", "c2", 5, 50, 1000)}, c.lines...)...)
				l.check(t, "alone", false, c.want*unit)
				l.write(t, 0, "01", historyParent, firstFile(append([]string{startOf("01:00", "t1")}, tells...)...)...)
				l.check(t, "with an earlier file", false, c.want*unit)
				l.check(t, "read again", false, c.want*unit)
				l.idle(t, &Scanner{Store: l.st})
			})
		}
	}
}

// A fork whose file was written anew is still counted again for what its parent
// had, but not when a request is gone from it.
func TestForkWrittenAnewIsCountedAgain(t *testing.T) {
	head, note := copiedMeta(historyChild, historyParent, "02:00"), `{"timestamp":"2026-11-20T02:00:00Z","type":"event_msg","payload":{"type":"agent_message","message":"x"}}`
	first := []string{startOf("02:00", copiedTurn), counted("02:01", 1200, 200)}
	second := []string{startOf("02:02", copiedNext), counted("02:03", 1300, 100)}
	for name, c := range map[string]struct {
		left []string
		want int64
	}{
		"whole":             {slices.Concat([]string{head, note}, first, second), 1300},
		"without a request": {slices.Concat([]string{head, note}, second), 2300},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			path := l.write(t, 0, "02", historyChild, slices.Concat([]string{head}, first, second)...)
			l.check(t, "read", false, 1300*unit)
			l.write(t, 0, "02", historyChild, c.left...)
			l.check(t, "written anew", false, 1300*unit)
			if cursor, _, err := l.st.GetCursor(context.Background(), path); err != nil || !cursor.Rewrite.Reanchored {
				t.Fatalf("the file was not found to be another one: %+v, %v", cursor.Rewrite, err)
			}
			l.write(t, 0, "01", historyParent, twoRequests...)
			l.check(t, "with the parent", false, c.want*unit)
			l.check(t, "read again", false, c.want*unit)
			l.idle(t, &Scanner{Store: l.st})
		})
	}
}

// A fork that does not show where its own records begin can open with a request
// of its parent, which is counted once, whenever the parent tells of it.
func TestForkWithoutABoundaryRepeatsItsParent(t *testing.T) {
	grown := append(slices.Clone(twoRequests), startOf("01:06", "tp"), counted("01:07", 1200, 200))
	fork := []string{historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, ""), counted("02:01", 1200, 200), counted("02:02", 1250, 50)}
	t.Run("read after it", func(t *testing.T) {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "01", historyParent, grown...)
		l.write(t, 0, "02", historyChild, fork...)
		l.checkCounted(t, 1250, false)
	})
	for _, upgraded := range []bool{false, true} {
		t.Run(fmt.Sprintf("read before it, upgraded %v", upgraded), func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, twoRequests...)
			l.write(t, 0, "02", historyChild, fork...)
			l.check(t, "read", false, 1250*unit)
			if upgraded {
				execLedger(t, l.st, `UPDATE file_cursors SET rewrite_json=json_remove(rewrite_json,'$.opens')`)
				l = l.reopen(t)
				l.check(t, "after an upgrade", false, 1250*unit)
			}
			l.write(t, 0, "01", historyParent, grown...)
			l.check(t, "once the parent has it", false, 1250*unit)
			l.idle(t, &Scanner{Store: l.st})
		})
	}
}

// What a fork without an explicit boundary used stays its own when a later
// Codex, whose turns would tell one, goes on in the file.
func TestForkThatALaterCodexGoesOnWith(t *testing.T) {
	copied := []string{counted("01:01", 500, 500), counted("01:05", 1000, 500)}
	own := []string{counted("02:05", 1200, 200), counted("02:06", 1250, 50)}
	later := []string{startOf("05:00", copiedTurn), requested(historyChild, copiedTurn, "r1", "05:01", 40, 40), counted("05:01", 1290, 40)}
	head := []string{historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, "")}
	for name, lines := range map[string][]string{
		"without its parent's meta": slices.Concat(head, own),
		"with it after the copy":    slices.Concat(head, copied, []string{historyMeta("2026-11-20T01:00:00Z", historyParent, "", "")}, own),
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, twoRequests...)
			l.write(t, 0, "02", historyChild, lines...)
			l.check(t, "read", false, 1250*unit)
			l.write(t, 0, "02", historyChild, slices.Concat(lines, later)...)
			l.checkCounted(t, 1290, false)
			l.reopen(t).check(t, "after an upgrade", false, 1290*unit)
		})
	}
}
