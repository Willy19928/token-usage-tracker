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
					execLedger(t, st, fmt.Sprintf(`INSERT OR REPLACE INTO usage_events(id,usage_at,observed_at,machine_id,session_id,turn_id,provenance,confidence,
						input_tokens,cached_input_tokens,output_tokens,reasoning_output_tokens,total_tokens) VALUES('%s',1795000000,0,'m','%s','%s','session_jsonl','exact',%d,%d,%d,%d,%d)`,
						id, historyChild, turnID, first.in, first.cached, first.out, first.reasoning, first.total))
					execLedger(t, st, `DELETE FROM history_backfills`)
					check("after an upgrade")
				}
			}
		})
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
