package limits

import (
	"context"
	"fmt"
	"slices"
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
// far it got by then, not that it was still counting, and hides no later
// window.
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
	if w := windows[1]; !w.LastSeen.Equal(reset) || w.LastPercent != 55 || w.MaxPercent != 55 || !w.GrewAt.Equal(reset) {
		t.Errorf("window = %+v; want it at 55 by its reset", w)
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
// window's reset back to it, also after 1.2.2: that one left a reading of the
// two minutes after the reset beyond the window's end, and lost the higher of
// two or never charted it, also of a window that began at an early reset or has
// no reading at all. What 1.2.3 charted ahead of time goes again.
func TestOpenEndsReadingsAtTheReset(t *testing.T) {
	ctx := context.Background()
	ahead := time.Now().Add(24 * time.Hour).Unix()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	execAll(t, st,
		`INSERT INTO windows(provider,account,limit_key,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent) VALUES
			('antigravity','a','3p-5h',300,100000,90000,100300,60,60),('antigravity','a','3p-5h',300,200000,190000,200100,30,30),
			('antigravity','a','3p-5h',300,300000,290000,300000,95,95),('antigravity','a','3p-5h',300,400000,390000,400000,66,66),
			('antigravity','a','3p-5h',300,500000,490000,495000,70,60),('antigravity','a','3p-5h',300,600000,590000,590000,80,80)`,
		fmt.Sprintf(`INSERT INTO windows(provider,account,limit_key,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent,started_at,ended_at,reset_early) VALUES
			('antigravity','a','3p-weekly',10080,900000,500000,700000,90,90,0,700000,1),('antigravity','a','3p-weekly',10080,900000,710000,720000,60,50,700000,0,0),
			('antigravity','a','3p-weekly',10080,%d,%d,%[1]d,75,75,0,0,0)`, ahead, ahead-7000),
		fmt.Sprintf(`INSERT INTO readings(provider,account,limit_key,window_minutes,used_percent,resets_at,observed_at) VALUES
			('antigravity','a','3p-weekly',10080,90,900000,500000),('antigravity','a','3p-weekly',10080,50,900000,710000),
			('antigravity','a','3p-weekly',10080,55,%d,%d),('antigravity','a','3p-weekly',10080,75,%[1]d,%[1]d)`, ahead, ahead-7000),
		`INSERT INTO readings(provider,account,limit_key,window_minutes,used_percent,resets_at,observed_at) VALUES
			('antigravity','a','3p-5h',300,50,100000,90000),('antigravity','a','3p-5h',300,60,100000,100300),('antigravity','a','3p-5h',300,30,200000,190000),
			('antigravity','a','3p-5h',300,50,300000,300000),('antigravity','a','3p-5h',300,65,400000,399000),('antigravity','a','3p-5h',300,66,400003,400050),
			('antigravity','a','3p-5h',300,60,500000,490000)`,
		`DELETE FROM meta WHERE key='readings_end_at_their_windows_reset'`)
	for range 2 {
		st.Close()
		if st, err = Open(dir); err != nil {
			t.Fatal(err)
		}
		windows, err := st.Windows(ctx, Antigravity)
		got, weekly := "", ""
		for _, w := range slices.Backward(windows) {
			if w.WindowMinutes == 10080 {
				weekly += fmt.Sprintf("%d-%d %v %v %d\n", w.FirstSeen.Unix()-ahead, w.LastSeen.Unix()-ahead, w.MaxPercent, w.LastPercent, w.GrewAt.Unix()-ahead)
				continue
			}
			got += fmt.Sprintf("%d-%d %v %v %d\n", w.FirstSeen.Unix(), w.LastSeen.Unix(), w.MaxPercent, w.LastPercent, w.GrewAt.Unix())
		}
		if want := "90000-100000 60 60 100000\n190000-200000 30 30 190000\n290000-300000 95 95 300000\n" +
			"390000-400000 66 66 400000\n490000-500000 70 70 500000\n590000-600000 80 80 600000\n"; err != nil || got != want {
			t.Fatalf("windows = %v\n%swant\n%s", err, got, want)
		}
		if want := fmt.Sprintf("%d-%d 90 90 %[1]d\n%[3]d-%d 60 60 %[4]d\n-7000--7000 75 55 -7000\n",
			500000-ahead, 700000-ahead, 710000-ahead, 900000-ahead); weekly != want {
			t.Fatalf("weekly windows =\n%swant\n%s", weekly, want)
		}
		readings, err := st.Readings(ctx, time.Unix(0, 0), time.Unix(1<<40, 0))
		got = ""
		for _, r := range readings {
			got += fmt.Sprintf("%d=%v ", r.ObservedAt.Unix()%ahead, r.UsedPercent)
		}
		if want := "90000=50 100000=60 190000=30 300000=95 399000=65 400000=66 490000=60 500000=90 500000=70 600000=80 " +
			fmt.Sprintf("710000=50 900000=60 %d=55 ", ahead-7000); err != nil || got != want {
			t.Fatalf("readings = %v\n%s\nwant\n%s", err, got, want)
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

// The part before a reset keeps the plan it was read on, whatever the plan
// changed to later in the same window, and what is only read after the reset
// time splits nothing.
func TestSplitWindowsKeepTheirPlan(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	execAll(t, st,
		`INSERT INTO windows(provider,account,plan,limit_key,label,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent) VALUES
			('antigravity','a','Ultra','gemini-weekly','New',10080,1000000,500000,1000100,99,1)`,
		`INSERT INTO readings(provider,account,plan,limit_key,label,window_minutes,used_percent,resets_at,observed_at) VALUES
			('antigravity','a','Pro','gemini-weekly','Old',10080,99,1000000,600000),('antigravity','a','Pro','gemini-weekly','Old',10080,5,1000000,650000),
			('antigravity','a','Ultra','gemini-weekly','New',10080,40,1000000,700000),('antigravity','a','Ultra','gemini-weekly','New',10080,1,1000000,1000100)`,
		`DELETE FROM meta WHERE key IN ('readings_end_at_their_windows_reset','antigravity_early_resets_split')`)
	st.Close()
	if st, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	windows, err := st.Windows(ctx, Antigravity)
	if err != nil || len(windows) != 2 {
		t.Fatalf("windows = %+v, %v; want two", windows, err)
	}
	if w := windows[1]; w.Plan != "Pro" || w.Label != "Old" || w.MaxPercent != 99 || w.EndedAt.Unix() != 600000 {
		t.Errorf("first window = %+v", w)
	}
	if w := windows[0]; w.Plan != "Ultra" || w.Label != "New" || w.MaxPercent != 40 || w.StartedAt.Unix() != 600000 || w.LastSeen.Unix() != 1000000 {
		t.Errorf("second window = %+v", w)
	}
}

// After an early reset that kept the reset time, a reading made after that
// time is of the window running since: the server had forgotten the one before.
func TestReadingAfterTheResetIsOfTheWindowSinceAnEarlyReset(t *testing.T) {
	ctx := context.Background()
	reset := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	for _, since := range []float64{0, 10} {
		st := openTestStore(t)
		for _, r := range []struct {
			percent float64
			at      time.Duration
		}{{90, -3 * time.Hour}, {since, -2 * time.Hour}, {60, 5 * time.Minute}} {
			if err := st.Observe(ctx, Observation{Provider: Antigravity, Account: "a", Plan: "Pro", Key: "3p-5h", WindowMinutes: 300,
				UsedPercent: r.percent, ResetsAt: reset, ObservedAt: reset.Add(r.at)}); err != nil {
				t.Fatal(err)
			}
		}
		windows, err := st.Windows(ctx, Antigravity)
		if err != nil || len(windows) != 2 || windows[1].MaxPercent != 90 || !windows[1].EndedAt.Equal(reset.Add(-3*time.Hour)) ||
			windows[0].MaxPercent != 60 || !windows[0].LastSeen.Equal(reset) || !windows[0].StartedAt.Equal(windows[1].EndedAt) {
			t.Errorf("since at %v: windows = %+v, %v; want one of 90 and one of 60", since, windows, err)
		}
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
