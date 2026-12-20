package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
)

const settingsThread = "settings-test"

func settingsLine(thread, modelName, tier string) string {
	return fmt.Sprintf(`{"timestamp":"2026-09-08T01:00:00Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":%q,"thread_settings":{"model":%q,"model_provider_id":"openai","service_tier":%s,"approval_policy":"never"}}}`,
		thread, modelName, tier) + "\n"
}

func startedLine(turn string) string {
	return fmt.Sprintf(`{"timestamp":"2026-09-08T01:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":%q}}`, turn) + "\n"
}

// newerTurnContext has no service_tier, as newer Codex writes it.
func newerTurnContext(turn, modelName string) string {
	return fmt.Sprintf(`{"timestamp":"2026-09-08T01:00:00Z","type":"turn_context","payload":{"turn_id":%q,"root_turn_id":%q,"cwd":"/p","model":%q,"approval_policy":"never"}}`,
		turn, turn, modelName) + "\n"
}

func modelRecord(turn, id, modelName string, n int64) string {
	return modelRecordTotal(turn, id, modelName, n, n)
}

func modelRecordTotal(turn, id, modelName string, n, total int64) string {
	field := ""
	if modelName != "" {
		field = fmt.Sprintf(`"model":%q,`, modelName)
	}
	return fmt.Sprintf(`{"timestamp":"2026-09-08T01:00:00Z","type":"token_usage_record","payload":{"thread_id":%q,"turn_id":%q,"response_id":%q,%s"usage":%s,"turn_token_usage":%s}}`,
		settingsThread, turn, id, field, usage(n, 0, 0, 0, 0, n), usage(total, 0, 0, 0, 0, total)) + "\n"
}

func settingsFixture(t *testing.T) (*store.Store, string, string, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "codex")
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "usage.sqlite")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, home, filepath.Join(home, "sessions", "settings.jsonl"), dbPath
}

