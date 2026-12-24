package usage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// A new turn can end at a usage limit without a request, after repeating the
// last snapshot. That is no usage of its own, and an upgrade takes back what
// earlier versions counted for it; the same kind of event of a rollout no
// longer on disk stays.
func TestSnapshotRepeatedByATurnWithoutRequestsCountsOnce(t *testing.T) {
	ctx := context.Background()
	const at, later = "2026-09-08T01:00:00Z", "2026-09-08T01:07:00Z"
	request := usage(20000, 4000, 0, 90, 80, 20090)
	repeated := func(turn string) string {
		return startedLine(turn) + newerTurnContext(turn, "gpt-6.2-astra") + tokenLine(later, request, request) + "\n"
	}
	st, home, path, dbPath := settingsFixture(t)
	appendAccounting(t, path, `{"timestamp":"`+at+`","type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		startedLine("one")+newerTurnContext("one", "gpt-6.2-astra")+tokenLine(at, request, request)+"\n"+repeated("two"))
	scanResponses(t, st, home)
	accountingTotal(t, st, 20090)

	counted := model.TokenUsage{Input: 20000, CachedInput: 4000, Output: 90, ReasoningOutput: 80, Total: 20090}
	for _, session := range []string{settingsThread, "thread-gone"} {
		if inserted, err := st.InsertEvent(ctx, model.UsageEvent{ID: scopedEventID(session, &store.FileCursor{TurnID: "two"}, counted),
			SessionID: session, TurnID: "two", Timestamp: time.Date(2026, 9, 8, 1, 7, 0, 0, time.UTC), Usage: counted, CodexHome: home,
			Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact}, path); err != nil || !inserted {
			t.Fatal(inserted, err)
		}
	}
	accountingTotal(t, st, 3*20090)
	st = readAgain(t, st, home, dbPath)
	accountingTotal(t, st, 2*20090)
	if u, err := st.TurnUsage(ctx, settingsThread, "one"); err != nil || !u.Equal(counted) {
		t.Errorf("the turn that made the request = %+v, %v", u, err)
	}
	// Nor does another one after the upgrade; what follows counts from there.
	appendAccounting(t, path, repeated("three")+tokenLine(later, usage(20100, 4000, 0, 100, 80, 20200), usage(100, 0, 0, 10, 0, 110))+"\n")
	scanResponses(t, st, home)
	accountingTotal(t, st, 2*20090+110)
	accountingTotal(t, readAgain(t, st, home, dbPath), 2*20090+110)
}

// An interrupted turn ends with turn_aborted, which times the requests of a
// rollout written with one time on every record as task_complete does. The
// turn's start can be read before a restart, and its end leave it out.
func TestInterruptedTurnOfRewrittenRolloutEndsWhenAborted(t *testing.T) {
	const turn = "01900000-3100-7000-8000-000000000005"
	aborted := func(start string) string {
		opened, _ := time.Parse(time.RFC3339, forkOpened)
		return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted","turn_id":%q%s,"completed_at":%d}}`,
			forkOpened, turn, start, opened.Add(20*time.Minute).Unix()) + "\n"
	}
	opened, _ := time.Parse(time.RFC3339, forkOpened)
	for name, start := range map[string]string{"with its start": fmt.Sprintf(`,"started_at":%d`, opened.Add(time.Minute).Unix()), "without": ""} {
		t.Run(name, func(t *testing.T) {
			st, home, path, dbPath := settingsFixture(t)
			appendAccounting(t, path, forkOpening()+settingsLine(forkChild, "gpt-6.3-astra", `"default"`)+
				forkTask(forkOpened, "task_started", turn, time.Minute, 0)+forkContext(forkOpened, turn)+countLine(forkOpened, 30, 180, "null"))
			scanResponses(t, st, home)
			checkForkTimes(t, "running", st, map[int64]time.Duration{30: time.Minute})
			appendAccounting(t, path, aborted(start))
			scanResponses(t, st, home)
			want := map[int64]time.Duration{30: 20 * time.Minute}
			checkForkTimes(t, "live", st, want)
			if _, since, err := st.ModeForTurn(context.Background(), home, forkChild, turn); err != nil || !since.Equal(opened.Add(20*time.Minute)) {
				t.Errorf("mode since %v, %v", since, err)
			}
			if cursor, _, err := st.GetCursor(context.Background(), path); err != nil || len(cursor.Rewrite.TurnStarts) != 0 {
				t.Errorf("starts kept for ended turns: %v, %v", cursor.Rewrite.TurnStarts, err)
			}
			for _, at := range []time.Duration{0, time.Minute} {
				st = readAgain(t, st, home, dbPath, fmt.Sprintf(`UPDATE usage_events SET usage_at=%d`, opened.Add(at).Unix()))
				checkForkTimes(t, "upgraded", st, want)
			}
		})
	}
}

