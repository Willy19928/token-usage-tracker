package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

const (
	guardianBefore = "guardian-before"
	guardianAfter  = "guardian-after"
	guardianParent = "guardian-parent"
	turnBefore     = "turn-before"
	turnAfter      = "turn-after"
)

var (
	guardianBase  = usage(6000, 5800, 200, 40, 0, 6040)
	guardianOwn   = usage(180, 170, 3, 7, 0, 187)
	guardianTotal = usage(6180, 5970, 203, 47, 0, 6227)
)

func guardianMeta(id string) string {
	return fmt.Sprintf(`{"timestamp":"2026-09-08T01:00:00Z","type":"session_meta","payload":{"session_id":%q,"id":%q,"parent_thread_id":%q,"source":{"subagent":{"other":"guardian"}}}}`,
		guardianParent, id, guardianParent) + "\n"
}

func guardianRecord(thread, turn, id, request, turnTotal, threadTotal string) string {
	return fmt.Sprintf(`{"thread_id":%q,"turn_id":%q,"session_id":%q,"response_id":%q,"model":"gpt-6.2-astra","usage":%s,"turn_token_usage":%s,"thread_token_usage":%s}`,
		thread, turn, guardianParent, id, request, turnTotal, threadTotal)
}

// guardianFiles is a guardian and the one that takes over from it: the second
// opens on the first's compacted context, repeats its counter, and then makes
// its own request.
func guardianFiles(records, mirror, reset bool) (string, string) {
	before := guardianMeta(guardianBefore) + settingsLine(guardianBefore, "gpt-6.2-astra", `"priority"`) +
		startedLine(turnBefore) + newerTurnContext(turnBefore, "gpt-6.2-astra")
	if records {
		before += `{"timestamp":"2026-09-08T01:00:00Z","type":"token_usage_record","payload":` +
			guardianRecord(guardianBefore, turnBefore, "resp-before", guardianBase, guardianBase, guardianBase) + "}\n"
	}
	before += tokenLine("2026-09-08T01:00:00Z", guardianBase, guardianBase) + "\n"

	after := guardianMeta(guardianAfter) +
		`{"timestamp":"2026-09-08T02:00:00Z","type":"compacted","payload":{"message":"","window_number":2,"latest_token_usage_record":` +
		guardianRecord(guardianBefore, turnBefore, "resp-before", guardianBase, guardianBase, guardianBase) + "}}\n" +
		newerTurnContext(turnBefore, "gpt-6.2-astra")
	if mirror {
		after += tokenLine("2026-09-08T02:00:00Z", guardianBase, guardianBase) + "\n"
	}
	after += settingsLine(guardianAfter, "gpt-6.2-astra", `"priority"`) + startedLine(turnAfter) +
		newerTurnContext(turnAfter, "gpt-6.2-astra")
	if records {
		after += `{"timestamp":"2026-09-08T02:00:01Z","type":"token_usage_record","payload":` +
			guardianRecord(guardianAfter, turnAfter, "resp-after", guardianOwn, guardianOwn, guardianTotal) + "}\n"
	}
	if reset {
		after += tokenLine("2026-09-08T02:00:01Z", guardianOwn, guardianOwn) + "\n"
	} else {
		after += tokenLine("2026-09-08T02:00:01Z", guardianTotal, guardianOwn) + "\n"
	}
	return before, after
}

func writeGuardians(t *testing.T, home string, records, mirror, reset bool) string {
	t.Helper()
	before, after := guardianFiles(records, mirror, reset)
	dir := filepath.Join(home, "sessions")
	appendAccounting(t, filepath.Join(dir, "rollout-2026-09-08T01-00-00-"+guardianBefore+".jsonl"), before)
	path := filepath.Join(dir, "rollout-2026-09-08T02-00-00-"+guardianAfter+".jsonl")
	appendAccounting(t, path, after)
	return path
}

