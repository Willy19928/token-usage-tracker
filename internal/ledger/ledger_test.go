package ledger

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
)

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func openClaudeFixture(t *testing.T, lines ...string) *Provider {
	t.Helper()
	home := t.TempDir()
	writeLines(t, filepath.Join(home, "projects", "demo", "session-a.jsonl"), lines...)
	p, err := OpenClaude(t.TempDir(), []string{home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	if err := p.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	return p
}

func claudeLine(id, request, timestamp, extra string) string {
	return `{"type":"assistant","sessionId":"s1","uuid":"u-` + id + `","requestId":"` + request + `","timestamp":"` + timestamp + `"` + extra +
		`,"message":{"id":"msg_` + id + `","model":"claude-opus-5-5","usage":{"input_tokens":10,"cache_read_input_tokens":1000,` +
		`"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":100},` +
		`"output_tokens":50,"output_tokens_details":{"thinking_tokens":20}}}}`
}

func TestClaudeDefaultsAndPricing(t *testing.T) {
	// No speed, region or tier fields: they default to standard / global.
	p := openClaudeFixture(t, claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""))
	entries := p.Entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	e := entries[0]
	want := model.TokenUsage{Input: 1110, CachedInput: 1000, CacheWriteInput: 100, Output: 50, ReasoningOutput: 20, Total: 1160}
	if e.Usage != want {
		t.Fatalf("usage = %+v, want %+v", e.Usage, want)
	}
	// 10×4 + 1000×0.2 + 50×20 + 100×8 USD per million = $0.00204.
	cost := e.Price.Nano
	if !e.Price.Priced || cost != 2_040_000 {
		t.Fatalf("price = %+v (nano %d)", e.Price, cost)
	}
}

func TestClaudeUnverifiedDateStaysUnpriced(t *testing.T) {
	p := openClaudeFixture(t, claudeLine("a", "req_a", "2026-09-01T00:00:00Z", ""))
	if e := p.Entries()[0]; e.Price.Priced || e.Price.ReasonKind != "unverified_rate" {
		t.Fatalf("price before the effective date = %+v", e.Price)
	}
}

func TestClaudeOverridesRepriceAndValidate(t *testing.T) {
	ctx := context.Background()
	p := openClaudeFixture(t, claudeLine("a", "req_a", "2026-09-01T00:00:00Z", ""))
	info, err := p.Pricing(ctx)
	if err != nil || len(info.Unpriced) != 1 || info.Unpriced[0].ReasonKind != "unverified_rate" || len(info.Catalog) == 0 || !info.Separate1h {
		t.Fatalf("pricing before override = %+v", info)
	}
	if err := p.SetOverrides(ctx, []DatedOverride{{Model: "claude-opus-5-5", ValidFrom: "2026-13-01"}}); err == nil {
		t.Fatal("invalid start date accepted")
	}
	for rate, valid := range map[float64]bool{0: true, .0001: true, 999999.9999: true, 1e6: true,
		.00001: false, 999999.99999: false, 1e6 + 1: false, -1: false, math.NaN(): false, math.Inf(1): false} {
		if err := p.SetOverrides(ctx, []DatedOverride{{Model: "claude-opus-5-5", ValidFrom: "2026-08-01", Output: rate}}); (err == nil) != valid {
			t.Errorf("rate %v: %v", rate, err)
		}
	}
	write1h := 8.0
	if err := p.SetOverrides(ctx, []DatedOverride{{Model: "claude-opus-5-5", ValidFrom: "2026-08-01",
		Input: 4, Output: 20, CacheRead: .2, CacheWrite: 5, CacheWrite1h: &write1h}}); err != nil {
		t.Fatal(err)
	}
	e := p.Entries()[0]
	// 10×4 + 1000×0.2 + 50×20 + 100×8 USD per million = $0.00204.
	if cost := e.Price.Nano; !e.Price.Priced || cost != 2_040_000 {
		t.Fatalf("price after override = %+v", e.Price)
	}
	if info, err := p.Pricing(ctx); err != nil || len(info.Unpriced) != 0 || len(info.Overrides) != 1 {
		t.Fatalf("pricing after override = %+v, %v", info, err)
	}
	// Rates that cannot be read are an error, never the built-in prices.
	if _, err := p.ledger.db.Exec(`UPDATE state SET payload='{' WHERE id='pricing-overrides'`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Pricing(ctx); err == nil {
		t.Fatal("unreadable overrides taken for none")
	}
	if err := p.Reload(ctx); err == nil || !p.Entries()[0].Price.Priced {
		t.Fatalf("requests repriced without the overrides: %v, %+v", err, p.Entries()[0].Price)
	}
}

func TestClaudeOtherModelsPricedAndSyntheticSkipped(t *testing.T) {
	fable := strings.Replace(claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""), "claude-opus-5-5", "claude-fable-5-1", 1)
	synthetic := strings.Replace(claudeLine("b", "req_b", "2026-10-01T00:00:01Z", ""), "claude-opus-5-5", "<synthetic>", 1)
	entries := openClaudeFixture(t, fable, synthetic).Entries()
	if len(entries) != 1 || entries[0].Model != "claude-fable-5-1" {
		t.Fatalf("entries = %+v", entries)
	}
	// 10×10 + 1000×0.25 + 50×50 + 100×20 USD per million = $0.00485.
	e := entries[0]
	cost := e.Price.Nano
	if !e.Price.Priced || cost != 4_850_000 {
		t.Fatalf("price = %+v (nano %d)", e.Price, cost)
	}
}

func TestClaudeDeduplicatesRepeatedBlocksAndSidechainReplays(t *testing.T) {
	p := openClaudeFixture(t,
		claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""),
		claudeLine("a", "req_a", "2026-10-01T00:00:01Z", ""),
		claudeLine("a", "req_a", "2026-10-01T00:00:02Z", `,"isSidechain":true`),
		claudeLine("b", "req_b", "2026-10-01T00:01:00Z", ""),
	)
	if got := len(p.Entries()); got != 2 {
		t.Fatalf("entries = %d, want 2", got)
	}
}

