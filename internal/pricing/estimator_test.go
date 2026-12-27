package pricing

import (
	"math"
	"testing"
	"time"

	"tokenusage/internal/model"
)

// Each category is priced at its own rate, the cached and written parts of the
// input not at the input's too, and in Fast mode at the model's multiple.
func TestEvaluatePricesCategoriesOnce(t *testing.T) {
	for _, tt := range []struct {
		name           string
		standard, fast int64
	}{
		{"gpt-6-astra", 13450000, 33625000},
		{"gpt-5.6-sol", 7225000, 18062500},
		{"gpt-6-sol", 2690000, 6725000},
		{"gpt-6.1-sol", 2670000, 6675000},
		{"gpt-6-luna", 134500, 336250},
	} {
		for tier, want := range map[string]int64{"default": tt.standard, "fast": tt.fast} {
			event := model.UsageEvent{Model: tt.name, ServiceMode: model.ModeFromTier(tier, "jsonl_turn_context"),
				Usage: model.TokenUsage{Input: 1000, CachedInput: 200, CacheWriteInput: 100, Output: 100, ReasoningOutput: 50, Total: 1100}}
			got, err := evaluate(event, false, nil)
			if err != nil || got.nano != want || got.priced != 1100 || got.unpriced != 0 || len(got.reasons) != 0 || got.usage != event.Usage {
				t.Errorf("%s %s: %+v, %v; want %d", tt.name, tier, got, err, want)
			}
		}
	}
}

// A long context costs twice as much for all input and half as much again for
// the output, before any multiple, where the model has prices for it.
func TestEvaluatePricesLongContexts(t *testing.T) {
	usage := model.TokenUsage{Input: 300_000, CachedInput: 200_000, CacheWriteInput: 50_000, Output: 1000, Total: 301_000}
	custom := map[string]Override{
		"mine":  {InputUSDPerMillion: "5", CachedInputUSDPerMillion: "0.5", CacheWriteInputUSDPerMillion: "6.25", OutputUSDPerMillion: "30"},
		"alias": {AliasOf: "gpt-5.6-sol"},
	}
	for _, tt := range []struct {
		name, tier  string
		short, long int64
	}{
		{"gpt-5.6-sol", "default", 692_500_000, 1_370_000_000},
		{"alias", "default", 692_500_000, 1_370_000_000},
		{"gpt-5.6-sol", "fast", 1_731_250_000, 3_425_000_000},
		{"gpt-6.3-astra", "default", 1_020_000_000, 2_020_000_000},
		{"mine", "default", 692_500_000, 692_500_000},
		{autoReview, "default", 0, 0},
	} {
		for long, want := range map[bool]int64{false: tt.short, true: tt.long} {
			got, err := evaluate(model.UsageEvent{Model: tt.name, Usage: usage, ServiceMode: model.ModeFromTier(tt.tier, "test")}, long, custom)
			if err != nil || got.nano != want || got.priced != 301_000 || len(got.reasons) != 0 {
				t.Errorf("%s %s long=%v: %+v, %v; want %d", tt.name, tt.tier, long, got, err, want)
			}
		}
	}
	mini := model.UsageEvent{Model: "gpt-5.4-mini", Usage: model.TokenUsage{Input: 300_000, Total: 300_000}}
	if got, err := evaluate(mini, true, nil); err != nil || got.nano != 225_000_000 {
		t.Errorf("a model without long prices: %+v, %v", got, err)
	}
	for _, entry := range builtInCatalog {
		rate, _ := newRate(entry)
		if long := rate.longContext(); entry.LongContext && long.Output*2 != rate.Output*3 {
			t.Errorf("%s: the long output price %d is not exact", entry.Model, long.Output)
		}
	}
}

func TestMultipleRoundsHalfUp(t *testing.T) {
	for _, tt := range []struct{ base, want int64 }{{0, 0}, {1, 3}, {2, 5}, {3, 8}, {1000001, 2500003}} {
		if got, err := (multiple{5, 2}).of(tt.base); err != nil || got != tt.want {
			t.Errorf("%d: %d, %v; want %d", tt.base, got, err, tt.want)
		}
	}
}

