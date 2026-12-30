package usage

import (
	"context"
	"fmt"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

const (
	forkParent = "01900000-1000-7000-8000-000000000001"
	forkChild  = "01900000-3000-7000-8000-000000000002"
	forkOpened = "2026-08-13T02:00:00Z"
)

// forkTask is a task event of a turn, timed after the fork's opening.
func forkTask(at, kind, turn string, started, completed time.Duration) string {
	opened, _ := time.Parse(time.RFC3339, forkOpened)
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":%q,"turn_id":%q,"started_at":%d,"completed_at":%d}}`,
		at, kind, turn, opened.Add(started).Unix(), opened.Add(completed).Unix()) + "\n"
}

func forkContext(at, turn string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"turn_id":%q,"model":"gpt-6.3-astra"}}`, at, turn) + "\n"
}

// forkOpening is a fork that copies one turn of its parent.
func forkOpening() string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"forked_from_id":%q}}`, forkOpened, forkChild, forkParent) + "\n" +
		fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q}}`, forkOpened, forkParent) + "\n" +
		forkTask(forkOpened, "task_started", "0c9f1d3e-0000-4000-8000-000000000001", -time.Hour, 0) +
		countLine(forkOpened, 150, 150, "null")
}

func checkForkTimes(t *testing.T, label string, st *store.Store, want map[int64]time.Duration) {
	t.Helper()
	opened, _ := time.Parse(time.RFC3339, forkOpened)
	events := eventsByTotal(t, st)
	if len(events) != len(want) {
		t.Errorf("%s: %d events, want %d", label, len(events), len(want))
	}
	for total, after := range want {
		if got := events[total].Timestamp; !got.Equal(opened.Add(after)) {
			t.Errorf("%s: request of %d tokens at %v, want %v", label, total, got, opened.Add(after))
		}
	}
}

// Codex can write a fork, too, with its opening time on every record. Its
// requests take the times of their turns; a turn Codex adds around the cut
// takes none of them. A ledger that has them at the one time moves them once.
func TestForkWithOneTimeTakesItsTurnsTimes(t *testing.T) {
	const one, two = "01900000-3100-7000-8000-000000000005", "01900000-3200-7000-8000-000000000006"
	st, home, path, dbPath := settingsFixture(t)
	appendAccounting(t, path, forkOpening()+
		forkTask(forkOpened, "task_started", one, time.Hour, 0)+forkContext(forkOpened, one)+
		forkTask(forkOpened, "task_started", "rollout-1", 0, 0)+countLine(forkOpened, 30, 180, "null")+
		forkTask(forkOpened, "task_complete", one, time.Hour, 2*time.Hour)+
		forkTask(forkOpened, "task_started", two, 5*time.Hour, 0)+forkContext(forkOpened, two)+countLine(forkOpened, 7, 187, "null"))
	want := map[int64]time.Duration{30: 2 * time.Hour, 7: 5 * time.Hour}
	scanResponses(t, st, home)
	checkForkTimes(t, "live", st, want)
	if got := eventsByTotal(t, st)[30].TurnID; got != one {
		t.Errorf("turn = %q", got)
	}
	opened, _ := time.Parse(time.RFC3339, forkOpened)
	st = readAgain(t, st, home, dbPath, fmt.Sprintf(`UPDATE usage_events SET usage_at=%d`, opened.Unix()), `UPDATE file_cursors SET rewrite_json='{}'`)
	checkForkTimes(t, "upgraded", st, want)
	// What follows goes on from the state the upgrade leaves.
	appendAccounting(t, path, countLine(forkOpened, 3, 190, "null")+forkTask(forkOpened, "task_complete", two, 5*time.Hour, 6*time.Hour))
	scanResponses(t, st, home)
	want[7], want[3] = 6*time.Hour, 6*time.Hour
	checkForkTimes(t, "appended", st, want)
	checkForkTimes(t, "read again", readAgain(t, st, home, dbPath), want)
}

// A rollout whose first request has its own time keeps every record's.
func TestForkWithOwnTimesKeepsThem(t *testing.T) {
	const one = "01900000-3100-7000-8000-000000000005"
	st, home, path, dbPath := settingsFixture(t)
	appendAccounting(t, path, forkOpening()+forkTask(forkOpened, "task_started", one, 0, 0)+forkContext(forkOpened, one)+
		countLine("2026-08-13T02:01:00Z", 30, 180, "null")+forkTask("2026-08-13T03:00:00Z", "task_complete", one, 0, time.Hour))
	want := map[int64]time.Duration{30: time.Minute}
	scanResponses(t, st, home)
	checkForkTimes(t, "live", st, want)
	checkForkTimes(t, "read again", readAgain(t, st, home, dbPath), want)
}

// A fork that tells its own only by going on does so with a line that is not
// read or has no time as well.
func TestForkGoesOnInAnyLine(t *testing.T) {
	count := func(at string) string {
		return tokenLine("2026-11-20T02:00:0"+at+"Z", state(3000).json(), state(600).json())
	}
	for name, c := range map[string]struct {
		lines []string
		want  int64
	}{
		"in a count":             {[]string{count("7")}, 600},
		"in one without a time":  {[]string{count("7"), `{"type":"turn_context","payload":{"model":"m"}}`}, 600},
		"in one that is earlier": {[]string{count("7"), `{"timestamp":"2026-11-20T01:00:00Z","type":"turn_context","payload":{"model":"m"}}`}, 600},
		"in an answer":           {[]string{count("0.800"), `{"timestamp":"2026-11-20T02:00:05Z","type":"response_item","payload":{"type":"message","content":"x"}}`}, 600},
		"not yet":                {[]string{count("0.800")}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHistoryLedger(t, 1)
			l.write(t, 0, "02", historyChild, append([]string{historyMeta("2026-11-20T02:00:00Z", historyChild, historyParent, "")}, c.lines...)...)
			l.check(t, "read", false, c.want)
			l.check(t, "rebuilt", true, c.want)
		})
	}
}

// A fork's own turns need not have a UUIDv7: the first that starts once the
// fork is open ends the parent's replay. A ledger that skipped them as the
// parent's counts them once, even where it noted them as counted.
func TestForkTurnsWithOtherIDsAreItsOwn(t *testing.T) {
	ctx := context.Background()
	const first, second = "7b1c2d3e-0000-4000-8000-000000000003", "01900000-3200-7000-8000-000000000006"
	const at1, at2 = "2026-08-13T02:01:00Z", "2026-08-13T05:00:00Z"
	st, home, path, dbPath := settingsFixture(t)
	skipped := forkTask(at1, "task_started", first, time.Minute, 0) + forkContext(at1, first) + countLine(at1, 30, 180, "null") + countLine(at1, 5, 185, "null")
	appendAccounting(t, path, forkOpening()+skipped+
		forkTask(at2, "task_started", second, 3*time.Hour, 0)+forkContext(at2, second)+countLine(at2, 7, 192, "null"))
	want := map[int64]time.Duration{30: time.Minute, 5: time.Minute, 7: 3 * time.Hour}
	scanResponses(t, st, home)
	checkForkTimes(t, "live", st, want)
	accountingTotal(t, st, 42)

	boundary := len(forkOpening()+skipped) + len(forkTask(at2, "task_started", second, 3*time.Hour, 0))
	for _, total := range []int64{180, 185} {
		if err := st.RecordSessionPoint(ctx, forkChild, model.TokenUsage{Input: total, Total: total}, model.TokenUsage{}); err != nil {
			t.Fatal(err)
		}
	}
	st = readAgain(t, st, home, dbPath, `DELETE FROM usage_events WHERE turn_id='`+first+`'`,
		fmt.Sprintf(`UPDATE file_cursors SET replay_offset=%d`, boundary))
	checkForkTimes(t, "upgraded", st, want)
	accountingTotal(t, st, 42)
	appendAccounting(t, path, countLine(at2, 9, 201, "null"))
	scanResponses(t, st, home)
	accountingTotal(t, st, 51)
	st = readAgain(t, st, home, dbPath)
	accountingTotal(t, st, 51)
}