func sessionEvents(t *testing.T, st *store.Store, session string) []model.UsageEvent {
	t.Helper()
	events, err := st.Events(context.Background(), store.EventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []model.UsageEvent
	for _, event := range events {
		if event.SessionID == session {
			out = append(out, event)
		}
	}
	return out
}

func checkGuardianAfter(t *testing.T, st *store.Store) {
	t.Helper()
	accountingTotal(t, st, 6040+187)
	events := sessionEvents(t, st, guardianAfter)
	if len(events) != 1 || events[0].TurnID != turnAfter || events[0].Usage.Total != 187 ||
		events[0].ServiceMode.ServiceMode != model.ModeFast {
		t.Fatalf("taking-over guardian events = %+v", events)
	}
}

// A guardian that opens on its predecessor's compacted context first repeats
// the predecessor's counter, which the predecessor's own rollout counted. Only
// its own request is its usage, whether it writes request records or only
// token counts, repeats the counter or not, and continues or restarts it.
func TestGuardianOpeningOnPredecessorCountsOnlyItsOwnUsage(t *testing.T) {
	for _, c := range []struct {
		name                   string
		records, mirror, reset bool
	}{
		{"records", true, true, false},
		{"token counts", false, true, false},
		{"no repeat", false, false, false},
		{"restarted counter", false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, incremental := range []bool{false, true} {
				st, home, _, _ := settingsFixture(t)
				path := writeGuardians(t, home, c.records, c.mirror, c.reset)
				if incremental {
					// The opening alone, then the rest.
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					lines := strings.SplitAfter(string(data), "\n")
					if err := os.WriteFile(path, []byte(strings.Join(lines[:3], "")), 0600); err != nil {
						t.Fatal(err)
					}
					scanResponses(t, st, home)
					appendAccounting(t, path, strings.Join(lines[3:], ""))
				}
				scanResponses(t, st, home)
				checkGuardianAfter(t, st)
				var cursor store.FileCursor
				if cursor, _, _ = st.GetCursor(context.Background(), path); cursor.Rewrite.Rewritten {
					t.Fatalf("another thread's compaction marked the file rewritten")
				}
			}
		})
	}
}