// The counter a guardian opens on is written with its session_meta, which does
// not make its rollout one with a single time on every record.
func TestInheritedCounterDoesNotMarkARolloutRewritten(t *testing.T) {
	ctx := context.Background()
	st, home, _, dbPath := settingsFixture(t)
	path := writeGuardians(t, home, true, true, false)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), "T01:00:00Z", "T02:00:00Z", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(label string, st *store.Store) {
		t.Helper()
		if cursor, _, err := st.GetCursor(ctx, path); err != nil || cursor.Rewrite.Flat || cursor.Rewrite.MetaAt != "" {
			t.Errorf("%s: rewrite = %+v, %v", label, cursor.Rewrite, err)
		}
		checkGuardianAfter(t, st)
	}
	scanResponses(t, st, home)
	check("live", st)
	check("upgraded", readAgain(t, st, home, dbPath, `UPDATE file_cursors SET rewrite_json=json_set(rewrite_json,'$.flat',json('true'),'$.meta_at','2026-09-08T02:00:00Z') WHERE session_id='`+guardianAfter+`'`))
}

// A copied turn of the parent may not tell when it started. The fork's first
// turn is then the first that starts once the fork is open, also in the same
// second, whatever its ID. A fork that was never counted, or was counted from
// its copied history on, is put right once, and has no plan of a parent's turn.
func TestForkOfTurnsWithoutStartsCountsFromItsFirstTurn(t *testing.T) {
	ctx := context.Background()
	const copied, first = "0c9f1d3e-0000-4000-8000-000000000001", "7b1c2d3e-0000-4000-8000-000000000003"
	const at = "2026-08-13T02:01:00Z"
	opening := fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"forked_from_id":%q}}`, forkOpened, forkChild, forkParent) + "\n" +
		fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q}}`, forkOpened, forkParent) + "\n" +
		startedLine(copied) + forkContext(forkOpened, copied) + countLine(forkOpened, 100, 100, `{"plan_type":"plus"}`) + countLine(forkOpened, 50, 150, "null")
	own := forkTask(forkOpened, "task_started", first, 0, 0) + forkContext(at, first) + countLine(at, 30, 180, `{"plan_type":null}`) + countLine(at, 5, 185, "null")
	want := map[int64]time.Duration{30: time.Minute, 5: time.Minute}
	st, home, path, dbPath := settingsFixture(t)
	appendAccounting(t, path, opening+own)
	scanResponses(t, st, home)
	checkForkTimes(t, "live", st, want)

	// Versions before 1.1.27 could take the copied history for the fork's own.
	wrong := model.TokenUsage{Input: 50, Total: 50}
	event := model.UsageEvent{ID: scopedEventID(forkChild, &store.FileCursor{TurnID: copied}, model.TokenUsage{Input: 150, Total: 150}),
		SessionID: forkChild, TurnID: copied, Timestamp: time.Now(), Usage: wrong, CodexHome: home,
		Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact}
	if _, err := st.InsertEvent(ctx, event, path); err != nil {
		t.Fatal(err)
	}
	if err := st.PutTurnPlans(ctx, []store.TurnPlan{{SessionID: forkChild, TurnID: copied, Plan: "plus"}, {SessionID: forkParent, TurnID: copied, Plan: "plus"}}); err != nil {
		t.Fatal(err)
	}
	prefix, base := model.TokenUsage{Input: 100, Total: 100}, model.TokenUsage{Input: 150, Total: 150}
	for _, point := range []model.TokenUsage{prefix, base} {
		if err := st.RecordSessionPoint(ctx, forkChild, point, model.TokenUsage{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RecordSessionPoint(ctx, forkChild, base, wrong); err != nil {
		t.Fatal(err)
	}
	st = readAgain(t, st, home, dbPath, fmt.Sprintf(`UPDATE file_cursors SET replay_offset=%d`, implicitForkReplayOffset))
	checkForkTimes(t, "upgraded", st, want)
	if known, err := st.SessionSnapshotKnown(ctx, forkChild, base, wrong); err != nil || known {
		t.Errorf("the parent's request is still noted as counted: %v, %v", known, err)
	}
	if known, err := st.SessionStateKnown(ctx, forkChild, base); err != nil || !known {
		t.Errorf("the state the fork went on from is not noted: %v, %v", known, err)
	}
	if got, err := st.Summary(ctx, model.Filter{Billing: "api"}); err != nil || got.GrandTotal != 35 {
		t.Errorf("api usage = %d, %v", got.GrandTotal, err)
	}
	plans := turnPlanRows(t, dbPath)
	if len(plans) != 2 || plans[forkParent+" "+copied] != "plus" || plans[forkChild+" "+first] == "" {
		t.Errorf("plans = %v", plans)
	}
}

// turnPlanRows are a ledger's turn plans, by session and turn.
func turnPlanRows(t *testing.T, dbPath string) map[string]string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT session_id,turn_id,plan FROM turn_plans`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var session, turn, plan string
		if err := rows.Scan(&session, &turn, &plan); err != nil {
			t.Fatal(err)
		}
		out[session+" "+turn] = plan
	}
	return out
}
