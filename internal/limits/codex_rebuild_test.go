package limits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/fspath/heldtest"
	"tokenusage/internal/sqlitedb"
)

const (
	forkedParent = "01900000-1000-7000-8000-000000000001"
	forkedChild  = "01900000-3000-7000-8000-000000000002"
	forkedTurn   = "01900000-3100-7000-8000-000000000005"
)

func codexLine(at time.Time, kind, payload string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":%q,"payload":%s}`+"\n", at.Format(time.RFC3339Nano), kind, payload)
}

func forkMeta(at time.Time) string {
	return codexLine(at, "session_meta", fmt.Sprintf(`{"id":%q,"forked_from_id":%q}`, forkedChild, forkedParent)) +
		codexLine(at, "session_meta", fmt.Sprintf(`{"id":%q}`, forkedParent))
}

func ownRequest(at time.Time) string {
	return codexLine(at, "event_msg", fmt.Sprintf(`{"type":"task_started","turn_id":%q,"started_at":%d}`, forkedTurn, at.Unix())) +
		codexLine(at, "token_usage_record", fmt.Sprintf(`{"thread_id":%q,"turn_id":%q,"response_id":"own"}`, forkedChild, forkedTurn))
}

// countWithoutLimits is a token count as a provider without limits gives it.
func countWithoutLimits(at time.Time, total int64) string {
	return codexLine(at, "event_msg", fmt.Sprintf(`{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d}},"rate_limits":{"primary":null,"secondary":null}}`, total))
}

func readingTimes(t *testing.T, st *Store) string {
	t.Helper()
	list, err := st.Readings(context.Background(), time.Unix(0, 0), time.Unix(1<<40, 0))
	if err != nil {
		t.Fatal(err)
	}
	out := ""
	for _, r := range list {
		out += fmt.Sprintf("%s=%v ", r.ObservedAt.Format("15:04:05"), r.UsedPercent)
	}
	return out
}

// A fork's copy of its parent's history is no reading of its own, and nothing
// of it is read before its own records begin.
func TestCodexForkReadsOnlyItsOwnRecords(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.collect(start)
	asked, forked := start.Add(time.Minute+5*time.Second), start.Add(time.Hour+5*time.Second)
	r.write("rollout-a.jsonl", codexLine(asked, "session_meta", fmt.Sprintf(`{"id":%q}`, forkedParent)), rateLine(asked, "plus", weekly(20, reset), nil))
	r.write("rollout-b.jsonl", forkMeta(forked), rateLine(forked, "plus", weekly(20, reset), nil))
	r.collect(forked.Add(10 * time.Minute))
	r.collect(forked.Add(11 * time.Minute))
	if got := readingTimes(t, r.st); got != "00:01:05=20 " || usedBy(t, r.st, forked) != "" {
		t.Fatalf("before the fork's own records: %s", got)
	}
	own := forked.Add(20 * time.Minute)
	r.write("rollout-b.jsonl", ownRequest(own), rateLine(own.Add(time.Minute), "plus", weekly(35, reset), nil))
	r.collect(own.Add(10 * time.Minute))
	if got := readingTimes(t, r.st); got != "00:01:05=20 01:21:05=35 " {
		t.Fatalf("readings = %s", got)
	}
	if usedBy(t, r.st, forked) != "" || usedBy(t, r.st, own) != switchAccountID("a") {
		t.Fatal("the fork's use is not at its own requests")
	}
}

// Another thread's request, whose record a rollout can hold or open on, is no
// use of this one, nor is the token count that repeats it. A token count
// without limits tells its time all the same.
func TestCodexTimesAreOfTheThreadsOwnRequests(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.collect(start)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes)*time.Minute + 7*time.Second) }
	r.write("rollout-a.jsonl", codexLine(at(1), "session_meta", `{"id":"own"}`),
		codexLine(at(1), "compacted", `{"latest_token_usage_record":{"thread_id":"other","turn_id":"x"}}`),
		countWithoutLimits(at(2), 500),
		codexLine(at(3), "token_usage_record", `{"thread_id":"other","turn_id":"x"}`),
		countWithoutLimits(at(10), 700), countWithoutLimits(at(12), 900), countWithoutLimits(at(14), 900),
		codexLine(at(20), "token_usage_record", `{"thread_id":"own","turn_id":"y"}`))
	r.collect(start.Add(5 * time.Hour))
	for minute, want := range map[int]bool{1: false, 2: false, 3: false, 10: false, 12: true, 14: false, 20: true} {
		if got := usedBy(t, r.st, at(minute)) != ""; got != want {
			t.Errorf("minute %d used = %v, want %v", minute, got, want)
		}
	}
}