func TestEvaluateRejectsCostOverflow(t *testing.T) {
	if _, err := evaluate(model.UsageEvent{Model: "gpt-5.6-sol", Usage: model.TokenUsage{Input: 1 << 62, Total: 1 << 62}}, false, nil); err == nil {
		t.Fatal("expected overflow error")
	}
}

func TestEvaluateReportsSpecificUnpricedReasons(t *testing.T) {
	tests := []struct {
		name   string
		event  model.UsageEvent
		reason string
		priced int64
		missed int64
	}{
		{
			name:   "unknown model",
			event:  model.UsageEvent{Model: "internal-review", Confidence: model.ConfidenceExact, Usage: model.TokenUsage{Input: 80, Output: 20, Total: 100}},
			reason: "unknown_model", missed: 100,
		},
		{
			name:   "total only fallback",
			event:  model.UsageEvent{Model: "gpt-5.6-sol", Usage: model.TokenUsage{Total: 100}},
			reason: "missing_token_categories", missed: 100,
		},
		{
			name:   "contradictory fields",
			event:  model.UsageEvent{Model: "gpt-5.6-sol", Confidence: model.ConfidenceExact, Usage: model.TokenUsage{Input: 10, CachedInput: 11, Output: 2, Total: 12}},
			reason: "invalid_token_categories", missed: 12,
		},
		{
			name:   "unpublished cache write rate",
			event:  model.UsageEvent{Model: "gpt-5.5", Confidence: model.ConfidenceExact, Usage: model.TokenUsage{Input: 10, CacheWriteInput: 4, Output: 2, Total: 12}},
			reason: "cache_write_rate_missing", priced: 8, missed: 4,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			evaluated, err := evaluate(test.event, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			if evaluated.priced != test.priced || evaluated.unpriced != test.missed || len(evaluated.reasons) != 1 || evaluated.reasons[0].Kind != test.reason {
				t.Fatalf("unexpected result: %#v", evaluated)
			}
		})
	}
}

func TestBuilderBucketsByLocalNaturalDayAndSortsModels(t *testing.T) {
	previousLocal := time.Local
	time.Local = time.FixedZone("test", 8*60*60)
	t.Cleanup(func() { time.Local = previousLocal })

	builder := NewBuilder(nil, time.Local)
	events := []model.UsageEvent{
		{Timestamp: time.Date(2026, 7, 30, 16, 30, 0, 0, time.UTC), Model: "gpt-5.6-luna", Confidence: model.ConfidenceExact, Usage: model.TokenUsage{Input: 100, Output: 20, Total: 120}},
		{Timestamp: time.Date(2026, 7, 31, 16, 30, 0, 0, time.UTC), Model: "gpt-5.6-sol", Confidence: model.ConfidenceExact, Usage: model.TokenUsage{Input: 200, Output: 20, Total: 220}},
	}
	for _, event := range events {
		if err := builder.Add(event, false); err != nil {
			t.Fatal(err)
		}
	}
	report := builder.Report()
	if len(report.Points) != 2 || report.Points[0].Date != "2026-07-31" || report.Points[1].Date != "2026-08-01" {
		t.Fatalf("unexpected local day buckets: %#v", report.Points)
	}
	if len(report.Models) != 2 || report.Models[0].Key != "gpt-5.6-sol" {
		t.Fatalf("unexpected model order: %#v", report.Models)
	}
}

func TestLargeFixedPointAccumulationRemainsExact(t *testing.T) {
	builder := NewBuilder(nil, time.Local)
	for index := 0; index < 1000; index++ {
		if err := builder.Add(model.UsageEvent{
			Model: "gpt-5.4-mini", Confidence: model.ConfidenceExact,
			Usage: model.TokenUsage{Input: 1_000_000_000, CachedInput: 500_000_000, Output: 100_000_000, Total: 1_100_000_000},
		}, false); err != nil {
			t.Fatal(err)
		}
	}
	estimate := builder.Report().Summary
	if estimate.USD != "862500.000000000" || estimate.PricedTokens != 1_100_000_000_000 || estimate.CoverageRatio != 1 {
		t.Fatalf("large accumulation lost precision: %#v", estimate)
	}
}

func TestTokenCategorySumOverflowIsRejected(t *testing.T) {
	_, err := evaluate(model.UsageEvent{
		Model: "gpt-5.6-sol", Confidence: model.ConfidenceExact,
		Usage: model.TokenUsage{Input: math.MaxInt64, Output: 1},
	}, false, nil)
	if err == nil {
		t.Fatal("expected token category overflow error")
	}
}

