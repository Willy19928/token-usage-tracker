package limits

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func turnLine(at time.Time, turn string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"turn_id":%q}}`+"\n", at.Format(time.RFC3339Nano), turn)
}

// usedBy is the account recorded for one second, or "".
func usedBy(t *testing.T, st *Store, at time.Time) string {
	t.Helper()
	var account string
	if err := st.db.QueryRow(`SELECT COALESCE(MAX(account),'') FROM codex_usage_accounts WHERE at=?`, at.Unix()).Scan(&account); err != nil {
		t.Fatal(err)
	}
	return account
}

// A conversation of one account resumed under another: the first request
// after the switch is written before any token count of the new account, and
// is the new account's, whether its count is read with it or later.
func TestCodexRequestAfterASwitchIsTheNewAccounts(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	a, b := switchAccountID("a"), switchAccountID("b")
	aWeekly, bWeekly := start.Add(3*24*time.Hour), start.Add(5*24*time.Hour)
	for _, tc := range []struct {
		name string
		// after is how long after the switch the request was written.
		after time.Duration
	}{{"well after", 20 * time.Minute}, {"before it is logged", -time.Minute}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSwitchRig(t, start, false)
			r.signIn("a", "plus", start)
			r.collect(start)
			r.write("rollout-a.jsonl", turnLine(start.Add(time.Minute), "turn-1"), requestLine(start.Add(time.Minute), "turn-1"),
				rateLine(start.Add(2*time.Minute), "plus", weekly(20, aWeekly), nil))
			r.collect(start.Add(10 * time.Minute))

			switched := start.Add(time.Hour)
			request := switched.Add(tc.after)
			r.signIn("b", "plus", switched)
			r.write("rollout-a.jsonl", turnLine(request, "turn-2"), requestLine(request, "turn-2"))
			pass := switched
			if tc.after > 0 {
				pass = request
			}
			r.collect(pass.Add(30 * time.Second))
			if got := usedBy(t, r.st, request); got != "" {
				t.Fatalf("account before anything tells it = %q", got)
			}
			count := pass.Add(10 * time.Minute)
			r.write("rollout-a.jsonl", rateLine(count, "plus", weekly(3, bWeekly), nil))
			r.collect(count.Add(5 * time.Minute))
			if got := usedBy(t, r.st, request); got != b {
				t.Fatalf("request after the switch = %q, want %q", got, b)
			}
			if got := usedBy(t, r.st, start.Add(time.Minute)); got != a {
				t.Fatalf("request before the switch = %q, want %q", got, a)
			}
		})
	}
}

// The last request before a switch was cancelled and wrote no token count.
// Going on hours later under another account does not make it that account's.
func TestCodexCancelledRequestStaysWithItsAccount(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.collect(start)
	cancelled := start.Add(59 * time.Minute)
	switched := start.Add(time.Hour)
	resumed := switched.Add(5 * time.Hour)
	r.write("rollout-a.jsonl", turnLine(start.Add(time.Minute), "turn-1"),
		rateLine(start.Add(2*time.Minute), "plus", weekly(20, start.Add(3*24*time.Hour)), nil),
		turnLine(cancelled, "turn-2"), requestLine(cancelled, "turn-2"))
	r.signIn("b", "plus", switched)
	r.collect(switched.Add(time.Second))
	r.write("rollout-a.jsonl", turnLine(resumed, "turn-3"), requestLine(resumed, "turn-3"),
		rateLine(resumed.Add(time.Minute), "plus", weekly(3, start.Add(5*24*time.Hour)), nil))
	r.collect(resumed.Add(2 * time.Minute))
	if got := usedBy(t, r.st, cancelled); got != switchAccountID("a") {
		t.Fatalf("cancelled request = %q", got)
	}
	if got := usedBy(t, r.st, resumed); got != switchAccountID("b") {
		t.Fatalf("resumed request = %q", got)
	}
}

// A request that never gets a token count, read after its conversation's
// earlier counts were, still goes to an account.
func TestCodexRequestWithoutACountTakesTheSignedInAccount(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	count := start.Add(time.Minute)
	body := rateLine(count, "plus", &codexWindow{UsedPercent: 3, WindowMinutes: 300, ResetsAt: count.Add(4 * time.Hour).Unix()}, nil)
	f.now = count.Add(time.Minute)
	f.write(t, body)
	f.collect(t)
	request := start.Add(time.Hour)
	f.now = request.Add(time.Minute)
	f.write(t, body+requestLine(request, "turn-2"))
	f.collect(t)
	f.now = request.Add(switchLag)
	f.collect(t)
	if got := usedBy(t, f.st, request); got != "acct-a/user-a" {
		t.Fatalf("account = %q", got)
	}
}

// 1.1.24 gave the first requests after a switch the account before it, and
// read the accounts of old conversations from times other conversations had
// just written. They are recorded afresh once; what no rollout tells any more
// stays.
func TestCodexUsageAccountsAreRebuiltOnce(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	a, b := switchAccountID("a"), switchAccountID("b")
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.collect(start)
	switched := start.Add(time.Hour)
	last, first := switched.Add(-10*time.Second), switched.Add(20*time.Second)
	r.write("rollout-a.jsonl", turnLine(last, "turn-1"), requestLine(last, "turn-1"),
		rateLine(last.Add(5*time.Second), "plus", weekly(20, start.Add(3*24*time.Hour)), nil))
	r.collect(switched.Add(-2 * time.Second))
	r.signIn("b", "plus", switched)
	r.write("rollout-b.jsonl", turnLine(first, "turn-2"), requestLine(first, "turn-2"),
		rateLine(first.Add(5*time.Second), "plus", weekly(3, start.Add(5*24*time.Hour)), nil))
	r.collect(switched.Add(10 * time.Minute))

	minute, gone := start.Add(-48*time.Hour), start.Add(-50*time.Hour+7*time.Second)
	if err := r.st.putUsageAccounts(context.Background(), r.home, map[int64]string{last.Unix(): b, first.Unix(): a,
		minute.Unix(): a, gone.Unix(): HistoryPrefix + "plus:1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.db.Exec(`DELETE FROM meta WHERE key='codex_readings_rebuilt'`); err != nil {
		t.Fatal(err)
	}
	r.collect(switched.Add(20 * time.Minute))
	for at, want := range map[time.Time]string{last: a, first: b, minute: a, gone: HistoryPrefix + "plus:1"} {
		if got := usedBy(t, r.st, at); got != want {
			t.Errorf("%v = %q, want %q", at, got, want)
		}
	}
	if err := r.st.putUsageAccounts(context.Background(), r.home, map[int64]string{last.Unix(): b}); err != nil {
		t.Fatal(err)
	}
	r.collect(switched.Add(21 * time.Minute))
	if got := usedBy(t, r.st, last); got != b {
		t.Fatal("rebuilt again")
	}
}

// A rollout rewritten to the very same length is read again.
func TestCodexRolloutRewrittenToTheSameLengthIsReadAgain(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	line := func(at time.Time, percent float64) string {
		return rateLine(at, "plus", &codexWindow{UsedPercent: percent, WindowMinutes: 300, ResetsAt: start.Add(5 * time.Hour).Unix()}, nil)
	}
	first := start.Add(time.Minute)
	f.now = start.Add(time.Hour)
	f.write(t, line(first, 10))
	f.collect(t)
	before, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	moved := first.Add(2 * time.Second)
	f.write(t, line(moved, 20))
	if err := os.Chtimes(f.path, start, before.ModTime().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(f.path); after.Size() != before.Size() {
		t.Fatalf("size %d, want %d", after.Size(), before.Size())
	}
	f.collect(t)
	if usedBy(t, f.st, moved) == "" {
		t.Fatal("the rewritten rollout was not read")
	}
}

// A rollout read by a version that kept nothing to tell a rewrite by is read
// again from its start once it grows.
func TestCodexRolloutWithoutABoundaryIsReadAgainWhenItGrows(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	line := func(at time.Time) string {
		return rateLine(at, "plus", &codexWindow{UsedPercent: 3, WindowMinutes: 300, ResetsAt: start.Add(5 * time.Hour).Unix()}, nil)
	}
	f.now = start.Add(time.Hour)
	f.write(t, line(start.Add(time.Minute)))
	f.collect(t)
	if _, err := f.st.db.Exec(`UPDATE file_cursors SET boundary='', modified=0`); err != nil {
		t.Fatal(err)
	}
	moved := start.Add(3 * time.Minute)
	f.write(t, line(moved)+line(start.Add(30*time.Minute)))
	f.collect(t)
	if usedBy(t, f.st, moved) == "" {
		t.Fatal("the part rewritten before was not read")
	}
}

// A turn in progress when Codex rewrote its rollout ends in a later read. Its
// usage moves to that time, which then names the account too.
func TestCodexRewrittenTurnEndingLaterRecordsItsEnd(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	flat := start.Add(time.Minute)
	began, ended := flat.Add(time.Hour), flat.Add(time.Hour+9*time.Minute)
	line := func(kind, payload string, at time.Time) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":%q,"payload":%s}`+"\n", at.Format(time.RFC3339Nano), kind, payload)
	}
	body := line("session_meta", `{"id":"t"}`, flat) +
		line("event_msg", fmt.Sprintf(`{"type":"task_started","turn_id":"turn-1","started_at":%d}`, began.Unix()), flat) +
		requestLine(flat, "turn-1") +
		rateLine(flat, "plus", &codexWindow{UsedPercent: 3, WindowMinutes: 300, ResetsAt: began.Add(5 * time.Hour).Unix()}, nil)
	f.now = began.Add(5 * time.Minute)
	f.write(t, body)
	f.collect(t)
	if usedBy(t, f.st, began) == "" || usedBy(t, f.st, ended) != "" {
		t.Fatal("the turn is not at its start while it runs")
	}
	f.now = ended.Add(time.Minute)
	f.write(t, body+line("event_msg", fmt.Sprintf(`{"type":"task_complete","turn_id":"turn-1","completed_at":%d}`, ended.Unix()), ended))
	f.collect(t)
	if usedBy(t, f.st, ended) == "" {
		t.Fatal("the turn's end names no account")
	}
}

