package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/ledger"
	"tokenusage/internal/limits"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

func getLimits(t *testing.T, s *Server, query string) limitsResponse {
	t.Helper()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?"+query, nil))
	var body limitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	return body
}

// windowTotals maps "key@start" of each window to its tokens.
func windowTotals(windows []limitWindow) map[string]int64 {
	out := map[string]int64{}
	for _, w := range windows {
		if w.Tokens != nil {
			out[w.Keys[0]+"@"+w.StartsAt.UTC().Format("15:04:05")] = *w.Tokens
		}
	}
	return out
}

// When Antigravity takes a family back into the shared buckets, every request
// counts toward one weekly bucket, whichever language server reports the
// regroup first.
func TestAntigravityRegroupCountsEachRequestOnce(t *testing.T) {
	regroup := time.Now().UTC().Truncate(24 * time.Hour).Add(-24*time.Hour + 12*time.Hour)
	day := 24 * time.Hour
	// Totals are powers of ten, so a window's total shows what it counted.
	requests := []struct {
		model string
		at    time.Time
		total int64
	}{
		{"gemini-4-argon", regroup.Add(-day - time.Minute), 1},       // starts the family's bucket
		{"gemini-4-flash", regroup.Add(-3 * time.Hour), 10},          // the old shared weekly's last
		{"gemini-4-argon", regroup.Add(-2 * time.Hour), 100},         // the family's last
		{"gemini-4-argon", regroup.Add(-2 * time.Second), 1000},      // starts the regrouped windows
		{"gemini-4-flash", regroup.Add(30 * time.Second), 10000},     //
		{"gemini-4-argon", regroup.Add(10 * time.Minute), 100000},    //
		{"gemini-4-argon", regroup.Add(-day - 2*time.Hour), 1000000}, // before the family had a bucket
	}
	ledgerDir, limitsDir := t.TempDir(), t.TempDir()
	antigravity, err := ledger.OpenAntigravity(ledgerDir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer antigravity.Close()
	records, err := sql.Open("sqlite", filepath.Join(ledgerDir, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	for i, r := range requests {
		payload := fmt.Sprintf(`{"line":%d,"timestamp":%q,"model":%q,"precision":"exact","tokenSource":"usage",`+
			`"totals":{"input_tokens":%d,"total_tokens":%d},"session":"s"}`, i, r.at.Format(time.RFC3339), r.model, r.total, r.total)
		if _, err := records.Exec(`INSERT INTO records(id,payload) VALUES(?,?)`, fmt.Sprintf("r%d", i), payload); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := antigravity.Reload(ctx); err != nil || len(antigravity.Entries()) != len(requests) {
		t.Fatalf("entries = %d, %v", len(antigravity.Entries()), err)
	}
	st, err := limits.Open(limitsDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const family = "gemini-argon-wtu-weekly"
	familyStart := regroup.Add(-day)
	oldWeekly := regroup.Add(-2 * day)
	retired := regroup.Add(7 * time.Minute)
	for _, o := range []struct {
		key     string
		minutes int
		start   time.Time
		at      time.Time
		percent float64
	}{
		{"gemini-weekly", 10080, oldWeekly, regroup.Add(-day - 2*time.Hour), 5},
		{family, 10080, familyStart, familyStart.Add(time.Minute), 1},
		{"gemini-weekly", 10080, oldWeekly, regroup.Add(-3*time.Hour + time.Minute), 6},
		{family, 10080, familyStart, regroup.Add(-2*time.Hour + time.Minute), 9},
		// One language server reports the regroup while another still
		// reports the buckets of before.
		{"gemini-weekly", 10080, regroup, regroup.Add(time.Minute), 1},
		{"gemini-5h", 300, regroup, regroup.Add(time.Minute), 4},
		{"gemini-weekly", 10080, oldWeekly, retired, 6},
		{family, 10080, familyStart, retired, 9},
		{"gemini-weekly", 10080, regroup, regroup.Add(11 * time.Minute), 2},
		{"gemini-5h", 300, regroup, regroup.Add(11 * time.Minute), 8},
	} {
		if err := st.Observe(ctx, limits.Observation{Provider: limits.Antigravity, Account: "a", Key: o.key, Label: o.key, WindowMinutes: o.minutes,
			UsedPercent: o.percent, ResetsAt: o.start.Add(time.Duration(o.minutes) * time.Minute), ObservedAt: o.at}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := sql.Open("sqlite", filepath.Join(limitsDir, "limits.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE windows SET ended_at=? WHERE limit_key=?`, retired.Unix(), family); err != nil {
		t.Fatal(err)
	}
	data, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	s := testServer(t, &Server{Store: data, Limits: &limits.Manager{Store: st}, Ledgers: []*ledger.Provider{antigravity}})
	got := windowTotals(getLimits(t, s, "provider=antigravity").Windows)
	at := func(key string, start time.Time) string { return key + "@" + start.Format("15:04:05") }
	// The two weeklies start at the same clock time on different days.
	weeklies := map[int64]bool{}
	for _, w := range getLimits(t, s, "provider=antigravity").Windows {
		if w.Keys[0] == "gemini-weekly" && w.Tokens != nil {
			weeklies[*w.Tokens] = true
		}
	}
	if got[at(family, familyStart)] != 101 || got[at("gemini-5h", regroup)] != 111000 || len(weeklies) != 2 || !weeklies[1000010] || !weeklies[111000] {
		t.Fatalf("family %d, 5h %d, weeklies %v; want 101, 111000 and {1000010, 111000}",
			got[at(family, familyStart)], got[at("gemini-5h", regroup)], weeklies)
	}
}

// codexLimits is a server with one Codex account, its usage in one home and
// its limit windows.
func codexLimits(t *testing.T) (*Server, func(id string, at time.Time, tokens int64), func(start, at time.Time, percent float64)) {
	t.Helper()
	data, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { data.Close() })
	dir := t.TempDir()
	st, err := limits.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	raw, err := sql.Open("sqlite", filepath.Join(dir, "limits.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	ctx := context.Background()
	home := t.TempDir()
	use := func(id string, at time.Time, tokens int64) {
		t.Helper()
		if _, err := data.InsertEvent(ctx, model.UsageEvent{ID: id, SessionID: "s", TurnID: "t" + id, Timestamp: at, Model: "gpt-6-astra",
			Usage: model.TokenUsage{Input: tokens, Total: tokens}, Provenance: model.ProvenanceSessionJSONL, CodexHome: home}, ""); err != nil {
			t.Fatal(err)
		}
		if err := data.PutTurnPlans(ctx, []store.TurnPlan{{SessionID: "s", TurnID: "t" + id, Plan: "plus"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`INSERT INTO codex_usage_accounts(home,at,account) VALUES(?,?,'a')`, home, at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	read := func(start, at time.Time, percent float64) {
		t.Helper()
		if err := st.Observe(ctx, limits.Observation{Provider: limits.Codex, Account: "a", Plan: "plus", Key: "codex:300", Label: "codex",
			WindowMinutes: 300, UsedPercent: percent, ResetsAt: start.Add(5 * time.Hour), ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	return testServer(t, &Server{Store: data, Limits: &limits.Manager{Store: st}}), use, read
}

// The request that starts a window after an early reset is written a moment
// before the start Codex reports: it counts there, and only there. The card
// of the running window agrees with its history row, though its last reading
// rounds the reset seconds later.
func TestCodexEarlyResetCountsTheOpeningRequest(t *testing.T) {
	s, use, read := codexLimits(t)
	now := time.Now().UTC().Truncate(time.Second)
	first, second := now.Add(-3*time.Hour), now.Add(-time.Hour)
	use("1", first.Add(10*time.Minute), 1)
	read(first, first.Add(10*time.Minute), 30)
	use("2", second.Add(-2*time.Second), 10)
	use("3", second.Add(5*time.Minute), 100)
	read(second, second.Add(time.Minute), 1)
	read(second.Add(3*time.Second), second.Add(5*time.Minute), 2)
	body := getLimits(t, s, "provider=codex")
	got := windowTotals(body.Windows)
	if got["codex:300@"+first.Format("15:04:05")] != 1 || got["codex:300@"+second.Format("15:04:05")] != 110 {
		t.Fatalf("windows = %v, want 1 and 110", got)
	}
	if len(body.Current) != 1 || body.Current[0].Tokens == nil || *body.Current[0].Tokens != 110 || !body.Current[0].StartsAt.Equal(second) {
		t.Fatalf("current = %+v, want 110 tokens from %v", body.Current, second)
	}
}

// Codex tells whole percents, so a window goes on counting after it last grew:
// a request read with the same percentage before an early reset counts toward
// it, even when that reading came seconds after the start Codex reports for
// the next window. Once the next window was read, it no longer does.
func TestCodexPlateauCountsUntilTheLastReading(t *testing.T) {
	for _, c := range []struct {
		name            string
		last, nextFirst time.Duration // from the next window's start
		first, second   int64
	}{
		{"before the start", -20 * time.Second, 5 * time.Minute, 111, 11000},
		{"just after the start", 2 * time.Second, 36 * time.Minute, 1111, 10000},
		{"after the next window was read", 40 * time.Second, 30 * time.Second, 1, 11110},
		{"long after the start", 3 * time.Minute, 36 * time.Minute, 1, 11110},
	} {
		s, use, read := codexLimits(t)
		now := time.Now().UTC().Truncate(time.Second)
		first, second := now.Add(-4*time.Hour), now.Add(-2*time.Hour)
		grew := second.Add(-60 * time.Second)
		use("1", grew, 1)
		read(first, grew, 35)
		use("2", second.Add(-40*time.Second), 10)
		use("3", second.Add(-20*time.Second), 100)
		use("4", second.Add(-2*time.Second), 1000)
		read(first, second.Add(c.last), 35)
		use("5", second.Add(7*time.Second), 10000)
		read(second, second.Add(c.nextFirst), 1)
		got := windowTotals(getLimits(t, s, "provider=codex").Windows)
		if got["codex:300@"+first.Format("15:04:05")] != c.first || got["codex:300@"+second.Format("15:04:05")] != c.second {
			t.Errorf("%s: windows = %v, want %d and %d", c.name, got, c.first, c.second)
		}
	}
}

// After an early reset that keeps the reset time, the running window counts
// only what came after it.
func TestAntigravityEarlyResetCountsEachRequestOnce(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour)
	st, err := limits.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, r := range []struct {
		hour    int
		percent float64
	}{{1, 50}, {2, 99}, {20, 1}, {21, 20}} {
		if err := st.Observe(context.Background(), limits.Observation{Provider: limits.Antigravity, Account: "a", Key: "gemini-weekly",
			WindowMinutes: 10080, UsedPercent: r.percent, ResetsAt: start.Add(7 * 24 * time.Hour), ObservedAt: start.Add(time.Duration(r.hour) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	windows, err := st.Windows(context.Background(), limits.Antigravity)
	if err != nil || len(windows) != 2 {
		t.Fatalf("windows = %+v, %v", windows, err)
	}
	ix := indexWindows(windows)
	cut := start.Add(2 * time.Hour)
	latest, err := st.Latest(context.Background(), limits.Antigravity, time.Now())
	if err != nil || len(latest) != 1 {
		t.Fatalf("latest = %+v, %v", latest, err)
	}
	current := foldLimitWindows(latest, time.Now())
	if since, until := ix.span(&current[0]); !since.Equal(cut) || !until.Equal(start.Add(7*24*time.Hour)) {
		t.Errorf("the running window counts %v to %v, want from %v", since, until, cut)
	}
	past := foldLimitWindows(windows[1:], time.Now())
	if _, until := ix.span(&past[0]); !until.Equal(cut) || past[0].Active {
		t.Errorf("the ended window counts until %v, want %v", until, cut)
	}
}

// An Antigravity language server can report a window for minutes after it
// ended, so only what it counted says how long it did.
func TestAntigravityPlateauCountsUntilItGrew(t *testing.T) {
	start := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	grew := start.Add(-time.Minute)
	window := limits.Window{Provider: limits.Antigravity, WindowMinutes: 10080, GrewAt: grew, LastSeen: start.Add(-10 * time.Second)}
	next := limits.Window{Provider: limits.Antigravity, WindowMinutes: 10080, ResetsAt: start.Add(7 * 24 * time.Hour), FirstSeen: start.Add(5 * time.Minute)}
	if got := countedUntil(window, next); !got.Equal(grew) {
		t.Fatalf("Antigravity counted until %v, want %v", got, grew)
	}
	window.Provider, next.Provider = limits.Codex, limits.Codex
	if got := countedUntil(window, next); !got.Equal(window.LastSeen) {
		t.Fatalf("Codex counted until %v, want %v", got, window.LastSeen)
	}
}

// An ended window's total stays cached while other hours gain usage, and is
// counted again once its own hours change.
func TestEndedWindowTotalsOutliveOtherUsage(t *testing.T) {
	s, use, read := codexLimits(t)
	now := time.Now().UTC().Truncate(time.Second)
	start := now.Add(-20 * time.Hour)
	use("1", start.Add(time.Hour), 1000)
	use("2", now.Add(-2*time.Hour), 10)
	read(start, start.Add(time.Hour), 40)
	total := func() int64 {
		t.Helper()
		return windowTotals(getLimits(t, s, "provider=codex").Windows)["codex:300@"+start.Format("15:04:05")]
	}
	if got := total(); got != 1000 {
		t.Fatalf("total = %d", got)
	}
	// Mark the cached total, to tell it from one counted again.
	cached, _ := s.limitCache.get(limits.Codex)
	for key, value := range cached {
		value.tokens = 7
		cached[key] = value
	}
	use("3", now.Add(-time.Hour), 10)
	getLimits(t, s, "provider=codex&current_only=1")
	if got := total(); got != 7 {
		t.Fatalf("total after usage elsewhere = %d, want the cached 7", got)
	}
	use("4", start.Add(2*time.Hour), 500)
	if got := total(); got != 1500 {
		t.Fatalf("total after usage in the window = %d, want 1500", got)
	}
}

// A window whose usage cannot be read is an error, not a window without one.
func TestLimitsFailWhenUsageCannotBeRead(t *testing.T) {
	s, use, read := codexLimits(t)
	start := time.Now().UTC().Add(-time.Hour)
	use("1", start.Add(time.Minute), 1000)
	read(start, start.Add(time.Minute), 40)
	s.Store.Close()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=codex", nil))
	if w.Code != 500 {
		t.Fatalf("status = %d %s, want 500", w.Code, w.Body.String())
	}
	if _, ok := s.limitCache.get(limits.Codex); ok {
		t.Fatal("a failed response was cached")
	}
}

// The overview asks for the running windows only; however many windows came
// before, the history lists them all.
func TestLimitsCurrentOnlyAndFullHistory(t *testing.T) {
	s, use, read := codexLimits(t)
	now := time.Now().UTC().Truncate(time.Second)
	for i := 1; i <= 310; i++ {
		start := now.Add(-time.Duration(i) * 6 * time.Hour)
		read(start, start.Add(time.Minute), 5)
	}
	use("1", now.Add(-time.Hour), 1000)
	read(now.Add(-61*time.Minute), now.Add(-time.Hour), 40)
	light := getLimits(t, s, "provider=codex&current_only=1")
	if light.Windows == nil || len(light.Windows) != 0 || len(light.Current) != 1 || light.Current[0].Tokens == nil || *light.Current[0].Tokens != 1000 {
		t.Fatalf("current only = %+v", light)
	}
	if full := getLimits(t, s, "provider=codex"); len(full.Windows) != 311 {
		t.Fatalf("history lists %d windows, want 311", len(full.Windows))
	}
}

// Usage without a model gives the model filter nothing to choose.
func TestFilterValuesLeaveOutTheUnknownModel(t *testing.T) {
	directory := t.TempDir()
	antigravity, err := ledger.OpenAntigravity(directory, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer antigravity.Close()
	records, err := sql.Open("sqlite", filepath.Join(directory, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	for i, name := range []string{"", "gemini-4-neon"} {
		if _, err := records.Exec(`INSERT INTO records(id,payload) VALUES(?,?)`, name, fmt.Sprintf(
			`{"line":%d,"timestamp":"2026-11-10T00:00:00Z","model":%q,"precision":"exact","totals":{"input_tokens":5,"total_tokens":5},"session":"s"}`, i, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := antigravity.Reload(context.Background()); err != nil || len(antigravity.Entries()) != 2 {
		t.Fatalf("entries = %d, %v", len(antigravity.Entries()), err)
	}
	srv, _ := ledgerTestServer(t)
	srv.Ledgers = []*ledger.Provider{antigravity}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/dimensions", nil))
	if body := w.Body.String(); !strings.Contains(body, `"models":["gemini-4-neon"]`) {
		t.Fatalf("values = %s", body)
	}
}
