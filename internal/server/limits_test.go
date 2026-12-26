package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/ledger"
	"tokenusage/internal/limits"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

func TestLimitsAPIFoldsSharedQuotasAndTogglesClaude(t *testing.T) {
	st, err := limits.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	reset := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	for _, o := range []limits.Observation{
		{Provider: limits.Antigravity, Account: "a", Key: "claude-opus-5-5:300", Label: "Claude Opus 5.5", WindowMinutes: 300, UsedPercent: 40, ResetsAt: reset},
		{Provider: limits.Antigravity, Account: "a", Key: "gpt-oss-120b:300", Label: "GPT-OSS 120B", WindowMinutes: 300, UsedPercent: 40, ResetsAt: reset.Add(20 * time.Second)},
		{Provider: limits.Antigravity, Account: "a", Key: "gemini-4-argon:10080", Label: "Gemini 4 Argon", WindowMinutes: 10080, UsedPercent: 70, ResetsAt: reset.Add(-200 * time.Hour)},
		// Untouched: current only, never a window or a chart point.
		{Provider: limits.Antigravity, Account: "a", Key: "gemini-3-flash:300", Label: "Gemini 3 Flash", WindowMinutes: 300, UsedPercent: 0, ResetsAt: reset.Add(time.Hour)},
	} {
		o.ObservedAt = time.Now()
		if err := st.Observe(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	enabled := false
	s := testServer(t, &Server{
		Limits:            &limits.Manager{Store: st},
		ClaudeUsageAPI:    func() bool { return enabled },
		SetClaudeUsageAPI: func(value bool) error { enabled = value; return nil },
	})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=antigravity", nil))
	var body limitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if len(body.Windows) != 2 || strings.Join(body.Windows[0].Labels, ",") != "Claude Opus 5.5,GPT-OSS 120B" ||
		!body.Windows[0].Active || body.Windows[1].Active || body.Status.State != limits.StateIdle {
		t.Fatalf("windows = %+v", body)
	}
	if !body.Windows[1].StartsAt.Equal(body.Windows[1].ResetsAt.Add(-7 * 24 * time.Hour)) {
		t.Fatalf("weekly start = %v", body.Windows[1].StartsAt)
	}
	// The reset weekly pool stays at 0% with no window in progress until the
	// next reading; the untouched pool is there too.
	if len(body.Current) != 3 || strings.Join(body.Current[0].Labels, ",") != "Gemini 4 Argon" || body.Current[0].LastPercent != 0 ||
		body.Current[0].Active || body.Current[0].Tokens != nil || strings.Join(body.Current[2].Labels, ",") != "Gemini 3 Flash" {
		t.Fatalf("current = %+v", body.Current)
	}
	// Untouched summary groups report the same sliding reset but stay apart.
	for _, key := range []string{"gemini-5h", "3p-5h"} {
		if err := st.Observe(ctx, limits.Observation{Provider: limits.Antigravity, Account: "b", Key: key, Label: key,
			WindowMinutes: 300, UsedPercent: 0, ResetsAt: reset, ObservedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=antigravity", nil))
	body = limitsResponse{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Current) != 5 {
		t.Fatalf("summary groups were folded: %s", w.Body.String())
	}
	// A removed account leaves current until a newer reading, and can be returned.
	hide := func(account string, hidden bool) {
		t.Helper()
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "http://127.0.0.1:43189/api/v1/limits/hidden",
			strings.NewReader(fmt.Sprintf(`{"provider":"antigravity","account":%q,"hidden":%t}`, account, hidden))))
		if w.Code != 200 {
			t.Fatalf("hide %s: %d %s", account, w.Code, w.Body.String())
		}
	}
	current := func() (map[string]int, map[string]bool) {
		t.Helper()
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=antigravity", nil))
		var body limitsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		counts, hidden := map[string]int{}, map[string]bool{}
		for _, window := range body.Current {
			counts[window.Account]++
		}
		for _, account := range body.Accounts {
			hidden[account.ID] = account.Hidden
		}
		return counts, hidden
	}
	if err := st.RecordAccount(ctx, limits.Antigravity, "", limits.Account{ID: "b", Email: "b@example.test"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	hide("b", true)
	if counts, hidden := current(); counts["b"] != 0 || counts["a"] != 3 || !hidden["b"] {
		t.Fatalf("after hiding b: %v %v", counts, hidden)
	}
	hide("b", false)
	if counts, hidden := current(); counts["b"] != 2 || hidden["b"] {
		t.Fatalf("after showing b: %v %v", counts, hidden)
	}
	hide("b", true)
	// Newer than the removal, and later than the chart range below however
	// slowly the test runs.
	if err := st.Observe(ctx, limits.Observation{Provider: limits.Antigravity, Account: "b", Key: "gemini-5h", Label: "gemini-5h",
		WindowMinutes: 300, UsedPercent: 3, ResetsAt: reset, ObservedAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if counts, hidden := current(); counts["b"] != 2 || hidden["b"] {
		t.Fatalf("a newer reading did not return b: %v %v", counts, hidden)
	}
	// Unidentified accounts never appear in current.
	if err := st.Observe(ctx, limits.Observation{Provider: limits.Codex, Account: limits.HistoryPrefix + "team:1", Key: "codex:10080",
		WindowMinutes: 10080, UsedPercent: 100, ResetsAt: reset, ObservedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=codex", nil))
	if !strings.Contains(w.Body.String(), `"current":[]`) || !strings.Contains(w.Body.String(), `"unknown":true`) {
		t.Fatalf("codex response = %s", w.Body.String())
	}
	// A provider with no readings lists no windows, not null.
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=claude", nil))
	if !strings.Contains(w.Body.String(), `"windows":[]`) {
		t.Fatalf("claude response = %s", w.Body.String())
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits/series?days=30", nil))
	var series struct {
		Series []limitSeries `json:"series"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &series); err != nil || len(series.Series) != 4 || len(series.Series[0].Points) != 1 {
		t.Fatalf("series = %d %s", w.Code, w.Body.String())
	}
	for _, tc := range []struct {
		method, path, body, origin string
		code                       int
	}{
		{"GET", "/api/v1/limits?provider=nope", "", "", 400},
		{"POST", "/api/v1/limits/claude", `{"enabled":true}`, "https://evil.example", 403},
		{"POST", "/api/v1/limits/claude", `{}`, "", 400},
		{"GET", "/api/v1/limits/claude", "", "", 405},
		{"POST", "/api/v1/limits/claude", `{"enabled":true}`, "", 200},
	} {
		r := httptest.NewRequest(tc.method, "http://127.0.0.1:43189"+tc.path, strings.NewReader(tc.body))
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	if !enabled {
		t.Fatal("claude polling was not enabled")
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=claude", nil))
	if !strings.Contains(w.Body.String(), `"claude_enabled":true`) {
		t.Fatalf("claude response = %s", w.Body.String())
	}
	// Claude's and Codex's limits are each their own quota, even when two read
	// the same and reset together.
	for _, o := range []limits.Observation{
		{Provider: limits.Claude, Account: "c", Key: "seven_day", WindowMinutes: 10080, UsedPercent: 12, ResetsAt: reset},
		{Provider: limits.Claude, Account: "c", Key: "weekly_scoped:fable", WindowMinutes: 10080, UsedPercent: 12, ResetsAt: reset},
		{Provider: limits.Codex, Account: "d", Key: "codex:10080", WindowMinutes: 10080, UsedPercent: 30, ResetsAt: reset},
		{Provider: limits.Codex, Account: "d", Key: "codex_other:10080", WindowMinutes: 10080, UsedPercent: 30, ResetsAt: reset},
	} {
		o.ObservedAt = time.Now()
		if err := st.Observe(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	for _, provider := range []string{limits.Claude, limits.Codex} {
		w = httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider="+provider, nil))
		body = limitsResponse{}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Current) != 2 ||
			len(body.Current[0].Keys) != 1 || len(body.Current[1].Keys) != 1 {
			t.Fatalf("%s limits were folded: %s", provider, w.Body.String())
		}
		for _, window := range body.Windows {
			if len(window.Keys) != 1 {
				t.Fatalf("%s windows were folded: %s", provider, w.Body.String())
			}
		}
	}
}

func TestLimitWindowsCarryTokensAndCost(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	ctx := context.Background()
	now := time.Now()
	for _, tier := range []string{"default", "priority"} {
		if _, err := data.InsertEvent(ctx, model.UsageEvent{ID: "e" + tier, SessionID: "s", TurnID: "t" + tier, Timestamp: now.Add(-time.Hour),
			Model: "gpt-6-astra", Usage: model.TokenUsage{Input: 1000000, Total: 1000000}, ServiceMode: model.ModeFromTier(tier, "jsonl_turn_context"),
			Provenance: model.ProvenanceSessionJSONL, CodexHome: "h"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	// An API request in the account's own minutes never uses its limits.
	if _, err := data.InsertEvent(ctx, model.UsageEvent{ID: "api", SessionID: "s", TurnID: "tapi", Timestamp: now.Add(-time.Hour),
		Model: "gpt-6-astra", Usage: model.TokenUsage{Input: 700000, Total: 700000}, Provenance: model.ProvenanceSessionJSONL, CodexHome: "h"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := data.PutTurnPlans(ctx, []store.TurnPlan{{SessionID: "s", TurnID: "tdefault", Plan: "pro"},
		{SessionID: "s", TurnID: "tpriority", Plan: "pro"}, {SessionID: "s", TurnID: "tapi"}}); err != nil {
		t.Fatal(err)
	}
	// Another account's usage in the same window is not this account's, nor
	// is usage in another Codex home signed in to another account at the
	// same minute.
	for _, other := range []model.UsageEvent{
		{ID: "other", SessionID: "s2", TurnID: "t", Timestamp: now.Add(-30 * time.Minute), CodexHome: "h"},
		{ID: "other-home", SessionID: "s3", TurnID: "t", Timestamp: now.Add(-time.Hour), CodexHome: "h2"},
	} {
		other.Model, other.Usage, other.Provenance = "gpt-6-astra", model.TokenUsage{Input: 500000, Total: 500000}, model.ProvenanceSessionJSONL
		if _, err := data.InsertEvent(ctx, other, ""); err != nil {
			t.Fatal(err)
		}
	}
	limitsDir := t.TempDir()
	st, err := limits.Open(limitsDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// The Codex collector records which account each request's usage belongs to.
	raw, err := sql.Open("sqlite", filepath.Join(limitsDir, "limits.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO codex_usage_accounts(home,at,account) VALUES('h',?,'a'),('h',?,'b'),('h2',?,'b')`,
		now.Add(-time.Hour).Unix()/60*60, now.Add(-30*time.Minute).Unix()/60*60, now.Add(-time.Hour).Unix()/60*60); err != nil {
		t.Fatal(err)
	}
	if err := st.Observe(ctx, limits.Observation{Provider: limits.Codex, Account: "a", Key: "codex:300", WindowMinutes: 300,
		UsedPercent: 40, ResetsAt: now.Add(3 * time.Hour), ObservedAt: now}); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, &Server{Store: data, Limits: &limits.Manager{Store: st}})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=codex", nil))
	var body limitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Current) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	// Priced like the dashboard: Fast mode at its credit multiplier.
	current := body.Current[0]
	if current.Tokens == nil || *current.Tokens != 2000000 || current.Estimate == nil || current.Estimate.USD != "35.000000000" {
		t.Fatalf("current = %s", w.Body.String())
	}
}

func TestLimitSeriesCustomRange(t *testing.T) {
	st, err := limits.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	day := func(d int) time.Time { return time.Date(2026, 10, d, 12, 0, 0, 0, time.Local) }
	for _, d := range []int{3, 10, 20} {
		if err := st.Observe(ctx, limits.Observation{Provider: limits.Claude, Account: "a", Key: "seven_day", WindowMinutes: 10080,
			UsedPercent: float64(d), ResetsAt: day(d).Add(48 * time.Hour), ObservedAt: day(d)}); err != nil {
			t.Fatal(err)
		}
	}
	s := testServer(t, &Server{Limits: &limits.Manager{Store: st}})
	get := func(query string) (int, string) {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits/series?"+query, nil))
		return w.Code, w.Body.String()
	}
	code, body := get("since=2026-10-05&until=2026-10-15")
	var series struct {
		Series []limitSeries `json:"series"`
	}
	if err := json.Unmarshal([]byte(body), &series); err != nil || code != 200 || len(series.Series) != 1 ||
		len(series.Series[0].Points) != 1 || series.Series[0].Points[0].Percent != 10 {
		t.Fatalf("range = %d %s", code, body)
	}
	for _, query := range []string{"since=2026-10-15&until=2026-10-05", "since=2024-01-01&until=2026-10-05", "since=nope", "days=200"} {
		if code, body := get(query); code != 400 {
			t.Errorf("%s: %d %s", query, code, body)
		}
	}
}

// Readings that name no plan, label or length leave the series its own.
func TestLimitSeriesKeepsItsNames(t *testing.T) {
	st, err := limits.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	for i, o := range []limits.Observation{{Plan: "plus", Label: "codex", WindowMinutes: 300}, {}, {Plan: "pro"}, {}} {
		o.Provider, o.Account, o.Key = limits.Codex, "a", "codex:300"
		o.UsedPercent, o.ResetsAt, o.ObservedAt = float64(i+1), now.Add(time.Hour), now.Add(time.Duration(i-10)*time.Minute)
		if err := st.Observe(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	testServer(t, &Server{Limits: &limits.Manager{Store: st}}).Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits/series?days=30", nil))
	var series struct {
		Series []limitSeries `json:"series"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &series); err != nil || len(series.Series) != 1 {
		t.Fatalf("series = %d %s", w.Code, w.Body.String())
	}
	if got := series.Series[0]; got.Plan != "pro" || got.Label != "codex" || got.WindowMinutes != 300 || len(got.Points) != 4 {
		t.Errorf("series = %+v", got)
	}
}

func TestLimitModelMatcherCountsTheLimitsModels(t *testing.T) {
	models := []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-fable-5-1", "gpt-oss-120b", "gemini-3.8-flash", "gemini-4-argon"}
	at := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	argonApart := []geminiFamilySpan{{family: "argon", start: at.Add(-time.Hour), end: at.Add(time.Hour)}}
	argonBefore := []geminiFamilySpan{{family: "argon", start: at.Add(-2 * time.Hour), end: at.Add(-time.Hour)}}
	for _, tc := range []struct {
		provider string
		keys     []string
		apart    []geminiFamilySpan
		want     string // matched models joined by ","; "*" for all; "-" when not attributable
	}{
		{limits.Claude, []string{"five_hour"}, nil, "*"},
		{limits.Claude, []string{"seven_day_opus"}, nil, "claude-opus-5-5"},
		{limits.Claude, []string{"weekly_scoped:fable"}, nil, "claude-fable-5-1"},
		{limits.Claude, []string{"seven_day_cowork"}, nil, "-"},
		{limits.Antigravity, []string{"3p-weekly"}, nil, "claude-opus-5-5,claude-sonnet-5-5,claude-fable-5-1,gpt-oss-120b"},
		// Both shared Gemini buckets leave out a family only while it has a
		// bucket of its own, even one of another length.
		{limits.Antigravity, []string{"gemini-5h"}, argonApart, "gemini-3.8-flash"},
		{limits.Antigravity, []string{"gemini-weekly"}, argonApart, "gemini-3.8-flash"},
		{limits.Antigravity, []string{"gemini-weekly"}, argonBefore, "gemini-3.8-flash,gemini-4-argon"},
		{limits.Antigravity, []string{"gemini-weekly"}, nil, "gemini-3.8-flash,gemini-4-argon"},
		{limits.Antigravity, []string{"gemini-argon-wtu-weekly"}, argonApart, "gemini-4-argon"},
		// A generation number is no family.
		{limits.Antigravity, []string{"gemini-4-argon-weekly"}, nil, "gemini-4-argon"},
		{limits.Antigravity, []string{"gemini-3.8-flash:300"}, nil, "gemini-3.8-flash"},
		{limits.Antigravity, []string{"claude-opus-5-5:300", "gpt-oss-120b:300"}, nil, "claude-opus-5-5,gpt-oss-120b"},
		{limits.Codex, []string{"codex:300"}, nil, "*"},
	} {
		match, ok := limitModelMatcher(tc.provider, tc.keys, tc.apart)
		got := "-"
		switch {
		case ok && match == nil:
			got = "*"
		case ok:
			var matched []string
			for _, model := range models {
				if match(model, at) {
					matched = append(matched, model)
				}
			}
			got = strings.Join(matched, ",")
		}
		if got != tc.want {
			t.Errorf("%s %v = %q, want %q", tc.provider, tc.keys, got, tc.want)
		}
	}
}

func TestClaudeLimitWindowsCountOnlySubscriptionRequests(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	ctx := context.Background()
	now := time.Now()
	at := now.Add(-time.Hour).UTC().Format(time.RFC3339)
	line := func(id, modelName string) string {
		return `{"type":"assistant","sessionId":"s1","uuid":"u-` + id + `","requestId":"req_` + id + `","timestamp":"` + at +
			`","message":{"id":"msg_` + id + `","model":"` + modelName + `","usage":{"input_tokens":10,"cache_read_input_tokens":1000,` +
			`"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":100},` +
			`"output_tokens":50,"output_tokens_details":{"thinking_tokens":20}}}}`
	}
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The relay request maps to the same built-in price but is billed
	// through an API, not the subscription.
	content := line("1", "claude-opus-5-5") + "\n" + line("2", "relay/claude-opus-5-5") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "session-a.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	claude, err := ledger.OpenClaude(t.TempDir(), []string{home})
	if err != nil {
		t.Fatal(err)
	}
	defer claude.Close()
	if err := claude.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if len(claude.Entries()) != 2 {
		t.Fatalf("entries = %d", len(claude.Entries()))
	}
	st, err := limits.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Observe(ctx, limits.Observation{Provider: limits.Claude, Account: "a", Key: "five_hour", Label: "five_hour", WindowMinutes: 300,
		UsedPercent: 10, ResetsAt: now.Add(3 * time.Hour), ObservedAt: now}); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, &Server{Store: data, Limits: &limits.Manager{Store: st}, Ledgers: []*ledger.Provider{claude}})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=claude", nil))
	var body limitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Current) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	// 10×4 + 1000×0.2 + 50×20 + 100×8 USD per million = $0.00204.
	current := body.Current[0]
	if current.Tokens == nil || *current.Tokens != 1160 || current.Estimate == nil || current.Estimate.USD != "0.002040000" {
		t.Fatalf("current = %s", w.Body.String())
	}
}

// Claude's early reset zeroes a limit but keeps its reset time. The current
// window then counts only what was used after the reset, like its history row.
func TestClaudeCurrentLimitStartsAtAnEarlyReset(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	ctx := context.Background()
	now := time.Now()
	line := func(id string, at time.Time) string {
		return `{"type":"assistant","sessionId":"s1","uuid":"u-` + id + `","requestId":"req_` + id + `","timestamp":"` + at.UTC().Format(time.RFC3339) +
			`","message":{"id":"msg_` + id + `","model":"claude-opus-5-5","usage":{"input_tokens":10,"cache_read_input_tokens":1000,` +
			`"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":100},` +
			`"output_tokens":50,"output_tokens_details":{"thinking_tokens":20}}}}`
	}
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	reset := now.Add(-2 * time.Hour)
	content := line("before", reset.Add(-time.Hour)) + "\n" + line("after", reset.Add(30*time.Minute)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "session-a.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	claude, err := ledger.OpenClaude(t.TempDir(), []string{home})
	if err != nil {
		t.Fatal(err)
	}
	defer claude.Close()
	if err := claude.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := limits.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	resets := now.Add(3 * 24 * time.Hour)
	for _, o := range []struct {
		at      time.Time
		percent float64
	}{{reset.Add(-30 * time.Minute), 60}, {reset, 0}, {reset.Add(time.Hour), 2}} {
		if err := st.Observe(ctx, limits.Observation{Provider: limits.Claude, Account: "a", Key: "seven_day", Label: "seven_day", WindowMinutes: 10080,
			UsedPercent: o.percent, ResetsAt: resets, ObservedAt: o.at}); err != nil {
			t.Fatal(err)
		}
	}
	s := testServer(t, &Server{Store: data, Limits: &limits.Manager{Store: st}, Ledgers: []*ledger.Provider{claude}})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=claude", nil))
	var body limitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Current) != 1 || len(body.Windows) != 2 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	current := body.Current[0]
	if !current.StartsAt.Equal(reset.Truncate(time.Second)) || current.Tokens == nil || *current.Tokens != 1160 {
		t.Fatalf("current = %s", w.Body.String())
	}
	for _, window := range body.Windows {
		if window.Tokens == nil || *window.Tokens != 1160 {
			t.Fatalf("windows = %s", w.Body.String())
		}
	}

	// Once Claude names no window at all, the limit is still there, unused:
	// nothing counts toward it.
	if err := st.ObserveUnused(ctx, limits.Observation{Provider: limits.Claude, Account: "a", Key: "seven_day", Label: "seven_day",
		WindowMinutes: 10080, ObservedAt: now}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=claude&current_only=1", nil))
	var raw struct{ Current []map[string]any }
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil || len(raw.Current) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	unused := raw.Current[0]
	for _, name := range []string{"resets_at", "starts_at", "tokens", "estimate"} {
		if value, ok := unused[name]; ok {
			t.Errorf("an unused limit has %s %v", name, value)
		}
	}
	if unused["active"] != false || unused["last_percent"] != 0.0 {
		t.Errorf("unused = %v", unused)
	}
}

// Antigravity is signed in to one account at a time: each account's window
// counts only the usage from while that account was signed in.
func TestAntigravityLimitWindowsSplitByAccount(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	ledgerDir := t.TempDir()
	antigravity, err := ledger.OpenAntigravity(ledgerDir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer antigravity.Close()
	raw, err := sql.Open("sqlite", filepath.Join(ledgerDir, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for i, r := range []struct {
		ago   time.Duration
		total int64
	}{{3 * time.Hour, 100}, {90 * time.Minute, 1000}, {30 * time.Minute, 10}} {
		payload := fmt.Sprintf(`{"line":%d,"timestamp":%q,"model":"claude-opus-5-5","precision":"exact","tokenSource":"usage",`+
			`"totals":{"input_tokens":%d,"total_tokens":%d},"session":"s"}`, i, now.Add(-r.ago).UTC().Format(time.RFC3339), r.total, r.total)
		if _, err := raw.Exec(`INSERT INTO records(id,payload) VALUES(?,?)`, fmt.Sprintf("r%d", i), payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := antigravity.Reload(ctx); err != nil || len(antigravity.Entries()) != 3 {
		t.Fatalf("entries = %d, %v", len(antigravity.Entries()), err)
	}
	st, err := limits.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, sign := range []struct {
		account string
		ago     time.Duration
	}{{"a", 4 * time.Hour}, {"b", 2 * time.Hour}, {"a", time.Hour}} {
		if err := st.RecordAccount(ctx, limits.Antigravity, "", limits.Account{ID: sign.account}, now.Add(-sign.ago)); err != nil {
			t.Fatal(err)
		}
	}
	for _, account := range []string{"a", "b"} {
		if err := st.Observe(ctx, limits.Observation{Provider: limits.Antigravity, Account: account, Key: "3p-5h", Label: "Claude and GPT models",
			WindowMinutes: 300, UsedPercent: 40, ResetsAt: now.Add(time.Hour), ObservedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	s := testServer(t, &Server{Store: data, Limits: &limits.Manager{Store: st}, Ledgers: []*ledger.Provider{antigravity}})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=antigravity", nil))
	var body limitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	got := map[string]int64{}
	for _, list := range [][]limitWindow{body.Current, body.Windows} {
		for _, window := range list {
			if window.Tokens != nil {
				got[window.Account] = *window.Tokens
			}
		}
	}
	if got["a"] != 110 || got["b"] != 1000 {
		t.Fatalf("tokens by account = %v, want a=110 b=1000; %s", got, w.Body.String())
	}
}

// Claude Code is signed in to one account at a time, like Antigravity: each
// account's window counts only the usage from while that account was signed in.
func TestClaudeLimitWindowsSplitByAccount(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var content strings.Builder
	for i, r := range []struct {
		ago   time.Duration
		total int64
	}{{3 * time.Hour, 100}, {90 * time.Minute, 1000}, {30 * time.Minute, 10}} {
		fmt.Fprintf(&content, `{"type":"assistant","sessionId":"s1","uuid":"u-%d","requestId":"req_%d","timestamp":%q,`+
			`"message":{"id":"msg_%d","model":"claude-opus-5-5","usage":{"input_tokens":%d,"output_tokens":0}}}`+"\n",
			i, i, now.Add(-r.ago).UTC().Format(time.RFC3339), i, r.total)
	}
	if err := os.WriteFile(filepath.Join(dir, "session-a.jsonl"), []byte(content.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	claude, err := ledger.OpenClaude(t.TempDir(), []string{home})
	if err != nil {
		t.Fatal(err)
	}
	defer claude.Close()
	if err := claude.Scan(ctx); err != nil || len(claude.Entries()) != 3 {
		t.Fatalf("entries = %d, %v", len(claude.Entries()), err)
	}
	st, err := limits.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, sign := range []struct {
		account string
		ago     time.Duration
	}{{"a", 4 * time.Hour}, {"b", 2 * time.Hour}, {"a", time.Hour}} {
		if err := st.RecordAccount(ctx, limits.Claude, "", limits.Account{ID: sign.account}, now.Add(-sign.ago)); err != nil {
			t.Fatal(err)
		}
	}
	for _, account := range []string{"a", "b"} {
		if err := st.Observe(ctx, limits.Observation{Provider: limits.Claude, Account: account, Key: "five_hour", Label: "five_hour",
			WindowMinutes: 300, UsedPercent: 40, ResetsAt: now.Add(time.Hour), ObservedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	s := testServer(t, &Server{Store: data, Limits: &limits.Manager{Store: st}, Ledgers: []*ledger.Provider{claude}})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=claude", nil))
	var body limitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	got := map[string]int64{}
	for _, window := range body.Current {
		if window.Tokens != nil {
			got[window.Account] = *window.Tokens
		}
	}
	if got["a"] != 110 || got["b"] != 1000 {
		t.Fatalf("tokens by account = %v, want a=110 b=1000; %s", got, w.Body.String())
	}
}

func TestLimitUsageStartsBeforeTheReportedStart(t *testing.T) {
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	window := func(provider string, starts, ended, grew time.Time) limits.Window {
		return limits.Window{Provider: provider, Account: "a", Key: "k", WindowMinutes: 300, ResetsAt: starts.Add(5 * time.Hour), EndedAt: ended, GrewAt: grew}
	}
	never := time.Time{}
	for _, tc := range []struct {
		name         string
		provider     string
		previous     limits.Window
		since, until time.Time // of the window, and of the previous one
	}{
		{"after a pause", limits.Antigravity, window(limits.Antigravity, start.Add(-6*time.Hour), never, start.Add(-3*time.Hour)),
			start.Add(-windowLead), start.Add(-time.Hour)},
		{"right after the previous window", limits.Codex, window(limits.Codex, start.Add(-5*time.Hour-30*time.Second), never, start.Add(-time.Hour)),
			start.Add(-30 * time.Second), start.Add(-30 * time.Second)},
		{"a previous window reported to end seconds later", limits.Codex, window(limits.Codex, start.Add(-5*time.Hour+3*time.Second), never, start.Add(-time.Hour)),
			start, start},
		{"after an early reset", limits.Codex, window(limits.Codex, start.Add(-4*time.Hour), start, start.Add(-time.Hour)),
			start.Add(-windowLead), start.Add(-windowLead)},
		{"after an early reset right after a request", limits.Codex, window(limits.Codex, start.Add(-4*time.Hour), start, start.Add(-10*time.Second)),
			start.Add(-9 * time.Second), start.Add(-9 * time.Second)},
		{"within another window", limits.Codex, window(limits.Codex, start.Add(-4*time.Hour), never, start.Add(time.Minute)),
			start, start.Add(time.Hour)},
		{"claude", limits.Claude, window(limits.Claude, start.Add(-6*time.Hour), never, start.Add(-3*time.Hour)), start, start.Add(-time.Hour)},
	} {
		next := window(tc.provider, start, never, start.Add(time.Hour))
		ix := indexWindows([]limits.Window{next, tc.previous})
		if list := ix["a\x00k"]; !list[0].since.Equal(tc.since) || !list[1].until.Equal(tc.until) {
			t.Errorf("%s: since %v and the previous window until %v, want %v and %v", tc.name, list[0].since, list[1].until, tc.since, tc.until)
		}
		// The page's own reading of the running window can round its reset
		// seconds apart: that is not a window before it.
		current := next
		current.ResetsAt = next.ResetsAt.Add(3 * time.Second)
		if since := ix.usageSince(current); since.Before(tc.since) || since.After(tc.since.Add(3*time.Second)) {
			t.Errorf("%s: the running window counts from %v, want %v", tc.name, since, tc.since)
		}
	}
}

func TestGeminiFamilyEndsWhenTheSharedBucketsTakeItBack(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	retired := t0.Add(72 * time.Hour)
	regroup := retired.Add(-7 * time.Minute)
	family := limits.Window{Provider: limits.Antigravity, Account: "a", Key: "gemini-argon-wtu-weekly", WindowMinutes: 10080,
		ResetsAt: t0.Add(7 * 24 * time.Hour), FirstSeen: t0, LastSeen: retired, EndedAt: retired, GrewAt: regroup.Add(-time.Hour)}
	shared := func(start, firstSeen time.Time) limits.Window {
		return limits.Window{Provider: limits.Antigravity, Account: "a", Key: "gemini-5h", WindowMinutes: 300,
			ResetsAt: start.Add(5 * time.Hour), FirstSeen: firstSeen, LastSeen: firstSeen, GrewAt: firstSeen}
	}
	// A 5-hour window that began while the family had its own bucket, one
	// read before the family's last reading, and the window the regroup
	// started, read only after it.
	ordinary := shared(t0.Add(24*time.Hour), t0.Add(24*time.Hour+time.Minute))
	before := shared(t0.Add(-time.Hour), t0.Add(-time.Hour))
	taken := shared(regroup, retired.Add(2*time.Minute))
	spans := indexWindows([]limits.Window{family, ordinary, before, taken}).geminiFamilySpans()["a"]
	if len(spans) != 1 || !spans[0].start.Equal(t0.Add(-windowLead)) || !spans[0].end.Equal(regroup.Add(-windowLead)) {
		t.Fatalf("spans = %+v", spans)
	}
	// Without the regroup's window the family ends when it was last read.
	spans = indexWindows([]limits.Window{family, ordinary, before}).geminiFamilySpans()["a"]
	if len(spans) != 1 || !spans[0].end.Equal(retired) {
		t.Fatalf("spans without the regroup = %+v", spans)
	}
}
