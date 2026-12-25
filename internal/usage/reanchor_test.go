package usage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// A conversation spread over files whose counter restarted in the first: each
// file goes on from where the one before it left the counter, also within the
// turn that did.
func TestThirdFileContinuesARestartedCounter(t *testing.T) {
	first := accountingMeta + accountingTurn("one") + accountingToken(1000, 1000) +
		accountingTurn("two") + accountingToken(100, 100) + accountingToken(130, 30)
	second := accountingMeta + accountingTurn("three") + accountingToken(150, 20)
	for _, tc := range []struct {
		name, third string
		want        int64
	}{
		{"the same turn", accountingTurn("three") + accountingToken(180, 30), 1180},
		{"its last count again", accountingTurn("three") + accountingToken(150, 20), 1150},
		{"its last count and more", accountingTurn("three") + accountingToken(150, 20) + accountingToken(180, 30), 1180},
		{"the next turn", accountingTurn("four") + accountingToken(180, 30), 1180},
		{"a turn that restarts it", accountingTurn("four") + accountingToken(40, 40), 1190},
	} {
		for _, scans := range []string{"one by one", "at once", "scope of an earlier version"} {
			t.Run(tc.name+" "+scans, func(t *testing.T) {
				st, home, path := accountingFixture(t)
				for i, content := range []string{first, second, accountingMeta + tc.third} {
					appendAccounting(t, filepath.Join(filepath.Dir(path), string(rune('a'+i))+".jsonl"), content)
					if scans != "at once" {
						scanResponses(t, st, home)
					}
					if i == 1 && scans == "scope of an earlier version" {
						// 1.2.0 kept the turn's scope for the session.
						execLedger(t, st, `UPDATE session_cursors SET accounting_json=replace(accounting_json,'"scope":"session"','"scope":"turn"')`)
					}
				}
				scanResponses(t, st, home)
				accountingTotal(t, st, tc.want)
				if warnings, err := st.Warnings(context.Background(), 10); err != nil || len(warnings) > 0 {
					t.Fatalf("warnings=%+v, %v", warnings, err)
				}
			})
		}
	}
}

// The first count of a resumed file can leave out the optional categories.
func TestResumedCounterWithoutOptionalCategories(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+accountingToken(1000, 1000)+accountingTurn("two")+
		tokenLine("2026-09-08T01:00:00Z", usage(100, 40, 0, 0, 0, 100), usage(100, 40, 0, 0, 0, 100))+"\n")
	scanResponses(t, st, home)
	appendAccounting(t, filepath.Join(filepath.Dir(path), "b.jsonl"), accountingMeta+accountingTurn("three")+
		withoutCached(tokenLine("2026-09-08T01:00:00Z", usage(120, 0, 0, 0, 0, 120), usage(20, 0, 0, 0, 0, 20)))+"\n")
	scanResponses(t, st, home)
	accountingTotal(t, st, 1120)
}

func withoutCached(line string) string {
	return strings.ReplaceAll(line, `"cached_input_tokens":0,`, "")
}

