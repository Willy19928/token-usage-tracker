package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"tokenusage/internal/model"
)

// An hour's revision follows every change to what its usage adds up to, and
// only those.
func TestUsageRevisionFollowsItsHours(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	hour := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	insert := func(id string, at time.Time) {
		t.Helper()
		if _, err := st.InsertEvent(ctx, model.UsageEvent{ID: id, SessionID: "s-" + id, TurnID: "t", Timestamp: at, Model: "gpt-6-astra",
			Usage: model.TokenUsage{Input: 5, Total: 5}, Provenance: model.ProvenanceSessionJSONL}, ""); err != nil {
			t.Fatal(err)
		}
	}
	revision := func() uint64 {
		t.Helper()
		value, err := st.UsageRevision(ctx, hour, hour.Add(time.Hour-time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	insert("a", hour.Add(10*time.Minute))
	last := revision()
	if last == 0 {
		t.Fatal("a new event left the revision at 0")
	}
	insert("b", hour.Add(3*time.Hour))
	if err := st.PutTurnPlans(ctx, []TurnPlan{{SessionID: "s-b", TurnID: "t", Plan: "plus"}}); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != last {
		t.Fatalf("usage of another hour moved the revision from %d to %d", last, got)
	}
	exec := func(query string) func() error {
		return func() error { _, err := st.db.ExecContext(ctx, query); return err }
	}
	for _, step := range []struct {
		name string
		do   func() error
	}{
		{"a plan recorded", func() error { return st.PutTurnPlans(ctx, []TurnPlan{{SessionID: "s-a", TurnID: "t"}}) }},
		{"a plan named", func() error { return st.PutTurnPlans(ctx, []TurnPlan{{SessionID: "s-a", TurnID: "t", Plan: "plus"}}) }},
		{"a session of a relay", exec(`INSERT OR REPLACE INTO sessions(session_id,model_provider) VALUES('s-a','relay')`)},
		{"a provider corrected", func() error { return st.PutModelProvider(ctx, "s-a", "openai") }},
		{"tokens corrected", exec(`UPDATE usage_events SET total_tokens=6 WHERE id='a'`)},
		{"an event moved away", exec(`UPDATE OR IGNORE usage_events SET usage_at=usage_at+7200 WHERE id='a'`)},
		{"an event moved back", exec(`UPDATE OR IGNORE usage_events SET usage_at=usage_at-7200 WHERE id='a'`)},
		{"an event deleted", exec(`DELETE FROM usage_events WHERE id='a'`)},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		got := revision()
		if got <= last {
			t.Errorf("%s left the revision at %d", step.name, got)
		}
		last = got
	}
	if err := st.ResetHistorical(ctx); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got < last {
		t.Errorf("a rebuild took the revision back from %d to %d", last, got)
	}
}

// Times are kept to the second, so an end within a second includes it.
func TestUntilWithinASecondIncludesIt(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	at := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	if _, err := st.InsertEvent(ctx, model.UsageEvent{ID: "a", SessionID: "s", Timestamp: at.Add(200 * time.Millisecond), Model: "gpt-6-astra",
		Usage: model.TokenUsage{Input: 5, Total: 5}, Provenance: model.ProvenanceSessionJSONL}, ""); err != nil {
		t.Fatal(err)
	}
	for until, want := range map[time.Time]int64{at: 0, at.Add(500 * time.Millisecond): 5, at.Add(time.Second): 5} {
		got, err := st.Summary(ctx, model.Filter{Since: at.Add(-time.Hour), Until: until})
		if err != nil || got.GrandTotal != want {
			t.Errorf("until %v: %d, %v, want %d", until, got.GrandTotal, err, want)
		}
	}
	// The two sides of any moment have each event once.
	for since, want := range map[time.Time]int64{at: 5, at.Add(500 * time.Millisecond): 0} {
		got, err := st.Summary(ctx, model.Filter{Since: since})
		if err != nil || got.GrandTotal != want {
			t.Errorf("since %v: %d, %v, want %d", since, got.GrandTotal, err, want)
		}
	}
}

// An event without a time belongs to no hour, whatever the zone; one an
// earlier version put in an hour is corrected when the ledger opens.
func TestEventWithoutATimeHasNoHour(t *testing.T) {
	t.Setenv("TOKEN_USAGE_TIMEZONE", "Asia/Taipei")
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.InsertEvent(ctx, model.UsageEvent{ID: "a", SessionID: "s", Model: "gpt-6-astra",
		Usage: model.TokenUsage{Input: 5, Total: 5}, Provenance: model.ProvenanceSessionJSONL}, ""); err != nil {
		t.Fatal(err)
	}
	hour := func() (value int64) {
		t.Helper()
		if err := st.db.QueryRow(`SELECT hour_start FROM usage_events WHERE id='a'`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if got := hour(); got != 0 {
		t.Fatalf("hour = %d", got)
	}
	if _, err := st.db.Exec(`UPDATE usage_events SET hour_start=-62135596800; DELETE FROM meta WHERE key='timeless_hours'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got := hour(); got != 0 {
		t.Fatalf("hour after opening again = %d", got)
	}
}