// Earlier versions took readings and times from a fork's copied history.
// Upgrading removes them once, with what they made of their window, and
// leaves what no rollout on disk can tell of.
func TestCodexReadingsFromCopiesAreRemovedOnce(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	a := switchAccountID("a")
	reset, goneReset := start.Add(3*24*time.Hour), start.Add(4*24*time.Hour)
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.collect(start)
	asked, forked := start.Add(10*time.Minute+5*time.Second), start.Add(time.Hour+5*time.Second)
	own := forked.Add(20 * time.Minute)
	r.write("rollout-a.jsonl", codexLine(asked, "session_meta", fmt.Sprintf(`{"id":%q}`, forkedParent)), rateLine(asked, "plus", weekly(20, reset), nil))
	r.write("rollout-b.jsonl", forkMeta(forked), rateLine(forked, "plus", weekly(20, reset), nil),
		rateLine(forked, "plus", fiveHour(9, goneReset), nil), ownRequest(own))
	r.collect(own.Add(10 * time.Minute))
	dump := func() string {
		windows, err := r.st.Windows(ctx, Codex)
		if err != nil {
			t.Fatal(err)
		}
		latest, err := r.st.Latest(ctx, Codex, own)
		if err != nil {
			t.Fatal(err)
		}
		spans, err := r.st.usageSpans(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s\n%+v\n%+v\n%+v", readingTimes(t, r.st), windows, latest, spans)
	}
	clean := dump()

	// The state an earlier version leaves: its own copies, the minutes 1.1.23
	// kept, and a window that only a copy tells of any more.
	elsewhere := start.Add(-24 * time.Hour)
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO readings VALUES('codex',?,'codex:10080','plus','codex',10080,20,?,?)`, []any{a, reset.Unix(), forked.Unix()}},
		{`UPDATE windows SET last_seen=?`, []any{forked.Unix()}},
		{`UPDATE latest SET observed_at=?`, []any{forked.Unix()}},
		{`INSERT INTO codex_usage_accounts VALUES(?,?,?)`, []any{r.home, forked.Unix(), a}},
		{`INSERT INTO codex_usage_accounts VALUES(?,?,'b')`, []any{r.home, asked.Truncate(time.Minute).Unix()}},
		{`INSERT INTO codex_usage_accounts VALUES(?,?,'c')`, []any{r.home, elsewhere.Unix()}},
		{`INSERT INTO readings VALUES('codex','gone','codex:300','plus','codex',300,9,?,?)`, []any{goneReset.Unix(), forked.Unix()}},
		{`INSERT INTO windows(provider,account,plan,limit_key,label,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent)
			VALUES('codex','gone','plus','codex:300','codex',300,?,?,?,9,9)`, []any{goneReset.Unix(), forked.Unix(), forked.Unix()}},
		{`DELETE FROM meta WHERE key=?`, []any{codexReadingsRebuilt}},
	} {
		if _, err := r.st.db.Exec(stmt.query, stmt.args...); err != nil {
			t.Fatalf("%s: %v", stmt.query, err)
		}
	}
	r.st.forgetSpans()
	r.collect(own.Add(11 * time.Minute))
	for at, want := range map[time.Time]string{asked: a, forked: "", own: a, asked.Truncate(time.Minute): "", elsewhere: "c"} {
		if got := usedBy(t, r.st, at); got != want {
			t.Errorf("account at %v = %q, want %q", at, got, want)
		}
	}
	upgraded := dump()
	var gone int
	if err := r.st.db.QueryRow(`SELECT COUNT(*) FROM readings WHERE account='gone'`).Scan(&gone); err != nil || gone != 1 {
		t.Errorf("readings only a copy tells of = %d %v", gone, err)
	}
	if _, err := r.st.db.Exec(`DELETE FROM meta WHERE key=?`, codexReadingsRebuilt); err != nil {
		t.Fatal(err)
	}
	r.collect(own.Add(12 * time.Minute))
	if again := dump(); again != upgraded {
		t.Errorf("a second pass changed\n%s\nto\n%s", upgraded, again)
	}
	for _, table := range []string{"readings", "windows"} {
		if _, err := r.st.db.Exec(`DELETE FROM ` + table + ` WHERE account='gone'`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.st.db.Exec(`DELETE FROM codex_usage_accounts WHERE account='c'`); err != nil {
		t.Fatal(err)
	}
	r.st.forgetSpans()
	if got := dump(); got != clean {
		t.Errorf("upgraded to\n%s\nwant\n%s", got, clean)
	}
	// A window removed since stays removed.
	if _, err := r.st.db.Exec(`DELETE FROM windows; DELETE FROM meta WHERE key='` + codexReadingsRebuilt + `'`); err != nil {
		t.Fatal(err)
	}
	r.collect(own.Add(13 * time.Minute))
	if windows, err := r.st.Windows(ctx, Codex); err != nil || len(windows) != 0 {
		t.Errorf("removed windows came back: %+v %v", windows, err)
	}
}

// A conversation left idle can be the last to tell of a limit, of a window that
// is over. The current limit rebuilt is the one of the window that runs, whether
// or not the one over is still recorded.
func TestCodexRebuiltLatestIsOfTheRunningWindow(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	over, runs := at(1000), start.Add(5*time.Hour)
	for _, recorded := range []bool{true, false} {
		r := newSwitchRig(t, start, false)
		r.signIn("a", "plus", start)
		r.collect(start)
		r.write("rollout-a.jsonl", codexLine(at(2000), "session_meta", `{"id":"a"}`), rateLine(at(2000), "plus", fiveHour(10, runs), nil))
		r.write("rollout-b.jsonl", codexLine(at(900), "session_meta", `{"id":"b"}`), rateLine(at(900), "plus", fiveHour(95, over), nil),
			rateLine(at(2005), "plus", fiveHour(95, over), nil))
		r.collect(at(2100))
		if !recorded {
			execAll(t, r.st, fmt.Sprintf(`DELETE FROM windows WHERE resets_at=%d`, over.Unix()), fmt.Sprintf(`DELETE FROM readings WHERE resets_at=%d`, over.Unix()))
		}
		want := everything(t, r.st)
		for _, lost := range []string{`DELETE FROM latest`, `UPDATE latest SET used_percent=95`} {
			execAll(t, r.st, lost, `DELETE FROM meta WHERE key='`+codexReadingsRebuilt+`'`)
			r.collect(at(2200))
			latest, err := r.st.Latest(ctx, Codex, at(2200))
			if err != nil || len(latest) != 1 || !latest[0].ResetsAt.Equal(runs) {
				t.Errorf("window over recorded %v, %s: latest = %+v, %v", recorded, lost, latest, err)
			}
			if got := everything(t, r.st); lost == `DELETE FROM latest` && got != want {
				t.Errorf("window over recorded %v: rebuilt to\n%swant\n%s", recorded, got, want)
			}
		}
	}
}

// A version before 1.1.24 read a rewritten rollout at its one time. Upgrading
// moves its readings to their turns' times.
func TestCodexReadingsOfARewrittenRolloutMoveOnce(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	flat := start.Add(time.Minute + 3*time.Second)
	ended := flat.Add(2 * time.Hour)
	f.now = ended.Add(time.Hour)
	f.write(t, codexLine(flat, "session_meta", `{"id":"t"}`)+
		codexLine(flat, "event_msg", fmt.Sprintf(`{"type":"task_started","turn_id":"turn-1","started_at":%d}`, flat.Add(time.Hour).Unix()))+
		requestLine(flat, "turn-1")+rateLine(flat, "plus", weekly(30, start.Add(90*time.Hour)), nil)+
		codexLine(flat, "event_msg", fmt.Sprintf(`{"type":"task_complete","turn_id":"turn-1","completed_at":%d}`, ended.Unix())))
	f.collect(t)
	want := readingTimes(t, f.st)
	if want != "23:01:03=30 " {
		t.Fatalf("live readings = %s", want)
	}
	for _, stmt := range []string{`UPDATE readings SET observed_at=%d`, `UPDATE windows SET first_seen=%[1]d,last_seen=%[1]d`,
		`UPDATE latest SET observed_at=%d`, `UPDATE codex_usage_accounts SET at=%d`} {
		if _, err := f.st.db.Exec(fmt.Sprintf(stmt, flat.Unix())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.st.db.Exec(`UPDATE file_cursors SET flat=0; DELETE FROM meta WHERE key='` + codexReadingsRebuilt + `'`); err != nil {
		t.Fatal(err)
	}
	f.collect(t)
	windows, err := f.st.Windows(context.Background(), Codex)
	if err != nil || len(windows) != 1 || !windows[0].FirstSeen.Equal(ended) || !windows[0].LastSeen.Equal(ended) {
		t.Errorf("windows = %+v %v", windows, err)
	}
	if got := readingTimes(t, f.st); got != want || usedBy(t, f.st, flat) != "" || usedBy(t, f.st, ended) == "" {
		t.Errorf("readings = %s, want %s", got, want)
	}
	if c, err := f.st.cursor(context.Background(), f.path); err != nil || !c.flat {
		t.Errorf("cursor = %+v %v", c, err)
	}
}

// A rollout read by a version that kept nothing to tell a rewrite by is read
// again once it changes, at the same length too.
func TestCodexRolloutChangedSinceAnEarlierVersionIsReadAgain(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	reset := start.Add(90 * time.Hour)
	f.now = start.Add(time.Hour)
	f.write(t, rateLine(start.Add(time.Minute), "plus", weekly(10, reset), nil))
	f.collect(t)
	if _, err := f.st.db.Exec(`UPDATE file_cursors SET boundary='',modified=0`); err != nil {
		t.Fatal(err)
	}
	f.write(t, rateLine(start.Add(2*time.Minute), "plus", weekly(20, reset), nil))
	f.collect(t)
	if got := readingTimes(t, f.st); got != "21:01:00=10 21:02:00=20 " {
		t.Fatalf("readings = %s", got)
	}
}

// A signed-out server says nothing about the others.
func TestAntigravityCollectorPassesOverASignedOutServer(t *testing.T) {
	st := openTestStore(t)
	gemini := t.TempDir()
	daemon := filepath.Join(gemini, "antigravity", "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 8, 11, 0, 0, 0, time.UTC)
	for i, email := range []string{"", "me@example.test", "closed"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == antigravityStatusPath {
				fmt.Fprintf(w, `{"userStatus":{"email":%q}}`, email)
				return
			}
			fmt.Fprint(w, `{"response":{"groups":[{"displayName":"g","buckets":[{"bucketId":"w","window":"weekly","remainingFraction":0.4,"resetTime":"2026-11-15T00:00:00Z"}]}]}}`)
		}))
		defer server.Close()
		if email == "closed" {
			server.Close()
		}
		data, _ := json.Marshal(map[string]any{"httpPort": server.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": "csrf"})
		path := filepath.Join(daemon, fmt.Sprintf("hub_%d.json", i))
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		modified := now.Add(-time.Duration(i) * time.Hour)
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	collector := &AntigravityCollector{Store: st, GeminiHome: gemini, Now: func() time.Time { return now }}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if latest, _ := st.Latest(context.Background(), Antigravity, now); len(latest) != 1 || latest[0].Account != "me@example.test" || latest[0].LastPercent != 60 {
		t.Fatalf("latest = %+v", latest)
	}
	if err := os.Remove(filepath.Join(daemon, "hub_1.json")); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(context.Background()); !errors.Is(err, ErrAntigravitySignedOut) {
		t.Fatalf("only a signed-out server: %v", err)
	}
}

// CLAUDE_CONFIG_DIR may name several folders here: the limits use the first
// with a login, or else the first.
func TestClaudeLoginAmongSeveralConfigFolders(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", " "+first+" , "+second+",")
	c := &ClaudeCollector{}
	if got := c.credentialsPath(); got != filepath.Join(first, claudeCredentials) {
		t.Errorf("without a login = %s", got)
	}
	if err := os.WriteFile(filepath.Join(second, claudeCredentials), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, state := c.credentialsPath(), c.statePath(); got != filepath.Join(second, claudeCredentials) || state != filepath.Join(second, ".claude.json") {
		t.Errorf("with a login = %s, %s", got, state)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home, _ := os.UserHomeDir()
	if got, state := c.credentialsPath(), c.statePath(); got != filepath.Join(home, ".claude", claudeCredentials) || state != filepath.Join(home, ".claude.json") {
		t.Errorf("by default = %s, %s", got, state)
	}
}

// While a rollout cannot be read, nothing it may have told is removed, and once
// it can be, or is left, what no rollout told is.
func TestCodexRebuildWaitsForAnUnreadableRollout(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	at := start.Add(time.Minute + 5*time.Second)
	// A fork's copy of its parent's record has the time of another rollout's
	// own one.
	fork := codexLine(at, "session_meta", `{"id":"fork","forked_from_id":"parent"}`) + codexLine(at, "session_meta", `{"id":"parent"}`) +
		codexLine(at, "event_msg", `{"type":"task_started","turn_id":"a"}`) + rateLine(at, "plus", weekly(20, reset), nil)
	own := rateLine(at, "plus", weekly(20, reset), nil)
	for _, c := range []struct{ held, readable bool }{{false, true}, {false, false}, {true, true}} {
		readable := c.readable
		r := newSwitchRig(t, start, false)
		r.signIn("a", "plus", start)
		r.write("rollout-b.jsonl", own)
		r.write("rollout-c.jsonl", rateLine(at.Add(time.Minute), "plus", weekly(30, reset), nil))
		r.collect(at.Add(10 * time.Minute))
		r.write("rollout-a.jsonl", fork)
		for _, path := range []string{"rollout-a.jsonl", "gone.jsonl"} {
			if err := r.st.putCursor(ctx, filepath.Join(r.dir, path), fileCursor{offset: int64(len(fork)), size: int64(len(fork))}); err != nil {
				t.Fatal(err)
			}
		}
		if err := sqlitedb.SetMeta(ctx, r.st.db, codexReadingsRebuilt, "1"); err != nil {
			t.Fatal(err)
		}
		plain := filepath.Join(r.dir, "rollout-b.jsonl")
		if err := os.Rename(plain, plain+".held"); err != nil {
			t.Fatal(err)
		}
		release := func() {}
		if c.held {
			r.compress("rollout-b.jsonl", own)
			release = heldtest.Hold(t, plain+".zst")
		} else if err := os.WriteFile(plain+".zst", []byte("no frame"), 0o600); err != nil {
			t.Fatal(err)
		}
		for pass := 1; pass < maxReadingsRetries; pass++ {
			if err := r.collector.Collect(ctx); err == nil {
				t.Fatal("the unreadable rollout was not reported")
			}
			if got := readingTimes(t, r.st); got != "00:01:05=20 00:02:05=30 " || usedBy(t, r.st, at) == "" || !strings.Contains(r.cursors(), "gone.jsonl") {
				t.Fatalf("pass %d: readings = %s, used by %q, cursors %s", pass, got, usedBy(t, r.st, at), r.cursors())
			}
		}
		release()
		if readable && !c.held {
			if err := os.Remove(plain + ".zst"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(plain+".held", plain); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.collector.Collect(ctx); (err == nil) != readable {
			t.Fatalf("readable %v: %v", readable, err)
		}
		if done, err := sqlitedb.Meta(ctx, r.st.db, codexReadingsRebuilt); err != nil || done != codexReadingsRules {
			t.Fatalf("readable %v: rebuild done = %q, %v", readable, done, err)
		}
		want := "00:02:05=30 "
		if readable {
			want = "00:01:05=20 " + want
		}
		if got := readingTimes(t, r.st); got != want || (usedBy(t, r.st, at) != "") != readable || strings.Contains(r.cursors(), "gone.jsonl") {
			t.Fatalf("readable %v: readings = %s, used by %q, cursors %s", readable, got, usedBy(t, r.st, at), r.cursors())
		}
	}
}

// One rollout that cannot be read holds back neither the others nor, for more
// than a few passes, the corrections an upgrade makes once; what it told before
// stays.
func TestCodexUnreadableRolloutHoldsNothingBack(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	first, second := start.Add(time.Minute+5*time.Second), start.Add(time.Hour+5*time.Second)
	r.write("rollout-a.jsonl", rateLine(first, "plus", weekly(20, reset), nil))
	r.collect(first.Add(10 * time.Minute))
	// The first rollout's compressed copy is damaged when the upgrade reads it.
	plain := filepath.Join(r.dir, "rollout-a.jsonl")
	if err := os.WriteFile(plain+".zst", []byte("no frame"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.SetMeta(ctx, r.st.db, codexReadingsRebuilt, "1"); err != nil {
		t.Fatal(err)
	}
	r.write("rollout-b.jsonl", rateLine(second, "plus", weekly(30, reset), nil))
	if err := r.st.putCursor(ctx, "gone.jsonl", fileCursor{offset: 5, size: 5}); err != nil {
		t.Fatal(err)
	}
	r.now = second.Add(10 * time.Minute)
	if err := r.collector.Collect(ctx); err == nil {
		t.Fatal("the unreadable rollout was not reported")
	}
	if got := readingTimes(t, r.st); got != "00:01:05=20 01:00:05=30 " {
		t.Fatalf("readings = %s", got)
	}
	// It is tried again for a few passes, as it may only be held by another
	// program for now, and then left.
	for pass := 1; pass <= maxReadingsRetries; pass++ {
		done, err := sqlitedb.Meta(ctx, r.st.db, codexReadingsRebuilt)
		if err != nil || (done == codexReadingsRules) != (pass == maxReadingsRetries) {
			t.Fatalf("rebuild done after pass %d = %q, %v", pass, done, err)
		}
		if err := r.collector.Collect(ctx); err == nil {
			t.Fatal("the unreadable rollout was not reported")
		}
	}
	if got := readingTimes(t, r.st); got != "00:01:05=20 01:00:05=30 " {
		t.Fatalf("readings after the last try = %s", got)
	}
	if got := r.cursors(); strings.Contains(got, "gone.jsonl") || !strings.Contains(got, plain) {
		t.Fatalf("cursors = %s", got)
	}
}
