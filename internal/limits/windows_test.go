package limits

import (
	"context"
	"testing"
	"time"
)

// Codex rounds a window's reset differently from reading to reading. The
// current limit resets when its window does, not at the last reading's second.
func TestLatestResetsWithItsWindow(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	reset := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for i, drift := range []time.Duration{0, 3 * time.Second} {
		if err := st.Observe(ctx, Observation{Provider: Codex, Account: "a", Key: "codex:300", WindowMinutes: 300, UsedPercent: float64(10 + i),
			ResetsAt: reset.Add(drift), ObservedAt: reset.Add(-time.Hour + time.Duration(i)*time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := st.Latest(ctx, Codex, reset.Add(-30*time.Minute))
	if err != nil || len(latest) != 1 || !latest[0].ResetsAt.Equal(reset) || latest[0].LastPercent != 11 {
		t.Fatalf("latest = %+v, %v; want the reset at %v", latest, err, reset)
	}
}

// A window last grew at the first reading of its highest usage, not at the
// repeats a lagging conversation still reports.
func TestWindowsTellWhenTheyLastGrew(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for _, r := range []struct {
		minute  int
		percent float64
	}{{1, 10}, {30, 25}, {40, 24}, {50, 25}, {90, 25}} {
		if err := st.Observe(ctx, Observation{Provider: Codex, Account: "a", Key: "codex:300", WindowMinutes: 300, UsedPercent: r.percent,
			ResetsAt: start.Add(5 * time.Hour), ObservedAt: start.Add(time.Duration(r.minute) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	windows, err := st.Windows(ctx, Codex)
	if err != nil || len(windows) != 1 || !windows[0].GrewAt.Equal(start.Add(30*time.Minute)) {
		t.Fatalf("windows = %+v, %v; want the last growth at 12:30", windows, err)
	}
}

// Claude can be used again between an early reset and the next reading: a
// clear fall under the same reset time is a reset all the same.
func TestClaudeEarlyResetUsedBeforeTheNextReading(t *testing.T) {
	reset := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	read := reset.Add(-2 * time.Hour)
	for _, tc := range []struct {
		name        string
		plan        string
		before, now float64
		gap         time.Duration
		ended       time.Time // zero when nothing was reset
	}{
		{"used again", "max", 95, 2, 5 * time.Minute, read.Add(-5 * time.Minute)},
		{"read again long after", "max", 95, 2, time.Hour, read.Add(-5 * time.Minute)},
		{"read again at once", "max", 95, 2, time.Minute, read.Add(-time.Minute)},
		{"a correction", "max", 95, 90, 5 * time.Minute, time.Time{}},
		{"a small fall", "max", 6, 1, 5 * time.Minute, time.Time{}},
		{"a raised limit", "max", 40, 10, 5 * time.Minute, time.Time{}},
		{"another plan", "pro", 95, 5, 5 * time.Minute, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			ctx := context.Background()
			for _, o := range []Observation{{Plan: tc.plan, UsedPercent: tc.before, ObservedAt: read.Add(-tc.gap)}, {Plan: "max", UsedPercent: tc.now, ObservedAt: read}} {
				o.Provider, o.Account, o.Key, o.WindowMinutes, o.ResetsAt = Claude, "a", "five_hour", 300, reset
				if err := st.Observe(ctx, o); err != nil {
					t.Fatal(err)
				}
			}
			windows, err := st.Windows(ctx, Claude)
			if err != nil {
				t.Fatal(err)
			}
			if tc.ended.IsZero() {
				if len(windows) != 1 || !windows[0].EndedAt.IsZero() {
					t.Fatalf("windows = %+v, want one", windows)
				}
				return
			}
			if len(windows) != 2 || !windows[1].EndedAt.Equal(tc.ended) || !windows[0].StartedAt.Equal(tc.ended) ||
				windows[1].MaxPercent != tc.before || windows[0].MaxPercent != tc.now {
				t.Fatalf("windows = %+v, want two split at %v", windows, tc.ended)
			}
		})
	}
}

// The times kept in memory follow what is recorded afterwards.
func TestCodexUsageRangesSeeLaterRecords(t *testing.T) {
	st, ctx := openTestStore(t), context.Background()
	at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	total := func(account string) (sum time.Duration) {
		t.Helper()
		ranges, err := st.CodexUsageRanges(ctx, account, at, at.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range ranges {
			sum += r.Until.Sub(r.Since)
		}
		return sum
	}
	record := func(minute int, account string) {
		t.Helper()
		if err := st.putUsageAccounts(ctx, "home", map[int64]string{at.Add(time.Duration(minute) * time.Minute).Unix(): account}); err != nil {
			t.Fatal(err)
		}
	}
	record(0, "a")
	record(10, "a")
	if a, b := total("a"), total("b"); a != 11*time.Minute || b != 0 {
		t.Fatalf("a %v, b %v", a, b)
	}
	record(5, "b")
	if a, b := total("a"), total("b"); a != 2*time.Minute || b != time.Minute {
		t.Fatalf("after b used it: a %v, b %v", a, b)
	}
}
