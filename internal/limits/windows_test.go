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

// A window still reported after its reset is over: such a reading tells how
// far it got, not that it was still counting, and hides no later window. One
// that nothing else tells of is known as of its reset.
func TestReadingsAfterTheResetDoNotStretchTheWindow(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	reset := start.Add(5 * time.Hour)
	observe := func(percent float64, resets, at time.Time) {
		t.Helper()
		if err := st.Observe(ctx, Observation{Provider: Antigravity, Account: "a", Key: "3p-5h", WindowMinutes: 300,
			UsedPercent: percent, ResetsAt: resets, ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	next := reset.Add(5 * time.Hour)
	observe(50, reset, start.Add(4*time.Hour))
	observe(3, next, reset.Add(3*time.Minute))
	observe(40, reset, reset.Add(4*time.Minute))
	observe(55, reset, reset.Add(5*time.Minute))
	observe(20, start.Add(-time.Hour), start.Add(time.Hour))
	windows, err := st.Windows(ctx, Antigravity)
	if err != nil || len(windows) != 3 {
		t.Fatalf("windows = %+v, %v", windows, err)
	}
	if w := windows[1]; !w.LastSeen.Equal(start.Add(4*time.Hour)) || w.LastPercent != 50 || w.MaxPercent != 55 {
		t.Errorf("window = %+v; want it last read at 50 before its reset, and 55 at most", w)
	}
	if w := windows[2]; !w.LastSeen.Equal(w.ResetsAt) || !w.FirstSeen.Equal(w.ResetsAt) {
		t.Errorf("window only read later = %+v; want it as of its reset", w)
	}
	latest, err := st.Latest(ctx, Antigravity, reset.Add(6*time.Minute))
	if err != nil || len(latest) != 1 || !latest[0].ResetsAt.Equal(next) || latest[0].LastPercent != 3 {
		t.Errorf("latest = %+v, %v; want the window running now", latest, err)
	}
}

// Opening the store once brings what earlier versions recorded after a
// window's reset back to it.
func TestOpenEndsReadingsAtTheReset(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	execAll(t, st,
		`INSERT INTO windows(provider,account,limit_key,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent) VALUES
			('antigravity','a','3p-5h',300,100000,90000,100300,60,60),('antigravity','a','3p-5h',300,200000,190000,200100,30,30)`,
		`INSERT INTO readings(provider,account,limit_key,window_minutes,used_percent,resets_at,observed_at) VALUES
			('antigravity','a','3p-5h',300,50,100000,90000),('antigravity','a','3p-5h',300,60,100000,100300),('antigravity','a','3p-5h',300,30,200000,190000)`,
		`DELETE FROM meta WHERE key='windows_read_until_their_reset'`)
	for range 2 {
		st.Close()
		if st, err = Open(dir); err != nil {
			t.Fatal(err)
		}
		windows, err := st.Windows(ctx, Antigravity)
		if err != nil || len(windows) != 2 || windows[1].LastSeen.Unix() != 100000 || windows[1].MaxPercent != 60 || windows[0].LastSeen.Unix() != 200100 {
			t.Fatalf("windows = %+v, %v", windows, err)
		}
		readings, err := st.Readings(ctx, time.Unix(0, 0), time.Unix(1<<40, 0))
		if err != nil || len(readings) != 3 || readings[1].ObservedAt.Unix() != 100000 || readings[1].UsedPercent != 60 {
			t.Fatalf("readings = %+v, %v", readings, err)
		}
	}
}

// Antigravity can reset a limit early and keep its reset time. Its window ends
// where it was last read, and the next one starts there; use given back bit by
// bit resets nothing. A database that recorded both as one window is split.
func TestAntigravityEarlyResetKeepingItsTime(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	reset := start.Add(7 * 24 * time.Hour)
	hour := func(h int) time.Time { return start.Add(time.Duration(h) * time.Hour) }
	for _, r := range []struct {
		hour    int
		percent float64
	}{{1, 40}, {2, 99.4}, {3, 95.9}, {4, 99.4}, {5, 99.4}, {21, 1}, {22, 0.02}, {23, 0}, {24, 27.3}, {25, 24.1}} {
		if err := st.Observe(ctx, Observation{Provider: Antigravity, Account: "a", Plan: "Pro", Key: "gemini-weekly", Label: "Gemini Models",
			WindowMinutes: 10080, UsedPercent: r.percent, ResetsAt: reset, ObservedAt: hour(r.hour)}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, ended time.Time) {
		t.Helper()
		windows, err := st.Windows(ctx, Antigravity)
		if err != nil || len(windows) != 2 {
			t.Fatalf("%s: windows = %+v, %v; want two", when, windows, err)
		}
		if w := windows[1]; !w.EndedAt.Equal(ended) || w.MaxPercent != 99.4 || w.LastPercent != 99.4 || !w.StartedAt.IsZero() {
			t.Errorf("%s: first window = %+v; want it ended at %v", when, w, ended)
		}
		if w := windows[0]; !w.StartedAt.Equal(ended) || !w.FirstSeen.Equal(hour(21)) || !w.LastSeen.Equal(hour(25)) ||
			w.MaxPercent != 27.3 || w.LastPercent != 24.1 || !w.EndedAt.IsZero() {
			t.Errorf("%s: second window = %+v; want it from %v", when, w, ended)
		}
		latest, err := st.Latest(ctx, Antigravity, hour(26))
		if err != nil || len(latest) != 1 || !latest[0].StartedAt.Equal(ended) || latest[0].LastPercent != 24.1 {
			t.Errorf("%s: latest = %+v, %v", when, latest, err)
		}
	}
	check("read", hour(5))
	// As a version before the split recorded it.
	execAll(t, st, `DELETE FROM windows WHERE started_at>0`,
		`UPDATE windows SET ended_at=0,reset_early=0,last_percent=24.1,last_seen=(SELECT MAX(observed_at) FROM latest)`,
		`DELETE FROM meta WHERE key='antigravity_early_resets_split'`)
	for range 2 {
		st.Close()
		if st, err = Open(dir); err != nil {
			t.Fatal(err)
		}
		// The reading like the one before it was not kept.
		check("split", hour(4))
	}
}

// A limit that left the readings and is back goes on; one that also fell far
// was reset meanwhile.
func TestAntigravityLimitBackAfterAReset(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for percent, want := range map[float64]int{81: 1, 2: 2} {
		st := openTestStore(t)
		observe := func(percent float64, at time.Time) {
			t.Helper()
			if err := st.Observe(ctx, Observation{Provider: Antigravity, Account: "a", Key: "3p-weekly", WindowMinutes: 10080,
				UsedPercent: percent, ResetsAt: start.Add(7 * 24 * time.Hour), ObservedAt: at}); err != nil {
				t.Fatal(err)
			}
		}
		observe(80, start.Add(time.Hour))
		if err := st.retireLimits(ctx, Antigravity, "a", map[string]bool{}, start.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		observe(percent, start.Add(3*time.Hour))
		if windows, err := st.Windows(ctx, Antigravity); err != nil || len(windows) != want || !windows[0].EndedAt.IsZero() {
			t.Errorf("back at %v: windows = %+v, %v; want %d", percent, windows, err, want)
		}
	}
}