func turnModes(t *testing.T, st *store.Store) map[string]model.UsageEvent {
	t.Helper()
	events, err := st.Events(context.Background(), store.EventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.UsageEvent{}
	for _, event := range events {
		out[event.TurnID] = event
	}
	return out
}

// Newer Codex applies the service tier in thread settings, not turn_context.
// The applied tier holds until the next settings record, across scans, and a
// copied parent's settings do not apply to the file's own thread.
func TestThreadSettingsServiceTierSetsTurnMode(t *testing.T) {
	for _, incremental := range []bool{false, true} {
		t.Run(fmt.Sprint(incremental), func(t *testing.T) {
			st, home, path, _ := settingsFixture(t)
			parts := []string{
				`{"type":"session_meta","payload":{"id":"` + settingsThread + `"}}` + "\n" +
					settingsLine(settingsThread, "gpt-6.2-astra", `"priority"`) + startedLine("one") +
					modelRecord("one", "one-a", "", 1_000_000) + newerTurnContext("one", "gpt-6.2-astra"),
				settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`) + startedLine("two") +
					newerTurnContext("two", "gpt-6.3-astra") + modelRecord("two", "two-a", "", 250_000),
				modelRecordTotal("two", "two-b", "", 250_000, 500_000),
				settingsLine(settingsThread, "gpt-6.3-astra", `"default"`) + startedLine("three") +
					newerTurnContext("three", "gpt-6.3-astra") + modelRecord("three", "three-a", "", 250_000) +
					settingsLine("parent-thread", "gpt-6.3-astra", `"priority"`) + startedLine("four") +
					newerTurnContext("four", "gpt-6.3-astra") + modelRecord("four", "four-a", "", 125_000),
			}
			for _, part := range parts {
				appendAccounting(t, path, part)
				if incremental {
					scanResponses(t, st, home)
				}
			}
			scanResponses(t, st, home)
			want := map[string]string{"one": model.ModeFast, "two": model.ModeFast, "three": model.ModeStandard, "four": model.ModeStandard}
			events := turnModes(t, st)
			for turn, mode := range want {
				if got := events[turn].ServiceMode; got.ServiceMode != mode || got.ModeSource != "jsonl_thread_settings" {
					t.Fatalf("turn %s mode=%+v want %s", turn, got, mode)
				}
			}
			builder, err := pricing.NewBuilderForBasis(nil, pricing.FastWeightedBasis, time.Local)
			if err != nil {
				t.Fatal(err)
			}
			all, err := st.Events(context.Background(), store.EventQuery{Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range all {
				if err := builder.Add(event); err != nil {
					t.Fatal(err)
				}
			}
			// 1.5M Fast input tokens at $8 per million, weighted 2x; 375K regular.
			got := builder.Report().Summary
			if got.FastModeUSD != "24.000000000" || got.FastSurchargeUSD != "12.000000000" || got.RegularModeUSD != "3.000000000" {
				t.Fatalf("estimate fast=%s surcharge=%s regular=%s", got.FastModeUSD, got.FastSurchargeUSD, got.RegularModeUSD)
			}
		})
	}
}

func requestModes(t *testing.T, st *store.Store) map[string]model.ServiceMode {
	t.Helper()
	events, err := st.Events(context.Background(), store.EventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.ServiceMode{}
	for _, event := range events {
		out[event.ID] = event.ServiceMode
	}
	return out
}

func requestMode(t *testing.T, st *store.Store, response string) model.ServiceMode {
	t.Helper()
	m, ok := requestModes(t, st)[responseEventID(settingsThread, response)]
	if !ok {
		t.Fatalf("request %s not counted", response)
	}
	return m
}

// A tier switched while a turn runs (/fast toggled mid-turn) applies from its
// record on: the requests before it keep the old tier, the ones after take the
// new one. An explicit turn_context tier still decides for its whole turn.
func TestThreadSettingsTierSwitchWithinTurnAndExplicitTurnContext(t *testing.T) {
	for _, incremental := range []bool{false, true} {
		t.Run(fmt.Sprint(incremental), func(t *testing.T) {
			st, home, path, _ := settingsFixture(t)
			parts := []string{
				`{"type":"session_meta","payload":{"id":"` + settingsThread + `"}}` + "\n" +
					settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`) + startedLine("mixed") +
					modelRecord("mixed", "mixed-a", "", 10),
				settingsLine(settingsThread, "gpt-6.3-astra", `"default"`) +
					modelRecordTotal("mixed", "mixed-b", "", 20, 30),
				settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`) +
					modelRecordTotal("mixed", "mixed-c", "", 5, 35) +
					startedLine("explicit") +
					`{"type":"turn_context","payload":{"turn_id":"explicit","model":"gpt-6.3-astra","service_tier":"default"}}` + "\n" +
					modelRecord("explicit", "explicit-a", "", 30) +
					settingsLine(settingsThread, "gpt-6.3-astra", `null`) + startedLine("cleared") + modelRecord("cleared", "cleared-a", "", 40),
			}
			for _, part := range parts {
				appendAccounting(t, path, part)
				if incremental {
					scanResponses(t, st, home)
				}
			}
			scanResponses(t, st, home)
			for response, want := range map[string]string{"mixed-a": model.ModeFast, "mixed-b": model.ModeStandard, "mixed-c": model.ModeFast} {
				if m := requestMode(t, st, response); m.ServiceMode != want || m.ModeSource != "jsonl_thread_settings" {
					t.Fatalf("%s mode=%+v want %s", response, m, want)
				}
			}
			if m := requestMode(t, st, "explicit-a"); m.ServiceMode != model.ModeStandard || m.ModeSource != "jsonl_turn_context" {
				t.Fatalf("explicit turn mode=%+v", m)
			}
			// A null tier says nothing; the turn has no tier of its own.
			if m := requestMode(t, st, "cleared-a"); m.ServiceMode != model.ModeUnknown {
				t.Fatalf("null tier turn mode=%+v", m)
			}
			s, err := st.Summary(context.Background(), model.Filter{})
			if err != nil || s.Modes.Fast.Total != 15 || s.Modes.Unknown.Total != 40 {
				t.Fatalf("mode totals %+v %v", s.Modes, err)
			}
		})
	}
}

// A ledger whose turn was left unknown by a tier switched within it, as
// earlier versions recorded it, gives each request its own tier once opened
// with this version, and a rebuild leaves no trace of the old turn mode.
func TestUpgradeSplitsTurnWithSwitchedTier(t *testing.T) {
	ctx := context.Background()
	st, home, path, dbPath := settingsFixture(t)
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+startedLine("mixed")+
		newerTurnContext("mixed", "gpt-6.3-astra")+modelRecord("mixed", "mixed-a", "", 10)+
		settingsLine(settingsThread, "gpt-6.3-astra", `"default"`)+modelRecordTotal("mixed", "mixed-b", "", 20, 30))
	scanResponses(t, st, home)
	st.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE turn_service_modes SET service_mode='unknown',service_tier='',mode_source='jsonl_thread_settings_conflict'`,
		`UPDATE usage_events SET service_mode='unknown',service_tier='',mode_source='jsonl_thread_settings_conflict'`,
		`UPDATE meta SET value='4' WHERE key='mode_backfill_version'`,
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
	check := func(label string) {
		t.Helper()
		if a, b := requestMode(t, st, "mixed-a"), requestMode(t, st, "mixed-b"); a.ServiceMode != model.ModeFast || b.ServiceMode != model.ModeStandard {
			t.Fatalf("%s: mixed-a=%+v mixed-b=%+v", label, a, b)
		}
	}
	scanResponses(t, st, home)
	check("upgraded")
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, true); err != nil {
		t.Fatal(err)
	}
	check("rebuilt")
}

// A turn that goes on in the session's next file keeps, for the next file's
// requests, the tier its earlier file applied last, while the earlier file's
// requests keep theirs, also when both files are read again after an upgrade.
func TestTurnSwitchedInEarlierFileKeepsEachRequestsTier(t *testing.T) {
	st, home, _, dbPath := settingsFixture(t)
	dir := filepath.Join(home, "sessions")
	meta := `{"type":"session_meta","payload":{"id":"` + settingsThread + `"}}` + "\n"
	appendAccounting(t, filepath.Join(dir, "rollout-2026-09-08T01-00-00-"+settingsThread+".jsonl"), meta+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+startedLine("spanning")+
		newerTurnContext("spanning", "gpt-6.3-astra")+modelRecord("spanning", "first-a", "", 10)+
		settingsLine(settingsThread, "gpt-6.3-astra", `"default"`)+modelRecordTotal("spanning", "first-b", "", 20, 30))
	appendAccounting(t, filepath.Join(dir, "rollout-2026-09-08T02-00-00-"+settingsThread+".jsonl"), meta+
		modelRecordTotal("spanning", "first-c", "", 5, 35))
	want := map[string]string{"first-a": model.ModeFast, "first-b": model.ModeStandard, "first-c": model.ModeStandard}
	check := func(label string) {
		t.Helper()
		for response, mode := range want {
			if m := requestMode(t, st, response); m.ServiceMode != mode {
				t.Fatalf("%s: %s mode=%+v want %s", label, response, m, mode)
			}
		}
	}
	scanResponses(t, st, home)
	check("live")
	st.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE meta SET value='4' WHERE key='mode_backfill_version'`)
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

// A ledger from a version that ignored thread settings already marked every
// file's modes as read. Opening it with this version reads them again, and
// the tier found there carries on into usage appended later.
func TestUpgradeBackfillsThreadSettingsModes(t *testing.T) {
	ctx := context.Background()
	st, home, path, dbPath := settingsFixture(t)
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+startedLine("one")+
		newerTurnContext("one", "gpt-6.3-astra")+modelRecord("one", "one-a", "", 100))
	scanResponses(t, st, home)
	st.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DELETE FROM turn_service_modes`,
		`UPDATE usage_events SET service_mode='unknown',service_tier='',mode_source='unavailable'`,
		`UPDATE file_cursors SET service_tier=''`,
		`DELETE FROM meta WHERE key='mode_backfill_version'`,
	} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	db.Close()
	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if st.ModeFileChecked(ctx, path) {
		t.Fatal("opening an older ledger kept its mode checkpoints")
	}
	scanResponses(t, st, home)
	if m := turnModes(t, st)["one"].ServiceMode; m.ServiceMode != model.ModeFast {
		t.Fatalf("upgraded history mode=%+v", m)
	}
	appendAccounting(t, path, startedLine("two")+modelRecord("two", "two-a", "", 50))
	scanResponses(t, st, home)
	if m := turnModes(t, st)["two"].ServiceMode; m.ServiceMode != model.ModeFast {
		t.Fatalf("mode after upgrade backfill=%+v", m)
	}
}

// A model switch applies to a compaction request written before the turn's
// own turn_context, whether or not the request names its model. A switch made
// while a turn runs takes effect at the next turn, not for the rest of it.
func TestModelSwitchBeforeCompactionRequest(t *testing.T) {
	for _, named := range []string{"", "gpt-6.3-astra"} {
		t.Run(named, func(t *testing.T) {
			st, home, path, _ := settingsFixture(t)
			appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
				settingsLine(settingsThread, "gpt-6.2-astra", `"default"`)+startedLine("one")+
				newerTurnContext("one", "gpt-6.2-astra")+modelRecord("one", "one-a", "", 100)+
				settingsLine(settingsThread, "gpt-6.3-astra", `"default"`)+startedLine("two")+
				modelRecord("two", "two-compact", named, 40)+
				`{"timestamp":"2026-09-08T01:00:00Z","type":"compacted","payload":{"message":"summary","replacement_history":`+rewriteHistory()+`}}`+"\n"+
				newerTurnContext("two", "gpt-6.3-astra")+
				startedLine("three")+newerTurnContext("three", "gpt-6.3-astra")+
				settingsLine(settingsThread, "gpt-6.2-astra", `"default"`)+modelRecord("three", "three-a", "", 30))
			scanResponses(t, st, home)
			events := turnModes(t, st)
			if events["one"].Model != "gpt-6.2-astra" || events["two"].Model != "gpt-6.3-astra" || events["three"].Model != "gpt-6.3-astra" {
				t.Fatalf("models one=%q two=%q three=%q", events["one"].Model, events["two"].Model, events["three"].Model)
			}
		})
	}
}

// A rollout cut short and then written past its old size keeps its first
// bytes, so size and prefix alone do not show the change. Reading on from the
// old offset would start inside a new line and silently drop the request
// written where the file was cut.
func TestTruncatedThenRegrownRolloutIsNotReadMidLine(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint(legacy), func(t *testing.T) {
			ctx := context.Background()
			st, home, path, dbPath := settingsFixture(t)
			head := `{"type":"session_meta","payload":{"id":"` + settingsThread + `"}}` + "\n" +
				newerTurnContext("one", "gpt-6.3-astra") + modelRecord("one", "one-a", "", 100) +
				// Past the prefix the scanner fingerprints, as in any real rollout.
				`{"type":"response_item","payload":{"type":"message","text":"` + strings.Repeat("x", 8192) + `"}}` + "\n"
			cut := modelRecordTotal("one", "one-b-with-a-much-longer-response-identity-than-the-request-after-it", "", 50, 150) +
				modelRecordTotal("one", "one-c-with-a-much-longer-response-identity-than-the-request-after-it", "", 50, 200)
			appendAccounting(t, path, head+cut)
			scanResponses(t, st, home)
			if legacy {
				db, err := sql.Open("sqlite", dbPath)
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec(`UPDATE file_cursors SET boundary_hash=''`)
				db.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, []byte(head), 0600); err != nil {
				t.Fatal(err)
			}
			var rebuild *RebuildRequiredError
			if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); !errors.As(err, &rebuild) || rebuild.Kind != "rollout_truncated" {
				t.Fatalf("cut file: %v", err)
			}
			regrown := modelRecord("two", "two-a", "", 70) +
				`{"timestamp":"2026-09-08T01:00:00Z","type":"compacted","payload":{"message":"summary","replacement_history":` + rewriteHistory() + `}}` + "\n"
			appendAccounting(t, path, regrown)
			if info, _ := os.Stat(path); info.Size() <= int64(len(head+cut)) {
				t.Fatalf("fixture did not grow past the old size")
			}
			_, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false)
			if !errors.As(err, &rebuild) || rebuild.Kind != "rollout_rewritten" {
				t.Fatalf("regrown file read on from the old offset: %v", err)
			}
			warnings, err := st.Warnings(ctx, 100)
			if err != nil {
				t.Fatal(err)
			}
			kept := false
			for _, warning := range warnings {
				kept = kept || warning.Kind == "rollout_truncated"
			}
			if !kept {
				t.Fatalf("truncation warning cleared: %+v", warnings)
			}
			if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, true); err != nil {
				t.Fatal(err)
			}
			accountingTotal(t, st, 170)
		})
	}
}

