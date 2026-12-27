package ledger

import (
	"context"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
)

func claudeModelLine(id, modelName string) string {
	return strings.Replace(claudeLine(id, "req_"+id, "2026-10-01T00:00:0"+id+"Z", ""), "claude-opus-5-5", modelName, 1)
}

func entryCost(e Entry) int64 {
	return e.Price.Nano
}

func entryOf(t *testing.T, p *Provider, modelName string) Entry {
	t.Helper()
	for _, e := range p.Entries() {
		if e.Model == canonicalModel(modelName) {
			return e
		}
	}
	t.Fatalf("no entry for %s", modelName)
	return Entry{}
}

func TestClaudeRelayNamesPriceAsTheBuiltInModel(t *testing.T) {
	p := openClaudeFixture(t,
		claudeModelLine("1", "claude-opus-5-5"),
		claudeModelLine("2", "relay/claude-opus-5.5:thinking"),
		claudeModelLine("3", "pool/auto-claude-opus-5-5"),
		claudeModelLine("4", "relay/claude-opus-5-5-preview"),
	)
	official := entryOf(t, p, "claude-opus-5-5")
	for _, name := range []string{"relay/claude-opus-5.5:thinking", "pool/auto-claude-opus-5-5"} {
		e := entryOf(t, p, name)
		if !e.Price.Priced || entryCost(e) != entryCost(official) || !e.API {
			t.Fatalf("%s = %+v api=%v, want the official cost %d", name, e.Price, e.API, entryCost(official))
		}
	}
	// Only a name that ends with a built-in model maps automatically.
	if e := entryOf(t, p, "relay/claude-opus-5-5-preview"); e.Price.Priced || e.Price.ReasonKind != "unverified_rate" {
		t.Fatalf("unknown variant = %+v", e.Price)
	}
	if official.API {
		t.Fatal("official model counted as API")
	}
	info, err := p.Pricing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, row := range info.AutoMapped {
		if row.Overridden || row.Requests != 1 {
			t.Fatalf("auto row = %+v", row)
		}
		got[row.Model] = row.Target
	}
	if len(got) != 2 || got["relay/claude-opus-5.5:thinking"] != "claude-opus-5-5" || got["pool/auto-claude-opus-5-5"] != "claude-opus-5-5" {
		t.Fatalf("auto mapped = %+v", info.AutoMapped)
	}
}

// The names of one model share its key, by which the page tells its cards.
func TestPricingTellsTheKeyOfEveryName(t *testing.T) {
	ctx := context.Background()
	p := openClaudeFixture(t, claudeModelLine("1", "relay/claude-opus-5-5"))
	if err := p.SetOverrides(ctx, []DatedOverride{{Model: "Relay/Claude-Opus-5-5-20261001", Unpriced: true}}); err != nil {
		t.Fatal(err)
	}
	info, err := p.Pricing(ctx)
	if err != nil || len(info.AutoMapped) != 1 || info.ModelKeys["relay/claude-opus-5-5-20261001"] != "relay/claude-opus-5-5" || info.ModelKeys["relay/claude-opus-5-5"] != "" {
		t.Fatalf("keys %v of %+v, %v", info.ModelKeys, info.AutoMapped, err)
	}
}