func TestFillDailyIncludesZeroDaysAndHonorsExclusiveUntil(t *testing.T) {
	previousLocal := time.Local
	time.Local = time.FixedZone("test", 8*60*60)
	t.Cleanup(func() { time.Local = previousLocal })

	report := Report{Points: []ReportPoint{{
		Date: "2026-07-30", Time: time.Date(2026, 7, 29, 16, 0, 0, 0, time.UTC),
		Usage: model.TokenUsage{Total: 10}, Estimate: Estimate{USD: "1.000000000"},
	}}}
	filled, err := FillDaily(
		report,
		time.Date(2026, 7, 29, 16, 0, 0, 0, time.UTC),
		time.Date(2026, 8, 1, 16, 0, 0, 0, time.UTC),
		time.Time{},
		time.Local,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(filled.Points) != 3 || filled.Points[0].Date != "2026-07-30" || filled.Points[1].Date != "2026-07-31" || filled.Points[2].Date != "2026-08-01" {
		t.Fatalf("unexpected filled points: %#v", filled.Points)
	}
	if filled.Points[1].Usage.Total != 0 || filled.Points[1].Estimate.USD != "0.000000000" {
		t.Fatalf("zero day is not empty: %#v", filled.Points[1])
	}
}

// Every daily point starts at its local midnight, with usage or without.
func TestDailyPointsStartAtLocalMidnight(t *testing.T) {
	loc := time.FixedZone("test", 8*60*60)
	b := NewBuilder(nil, loc)
	if err := b.Add(model.UsageEvent{Timestamp: time.Date(2026, 7, 30, 1, 0, 0, 0, time.UTC), Model: "gpt-5.4",
		Confidence: model.ConfidenceExact, Usage: model.TokenUsage{Input: 10, Total: 10}}, false); err != nil {
		t.Fatal(err)
	}
	filled, err := FillDaily(b.Report(), time.Date(2026, 7, 29, 16, 0, 0, 0, time.UTC), time.Date(2026, 7, 31, 16, 0, 0, 0, time.UTC), time.Time{}, loc)
	if err != nil {
		t.Fatal(err)
	}
	if len(filled.Points) != 2 || filled.Points[0].Usage.Total != 10 {
		t.Fatalf("points = %#v", filled.Points)
	}
	for _, point := range filled.Points {
		day, _ := time.ParseInLocation("2006-01-02", point.Date, loc)
		if !point.Time.Equal(day) || point.Time.Location() != time.UTC {
			t.Errorf("%s starts at %v", point.Date, point.Time)
		}
	}
}

func TestFastWeightedPricing(t *testing.T) {
	for _, tt := range []struct{ name, want string }{
		{"gpt-6-astra", "150.000000000"}, {"gpt-5.6-sol", "87.500000000"},
		{"gpt-6-sol", "30.000000000"}, {"gpt-6-luna", "1.500000000"},
		{"gpt-6.1-sol", "30.000000000"}, {"gpt-6.1-sol-2026-09-29", "30.000000000"},
		{"gpt-6.3-astra", "96.000000000"}, {"gpt-6.3-astra-2026-12-11", "96.000000000"}, {"gpt-6.1-terra", "15.000000000"},
		{"gpt-6.2-astra", "96.000000000"}, {"gpt-6.2-sol", "24.000000000"}, {"gpt-6.2-sol-2026-11-12", "24.000000000"},
		{"gpt-6-sol-2026-09-22", "30.000000000"}, {"gpt-6-luna-2026-09-22", "1.500000000"},
		{"gpt-5.6-terra", "35.000000000"}, {"gpt-5.6-luna", "3.500000000"},
		{"gpt-5.5", "87.500000000"}, {"gpt-5.6", "87.500000000"},
		{"gpt-5.5-2026-09-01", "87.500000000"}, {"gpt-5.4", "35.000000000"}, {"gpt-5.4-mini", "0.000000000"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBuilder(nil, time.Local)
			e := model.UsageEvent{Model: tt.name, ServiceMode: model.ModeFromTier("priority", "jsonl_turn_context"), Usage: model.TokenUsage{Input: 1000000, Output: 1000000, Total: 2000000}}
			if err := b.Add(e, false); err != nil {
				t.Fatal(err)
			}
			r := b.Report()
			if r.Summary.USD != tt.want {
				t.Fatalf("%+v", r.Summary)
			}
			if tt.name == "gpt-5.4-mini" && r.Summary.UnpricedTokens != 2000000 {
				t.Fatal("missing multiplier treated as free")
			}
		})
	}
	b := NewBuilder(nil, time.Local)
	base := NewBuilder(nil, time.Local)
	e := model.UsageEvent{Model: "gpt-6-astra", Usage: model.TokenUsage{Input: 1000000, CachedInput: 100000, CacheWriteInput: 100000, Output: 100000, Total: 1100000}}
	base.Add(e, false)
	b.Add(e, false)
	e.ServiceMode = model.ModeFromTier("priority", "diagnostic_turn_input")
	b.Add(e, false)
	r := b.Report()
	if r.Modes.Regular.Total != 1100000 || r.Modes.Fast.Total != 1100000 || r.Modes.Unknown.Total != 1100000 {
		t.Fatal(r.Modes)
	}
	if r.Summary.RegularModeUSD != base.Report().Summary.USD || r.Summary.FastModeUSD != "35.875000000" || r.Summary.USD != "50.225000000" {
		t.Fatalf("%+v", r.Summary)
	}
}

