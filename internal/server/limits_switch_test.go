package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/limits"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
	"tokenusage/internal/usage"
)

// writeCodexAuth writes a sign-in for a synthetic account; only the identity
// claims are meaningful.
func writeCodexAuth(t *testing.T, home, account, user, plan string) {
	t.Helper()
	claims, _ := json.Marshal(map[string]any{"email": user + "@example.test", "https://api.openai.com/auth": map[string]string{
		"chatgpt_account_id": account, "chatgpt_user_id": user, "chatgpt_plan_type": plan,
	}})
	data, _ := json.Marshal(map[string]any{"tokens": map[string]string{"id_token": "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"}})
	if err := os.WriteFile(filepath.Join(home, "auth.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func codexRateLine(at time.Time, plan string, percent float64, minutes int, reset time.Time) string {
	data, _ := json.Marshal(map[string]any{"timestamp": at.UTC().Format(time.RFC3339Nano), "type": "event_msg",
		"payload": map[string]any{"type": "token_count", "info": nil, "rate_limits": map[string]any{
			"limit_id": "codex", "plan_type": plan,
			"primary": map[string]any{"used_percent": percent, "window_minutes": minutes, "resets_at": reset.Unix()},
		}}})
	return string(data) + "\n"
}

// An ended window's total is cached, but not past a change to which account
// used Codex in its minutes: the limits are collected apart from the usage.
func TestEndedCodexWindowTotalsFollowTheAccountMinutes(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	reset := now.Add(-time.Hour)
	first, second := now.Add(-4*time.Hour), now.Add(-3*time.Hour)
	home := t.TempDir()
	for i, event := range []struct {
		at     time.Time
		tokens int64
	}{{first, 1000000}, {second, 500000}} {
		id := string(rune('a' + i))
		if _, err := data.InsertEvent(ctx, model.UsageEvent{ID: id, SessionID: "s", TurnID: "t" + id, Timestamp: event.at,
			Model: "gpt-6-astra", Usage: model.TokenUsage{Input: event.tokens, Total: event.tokens}, Provenance: model.ProvenanceSessionJSONL, CodexHome: home}, ""); err != nil {
			t.Fatal(err)
		}
		if err := data.PutTurnPlans(ctx, []store.TurnPlan{{SessionID: "s", TurnID: "t" + id, Plan: "plus"}}); err != nil {
			t.Fatal(err)
		}
	}
	limitsDir := t.TempDir()
	st, err := limits.Open(limitsDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const account = "acct-a/user-a"
	writeCodexAuth(t, home, "acct-a", "user-a", "plus")
	if err := st.RecordAccount(ctx, limits.Codex, home, limits.Account{ID: account, Plan: "plus"}, now.Add(-10*time.Hour)); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(limitsDir, "limits.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Tracking began before the window; only the first event's minute is known so far.
	if _, err := raw.Exec(`INSERT INTO meta(key,value) VALUES('codex_accounts_since',?)`, now.Add(-10*time.Hour).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO codex_usage_accounts(home,at,account) VALUES(?,?,?)`, home, first.Unix()/60*60, account); err != nil {
		t.Fatal(err)
	}
	if err := st.Observe(ctx, limits.Observation{Provider: limits.Codex, Account: account, Plan: "plus", Key: "codex:300", Label: "codex",
		WindowMinutes: 300, UsedPercent: 40, ResetsAt: reset, ObservedAt: first}); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, &Server{Store: data, Limits: &limits.Manager{Store: st}})
	tokens := func() int64 {
		t.Helper()
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:43189/api/v1/limits?provider=codex", nil))
		var body limitsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		for _, window := range body.Windows {
			if window.Account == account && strings.Join(window.Keys, ",") == "codex:300" && window.Tokens != nil {
				return *window.Tokens
			}
		}
		t.Fatalf("no ended window with tokens: %s", w.Body.String())
		return 0
	}
	if got := tokens(); got != 1000000 {
		t.Fatalf("tokens before the second minute is attributed = %d", got)
	}
	// The collector now reads the snapshot written with the second event.
	dir := filepath.Join(home, "sessions", "2026", "11", "10")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-x.jsonl"), []byte(codexRateLine(second, "plus", 70, 300, reset)), 0o600); err != nil {
		t.Fatal(err)
	}
	collector := &limits.CodexCollector{Store: st, Homes: func() ([]string, error) { return []string{home}, nil }, Now: func() time.Time { return now }}
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if got := tokens(); got != 1500000 {
		t.Fatalf("tokens after the second minute is attributed = %d, want 1500000 (stale cache)", got)
	}
}

// A manual rescan also collects the Codex limits at once.
func TestRescanWakesTheCodexLimits(t *testing.T) {
	root := t.TempDir()
	data, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	st, err := limits.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	home := t.TempDir()
	homes := func() ([]string, error) { return []string{home}, nil }
	manager := &limits.Manager{Store: st, Codex: &limits.CodexCollector{Store: st, Homes: homes}, ClaudeEnabled: func() bool { return false }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		manager.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	attempt := func(after time.Time) time.Time {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if last := manager.Status(limits.Codex).LastAttempt; last.After(after) {
				return last
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("no Codex collection after %v", after)
		return time.Time{}
	}
	first := attempt(time.Time{})
	srv := testServer(t, &Server{Store: data, Scanner: &usage.Scanner{Store: data}, Homes: homes, Limits: manager})
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("POST", "http://127.0.0.1:43189/api/v1/rescan", strings.NewReader("{}")))
	if w.Code != 200 {
		t.Fatalf("rescan: %d %s", w.Code, w.Body.String())
	}
	attempt(first)
	// The usage alone is scanned where no limits are kept.
	w = httptest.NewRecorder()
	testServer(t, &Server{Store: data, Scanner: &usage.Scanner{Store: data}, Homes: homes}).
		Handler().ServeHTTP(w, httptest.NewRequest("POST", "http://127.0.0.1:43189/api/v1/rescan", strings.NewReader("{}")))
	if w.Code != 200 {
		t.Fatalf("rescan without limits: %d %s", w.Code, w.Body.String())
	}
}