// A fork can apply its own thread settings before the parent history it
// replays; reading its own records starts after that history, on first read
// and when an upgraded ledger reads its modes again.
func TestForkUsesItsOwnSettingsBeforeReplay(t *testing.T) {
	st, home, path, dbPath := settingsFixture(t)
	record := func(thread, turn, id string, n int64) string {
		return fmt.Sprintf(`{"timestamp":"2026-09-08T01:00:00Z","type":"token_usage_record","payload":{"thread_id":%q,"turn_id":%q,"response_id":%q,"usage":%s,"turn_token_usage":%s}}`,
			thread, turn, id, usage(n, 0, 0, 0, 0, n), usage(n, 0, 0, 0, 0, n)) + "\n"
	}
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"child","forked_from_id":"parent"}}`+"\n"+
		settingsLine("child", "gpt-6.3-astra", `"priority"`)+settingsLine("parent", "gpt-6.2-astra", `"default"`)+
		newerTurnContext("parent-turn", "gpt-6.2-astra")+record("parent", "parent-turn", "parent-response", 100)+
		newerTurnContext("child-turn", "gpt-6.3-astra")+record("child", "child-turn", "child-response", 20))
	scanResponses(t, st, home)
	accountingTotal(t, st, 20)
	if m := turnModes(t, st)["child-turn"].ServiceMode; m.ServiceMode != model.ModeFast {
		t.Fatalf("fork mode=%+v", m)
	}
	st.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DELETE FROM turn_service_modes`, `UPDATE usage_events SET service_mode='unknown',service_tier='',mode_source='unavailable'`,
		`UPDATE file_cursors SET service_tier=''`, `DELETE FROM meta WHERE key='mode_backfill_version'`} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	db.Close()
	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanResponses(t, st, home)
	if m := turnModes(t, st)["child-turn"].ServiceMode; m.ServiceMode != model.ModeFast {
		t.Fatalf("fork mode after upgrade=%+v", m)
	}
	appendAccounting(t, path, newerTurnContext("child-next", "gpt-6.3-astra")+record("child", "child-next", "child-next-response", 5))
	scanResponses(t, st, home)
	if m := turnModes(t, st)["child-next"].ServiceMode; m.ServiceMode != model.ModeFast {
		t.Fatalf("fork mode carried after upgrade=%+v", m)
	}
}

