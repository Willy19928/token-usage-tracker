package usage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// Newer Codex copies no history into a fork, or into the new file of a
// conversation taken back to an earlier point: the file names the one it goes
// on from in history_base, and its counter goes on from that one's.

const (
	historyParent = "01a0b000-0000-7000-8000-000000000001"
	historyChild  = "01a0b100-0000-7000-8000-000000000002"
	historySecond = "01a0b200-0000-7000-8000-000000000003"
	historyTurn   = "01a0b300-0000-7000-8000-000000000004"
)

func historyMeta(at, id, forked, base string) string {
	origin := ""
	if forked != "" {
		origin = fmt.Sprintf(`,"forked_from_id":%q`, forked)
	}
	if base != "" {
		origin += fmt.Sprintf(`,"history_mode":"paginated","history_base":{"thread_id":%q,"end_byte_offset":4096,"end_ordinal_exclusive":12}`, base)
	}
	return fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"cwd":"/p","originator":"codex_vscode"%s}}`, at, id, origin)
}

func sessionTotal(t *testing.T, st *store.Store, session string) int64 {
	t.Helper()
	summary, err := st.Summary(context.Background(), model.Filter{SessionID: session})
	if err != nil {
		t.Fatal(err)
	}
	return summary.GrandTotal
}

func TestFilesThatGoOnFromAnotherCountOnlyTheirOwn(t *testing.T) {
	parent := rolloutFile{"rollout-2026-11-20T01-00-00-" + historyParent + ".jsonl", []string{
		historyMeta("2026-11-20T01:00:00Z", historyParent, "", ""),
		snapshot("2026-11-20T01:01:00Z", state(1000), state(1000)),
		snapshot("2026-11-20T01:02:00Z", state(1150), state(1150).sub(state(1000))),
	}}
	const at = "2026-11-20T02:00:00Z"
	forkName := "rollout-2026-11-20T02-00-00-" + historyChild + ".jsonl"
	// A file of a conversation taken back has a name of its own at the end.
	backName := "rollout-2026-11-20T02-00-00-" + historyParent + "_" + historySecond + ".jsonl"
	fork, back := historyMeta(at, historyChild, historyParent, historyParent), historyMeta(at, historyParent, "", historyParent)
	turn := taskStarted("2026-11-20T02:00:01Z", historyTurn)
	oldTurn := taskStarted("2026-11-20T02:00:01Z", "turn-1")
	request := func(total, before int64) string {
		return snapshot("2026-11-20T02:01:00Z", state(total), state(total).sub(state(before)))
	}
	for _, c := range []struct {
		label     string
		files     []rolloutFile
		id        string
		own, want int64
	}{
		{"a fork's own request", []rolloutFile{parent, {forkName, []string{fork, turn, request(1250, 1150)}}}, historyChild, 100, 1250},
		{"a fork from an earlier point", []rolloutFile{parent, {forkName, []string{fork, turn, request(1080, 1000)}}}, historyChild, 80, 1230},
		{"a fork whose turn has another kind of ID", []rolloutFile{parent, {forkName, []string{fork, oldTurn, request(1250, 1150)}}}, historyChild, 100, 1250},
		{"a fork that first repeats its parent", []rolloutFile{parent, {forkName, []string{fork, turn, request(1150, 1000), request(1250, 1150)}}}, historyChild, 100, 1250},
		{"a fork that only repeats its parent", []rolloutFile{parent, {forkName, []string{fork, turn, request(1150, 1000)}}}, historyChild, 0, 1150},
		{"a fork whose parent is gone", []rolloutFile{{forkName, []string{fork, turn, request(1250, 1150), request(1300, 1250)}}}, historyChild, 150, 150},
		{"taken back, a new request", []rolloutFile{parent, {backName, []string{back, turn, request(1060, 1000)}}}, historyParent, 1210, 1210},
		{"taken back, nothing new", []rolloutFile{parent, {backName, []string{back, turn, request(1000, 0)}}}, historyParent, 1150, 1150},
		{"taken back, what it was gone", []rolloutFile{{backName, []string{back, turn, request(1060, 1000)}}}, historyParent, 60, 60},
	} {
		t.Run(c.label, func(t *testing.T) {
			for _, stepwise := range []bool{false, true} {
				home, dir, st := newRollbackHome(t)
				for _, file := range c.files {
					for n := range file.lines {
						if stepwise {
							writeRollout(t, dir, file, n+1)
							scanOnce(t, st, home, false)
						}
					}
					writeRollout(t, dir, file, len(file.lines))
				}
				check := func(when string) {
					t.Helper()
					scanOnce(t, st, home, false)
					if own, all := sessionTotal(t, st, c.id), accountingSum(t, st); own != c.own || all != c.want {
						t.Errorf("stepwise %v, %s: its own %d, all %d; want %d, %d", stepwise, when, own, all, c.own, c.want)
					}
				}
				check("read")
				check("read again")
				// 1.2.5 counted the whole counter of a fork's first token count.
				if c.id == historyChild {
					first := state(1250)
					if strings.Contains(c.label, "repeats") {
						first = state(1150)
					} else if strings.Contains(c.label, "earlier") {
						first = state(1080)
					}
					turnID := historyTurn
					if strings.Contains(c.label, "another kind") {
						turnID = "turn-1"
					}
					counter := model.TokenUsage{Input: first.in, CachedInput: first.cached, Output: first.out, ReasoningOutput: first.reasoning, Total: first.total}
					id := scopedEventID(historyChild, &store.FileCursor{TurnID: turnID}, counter)
					execLedger(t, st, fmt.Sprintf(`INSERT OR REPLACE INTO usage_events(id,usage_at,observed_at,machine_id,origin_path,session_id,turn_id,provenance,confidence,
						input_tokens,cached_input_tokens,output_tokens,reasoning_output_tokens,total_tokens) VALUES('%s',1795000000,0,'m','%s','%s','%s','session_jsonl','exact',%d,%d,%d,%d,%d)`,
						id, filepath.Join(dir, forkName), historyChild, turnID, first.in, first.cached, first.out, first.reasoning, first.total))
					execLedger(t, st, `DELETE FROM history_backfills`)
					check("after an upgrade")
				}
			}
		})
	}
}

// historyLedger is a home of Codex and its ledger, with the files of a
// conversation, historyParent, and of those that go on from it.
type historyLedger struct {
	homes []string
	st    *store.Store
}

func newHistoryLedger(t *testing.T, homes int) *historyLedger {
	t.Helper()
	root := t.TempDir()
	l := &historyLedger{st: openLedger(t, filepath.Join(root, "usage.sqlite"))}
	for i := range homes {
		home := filepath.Join(root, fmt.Sprint(i), ".codex")
		if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
			t.Fatal(err)
		}
		l.homes = append(l.homes, home)
	}
	return l
}

func (l *historyLedger) write(t *testing.T, home int, hour, name string, lines ...string) string {
	t.Helper()
	return writeRollout(t, filepath.Join(l.homes[home], "sessions"), rolloutFile{"rollout-2026-11-20T" + hour + "-00-00-" + name + ".jsonl", lines}, len(lines))
}

func (l *historyLedger) check(t *testing.T, when string, rebuild bool, want int64) {
	t.Helper()
	if _, err := (&Scanner{Store: l.st}).Scan(context.Background(), l.homes, rebuild); err != nil {
		t.Fatal(when, err)
	}
	if got := accountingSum(t, l.st); got != want {
		t.Errorf("%s: counted %d, want %d", when, got, want)
	}
}

// book adds an event an earlier version booked for a token count of session's in
// turn, from the file at path, and has the files read again as that version left
// them.
func (l *historyLedger) book(t *testing.T, path, session, turn string, total, booked int64) {
	t.Helper()
	usage := func(v vec) model.TokenUsage {
		return model.TokenUsage{Input: v.in, CachedInput: v.cached, Output: v.out, ReasoningOutput: v.reasoning, Total: v.total}
	}
	id, counted := scopedEventID(session, &store.FileCursor{TurnID: turn}, usage(state(total))), usage(state(booked))
	execLedger(t, l.st, fmt.Sprintf(`INSERT INTO usage_events(id,usage_at,observed_at,machine_id,origin_path,session_id,turn_id,provenance,confidence,
		input_tokens,cached_input_tokens,output_tokens,reasoning_output_tokens,total_tokens) VALUES('%s',1795000000,0,'m','%s','%s','%s','session_jsonl','exact',%d,%d,%d,%d,%d)`,
		id, path, session, turn, counted.Input, counted.CachedInput, counted.Output, counted.ReasoningOutput, counted.Total))
	execLedger(t, l.st, `DELETE FROM history_backfills`)
	execLedger(t, l.st, `DELETE FROM session_points`)
	execLedger(t, l.st, `DELETE FROM session_point_backfills`)
}

func historyCount(at string, total, last int64) string {
	return snapshot("2026-11-20T"+at+":00Z", state(total), state(last))
}

// A counter that restarts with a turn is gone on from as well: by another file
// of the conversation and by a fork, whichever of its requests they repeat.
func TestFilesThatGoOnFromARestartedCounter(t *testing.T) {
	first := []string{historyMeta("2026-11-20T01:00:00Z", historyParent, "", ""),
		taskStarted("2026-11-20T01:00:01Z", "turn-1"), historyCount("01:01", 1000, 1000),
		taskStarted("2026-11-20T01:02:00Z", "turn-2"), historyCount("01:03", 150, 150), historyCount("01:04", 400, 250), historyCount("01:05", 700, 300)}
	for _, c := range []struct {
		label             string
		session, forked   string
		total, last, want int64
		repeats           bool
	}{
		{"the conversation repeats its last request", historyParent, "", 700, 300, 1700, true},
		{"the conversation repeats one before", historyParent, "", 400, 250, 1700, true},
		{"the conversation goes on", historyParent, "", 800, 100, 1800, false},
		{"a fork repeats the last request", historyChild, historyParent, 700, 300, 1700, true},
		{"a fork repeats one before", historyChild, historyParent, 400, 250, 1700, true},
		{"a fork goes on", historyChild, historyParent, 800, 100, 1800, false},
	} {
		t.Run(c.label, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "01", historyParent, first...)
			name := historyParent + "_" + historySecond
			if c.forked != "" {
				name = historyChild
			}
			next := []string{historyMeta("2026-11-20T02:00:00Z", c.session, c.forked, historyParent), taskStarted("2026-11-20T02:00:01Z", historyTurn), historyCount("02:01", c.total, c.last)}
			path := l.write(t, 0, "02", name, next...)
			l.check(t, "read", false, c.want)
			if c.repeats {
				l.book(t, path, c.session, historyTurn, c.total, c.last)
				l.check(t, "after an upgrade", false, c.want)
			}
			next = append(next, taskStarted("2026-11-20T03:00:01Z", "turn-4"), historyCount("03:01", c.total+50, 50))
			l.write(t, 0, "02", name, next...)
			l.check(t, "with a later turn", false, c.want+50)
			l.check(t, "rebuilt", true, c.want+50)
			if n := countRows(t, l.st, "warnings"); n != 0 {
				t.Errorf("%d warnings", n)
			}
		})
	}
}

// Files are read after those they go on from, in whatever home they are and
// however they are named, and the later files of one after it.
func TestFilesAreReadAfterTheOnesTheyGoOnFrom(t *testing.T) {
	const third = "01a0b400-0000-7000-8000-000000000005"
	parent := []string{historyMeta("2026-11-20T01:00:00Z", historyParent, "", ""), historyCount("01:01", 1000, 1000), historyCount("01:02", 1150, 150)}
	fork := func(id, forked, turn string, counts ...string) []string {
		return append([]string{historyMeta("2026-11-20T02:00:00Z", id, forked, forked), taskStarted("2026-11-20T02:00:01Z", turn)}, counts...)
	}
	child := fork(historyChild, historyParent, historyTurn, historyCount("02:01", 1150, 150), historyCount("02:02", 1250, 100))
	for name, c := range map[string]struct {
		write func(t *testing.T, l *historyLedger)
		want  int64
	}{
		"in another home": {func(t *testing.T, l *historyLedger) {
			l.write(t, 0, "02", historyChild, child...)
			l.write(t, 1, "01", historyParent, parent...)
		}, 1250},
		"named earlier": {func(t *testing.T, l *historyLedger) {
			l.write(t, 0, "00", historyChild, child...)
			l.write(t, 0, "01", historyParent, parent...)
		}, 1250},
		"in two files": {func(t *testing.T, l *historyLedger) {
			l.write(t, 0, "02", historyChild, child...)
			l.write(t, 1, "01", historyParent, parent[:2]...)
			l.write(t, 1, "03", historyParent+"_"+historySecond, historyMeta("2026-11-20T03:00:00Z", historyParent, "", historyParent), parent[2])
		}, 1250},
		"forked again": {func(t *testing.T, l *historyLedger) {
			l.write(t, 0, "00", third, fork(third, historyChild, third, historyCount("04:01", 1250, 100), historyCount("04:02", 1300, 50))...)
			l.write(t, 0, "02", historyChild, child...)
			l.write(t, 1, "01", historyParent, parent...)
		}, 1300},
		"with a later file of its own": {func(t *testing.T, l *historyLedger) {
			l.write(t, 0, "02", historyChild, child...)
			l.write(t, 0, "03", historyChild+"_"+historySecond, historyMeta("2026-11-20T03:00:00Z", historyChild, "", historyChild), historyCount("03:01", 1250, 100), historyCount("03:02", 1310, 60))
			l.write(t, 1, "01", historyParent, parent...)
		}, 1310},
		"in a circle": {func(t *testing.T, l *historyLedger) {
			l.write(t, 0, "01", historyParent, fork(historyParent, historyChild, historyTurn, historyCount("01:01", 1100, 100))...)
			l.write(t, 0, "02", historyChild, fork(historyChild, historyParent, historyTurn, historyCount("02:01", 1250, 50))...)
		}, 150},
		"gone": {func(t *testing.T, l *historyLedger) { l.write(t, 0, "02", historyChild, child...) }, 250},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 2)
			c.write(t, l)
			l.check(t, "read", false, c.want)
			l.check(t, "read again", false, c.want)
			l.check(t, "rebuilt", true, c.want)
			if name == "gone" {
				// What it repeated stays, but the next fork finds the parent's.
				l.write(t, 1, "01", historyParent, parent...)
				l.check(t, "with the parent back", false, c.want+1150)
				l.write(t, 0, "05", third, fork(third, historyParent, third, historyCount("05:01", 1150, 150))...)
				l.check(t, "forked once more", false, c.want+1150)
			}
		})
	}
}

// Version 1.2.5 counted the first request of a fork that names no turn of its
// own, also when its parent had counted it.
func TestUpgradeTakesBackARepeatedRequest(t *testing.T) {
	l := newHistoryLedger(t, 1)
	l.write(t, 0, "01", historyParent, historyMeta("2026-11-20T01:00:00Z", historyParent, "", ""), historyCount("01:01", 1000, 1000), historyCount("01:02", 1150, 150))
	path := l.write(t, 0, "02", historyChild, historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, historyParent), historyCount("02:01", 1150, 150))
	l.check(t, "read", false, 1150)
	l.book(t, path, historyChild, "", 1150, 150)
	l.check(t, "after an upgrade", false, 1150)
}

// Nothing was counted of a file whose own records did not begin yet, so it can
// turn into another one.
func TestUnreadFileCanBeRewritten(t *testing.T) {
	head := []string{historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, ""), filler("2026-11-20T02:00:00Z")}
	for _, own := range [][]string{nil, {taskStarted("2026-11-20T02:00:01Z", historyTurn), historyCount("02:01", 500, 500)}} {
		l := newHistoryLedger(t, 1)
		l.write(t, 0, "02", historyChild, head...)
		l.check(t, "unread", false, 0)
		l.write(t, 0, "02", historyChild, append([]string{strings.Replace(head[0], historyChild, historySecond, 1), head[1]}, own...)...)
		l.check(t, "rewritten", false, int64(len(own)/2*500))
	}
}

// A fork without a boundary of its own is told once its file ends, also in a
// line without a line break unless that can still be a record.
func TestForkEndsInALineWithoutALineBreak(t *testing.T) {
	for name, c := range map[string]struct {
		tail string
		want int64
	}{
		"blank":            {"  ", 150},
		"whole":            {filler("2026-11-20T02:03:00Z"), 150},
		"long, not whole":  {`{"type":"response_item","payload":"` + strings.Repeat("x", recordProbeLimit), 150},
		"not whole":        {`{"timestamp":"2026-11-20T02:03:00Z","type":"ev`, 0},
		"a record, broken": {strings.TrimSuffix(taskStarted("2026-11-20T02:03:00Z", historyTurn), "}"), 0},
	} {
		l := newHistoryLedger(t, 1)
		path := l.write(t, 0, "02", historyChild, historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, ""), historyCount("02:01", 1150, 150))
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(content, c.tail...), 0o600); err != nil {
			t.Fatal(err)
		}
		l.check(t, name, false, c.want)
	}
}

