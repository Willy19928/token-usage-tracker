package limits

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// switchRig drives a CodexCollector over synthetic rollouts at chosen times.
type switchRig struct {
	t         *testing.T
	st        *Store
	home, dir string
	now       time.Time
	collector *CodexCollector
	// restored makes every sign-in keep an old modification time, as a copy
	// that preserves times or a restore from backup does.
	restored bool
}

func newSwitchRig(t *testing.T, start time.Time, restored bool) *switchRig {
	t.Helper()
	r := &switchRig{t: t, st: openTestStore(t), home: t.TempDir(), now: start, restored: restored}
	r.dir = filepath.Join(r.home, "sessions", "2026", "11", "10")
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	r.collector = &CodexCollector{Store: r.st, Homes: func() ([]string, error) { return []string{r.home}, nil }, Now: func() time.Time { return r.now }}
	return r
}

func switchAccountID(name string) string { return "acct-" + name + "/user-" + name }

// signIn switches auth.json to name at written.
func (r *switchRig) signIn(name, plan string, written time.Time) {
	r.t.Helper()
	writeAuth(r.t, r.home, name+"@example.test", "acct-"+name, "user-"+name, plan)
	if r.restored {
		written = written.Add(-30 * 24 * time.Hour)
	}
	path := filepath.Join(r.home, "auth.json")
	if err := os.Chtimes(path, written, written); err != nil {
		r.t.Fatal(err)
	}
}