// An older version moves a file's offset without the anchor that newer
// versions keep beside it, as after a rolled-back update. Back on a newer
// version the stale anchor is set aside, not taken for a rewritten file.
func TestOffsetMovedByOlderVersionIsNotRewrite(t *testing.T) {
	st, home, path, dbPath := settingsFixture(t)
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+startedLine("one")+
		newerTurnContext("one", "gpt-6.3-astra")+modelRecord("one", "one-a", "", 100)+
		`{"type":"response_item","payload":{"type":"message","text":"`+strings.Repeat("x", 4096)+`"}}`+"\n")
	scanResponses(t, st, home)
	appendAccounting(t, path, startedLine("two")+modelRecord("two", "two-a", "", 50))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// What an older version writes: offset and size only.
	_, err = db.Exec(`UPDATE file_cursors SET offset=?,size=?,modified_nanos=?`, info.Size(), info.Size(), info.ModTime().UnixNano())
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	appendAccounting(t, path, settingsLine(settingsThread, "gpt-6.3-astra", `"default"`)+startedLine("three")+modelRecord("three", "three-a", "", 25))
	scanResponses(t, st, home)
	events := turnModes(t, st)
	if events["three"].Usage.Total != 25 || events["three"].ServiceMode.ServiceMode != model.ModeStandard {
		t.Fatalf("after an older version: %+v", events["three"])
	}
}