// A ledger from an earlier version holds the repeated counter as the taking-
// over guardian's usage. Reading the file again removes exactly that event;
// the same kind of event of a rollout no longer on disk stays.
func TestUpgradeRemovesCounterCopiedFromPredecessor(t *testing.T) {
	ctx := context.Background()
	st, home, _, dbPath := settingsFixture(t)
	writeGuardians(t, home, true, true, false)
	scanResponses(t, st, home)
	base := model.TokenUsage{Input: 6000, CachedInput: 5800, CacheWriteInput: 200, Output: 40, Total: 6040}
	copied := func(session string) model.UsageEvent {
		return model.UsageEvent{
			ID:        stableJSONLEventID(session+"\x00turn:"+turnBefore, 0, base),
			SessionID: session, TurnID: turnBefore, Timestamp: time.Date(2026, 9, 8, 2, 0, 0, 0, time.UTC),
			Model: "gpt-6.2-astra", AgentType: "guardian", Usage: base, CodexHome: home,
			Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact,
		}
	}
	for _, session := range []string{guardianAfter, "guardian-gone"} {
		if inserted, err := st.InsertEvent(ctx, copied(session), ""); err != nil || !inserted {
			t.Fatalf("insert %s: %v %v", session, inserted, err)
		}
	}
	st.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE meta SET value='2' WHERE key='mode_backfill_version'`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanResponses(t, st, home)
	if gone := sessionEvents(t, st, "guardian-gone"); len(gone) != 1 {
		t.Fatalf("event of a rollout no longer on disk = %+v", gone)
	}
	accountingTotal(t, st, 6040+187+6040)
	events := sessionEvents(t, st, guardianAfter)
	if len(events) != 1 || events[0].TurnID != turnAfter || events[0].Usage.Total != 187 {
		t.Fatalf("taking-over guardian events = %+v", events)
	}
}

// A token count without usage between turns belongs to no turn. Reading an
// upgraded ledger's files again agrees with the live scan, and replaces a mode
// an earlier pass gave the turn before from such a count.
func TestEmptyTokenCountGivesNoTurnTheNextTier(t *testing.T) {
	ctx := context.Background()
	st, home, path, dbPath := settingsFixture(t)
	empty := `{"timestamp":"2026-09-08T01:00:00Z","type":"event_msg","payload":{"type":"token_count","info":null}}` + "\n"
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		newerTurnContext("zero", "gpt-6.3-astra")+modelRecord("zero", "zero-a", "", 10)+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+empty+
		startedLine("one")+newerTurnContext("one", "gpt-6.3-astra")+modelRecord("one", "one-a", "", 20)+
		settingsLine(settingsThread, "gpt-6.3-astra", `"default"`)+empty+
		startedLine("two")+newerTurnContext("two", "gpt-6.3-astra")+modelRecord("two", "two-a", "", 30))
	want := map[string]string{"zero": model.ModeUnknown, "one": model.ModeFast, "two": model.ModeStandard}
	check := func(label string) {
		t.Helper()
		events := turnModes(t, st)
		for turn, mode := range want {
			if got := events[turn].ServiceMode; got.ServiceMode != mode || strings.HasSuffix(got.ModeSource, "_conflict") {
				t.Fatalf("%s: turn %s mode=%+v want %s", label, turn, got, mode)
			}
		}
	}
	scanResponses(t, st, home)
	check("live")
	// What the earlier pass wrote for the turns before each switch.
	if err := st.PutTurnModes(ctx, []store.TurnMode{
		{Home: home, SessionID: settingsThread, TurnID: "zero", Mode: model.ModeFromTier("priority", "jsonl_thread_settings")},
		{Home: home, SessionID: settingsThread, TurnID: "one", Mode: model.ModeFromTier("default", "jsonl_thread_settings")},
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE meta SET value='2' WHERE key='mode_backfill_version'`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if st, err = store.Open(dbPath); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanResponses(t, st, home)
	check("read again")
}

// A file an earlier version read to its end and that has not changed since
// gets the anchor and thread state newer versions keep at the offset. The
// anchor catches a rewrite that leaves a line boundary at the old offset, and
// the state gives a compaction opening the next turn the switched model while
// a request of the running turn keeps its own.
func TestUnchangedFileGetsAnchorAndThreadState(t *testing.T) {
	for _, next := range []string{"rewrite", "next turn", "same turn"} {
		t.Run(next, func(t *testing.T) {
			ctx := context.Background()
			st, home, path, dbPath := settingsFixture(t)
			head := `{"type":"session_meta","payload":{"id":"` + settingsThread + `"}}` + "\n" +
				`{"type":"response_item","payload":{"type":"message","text":"` + strings.Repeat("x", 8192) + `"}}` + "\n" +
				`{"type":"compacted","payload":{"message":"summary"}}` + "\n" +
				settingsLine(settingsThread, "gpt-6.2-astra", `"default"`) + startedLine("one") +
				newerTurnContext("one", "gpt-6.2-astra")
			tail := modelRecord("one", "one-a", "", 100) + settingsLine(settingsThread, "gpt-6.3-astra", `"default"`)
			appendAccounting(t, path, head+tail)
			scanResponses(t, st, home)
			st.Close()
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{
				`UPDATE file_cursors SET boundary_hash='',context_turn='',settings_model=''`,
				`UPDATE meta SET value='2' WHERE key='mode_backfill_version'`,
			} {
				if _, err := db.Exec(q); err != nil {
					db.Close()
					t.Fatal(err)
				}
			}
			db.Close()
			if st, err = store.Open(dbPath); err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			scanResponses(t, st, home)
			cursor, _, err := st.GetCursor(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(cursor.BoundaryHash) ||
				cursor.ContextTurn != "one" || cursor.SettingsModel != "gpt-6.3-astra" {
				t.Fatalf("cursor anchor=%q context=%q settings=%q", cursor.BoundaryHash, cursor.ContextTurn, cursor.SettingsModel)
			}
			switch next {
			case "rewrite":
				// The same length again, so the old offset still ends a line.
				changed := strings.Replace(tail, "one-a", "one-b", 1)
				if err := os.WriteFile(path, []byte(head+changed), 0600); err != nil {
					t.Fatal(err)
				}
				appendAccounting(t, path, modelRecord("two", "two-a", "", 5))
				var rebuild *RebuildRequiredError
				if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); !errors.As(err, &rebuild) || rebuild.Kind != "rollout_rewritten" {
					t.Fatalf("rewritten file read on from the old offset: %v", err)
				}
			case "next turn":
				appendAccounting(t, path, modelRecord("two", "two-compact", "", 40))
				scanResponses(t, st, home)
				if got := turnModes(t, st)["two"].Model; got != "gpt-6.3-astra" {
					t.Fatalf("compaction opening the next turn model=%q", got)
				}
			case "same turn":
				appendAccounting(t, path, modelRecordTotal("one", "one-late", "", 40, 140))
				scanResponses(t, st, home)
				events, err := st.Events(ctx, store.EventQuery{Limit: 100})
				if err != nil {
					t.Fatal(err)
				}
				for _, event := range events {
					if event.Model != "gpt-6.2-astra" {
						t.Fatalf("request of the running turn model=%q", event.Model)
					}
				}
			}
		})
	}
}

