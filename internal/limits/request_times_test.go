package limits

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func requestLine(at time.Time, turn string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"token_usage_record","payload":{"thread_id":"t","turn_id":%q,"response_id":"r-%d"}}`+"\n",
		at.Format(time.RFC3339Nano), turn, at.Unix())
}

type requestFixture struct {
	st        *Store
	home      string
	path      string
	now       time.Time
	collector *CodexCollector
}

func newRequestFixture(t *testing.T, start time.Time) *requestFixture {
	t.Helper()
	f := &requestFixture{st: openTestStore(t), home: t.TempDir(), now: start}
	dir := filepath.Join(f.home, "sessions", "2026", "11", "26")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.path = filepath.Join(dir, "rollout-a.jsonl")
	f.collector = &CodexCollector{Store: f.st, Homes: func() ([]string, error) { return []string{f.home}, nil }, Now: func() time.Time { return f.now }}
	writeAuth(t, f.home, "a@example.test", "acct-a", "user-a", "plus")
	return f
}

func (f *requestFixture) write(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(f.path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *requestFixture) collect(t *testing.T) {
	t.Helper()
	if err := f.collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (f *requestFixture) ranges(t *testing.T, since, until time.Time) string {
	t.Helper()
	windows, err := f.st.Windows(context.Background(), Codex, 10)
	if err != nil || len(windows) == 0 {
		t.Fatalf("windows = %+v %v", windows, err)
	}
	ranges, err := f.st.CodexUsageRanges(context.Background(), windows[0].Account, since, until)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(timeRanges(ranges))
}

// A request is written before its tool calls run and its token count after
// them, here past the start of a new 5-hour window. The request's time names
// the account too, so the window counts it; a request whose token count is
// not written yet waits for it.
func TestCodexRequestTimeCountsBeforeItsTokenCount(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t) // tracking begins
	request := start.Add(21*time.Minute + 2*time.Second)
	count := request.Add(11 * time.Minute)
	window := &codexWindow{UsedPercent: 3, WindowMinutes: 300, ResetsAt: request.Add(5*time.Hour + 30*time.Second).Unix()}

	f.now = request.Add(time.Minute)
	f.write(t, requestLine(request, "turn-1"))
	f.collect(t)
	var n int
	if err := f.st.db.QueryRow(`SELECT COUNT(*) FROM codex_usage_accounts`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("times before the token count = %d %v", n, err)
	}

	f.now = count.Add(time.Minute)
	f.write(t, requestLine(request, "turn-1")+rateLine(count, "plus", window, nil))
	f.collect(t)
	want := fmt.Sprint([]TimeRange{{Since: request, Until: count.Add(time.Minute)}})
	if got := f.ranges(t, request.Add(-time.Minute), count.Add(time.Hour)); got != want {
		t.Fatalf("ranges = %s, want %s", got, want)
	}
}

// A request whose conversation never writes a token count names no account;
// after a while it no longer holds the file back.
func TestCodexRequestWithoutTokenCountStopsWaiting(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	request := start.Add(time.Minute)
	body := requestLine(request, "turn-1")
	f.write(t, body)
	f.now = request.Add(time.Minute)
	f.collect(t)
	cursor, err := f.st.cursor(context.Background(), f.path)
	if err != nil || cursor.offset != 0 {
		t.Fatalf("cursor while waiting = %+v %v", cursor, err)
	}
	f.now = request.Add(pendingRequest + time.Minute)
	f.collect(t)
	if cursor, err = f.st.cursor(context.Background(), f.path); err != nil || cursor.offset != int64(len(body)) {
		t.Fatalf("cursor after waiting = %+v %v", cursor, err)
	}
}

// Each recorded time holds until the next one of its home: a minute at most
// when the next is another account's, and on to the next when it is the same
// account's. The time just before the range tells whose its start is.
func TestCodexUsageRangesSplitAtTheSecond(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 9, 22, 11, 0, 0, time.UTC)
	at := func(d time.Duration) int64 { return t0.Add(d).Unix() }
	if err := st.putUsageAccounts(ctx, "h", map[int64]string{
		at(-2 * time.Minute): "a", // before the range: a was using it
		at(10 * time.Second): "a",
		at(53 * time.Second): "b", // a switch within the minute
		at(5 * time.Minute):  "b",
		at(9 * time.Minute):  "a", // a minute written before 1.1.24
	}, false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		account string
		want    []TimeRange
	}{
		{"a", []TimeRange{{Since: t0, Until: t0.Add(53 * time.Second)}, {Since: t0.Add(9 * time.Minute), Until: t0.Add(10 * time.Minute)}}},
		{"b", []TimeRange{{Since: t0.Add(53 * time.Second), Until: t0.Add(6 * time.Minute)}}},
	} {
		ranges, err := st.CodexUsageRanges(ctx, tc.account, t0, t0.Add(time.Hour))
		if err != nil || fmt.Sprint(timeRanges(ranges)) != fmt.Sprint(tc.want) {
			t.Errorf("%s: %v %v, want %v", tc.account, ranges, err, tc.want)
		}
	}
}

// A rollout rewritten to the same length or longer is read again from its
// start, as is one read before the boundary was kept.
func TestCodexRolloutRewrittenInPlaceIsReadAgain(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	reset := start.Add(5 * time.Hour)
	line := func(at time.Time, percent float64) string {
		return rateLine(at, "plus", &codexWindow{UsedPercent: percent, WindowMinutes: 300, ResetsAt: reset.Unix()}, nil)
	}
	first := start.Add(time.Minute)
	f.now = start.Add(time.Hour)
	f.write(t, line(first, 10))
	f.collect(t)
	// Same length, other content, then more.
	moved := first.Add(2 * time.Second)
	f.write(t, line(moved, 20)+line(moved.Add(time.Minute), 21))
	f.collect(t)
	var percent float64
	if err := f.st.db.QueryRow(`SELECT used_percent FROM readings WHERE observed_at=?`, moved.Unix()).Scan(&percent); err != nil || percent != 20 {
		t.Fatalf("rewritten reading = %v %v", percent, err)
	}
}

// An installation upgraded from a version that kept no request times gets
// them once for what it had read.
func TestCodexRequestTimesAreBackfilledOnce(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	request := start.Add(time.Minute)
	count := request.Add(12 * time.Minute)
	f.now = count.Add(time.Hour)
	f.write(t, requestLine(request, "turn-1")+rateLine(count, "plus", &codexWindow{UsedPercent: 3, WindowMinutes: 300, ResetsAt: count.Add(4 * time.Hour).Unix()}, nil))
	f.collect(t)
	for _, stmt := range []string{
		`DELETE FROM codex_usage_accounts WHERE at<>` + fmt.Sprint(count.Unix()),
		`DELETE FROM meta WHERE key='codex_request_times_backfilled'`,
	} {
		if _, err := f.st.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	f.collect(t)
	want := fmt.Sprint([]TimeRange{{Since: request, Until: count.Add(time.Minute)}})
	if got := f.ranges(t, start, f.now); got != want {
		t.Fatalf("ranges = %s, want %s", got, want)
	}
}

// A database of an earlier version, which kept the account per minute and no
// boundary of what it read, opens with each row standing for its minute.
func TestEarlierUsageAccountsStandForTheirMinute(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "limits.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	minute := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	_, err = db.Exec(`CREATE TABLE file_cursors (path TEXT PRIMARY KEY, offset INTEGER NOT NULL, size INTEGER NOT NULL);
		CREATE TABLE codex_usage_accounts (home TEXT NOT NULL, minute INTEGER NOT NULL, account TEXT NOT NULL, PRIMARY KEY(home, minute));
		CREATE INDEX codex_usage_accounts_time ON codex_usage_accounts(minute);
		INSERT INTO file_cursors VALUES('p', 10, 10);
		INSERT INTO codex_usage_accounts VALUES('h', ?, 'a');`, minute.Unix())
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	ranges, err := st.CodexUsageRanges(ctx, "a", minute.Add(-time.Hour), minute.Add(time.Hour))
	if err != nil || len(ranges) != 1 || !ranges[0].Since.Equal(minute) || !ranges[0].Until.Equal(minute.Add(time.Minute)) {
		t.Fatalf("ranges = %+v, %v", ranges, err)
	}
	if c, err := st.cursor(ctx, "p"); err != nil || c != (fileCursor{offset: 10, size: 10}) {
		t.Fatalf("cursor = %+v, %v", c, err)
	}
}
