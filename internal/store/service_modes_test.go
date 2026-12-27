package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
)

func TestServiceModeAggregatesFiltersAndPricing(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, mode := range []string{"default", "priority", "ultrafast", ""} {
		e := model.UsageEvent{ID: mode + "id", SessionID: "mixed", TurnID: mode, Model: "gpt-6-astra", Timestamp: time.Now(), Usage: model.TokenUsage{Input: 100, Output: 20, Total: 120}, Provenance: model.ProvenanceSessionJSONL, ServiceMode: model.ModeFromTier(mode, "jsonl_turn_context")}
		if _, err := st.InsertEvent(ctx, e, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		mode                                     string
		total, regular, fast, ultrafast, unknown int64
	}{{"", 480, 240, 240, 120, 120}, {"regular", 240, 240, 0, 0, 120}, {"fast", 240, 0, 240, 120, 0},
		{"fast_only", 120, 0, 120, 0, 0}, {"ultrafast", 120, 0, 120, 120, 0}, {"unknown", 120, 120, 0, 0, 120}} {
		f := model.Filter{Mode: tt.mode}
		s, err := st.Summary(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		if s.Usage.Total != tt.total || s.Modes.Regular.Total != tt.regular || s.Modes.Fast.Total != tt.fast || s.Modes.Ultrafast.Total != tt.ultrafast || s.Modes.Unknown.Total != tt.unknown {
			t.Fatalf("%s: %+v", tt.mode, s)
		}
		points, err := st.Timeseries(ctx, f, "hour")
		if err != nil || len(points) != 1 || points[0].Modes != s.Modes {
			t.Fatalf("points %+v %v", points, err)
		}
		items, err := st.Breakdown(ctx, f, "model")
		if err != nil || len(items) != 1 || items[0].Modes != s.Modes {
			t.Fatalf("breakdown %+v %v", items, err)
		}
		sessions, err := st.Sessions(ctx, f)
		if err != nil || len(sessions) != 1 || sessions[0].Modes != s.Modes {
			t.Fatalf("sessions %+v %v", sessions, err)
		}
		raw := pricing.NewBuilder(nil, time.Local)
		agg := pricing.NewBuilder(nil, time.Local)
		sess := pricing.NewBuilder(nil, time.Local)
		if err := st.WalkEvents(ctx, f, addRequest(raw)); err != nil {
			t.Fatal(err)
		}
		if err := st.WalkPricingAggregates(ctx, f, agg.Add); err != nil {
			t.Fatal(err)
		}
		if err := st.WalkSessionPricingAggregates(ctx, f, []string{"mixed"}, sess.Add); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(raw.Report().Summary, agg.Report().Summary) || !reflect.DeepEqual(raw.Report().Summary, sess.Report().Summary) {
			t.Fatalf("pricing aggregation lost mode: raw=%+v agg=%+v sess=%+v", raw.Report().Summary, agg.Report().Summary, sess.Report().Summary)
		}
	}
}

func TestFastPricingKeepsEventBoundaries(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, id := range []string{"a", "b", "c"} {
		_, err := st.InsertEvent(ctx, model.UsageEvent{ID: id, SessionID: "s", Timestamp: time.Now(), Model: "internal-luna", Usage: model.TokenUsage{Input: 1, Total: 1}, ServiceMode: model.ModeFromTier("fast", "test"), Provenance: model.ProvenanceSessionJSONL}, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	overrides := map[string]pricing.Override{"internal-luna": {AliasOf: "gpt-5.6-luna"}}
	count, b := 0, (*pricing.Builder)(nil)
	add := func(event model.UsageEvent, long bool) error {
		count++
		return b.Add(event, long)
	}
	for _, walk := range []func() error{
		func() error {
			return st.WalkEvents(ctx, model.Filter{}, func(event model.UsageEvent) error { return add(event, false) })
		},
		func() error { return st.WalkPricingAggregates(ctx, model.Filter{}, add) },
		func() error { return st.WalkSessionPricingAggregates(ctx, model.Filter{}, []string{"s"}, add) },
	} {
		count, b = 0, pricing.NewBuilder(overrides, time.Local)
		if err := walk(); err != nil {
			t.Fatal(err)
		}
		if count != 3 || b.Report().Summary.USD != "0.000001500" {
			t.Fatalf("event boundaries changed by aggregation: count=%d %+v", count, b.Report().Summary)
		}
	}
}

func TestTurnModeReachesEventsUnderNonASCIIHome(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	home := filepath.Join(t.TempDir(), "Ärger", ".codex")
	e := model.UsageEvent{ID: "e1", SessionID: "s", TurnID: "t", CodexHome: home, Timestamp: time.Now(),
		Usage: model.TokenUsage{Input: 100, Total: 100}, Provenance: model.ProvenanceSessionJSONL}
	if _, err := st.InsertEvent(ctx, e, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.PutTurnModes(ctx, []TurnMode{{Home: home, SessionID: "s", TurnID: "t", Mode: model.ModeFromTier("priority", "jsonl_turn_context")}}); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := st.db.QueryRow(`SELECT service_mode FROM usage_events WHERE id='e1'`).Scan(&mode); err != nil || mode != "fast" {
		t.Fatalf("service_mode = %q, %v", mode, err)
	}
}