func accountingSum(t *testing.T, st *store.Store) int64 {
	t.Helper()
	summary, err := st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	return summary.GrandTotal
}

// A fork still being written, whose own records did not begin yet, is not read
// again until it changes.
func TestPendingForkIsReadAgainOnlyWhenItChanged(t *testing.T) {
	ctx := context.Background()
	home, dir, st := newRollbackHome(t)
	path := filepath.Join(dir, "rollout-2026-11-20T02-00-00-"+historyChild+".jsonl")
	own := strings.Join([]string{taskStarted("2026-11-20T02:00:01Z", historyTurn), snapshot("2026-11-20T02:01:00Z", state(500), state(500))}, "\n") + "\n"
	head := historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, "") + "\n" + strings.Repeat(filler("2026-11-20T02:00:00Z")+"\n", 4)
	scanner := &Scanner{Store: st}
	modified := time.Date(2026, 11, 20, 2, 0, 0, 0, time.UTC)
	scan := func(content string, want int64) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
		if _, err := scanner.Scan(ctx, []string{home}, false); err != nil {
			t.Fatal(err)
		}
		if got := accountingSum(t, st); got != want {
			t.Errorf("counted %d, want %d", got, want)
		}
	}
	blank := strings.Repeat(" ", len(own)-1) + "\n"
	scan(head+blank, 0)
	if _, pending := scanner.pending[fspath.Key(path)]; !pending {
		t.Error("it is not kept as pending")
	}
	// What is there now would count, were it read.
	scan(head+own, 0)
	modified = modified.Add(time.Minute)
	scan(head+own, 500)
	if len(scanner.pending) != 0 {
		t.Errorf("still pending: %v", scanner.pending)
	}
}

