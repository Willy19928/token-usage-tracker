package limits

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A conversation from before account tracking whose only snapshot reads 0%
// of a window already counting down still belongs to that window's account.
// It is read before the conversation that first shows the window as used,
// whose reset drifted by a second, and both go to the account that adopts
// the window later.
func TestCodexZeroPercentOfCountingWindowNamesItsAccount(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	home := t.TempDir()
	write := func(day, name string, lines ...string) {
		t.Helper()
		dir := filepath.Join(home, "sessions", "2026", "11", day)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		body := ""
		for _, line := range lines {
			body += line
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 11, 10, 6, 0, 0, 0, time.UTC)
	now := start
	collector := &CodexCollector{Store: st, Homes: func() ([]string, error) { return []string{home}, nil }, Now: func() time.Time { return now }}
	first := time.Date(2026, 11, 4, 3, 35, 20, 0, time.UTC)
	reset := first.Add(6 * 24 * time.Hour)
	weekly := func(percent float64, reset time.Time) *codexWindow {
		return &codexWindow{UsedPercent: percent, WindowMinutes: 10080, ResetsAt: reset.Unix()}
	}
	write("04", "rollout-a.jsonl", rateLine(first, "plus", weekly(0, reset), nil))
	write("05", "rollout-b.jsonl", rateLine(first.Add(10*time.Minute), "plus", weekly(1, reset.Add(time.Second)), nil))
	// An untouched window slides: its reset is one window from the reading.
	sliding := first.Add(-2 * 24 * time.Hour)
	write("01", "rollout-c.jsonl", rateLine(sliding, "plus", weekly(0, sliding.Add(7*24*time.Hour)), nil))
	// Tracking begins now; every conversation so far is history.
	writeAuth(t, home, "a@example.test", "acct-a", "user-a", "plus")
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	windows, err := st.Windows(ctx, Codex)
	if err != nil || len(windows) != 1 {
		t.Fatalf("windows = %+v %v", windows, err)
	}
	history := windows[0].Account
	ranges, err := st.CodexUsageRanges(ctx, history, sliding.Add(-time.Hour), start)
	if err != nil {
		t.Fatal(err)
	}
	used := first
	want := fmt.Sprint([]TimeRange{{Since: used, Until: used.Add(11 * time.Minute)}})
	if fmt.Sprint(timeRanges(ranges)) != want {
		t.Fatalf("history ranges = %v, want %v", ranges, want)
	}

	// The signed-in account reads the same window: the whole history, the
	// 0% reading included, becomes its own.
	now = start.Add(time.Hour)
	write("10", "rollout-d.jsonl", rateLine(start.Add(30*time.Minute), "plus", weekly(4, reset), nil))
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	windows, err = st.Windows(ctx, Codex)
	if err != nil || len(windows) != 1 || windows[0].Account == history {
		t.Fatalf("windows after adoption = %+v %v", windows, err)
	}
	ranges, err = st.CodexUsageRanges(ctx, windows[0].Account, sliding.Add(-time.Hour), first.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// The account's next use, days later, carries the last time on to the end.
	want = fmt.Sprint([]TimeRange{{Since: used, Until: first.Add(time.Hour)}})
	if fmt.Sprint(timeRanges(ranges)) != want {
		t.Fatalf("adopted ranges = %v, want %v", ranges, want)
	}
	var left int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM codex_usage_accounts WHERE account LIKE ?`, HistoryPrefix+"%").Scan(&left); err != nil || left != 0 {
		t.Fatalf("history readings left = %d %v", left, err)
	}
}

// An installation upgraded from a version that gave such readings no account
// gets them once, from the windows it has recorded. Nothing recorded is
// changed: a window reassigned by hand keeps its account.
func TestCodexCountingMinutesAreBackfilledOnce(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "11", "04")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 10, 6, 0, 0, 0, time.UTC)
	collector := &CodexCollector{Store: st, Homes: func() ([]string, error) { return []string{home}, nil }, Now: func() time.Time { return start }}
	first := time.Date(2026, 11, 4, 3, 35, 20, 0, time.UTC)
	reset := first.Add(6 * 24 * time.Hour)
	weekly := func(percent float64) *codexWindow {
		return &codexWindow{UsedPercent: percent, WindowMinutes: 10080, ResetsAt: reset.Unix()}
	}
	body := rateLine(first, "plus", weekly(0), nil) + rateLine(first.Add(10*time.Minute), "plus", weekly(1), nil)
	if err := os.WriteFile(filepath.Join(dir, "rollout-a.jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	writeAuth(t, home, "a@example.test", "acct-a", "user-a", "plus")
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	// The state an earlier version leaves, after a hand edit of the account.
	used := first
	for _, stmt := range []string{
		`DELETE FROM meta WHERE key='codex_usage_accounts_rebuilt'`,
		`UPDATE windows SET account='edited'`,
		`UPDATE codex_usage_accounts SET account='edited'`,
	} {
		if _, err := st.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM codex_usage_accounts WHERE at=?`, used.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	ranges, err := st.CodexUsageRanges(ctx, "edited", used.Add(-time.Hour), start)
	want := fmt.Sprint([]TimeRange{{Since: used, Until: used.Add(11 * time.Minute)}})
	if err != nil || fmt.Sprint(timeRanges(ranges)) != want {
		t.Fatalf("ranges = %v %v, want %v", ranges, err, want)
	}
	windows, err := st.Windows(ctx, Codex)
	if err != nil || len(windows) != 1 || windows[0].Account != "edited" {
		t.Fatalf("windows = %+v %v", windows, err)
	}
	// Done once: a time removed later stays removed.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM codex_usage_accounts WHERE at=?`, used.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM codex_usage_accounts WHERE at=?`, used.Unix()).Scan(&n); err != nil || n != 0 {
		t.Fatalf("backfill ran again: %d %v", n, err)
	}
}