// A compaction in a rewritten rollout can hold the only copy of its request.
func TestCodexCompactionRequestNamesItsAccount(t *testing.T) {
	start := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	f := newRequestFixture(t, start)
	f.collect(t)
	at := start.Add(time.Minute)
	f.now = at.Add(time.Hour)
	f.write(t, fmt.Sprintf(`{"timestamp":%q,"type":"compacted","payload":{"replacement_history":%q,"latest_token_usage_record":{"thread_id":"t","turn_id":"turn-1","response_id":"r"}}}`+"\n",
		at.Format(time.RFC3339Nano), strings.Repeat("h", 5<<20)))
	f.collect(t)
	if usedBy(t, f.st, at) == "" {
		t.Fatal("the compaction's request names no account")
	}
}

// The account's next use, after the range, tells that the range's end is its
// too; a range ending within a second counts that second.
func TestCodexUsageRangesLookPastTheEnd(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 9, 22, 0, 0, 0, time.UTC)
	if err := st.putUsageAccounts(ctx, "h", map[int64]string{t0.Unix(): "a", t0.Add(time.Hour).Unix(): "a"}); err != nil {
		t.Fatal(err)
	}
	if err := st.putUsageAccounts(ctx, "other", map[int64]string{t0.Unix(): "a", t0.Add(time.Hour).Unix(): "b"}); err != nil {
		t.Fatal(err)
	}
	until := t0.Add(30 * time.Minute)
	ranges, err := st.CodexUsageRanges(ctx, "a", t0, until)
	want := []HomeRange{{"h", TimeRange{t0, until}}, {"other", TimeRange{t0, t0.Add(time.Minute)}}}
	if err != nil || fmt.Sprint(ranges) != fmt.Sprint(want) {
		t.Fatalf("ranges = %v %v, want %v", ranges, err, want)
	}
	until = t0.Add(time.Hour + 500*time.Millisecond)
	ranges, err = st.CodexUsageRanges(ctx, "b", t0, until)
	if err != nil || fmt.Sprint(ranges) != fmt.Sprint([]HomeRange{{"other", TimeRange{t0.Add(time.Hour), until}}}) {
		t.Fatalf("ranges within a second = %v %v", ranges, err)
	}
}