func (r *switchRig) write(file string, lines ...string) {
	r.t.Helper()
	f, err := os.OpenFile(filepath.Join(r.dir, file), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	for _, line := range lines {
		if _, err := f.WriteString(line); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *switchRig) collect(at time.Time) {
	r.t.Helper()
	r.now = at
	if err := r.collector.Collect(context.Background()); err != nil {
		r.t.Fatal(err)
	}
}

// windows indexes the recorded windows by account, key and reset.
func (r *switchRig) windows() map[string]Window {
	r.t.Helper()
	list, err := r.st.Windows(context.Background(), Codex, 100)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]Window{}
	for _, w := range list {
		if !w.EndedAt.IsZero() && w.EndedAt.Before(w.FirstSeen) {
			r.t.Fatalf("window ends before it was first seen: %+v", w)
		}
		out[w.Account+"|"+w.Key+"|"+w.ResetsAt.UTC().Format(time.RFC3339)] = w
	}
	return out
}

func windowID(account, key string, reset time.Time) string {
	return account + "|" + key + "|" + reset.UTC().Format(time.RFC3339)
}

func (r *switchRig) usedIn(account string, at time.Time) bool {
	r.t.Helper()
	minute := at.Truncate(time.Minute)
	ranges, err := r.st.CodexUsageRanges(context.Background(), account, minute, minute.Add(time.Minute))
	if err != nil {
		r.t.Fatal(err)
	}
	return len(ranges) == 1
}

func weekly(percent float64, reset time.Time) *codexWindow {
	return &codexWindow{UsedPercent: percent, WindowMinutes: 10080, ResetsAt: reset.Unix()}
}

func fiveHour(percent float64, reset time.Time) *codexWindow {
	return &codexWindow{UsedPercent: percent, WindowMinutes: 300, ResetsAt: reset.Unix()}
}

// A Plus account with only a weekly limit hands over to a Team account that
// is already in a weekly window, in the same conversation, and Codex writes
// the Team account's first snapshot before the pass notices the switch.
func TestCodexSwitchAcrossPlansBeforeThePassNotices(t *testing.T) {
	for _, restored := range []bool{false, true} {
		name := map[bool]string{false: "write time", true: "restored modification time"}[restored]
		t.Run(name, func(t *testing.T) {
			start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
			week := 7 * 24 * time.Hour
			r := newSwitchRig(t, start, restored)
			a, b := switchAccountID("a"), switchAccountID("b")
			r.signIn("b", "team", start)
			r.collect(start)
			bWeekly := start.Add(6 * 24 * time.Hour)
			r.write("rollout-b.jsonl", rateLine(start.Add(time.Minute), "team", fiveHour(3, start.Add(4*time.Hour)), weekly(17, bWeekly)))
			r.collect(start.Add(2 * time.Minute))

			r.signIn("a", "plus", start.Add(10*time.Minute))
			r.collect(start.Add(11 * time.Minute))
			// a uses up its weekly window, which resets early into a new one.
			first, second := start.Add(3*24*time.Hour), start.Add(41*time.Minute+week)
			r.write("rollout-a.jsonl",
				rateLine(start.Add(20*time.Minute), "plus", weekly(60, first), nil),
				rateLine(start.Add(40*time.Minute), "plus", weekly(100, first), nil),
				rateLine(start.Add(42*time.Minute), "plus", weekly(5, second), nil),
				rateLine(start.Add(60*time.Minute), "plus", weekly(100, second), nil))
			r.collect(start.Add(61 * time.Minute))

			// Switched to b at T; b's first snapshot lands 5s later, the pass 10s later.
			switched := start.Add(70 * time.Minute)
			r.signIn("b", "team", switched)
			bFive := switched.Add(5 * time.Hour)
			r.write("rollout-a.jsonl", rateLine(switched.Add(5*time.Second), "team", fiveHour(0, bFive), weekly(18, bWeekly)))
			r.collect(switched.Add(10 * time.Second))
			r.write("rollout-a.jsonl", rateLine(switched.Add(20*time.Second), "team", fiveHour(4, bFive), weekly(18, bWeekly)))
			r.collect(switched.Add(70 * time.Second))

			latest, err := r.st.Latest(context.Background(), Codex, switched.Add(2*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			current := map[string]Window{}
			for _, w := range latest {
				current[w.Account+"|"+w.Key] = w
			}
			if w, ok := current[a+"|codex:10080"]; !ok || w.LastPercent != 100 || !w.ResetsAt.Equal(second) || w.Plan != "plus" {
				t.Fatalf("a's current weekly = %+v (all %+v)", w, latest)
			}
			if w, ok := current[a+"|codex:300"]; ok {
				t.Fatalf("a gained b's 5-hour limit: %+v", w)
			}
			if w := current[b+"|codex:10080"]; w.LastPercent != 18 || !w.ResetsAt.Equal(bWeekly) {
				t.Fatalf("b's current weekly = %+v", w)
			}
			windows := r.windows()
			if w := windows[windowID(a, "codex:10080", first)]; !w.EndedAt.Equal(second.Add(-week)) || w.MaxPercent != 100 {
				t.Fatalf("a's first weekly window = %+v (all %+v)", w, windows)
			}
			if w := windows[windowID(a, "codex:10080", second)]; !w.EndedAt.IsZero() || w.MaxPercent != 100 {
				t.Fatalf("a's second weekly window = %+v", w)
			}
			if w, ok := windows[windowID(a, "codex:10080", bWeekly)]; ok {
				t.Fatalf("b's weekly window was recorded under a: %+v", w)
			}
			if w := windows[windowID(b, "codex:10080", bWeekly)]; w.MaxPercent != 18 {
				t.Fatalf("b's weekly window = %+v", w)
			}
			if !r.usedIn(b, switched.Add(5*time.Second)) || r.usedIn(a, switched.Add(5*time.Second)) {
				t.Fatal("the minute after the switch is not b's")
			}
		})
	}
}

// Two Team accounts: the new one's first snapshot, its weekly window still at
// 0%, lands a second before the pass that notices the switch, and the next
// one only after it. A snapshot the old account wrote just before the switch
// stays the old account's.
func TestCodexSwitchBetweenTeamAccountsBeforeThePassNotices(t *testing.T) {
	for _, restored := range []bool{false, true} {
		name := map[bool]string{false: "write time", true: "restored modification time"}[restored]
		t.Run(name, func(t *testing.T) {
			start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
			r := newSwitchRig(t, start, restored)
			b, c := switchAccountID("b"), switchAccountID("c")
			r.signIn("b", "team", start)
			r.collect(start)
			bWeekly := start.Add(5 * 24 * time.Hour)
			firstFive, secondFive := start.Add(3*time.Hour), start.Add(8*time.Hour+30*time.Minute)
			r.write("rollout-b.jsonl",
				rateLine(start.Add(time.Hour), "team", fiveHour(10, firstFive), weekly(20, bWeekly)),
				rateLine(start.Add(time.Hour+time.Minute), "team", fiveHour(10, firstFive), weekly(20, bWeekly)))
			r.collect(start.Add(time.Hour + 2*time.Minute))
			r.write("rollout-b.jsonl", rateLine(start.Add(3*time.Hour+30*time.Minute), "team", fiveHour(1, secondFive), weekly(21, bWeekly)))
			r.collect(start.Add(3*time.Hour + 31*time.Minute))

			switched := start.Add(5 * time.Hour)
			pass := switched.Add(time.Minute)
			r.signIn("c", "team", switched)
			// b's own last snapshot, 40s before the switch.
			r.write("rollout-b.jsonl", rateLine(switched.Add(-40*time.Second), "team", fiveHour(2, secondFive), weekly(21, bWeekly)))
			cFive, cWeekly := start.Add(5*time.Hour+42*time.Minute), start.Add(7*24*time.Hour-time.Hour)
			r.write("rollout-c.jsonl", rateLine(pass.Add(-time.Second), "team", fiveHour(2, cFive), weekly(0, cWeekly)))
			r.collect(pass)
			r.write("rollout-c.jsonl", rateLine(pass.Add(26*time.Second), "team", fiveHour(4, cFive), weekly(1, cWeekly)))
			r.collect(pass.Add(time.Minute))

			windows := r.windows()
			if w := windows[windowID(b, "codex:300", firstFive)]; !w.EndedAt.IsZero() || w.MaxPercent != 10 {
				t.Fatalf("b's first 5-hour window = %+v (all %+v)", w, windows)
			}
			if w := windows[windowID(b, "codex:300", secondFive)]; !w.EndedAt.IsZero() || w.MaxPercent != 2 {
				t.Fatalf("b's second 5-hour window = %+v (all %+v)", w, windows)
			}
			if w, ok := windows[windowID(b, "codex:300", cFive)]; ok {
				t.Fatalf("c's 5-hour window was recorded under b: %+v", w)
			}
			if w := windows[windowID(c, "codex:300", cFive)]; w.MaxPercent != 4 || !w.FirstSeen.Equal(pass.Add(-time.Second).Truncate(time.Second)) {
				t.Fatalf("c's 5-hour window = %+v (all %+v)", w, windows)
			}
			if w := windows[windowID(c, "codex:10080", cWeekly)]; w.MaxPercent != 1 {
				t.Fatalf("c's weekly window = %+v", w)
			}
			if !r.usedIn(c, pass.Add(-time.Second)) || !r.usedIn(c, pass.Add(26*time.Second)) || !r.usedIn(b, switched.Add(-40*time.Second)) {
				t.Fatal("usage minutes around the switch are misattributed")
			}
		})
	}
}

// A sign-in file whose modification time falls before the previous entry of
// the log, or after the pass, is logged when the pass sees it; one in between
// is logged when it was written.
func TestRecordAccountChangeKeepsTheSwitchWithinTheLog(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	record := func(id string, observed, changed time.Time) {
		t.Helper()
		if err := st.RecordAccountChange(ctx, Codex, "home", Account{ID: id}, observed, changed); err != nil {
			t.Fatal(err)
		}
	}
	at := func(when time.Time) string {
		t.Helper()
		account, err := st.AccountAt(ctx, Codex, "home", when)
		if err != nil {
			t.Fatal(err)
		}
		return account
	}
	record("a", start, start.Add(-time.Hour))
	record("b", start.Add(10*time.Minute), start.Add(-24*time.Hour)) // restored: too old
	if at(start.Add(9*time.Minute)) != "a" || at(start.Add(10*time.Minute)) != "b" {
		t.Fatal("an old modification time rewrote the log")
	}
	record("c", start.Add(20*time.Minute), start.Add(15*time.Minute))
	if at(start.Add(14*time.Minute)) != "b" || at(start.Add(15*time.Minute)) != "c" {
		t.Fatal("the switch was not logged when the file was written")
	}
	record("a", start.Add(30*time.Minute), start.Add(time.Hour)) // clock ahead
	if at(start.Add(29*time.Minute)) != "c" || at(start.Add(30*time.Minute)) != "a" {
		t.Fatal("a future modification time was logged")
	}
	// The same account again changes nothing.
	record("a", start.Add(40*time.Minute), start.Add(35*time.Minute))
	if switches, _ := st.accountSwitches(ctx, Codex, "home", start.Add(30*time.Minute), start.Add(time.Hour)); len(switches) != 0 {
		t.Fatalf("switches = %v", switches)
	}
}

// Windows read under the wrong account contradict the account's own readings:
// one of another plan, or one that began before the account's window was even
// first seen. Neither ends that window early, while a real early reset still
// does, even when a conversation still running reports the old window for a
// few minutes after it.
func TestWindowsIgnoreOverlapsThatContradictTheReadings(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	day, week := 24*time.Hour, 7*24*time.Hour
	observe := func(account, plan, key string, minutes int, reset, at time.Time, percent float64) {
		t.Helper()
		if err := st.Observe(ctx, Observation{Provider: Codex, Account: account, Plan: plan, Key: key, WindowMinutes: minutes,
			UsedPercent: percent, ResetsAt: reset, ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	weekly := func(plan string, reset, at time.Time, percent float64) {
		t.Helper()
		observe("a", plan, "codex:10080", 10080, reset, at, percent)
	}
	first := start.Add(week)
	weekly("plus", first, start.Add(time.Hour), 10)
	weekly("plus", first, start.Add(4*day), 100)
	// The real early reset, a minute after first was used up, and a reading of
	// the old window from a conversation that was still running.
	second := start.Add(4*day + time.Minute + week)
	weekly("plus", second, start.Add(4*day+2*time.Minute), 5)
	weekly("plus", first, start.Add(4*day+6*time.Minute), 100)
	// A Team account's window, read under this Plus one after the reset.
	stray := start.Add(2*day + week)
	weekly("team", stray, start.Add(4*day+10*time.Minute), 18)

	// On one plan: a 5-hour window first seen late in its span, its natural
	// successor, and another account's window that began before the first one
	// was ever seen.
	fiveHour := func(reset, at time.Time, percent float64) {
		t.Helper()
		observe("b", "team", "codex:300", 300, reset, at, percent)
	}
	used := start.Add(10 * time.Hour)
	fiveHour(used, start.Add(9*time.Hour), 10)
	fiveHour(used, start.Add(9*time.Hour+time.Minute), 10)
	next := start.Add(15*time.Hour + 10*time.Minute)
	fiveHour(next, start.Add(10*time.Hour+10*time.Minute), 1)
	misread := start.Add(11*time.Hour + 40*time.Minute)
	fiveHour(misread, start.Add(12*time.Hour), 2)

	windows, err := st.Windows(ctx, Codex, 20)
	if err != nil {
		t.Fatal(err)
	}
	ended := map[time.Time]time.Time{}
	for _, w := range windows {
		if !w.EndedAt.IsZero() && w.EndedAt.Before(w.FirstSeen) {
			t.Fatalf("window ends before it was first seen: %+v", w)
		}
		ended[w.ResetsAt] = w.EndedAt
	}
	if got := ended[first]; !got.Equal(second.Add(-week)) {
		t.Fatalf("first window ended %v, want the early reset %v (all %+v)", got, second.Add(-week), windows)
	}
	for _, reset := range []time.Time{second, stray, used, next, misread} {
		if got, ok := ended[reset]; !ok || !got.IsZero() {
			t.Fatalf("window resetting %v ended %v (all %+v)", reset, got, windows)
		}
	}
}
