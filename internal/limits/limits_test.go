package limits

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/sqlitedb"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestObserveFoldsReadingsOfOneWindow(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	reset := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	base := Observation{Provider: Codex, Key: "codex:300", WindowMinutes: 300, ResetsAt: reset}
	readings := []struct {
		percent float64
		drift   time.Duration
		at      time.Time
	}{
		{20, 0, reset.Add(-4 * time.Hour)},
		{55, 40 * time.Second, reset.Add(-2 * time.Hour)},
		// A backfill can deliver an older reading last.
		{10, -30 * time.Second, reset.Add(-4*time.Hour - time.Minute)},
	}
	for _, r := range readings {
		o := base
		o.UsedPercent, o.ResetsAt, o.ObservedAt = r.percent, reset.Add(r.drift), r.at
		if err := st.Observe(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	next := base
	next.UsedPercent, next.ResetsAt, next.ObservedAt = 5, reset.Add(5*time.Hour), reset.Add(time.Hour)
	if err := st.Observe(ctx, next); err != nil {
		t.Fatal(err)
	}
	// Untouched quotas report a sliding reset and must not become windows.
	for i := 0; i < 3; i++ {
		idle := base
		idle.UsedPercent, idle.ObservedAt = 0, reset.Add(time.Duration(i)*10*time.Minute)
		idle.ResetsAt = idle.ObservedAt.Add(5 * time.Hour)
		if err := st.Observe(ctx, idle); err != nil {
			t.Fatal(err)
		}
	}
	windows, err := st.Windows(ctx, Codex)
	if err != nil {
		t.Fatal(err)
	}
	if len(windows) != 2 {
		t.Fatalf("windows = %d, want 2", len(windows))
	}
	w := windows[1]
	if w.MaxPercent != 55 || w.LastPercent != 55 || !w.FirstSeen.Equal(reset.Add(-4*time.Hour-time.Minute)) {
		t.Fatalf("folded window = %+v", w)
	}
}

func fakeIDToken(t *testing.T, email, account, user, plan string) string {
	t.Helper()
	claims, _ := json.Marshal(map[string]any{"email": email, "https://api.openai.com/auth": map[string]string{
		"chatgpt_account_id": account, "chatgpt_user_id": user, "chatgpt_plan_type": plan,
	}})
	return "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
}

func writeAuth(t *testing.T, home, email, account, user, plan string) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"tokens": map[string]string{"id_token": fakeIDToken(t, email, account, user, plan), "access_token": "secret"}})
	if err := os.WriteFile(filepath.Join(home, "auth.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func rateLine(at time.Time, plan string, primary, secondary *codexWindow) string {
	limits := map[string]any{"limit_id": "codex", "plan_type": plan, "primary": primary, "secondary": secondary}
	data, _ := json.Marshal(map[string]any{"timestamp": at.Format(time.RFC3339Nano), "type": "event_msg",
		"payload": map[string]any{"type": "token_count", "info": nil, "rate_limits": limits}})
	return string(data) + "\n"
}

func TestCodexCollectorAttributesAccountsFromTrackingStart(t *testing.T) {
	st := openTestStore(t)
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "11", "08")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	now := start
	collector := &CodexCollector{Store: st, Homes: func() ([]string, error) { return []string{home}, nil }, Now: func() time.Time { return now }}
	// Every account has its own weekly reset.
	weekly := func(percent float64, hours int) *codexWindow {
		return &codexWindow{UsedPercent: percent, WindowMinutes: 10080, ResetsAt: start.Add(time.Duration(hours) * time.Hour).Unix()}
	}
	fiveHour := &codexWindow{UsedPercent: 12, WindowMinutes: 300, ResetsAt: start.Add(3 * time.Hour).Unix()}
	path := filepath.Join(dir, "rollout-a.jsonl")
	// Before tracking: a team account, and b, identified later by its window.
	history := rateLine(start.Add(-time.Hour), "team", fiveHour, weekly(30, 50)) +
		rateLine(start.Add(-50*time.Minute), "plus", nil, weekly(20, 90)) +
		// Read at 0%: its window slides and names no account; the line before does.
		rateLine(start.Add(-45*time.Minute), "plus", nil, &codexWindow{WindowMinutes: 10080, ResetsAt: start.Add(7*24*time.Hour - 45*time.Minute).Unix()}) +
		`{"timestamp":"x","type":"response_item","payload":{"content":"` + strings.Repeat("y", 300<<10) + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(history), 0o600); err != nil {
		t.Fatal(err)
	}
	writeAuth(t, home, "a@example.test", "acct-a", "user-a", "plus")
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	// After tracking began: another account, plus a partial trailing line.
	now = start.Add(time.Hour)
	writeAuth(t, home, "b@example.test", "acct-b", "user-b", "plus")
	file, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	file.WriteString(rateLine(start.Add(30*time.Minute), "plus", nil, weekly(40, 72)))
	file.WriteString(`{"timestamp":"partial`)
	file.Close()
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = start.Add(2 * time.Hour)
	file, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	file.WriteString(`","type":"event_msg"}` + "\n" + rateLine(start.Add(90*time.Minute), "plus", nil, weekly(45, 90)))
	file.Close()
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	windows, err := st.Windows(context.Background(), Codex)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Window{}
	for _, w := range windows {
		got[w.Account+"|"+w.Key] = w
	}
	team := HistoryPrefix + "team:" + strconv.FormatInt(start.Add(50*time.Hour).Unix(), 10)
	if w := got[team+"|codex:300"]; w.MaxPercent != 12 || w.Plan != "team" {
		t.Fatalf("history 5-hour window = %+v (all: %+v)", w, windows)
	}
	if w := got[team+"|codex:10080"]; w.MaxPercent != 30 {
		t.Fatalf("history weekly window = %+v", w)
	}
	// 06:30 precedes the 07:00 switch to b, so it belongs to a.
	if w := got["acct-a/user-a|codex:10080"]; w.MaxPercent != 40 {
		t.Fatalf("account a weekly window = %+v (all: %+v)", w, windows)
	}
	// b's earlier unknown reading of the same window is adopted and merged.
	if w := got["acct-b/user-b|codex:10080"]; w.MaxPercent != 45 || !w.FirstSeen.Equal(start.Add(-50*time.Minute)) || len(windows) != 4 {
		t.Fatalf("account b weekly window = %+v (all: %+v)", w, windows)
	}
	accounts, _ := st.Accounts(context.Background(), Codex)
	if len(accounts) != 2 || accounts[0].Email != "b@example.test" {
		t.Fatalf("accounts = %+v", accounts)
	}
	// Usage is attributed per minute: b's adopted 05:10 and 05:15 (read at 0%)
	// and its 07:30 are split by a's 06:30, and the team account keeps its own.
	usage := map[string][]TimeRange{}
	for _, account := range []string{"acct-a/user-a", "acct-b/user-b", team} {
		ranges, err := st.CodexUsageRanges(context.Background(), account, start.Add(-2*time.Hour), start.Add(3*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		usage[account] = timeRanges(ranges)
	}
	minute := func(offset time.Duration) TimeRange {
		return TimeRange{Since: start.Add(offset), Until: start.Add(offset + time.Minute)}
	}
	want := map[string][]TimeRange{
		"acct-a/user-a": {minute(30 * time.Minute)},
		"acct-b/user-b": {{Since: start.Add(-50 * time.Minute), Until: start.Add(-44 * time.Minute)}, minute(90 * time.Minute)},
		team:            {minute(-time.Hour)},
	}
	if fmt.Sprint(usage) != fmt.Sprint(want) {
		t.Fatalf("usage ranges = %v, want %v", usage, want)
	}
}

// Codex sometimes rewrites old conversations in place. Reading them again
// must keep windows that already belong to a known account with that account
// instead of splitting them off as unknown accounts.
func TestCodexRereadKeepsWindowsOfKnownAccounts(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "11", "03")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	collector := &CodexCollector{Store: st, Homes: func() ([]string, error) { return []string{home}, nil }, Now: func() time.Time { return start }}
	before := start.Add(-5 * 24 * time.Hour)
	fiveHour := &codexWindow{UsedPercent: 40, WindowMinutes: 300, ResetsAt: before.Add(3 * time.Hour).Unix()}
	weekly := &codexWindow{UsedPercent: 60, WindowMinutes: 10080, ResetsAt: before.Add(50 * time.Hour).Unix()}
	path := filepath.Join(dir, "rollout-old.jsonl")
	content := rateLine(before, "team", fiveHour, weekly) + rateLine(before.Add(10*time.Minute), "team", fiveHour, weekly)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	unknown := HistoryPrefix + "team:" + strconv.FormatInt(weekly.ResetsAt, 10)
	const known = "acct-t/user-t"
	// The history is assigned to its account directly.
	for _, stmt := range []string{
		`UPDATE windows SET account=? WHERE account=?`,
		`UPDATE readings SET account=? WHERE account=?`,
		`UPDATE latest SET account=? WHERE account=?`,
		`UPDATE codex_usage_accounts SET account=? WHERE account=?`,
	} {
		if _, err := st.db.ExecContext(ctx, stmt, known, unknown); err != nil {
			t.Fatal(err)
		}
	}
	// The rewrite is caught half-written, then complete.
	if err := os.WriteFile(path, []byte(content[:len(content)/2]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	windows, err := st.Windows(ctx, Codex)
	if err != nil {
		t.Fatal(err)
	}
	if len(windows) != 2 {
		t.Fatalf("windows = %+v", windows)
	}
	for _, w := range windows {
		if w.Account != known {
			t.Fatalf("window split off after reread: %+v", w)
		}
	}
	ranges, err := st.CodexUsageRanges(ctx, known, before.Add(-time.Hour), before.Add(time.Hour))
	if err != nil || len(ranges) == 0 {
		t.Fatalf("usage of the known account after reread = %v, %v", ranges, err)
	}
	if ranges, _ := st.CodexUsageRanges(ctx, unknown, before.Add(-time.Hour), before.Add(time.Hour)); len(ranges) != 0 {
		t.Fatalf("usage moved back to the unknown account: %v", ranges)
	}
}

func TestAdoptHistoryKeepsTheAccountsNewerLatestReading(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	observe := func(account string, reset time.Time, percent float64, at time.Time) {
		t.Helper()
		if err := st.Observe(ctx, Observation{Provider: Codex, Account: account, Plan: "plus", Key: "codex:10080",
			WindowMinutes: 10080, UsedPercent: percent, ResetsAt: reset, ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	observe(HistoryPrefix+"plus:1", now.Add(-24*time.Hour), 50, now.Add(-48*time.Hour))
	observe("acct/user", now.Add(72*time.Hour), 96, now)
	if err := st.adoptHistory(ctx, "acct/user", "", "codex:10080", now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if latest, _ := st.Latest(ctx, Codex, now); len(latest) != 1 || latest[0].LastPercent != 96 {
		t.Fatalf("latest = %+v", latest)
	}
}

// A subscription's review agent names no plan beside its plan's windows; its
// snapshots join the unknown account of that window instead of splitting off
// one named after no plan, whichever is read first.
func TestHistoryAccountOfASnapshotWithoutPlan(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	reset := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	for _, order := range [][2]string{{"plus", ""}, {"", "plus"}} {
		first, err := st.historyAccount(ctx, order[0], "codex:10080", reset)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Observe(ctx, Observation{Provider: Codex, Account: first, Plan: order[0], Key: "codex:10080",
			WindowMinutes: 10080, UsedPercent: 5, ResetsAt: reset, ObservedAt: reset.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if second, err := st.historyAccount(ctx, order[1], "codex:10080", reset.Add(time.Second)); err != nil || second != first {
			t.Fatalf("plan %q after %q = %q, %v; want %q", order[1], order[0], second, err, first)
		}
		reset = reset.Add(7 * 24 * time.Hour)
	}
}

func TestWindowsEndAtEarlyResets(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	week := 7 * 24 * time.Hour
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	observe := func(provider, key string, minutes int, reset, at time.Time, percent float64) {
		t.Helper()
		if err := st.Observe(ctx, Observation{Provider: provider, Account: "a", Key: key, WindowMinutes: minutes,
			UsedPercent: percent, ResetsAt: reset, ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	// Codex moves the reset time: the old window ends where the new one begins.
	reset := start.Add(3 * 24 * time.Hour)
	observe(Codex, "codex:10080", 10080, start.Add(week), start.Add(time.Hour), 60)
	observe(Codex, "codex:10080", 10080, reset.Add(week), reset.Add(time.Hour), 5)
	// A natural rollover right at the reset is not an early reset.
	observe(Codex, "codex:300", 300, start.Add(5*time.Hour), start.Add(time.Hour), 30)
	observe(Codex, "codex:300", 300, start.Add(10*time.Hour), start.Add(6*time.Hour), 10)
	windows, _ := st.Windows(ctx, Codex)
	ended := map[string]time.Time{}
	for _, w := range windows {
		ended[w.Key+"|"+w.ResetsAt.Format(time.RFC3339)] = w.EndedAt
	}
	if got := ended["codex:10080|"+start.Add(week).Format(time.RFC3339)]; !got.Equal(reset) {
		t.Fatalf("early reset weekly ended %v, want %v (all: %+v)", got, reset, windows)
	}
	for key, at := range ended {
		if !strings.HasPrefix(key, "codex:10080|"+start.Add(week).Format(time.RFC3339)) && !at.IsZero() {
			t.Fatalf("%s ended early at %v", key, at)
		}
	}
	// Claude keeps the reset time and zeroes the usage; any other fall is not a reset.
	claudeReset := start.Add(week)
	observe(Claude, "seven_day", 10080, claudeReset, start.Add(time.Hour), 40)
	observe(Claude, "seven_day", 10080, claudeReset, start.Add(2*time.Hour), 10)
	observe(Claude, "seven_day", 10080, claudeReset, start.Add(3*time.Hour), 0)
	// The current limit starts at the reset, before and after it is used again.
	latestStart := func() time.Time {
		t.Helper()
		latest, _ := st.Latest(ctx, Claude, start.Add(5*time.Hour))
		if len(latest) != 1 {
			t.Fatalf("latest = %+v", latest)
		}
		return latest[0].StartedAt
	}
	if got := latestStart(); !got.Equal(start.Add(3 * time.Hour)) {
		t.Fatalf("current limit at 0%% starts %v, want the reset", got)
	}
	observe(Claude, "seven_day", 10080, claudeReset, start.Add(4*time.Hour), 4)
	if got := latestStart(); !got.Equal(start.Add(3 * time.Hour)) {
		t.Fatalf("current limit after the reset starts %v, want the reset", got)
	}
	if latest, _ := st.Latest(ctx, Codex, start.Add(5*time.Hour)); len(latest) == 0 || !latest[0].StartedAt.IsZero() {
		t.Fatalf("codex latest = %+v", latest)
	}
	windows, _ = st.Windows(ctx, Claude)
	if len(windows) != 2 {
		t.Fatalf("claude windows = %+v", windows)
	}
	after, before := windows[0], windows[1]
	if !before.EndedAt.Equal(start.Add(3*time.Hour)) || before.MaxPercent != 40 || !before.StartedAt.IsZero() {
		t.Fatalf("before the reset = %+v", before)
	}
	if !after.StartedAt.Equal(start.Add(3*time.Hour)) || !after.EndedAt.IsZero() || after.MaxPercent != 4 {
		t.Fatalf("after the reset = %+v", after)
	}
}

// An Antigravity limit that leaves the readings for a while and comes back in
// the same cycle did not reset: it still starts a full window before its reset.
// An Antigravity limit that leaves the readings for a poll and comes back with
// the same reset is the same window going on: no second window, no early start.
func TestAntigravityLimitBackFromRetirementGoesOn(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	ctx := context.Background()
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	reset := start.Add(5 * time.Hour)
	observe := func(at time.Time, percent float64) {
		t.Helper()
		if err := st.Observe(ctx, Observation{Provider: Antigravity, Account: "a", Key: "bucket", WindowMinutes: 300,
			UsedPercent: percent, ResetsAt: reset, ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	observe(start.Add(time.Hour), 20)
	if err := st.retireLimits(ctx, Antigravity, "a", map[string]bool{}, start.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	observe(start.Add(2*time.Hour), 30)
	latest, err := st.Latest(ctx, Antigravity, start.Add(3*time.Hour))
	if err != nil || len(latest) != 1 || !latest[0].StartedAt.IsZero() {
		t.Fatalf("latest = %+v, %v; want no early start", latest, err)
	}
	startedAt := func() []int64 {
		t.Helper()
		rows, err := st.db.QueryContext(ctx, `SELECT started_at FROM windows WHERE provider=? ORDER BY id`, Antigravity)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var v int64
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			out = append(out, v)
		}
		return out
	}
	if got := startedAt(); len(got) != 1 || got[0] != 0 {
		t.Fatalf("window started_at = %v, want one window from 0", got)
	}
	var ended int64
	var maxPercent, lastPercent float64
	if err := st.db.QueryRowContext(ctx, `SELECT ended_at,max_percent,last_percent FROM windows WHERE provider=?`, Antigravity).
		Scan(&ended, &maxPercent, &lastPercent); err != nil || ended != 0 || maxPercent != 30 || lastPercent != 30 {
		t.Fatalf("window ended=%d max=%v last=%v, %v; want open at 30", ended, maxPercent, lastPercent, err)
	}
	// A late reading from before a retirement does not reopen the window.
	if err := st.retireLimits(ctx, Antigravity, "a", map[string]bool{}, start.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	observe(start.Add(90*time.Minute), 25)
	if err := st.db.QueryRowContext(ctx, `SELECT ended_at FROM windows WHERE provider=?`, Antigravity).Scan(&ended); err != nil || ended == 0 {
		t.Fatalf("window ended=%d, %v; want still ended", ended, err)
	}
	observe(start.Add(3*time.Hour), 40)
	// A start taken from a retirement before this fix is dropped on open.
	if _, err := st.db.ExecContext(ctx, `UPDATE windows SET started_at=? WHERE provider=? AND ended_at=0`,
		start.Add(time.Hour).Unix(), Antigravity); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM meta WHERE key='window_starts_claude_only'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	if got := startedAt(); len(got) != 1 || got[0] != 0 {
		t.Fatalf("window started_at after reopen = %v, want 0", got)
	}
}

func TestLatestKeepsLimitsOfTheNewestReading(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	observe := func(account, key string, minutes int, reset, at time.Time, percent float64) {
		t.Helper()
		if err := st.Observe(ctx, Observation{Provider: Codex, Account: account, Key: key, WindowMinutes: minutes,
			UsedPercent: percent, ResetsAt: reset, ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	// b's newest reading had both limits; both have reset since.
	observe("b", "codex:10080", 10080, now.Add(-time.Hour), now.Add(-4*24*time.Hour), 100)
	observe("b", "codex:300", 300, now.Add(-4*24*time.Hour+3*time.Hour), now.Add(-4*24*time.Hour), 80)
	// a's newer readings no longer carry the 5-hour limit.
	observe("a", "codex:300", 300, now.Add(-100*24*time.Hour), now.Add(-100*24*time.Hour-time.Hour), 50)
	observe("a", "codex:10080", 10080, now.Add(5*24*time.Hour), now.Add(-time.Hour), 96)
	latest, err := st.Latest(ctx, Codex, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, w := range latest {
		got[w.Account+"|"+w.Key] = w.LastPercent
	}
	want := map[string]float64{"a|codex:10080": 96, "b|codex:10080": 0, "b|codex:300": 0}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("latest = %v, want %v", got, want)
	}
}

func TestClaudeCollectorRefreshesAndPreservesLogin(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	login := map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken": "old-access", "refreshToken": "old-refresh", "expiresAt": now.Add(5 * time.Minute).UnixMilli(),
			"scopes": []string{"user:inference", "user:profile"}, "subscriptionType": "pro",
		},
		"otherTool": map[string]any{"keep": true},
	}
	data, _ := json.Marshal(login)
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	var refreshBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			body, _ := io.ReadAll(r.Body)
			json.Unmarshal(body, &refreshBody)
			fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":28800}`)
		case "/usage":
			if r.Header.Get("Authorization") != "Bearer new-access" {
				http.Error(w, "stale token", http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"five_hour":{"utilization":35.0,"resets_at":"2026-11-08T10:20:00.1+00:00"},"seven_day":{"utilization":82.0,"resets_at":"2026-11-08T07:00:00+00:00"},"seven_day_opus":null}`)
		case "/profile":
			fmt.Fprint(w, `{"account":{"uuid":"u1","email":"me@example.test","has_claude_pro":true},"organization":{"uuid":"o1"}}`)
		}
	}))
	defer server.Close()
	collector := &ClaudeCollector{Store: st, ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refreshBody["grant_type"] != "refresh_token" || refreshBody["refresh_token"] != "old-refresh" ||
		refreshBody["client_id"] != claudeClientID || refreshBody["scope"] != "user:inference user:profile" {
		t.Fatalf("refresh request = %+v", refreshBody)
	}
	var saved map[string]any
	data, _ = os.ReadFile(filepath.Join(dir, ".credentials.json"))
	json.Unmarshal(data, &saved)
	oauth := saved["claudeAiOauth"].(map[string]any)
	if oauth["accessToken"] != "new-access" || oauth["refreshToken"] != "new-refresh" || oauth["subscriptionType"] != "pro" ||
		int64(oauth["expiresAt"].(float64)) != now.Add(8*time.Hour).UnixMilli() || saved["otherTool"] == nil {
		t.Fatalf("saved login = %s", data)
	}
	windows, _ := st.Windows(context.Background(), Claude)
	if len(windows) != 2 || windows[0].Key != "five_hour" || windows[0].LastPercent != 35 || windows[0].Account != "u1/o1" || windows[0].Plan != "Pro" {
		t.Fatalf("windows = %+v", windows)
	}
	if err := os.Remove(filepath.Join(dir, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(context.Background()); err != ErrClaudeSignedOut {
		t.Fatalf("signed-out error = %v", err)
	}
}

// A reply that names no limit is no reading: the pass fails, and what was read
// before stays as it was.
func TestClaudeReplyThatSaysNothingOfLimitsIsAnError(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	data, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": "a", "refreshToken": "r", "expiresAt": now.Add(6 * time.Hour).UnixMilli()}})
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	reply := `{"five_hour":{"utilization":35,"resets_at":"2026-11-08T10:20:00Z"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/profile" {
			fmt.Fprint(w, `{"account":{"uuid":"u1","has_claude_max":true},"organization":{"uuid":"o1"}}`)
			return
		}
		fmt.Fprint(w, reply)
	}))
	defer server.Close()
	collector := &ClaudeCollector{Store: st, ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, _ := st.Windows(context.Background(), Claude)
	now = now.Add(10 * time.Minute)
	for _, reply = range []string{`{}`, `{"error":{"type":"overloaded_error"}}`, `{"limits":null}`, `{"limits":[{"percent":5}]}`} {
		if err := collector.Collect(context.Background()); err == nil {
			t.Errorf("%s counted as a reading", reply)
		}
		if after, _ := st.Windows(context.Background(), Claude); len(before) != 1 || !reflect.DeepEqual(before, after) {
			t.Errorf("%s changed the windows: %+v, before %+v", reply, after, before)
		}
		if latest, _ := st.Latest(context.Background(), Claude, now); len(latest) != 1 {
			t.Errorf("%s took the limits away: %+v", reply, latest)
		}
	}
	for _, none := range []string{`{"limits":[]}`, `{"five_hour":null,"seven_day":null}`} {
		for _, reply = range []string{`{"five_hour":{"utilization":35,"resets_at":"2026-11-08T10:20:00Z"}}`, none} {
			now = now.Add(10 * time.Minute)
			if err := collector.Collect(context.Background()); err != nil {
				t.Fatalf("%s: %v", reply, err)
			}
		}
		if latest, _ := st.Latest(context.Background(), Claude, now); len(latest) != 0 {
			t.Errorf("%s left limits: %+v", none, latest)
		}
		if after, _ := st.Windows(context.Background(), Claude); len(after) != 1 {
			t.Errorf("%s took the windows away: %+v", none, after)
		}
	}
}

// limits[] carries every meter the plan has, including a model's own weekly
// limit on Max plans, without the client knowing its name in advance.
func TestClaudeCollectorReadsServerLimitRows(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	data, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": "a", "refreshToken": "r", "expiresAt": now.Add(6 * time.Hour).UnixMilli()}})
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	reply := `{"five_hour":{"utilization":1,"resets_at":"2026-11-08T09:00:00Z"},"limits":[
		{"kind":"session","group":"session","percent":35,"resets_at":"2026-11-08T10:20:00Z","scope":null},
		{"kind":"weekly_all","group":"weekly","percent":82,"resets_at":"2026-11-14T07:00:00Z","scope":null},
		{"kind":"weekly_scoped","group":"weekly","percent":40,"resets_at":"2026-11-14T07:00:00Z","scope":{"model":{"id":null,"display_name":"Fable"},"surface":null}},
		{"kind":"weekly_scoped","group":"weekly","percent":null,"resets_at":null,"scope":{"model":null,"surface":{"id":"cowork","display_name":"Cowork"}}}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/profile" {
			fmt.Fprint(w, `{"account":{"uuid":"u1","has_claude_max":true},"organization":{"uuid":"o1"}}`)
			return
		}
		if r.URL.Path != "/usage" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, reply)
	}))
	defer server.Close()
	collector := &ClaudeCollector{Store: st, ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest, _ := st.Latest(context.Background(), Claude, now)
	got := map[string]Window{}
	for _, w := range latest {
		got[w.Key] = w
	}
	if len(latest) != 3 || got["five_hour"].LastPercent != 35 || got["seven_day"].LastPercent != 82 ||
		got["weekly_scoped:fable"].Label != "Fable" || got["weekly_scoped:fable"].WindowMinutes != 10080 || got["weekly_scoped:fable"].LastPercent != 40 {
		t.Fatalf("latest = %+v", latest)
	}
	// A meter the reply leaves out is gone at once; one that is there with
	// nothing to tell for now is not, and its window stays recorded.
	reply = `{"limits":[{"kind":"session","group":"session","percent":null,"resets_at":null},
		{"kind":"weekly_all","group":"weekly","percent":83,"resets_at":"2026-11-14T07:00:00Z"}]}`
	now = now.Add(time.Hour)
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest, _ = st.Latest(context.Background(), Claude, now)
	keys := []string{}
	for _, w := range latest {
		keys = append(keys, w.Key)
	}
	if slices.Sort(keys); strings.Join(keys, " ") != "five_hour seven_day" {
		t.Fatalf("latest keys = %v", keys)
	}
	if windows, err := st.Windows(context.Background(), Claude); err != nil || len(windows) != 3 {
		t.Fatalf("windows = %+v, %v", windows, err)
	}
	// Replies without limits[] name each limit the account has, one with
	// nothing to tell for now too; null is one it does not have.
	reply = `{"five_hour":{"utilization":null,"resets_at":null},"seven_day":{"utilization":83,"resets_at":"2026-11-14T07:00:00Z"},"seven_day_opus":null}`
	now = now.Add(time.Minute)
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest, _ = st.Latest(context.Background(), Claude, now)
	if len(latest) != 2 || latest[0].Key != "five_hour" || latest[0].LastPercent != 35 {
		t.Fatalf("latest after %s = %+v", reply, latest)
	}
	// At 0% with no reset, what ran was reset early, once.
	reply = `{"limits":[{"kind":"session","group":"session","percent":0,"resets_at":null},
		{"kind":"weekly_all","group":"weekly","percent":83,"resets_at":"2026-11-14T07:00:00Z"}]}`
	ended := now.Add(time.Minute)
	for range 2 {
		now = now.Add(time.Minute)
		if err := collector.Collect(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	latest, _ = st.Latest(context.Background(), Claude, now)
	if len(latest) != 2 || latest[0].Key != "five_hour" || latest[0].LastPercent != 0 || !latest[0].ResetsAt.IsZero() {
		t.Fatalf("latest after an early reset = %+v", latest)
	}
	windows, err := st.Windows(context.Background(), Claude)
	if err != nil || len(windows) != 3 {
		t.Fatalf("windows after an early reset = %+v, %v", windows, err)
	}
	for _, w := range windows {
		if (w.Key == "five_hour") != w.EndedAt.Equal(ended) {
			t.Errorf("window after an early reset = %+v", w)
		}
	}
}

func TestClaudeMinutes(t *testing.T) {
	for _, c := range []struct {
		group, kind string
		want        int
	}{
		{"session", "session", 300}, {"weekly", "weekly_all", 10080}, {"", "weekly_scoped", 10080}, {"", "session_scoped", 300},
		{"other", "weekly_scoped", 10080}, {"monthly", "monthly_all", 0}, {"", "sessions", 0},
	} {
		if got := claudeMinutes(c.group, c.kind); got != c.want {
			t.Errorf("minutes of %q/%q = %d, want %d", c.group, c.kind, got, c.want)
		}
	}
}

// A saved expiry can outlive the token, for example after another program
// refreshed the login. A 401 then forces one refresh and a retry.
func TestClaudeCollectorRefreshesAfterUnauthorized(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	data, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{
		"accessToken": "revoked", "refreshToken": "r1", "expiresAt": now.Add(6 * time.Hour).UnixMilli(),
	}})
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	refreshes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			refreshes++
			fmt.Fprint(w, `{"access_token":"fresh","expires_in":3600}`)
		case "/usage":
			if r.Header.Get("Authorization") != "Bearer fresh" {
				http.Error(w, "revoked", http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"five_hour":{"utilization":1,"resets_at":"2026-11-08T10:00:00Z"}}`)
		case "/profile":
			// The revoked token fails here first: one refresh serves both.
			if r.Header.Get("Authorization") != "Bearer fresh" {
				http.Error(w, "revoked", http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"account":{"uuid":"u1","has_claude_pro":true}}`)
		}
	}))
	defer server.Close()
	collector := &ClaudeCollector{Store: st, ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	var saved map[string]map[string]any
	data, _ = os.ReadFile(filepath.Join(dir, ".credentials.json"))
	json.Unmarshal(data, &saved)
	if refreshes != 1 || saved["claudeAiOauth"]["accessToken"] != "fresh" || saved["claudeAiOauth"]["refreshToken"] != "r1" {
		t.Fatalf("refreshes=%d saved=%s", refreshes, data)
	}
	if windows, _ := st.Windows(context.Background(), Claude); len(windows) != 1 || windows[0].Account != "u1" {
		t.Fatalf("windows = %+v", windows)
	}
}

// A 401 after Claude Code refreshed the login in the background is cured by
// reading the saved login again: its refresh token is not spent.
func TestClaudeCollectorRereadsTheLoginAfterUnauthorized(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	save := func(access string) {
		t.Helper()
		data, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{
			"accessToken": access, "refreshToken": "r-" + access, "expiresAt": now.Add(6 * time.Hour).UnixMilli(),
		}})
		if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	save("old")
	refreshes, profiles := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			refreshes++
			fmt.Fprint(w, `{"access_token":"ours","expires_in":3600}`)
		case "/usage":
			if r.Header.Get("Authorization") == "Bearer old" {
				// Claude Code refreshes the login while this request runs.
				save("theirs")
				http.Error(w, "revoked", http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"five_hour":{"utilization":1,"resets_at":"2026-11-08T10:00:00Z"}}`)
		case "/profile":
			// The new login is another account's: the user switched.
			profiles++
			account := map[string]string{"Bearer old": "u1", "Bearer theirs": "u2"}[r.Header.Get("Authorization")]
			fmt.Fprintf(w, `{"account":{"uuid":%q,"has_claude_pro":true}}`, account)
		}
	}))
	defer server.Close()
	collector := &ClaudeCollector{Store: st, ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	for range 2 {
		if err := collector.Collect(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if refreshes != 0 || profiles != 2 {
		t.Fatalf("refreshes=%d profiles=%d", refreshes, profiles)
	}
	windows, err := st.Windows(context.Background(), Claude)
	if err != nil || len(windows) != 1 || windows[0].Account != "u2" {
		t.Fatalf("windows = %+v %v; want the reading under the account now signed in", windows, err)
	}
}

// A refresh that finds the saved login changed meanwhile, refreshed by Claude
// Code or another sign-in, leaves the newer login as it is.
func TestClaudeRefreshKeepsALoginChangedMeanwhile(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	save := func(access string, expires time.Time) {
		t.Helper()
		data, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{
			"accessToken": access, "refreshToken": "r-" + access, "expiresAt": expires.UnixMilli(),
		}})
		if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	save("old", now.Add(time.Minute))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Another account signs in while this refresh runs.
		save("other", now.Add(6*time.Hour))
		fmt.Fprint(w, `{"access_token":"ours","refresh_token":"r-ours","expires_in":3600}`)
	}))
	defer server.Close()
	collector := &ClaudeCollector{ConfigDir: dir, Now: func() time.Time { return now }, TokenURL: server.URL}
	token, err := collector.accessToken(context.Background(), "")
	if err != nil || token != "other" {
		t.Fatalf("token = %q %v", token, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if err != nil || !strings.Contains(string(data), `"r-other"`) || strings.Contains(string(data), "ours") {
		t.Fatalf("saved login = %s %v", data, err)
	}
}

// A reading is kept only under its account: without one it would show as a
// separate account. When the profile request fails, the account Claude Code
// keeps in its own state file is used; with neither, nothing is recorded.
func TestClaudeCollectorKeepsReadingsUnderTheirAccount(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	data, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": "a", "refreshToken": "r", "expiresAt": now.Add(6 * time.Hour).UnixMilli()}})
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	profileUp, profileCalls, usageCalls := false, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/profile":
			profileCalls++
			if !profileUp {
				http.Error(w, "busy", http.StatusTooManyRequests)
				return
			}
			fmt.Fprint(w, `{"account":{"uuid":"u1","email":"me@example.test","has_claude_max":true},"organization":{"uuid":"o1","rate_limit_tier":"default_claude_max_5x"}}`)
		case "/usage":
			usageCalls++
			fmt.Fprint(w, `{"five_hour":{"utilization":20,"resets_at":"2026-11-08T09:00:00Z"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	collector := &ClaudeCollector{Store: st, ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	window := func() (string, string) {
		t.Helper()
		windows, _ := st.Windows(context.Background(), Claude)
		if len(windows) != 1 {
			t.Fatalf("windows = %+v", windows)
		}
		return windows[0].Account, windows[0].Plan
	}
	// No profile and no state file: nothing is recorded.
	if err := collector.Collect(context.Background()); err == nil {
		t.Fatal("collect without any account succeeded")
	}
	if windows, _ := st.Windows(context.Background(), Claude); len(windows) != 0 || usageCalls != 0 {
		t.Fatalf("windows = %+v, usage calls = %d", windows, usageCalls)
	}
	// The state file names the signed-in account.
	state := `{"numStartups":3,"oauthAccount":{"accountUuid":"u1","emailAddress":"me@example.test","organizationUuid":"o1",` +
		`"organizationType":"claude_max","organizationRateLimitTier":"default_claude_max_5x"}}`
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if id, plan := window(); id != "u1/o1" || plan != "Max 5x" {
		t.Fatalf("window account = %s %s", id, plan)
	}
	// The profile is asked for again, and is used once it answers.
	profileUp = true
	now = now.Add(5 * time.Minute)
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if id, plan := window(); id != "u1/o1" || plan != "Max 5x" || profileCalls != 3 || collector.profileFor != "a" {
		t.Fatalf("window account = %s %s, profile calls = %d", id, plan, profileCalls)
	}
}

// The quota summary carries each group's weekly and 5-hour limits together.
func TestAntigravityCollectorReadsBothLimitsFromSummary(t *testing.T) {
	st := openTestStore(t)
	gemini := t.TempDir()
	daemon := filepath.Join(gemini, "antigravity", "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 8, 11, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case antigravityStatusPath:
			fmt.Fprint(w, `{"userStatus":{"email":"me@example.test","planStatus":{"planInfo":{"planName":"Pro"}}}}`)
		case antigravitySummaryPath:
			fmt.Fprint(w, `{"response":{"groups":[
				{"displayName":"Claude and GPT models","buckets":[
					{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0.92,"resetTime":"2026-11-15T00:00:00Z"},
					{"bucketId":"3p-5h","window":"5h","remainingFraction":0.9,"resetTime":"2026-11-08T16:10:00Z"}]},
				{"displayName":"Gemini 4 Argon","buckets":[
					{"bucketId":"gemini-argon-wtu-weekly","window":"weekly","remainingFraction":0,"resetTime":"2026-11-14T06:00:00Z"}]}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	data, _ := json.Marshal(map[string]any{"httpPort": server.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": "csrf"})
	if err := os.WriteFile(filepath.Join(daemon, "hub_1.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	collector := &AntigravityCollector{Store: st, GeminiHome: gemini, Now: func() time.Time { return now }}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest, _ := st.Latest(context.Background(), Antigravity, now)
	got := map[string]Window{}
	for _, w := range latest {
		got[w.Key] = w
	}
	if len(latest) != 3 || got["3p-weekly"].WindowMinutes != 10080 || got["3p-weekly"].LastPercent != 8 ||
		got["3p-5h"].WindowMinutes != 300 || got["3p-5h"].Label != "Claude and GPT models" || got["gemini-argon-wtu-weekly"].LastPercent != 100 {
		t.Fatalf("latest = %+v", latest)
	}
}

func TestAntigravityCollectorReadsDiscoveryAndGroupsVariants(t *testing.T) {
	st := openTestStore(t)
	gemini := t.TempDir()
	daemon := filepath.Join(gemini, "antigravity", "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	// First Claude Opus is out of its weekly quota; later only its 5-hour
	// window is reported, while Argon's weekly window nears its reset.
	models := `{"label":"Gemini 4 Argon (High)","modelId":"gemini-4-argon-high","quotaInfo":{"remainingFraction":0.25,"resetTime":"2026-11-10T06:00:00Z"}},
			{"label":"Gemini 4 Argon (Low)","modelId":"gemini-4-argon-tiered-xhigh","quotaInfo":{"remainingFraction":0.25,"resetTime":"2026-11-10T06:00:00Z"}},
			{"label":"Claude Opus 5.5 (High)","modelId":"claude-opus-5-5-high","quotaInfo":{"resetTime":"2026-11-12T09:00:00Z"}},
			{"label":"Tab","modelId":"tab_flash_lite_preview","quotaInfo":{"remainingFraction":1}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Codeium-Csrf-Token") != "csrf" || r.URL.Path != antigravityStatusPath {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"userStatus":{"email":"me@example.test","planStatus":{"planInfo":{"planName":"Pro"}},"cascadeModelConfigData":{"clientModelConfigs":[`+models+`]}}}`)
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	write := func(name string, port int, token string, age time.Duration) {
		data, _ := json.Marshal(map[string]any{"httpPort": port, "csrfToken": token})
		path := filepath.Join(daemon, name)
		os.WriteFile(path, data, 0o600)
		os.Chtimes(path, now.Add(-age), now.Add(-age))
	}
	write("hub_1.json", port, "csrf", time.Hour)
	write("hub_2.json", 1, "stale", 0)
	collector := &AntigravityCollector{Store: st, GeminiHome: gemini, Now: func() time.Time { return now }}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	windows, _ := st.Windows(context.Background(), Antigravity)
	got := map[string]Window{}
	for _, w := range windows {
		got[w.Key] = w
	}
	if len(windows) != 2 || got["gemini-4-argon:10080"].LastPercent != 75 || got["gemini-4-argon:10080"].Label != "Gemini 4 Argon" ||
		got["claude-opus-5-5:10080"].LastPercent != 100 {
		t.Fatalf("windows = %+v", windows)
	}
	now = time.Date(2026, 11, 10, 2, 0, 0, 0, time.UTC)
	models = `{"label":"Gemini 4 Argon (High)","modelId":"gemini-4-argon-high","quotaInfo":{"remainingFraction":0.2,"resetTime":"2026-11-10T06:00:00Z"}},
			{"label":"Claude Opus 5.5 (High)","modelId":"claude-opus-5-5-high","quotaInfo":{"remainingFraction":0.9,"resetTime":"2026-11-10T05:00:00Z"}}`
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest, _ := st.Latest(context.Background(), Antigravity, now)
	got = map[string]Window{}
	for _, w := range latest {
		got[w.Key] = w
	}
	if len(latest) != 3 || got["gemini-4-argon:10080"].LastPercent != 80 || got["claude-opus-5-5:300"].LastPercent != 10 ||
		got["claude-opus-5-5:10080"].LastPercent != 100 {
		t.Fatalf("latest = %+v", latest)
	}
	if err := os.RemoveAll(daemon); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(context.Background()); err != ErrAntigravityClosed {
		t.Fatalf("closed error = %v", err)
	}
}

func TestClaudePlanLabel(t *testing.T) {
	for _, tc := range []struct {
		display, orgType, rateTier, seat string
		max, pro                         bool
		want                             string
	}{
		{"Max 20x", "claude_max", "", "", true, false, "Max 20x"},
		{"", "claude_max", "default_claude_max_20x", "", true, false, "Max 20x"},
		{"", "claude_max", "default_claude_max_5x", "", true, false, "Max 5x"},
		{"", "claude_pro", "default_claude_ai", "", false, true, "Pro"},
		{"", "claude_team", "default_claude_max_5x", "team_tier_1", false, false, "Team · Premium"},
		{"", "claude_team", "", "team_standard", false, false, "Team · Standard"},
		{"", "claude_enterprise", "", "enterprise_usage_based", false, false, "Enterprise · Usage-based"},
		{"", "", "", "", true, false, "Max"},
		{"", "", "default_claude_zero", "", false, false, ""},
	} {
		if got := claudePlanLabel(tc.display, tc.orgType, tc.rateTier, tc.seat, tc.max, tc.pro); got != tc.want {
			t.Errorf("%+v = %q, want %q", tc, got, tc.want)
		}
	}
}

// Antigravity regroups its models: a bucket the summary stops naming leaves
// the current view, and its window ends where it was last seen.
func TestAntigravityCollectorRetiresRegroupedBuckets(t *testing.T) {
	st := openTestStore(t)
	gemini := t.TempDir()
	daemon := filepath.Join(gemini, "antigravity", "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	summary := `{"response":{"groups":[
		{"displayName":"Gemini Models","buckets":[
			{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.9,"resetTime":"2026-11-14T00:00:00Z"}]},
		{"displayName":"Gemini 4 Argon","buckets":[
			{"bucketId":"gemini-argon-wtu-weekly","window":"weekly","remainingFraction":0.5,"resetTime":"2026-11-14T06:00:00Z"}]}]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case antigravityStatusPath:
			fmt.Fprint(w, `{"userStatus":{"email":"me@example.test"}}`)
		case antigravitySummaryPath:
			fmt.Fprint(w, summary)
		}
	}))
	defer server.Close()
	data, _ := json.Marshal(map[string]any{"httpPort": server.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": "csrf"})
	if err := os.WriteFile(filepath.Join(daemon, "hub_1.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 8, 11, 0, 0, 0, time.UTC)
	collector := &AntigravityCollector{Store: st, GeminiHome: gemini, Now: func() time.Time { return now }}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	seen := now
	summary = `{"response":{"groups":[
		{"displayName":"Gemini Models","buckets":[
			{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.99,"resetTime":"2026-11-15T11:05:00Z"}]}]}}`
	now = now.Add(10 * time.Minute)
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest, _ := st.Latest(context.Background(), Antigravity, now)
	if len(latest) != 1 || latest[0].Key != "gemini-weekly" || latest[0].LastPercent != 1 {
		t.Fatalf("latest = %+v", latest)
	}
	windows, _ := st.Windows(context.Background(), Antigravity)
	ended := map[string]time.Time{}
	for _, w := range windows {
		if w.Key == "gemini-argon-wtu-weekly" {
			ended[w.Key] = w.EndedAt
		}
	}
	if !ended["gemini-argon-wtu-weekly"].Equal(seen) {
		t.Fatalf("argon ended at %v, want %v; windows = %+v", ended["gemini-argon-wtu-weekly"], seen, windows)
	}
}

// Each language server keeps its own copy of the summary: the freshest
// reading of each bucket wins, servers signed in elsewhere are left out, and a
// bucket that does not apply for now is not read as used up, nor does it hide
// another server's reading of the bucket.
func TestAntigravityCollectorTakesFreshestServer(t *testing.T) {
	st := openTestStore(t)
	gemini := t.TempDir()
	daemon := filepath.Join(gemini, "antigravity", "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	serve := func(email, summary string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case antigravityStatusPath:
				fmt.Fprintf(w, `{"userStatus":{"email":%q}}`, email)
			case antigravitySummaryPath:
				fmt.Fprint(w, summary)
			}
		}))
	}
	stale := serve("me@example.test", `{"response":{"groups":[{"displayName":"Claude and GPT models","buckets":[
		{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0.2,"resetTime":"2026-11-15T00:00:00Z"},
		{"bucketId":"3p-5h","window":"5h","remainingFraction":0.3,"resetTime":"2026-11-08T14:00:00Z"}]}]}}`)
	fresh := serve("me@example.test", `{"response":{"groups":[{"displayName":"Claude and GPT models","buckets":[
		{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0,"resetTime":"2026-11-15T00:00:00Z"},
		{"bucketId":"3p-5h","window":"5h","remainingFraction":0,"disabled":true,"resetTime":"2026-11-08T14:00:00Z"}]}]}}`)
	other := serve("someone@example.test", `{"response":{"groups":[{"displayName":"Claude and GPT models","buckets":[
		{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0.5,"resetTime":"2026-11-20T00:00:00Z"}]}]}}`)
	for _, s := range []*httptest.Server{stale, fresh, other} {
		defer s.Close()
	}
	now := time.Date(2026, 11, 8, 11, 0, 0, 0, time.UTC)
	for i, s := range []*httptest.Server{stale, fresh, other} {
		data, _ := json.Marshal(map[string]any{"httpPort": s.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": "csrf"})
		path := filepath.Join(daemon, fmt.Sprintf("hub_%d.json", i))
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		// The stale server's discovery file is the newest, so it answers first.
		modified := now.Add(-time.Duration(i) * time.Hour)
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	// The 5-hour bucket was last read while it still applied.
	if err := st.Observe(context.Background(), Observation{Provider: Antigravity, Account: "me@example.test", Key: "3p-5h",
		WindowMinutes: 300, UsedPercent: 60, ResetsAt: time.Date(2026, 11, 8, 14, 0, 0, 0, time.UTC), ObservedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	collector := &AntigravityCollector{Store: st, GeminiHome: gemini, Now: func() time.Time { return now }}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest, _ := st.Latest(context.Background(), Antigravity, now)
	got := map[string]Window{}
	for _, w := range latest {
		got[w.Key] = w
	}
	// The disabled copy of the 5-hour bucket reads nothing: the other server's
	// reading of it wins rather than the bucket reading full.
	if len(latest) != 2 || got["3p-weekly"].LastPercent != 100 || !got["3p-weekly"].ResetsAt.Equal(time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)) ||
		got["3p-5h"].LastPercent != 70 {
		t.Fatalf("latest = %+v", latest)
	}
}

// A bucket that does not apply while the weekly limit is used up may report no
// reset at all: it is still there, so its window does not end early.
func TestAntigravityDisabledBucketWithoutResetStays(t *testing.T) {
	st := openTestStore(t)
	gemini := t.TempDir()
	daemon := filepath.Join(gemini, "antigravity", "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case antigravityStatusPath:
			fmt.Fprint(w, `{"userStatus":{"email":"me@example.test"}}`)
		case antigravitySummaryPath:
			fmt.Fprint(w, `{"response":{"groups":[{"displayName":"Claude and GPT models","buckets":[
				{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0,"resetTime":"2026-11-15T00:00:00Z"},
				{"bucketId":"3p-5h","window":"5h","disabled":true}]}]}}`)
		}
	}))
	defer server.Close()
	data, _ := json.Marshal(map[string]any{"httpPort": server.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": "csrf"})
	if err := os.WriteFile(filepath.Join(daemon, "hub_0.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 8, 11, 0, 0, 0, time.UTC)
	reset := time.Date(2026, 11, 8, 14, 0, 0, 0, time.UTC)
	if err := st.Observe(context.Background(), Observation{Provider: Antigravity, Account: "me@example.test", Key: "3p-5h",
		WindowMinutes: 300, UsedPercent: 60, ResetsAt: reset, ObservedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	collector := &AntigravityCollector{Store: st, GeminiHome: gemini, Now: func() time.Time { return now }}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest, _ := st.Latest(context.Background(), Antigravity, now)
	got := map[string]Window{}
	for _, w := range latest {
		got[w.Key] = w
	}
	if w, ok := got["3p-5h"]; !ok || w.LastPercent != 60 || !w.ResetsAt.Equal(reset) {
		t.Fatalf("latest = %+v; want the 5-hour bucket kept at 60", latest)
	}
	windows, _ := st.Windows(context.Background(), Antigravity)
	for _, w := range windows {
		if w.Key == "3p-5h" && !w.EndedAt.IsZero() {
			t.Fatalf("5-hour window ended at %v, want still open", w.EndedAt)
		}
	}
}

// A limit that leaves the readings after its window reset on its own, as when
// the account was signed out until then, did not end early.
func TestRetiredLimitPastItsResetEndsOnItsOwn(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	reset := start.Add(5 * time.Hour)
	if err := st.Observe(ctx, Observation{Provider: Antigravity, Account: "a", Key: "bucket", WindowMinutes: 300,
		UsedPercent: 20, ResetsAt: reset, ObservedAt: start.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.retireLimits(ctx, Antigravity, "a", map[string]bool{}, reset.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var ended int64
	if err := st.db.QueryRowContext(ctx, `SELECT ended_at FROM windows WHERE provider=?`, Antigravity).Scan(&ended); err != nil || ended != 0 {
		t.Fatalf("window ended=%d, %v; want it to end at its reset", ended, err)
	}
	latest, err := st.Latest(ctx, Antigravity, reset.Add(time.Hour))
	if err != nil || len(latest) != 0 {
		t.Fatalf("latest = %+v, %v; want the limit retired", latest, err)
	}
}

// A 401 that a refresh cannot cure ends the pass: the usage endpoint is not
// asked without a login.
func TestClaudeCollectorStopsWhenTheRefreshFails(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	data, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{
		"accessToken": "revoked", "refreshToken": "r1", "expiresAt": now.Add(6 * time.Hour).UnixMilli(),
	}})
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	// The state file names the account, so only the login is missing.
	state := `{"oauthAccount":{"accountUuid":"u1","organizationUuid":"o1","organizationType":"claude_pro"}}`
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	usageCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		case "/usage":
			usageCalls++
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case "/profile":
			http.Error(w, "revoked", http.StatusUnauthorized)
		}
	}))
	defer server.Close()
	collector := &ClaudeCollector{Store: st, ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	err := collector.Collect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "invalid_grant") || usageCalls != 0 {
		t.Fatalf("err = %v, usage calls = %d; want the refresh error before any usage request", err, usageCalls)
	}
}

// Before 1.1.20 an Antigravity window ended at its last reading whenever its
// bucket was missing from one summary. Opening the store once reopens such a
// window when the bucket was read again after that end; a bucket never read
// again is gone and keeps its end, as do Claude's early resets.
func TestOpenReopensWindowsOfBucketsStillReported(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	week := start.Add(7 * 24 * time.Hour)
	observe := func(provider, key string, minutes int, percent float64, resets, at time.Time) {
		t.Helper()
		if err := st.Observe(ctx, Observation{Provider: provider, Account: "a", Key: key, WindowMinutes: minutes,
			UsedPercent: percent, ResetsAt: resets, ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	// Both buckets go missing an hour in, while their windows still run.
	observe(Antigravity, "3p-weekly", 10080, 100, week, start.Add(time.Hour))
	observe(Antigravity, "old-weekly", 10080, 30, week, start.Add(time.Hour))
	if err := st.retireLimits(ctx, Antigravity, "a", map[string]bool{}, start.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Only one is read again, in its next window.
	observe(Antigravity, "3p-weekly", 10080, 5, week.Add(7*24*time.Hour), week.Add(time.Hour))
	// A Claude window that reset early, then read again.
	observe(Claude, "seven_day", 10080, 50, week, start.Add(time.Hour))
	observe(Claude, "seven_day", 10080, 0, week, start.Add(2*time.Hour))
	observe(Claude, "seven_day", 10080, 3, week, start.Add(3*time.Hour))
	ended := func() map[string]int64 {
		t.Helper()
		rows, err := st.db.QueryContext(ctx, `SELECT provider,limit_key,ended_at FROM windows WHERE resets_at=?`, week.Unix())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var provider, key string
			var at int64
			if err := rows.Scan(&provider, &key, &at); err != nil {
				t.Fatal(err)
			}
			out[provider+"|"+key] = max(out[provider+"|"+key], at)
		}
		return out
	}
	if got := ended(); got[Antigravity+"|3p-weekly"] == 0 || got[Antigravity+"|old-weekly"] == 0 || got[Claude+"|seven_day"] == 0 {
		t.Fatalf("ended before upgrade = %v", got)
	}
	// The store above was opened after the repair; make it one from before.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM meta WHERE key=?`, "antigravity_reported_windows_reopened"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	got := ended()
	if got[Antigravity+"|3p-weekly"] != 0 || got[Antigravity+"|old-weekly"] != start.Add(time.Hour).Unix() ||
		got[Claude+"|seven_day"] != start.Add(2*time.Hour).Unix() {
		t.Fatalf("ended after upgrade = %v; want only the bucket read again reopened", got)
	}
	// The repair runs once: a window ended from here on keeps its end.
	if _, err := st.db.ExecContext(ctx, `UPDATE windows SET ended_at=last_seen WHERE provider=? AND limit_key=? AND resets_at=?`,
		Antigravity, "3p-weekly", week.Unix()); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	if got := ended(); got[Antigravity+"|3p-weekly"] == 0 {
		t.Fatalf("ended after reopening = %v; want the repair to run once", got)
	}
}

// timeRanges drops the homes of ranges.
func timeRanges(ranges []HomeRange) []TimeRange {
	out := make([]TimeRange, len(ranges))
	for i, r := range ranges {
		out[i] = r.TimeRange
	}
	return out
}

// A window's first reading can round its reset up a second. The window keeps
// the earliest reset read for it, from here on and, once, for windows stored
// before.
func TestWindowKeepsItsEarliestReset(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	at := time.Date(2026, 11, 27, 15, 11, 6, 0, time.UTC)
	reset := at.Add(5 * time.Hour)
	observe := func(percent float64, resets, observed time.Time) {
		t.Helper()
		if err := st.Observe(ctx, Observation{Provider: Codex, Account: "a", Key: "codex:300", WindowMinutes: 300,
			UsedPercent: percent, ResetsAt: resets, ObservedAt: observed}); err != nil {
			t.Fatal(err)
		}
	}
	resets := func() []int64 {
		t.Helper()
		var out []int64
		rows, err := st.db.QueryContext(ctx, `SELECT resets_at FROM windows ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var r int64
			if err := rows.Scan(&r); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	observe(1, reset.Add(time.Second), at)
	observe(2, reset, at.Add(time.Minute))
	observe(3, reset.Add(time.Second), at.Add(2*time.Minute))
	if got := resets(); len(got) != 1 || got[0] != reset.Unix() {
		t.Fatalf("resets = %v, want one window resetting at %d", got, reset.Unix())
	}
	// A window stored before keeps the rounded reset until the repair.
	if _, err := st.db.ExecContext(ctx, `UPDATE windows SET resets_at=?`, reset.Add(time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM meta WHERE key='window_resets_earliest'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got := resets(); len(got) != 1 || got[0] != reset.Unix() {
		t.Fatalf("resets after the repair = %v", got)
	}
}

// An account adopting history can find its window under several unknown
// accounts at once; the one window left takes in every copy. An unknown
// account named after no plan keeps the plan its windows report.
func TestAdoptedHistoryMergesEveryCopy(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	reset := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC).Unix()
	insert := func(account, plan string, first, last int64, maxPercent, lastPercent float64) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, `INSERT INTO windows(provider,account,plan,limit_key,label,window_minutes,resets_at,
			first_seen,last_seen,max_percent,last_percent) VALUES(?,?,?,'codex:10080','codex',10080,?,?,?,?,?)`,
			Codex, account, plan, reset, first, last, maxPercent, lastPercent); err != nil {
			t.Fatal(err)
		}
	}
	insert("acct", "plus", 100, 200, 5, 5)
	insert(HistoryPrefix+"plus:"+fmt.Sprint(reset), "plus", 50, 300, 7, 7)
	insert(HistoryPrefix+":"+fmt.Sprint(reset+1), "plus", 80, 250, 9, 6)
	unknown, err := st.HistoryAccounts(ctx, Codex)
	if err != nil || len(unknown) != 2 || unknown[0].Plan != "plus" || unknown[1].Plan != "plus" {
		t.Fatalf("unknown = %+v %v", unknown, err)
	}
	if err := st.adoptHistory(ctx, "acct", "plus", "codex:10080", time.Unix(reset, 0)); err != nil {
		t.Fatal(err)
	}
	windows, err := st.Windows(ctx, Codex)
	if err != nil || len(windows) != 1 {
		t.Fatalf("windows = %+v %v", windows, err)
	}
	w := windows[0]
	if w.Account != "acct" || w.FirstSeen.Unix() != 50 || w.LastSeen.Unix() != 300 || w.MaxPercent != 9 || w.LastPercent != 7 {
		t.Fatalf("window = %+v", w)
	}
}

// Copies whose resets drift, each close to the one before, are one window's
// however far the first is from the last, and all of what they and their
// readings tell stays. When the limit was last reported does too.
func TestAdoptedHistoryMergesWindowsWhoseResetsDrift(t *testing.T) {
	ctx := context.Background()
	reset := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC).Unix()
	copies := []struct {
		drift, last int64
		percent     float64
	}{{0, 700, 20}, {80, 800, 30}, {160, 950, 95}}
	for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		st := openTestStore(t)
		history := HistoryPrefix + "plus:" + fmt.Sprint(reset)
		for _, i := range order {
			account, c := "acct", copies[i]
			if i == 1 {
				account = history
			}
			execAll(t, st, fmt.Sprintf(`INSERT INTO windows(provider,account,plan,limit_key,label,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent)
					VALUES('codex','%s','plus','codex:300','codex',300,%d,%d,%d,%[5]v,%[5]v)`, account, reset+c.drift, reset-c.last, reset-1000+c.last, c.percent),
				fmt.Sprintf(`INSERT INTO readings(provider,account,limit_key,window_minutes,used_percent,resets_at,observed_at) VALUES('codex','%s','codex:300',300,%v,%d,%d)`,
					account, c.percent, reset+c.drift, reset-1000+c.last))
		}
		// Another window of the limit, and one of another limit, stay apart.
		execAll(t, st, fmt.Sprintf(`INSERT INTO windows(provider,account,plan,limit_key,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent)
				VALUES('codex','acct','plus','codex:300',300,%d,1,2,40,40),('codex','acct','plus','codex:10080',10080,%d,1,2,50,50)`, reset-18000, reset+80),
			fmt.Sprintf(`INSERT INTO latest(provider,account,limit_key,window_minutes,used_percent,resets_at,observed_at,reported_at) VALUES
				('codex','%s','codex:300',300,30,%d,%d,%d),('codex','acct','codex:300',300,95,%d,%d,%d)`,
				history, reset+80, reset-200, reset-10, reset+160, reset-50, reset-50))
		if err := st.adoptHistory(ctx, "acct", "plus", "codex:300", time.Unix(reset+80, 0)); err != nil {
			t.Fatal(err)
		}
		windows, err := st.Windows(ctx, Codex)
		if err != nil || len(windows) != 3 {
			t.Fatalf("%v: windows = %+v %v", order, windows, err)
		}
		for _, w := range windows {
			if w.Key == "codex:300" && w.MaxPercent != 40 && (w.ResetsAt.Unix() != reset || w.MaxPercent != 95 || w.LastPercent != 95 || w.FirstSeen.Unix() != reset-950 || w.LastSeen.Unix() != reset-50) {
				t.Errorf("%v: window = %+v", order, w)
			}
		}
		var readings, reported int64
		if _, err := sqlitedb.Row(ctx, st.db, []any{&readings}, `SELECT COUNT(*) FROM windows AS w JOIN readings AS r ON `+ofWindow+` WHERE w.max_percent=95`, toleranceSeconds); err != nil || readings != 3 {
			t.Errorf("%v: %d readings of the window, %v; want all 3", order, readings, err)
		}
		if _, err := sqlitedb.Row(ctx, st.db, []any{&reported}, `SELECT reported_at FROM latest WHERE account='acct' AND limit_key='codex:300'`); err != nil || reported != reset-10 {
			t.Errorf("%v: reported %d, %v; want %d", order, reported, err, reset-10)
		}
	}
}

// Antigravity running with no account signed in gives readings that belong to
// no one: none are kept, and the state says so.
func TestAntigravityCollectorKeepsNothingSignedOut(t *testing.T) {
	st := openTestStore(t)
	gemini := t.TempDir()
	daemon := filepath.Join(gemini, "antigravity", "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"userStatus":{"cascadeModelConfigData":{"clientModelConfigs":[{"label":"Gemini 4 Argon (High)","modelId":"gemini-4-argon-high","quotaInfo":{"remainingFraction":0.25,"resetTime":"2026-11-10T06:00:00Z"}}]}}}`)
	}))
	defer server.Close()
	data, _ := json.Marshal(map[string]any{"httpPort": server.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": "csrf"})
	if err := os.WriteFile(filepath.Join(daemon, "hub_1.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	collector := &AntigravityCollector{Store: st, GeminiHome: gemini, Now: func() time.Time { return now }}
	if err := collector.Collect(context.Background()); !errors.Is(err, ErrAntigravitySignedOut) {
		t.Fatalf("error = %v", err)
	}
	windows, _ := st.Windows(context.Background(), Antigravity)
	accounts, _ := st.Accounts(context.Background(), Antigravity)
	if len(windows) != 0 || len(accounts) != 0 {
		t.Fatalf("windows = %+v, accounts = %+v", windows, accounts)
	}
}

// A window that does not tell its use is not one at 0%.
func TestCodexWindowWithoutItsUseTellsNothing(t *testing.T) {
	at := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	line := func(primary string) string {
		return codexLine(at, "event_msg", fmt.Sprintf(`{"type":"token_count","rate_limits":{"primary":%s,"secondary":{"used_percent":0,"window_minutes":10080,"resets_at":1795000000}}}`, primary))
	}
	for primary, want := range map[string]string{
		`{"window_minutes":300,"resets_at":1794400000}`:                     "10080=0 ",
		`{"used_percent":null,"window_minutes":300,"resets_at":1794400000}`: "10080=0 ",
		`{"used_percent":7.5,"window_minutes":300,"resets_at":1794400000}`:  "300=7.5 10080=0 ",
	} {
		record := parseCodexRecord([]byte(line(primary)))
		snapshot, _ := record.snapshot()
		got := ""
		for _, w := range snapshot.windows {
			got += fmt.Sprintf("%d=%v ", w.WindowMinutes, w.UsedPercent)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", primary, got, want)
		}
	}
}