func TestClaudeManualMappingOverridesAutoMapping(t *testing.T) {
	ctx := context.Background()
	p := openClaudeFixture(t, claudeModelLine("1", "relay/claude-opus-5.5:thinking"), claudeModelLine("2", "claude-sonnet-5-5"))
	sonnet := entryOf(t, p, "claude-sonnet-5-5")
	if err := p.SetOverrides(ctx, []DatedOverride{{Model: "relay/claude-opus-5.5:thinking", AliasOf: "claude-sonnet-5-5"}}); err != nil {
		t.Fatal(err)
	}
	if e := entryOf(t, p, "relay/claude-opus-5.5:thinking"); !e.Price.Priced || entryCost(e) != entryCost(sonnet) {
		t.Fatalf("manual alias = %+v, want %d", e.Price, entryCost(sonnet))
	}
	if info, err := p.Pricing(ctx); err != nil || len(info.AutoMapped) != 1 || !info.AutoMapped[0].Overridden {
		t.Fatalf("auto rows after alias = %+v", info.AutoMapped)
	}
	if err := p.SetOverrides(ctx, []DatedOverride{{Model: "relay/claude-opus-5.5:thinking", Unpriced: true}}); err != nil {
		t.Fatal(err)
	}
	if e := entryOf(t, p, "relay/claude-opus-5.5:thinking"); e.Price.Priced || e.Price.ReasonKind != "manual_unpriced" {
		t.Fatalf("manual unpriced = %+v", e.Price)
	}
	// Removing the manual row restores the automatic mapping.
	if err := p.SetOverrides(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if e := entryOf(t, p, "relay/claude-opus-5.5:thinking"); !e.Price.Priced {
		t.Fatalf("restored mapping = %+v", e.Price)
	}
	for _, rows := range [][]DatedOverride{
		{{Model: "x", AliasOf: "claude-sonnet-5-5", Unpriced: true}},
		{{Model: "x", AliasOf: "not-a-model"}},
		{{Model: "claude-opus-5-5", AliasOf: "claude-sonnet-5-5"}},
		{{Model: "x", Unpriced: true}, {Model: "x", AliasOf: "claude-sonnet-5-5"}},
		{{Model: "x", Unpriced: true}, {Model: "x", ValidFrom: "2026-01-01", Input: 1}},
		{{Model: "x", ValidFrom: "2026-01-01", Input: 1}, {Model: "x", Unpriced: true}},
	} {
		if err := p.SetOverrides(ctx, rows); err == nil {
			t.Errorf("accepted %+v", rows)
		}
	}
}

func TestBillingFilterSplitsClaudeAPIRequests(t *testing.T) {
	p := openClaudeFixture(t, claudeModelLine("1", "claude-opus-5-5"), claudeModelLine("2", "relay/claude-opus-5.5:thinking"))
	loc := time.UTC
	if got := len(p.Select(model.Filter{}, loc)); got != 2 {
		t.Fatalf("all = %d", got)
	}
	if got := p.Select(model.Filter{Billing: "subscription"}, loc); len(got) != 1 || got[0].Model != "claude-opus-5-5" {
		t.Fatalf("official = %+v", got)
	}
	if got := p.Select(model.Filter{Billing: "api"}, loc); len(got) != 1 || got[0].Model != "relay/claude-opus-5.5:thinking" {
		t.Fatalf("relay = %+v", got)
	}
}

func TestAntigravityRelayNamesPriceAsTheBuiltInModel(t *testing.T) {
	at := mustDate("2026-11-20T00:00:00Z")
	record := func(name string) AntigravityRecord {
		return AntigravityRecord{Model: name, Totals: totals{Input: 1000, Output: 100, Total: 1100}}
	}
	official := priceAntigravity(record("gemini-4-neon"), at, nil, time.UTC)
	relayed := priceAntigravity(record("relay-gemini-4-neon"), at, nil, time.UTC)
	if !official.Priced || relayed != official {
		t.Fatalf("relay price = %+v, official = %+v", relayed, official)
	}
	if p := priceAntigravity(record("relay-gemini-4-neon"), at, []DatedOverride{{Model: "relay-gemini-4-neon", Unpriced: true}}, time.UTC); p.Priced || p.ReasonKind != "manual_unpriced" {
		t.Fatalf("manual unpriced = %+v", p)
	}
	hydrogen := priceAntigravity(record("gemini-4-hydrogen"), at, nil, time.UTC)
	if p := priceAntigravity(record("relay-gemini-4-neon"), at, []DatedOverride{{Model: "relay-gemini-4-neon", AliasOf: "gemini-4-hydrogen"}}, time.UTC); p != hydrogen {
		t.Fatalf("manual alias = %+v, want %+v", p, hydrogen)
	}
}

// A dated rate set in the pricing dialog starts on its day in the measurement
// time zone, as Codex's do.
func TestDatedOverrideStartsOnTheMeasurementDay(t *testing.T) {
	at := mustDate("2026-11-30T20:00:00Z")
	record := AntigravityRecord{Model: "glm-4.6", Totals: totals{Input: 1000, Output: 100, Total: 1100}}
	rows := []DatedOverride{{Model: "glm-4.6", ValidFrom: "2026-12-01", Input: 2, Output: 8}}
	if p := priceAntigravity(record, at, rows, time.FixedZone("UTC-5", -5*3600)); p.Priced {
		t.Fatalf("priced before its day: %+v", p)
	}
	if p := priceAntigravity(record, at, rows, time.FixedZone("UTC+8", 8*3600)); !p.Priced {
		t.Fatalf("not priced on its day: %+v", p)
	}
}

// Clocks going back repeat an hour's label; each hour is still its own point.
func TestRepeatedClockHoursStayApart(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	entries := []Entry{
		{Timestamp: mustDate("2026-11-01T05:30:00Z"), Usage: model.TokenUsage{Input: 1, Total: 1}},
		{Timestamp: mustDate("2026-11-01T06:30:00Z"), Usage: model.TokenUsage{Input: 2, Total: 2}},
	}
	points := Timeseries(entries, "hour", loc)
	if len(points) != 2 || points[0].Date != points[1].Date || points[0].Usage.Total != 1 || points[1].Usage.Total != 2 ||
		!points[1].Time.Equal(mustDate("2026-11-01T06:00:00Z")) {
		t.Fatalf("points = %+v", points)
	}
}

// The names of one model are one row of the pricing dialog, always the same
// one, with what all of them used.
func TestClaudePricingAddsUpNamesOfOneModel(t *testing.T) {
	p := openClaudeFixture(t, claudeModelLine("1", "relay/claude-opus-5-5-20261001"), claudeModelLine("2", "relay/claude-opus-5-5"),
		claudeModelLine("3", "claude-mystery-9-20261001"), claudeModelLine("4", "claude-mystery-9"))
	var tokens int64
	for _, e := range p.Entries() {
		tokens += e.Usage.Total
	}
	for range 20 {
		info, err := p.Pricing(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(info.AutoMapped) != 1 || info.AutoMapped[0].Model != "relay/claude-opus-5-5" || info.AutoMapped[0].Requests != 2 || info.AutoMapped[0].Tokens != tokens/2 {
			t.Fatalf("mapped = %+v", info.AutoMapped)
		}
		if len(info.Unpriced) != 1 || info.Unpriced[0].Model != "claude-mystery-9" || info.Unpriced[0].Requests != 2 || info.Unpriced[0].Tokens != tokens/2 {
			t.Fatalf("unpriced = %+v", info.Unpriced)
		}
	}
}

// Outside the dates of the user's own rates a model has its built-in ones; one
// without any is unpriced there, also when its name maps to a built-in model.
func TestRatesOutsideTheDatesOfCustomOnes(t *testing.T) {
	until := "2026-12-01"
	name, mapped := "claude-opus-5-5", "relay/claude-opus-5.5:thinking"
	rows := []DatedOverride{
		{Model: name, ValidFrom: "2026-11-01", ValidTo: &until, Input: 77},
		{Model: mapped, ValidFrom: "2026-11-01", ValidTo: &until, Input: 78},
	}
	at := func(day int) time.Time { return time.Date(2026, 11, day, 12, 0, 0, 0, time.UTC) }
	builtIn := claudeRules.rate(name, at(35), 0)
	if builtIn == nil {
		t.Fatal("no built-in rate")
	}
	for _, c := range []struct {
		name   string
		day    int
		input  float64
		reason string
	}{
		{name, 15, 77, ""}, {name, 35, builtIn.Input, ""},
		{mapped, 15, 78, ""}, {mapped, 35, 0, "unverified_rate"},
	} {
		rate, manual, none := claudeRules.rateFor(rows, c.name, at(c.day), time.UTC, 0)
		if none.ReasonKind != c.reason || (rate == nil) != (c.reason != "") || (manual != nil) != (c.day == 15) || (rate != nil && rate.Input != c.input) {
			t.Errorf("%s on day %d: rate %+v, own %v, %+v", c.name, c.day, rate, manual != nil, none)
		}
	}
}

// The clouds that serve Claude and Claude Code itself put parts around a
// model's name. It stays that model, and a cloud bills by the API.
func TestClaudeNamesOfOtherServices(t *testing.T) {
	for name, want := range map[string]struct {
		model string
		api   bool
	}{
		"claude-opus-4-5-20251101":                       {"claude-opus-4-5", false},
		"claude-opus-5-6[1m]":                            {"claude-opus-5-6", false},
		"Claude-Haiku-4.5":                               {"claude-haiku-4-5", false},
		"claude-sonnet-4-0":                              {"claude-sonnet-4", false},
		"claude-opus-4-20250514":                         {"claude-opus-4", false},
		"global.anthropic.claude-opus-4-5-20251101-v1:0": {"claude-opus-4-5", true},
		"us.anthropic.claude-opus-4-6-v1[1m]":            {"claude-opus-4-6", true},
		"anthropic.claude-opus-4-8":                      {"claude-opus-4-8", true},
		"claude-opus-4-5@20251101":                       {"claude-opus-4-5", true},
		"claude-sonnet-4-6@default":                      {"claude-sonnet-4-6", true},
		"relay/claude-opus-5-5":                          {"relay/claude-opus-5-5", true},
	} {
		if got := claudeCanonical(name); got != want.model {
			t.Errorf("%s is %s, want %s", name, got, want.model)
		}
		if got := claudeAPI(ClaudeRecord{Model: claudeCanonical(name), SelectedModel: name, ReportedModel: name}); got != want.api {
			t.Errorf("%s by the API: %v", name, got)
		}
		if _, how := claudeRules.resolve(nil, name); how != mapBuiltIn && how != mapAuto {
			t.Errorf("%s has no price: %s", name, how)
		}
	}
}

// A relay asked by its own name may answer with the official one, and the
// other way round.
func TestClaudeRelayIsToldByEitherName(t *testing.T) {
	at := func(id, requested, reported string) string {
		return strings.Replace(claudeModelLine(id, reported), `,"message"`, `,"requestedModel":"`+requested+`","message"`, 1)
	}
	p := openClaudeFixture(t, at("1", "relay/claude-opus-5-5", "claude-opus-5-5"), at("2", "claude-opus-5-5", "relay/claude-opus-5-5"),
		at("3", "claude-opus-5-5", "claude-opus-5-5"))
	if got := len(p.Select(model.Filter{Billing: "api"}, time.UTC)); got != 2 {
		t.Fatalf("%d requests by the API", got)
	}
	if got := p.Select(model.Filter{Billing: "subscription"}, time.UTC); len(got) != 1 || !strings.HasSuffix(got[0].Timestamp.Format(time.RFC3339), "03Z") {
		t.Fatalf("subscription %+v", got)
	}
}

// The model asked for counts by whatever name the provider has for it.
func TestClaudeRequestedModelByAProvidersName(t *testing.T) {
	at := func(id, requested, reported string) string {
		return strings.Replace(claudeModelLine(id, reported), `,"message"`, `,"requestedModel":"`+requested+`","message"`, 1)
	}
	p := openClaudeFixture(t, at("1", "us.anthropic.claude-opus-4-5-20251101-v1:0", "gateway"), at("2", "claude-opus-4-5@20251101", "gateway"),
		at("3", "relay-model", "claude-opus-4-5"))
	if got := len(p.Select(model.Filter{Model: "claude-opus-4-5"}, time.UTC)); got != 3 {
		t.Fatalf("%d requests: %+v", got, p.Entries())
	}
}

func TestClaudeModelsWithoutARegionArePriced(t *testing.T) {
	record := ClaudeRecord{Timestamp: "2025-12-01T00:00:00.000Z", Speed: "standard", Geo: "not_available", CacheDurationKnown: true, Cache1h: 100,
		Totals: totals{Input: 1000, Cached: 1000, CacheCreation: 200, Output: 100, Total: 2300}}
	for name, want := range map[string]int64{
		"claude-opus-4-5": 5_000_000 + 500_000 + 625_000 + 1_000_000 + 2_500_000, "claude-opus-4-1": 15_000_000 + 1_500_000 + 1_875_000 + 3_000_000 + 7_500_000,
		"claude-opus-4": 28_875_000, "claude-sonnet-4-5": 3_000_000 + 300_000 + 375_000 + 600_000 + 1_500_000, "claude-sonnet-4": 5_775_000,
	} {
		record.Model = name
		if got := priceClaude(record, nil, time.UTC); !got.Priced || got.Nano != want {
			t.Errorf("%s: %+v, want %d", name, got, want)
		}
	}
	record.Geo = "elsewhere"
	if got := priceClaude(record, nil, time.UTC); got.ReasonKind != "unknown_geo" {
		t.Errorf("%+v", got)
	}
}

func TestEarlierGeminiModelsArePriced(t *testing.T) {
	for _, tt := range []struct {
		name, day string
		want      int64
	}{
		{"gemini-3-flash-preview", "2026-01-01", 500_000 + 50_000 + 300_000},
		{"Gemini 3 Flash", "2026-01-01", 850_000},
		{"gemini-3.6-flash", "2026-08-12", 1_500_000 + 150_000 + 750_000},
		{"gemini-3.6-flash", "2026-08-13", 750_000 + 75_000 + 375_000},
		{"gemini-3.6-flash", "2027-01-01", 2_400_000},
		{"gemini-3.1-flash-lite", "2026-06-01", 250_000 + 25_000 + 150_000},
		{"gemini-2.5-flash-lite", "2026-06-01", 100_000 + 10_000 + 40_000},
	} {
		at, _ := time.Parse(time.DateOnly, tt.day)
		rate, _, none := antigravityRules.rateFor(nil, normalizeAGModel(tt.name), at, time.UTC, 2000)
		if rate == nil {
			t.Errorf("%s on %s: %+v", tt.name, tt.day, none)
		} else if got := rate.price(totals{Input: 1000, Cached: 1000, Output: 100}, 0); got.Nano != tt.want {
			t.Errorf("%s on %s: %d, want %d", tt.name, tt.day, got.Nano, tt.want)
		}
	}
	for _, name := range []string{"gemini-3.5-flash", "gemini-3.7-flash"} {
		if _, how := antigravityRules.resolve(nil, name); how != mapNone {
			t.Errorf("%s: %s", name, how)
		}
	}
}

// A model the user mapped before its rates were built in has its own now, and
// the other rows can still be saved.
func TestMappingOfAModelBuiltInSince(t *testing.T) {
	ctx := context.Background()
	p := openClaudeFixture(t, claudeModelLine("1", "claude-opus-4-1"), claudeModelLine("2", "other"))
	saved := []DatedOverride{{Model: "claude-opus-4-1-20250805", AliasOf: "claude-haiku-4-5"}, {Model: "Claude-Sonnet-4.5", Unpriced: true}, {Model: "other", AliasOf: "claude-haiku-4-5"}}
	if err := putState(ctx, p.ledger.db, "pricing-overrides", saved); err != nil {
		t.Fatal(err)
	}
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	opus, other := entryOf(t, p, "claude-opus-4-1"), entryOf(t, p, "other")
	if !opus.Price.Priced || !other.Price.Priced || opus.Price.Nano != 15*other.Price.Nano {
		t.Fatalf("opus %+v, other %+v", opus.Price, other.Price)
	}
	info, err := p.Pricing(ctx)
	if err != nil || len(info.Overrides) != 1 || info.Overrides[0].Model != "other" {
		t.Fatalf("%+v, %v", info.Overrides, err)
	}
	if err := p.SetOverrides(ctx, info.Overrides); err != nil {
		t.Fatal(err)
	}
}
