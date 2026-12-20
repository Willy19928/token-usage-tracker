package usage

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// Synthetic rewritten rollout: Codex cut the first window off a subagent's
// file, so it opens with the second window's compaction. Every outer
// timestamp repeats the session_meta time; the turns keep their own times.
const (
	rewriteThread = "01900000-0000-7000-8000-0000000000f0"
	rewriteTurn1  = "01900000-0000-7000-8000-0000000000a1"
	rewriteTurn2  = "01900000-0000-7000-8000-0000000000a2"
	rewriteFlat   = "2026-09-10T08:00:00.000Z"
	rewriteModel  = "review-model"
)

func rewriteHistory() string {
	// Large, and full of text that looks like the fields the reader wants.
	item := `{"type":"message","role":"user","content":[{"type":"input_text","text":"see \"latest_token_usage_record\":{\"response_id\":\"fake\"} and \"type\":\"compacted\" ,\"window_number\":9 {[\\\"x"}]}`
	return "[" + strings.TrimSuffix(strings.Repeat(item+",", 400), ",") + "]"
}

func rewriteRecord(response, turn, u, turnTotal, thread string) string {
	return fmt.Sprintf(`{"thread_id":%q,"turn_id":%q,"session_id":"01900000-0000-7000-8000-0000000000e0","response_id":%q,"usage":%s,"turn_token_usage":%s,"thread_token_usage":%s}`,
		rewriteThread, turn, response, u, turnTotal, thread)
}

func rewriteLines(t *testing.T) []string {
	t.Helper()
	flat, err := time.Parse(time.RFC3339, rewriteFlat)
	if err != nil {
		t.Fatal(err)
	}
	f := flat.Unix()
	compaction := usage(5000, 1000, 0, 200, 0, 5200)
	before := usage(120000, 90000, 0, 3000, 500, 123000)
	request1 := usage(2000, 1000, 0, 50, 10, 2050)
	turn1 := usage(7000, 2000, 0, 250, 10, 7250)
	request2 := usage(3000, 2500, 0, 40, 5, 3040)
	outer := func(kind, payload string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":%q,"payload":%s}`, rewriteFlat, kind, payload)
	}
	return []string{
		outer("session_meta", fmt.Sprintf(`{"id":%q,"session_id":"01900000-0000-7000-8000-0000000000e0","source":{"subagent":{"other":"guardian"}},"thread_source":"guardian_review","history_mode":"paginated"}`, rewriteThread)),
		outer("compacted", fmt.Sprintf(`{"message":"","window_number":2,"replacement_history":%s,"latest_token_usage_record":%s,"resume_metadata":{"previous_turn_settings":{"model":%q}}}`,
			rewriteHistory(), rewriteRecord("resp-compaction-2", rewriteTurn1, compaction, compaction, before), rewriteModel)),
		outer("event_msg", fmt.Sprintf(`{"type":"thread_settings_applied","thread_settings":{"model":%q}}`, rewriteModel)),
		outer("event_msg", fmt.Sprintf(`{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s}}`,
			usage(112000, 88000, 0, 2500, 500, 114500), usage(0, 0, 0, 0, 0, 9000))),
		outer("event_msg", fmt.Sprintf(`{"type":"task_started","turn_id":"rollout-3","started_at":%d}`, f)),
		outer("turn_context", fmt.Sprintf(`{"turn_id":%q,"model":%q}`, rewriteTurn1, rewriteModel)),
		outer("token_usage_record", rewriteRecord("resp-request-1", rewriteTurn1, request1, turn1, usage(122000, 91000, 0, 3050, 510, 125050))),
		outer("event_msg", fmt.Sprintf(`{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s}}`,
			usage(114000, 89000, 0, 2550, 510, 116550), request1)),
		outer("event_msg", fmt.Sprintf(`{"type":"task_complete","turn_id":%q,"started_at":%d,"completed_at":%d}`, rewriteTurn1, f+7200, f+7220)),
		outer("event_msg", fmt.Sprintf(`{"type":"task_complete","turn_id":"rollout-3","completed_at":%d}`, f)),
		outer("event_msg", fmt.Sprintf(`{"type":"task_started","turn_id":%q,"started_at":%d}`, rewriteTurn2, f+7260)),
		outer("token_usage_record", rewriteRecord("resp-request-2", rewriteTurn2, request2, request2, usage(125000, 93500, 0, 3090, 515, 128090))),
		outer("event_msg", fmt.Sprintf(`{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s}}`,
			usage(117000, 91500, 0, 2590, 515, 119590), request2)),
		outer("event_msg", fmt.Sprintf(`{"type":"task_complete","turn_id":%q,"started_at":%d,"completed_at":%d}`, rewriteTurn2, f+7260, f+7263)),
	}
}

