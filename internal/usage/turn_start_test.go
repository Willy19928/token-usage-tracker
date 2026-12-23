package usage

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// countLine is a counter-based token count that names no turn, as a
// compaction writes it: the thread has used total, the request n.
func countLine(at string, n, total int64, limits string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s},"rate_limits":%s}}`,
		at, usage(total, 0, 0, 0, 0, total), usage(n, 0, 0, 0, 0, n), limits) + "\n"
}

// readAgain reopens a ledger as an upgrade that reads every rollout's modes
// and plans once more, after change.
func readAgain(t *testing.T, st *store.Store, home, dbPath string, change ...string) *store.Store {
	t.Helper()
	st.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range append(change, `DELETE FROM meta WHERE key IN ('mode_backfill_version','plan_backfill_version')`) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()
	if st, err = store.Open(dbPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	scanResponses(t, st, home)
	return st
}

func eventsByTotal(t *testing.T, st *store.Store) map[int64]model.UsageEvent {
	t.Helper()
	events, err := st.Events(context.Background(), store.EventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]model.UsageEvent{}
	for _, event := range events {
		out[event.Usage.Total] = event
	}
	return out
}

// A turn can open with a compaction, whose token count names no turn and
// comes before the turn's own turn_context. It belongs to the turn that
// started, with the model, tier and plan of that turn, not to the last one.
func TestCompactionCountBelongsToTheStartedTurn(t *testing.T) {
	const at = "2026-09-08T01:00:00Z"
	st, home, path, dbPath := settingsFixture(t)
	appendAccounting(t, path, `{"timestamp":"`+at+`","type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		settingsLine(settingsThread, "gpt-6.2-astra", `"default"`)+startedLine("one")+newerTurnContext("one", "gpt-6.2-astra")+
		countLine(at, 100, 100, `{"plan_type":"plus"}`)+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+startedLine("two")+
		countLine(at, 30, 130, `{"plan_type":null}`)+newerTurnContext("two", "gpt-6.3-astra"))
	check := func(label string, st *store.Store) {
		t.Helper()
		events := eventsByTotal(t, st)
		one, two := events[100], events[30]
		if one.TurnID != "one" || one.Model != "gpt-6.2-astra" || one.ServiceMode.ServiceMode != model.ModeStandard {
			t.Errorf("%s: first turn's request = %+v", label, one)
		}
		if two.TurnID != "two" || two.Model != "gpt-6.3-astra" || two.ServiceMode.ServiceMode != model.ModeFast {
			t.Errorf("%s: compaction = %+v", label, two)
		}
		for billing, want := range map[string]int64{"subscription": 100, "api": 30} {
			if got, err := st.Summary(context.Background(), model.Filter{Billing: billing}); err != nil || got.GrandTotal != want {
				t.Errorf("%s: %s = %d, %v, want %d", label, billing, got.GrandTotal, err, want)
			}
		}
	}
	scanResponses(t, st, home)
	check("live", st)
	st = readAgain(t, st, home, dbPath, `DELETE FROM turn_plans`, `DELETE FROM turn_service_modes`)
	check("read again", st)
	// Until 1.1.24 it stayed on the turn before, under that turn's event ID.
	earlier := scopedEventID(settingsThread, &store.FileCursor{TurnID: "one"}, model.TokenUsage{Input: 130, Total: 130})
	st = readAgain(t, st, home, dbPath, `DELETE FROM turn_plans`, `DELETE FROM turn_service_modes`,
		`UPDATE usage_events SET id='`+earlier+`',turn_id='one',model='gpt-6.2-astra',service_mode='standard' WHERE total_tokens=30`)
	check("upgraded", st)
	if n := len(eventsByTotal(t, st)); n != 2 {
		t.Errorf("events after the upgrade = %d", n)
	}
}

// So does a request re-sent from an earlier state, which another file of the
// conversation counted.
func TestResentCompactionCountBelongsToTheStartedTurn(t *testing.T) {
	const at = "2026-09-08T01:00:00Z"
	st, home, path, dbPath := settingsFixture(t)
	opening := `{"timestamp":"` + at + `","type":"session_meta","payload":{"id":"` + settingsThread + `"}}` + "\n" +
		settingsLine(settingsThread, "gpt-6.2-astra", `"default"`) + newerTurnContext("one", "gpt-6.2-astra")
	appendAccounting(t, path, opening+countLine(at, 100, 100, "null")+countLine(at, 200, 300, "null"))
	appendAccounting(t, filepath.Join(filepath.Dir(path), "settings2.jsonl"), opening+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+startedLine("two")+countLine(at, 30, 130, "null"))
	check := func(label string, st *store.Store) {
		t.Helper()
		if got := eventsByTotal(t, st)[30]; got.TurnID != "two" || got.Model != "gpt-6.3-astra" || got.ServiceMode.ServiceMode != model.ModeFast {
			t.Errorf("%s: re-sent compaction = %+v", label, got)
		}
	}
	scanResponses(t, st, home)
	check("live", st)
	check("upgraded", readAgain(t, st, home, dbPath, `DELETE FROM turn_service_modes`,
		`UPDATE usage_events SET turn_id='one',model='gpt-6.2-astra',service_mode='standard' WHERE total_tokens=30`))
}