func TestFastAliasOverridesAndOverflow(t *testing.T) {
	b := NewBuilder(map[string]Override{"custom": {AliasOf: "gpt-6-astra"}}, time.Local)
	e := model.UsageEvent{Model: "custom", ServiceMode: model.ModeFromTier("fast", "test"), Usage: model.TokenUsage{Input: 1000000, Total: 1000000}}
	if err := b.Add(e, false); err != nil {
		t.Fatal(err)
	}
	if b.Report().Summary.USD != "25.000000000" {
		t.Fatal(b.Report())
	}
	e.Usage = model.TokenUsage{Input: math.MaxInt64 / 20000, Total: math.MaxInt64 / 20000}
	if err := b.Add(e, false); err == nil {
		t.Fatal("expected weighted overflow")
	}
	custom := NewBuilder(map[string]Override{"custom": {InputUSDPerMillion: "1", CachedInputUSDPerMillion: "0.1", CacheWriteInputUSDPerMillion: "1.25", OutputUSDPerMillion: "6"}}, time.Local)
	e.Usage = model.TokenUsage{Input: 1000000, Total: 1000000}
	if err := custom.Add(e, false); err != nil {
		t.Fatal(err)
	}
	r := custom.Report().Summary
	if r.USD != "0.000000000" || r.UnpricedTokens != 1000000 || len(r.Reasons) != 1 || r.Reasons[0].Kind != "fast_multiplier_missing" {
		t.Fatalf("custom price invented a Fast multiplier: %+v", r)
	}
	// A custom price for a name that auto-matches a built-in model is still
	// the user's own price, not that model's.
	relay := NewBuilder(map[string]Override{"relay/gpt-5.5": {InputUSDPerMillion: "1", CachedInputUSDPerMillion: "0.1", CacheWriteInputUSDPerMillion: "1.25", OutputUSDPerMillion: "6"}}, time.Local)
	e.Model = "relay/gpt-5.5"
	if err := relay.Add(e, false); err != nil {
		t.Fatal(err)
	}
	if r := relay.Report().Summary; r.USD != "0.000000000" || r.UnpricedTokens != 1000000 {
		t.Fatalf("custom relay price took the built-in Fast multiplier: %+v", r)
	}
}

func TestAutoReviewDefaultZeroPreservesUsage(t *testing.T) {
	for _, tier := range []string{"default", "fast"} {
		for _, usage := range []model.TokenUsage{
			{Input: 1000, CachedInput: 200, CacheWriteInput: 100, Output: 100, ReasoningOutput: 50, Total: 1100},
			{Total: 1100},
		} {
			b := NewBuilder(nil, time.Local)
			e := model.UsageEvent{Model: " CODEX-AUTO-REVIEW ", Usage: usage, ServiceMode: model.ModeFromTier(tier, "test")}
			if err := b.Add(e, false); err != nil {
				t.Fatal(err)
			}
			r := b.Report()
			if r.Summary.USD != "0.000000000" || r.Summary.PricedTokens != 1100 || r.Summary.UnpricedTokens != 0 || r.Summary.CoverageRatio != 1 || len(r.Summary.Reasons) != 0 {
				t.Fatalf("%s: %+v", tier, r.Summary)
			}
			if len(r.Models) != 1 || !r.Models[0].Usage.Equal(usage) {
				t.Fatalf("usage changed: %+v", r.Models)
			}
		}
	}
}