func allEvents(t *testing.T, st *store.Store) []model.UsageEvent {
	t.Helper()
	events, err := st.Events(context.Background(), store.EventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })
	return events
}

func TestRewrittenRolloutCountsEmbeddedCompaction(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, strings.Join(rewriteLines(t), "\n")+"\n")
	scanResponses(t, st, home)

	// Baseline 114500, compactions 5200 and the cut-off window's 3300, requests
	// 2050 and 3040: the thread total of the last record.
	accountingTotal(t, st, 128090)
	warnings, err := st.Warnings(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range warnings {
		if w.Kind == "response_usage_gap" || w.Kind == "record_too_large" {
			t.Fatalf("unexpected warning: %+v", w)
		}
	}
	flat, _ := time.Parse(time.RFC3339, rewriteFlat)
	var turn1 []model.UsageEvent
	var gaps int
	for _, event := range allEvents(t, st) {
		switch event.TurnID {
		case rewriteTurn1:
			turn1 = append(turn1, event)
			if event.Confidence != model.ConfidenceExact || event.Model != rewriteModel {
				t.Fatalf("turn 1 event: %+v", event)
			}
			if !event.Timestamp.Equal(flat.Add(7220 * time.Second)) {
				t.Fatalf("turn 1 time %v", event.Timestamp)
			}
		case rewriteTurn2:
			if event.Usage.Total != 3040 || !event.Timestamp.Equal(flat.Add(7263*time.Second)) {
				t.Fatalf("turn 2 event: %+v", event)
			}
		case "":
			if !event.Timestamp.Equal(flat) {
				t.Fatalf("event without turn moved: %+v", event)
			}
			if event.Confidence == model.ConfidenceGapFallback {
				gaps++
				if event.Usage != (model.TokenUsage{Input: 3000, CachedInput: 1000, Output: 300, Total: 3300}) {
					t.Fatalf("cut-off window: %+v", event.Usage)
				}
			} else if event.Usage.Total != 114500 {
				t.Fatalf("baseline: %+v", event)
			}
		}
	}
	if len(turn1) != 2 || turn1[0].Usage.Total+turn1[1].Usage.Total != 7250 || gaps != 1 {
		t.Fatalf("turn 1 %+v gaps %d", turn1, gaps)
	}
}

func TestRewrittenRolloutIncrementalMatchesRebuild(t *testing.T) {
	st, home, path := accountingFixture(t)
	for _, line := range rewriteLines(t) {
		appendAccounting(t, path, line+"\n")
		scanResponses(t, st, home)
	}
	incremental := allEvents(t, st)
	if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, true); err != nil {
		t.Fatal(err)
	}
	rebuilt := allEvents(t, st)
	strip := func(events []model.UsageEvent) string {
		for i := range events {
			events[i].ObservedAt = time.Time{}
		}
		raw, _ := json.Marshal(events)
		return string(raw)
	}
	if a, b := strip(incremental), strip(rebuilt); a != b {
		t.Fatalf("incremental\n%s\nrebuild\n%s", a, b)
	}
	accountingTotal(t, st, 128090)
}

