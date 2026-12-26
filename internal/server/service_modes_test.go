package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
)

func TestModeAPIPricesCacheAndExport(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, tier := range []string{"default", "priority", "ultrafast", ""} {
		_, err = st.InsertEvent(context.Background(), model.UsageEvent{ID: "e" + tier, SessionID: "s", TurnID: "t" + tier, Timestamp: time.Now(), Model: "gpt-6-astra", Usage: model.TokenUsage{Input: 1000000, Total: 1000000}, ServiceMode: model.ModeFromTier(tier, "jsonl_turn_context"), Provenance: model.ProvenanceSessionJSONL}, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	s := testServer(t, &Server{Store: st})
	h := s.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1"+path, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return w
	}
	for _, tt := range []struct{ query, want string }{{"", "125.000000000"}, {"?mode=fast", "105.000000000"}, {"?mode=fast_only", "25.000000000"},
		{"?mode=ultrafast", "80.000000000"}, {"?mode=regular", "20.000000000"}, {"?mode=unknown", "10.000000000"}} {
		var r pricing.Report
		json.Unmarshal(get("/api/v1/cost-estimate"+tt.query).Body.Bytes(), &r)
		if r.Summary.USD != tt.want {
			t.Fatalf("%s: %+v", tt.query, r)
		}
	}
	for _, tt := range []struct{ query, want string }{{"?mode=fast", "105.000000000"}, {"?mode=regular", "20.000000000"}, {"", "125.000000000"}, {"?mode=fast", "105.000000000"}} {
		var r struct {
			Items []struct {
				Estimate pricing.Estimate `json:"estimate"`
			} `json:"items"`
		}
		if err = json.Unmarshal(get("/api/v1/session-estimates"+tt.query).Body.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if len(r.Items) != 1 || r.Items[0].Estimate.USD != tt.want {
			t.Fatalf("%s %+v", tt.query, r)
		}
	}
	var events []model.UsageEvent
	json.Unmarshal(get("/api/v1/export?mode=fast_only").Body.Bytes(), &events)
	if len(events) != 1 || events[0].ServiceMode.ServiceMode != "fast" || events[0].ModeAssumed {
		t.Fatalf("export %+v", events)
	}
	csv := get("/api/v1/export?format=csv&mode=unknown").Body.String()
	if !strings.Contains(csv, "service_mode,service_tier,mode_source,mode_assumed") || !strings.Contains(csv, ",unknown,,jsonl_turn_context,true") {
		t.Fatal(csv)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/summary?mode=bogus", nil))
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
}
