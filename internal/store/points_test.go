package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"tokenusage/internal/model"
)

// What the ledger has of a session is told with what a cut-off window left out,
// and a state without a request is not one that was counted.
func TestWhatTheLedgerHasOfASession(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := time.Date(2026, 11, 20, 1, 0, 0, 0, time.UTC)
	state := model.TokenUsage{Input: 90, CachedInput: 40, Output: 10, ReasoningOutput: 5, Total: 100}
	last := model.TokenUsage{Input: 25, CachedInput: 10, Output: 5, Total: 30}
	for i, id := range []string{"jsonl:a", "jsonl-trimmed:b", "jsonl:c", "jsonl:d"} {
		event := model.UsageEvent{ID: id, Timestamp: start.Add(time.Duration(i) * time.Minute), SessionID: "s", TurnID: "t", Segment: int64(i), Provenance: model.ProvenanceSessionJSONL, Usage: last}
		if _, err := st.InsertEvent(ctx, event, "p"); err != nil {
			t.Fatal(err)
		}
	}
	for _, request := range []model.TokenUsage{last, {}} {
		if err := st.RecordSessionPoint(ctx, "s", state, request); err != nil {
			t.Fatal(err)
		}
	}
	evidence, err := st.SessionEvidence(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{EventEvidence("jsonl:a"), EventEvidence("jsonl-trimmed:b"), TurnEvidence("t"), RequestEvidence(state, last)} {
		if _, ok := evidence[want]; !ok {
			t.Errorf("%s is not told: %v", want, evidence)
		}
	}
	for request, want := range map[model.TokenUsage]bool{last: true, {}: false, state: false} {
		if known, err := st.SessionSnapshotKnown(ctx, "s", state, request); err != nil || known != want {
			t.Errorf("a request of %+v was counted: %v, %v", request, known, err)
		}
	}
	if requests, err := st.CountedRequests(ctx, "s"); err != nil || !slices.Equal(requests, []CountedRequest{{state, last}}) {
		t.Errorf("the requests counted are %+v, %v", requests, err)
	}
	// The second an event is in is not before itself.
	events, err := st.EventsBefore(ctx, "s", start.Add(3*time.Minute+time.Second/2), 2)
	if want := []CountedEvent{{"jsonl:c", "t", 2, last}, {"jsonl-trimmed:b", "t", 1, last}}; err != nil || !slices.Equal(events, want) {
		t.Errorf("the last events are %+v, %v; want %+v", events, err, want)
	}
}
