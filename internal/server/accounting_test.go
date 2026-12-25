package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
)

func TestSessionCacheSeesAnotherWriterAndPricingChanges(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	a, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	overrides := map[string]pricing.Override{"custom": {AliasOf: "gpt-5.4"}}
	s := testServer(t, &Server{Store: a, LoadPricingOverrides: func() (map[string]pricing.Override, error) { return overrides, nil }})
	insert := func(id, modelName string, n int64) {
		t.Helper()
		_, err := b.InsertEvent(ctx, model.UsageEvent{ID: id, SessionID: "mixed", Model: modelName, Timestamp: time.Now(), Usage: model.TokenUsage{Input: n, Total: n}, Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact}, "fixture")
		if err != nil {
			t.Fatal(err)
		}
	}
	handler := s.Handler()
	get := func() (row store.SessionRow, estimate pricing.Estimate) {
		t.Helper()
		var priced sessionEstimate
		for path, item := range map[string]any{"sessions": &row, "session-estimates": &priced} {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/"+path+"?q=gpt-5.4", nil))
			var payload struct {
				Items []json.RawMessage `json:"items"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || w.Code != 200 || len(payload.Items) != 1 {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
			}
			if err := json.Unmarshal(payload.Items[0], item); err != nil {
				t.Fatal(err)
			}
		}
		return row, priced.Estimate
	}
	insert("one", "gpt-5.4", 100)
	if first, _ := get(); first.Usage.Total != 100 {
		t.Fatal(first)
	}
	insert("two", "custom", 200)
	second, cost := get()
	if second.Usage.Total != 300 || cost.PricedTokens != 300 {
		t.Fatalf("search/cache scope mismatch: %+v %+v", second, cost)
	}
	overrides["custom"] = pricing.Override{AliasOf: "gpt-5.5"}
	if _, repriced := get(); repriced.USD == cost.USD {
		t.Fatal("external pricing update reused old estimate")
	}
}

func TestTaskTreeTotalsFiltersCyclesAndMissingParents(t *testing.T) {
	rows := []store.SessionRow{}
	for id, total := range map[string]int64{"root": 100, "child": 30, "grandchild": 20, "orphan": 7, "cycle-a": 3, "cycle-b": 4} {
		rows = append(rows, store.SessionRow{SessionInfo: model.SessionInfo{SessionID: id}, Usage: model.TokenUsage{Input: total, Total: total}})
	}
	meta := map[string]model.SessionInfo{
		"root": {SessionID: "root"}, "child": {SessionID: "child", ParentSessionID: "root", ForkedFromID: "unrelated"}, "grandchild": {SessionID: "grandchild", ParentSessionID: "child"},
		"orphan": {SessionID: "orphan", ParentSessionID: "missing"}, "cycle-a": {SessionID: "cycle-a", ParentSessionID: "cycle-b"}, "cycle-b": {SessionID: "cycle-b", ParentSessionID: "cycle-a"},
	}
	nodes, _, roots := buildTaskTree(rows, meta)
	if nodes["root"].SubtreeUsage.Total != 150 || len(roots) != 3 {
		t.Fatalf("tree: %+v roots=%v", nodes["root"], roots)
	}
	var total int64
	for _, id := range roots {
		total += nodes[id].SubtreeUsage.Total
	}
	if total != 164 {
		t.Fatalf("duplicated tree accounting: %d", total)
	}
	if nodes["orphan"].RelationshipStatus != "missing_parent" {
		t.Fatal("orphan was hidden")
	}
	filtered := []store.SessionRow{{SessionInfo: model.SessionInfo{SessionID: "grandchild"}, Usage: model.TokenUsage{Total: 20}}}
	nodes, _, _ = buildTaskTree(filtered, meta)
	if !nodes["root"].ContextOnly || nodes["root"].Usage.Total != 0 || nodes["root"].SubtreeUsage.Total != 20 {
		t.Fatal("ancestor leaked unfiltered usage")
	}
}

func TestMeasurementDayUsesDSTAndFractionalOffsets(t *testing.T) {
	for _, tc := range []struct {
		zone, date, start string
		hours             int
	}{
		{"America/New_York", "2026-03-08", "2026-03-08T05:00:00Z", 23},
		{"America/New_York", "2026-11-01", "2026-11-01T04:00:00Z", 25},
		{"Asia/Kathmandu", "2026-09-08", "2026-09-07T18:15:00Z", 24},
	} {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		w := makeHourWindow(tc.date, loc, time.Now(), false)
		if w.Start.Format(time.RFC3339) != tc.start || w.Hours != tc.hours {
			t.Fatalf("%s: %+v", tc.zone, w)
		}
	}
}

// With every source shown, a node kept only for its filtered child prices to
// zero, as it does with Codex alone.
func TestSessionTreeContextNodeReadsZeroForEverySource(t *testing.T) {
	ctx := context.Background()
	srv, _ := ledgerTestServer(t)
	at := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	for id, when := range map[string]time.Time{"root": at.AddDate(0, 0, -10), "child": at} {
		if err := srv.Store.UpsertSession(ctx, model.SessionInfo{SessionID: id}); err != nil {
			t.Fatal(err)
		}
		if _, err := srv.Store.InsertEvent(ctx, model.UsageEvent{ID: id + "-1", SessionID: id, Model: "gpt-5.4", Timestamp: when,
			Usage: model.TokenUsage{Input: 10, Total: 10}, Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact}, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	if err := srv.Store.PutRelationship(ctx, "child", "root", ""); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"codex", "all"} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/session-tree?provider="+provider+"&since=2026-11-01&until=2026-11-05", nil))
		var body struct {
			Items []taskNode `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
			t.Fatalf("%s: %d %s", provider, w.Code, w.Body.String())
		}
		found := false
		for _, item := range body.Items {
			if item.SessionID == "root" {
				found = true
				if !item.ContextOnly || item.Estimate.USD != "0.000000000" {
					t.Errorf("%s: root = %+v", provider, item)
				}
			}
		}
		if !found {
			t.Fatalf("%s: no root in %s", provider, w.Body.String())
		}
	}
}