// A turn that goes on in the session's next file keeps the tier the earlier
// file applied to it, also when the files are read again after an upgrade.
func TestTurnGoingOnInNextFileKeepsItsTier(t *testing.T) {
	ctx := context.Background()
	st, home, _, dbPath := settingsFixture(t)
	dir := filepath.Join(home, "sessions")
	meta := `{"type":"session_meta","payload":{"id":"` + settingsThread + `"}}` + "\n"
	appendAccounting(t, filepath.Join(dir, "rollout-2026-09-08T01-00-00-"+settingsThread+".jsonl"), meta+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+startedLine("spanning")+
		newerTurnContext("spanning", "gpt-6.3-astra")+modelRecord("spanning", "first-a", "", 10))
	appendAccounting(t, filepath.Join(dir, "rollout-2026-09-08T02-00-00-"+settingsThread+".jsonl"), meta+
		modelRecordTotal("spanning", "first-b", "", 20, 30))
	check := func(label string) {
		t.Helper()
		events, err := st.Events(ctx, store.EventQuery{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 2 {
			t.Fatalf("%s: events = %+v", label, events)
		}
		for _, event := range events {
			if event.ServiceMode.ServiceMode != model.ModeFast {
				t.Fatalf("%s: event %s mode = %+v, want fast", label, event.ID, event.ServiceMode)
			}
		}
	}
	scanResponses(t, st, home)
	check("live")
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
	scanResponses(t, st, home)
	check("read again")
}

// A turn that started with no tier applied and switched to Fast within keeps
// no tier for the requests before the switch, also when read again after an
// upgrade or rebuilt.
func TestTierAppliedWithinTurnLeavesEarlierRequests(t *testing.T) {
	ctx := context.Background()
	st, home, path, dbPath := settingsFixture(t)
	later := func(line string) string {
		return strings.ReplaceAll(line, "2026-09-08T01:00:00Z", "2026-09-08T01:05:00Z")
	}
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		startedLine("switched")+newerTurnContext("switched", "gpt-6.3-astra")+modelRecord("switched", "before", "", 10)+
		later(settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`))+later(modelRecordTotal("switched", "after", "", 20, 30)))
	check := func(label string) {
		t.Helper()
		if a, b := requestMode(t, st, "before"), requestMode(t, st, "after"); a.ServiceMode != model.ModeUnknown || b.ServiceMode != model.ModeFast {
			t.Fatalf("%s: before=%+v after=%+v", label, a, b)
		}
	}
	scanResponses(t, st, home)
	check("live")
	st.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE meta SET value='4' WHERE key='mode_backfill_version'`)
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
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, true); err != nil {
		t.Fatal(err)
	}
	check("rebuilt")
}

// A rollout Codex rewrote has one time on every record; the turn's start
// times its records, so a tier applied within the turn still leaves the
// requests before it.
func TestTierAppliedWithinRewrittenTurnLeavesEarlierRequests(t *testing.T) {
	ctx := context.Background()
	st, home, _, dbPath := settingsFixture(t)
	const flat = "2026-09-08T01:00:00Z"
	started, err := time.Parse(time.RFC3339, flat)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "sessions", "rollout-2026-09-08T01-00-00-"+settingsThread+".jsonl")
	appendAccounting(t, path, `{"timestamp":"`+flat+`","type":"session_meta","payload":{"id":"`+settingsThread+`"}}`+"\n"+
		`{"timestamp":"`+flat+`","type":"compacted","payload":{"message":"","window_number":2,"replacement_history":[]}}`+"\n"+
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":"switched","started_at":%d}}`, flat, started.Unix()+300)+"\n"+
		newerTurnContext("switched", "gpt-6.3-astra")+modelRecord("switched", "before", "", 10)+
		settingsLine(settingsThread, "gpt-6.3-astra", `"priority"`)+modelRecordTotal("switched", "after", "", 20, 30))
	check := func(label string) {
		t.Helper()
		if a, b := requestMode(t, st, "before"), requestMode(t, st, "after"); a.ServiceMode != model.ModeUnknown || b.ServiceMode != model.ModeFast {
			t.Fatalf("%s: before=%+v after=%+v", label, a, b)
		}
	}
	scanResponses(t, st, home)
	check("live")
	st.Close()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE meta SET value='6' WHERE key='mode_backfill_version'`)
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
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, true); err != nil {
		t.Fatal(err)
	}
	check("rebuilt")
}