// cutRollout is a fork whose own records are the turns one to three, and the
// same rollout with everything before turn two cut away.
func cutRollout(count bool) (whole, cut string) {
	const at = "2026-09-08T01:00:00Z"
	request := func(turn, id string, n, turnTotal, total int64) string {
		line := responseLine("child", turn, id, at, usage(n, 0, 0, 0, 0, n), usage(turnTotal, 0, 0, 0, 0, turnTotal))
		if count {
			line += tokenLine(at, usage(total, 0, 0, 0, 0, total), usage(n, 0, 0, 0, 0, n)) + "\n"
		}
		return line
	}
	start := func(turn string) string {
		return `{"timestamp":"` + at + `","type":"event_msg","payload":{"type":"task_started","turn_id":"` + turn + `","started_at":1788829200}}` + "\n" + accountingTurn(turn)
	}
	filler := `{"type":"response_item","payload":{"type":"message","text":"` + strings.Repeat("x", 8192) + `"}}` + "\n"
	meta := func(fork string) string {
		return `{"timestamp":"2026-09-08T00:00:00Z","type":"session_meta","payload":{"id":"child"` + fork + `,"cwd":"/p","originator":"codex_vscode"}}` + "\n"
	}
	parent := `{"timestamp":"2026-09-08T00:00:00Z","type":"session_meta","payload":{"id":"parent"}}` + "\n" + accountingToken(500, 500)
	last := start("two") + request("two", "two-a", 40, 40, 640) + request("two", "two-b", 60, 100, 700) + filler +
		start("three") + request("three", "three-a", 5, 5, 705) +
		`{"timestamp":"` + at + `","type":"event_msg","payload":{"type":"task_complete","turn_id":"three"}}` + "\n"
	whole = meta(`,"forked_from_id":"parent"`) + parent + start("one") + request("one", "one-a", 100, 100, 600) + filler + filler + last
	return whole, meta("") + last
}

const cutSettings = `{"timestamp":"2026-09-09T01:00:00Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"child","thread_settings":{"model":"gpt-6.3-astra","service_tier":"priority"}}}` + "\n"

// A rollout whose earlier part was cut away is read on from where it still
// holds what was counted last: what was cut stays counted, what is left is not
// counted twice, and what was written since is.
func TestCutRolloutIsReadOnFromWhatWasCountedLast(t *testing.T) {
	next := cutSettings + newerTurnContext("four", "gpt-5.4") +
		responseLine("child", "four", "four-a", "2026-09-09T01:00:00Z", usage(7, 0, 0, 0, 0, 7), usage(7, 0, 0, 0, 0, 7))
	for _, tc := range []struct {
		name    string
		count   bool
		tail    string
		grown   bool
		upgrade bool
		want    int64
	}{
		{"nothing new", true, "", false, false, 205},
		{"a new turn", true, next, false, false, 212},
		{"a new turn, no token counts", false, next, false, false, 212},
		{"grown past the old size", true, `{"type":"response_item","payload":{"type":"message","text":"` + strings.Repeat("y", 40000) + `"}}` + "\n" + next, true, false, 212},
		{"parts an upgrade reads again", true, next, false, true, 212},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, home, path := accountingFixture(t)
			whole, cut := cutRollout(tc.count)
			appendAccounting(t, path, whole)
			scanResponses(t, st, home)
			accountingTotal(t, st, 205)
			before := listEvents(t, st)
			if cursor, _, err := st.GetCursor(ctx, path); err != nil || cursor.ReplayOffset <= 0 {
				t.Fatalf("fixture is no fork: %+v, %v", cursor, err)
			}
			if tc.upgrade {
				execLedger(t, st, `DELETE FROM plan_backfills`)
				execLedger(t, st, `DELETE FROM mode_file_backfills`)
			}
			// The refusal of an earlier version goes with the repair.
			if err := st.AddWarning(ctx, "rollout_truncated", path, "cut"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(cut+tc.tail), 0600); err != nil {
				t.Fatal(err)
			}
			if (len(cut+tc.tail) > len(whole)) != tc.grown {
				t.Fatalf("fixture is %d bytes of %d", len(cut+tc.tail), len(whole))
			}
			for range 2 {
				scanResponses(t, st, home)
				accountingTotal(t, st, tc.want)
			}
			kept := map[string]model.UsageEvent{}
			for _, event := range listEvents(t, st) {
				kept[event.ID] = event
				if event.TurnID == "four" && (event.Model != "gpt-5.4" || event.ServiceMode.ServiceTier != "priority") {
					t.Fatalf("new turn read as %+v", event)
				}
			}
			for _, event := range before {
				if kept[event.ID].Usage != event.Usage || !kept[event.ID].Timestamp.Equal(event.Timestamp) {
					t.Fatalf("event changed: %+v to %+v", event, kept[event.ID])
				}
			}
			cursor, _, err := st.GetCursor(ctx, path)
			if cursor.Rewrite.MetaAt != "" {
				t.Fatalf("a file whose records tell their times is kept as %+v", cursor.Rewrite)
			}
			if err != nil || cursor.ReplayOffset != 0 || cursor.ForkedFromID != "" || cursor.Offset != int64(len(cut+tc.tail)) {
				t.Fatalf("cursor %+v, %v", cursor, err)
			}
			if got := forkOrigin(t, st, "child"); got != "parent" {
				t.Fatalf("fork origin = %q", got)
			}
			if warnings, err := st.Warnings(ctx, 10); err != nil || len(warnings) > 0 {
				t.Fatalf("warnings=%+v, %v", warnings, err)
			}
			for _, table := range []string{"plan_backfills", "mode_file_backfills"} {
				if n := countRows(t, st, table); n != 1 {
					t.Fatalf("%s: %d files done", table, n)
				}
			}
			appendAccounting(t, path, responseLine("child", "four", "four-b", "2026-09-09T01:00:00Z", usage(1, 0, 0, 0, 0, 1), usage(8, 0, 0, 0, 0, 8)))
			scanResponses(t, st, home)
			if tc.tail != "" {
				accountingTotal(t, st, tc.want+1)
			}
		})
	}
}