// In a rollout that was not rewritten, the compacted record repeats the
// token_usage_record just before it and must not count twice.
func TestCompactedRecordRepeatsPrecedingRecord(t *testing.T) {
	st, home, path := accountingFixture(t)
	turn := "01900000-0000-7000-8000-0000000000b1"
	request := usage(5000, 4000, 0, 200, 50, 5200)
	compaction := usage(4000, 3000, 0, 100, 0, 4100)
	both := usage(9000, 7000, 0, 300, 50, 9300)
	record := fmt.Sprintf(`{"thread_id":"scope-test","turn_id":%q,"response_id":"resp-compaction-1","usage":%s,"turn_token_usage":%s,"thread_token_usage":%s}`,
		turn, compaction, both, both)
	lines := accountingMeta + accountingTurn(turn) +
		fmt.Sprintf(`{"timestamp":"2026-09-10T07:00:00Z","type":"token_usage_record","payload":{"thread_id":"scope-test","turn_id":%q,"response_id":"resp-request-1","usage":%s,"turn_token_usage":%s,"thread_token_usage":%s}}`, turn, request, request, request) + "\n" +
		tokenLine("2026-09-10T07:00:00Z", request, request) + "\n" +
		`{"timestamp":"2026-09-10T07:00:10Z","type":"token_usage_record","payload":` + record + "}\n" +
		`{"timestamp":"2026-09-10T07:00:11Z","type":"compacted","payload":{"message":"","window_number":1,"replacement_history":` + rewriteHistory() +
		`,"latest_token_usage_record":` + record + `,"resume_metadata":{"previous_turn_settings":{"model":"gpt-5.4"}}}}` + "\n" +
		tokenLine("2026-09-10T07:00:12Z", request, usage(0, 0, 0, 0, 0, 15000)) + "\n"
	appendAccounting(t, path, lines)
	scanResponses(t, st, home)
	accountingTotal(t, st, 9300)
	compactions := 0
	for _, event := range allEvents(t, st) {
		if event.Usage.Total == 4100 {
			compactions++
			if !event.Timestamp.Equal(time.Date(2026, 9, 10, 7, 0, 10, 0, time.UTC)) || event.Confidence != model.ConfidenceExact {
				t.Fatalf("compaction in a normal file: %+v", event)
			}
		}
	}
	if compactions != 1 {
		t.Fatalf("compaction counted %d times", compactions)
	}
}

// Older compacted records have no usage record or resume metadata.
func TestCompactedRecordWithoutUsageIsSkipped(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+accountingToken(100, 100)+
		`{"timestamp":"2026-09-08T01:00:01Z","type":"compacted","payload":{"message":"summary","window_number":2,"latest_token_usage_record":null,"resume_metadata":null}}`+"\n"+
		`{"timestamp":"2026-09-08T01:00:02Z","type":"compacted","payload":{"message":"summary"}}`+"\n"+
		accountingToken(150, 50))
	scanResponses(t, st, home)
	accountingTotal(t, st, 150)
	if ws, _ := st.Warnings(context.Background(), 100); len(ws) != 0 {
		t.Fatal(ws)
	}
}

func TestCompactedReaderKeepsOnlyTrailingFields(t *testing.T) {
	line := rewriteLines(t)[1] + "\n"
	for _, size := range []int{16, 4096} {
		record, consumed, complete, tooLarge, err := readSelectiveRecord(bufio.NewReaderSize(strings.NewReader(line), size), 1024)
		if err != nil || !complete || tooLarge || consumed != int64(len(line)) {
			t.Fatalf("size %d: complete=%v tooLarge=%v consumed=%d err=%v", size, complete, tooLarge, consumed, err)
		}
		if len(record) > 2048 || strings.Contains(string(record), "replacement_history") {
			t.Fatalf("history kept: %d bytes", len(record))
		}
		var env envelope
		var payload compactedPayload
		if json.Unmarshal(record, &env) != nil || env.Type != "compacted" || env.Timestamp != rewriteFlat ||
			json.Unmarshal(env.Payload, &payload) != nil || payload.WindowNumber != 2 ||
			payload.Record == nil || payload.Record.ResponseID != "resp-compaction-2" || payload.previousModel() != rewriteModel {
			t.Fatalf("size %d: %s", size, record)
		}
	}
	// A line whose text merely mentions a compacted type is read as before.
	other := `{"timestamp":"2026-09-10T07:00:00Z","type":"event_msg","payload":{"type":"token_count","note":"\"type\":\"compacted\""}}` + "\n"
	record, _, complete, _, err := readSelectiveRecord(bufio.NewReaderSize(strings.NewReader(other), 16), 1024)
	if err != nil || !complete || string(record) != strings.TrimSuffix(other, "\n") {
		t.Fatalf("%q %v %v", record, complete, err)
	}
}