func TestClaudeRescanIsIdempotent(t *testing.T) {
	p := openClaudeFixture(t, claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""))
	before, err := records(context.Background(), p.ledger.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, err := records(context.Background(), p.ledger.db)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 || len(after) != 1 || before[0].Payload != after[0].Payload {
		t.Fatalf("rescan changed the ledger:\n%v\n%v", before, after)
	}
}

func TestClaudeKeepsHistoryWhenSourceIsDeleted(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "projects", "demo", "session-a.jsonl")
	writeLines(t, file, claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""))
	p, err := OpenClaude(t.TempDir(), []string{home})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := p.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(p.Entries()) != 1 {
		t.Fatal("deleting the source removed saved usage")
	}
}

func openAntigravityFixture(t *testing.T, lines ...string) *Provider {
	t.Helper()
	home := t.TempDir()
	writeLines(t, filepath.Join(home, "antigravity", "brain", "conv-1", ".system_generated", "logs", "transcript.jsonl"), lines...)
	p, err := OpenAntigravity(t.TempDir(), home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	if err := p.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAntigravityTranscriptCounters(t *testing.T) {
	p := openAntigravityFixture(t,
		"{\"type\":\"USER_SETTINGS_CHANGE\",\"content\":\"The user changed setting `Model Selection` from A to Gemini 3.1 Pro (High).\",\"created_at\":\"2026-10-01T00:00:00Z\"}",
		`{"type":"USER_INPUT","content":"hi","created_at":"2026-10-01T00:00:01Z"}`,
		`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-10-01T00:00:02Z","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":200,"content":"ok"}`,
	)
	entries := p.Entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	e := entries[0]
	if e.Model != "gemini-3.1-pro" || e.Precision != "recorded" || e.TokenSource != "transcript-counters" {
		t.Fatalf("entry = %+v", e)
	}
	if e.Usage.Total != 5200 || e.Usage.CachedInput != 4000 {
		t.Fatalf("usage = %+v", e.Usage)
	}
	// 1000×2 + 4000×0.2 + 200×12 USD per million.
	if cost := e.Price.Nano; !e.Price.Priced || cost != 5_200_000 {
		t.Fatalf("price = %+v", e.Price)
	}
}

func TestAntigravityTextEstimate(t *testing.T) {
	p := openAntigravityFixture(t,
		`{"type":"USER_INPUT","content":"12345678","created_at":"2026-10-01T00:00:00Z"}`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-10-01T00:00:01Z","content":"中文abcd","thinking":"abcdefgh"}`,
	)
	e := p.Entries()[0]
	// Context: "12345678" = 2 tokens. Output: 2 CJK + ceil(4/4) = 3. Thinking: 2.
	if e.Precision != "estimated" || e.Usage.Input != 2 || e.Usage.Output != 5 || e.Usage.ReasoningOutput != 2 {
		t.Fatalf("estimate = %+v", e)
	}
	if e.Model != canonicalModel("antigravity-unknown") {
		t.Fatalf("model = %q", e.Model)
	}
}

func TestAntigravityPricesSonnet46(t *testing.T) {
	name := canonicalModel(normalizeAGModel("Claude Sonnet 4.6 (Thinking)"))
	record := AntigravityRecord{Model: name, Totals: totals{Input: 1000, Cached: 2000, Output: 100, Total: 3100}}
	price := priceAntigravity(record, mustDate("2026-10-01T00:00:00Z"), nil, time.UTC)
	// 1000×3 + 2000×0.3 + 100×15 USD per million = $0.0051.
	if cost := price.Nano; name != "claude-sonnet-4-6" || !price.Priced || cost != 5_100_000 {
		t.Fatalf("model %q price %+v", name, price)
	}
}

// Antigravity serves the Claude models at Anthropic's own rates.
func TestAntigravityPricesClaude56(t *testing.T) {
	for label, want := range map[string]int64{"Claude Opus 5.6 (Thinking)": 4000 + 5000 + 2000, "Claude Sonnet 5.6": 2000 + 2500 + 1000} {
		record := AntigravityRecord{Model: normalizeAGModel(label), Totals: totals{Input: 1000, CacheCreation: 1000, Output: 100, Total: 2100}}
		price := priceAntigravity(record, mustDate("2026-12-24T00:00:00Z"), nil, time.UTC)
		if cost := price.Nano; !price.Priced || cost != want*1000 {
			t.Errorf("%s: %+v", label, price)
		}
	}
}

func TestAntigravityRoutingModelNeedsExplicitChoice(t *testing.T) {
	reported := "gemini-pro-default"
	record := AntigravityRecord{Model: "gemini-3.1-pro", ReportedModel: &reported, Totals: totals{Input: 10, Total: 10}}
	if price := priceAntigravity(record, mustDate("2026-10-01T00:00:00Z"), nil, time.UTC); price.Priced || price.ReasonKind != "ambiguous_routing_model" {
		t.Fatalf("price = %+v", price)
	}
	selected := "Gemini 3.1 Pro (High)"
	record.SelectedModel = &selected
	if price := priceAntigravity(record, mustDate("2026-10-01T00:00:00Z"), nil, time.UTC); !price.Priced {
		t.Fatalf("explicit choice should be priced: %+v", price)
	}
}

func TestProtoUsageStats(t *testing.T) {
	// field 1 (model code) = 1322, 2 (input) = 100, 3 (total output) = 30,
	// 5 (cache read) = 400, 9 (thinking) = 10, 10 (response) = 20, 11 = "r1".
	buf := []byte{0x08, 0xaa, 0x0a, 0x10, 100, 0x18, 30, 0x28, 0x90, 0x03, 0x48, 10, 0x50, 20, 0x5a, 2, 'r', '1'}
	usage, err := agUsageStats(buf)
	if err != nil || usage == nil {
		t.Fatalf("usage = %v, err = %v", usage, err)
	}
	if *usage.ModelCode != 1322 || usage.Uncached != 100 || usage.Cached != 400 || usage.Reasoning != 10 ||
		usage.TextOutput != 20 || usage.OutputSplit != "split" || *usage.ResponseID != "r1" {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestJSStringifyKeepsOrderAndNumberFormat(t *testing.T) {
	value, err := parseJS([]byte(`{"b":1.50,"a":[1e21,1e-7,0.000001,"é<"],"c":null}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := value.stringify(), `{"b":1.5,"a":[1e+21,1e-7,0.000001,"é<"],"c":null}`; got != want {
		t.Fatalf("stringify = %s, want %s", got, want)
	}
	var missing jsValue
	if missing.truthy() {
		t.Fatal("a missing field must be falsy")
	}
}

func TestModelNormalization(t *testing.T) {
	for in, want := range map[string]string{
		"Gemini 3.1 Pro (High)":     "gemini-3.1-pro",
		"Gemini 3.8 Flash Tiered":   "gemini-3.8-flash",
		"Claude Opus 5.5 Thinking":  "claude-opus-5.5",
		"Gemini 4 Hydrogen (XHigh)": "gemini-4-hydrogen",
		"Gemini 4 Carbon (High)":    "gemini-4-carbon",
		"gemini-4-argon-s":          "gemini-4-argon",
		"gemini-4-argon-trial":      "gemini-4-argon",
		"Gemini Helium (XHigh)":     "gemini-helium",
		"gemini-4-helium-s":         "gemini-4-helium",
		"gemini-pro-default":        "gemini-pro-default",
		"Mystery":                   "antigravity-mystery",
	} {
		if got := normalizeAGModel(in); got != want {
			t.Errorf("normalizeAGModel(%q) = %q, want %q", in, got, want)
		}
	}
	for _, check := range []struct {
		model, at     string
		input, output float64
	}{
		{"gemini-4-carbon", "2026-11-10T08:00:00Z", 2, 10},
		{"gemini-4-carbon", "2026-12-01T00:00:00Z", 4, 20},
		{"gemini-4-hydrogen", "2026-11-12T08:00:00Z", 1.5, 7.5},
		{"gemini-helium", "2026-12-18T08:00:00Z", 1.5, 7.5},
	} {
		at, _ := time.Parse(time.RFC3339, check.at)
		rate := antigravityRules.rate(check.model, at, 0)
		if rate == nil || rate.Input != check.input || rate.Output != check.output {
			t.Errorf("rate(%s, %s) = %+v", check.model, check.at, rate)
		}
	}
	if rate := antigravityRules.rate("gemini-4-hydrogen", time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC), 0); rate != nil {
		t.Errorf("gemini-4-hydrogen priced before release: %+v", rate)
	}
	if rate := antigravityRules.rate("gemini-helium", time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), 0); rate != nil {
		t.Errorf("gemini-helium priced before release: %+v", rate)
	}
	// The served ID resolves to the picker's name when a saved step is read.
	if got := agCanonical("gemini-4-helium"); got != "gemini-helium" {
		t.Errorf("agCanonical = %q", got)
	}
	if got := canonicalModel("claude-opus-5.5"); got != "claude-opus-5-5" {
		t.Errorf("canonicalModel = %q", got)
	}
	if got := claudeCanonical("claude-sonnet-5.5-20261007"); got != "claude-sonnet-5-5" {
		t.Errorf("claudeCanonical = %q", got)
	}
	if got := claudeCanonical("claude-mythos-5.2"); got != "claude-mythos-5-2" {
		t.Errorf("claudeCanonical = %q", got)
	}
}

func TestSelectFiltersBySourceAndDate(t *testing.T) {
	p := openClaudeFixture(t,
		claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""),
		claudeLine("b", "req_b", "2026-10-02T00:00:00Z", ""),
	)
	loc := time.FixedZone("UTC+8", 8*3600)
	if got := len(p.Select(model.Filter{SinceDate: "2026-10-02"}, loc)); got != 1 {
		t.Fatalf("since filter = %d", got)
	}
	if got := len(p.Select(model.Filter{Source: "Codex Desktop"}, loc)); got != 0 {
		t.Fatalf("source filter = %d", got)
	}
	if got := len(p.Select(model.Filter{Project: "/any"}, loc)); got != 0 {
		t.Fatalf("project filter = %d", got)
	}
	encoded, _ := json.Marshal(Summary(p.Select(model.Filter{}, loc)))
	if !strings.Contains(string(encoded), `"event_count":2`) {
		t.Fatalf("summary = %s", encoded)
	}
}

// A search finds a conversation by its ID however either is spelled.
func TestSearchIgnoresCase(t *testing.T) {
	p := &Provider{Label: "Antigravity", entries: []Entry{{ID: "a", Session: "Conv-AB12"}, {ID: "b", Session: "other"}}}
	for _, search := range []string{"conv-ab", "CONV-AB", "Conv-AB12"} {
		if got := p.Select(model.Filter{Search: search}, time.UTC); len(got) != 1 || got[0].ID != "a" {
			t.Errorf("%s finds %+v", search, got)
		}
	}
}

func TestAntigravityOrchestratorPricesEachStepAsItsModel(t *testing.T) {
	p := openAntigravityFixture(t,
		"{\"type\":\"USER_SETTINGS_CHANGE\",\"content\":\"The user changed setting `Model Selection` from A to Orchestrator (Argon).\",\"created_at\":\"2026-11-14T00:00:00Z\"}",
		`{"type":"USER_INPUT","content":"hi","created_at":"2026-11-14T00:00:01Z"}`,
		`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-11-14T00:00:02Z","input_tokens":1000,"output_tokens":100,"content":"ok"}`,
	)
	entries := p.Entries()
	if len(entries) != 1 || entries[0].Model != "gemini-4-argon" || !entries[0].Price.Priced {
		t.Fatalf("entries = %+v", entries)
	}
	for _, c := range []struct{ model, planner, reported, want string }{
		{"antigravity-orchestrator", "gemini-4-argon", "gemini-pro-orchestrator-g1-pro", "gemini-4-argon"},
		{"antigravity-orchestrator", "gemini-4-carbon", "gemini-pro-orchestrator-g1-pro", "gemini-4-carbon"},
		{"gemini-flash", "gemini-4-argon", "gemini-flash-worker-agy", "gemini-4-hydrogen"},
		{"gemini-flash", "", "gemini-flash-worker-agy", "gemini-flash"},
		{"gemini-4-argon", "", "gemini-4-argon-s", "gemini-4-argon"},
	} {
		if got := agStepModel(c.model, c.planner, c.reported); got != c.want {
			t.Errorf("agStepModel(%q, %q, %q) = %q, want %q", c.model, c.planner, c.reported, got, c.want)
		}
	}
	// The steps of one Orchestrator conversation, as Antigravity records them.
	planner := ""
	for _, step := range []struct{ selected, reported, want string }{
		{"Orchestrator (Argon)", "gemini-pro-orchestrator-g1-pro", "gemini-4-argon"},
		{"Gemini Flash", "gemini-flash-worker-agy", "gemini-4-hydrogen"},
		{"Gemini Flash", "gemini-flash-worker-agy", "gemini-4-hydrogen"},
		{"Orchestrator (Argon)", "gemini-pro-orchestrator-g1-pro", "gemini-4-argon"},
		{"Gemini 4 Argon (High)", "gemini-4-argon-s", "gemini-4-argon"},
		{"Gemini 3.8 Flash (High)", "gemini-3.8-flash-n", "gemini-3.8-flash"},
	} {
		planner = agNextPlanner(planner, step.selected, step.reported)
		if got := canonicalModel(agStepModel(normalizeAGModel(step.selected), planner, step.reported)); got != canonicalModel(step.want) {
			t.Errorf("step %+v: model %q", step, got)
		}
	}
	for label, want := range map[string]string{"Orchestrator (Carbon)": "gemini-4-carbon", "Orchestrator (Argon)": "gemini-4-argon",
		"Orchestrator (Neon)": "gemini-4-neon", "Gemini 4 Argon (High)": ""} {
		if got := agOrchestratorPlanner(label); got != want {
			t.Errorf("agOrchestratorPlanner(%q) = %q, want %q", label, got, want)
		}
	}
}

// Gemini 4 Neon is priced from its launch on 2026-11-18, at every thinking level.
func TestAntigravityGemini4NeonPricedFromLaunch(t *testing.T) {
	p := openAntigravityFixture(t,
		"{\"type\":\"USER_SETTINGS_CHANGE\",\"content\":\"The user changed setting `Model Selection` from A to Gemini 4 Neon (Extra High).\",\"created_at\":\"2026-11-17T00:00:00Z\"}",
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-11-17T23:00:00Z","input_tokens":1000,"output_tokens":100,"content":"ok"}`,
		`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-11-18T01:00:00Z","input_tokens":1000000,"cache_read_tokens":1000000,"output_tokens":1000000,"content":"ok"}`,
	)
	entries := p.Entries()
	if len(entries) != 2 || entries[0].Model != "gemini-4-neon" || entries[1].Model != "gemini-4-neon" {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].Price.Priced || entries[0].Price.ReasonKind != "unverified_rate" {
		t.Fatalf("before launch = %+v", entries[0].Price)
	}
	price := entries[1].Price
	if !price.Priced || price.Nano != usdNano(1000000, 3)+usdNano(1000000, .15)+usdNano(1000000, 15) {
		t.Fatalf("after launch = %+v", price)
	}
	for _, name := range []string{"Gemini 4 Neon (Low)", "Gemini 4 Neon (XHigh)", "gemini-4-neon-high", "gemini-4-neon-xhigh", "gemini-4-neon-s", "gemini-4-neon-trial"} {
		if got := normalizeAGModel(name); got != "gemini-4-neon" {
			t.Errorf("normalizeAGModel(%q) = %q", name, got)
		}
	}
}

// Opus 5.6 and Sonnet 5.6 cost what 5.5 does; only Opus has a fast mode.
func TestClaude56Priced(t *testing.T) {
	line := func(id, name, speed string) string {
		return `{"type":"assistant","sessionId":"s1","uuid":"u` + id + `","requestId":"req_` + id + `","timestamp":"2026-12-22T00:00:00Z",` +
			`"message":{"id":"msg_` + id + `","model":"` + name + `","usage":{"input_tokens":1000000,"cache_read_input_tokens":1000000,"output_tokens":1000000,` +
			`"cache_creation_input_tokens":0,"speed":"` + speed + `","inference_geo":"global"}}}`
	}
	p := openClaudeFixture(t, line("a", "claude-opus-5-6", "standard"), line("b", "claude-opus-5.6", "fast"),
		line("c", "claude-sonnet-5-6", "standard"), line("d", "claude-sonnet-5-6", "fast"))
	want := map[string]float64{"claude-opus-5-6 standard": 24.2, "claude-opus-5-6 fast": 48.4, "claude-sonnet-5-6 standard": 12.1, "claude-sonnet-5-6 fast": 0}
	entries := p.Entries()
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v", entries)
	}
	for _, e := range entries {
		price := e.Price
		total := price.Nano
		name := e.Model + " " + e.Mode
		if cost := want[name]; price.Priced != (cost > 0) || total != usdNano(1000000, cost) {
			t.Errorf("%s: %+v, want $%v", name, price, cost)
		}
	}
}

// Sonnet 5.5 launched on 2026-09-28, before Haiku 5.5.
func TestClaudeSonnet55PricedFromLaunch(t *testing.T) {
	launch, before := mustDate("2026-09-28T00:00:00Z"), mustDate("2026-09-27T00:00:00Z")
	found := map[bool]bool{}
	for _, card := range claudeRateCards {
		if card.Model == "claude-sonnet-5-5" {
			found[!card.ValidFrom.After(launch)] = true
			if !card.ValidFrom.After(before) {
				t.Fatalf("Sonnet 5.5 priced before launch: %v", card.ValidFrom)
			}
		}
	}
	if !found[true] {
		t.Fatal("Sonnet 5.5 not priced from its launch day")
	}
}

// Some entries report zeros at the top level and the request's usage only in
// its "message" iteration.
func TestClaudeZeroTopLevelUsesMessageIterations(t *testing.T) {
	line := `{"type":"assistant","sessionId":"s1","uuid":"u-z","requestId":"req_z","timestamp":"2026-10-01T00:00:00Z",` +
		`"message":{"id":"msg_z","model":"claude-opus-5-5","usage":{"input_tokens":0,"cache_read_input_tokens":0,` +
		`"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":100},` +
		`"output_tokens":0,"output_tokens_details":{"thinking_tokens":20},"service_tier":"standard",` +
		`"iterations":[{"type":"message","input_tokens":10,"output_tokens":50,"cache_read_input_tokens":1000,` +
		`"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":100}}]}}}`
	p := openClaudeFixture(t, line)
	entries := p.Entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	want := model.TokenUsage{Input: 1110, CachedInput: 1000, CacheWriteInput: 100, Output: 50, ReasoningOutput: 20, Total: 1160}
	if entries[0].Usage != want || !entries[0].Price.Priced {
		t.Fatalf("entry = %+v, want usage %+v", entries[0], want)
	}
}

func TestGemini4CacheWritesPricedFromTheirStartDate(t *testing.T) {
	record := func(name string) AntigravityRecord {
		return AntigravityRecord{Model: name, Totals: totals{CacheCreation: 1000000, Total: 1000000}}
	}
	before := time.Date(2027, 1, 11, 12, 0, 0, 0, time.UTC)
	after := time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC)
	for name, write := range map[string]float64{"gemini-4-argon": 5, "gemini-4-carbon": 5, "gemini-4-neon": 3.75, "gemini-4-hydrogen": 1.875, "gemini-helium": 1.875} {
		if p := priceAntigravity(record(name), before, nil, time.UTC); p.Priced || p.ReasonKind != "cache_write_rate_missing" {
			t.Errorf("%s cache writes before 2027-01-12 = %+v", name, p)
		}
		p := priceAntigravity(record(name), after, nil, time.UTC)
		if !p.Priced || p.Nano != usdNano(1000000, write) {
			t.Errorf("%s cache writes from 2027-01-12 = %+v, want %v per 1M", name, p, write)
		}
	}
}

// A step that names no choice reports only the served model ID. Rows saved
// with that ID are never parsed again, so they resolve when loaded.
func TestAntigravitySavedServedIDLoadsAsItsModel(t *testing.T) {
	ctx := context.Background()
	p := openAntigravityHome(t, t.TempDir())
	record := AntigravityRecord{Line: 1, Timestamp: "2026-12-19T00:00:00Z", Model: "gemini-4-helium", Precision: "recorded",
		TokenSource: "steps-metadata", Session: "s1", Totals: totals{Input: 1000, Output: 100, Total: 1100}}
	payload, err := marshalJS(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ledger.db.ExecContext(ctx, `INSERT INTO records(id,payload) VALUES(?,?)`, record.key(), payload); err != nil {
		t.Fatal(err)
	}
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	e := p.Entries()[0]
	if e.Model != "gemini-helium" || !e.Price.Priced || e.Price.Nano != usdNano(1000, 1.5)+usdNano(100, 7.5) {
		t.Fatalf("entry = %+v", e)
	}
	// A custom rate saved for the model's name prices the row too.
	if err := p.SetOverrides(ctx, []DatedOverride{{Model: "gemini-helium", ValidFrom: "2026-12-01", Input: 2, Output: 8}}); err != nil {
		t.Fatal(err)
	}
	if e := p.Entries()[0]; !e.Price.Priced || e.Price.Nano != usdNano(1000, 2)+usdNano(100, 8) {
		t.Fatalf("entry with custom rate = %+v", e)
	}
}

// A custom rate entered for the name the dashboard shows (lowercase) applies
// to a model reported with capital letters.
func TestClaudeCustomRateMatchesCapitalizedModel(t *testing.T) {
	ctx := context.Background()
	line := strings.Replace(claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""), "claude-opus-5-5", "GLM-4.6", 1)
	p := openClaudeFixture(t, line)
	write1h := 8.0
	if err := p.SetOverrides(ctx, []DatedOverride{{Model: "glm-4.6", ValidFrom: "2026-09-01",
		Input: 4, Output: 20, CacheRead: .2, CacheWrite: 5, CacheWrite1h: &write1h}}); err != nil {
		t.Fatal(err)
	}
	e := p.Entries()[0]
	// 10×4 + 1000×0.2 + 50×20 + 100×8 USD per million = $0.00204.
	if cost := e.Price.Nano; e.Model != "glm-4.6" || !e.Price.Priced || cost != 2_040_000 {
		t.Fatalf("entry = %+v", e)
	}
}

// Usage rebuilt from iterations that carry no 5m/1h split is kept, with the
// cache duration unknown, as top-level usage without a split is.
func TestClaudeIterationsWithoutCacheSplitKeepRequest(t *testing.T) {
	line := func(id, topSplit string) string {
		return `{"type":"assistant","sessionId":"s1","uuid":"u-` + id + `","requestId":"req_` + id + `","timestamp":"2026-10-01T00:00:00Z",` +
			`"message":{"id":"msg_` + id + `","model":"claude-opus-5-5","usage":{"input_tokens":0,"cache_read_input_tokens":0,` +
			`"cache_creation_input_tokens":0,` + topSplit + `"output_tokens":0,` +
			`"iterations":[{"type":"message","input_tokens":10,"output_tokens":50,"cache_read_input_tokens":1000,"cache_creation_input_tokens":100}]}}}`
	}
	p := openClaudeFixture(t, line("a", ""), line("b", `"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},`))
	entries := p.Entries()
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	want := model.TokenUsage{Input: 1110, CachedInput: 1000, CacheWriteInput: 100, Output: 50, Total: 1160}
	for _, e := range entries {
		if e.Usage != want || e.Price.ReasonKind != "cache_duration_unknown" {
			t.Errorf("entry = %+v, want usage %+v", e, want)
		}
	}
}

// Only a count of searches is one.
func TestClaudeWebSearchCount(t *testing.T) {
	for value, want := range map[string]int64{"3": 3, "-3": 0, "1.5": 0, "1e300": 0, `"3"`: 0, "null": 0} {
		line := strings.Replace(claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""), `"output_tokens":50,`, `"output_tokens":50,"server_tool_use":{"web_search_requests":`+value+`},`, 1)
		path := filepath.Join(t.TempDir(), "session.jsonl")
		writeLines(t, path, line)
		records, invalid, read := readClaudeTranscript(path)
		if len(records) != 1 || invalid != 0 || !read || records[0].WebSearch != want {
			t.Fatalf("%s: %+v, %d invalid", value, records, invalid)
		}
	}
}

// A conversation can be a link to a file elsewhere, and is read once however
// its folder is spelled.
func TestLinkedConversationsAreFound(t *testing.T) {
	dir := t.TempDir()
	kept := filepath.Join(dir, "kept")
	writeLines(t, kept, "{}")
	home, gemini := filepath.Join(dir, "claude"), filepath.Join(dir, "gemini")
	for _, link := range []string{filepath.Join(home, "projects", "demo", "linked.jsonl"), filepath.Join(gemini, "antigravity", "conversations", "linked.db")} {
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(kept, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	var r claudeRead
	if files := r.findTranscripts([]string{home, home + string(filepath.Separator)}); len(files) != 1 {
		t.Fatalf("transcripts %v", files)
	}
	if sources := listAntigravitySources(gemini); len(sources) != 1 || sources[0].ID != "linked" {
		t.Fatalf("conversations %+v", sources)
	}
}