func TestAutoReviewExplicitOverrideStillWins(t *testing.T) {
	for _, override := range []Override{
		{AliasOf: "gpt-6.1-sol"},
		{InputUSDPerMillion: "2", CachedInputUSDPerMillion: "0.1", CacheWriteInputUSDPerMillion: "2.5", OutputUSDPerMillion: "10"},
	} {
		b := NewBuilder(map[string]Override{"codex-auto-review": override}, time.Local)
		if err := b.Add(model.UsageEvent{Model: "codex-auto-review", Usage: model.TokenUsage{Input: 1000000, Total: 1000000}}, false); err != nil {
			t.Fatal(err)
		}
		if got := b.Report().Summary; got.USD != "2.000000000" || got.UnpricedTokens != 0 {
			t.Fatalf("override lost: %+v", got)
		}
	}
}

func TestAutoReviewDoesNotHideInvalidUsageOrMakeMainModelFree(t *testing.T) {
	bad, err := evaluate(model.UsageEvent{Model: "codex-auto-review", Usage: model.TokenUsage{Input: 10, CachedInput: 11, Total: 10}}, false, nil)
	if err != nil || bad.unpriced != 10 || len(bad.reasons) != 1 || bad.reasons[0].Kind != "invalid_token_categories" {
		t.Fatalf("invalid usage hidden: %+v %v", bad, err)
	}
	main, err := evaluate(model.UsageEvent{Model: "gpt-6.1-sol", AgentType: "guardian", Usage: model.TokenUsage{Input: 1000000, Total: 1000000}}, false, nil)
	if err != nil || main.nano != 2000000000 {
		t.Fatalf("main model incorrectly free: %+v %v", main, err)
	}
}

// Ultrafast counts at its own multiple, which only some models have, and stays
// a part of what Fast mode costs.
func TestUltrafastPricing(t *testing.T) {
	for name, want := range map[string]string{
		"gpt-6.2-astra": "48.000000000", "gpt-6.2-sol": "12.000000000", "gpt-6.1-sol": "16.000000000", "gpt-6-astra": "80.000000000",
		"gpt-6.3-astra": "", "gpt-5.4": "",
	} {
		b := NewBuilder(nil, time.UTC)
		for _, tier := range []string{"ultrafast", "fast"} {
			if err := b.Add(model.UsageEvent{Model: name, ServiceMode: model.ModeFromTier(tier, "jsonl_turn_context"), Usage: model.TokenUsage{Input: 1_000_000, Total: 1_000_000}}, false); err != nil {
				t.Fatal(err)
			}
		}
		got := b.Report()
		if want == "" {
			if got.Summary.UltrafastModeUSD != "0.000000000" || got.Summary.UnpricedTokens != 1_000_000 || got.Summary.Reasons[0].Kind != "ultrafast_multiplier_missing" {
				t.Errorf("%s: %+v", name, got.Summary)
			}
			continue
		}
		if got.Summary.UltrafastModeUSD != want || got.Summary.FastModeUSD != got.Summary.USD || got.Summary.USD <= want && len(got.Summary.USD) == len(want) ||
			got.Summary.UnpricedTokens != 0 || got.Modes.Fast.Total != 2_000_000 || got.Modes.Ultrafast.Total != 1_000_000 {
			t.Errorf("%s: %+v %+v", name, got.Summary, got.Modes)
		}
	}
	// A free model stays free at any speed.
	b := NewBuilder(nil, time.UTC)
	if err := b.Add(model.UsageEvent{Model: autoReview, ServiceMode: model.ModeFromTier("ultrafast", "test"), Usage: model.TokenUsage{Input: 5, Total: 5}}, false); err != nil || b.Report().Summary.PricedTokens != 5 {
		t.Fatalf("%+v, %v", b.Report().Summary, err)
	}
}