// A cut file that does not hold what was counted last, or says otherwise than
// the ledger, still needs a rebuild. It is not read again until it changes.
func TestCutRolloutThatProvesNothingNeedsARebuild(t *testing.T) {
	whole, cut := cutRollout(true)
	for name, content := range map[string]string{
		"its end cut away":        cut[:strings.Index(cut, `"turn_id":"three"`)],
		"another request":         strings.Replace(cut, usage(60, 0, 0, 0, 0, 60), usage(61, 0, 0, 0, 0, 61), 1),
		"the counter in no turn":  strings.ReplaceAll(cut, `"three"`, `"other"`),
		"another thread's":        strings.Replace(cut, `"id":"child"`, `"id":"twin1"`, 1),
		"one time on every line":  strings.ReplaceAll(cut, "2026-09-08T00:00:00Z", "2026-09-08T01:00:00Z"),
		"without its own opening": cut[strings.Index(cut, "\n")+1:],
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st, home, path := accountingFixture(t)
			appendAccounting(t, path, whole)
			scanResponses(t, st, home)
			if end := strings.LastIndex(content, "\n"); end >= 0 {
				content = content[:end+1]
			}
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			scanner := &Scanner{Store: st}
			for range 2 {
				var rebuild *RebuildRequiredError
				if _, err := scanner.Scan(ctx, []string{home}, false); !errors.As(err, &rebuild) || rebuild.Kind != "rollout_truncated" {
					t.Fatalf("scan: %v", err)
				}
				accountingTotal(t, st, 205)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if scanner.refused[fspath.Key(path)] != versionOf(info) {
				t.Fatalf("refused %+v", scanner.refused)
			}
			// Put back, it is checked again.
			if err := os.WriteFile(path, []byte(whole), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := scanner.Scan(ctx, []string{home}, false); err != nil {
				t.Fatal(err)
			}
			accountingTotal(t, st, 205)
			if len(scanner.refused) != 0 {
				t.Fatalf("still refused: %+v", scanner.refused)
			}
		})
	}
}

// A counter that restarted without naming its optional categories holds none
// of the earlier turn's: only the file's time changed here.
func TestTouchedFileWithARestartedCounter(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+
		tokenLine("2026-09-08T01:00:00Z", usage(100, 40, 0, 0, 0, 100), usage(100, 40, 0, 0, 0, 100))+"\n"+accountingTurn("two")+
		withoutCached(tokenLine("2026-09-08T01:00:00Z", usage(50, 0, 0, 0, 0, 50), usage(50, 0, 0, 0, 0, 50)))+"\n")
	scanResponses(t, st, home)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	scanResponses(t, st, home)
	accountingTotal(t, st, 150)
}