// A taking-over guardian's thread counter goes on from its predecessor's. When
// its turn counter restarts within the turn, the thread counter still proves
// the request: it counts, across scans, and after an upgrade from a version
// that marked the opening a rewrite and kept no inherited counter.
func TestGuardianTurnCounterRestartCountsOnInheritedCounter(t *testing.T) {
	second := usage(50, 40, 0, 5, 0, 55)
	tail := `{"timestamp":"2026-09-08T02:00:02Z","type":"token_usage_record","payload":` +
		guardianRecord(guardianAfter, turnAfter, "resp-after-2", second, second, usage(6230, 6010, 203, 52, 0, 6282)) + "}\n" +
		tokenLine("2026-09-08T02:00:02Z", usage(6230, 6010, 203, 52, 0, 6282), second) + "\n"
	for _, c := range []struct {
		name     string
		upgraded bool
	}{{"live", false}, {"upgraded", true}} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st, home, _, dbPath := settingsFixture(t)
			path := writeGuardians(t, home, true, true, false)
			scanResponses(t, st, home)
			checkGuardianAfter(t, st)
			if c.upgraded {
				cursor, _, err := st.GetCursor(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				cursor.Rewrite = store.RolloutRewrite{MetaAt: "2026-09-08T01:00:00Z", Rewritten: true}
				if err := st.PutCursor(ctx, cursor); err != nil {
					t.Fatal(err)
				}
				st.Close()
				db, err := sql.Open("sqlite", dbPath)
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec(`UPDATE meta SET value='3' WHERE key='mode_backfill_version'`)
				db.Close()
				if err != nil {
					t.Fatal(err)
				}
				if st, err = store.Open(dbPath); err != nil {
					t.Fatal(err)
				}
				defer st.Close()
			}
			appendAccounting(t, path, tail)
			scanResponses(t, st, home)
			accountingTotal(t, st, 6040+187+55)
			cursor, _, err := st.GetCursor(ctx, path)
			if err != nil || cursor.Rewrite.Rewritten || cursor.Rewrite.Inherited == nil || cursor.Rewrite.Inherited.Total != 6040 {
				t.Fatalf("rewrite = %+v, %v; want the inherited counter and no rewrite mark", cursor.Rewrite, err)
			}
		})
	}
}
