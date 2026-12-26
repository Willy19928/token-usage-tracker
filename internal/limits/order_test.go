package limits

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// everything is what the limits tell of Codex: readings, windows, the latest
// readings and who used it when.
func everything(t *testing.T, st *Store) string {
	t.Helper()
	ctx := context.Background()
	out := ""
	for _, query := range []string{
		`SELECT account||' '||limit_key||' '||used_percent||' '||resets_at||' '||observed_at FROM readings ORDER BY account,limit_key,observed_at`,
		`SELECT account||' '||limit_key||' '||resets_at||' '||first_seen||' '||last_seen||' '||max_percent||' '||last_percent||' '||ended_at FROM windows ORDER BY account,limit_key,resets_at`,
		`SELECT account||' '||limit_key||' '||used_percent||' '||resets_at||' '||observed_at FROM latest ORDER BY account,limit_key`,
		`SELECT at||' '||account FROM codex_usage_accounts ORDER BY home,at`,
	} {
		rows, err := st.db.QueryContext(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out += line + "\n"
		}
		rows.Close()
		out += "--\n"
	}
	return out
}

func execAll(t *testing.T, st *Store, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := st.db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	st.forgetSpans()
}

// Conversations running side by side are read one after the other, so
// readings arrive in any order. What they come to does not depend on it.
func TestReadingsTellTheSameInAnyOrder(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	const T = 48 * 3600
	reset, next := at.Add(T*time.Second), at.Add(2*T*time.Second)
	reading := func(second int, percent float64, reset time.Time) Observation {
		return Observation{Provider: Codex, Account: "a", Key: "codex:10080", WindowMinutes: 10080, UsedPercent: percent,
			ResetsAt: reset, ObservedAt: at.Add(time.Duration(second) * time.Second)}
	}
	for name, list := range map[string][]Observation{
		"one second":               {reading(1, 78, reset), reading(1, 100, reset), reading(1, 79, reset)},
		"one second, two windows":  {reading(1, 90, reset), reading(1, 3, reset.Add(24*time.Hour)), reading(1, 91, reset)},
		"between two equal":        {reading(1, 94, reset), reading(3, 94, reset), reading(2, 100, reset)},
		"before one like it":       {reading(1, 94, reset), reading(3, 100, reset), reading(2, 100, reset)},
		"beside a higher one":      {reading(1, 95, reset), reading(1, 90, reset), reading(2, 96, reset)},
		"with the last second":     {reading(1, 94, reset), reading(3, 94, reset), reading(3, 90, reset)},
		"nothing used in a window": {reading(1, 5, reset), reading(1, 0, reset.Add(24*time.Hour)), reading(1, 6, reset)},
		"after the reset":          {reading(T-300, 40, reset), reading(T+200, 50, reset), reading(T-100, 45, reset)},
		"only after the reset":     {reading(T+200, 50, reset), reading(T+20, 40, reset), reading(T+900, 45, reset)},
		"alike after the reset":    {reading(T-300, 50, reset), reading(T+200, 50, reset), reading(T, 50, reset)},
		"late beside the next":     {reading(T+200, 80, reset), reading(T+100, 10, next), reading(T-50, 70, reset)},
		"at once beside the next":  {reading(T+60, 80, reset), reading(T+50, 10, next), reading(T+300, 12, next)},
		"two late, and the next":   {reading(T+60, 80, reset), reading(T+400, 81, reset), reading(T+50, 10, next)},
		"both over":                {reading(T+60, 80, reset), reading(2*T+60, 10, next), reading(2*T+400, 79, reset)},
		"before, beside and after": {reading(T-10, 80, reset), reading(T-20, 10, reset.Add(500*time.Second)), reading(T+10, 85, reset)},
		"resets seconds apart":     {reading(T-1000, 50, reset), reading(T+50, 66, reset.Add(3*time.Second)), reading(T+60, 70, reset)},
		"a reset told lower":       {reading(T+50, 70, reset.Add(3*time.Second)), reading(T+1, 66, reset.Add(3*time.Second)), reading(T-1000, 70, reset)},
		"alike, resets apart":      {reading(T+2, 60, reset.Add(3*time.Second)), reading(T+50, 60, reset.Add(2*time.Second)), reading(T+60, 60, reset)},
	} {
		want := ""
		for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
			st := openTestStore(t)
			for _, i := range order {
				if err := st.Observe(ctx, list[i]); err != nil {
					t.Fatal(err)
				}
			}
			switch got := everything(t, st); {
			case want == "":
				want = got
			case got != want:
				t.Errorf("%s in order %v:\n%swant\n%s", name, order, got, want)
			}
		}
	}
	st := openTestStore(t)
	for _, o := range []Observation{reading(1, 94, reset), reading(3, 94, reset), reading(2, 100, reset)} {
		if err := st.Observe(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if got := readingTimes(t, st); got != "00:00:01=94 00:00:02=100 00:00:03=94 " {
		t.Errorf("readings = %s", got)
	}
	// What is read after the reset tells how far the window got by then, and
	// the window that runs since stays the latest.
	st = openTestStore(t)
	for _, o := range []Observation{reading(T+200, 50, reset), reading(T+100, 10, next), reading(T-300, 40, reset), reading(T+300, 49, reset)} {
		if err := st.Observe(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	windows, err := st.Windows(ctx, Codex)
	if err != nil || len(windows) != 2 {
		t.Fatalf("windows = %+v, %v", windows, err)
	}
	if w := windows[1]; !w.FirstSeen.Equal(reset.Add(-300*time.Second)) || !w.LastSeen.Equal(reset) || !w.GrewAt.Equal(reset) || w.MaxPercent != 50 || w.LastPercent != 50 {
		t.Errorf("window = %+v; want it at 50 by its reset", w)
	}
	if latest, err := st.Latest(ctx, Codex, reset.Add(400*time.Second)); err != nil || len(latest) != 1 || latest[0].LastPercent != 10 {
		t.Errorf("latest = %+v, %v; want the window running now", latest, err)
	}
}

// A reading made after its window's reset never stands for the window running
// since, and the limit counts as reported when it was made.
func TestLatestReadingOfThreeIsTheSameInAnyOrder(t *testing.T) {
	ctx := context.Background()
	second := func(n int64) time.Time { return time.Unix(n, 0) }
	list := []Observation{{UsedPercent: 80, ResetsAt: second(1000000), ObservedAt: second(999990)},
		{UsedPercent: 10, ResetsAt: second(1000500), ObservedAt: second(999980)}, {UsedPercent: 85, ResetsAt: second(1000000), ObservedAt: second(1000010)}}
	for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}, {1, 2}, {2, 1}} {
		st := openTestStore(t)
		for _, i := range order {
			o := list[i]
			o.Provider, o.Account, o.Key, o.WindowMinutes = Codex, "a", "codex:300", 300
			if err := st.Observe(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
		var percent float64
		var reported int64
		if err := st.db.QueryRow(`SELECT used_percent,`+lastReported+` FROM latest`).Scan(&percent, &reported); err != nil {
			t.Fatal(err)
		}
		want := 80.0
		if len(order) == 2 {
			want = 10
		}
		if percent != want || (order[0] == 2 || order[len(order)-1] == 2) && reported != 1000010 {
			t.Errorf("in order %v: %v reported at %d; want %v at 1000010", order, percent, reported, want)
		}
	}
}

// A window keeps what was read of it no later than the earliest reset told of
// it, the highest of what came after, in whatever order it is read.
func TestReadingsEndAtTheEarliestResetOfTheirWindow(t *testing.T) {
	ctx := context.Background()
	for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		st := openTestStore(t)
		for _, i := range order {
			r := [][3]int64{{50, 400000, 399000}, {66, 400003, 400050}, {70, 400000, 400060}}[i]
			if err := st.Observe(ctx, Observation{Provider: Codex, Account: "a", Key: "w", WindowMinutes: 300, UsedPercent: float64(r[0]),
				ResetsAt: time.Unix(r[1], 0), ObservedAt: time.Unix(r[2], 0)}); err != nil {
				t.Fatal(err)
			}
		}
		if got, want := everything(t, st), "a w 50.0 400000 399000\na w 70.0 400000 400000\n--\na w 400000 399000 400000 70.0 70.0 0\n"; !strings.HasPrefix(got, want) {
			t.Errorf("in order %v:\n%swant\n%s", order, got, want)
		}
	}
}

// A database of an earlier version comes to what reading its rollouts afresh
// gives: the readings of turns that were interrupted or never told their end
// at the right time, the highest use of a window not that of a wrong reading,
// a window's last reading there, and nothing of the current limits lost.
func TestCodexReadingsAreRebuiltAsReadAfresh(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(72 * time.Hour)
	five := start.Add(5 * time.Hour)
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	flat := at(60)
	turn := func(name string, started, aborted int, percents ...float64) string {
		out := codexLine(flat, "event_msg", fmt.Sprintf(`{"type":"task_started","turn_id":%q,"started_at":%d}`, name, at(started).Unix()))
		for _, percent := range percents {
			out += codexLine(flat, "token_usage_record", fmt.Sprintf(`{"thread_id":"b","turn_id":%q}`, name)) +
				rateLine(flat, "plus", fiveHour(percent/2, five), weekly(percent, reset))
		}
		if aborted > 0 {
			out += codexLine(flat, "event_msg", fmt.Sprintf(`{"type":"turn_aborted","turn_id":%q,"completed_at":%d}`, name, at(aborted).Unix()))
		}
		return out
	}
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.collect(start)
	live := func(second int, percent float64) string {
		return rateLine(at(second).Add(361*time.Millisecond), "plus", fiveHour(percent/2, five), weekly(percent, reset))
	}
	r.write("rollout-a.jsonl", codexLine(at(30), "session_meta", `{"id":"a"}`),
		live(100, 10), live(200, 24), live(300, 24), live(400, 30),
		rateLine(at(500), "plus", fiveHour(21, five), weekly(42, reset)), live(500, 40))
	r.write("rollout-b.jsonl", codexLine(flat, "session_meta", `{"id":"b"}`),
		turn("interrupted", 100, 150, 11, 24), turn("unfinished", 400, 0, 30, 60, 95))
	r.collect(at(4000))
	fresh := everything(t, r.st)
	if got := readingTimes(t, r.st); got != "00:01:40=5 00:01:40=10 00:02:30=12 00:02:30=24 00:06:40=15 00:06:40=30 00:08:20=21 00:08:20=42 " {
		t.Errorf("readings = %s", got)
	}

	// As 1.1.26 left it: all of both turns at their starts, over what the
	// other conversation read in that second, and the reading after a wrong
	// one that said the same not kept.
	week := `limit_key='codex:10080'`
	account := switchAccountID("a")
	execAll(t, r.st,
		fmt.Sprintf(`UPDATE readings SET used_percent=24 WHERE %s AND observed_at=%d`, week, at(100).Unix()),
		fmt.Sprintf(`UPDATE readings SET used_percent=95 WHERE %s AND observed_at=%d`, week, at(400).Unix()),
		fmt.Sprintf(`DELETE FROM readings WHERE %s AND observed_at IN (%d,%d)`, week, at(150).Unix(), at(500).Unix()),
		`UPDATE windows SET max_percent=95 WHERE `+week,
		fmt.Sprintf(`UPDATE windows SET ended_at=%d WHERE limit_key='codex:300'`, five.Unix()),
		fmt.Sprintf(`DELETE FROM codex_usage_accounts WHERE at=%d`, at(150).Unix()),
		`DELETE FROM latest WHERE limit_key='codex:300'`,
		`UPDATE file_cursors SET counter_told=0,counter_input=0`,
		`UPDATE meta SET value='1' WHERE key='`+codexReadingsRebuilt+`'`)
	r.collect(at(4100))
	execAll(t, r.st, `UPDATE windows SET ended_at=0`)
	if got := everything(t, r.st); got != fresh {
		t.Errorf("rebuilt to\n%swant\n%s", got, fresh)
	}
	execAll(t, r.st, `DELETE FROM meta WHERE key='`+codexReadingsRebuilt+`'`)
	r.collect(at(4200))
	if got := everything(t, r.st); got != fresh {
		t.Errorf("a second pass gives\n%swant\n%s", got, fresh)
	}

	// A window removed since stays removed, and its limit stays in the current
	// view along with the others.
	latest := func() (n int) {
		if err := r.st.db.QueryRow(`SELECT COUNT(*) FROM latest WHERE account=?`, account).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	execAll(t, r.st, `DELETE FROM windows WHERE limit_key='codex:300'`, `UPDATE latest SET observed_at=observed_at-1`,
		`DELETE FROM meta WHERE key='`+codexReadingsRebuilt+`'`)
	r.collect(at(4300))
	if known, err := r.st.hasWindow(context.Background(), Codex, account, "codex:300", five); known || err != nil || latest() != 2 {
		t.Errorf("removed window back = %v %v, latest = %d", known, err, latest())
	}
	// So does an account removed altogether.
	execAll(t, r.st, `DELETE FROM windows`, `DELETE FROM latest`, `DELETE FROM meta WHERE key='`+codexReadingsRebuilt+`'`)
	if r.collect(at(4400)); latest() != 0 {
		t.Errorf("removed account back: latest = %d", latest())
	}
}

// What a wrong reading was the only one to say goes with it, from a window
// that was ended early too. What no reading left tells is kept.
func TestCorrectedWindowForgetsOnlyTheMistakenReading(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	at := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := at.Add(48 * time.Hour).Unix()
	second := func(n int64) int64 { return at.Unix() + n }
	execAll(t, st,
		fmt.Sprintf(`INSERT INTO windows(provider,account,limit_key,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent,ended_at)
			VALUES('codex','a','w',10080,%d,%d,%d,90,90,%d),('codex','b','w',10080,%[1]d,%[2]d,%[3]d,90,50,0),('codex','c','w',10080,%[1]d,%[3]d,%[3]d,90,90,0)`,
			reset, second(1), second(9), second(9)),
		fmt.Sprintf(`INSERT INTO readings(provider,account,limit_key,used_percent,resets_at,observed_at) VALUES
			('codex','a','w',10,%d,%d),('codex','a','w',30,%[1]d,%[3]d),('codex','a','w',90,%[1]d,%[4]d),
			('codex','b','w',10,%[1]d,%[2]d),('codex','c','w',90,%[1]d,%[4]d)`, reset, second(1), second(5), second(9)))
	for _, account := range []string{"a", "b", "c"} {
		if err := st.correctLimit(ctx, Codex, account, "w", []reading{{"w", 90, reset, second(9)}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := fmt.Sprintf("a w 10.0 %[1]d %[2]d\na w 30.0 %[1]d %[3]d\nb w 10.0 %[1]d %[2]d\nb w 50.0 %[1]d %[4]d\nc w 90.0 %[1]d %[4]d\n--\n"+
		"a w %[1]d %[2]d %[3]d 30.0 30.0 %[4]d\nb w %[1]d %[2]d %[4]d 50.0 50.0 0\nc w %[1]d %[4]d %[4]d 90.0 90.0 0\n--\n--\n--\n",
		reset, second(1), second(5), second(9))
	if got := everything(t, st); got != want {
		t.Errorf("corrected to\n%swant\n%s", got, want)
	}
}

// A window that otherwise only a mistaken reading tells of takes what was read
// after its reset, as of that reset.
func TestCorrectedWindowTakesAReadingAfterItsReset(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	execAll(t, st, `INSERT INTO windows(provider,account,limit_key,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent)
			VALUES('codex','a','w',300,1000000,990000,990000,70,70)`,
		`INSERT INTO readings(provider,account,limit_key,used_percent,resets_at,observed_at) VALUES('codex','a','w',70,1000000,990000)`)
	real := Observation{Provider: Codex, Account: "a", Key: "w", UsedPercent: 40, ResetsAt: time.Unix(1000000, 0), ObservedAt: time.Unix(1000300, 0)}
	if err := st.correctLimit(ctx, Codex, "a", "w", []reading{{"w", 70, 1000000, 990000}}, []Observation{real}); err != nil {
		t.Fatal(err)
	}
	if got, want := everything(t, st), "a w 40.0 1000000 1000000\n--\na w 1000000 1000000 1000000 40.0 40.0 0\n--\n--\n--\n"; got != want {
		t.Errorf("corrected to\n%swant\n%s", got, want)
	}
}

// A mistaken reading is found where its window keeps it, at a reset seconds
// before its own, and the window takes the earliest reset the real ones tell.
func TestCorrectedWindowEndsAtTheEarliestReset(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	execAll(t, st, `INSERT INTO windows(provider,account,limit_key,window_minutes,resets_at,first_seen,last_seen,max_percent,last_percent)
			VALUES('codex','a','w',300,1000000,990000,1000000,70,70)`,
		`INSERT INTO readings(provider,account,limit_key,used_percent,resets_at,observed_at) VALUES('codex','a','w',20,1000001,990000),
			('codex','a','w',30,1000001,999999),('codex','a','w',70,1000003,1000000)`)
	real := func(percent float64, resets, at int64) Observation {
		return Observation{Provider: Codex, Account: "a", Key: "w", UsedPercent: percent, ResetsAt: time.Unix(resets, 0), ObservedAt: time.Unix(at, 0)}
	}
	if err := st.correctLimit(ctx, Codex, "a", "w", []reading{{"w", 70, 1000003, 1000003}},
		[]Observation{real(40, 1000003, 1000300), real(20, 999998, 990000)}); err != nil {
		t.Fatal(err)
	}
	if got, want := everything(t, st), "a w 20.0 999998 990000\na w 40.0 1000003 999998\n--\na w 999998 990000 999998 40.0 40.0 0\n--\n--\n--\n"; got != want {
		t.Errorf("corrected to\n%swant\n%s", got, want)
	}
}

// Two accounts can have read the same limit alike in one second.
func TestMistakenLatestReadingsGoFromEveryAccount(t *testing.T) {
	st := openTestStore(t)
	at := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	for _, account := range []string{"a", "b"} {
		if err := st.Observe(context.Background(), Observation{Provider: Codex, Account: account, Key: "w", UsedPercent: 5, ResetsAt: at.Add(time.Hour), ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.dropLatest(context.Background(), Codex, func(*sql.Tx, string, reading) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	if latest, err := st.Latest(context.Background(), Codex, at); err != nil || len(latest) != 0 {
		t.Errorf("latest = %+v %v", latest, err)
	}
}

// A token count without limits is told apart from the one before it, and from
// the one its request already told of, across two passes too, and across an
// upgrade from a version that did not keep where it was.
func TestCodexTokenCounterGoesOnFromTheLastPass(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes)*time.Minute + 7*time.Second) }
	for _, upgraded := range []bool{false, true} {
		r := newSwitchRig(t, start, false)
		r.signIn("a", "plus", start)
		r.collect(start)
		pass := func(minute int, lines ...string) {
			r.write("rollout-a.jsonl", lines...)
			if upgraded {
				r.collect(at(minute))
				execAll(t, r.st, `UPDATE file_cursors SET counter_input=0,counter_told=0`, `UPDATE meta SET value='1' WHERE key='`+codexReadingsRebuilt+`'`)
			}
			r.collect(at(minute + 5))
		}
		pass(200, codexLine(at(1), "session_meta", `{"id":"own"}`), countWithoutLimits(at(10), 700))
		pass(210, countWithoutLimits(at(20), 700))
		pass(220, codexLine(at(30), "token_usage_record", `{"thread_id":"own","turn_id":"y"}`))
		pass(230, countWithoutLimits(at(40), 900))
		pass(240, countWithoutLimits(at(50), 950))
		for minute, want := range map[int]bool{10: true, 20: false, 30: true, 40: false, 50: true} {
			if got := usedBy(t, r.st, at(minute)) != ""; got != want {
				t.Errorf("upgraded %v: minute %d used = %v, want %v", upgraded, minute, got, want)
			}
		}
	}
}

// A review agent opens on a compaction copied from its parent. The token
// count that repeats the parent's total can be missing; the first one of its
// own counts either way.
func TestCodexCountAfterACopiedCompactionIsItsOwn(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes)*time.Minute + 7*time.Second) }
	for _, repeated := range []bool{false, true} {
		r := newSwitchRig(t, start, false)
		r.signIn("a", "plus", start)
		r.collect(start)
		r.write("rollout-a.jsonl", codexLine(at(1), "session_meta", `{"id":"own"}`),
			codexLine(at(1), "compacted", `{"latest_token_usage_record":{"thread_id":"other","turn_id":"x","thread_token_usage":{"input_tokens":500}}}`))
		if repeated {
			r.write("rollout-a.jsonl", countWithoutLimits(at(2), 500))
		}
		r.write("rollout-a.jsonl", countWithoutLimits(at(10), 700))
		r.collect(start.Add(5 * time.Hour))
		if usedBy(t, r.st, at(2)) != "" || usedBy(t, r.st, at(10)) == "" {
			t.Errorf("repeated %v: copied used %q, own used %q", repeated, usedBy(t, r.st, at(2)), usedBy(t, r.st, at(10)))
		}
	}
}

// A minute an earlier version gave an account is not kept by a reading of the
// same second that names none.
func TestCodexMinutesOfEarlierVersionsAreNotKeptByUnusedReadings(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	minute := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC).Unix()
	if err := st.putUsageAccounts(ctx, "h", map[int64]string{minute: "old", minute + 60: "old", minute + 120: "old", minute + 180: "a"}); err != nil {
		t.Fatal(err)
	}
	times := map[int64]string{minute + 20: "a", minute + 80: "a", minute + 140: "a", minute + 180: "a"}
	if err := st.dropUsageAccounts(ctx, homeTimes{"h", times, map[int64]bool{minute + 60: true}, map[int64]bool{minute + 185: true}}); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("--\n--\n--\n%d old\n%d a\n", minute+60, minute+180) + "--\n"
	if got := everything(t, st); got != want {
		t.Errorf("left\n%swant\n%s", got, want)
	}
}