// Reading a file's modes again gives each counter-based event the tier in
// effect at its record, however its time compares to the tier's: in the same
// second, without a time, or with the tier switched twice within the turn.
func TestReadingModesAgainKeepsCounterEvents(t *testing.T) {
	const at = "2026-09-08T01:00:00Z"
	st, home, path, dbPath := settingsFixture(t)
	appendAccounting(t, path, `{"timestamp":"`+at+`","type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		startedLine("one")+newerTurnContext("one", "gpt-6.3-astra")+countLine(at, 1, 1, "null")+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+countLine(at, 20, 21, "null")+
		settingsLine(settingsThread, "gpt-6.3-astra", `"default"`)+countLine(at, 300, 321, "null")+countLine("", 4000, 4321, "null"))
	want := map[int64]string{1: model.ModeUnknown, 20: model.ModeFast, 300: model.ModeStandard, 4000: model.ModeStandard}
	check := func(label string, st *store.Store) {
		t.Helper()
		events := eventsByTotal(t, st)
		for total, mode := range want {
			if got := events[total].ServiceMode; got.ServiceMode != mode {
				t.Errorf("%s: request of %d tokens = %+v, want %s", label, total, got, mode)
			}
		}
	}
	scanResponses(t, st, home)
	check("live", st)
	check("read again", readAgain(t, st, home, dbPath))
}

// A finished turn of a rewritten rollout has all its events at its completion.
// Its requests made before a tier was applied still have none when the file's
// modes are read again.
func TestReadingModesAgainKeepsRequestsBeforeATierInAFinishedTurn(t *testing.T) {
	const flat = "2026-09-08T01:00:00Z"
	started, _ := time.Parse(time.RFC3339, flat)
	st, home, _, dbPath := settingsFixture(t)
	path := filepath.Join(home, "sessions", "rollout-2026-09-08T01-00-00-"+settingsThread+".jsonl")
	appendAccounting(t, path, `{"timestamp":"`+flat+`","type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		`{"timestamp":"`+flat+`","type":"compacted","payload":{"message":"","window_number":2,"replacement_history":[]}}`+"\n"+
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":"switched","started_at":%d}}`, flat, started.Unix()+300)+"\n"+
		newerTurnContext("switched", "gpt-6.3-astra")+modelRecord("switched", "before", "", 10)+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+modelRecordTotal("switched", "after", "", 20, 30)+
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete","turn_id":"switched","completed_at":%d}}`, flat, started.Unix()+900)+"\n")
	check := func(label string, st *store.Store) {
		t.Helper()
		if a, b := requestMode(t, st, "before"), requestMode(t, st, "after"); a.ServiceMode != model.ModeUnknown || b.ServiceMode != model.ModeFast {
			t.Errorf("%s: before=%+v after=%+v", label, a, b)
		}
	}
	scanResponses(t, st, home)
	check("live", st)
	check("read again", readAgain(t, st, home, dbPath))
}

// An explicit tier describes the whole turn, its events without a time too.
func TestWholeTurnModeReachesEventsWithoutATime(t *testing.T) {
	st, home, path, _ := settingsFixture(t)
	appendAccounting(t, path, `{"timestamp":"2026-09-08T01:00:00Z","type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		newerTurnContext("one", "gpt-6.3-astra")+countLine("", 10, 10, "null"))
	scanResponses(t, st, home)
	if err := st.PutTurnModes(context.Background(), []store.TurnMode{{Home: home, SessionID: settingsThread, TurnID: "one",
		Mode: model.ModeFromTier("priority", "jsonl_turn_context")}}); err != nil {
		t.Fatal(err)
	}
	if got := eventsByTotal(t, st)[10].ServiceMode; got.ServiceMode != model.ModeFast {
		t.Fatalf("mode = %+v, want fast", got)
	}
}