// A task_complete can leave out when its turn started. The turn's events,
// moved to that start when read, still end at the turn's completion.
func TestRewrittenTurnCompletedWithoutStartMovesToCompletion(t *testing.T) {
	st, home, path := accountingFixture(t)
	lines := rewriteLines(t)
	last := lines[len(lines)-1]
	lines[len(lines)-1] = strings.Replace(last, fmt.Sprintf(`"started_at":%d,`, mustUnix(t, rewriteFlat)+7260), "", 1)
	if lines[len(lines)-1] == last {
		t.Fatal("fixture still names the start")
	}
	// The completion arrives in a later scan than the start.
	appendAccounting(t, path, strings.Join(lines[:len(lines)-1], "\n")+"\n")
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	appendAccounting(t, path, lines[len(lines)-1]+"\n")
	if _, err := scan.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	flat, _ := time.Parse(time.RFC3339, rewriteFlat)
	for _, event := range allEvents(t, st) {
		if event.TurnID == rewriteTurn2 && !event.Timestamp.Equal(flat.Add(7263*time.Second)) {
			t.Fatalf("turn 2 event at %v", event.Timestamp)
		}
	}
}

func mustUnix(t *testing.T, value string) int64 {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at.Unix()
}

// A rewritten rollout that branches from a state another file counted books
// the new request at its turn's start, as it books every other request of a
// started turn, not at the repeated metadata time.
func TestRewrittenBranchRequestTakesTurnStart(t *testing.T) {
	st, home, _ := accountingFixture(t)
	const session = "01900000-0000-7000-8000-0000000000b0"
	dir := filepath.Join(home, "sessions")
	meta := func(at string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q}}`, at, session) + "\n"
	}
	appendAccounting(t, filepath.Join(dir, "rollout-2026-09-10T07-00-00-"+session+".jsonl"), meta("2026-09-10T07:00:00Z")+
		accountingTurn("earlier-turn")+
		tokenLine("2026-09-10T07:01:00Z", usage(100, 0, 0, 0, 0, 100), usage(100, 0, 0, 0, 0, 100))+"\n"+
		tokenLine("2026-09-10T07:02:00Z", usage(200, 0, 0, 0, 0, 200), usage(100, 0, 0, 0, 0, 100))+"\n")
	flat := mustUnix(t, rewriteFlat)
	outer := func(kind, payload string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":%q,"payload":%s}`, rewriteFlat, kind, payload) + "\n"
	}
	appendAccounting(t, filepath.Join(dir, "rollout-2026-09-10T08-00-00-"+session+".jsonl"), meta(rewriteFlat)+
		outer("compacted", `{"message":"","window_number":2,"replacement_history":[]}`)+
		outer("event_msg", fmt.Sprintf(`{"type":"task_started","turn_id":"branch-turn","started_at":%d}`, flat+100))+
		outer("turn_context", `{"turn_id":"branch-turn","model":"gpt-5.4"}`)+
		outer("event_msg", fmt.Sprintf(`{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s}}`,
			usage(150, 0, 0, 0, 0, 150), usage(50, 0, 0, 0, 0, 50))))
	scanResponses(t, st, home)
	accountingTotal(t, st, 250)
	found := false
	for _, event := range allEvents(t, st) {
		if event.TurnID != "branch-turn" {
			continue
		}
		found = true
		if event.Usage.Total != 50 || event.Timestamp.Unix() != flat+100 {
			t.Fatalf("branch request %+v", event)
		}
	}
	if !found {
		t.Fatal("branch request not counted")
	}
}

// A damaged line that closes more than it opened is read without failing.
func TestCompactedFieldsSurviveUnbalancedLine(t *testing.T) {
	f := newCompactedFields()
	f.feed([]byte(`{"type":"compacted"}}}]{"payload":{[`))
	_ = f.record()
}