// A fork read only up to its parent's history keeps none of the plans an
// earlier version gave it for the parent's turns.
func TestForkWithNothingOfItsOwnDropsTheParentsPlans(t *testing.T) {
	st, home, path := accountingFixture(t)
	whole, _ := cutRollout(true)
	parentTurn := accountingTurn("parents")
	at := strings.Index(whole, `{"timestamp":"2026-09-08T01:00:00Z","type":"event_msg","payload":{"type":"task_started"`)
	history := whole[:at] + parentTurn
	appendAccounting(t, path, history)
	if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	appendAccounting(t, path, whole[at:])
	execLedger(t, st, `DELETE FROM plan_backfills`)
	execLedger(t, st, `INSERT INTO turn_plans(session_id,turn_id,plan) VALUES('child','parents','pro')`)
	scanResponses(t, st, home)
	if n := countRows(t, st, "turn_plans"); n != 0 {
		t.Fatalf("%d plans kept", n)
	}
}

// A cut fork can keep the parent's history it opens with, whose records all
// have the time the fork opened: they tell nothing of the fork's own.
func TestCutForkThatKeepsItsParentsHistory(t *testing.T) {
	st, home, path := accountingFixture(t)
	whole, _ := cutRollout(true)
	const opened, at = "2026-09-08T00:00:00Z", "2026-09-08T01:00:00Z"
	parents := newerTurnContext("parents", "gpt-5.4") + tokenLine(opened, usage(500, 0, 0, 0, 0, 500), usage(500, 0, 0, 0, 0, 500)) + "\n"
	one := strings.Index(whole, `{"timestamp":"`+at+`","type":"event_msg","payload":{"type":"task_started"`)
	two := strings.Index(whole, `{"timestamp":"`+at+`","type":"event_msg","payload":{"type":"task_started","turn_id":"two"`)
	history := strings.Replace(whole[:one], accountingToken(500, 500), parents, 1)
	appendAccounting(t, path, history+whole[one:])
	scanResponses(t, st, home)
	accountingTotal(t, st, 205)
	next := responseLine("child", "three", "three-b", at, usage(7, 0, 0, 0, 0, 7), usage(12, 0, 0, 0, 0, 12))
	if err := os.WriteFile(path, []byte(history+whole[two:]+next), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		scanResponses(t, st, home)
		accountingTotal(t, st, 212)
	}
	cursor, _, err := st.GetCursor(context.Background(), path)
	if err != nil || cursor.ReplayOffset != int64(len(history)) || cursor.ForkedFromID != "parent" {
		t.Fatalf("cursor %+v, %v", cursor, err)
	}
}

// What an upgrade reads again of a file whose time alone changed, it reads in
// the scan that finds so.
func TestTouchedFileIsBroughtToTheCurrentRules(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+accountingToken(100, 100))
	scanResponses(t, st, home)
	execLedger(t, st, `DELETE FROM mode_file_backfills`)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	scanResponses(t, st, home)
	if n := countRows(t, st, "mode_file_backfills"); n != 1 {
		t.Fatalf("%d files done", n)
	}
	accountingTotal(t, st, 100)
}

// A compaction names the model of the turn before it, which a file cut to
// start there has nowhere else.
func TestCutFileTakesItsModelFromTheCompaction(t *testing.T) {
	state := store.FileCursor{}
	line := `{"window_number":2,"resume_metadata":{"previous_turn_settings":{"model":"gpt-6.3-astra"}}}`
	if counts := follow(&state, envelope{Type: "compacted", Payload: []byte(line)}, "child"); counts || state.Model != "gpt-6.3-astra" {
		t.Fatalf("counts=%v model=%q", counts, state.Model)
	}
}