// A last record without a line break is whole wherever it ends, also where the
// read buffer does.
func TestFinalRecordOnBufferBoundary(t *testing.T) {
	last := snapshot("2026-11-20T01:02:00Z", state(1150), state(150))
	for _, size := range []int{64<<10 - 1, 64 << 10, 64<<10 + 1, 128 << 10} {
		first := strings.Repeat("x", size-len(last)-1) + "\n"
		path := filepath.Join(t.TempDir(), "rollout-a.jsonl")
		if err := os.WriteFile(path, []byte(first+last), 0o600); err != nil {
			t.Fatal(err)
		}
		// The record alone fills the buffer too.
		long := strings.TrimSuffix(last, "}") + `,"pad":"` + strings.Repeat("x", size-len(last)-9) + `"}`
		alone := filepath.Join(t.TempDir(), "rollout-b.jsonl")
		if err := os.WriteFile(alone, []byte(long), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, file := range []struct{ path, want string }{{path, last}, {alone, long}} {
			records, err := OpenRecords(context.Background(), file.path, 0, -1)
			if err != nil {
				t.Fatal(err)
			}
			if !records.Next() || string(records.Line) != file.want || records.Offset != int64(size) {
				t.Errorf("%d bytes: read %d to %d, partial %v, %v", size, len(records.Line), records.Offset, records.Partial, records.Err)
			}
			records.Close()
		}
	}
}