// An account takes in only history of its own plan. Of two readings of one
// second the higher stays, and the merged window keeps what each copy knew.
func TestAdoptedHistoryKeepsWhatIsKnown(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	reset := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC).Unix()
	insert := func(account, plan, label string, minutes, resets, last int64, percent float64) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, `INSERT INTO windows(provider,account,plan,limit_key,label,window_minutes,resets_at,
			first_seen,last_seen,max_percent,last_percent) VALUES(?,?,?,'codex:10080',?,?,?,?,?,?,?)`,
			Codex, account, plan, label, minutes, resets, last, last, percent, percent); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.ExecContext(ctx, `INSERT INTO readings(provider,account,limit_key,used_percent,resets_at,observed_at)
			VALUES(?,?,'codex:10080',?,?,100),(?,?,'codex:10080',?,?,?)`, Codex, account, percent, resets, Codex, account, percent, resets, last); err != nil {
			t.Fatal(err)
		}
	}
	other := HistoryPrefix + "team:" + fmt.Sprint(reset)
	insert("acct", "", "", 0, reset+2, 200, 5)
	insert(HistoryPrefix+"plus:"+fmt.Sprint(reset), "plus", "codex", 10080, reset, 300, 7)
	insert(other, "team", "codex", 10080, reset+1, 400, 9)
	if err := st.adoptHistory(ctx, "acct", "plus", "codex:10080", time.Unix(reset, 0)); err != nil {
		t.Fatal(err)
	}
	windows, err := st.Windows(ctx, Codex)
	if err != nil || len(windows) != 2 || windows[0].Account != other {
		t.Fatalf("windows = %+v %v", windows, err)
	}
	if w := windows[1]; w.Account != "acct" || w.Plan != "plus" || w.Label != "codex" || w.WindowMinutes != 10080 ||
		w.ResetsAt.Unix() != reset || w.MaxPercent != 7 {
		t.Fatalf("window = %+v", w)
	}
	var percent float64
	if err := st.db.QueryRowContext(ctx, `SELECT used_percent FROM readings WHERE account='acct' AND observed_at=100`).Scan(&percent); err != nil || percent != 7 {
		t.Fatalf("reading of both = %v %v", percent, err)
	}
	var left int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM readings WHERE account LIKE ? AND account<>?`, HistoryPrefix+"%", other).Scan(&left); err != nil || left != 0 {
		t.Fatalf("adopted readings left = %d %v", left, err)
	}
}

// A database of 1.1.24 gains the columns that tell a rewrite.
func TestCursorColumnsAreAdded(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`ALTER TABLE file_cursors DROP COLUMN modified`, `ALTER TABLE file_cursors DROP COLUMN flat`,
		`ALTER TABLE file_cursors DROP COLUMN counter_input`, `ALTER TABLE file_cursors DROP COLUMN counter_told`,
		`INSERT INTO file_cursors(path,offset,size,boundary) VALUES('p',10,10,'x')`} {
		if _, err := st.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if st, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	want := fileCursor{offset: 10, size: 10, boundary: "x"}
	if c, err := st.cursor(context.Background(), "p"); err != nil || c != want {
		t.Fatalf("cursor = %+v %v", c, err)
	}
}
