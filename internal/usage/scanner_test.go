package usage

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

func TestScannerCumulativeDedupeModelSwitchResetAndPartialAppend(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	sessionDir := filepath.Join(home, "sessions", "2026", "07", "30")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessionDir, "rollout-test.jsonl")
	lines := []string{
		`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"session-a","cwd":"/project/a","originator":"codex_cli_rs","cli_version":"0.145.0"}}`,
		`{"timestamp":"2026-07-30T01:00:01Z","type":"turn_context","payload":{"turn_id":"turn-1","cwd":"/project/a","model":"gpt-5.4"}}`,
		`{"timestamp":"2026-07-30T01:00:02Z","type":"event_msg","payload":{"type":"token_count","info":null}}`,
		tokenLine("2026-07-30T01:00:03Z", usage(80, 10, 5, 20, 2, 100), usage(80, 10, 5, 20, 2, 100)),
		tokenLine("2026-07-30T01:00:04Z", usage(80, 10, 5, 20, 2, 100), usage(80, 10, 5, 20, 2, 100)),
		tokenLine("2026-07-30T01:00:04.500Z", usage(80, 12, 5, 20, 2, 100), usage(0, 2, 0, 0, 0, 0)),
		`{"timestamp":"2026-07-30T01:00:05Z","type":"turn_context","payload":{"turn_id":"turn-2","cwd":"/project/a","model":"gpt-5.5"}}`,
		tokenLine("2026-07-30T01:00:06Z", usage(150, 30, 10, 50, 10, 200), usage(70, 20, 5, 30, 8, 100)),
		tokenLine("2026-07-30T01:00:07Z", usage(20, 2, 1, 5, 1, 25), usage(20, 2, 1, 5, 1, 25)),
		`{"timestamp":"2026-07-30T01:00:07Z","type":"event_msg","payload":{"type":"token_count",BROKEN}`,
		`{"timestamp":"2026-07-30T01:00:08Z","type":"event_msg","payload":{"type":"token_count","info":`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanner := &Scanner{Store: st, Now: func() time.Time { return time.Unix(2000000000, 0) }}
	first, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	if first.EventsInserted != 3 || first.Corrections != 1 || first.Duplicates != 1 {
		t.Fatalf("unexpected first scan: %+v", first)
	}
	summary, err := st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Usage != (model.TokenUsage{Input: 170, CachedInput: 32, CacheWriteInput: 11, Output: 55, ReasoningOutput: 11, Total: 225}) {
		t.Fatalf("unexpected usage: %+v", summary.Usage)
	}
	models, err := st.Breakdown(context.Background(), model.Filter{}, "model")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, item := range models {
		got[item.Key] = item.Usage.Total
	}
	if got["gpt-5.4"] != 100 || got["gpt-5.5"] != 125 {
		t.Fatalf("model attribution mismatch: %+v", got)
	}
	if models[0].Usage.CachedInput+models[1].Usage.CachedInput != 32 {
		t.Fatalf("classification totals drifted: %+v", models)
	}
	for _, item := range models {
		if item.Key == "gpt-5.4" && item.Usage.CachedInput != 12 {
			t.Fatalf("same-total correction was not attributed to the original model: %+v", models)
		}
	}
	warnings, _ := st.Warnings(context.Background(), 20)
	for _, warning := range warnings {
		if warning.Kind == "cumulative_reset" || warning.Kind == "cumulative_gap_fallback" {
			t.Fatalf("exact new-turn reset was incorrectly reported: %+v", warnings)
		}
	}
	events := listEvents(t, st)
	foundExactReset := false
	for _, event := range events {
		if event.Usage.Total == 25 && event.Confidence == model.ConfidenceExact {
			foundExactReset = true
		}
	}
	if !foundExactReset {
		t.Fatalf("exact new-turn increment was not retained: %+v", events)
	}

	completion := `{"total_token_usage":{"input_tokens":40,"cached_input_tokens":4,"cache_write_input_tokens":2,"output_tokens":10,"reasoning_output_tokens":2,"total_tokens":50},"last_token_usage":{"input_tokens":20,"cached_input_tokens":2,"cache_write_input_tokens":1,"output_tokens":5,"reasoning_output_tokens":1,"total_tokens":25}}` + "}}\n"
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(completion); err != nil {
		t.Fatal(err)
	}
	file.Close()
	second, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	if second.EventsInserted != 1 {
		warnings, _ := st.Warnings(context.Background(), 20)
		t.Fatalf("partial append was not replayed: %+v warnings=%+v", second, warnings)
	}
	summary, _ = st.Summary(context.Background(), model.Filter{})
	if summary.Usage.Total != 250 {
		t.Fatalf("want 250 after append, got %d", summary.Usage.Total)
	}
}

func TestScannerKeepsUnverifiableCumulativeFallbackActionable(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	sessionDir := filepath.Join(home, "sessions", "2026", "09", "05")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessionDir, "rollout-gap.jsonl")
	content := strings.Join([]string{
		`{"timestamp":"2026-09-05T01:00:00Z","type":"session_meta","payload":{"id":"session-gap","cwd":"/project","originator":"codex_cli_rs"}}`,
		`{"timestamp":"2026-09-05T01:00:01Z","type":"turn_context","payload":{"turn_id":"turn-1","cwd":"/project","model":"gpt-5.6-sol"}}`,
		tokenLine("2026-09-05T01:00:02Z", usage(80, 10, 0, 20, 2, 100), usage(80, 10, 0, 20, 2, 100)),
		tokenLine("2026-09-05T01:00:03Z", usage(32, 4, 0, 8, 1, 40), usage(20, 2, 0, 5, 1, 25)),
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanner := &Scanner{Store: st}
	result, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.EventsInserted != 2 || result.Warnings != 1 {
		t.Fatalf("unexpected fallback scan result: %+v", result)
	}
	summary, err := st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Usage.Total != 125 || !summary.CoverageIncomplete {
		t.Fatalf("unverifiable fallback was not retained visibly: %+v", summary)
	}
	warnings, err := st.Warnings(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || warnings[0].Kind != "cumulative_gap_fallback" {
		t.Fatalf("unexpected actionable warnings: %+v", warnings)
	}
}

func TestSuccessfulScanClearsResolvedFileChangeWarning(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	sessionDir := filepath.Join(home, "sessions", "2026", "09", "05")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessionDir, "rollout-recovered.jsonl")
	content := strings.Join([]string{
		`{"timestamp":"2026-09-05T02:00:00Z","type":"session_meta","payload":{"id":"session-recovered","cwd":"/project","originator":"codex_cli_rs"}}`,
		tokenLine("2026-09-05T02:00:01Z", usage(80, 10, 0, 20, 2, 100), usage(80, 10, 0, 20, 2, 100)),
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if err := st.AddWarning(context.Background(), "rollout_rewritten", path, "historical warning"); err != nil {
		t.Fatal(err)
	}
	if status, err := st.Status(context.Background()); err != nil || status.WarningCount != 1 {
		t.Fatalf("warning setup failed: status=%+v err=%v", status, err)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if warnings, err := st.Warnings(context.Background(), 10); err != nil || len(warnings) != 0 {
		t.Fatalf("resolved warning remained visible: warnings=%+v err=%v", warnings, err)
	}
}

func TestScannerSplitsOneSessionAcrossLocalDaysAtEachTokenEvent(t *testing.T) {
	t.Setenv("TOKEN_USAGE_TIMEZONE", "Asia/Shanghai")
	previousLocal := time.Local
	time.Local = time.FixedZone("UTC+8", 8*60*60)
	t.Cleanup(func() { time.Local = previousLocal })

	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions", "2026", "07", "15")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := strings.Join([]string{
		`{"timestamp":"2026-07-15T15:58:00Z","type":"session_meta","payload":{"id":"cross-midnight","cwd":"/project","originator":"codex_cli_rs"}}`,
		`{"timestamp":"2026-07-15T15:58:01Z","type":"turn_context","payload":{"turn_id":"turn","cwd":"/project","model":"gpt-5.4"}}`,
		tokenLine("2026-07-15T15:59:00Z", usage(1600000, 0, 0, 400000, 0, 2000000), usage(1600000, 0, 0, 400000, 0, 2000000)),
		tokenLine("2026-07-15T16:01:00Z", usage(2400000, 0, 0, 600000, 0, 3000000), usage(800000, 0, 0, 200000, 0, 1000000)),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "cross-midnight.jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	points, err := st.Timeseries(context.Background(), model.Filter{}, "day")
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 2 || points[0].Usage.Total != 2000000 || points[1].Usage.Total != 1000000 {
		t.Fatalf("cross-midnight increments were not split by event timestamp: %+v", points)
	}
	if points[0].Time.In(time.Local).Day() != 15 || points[1].Time.In(time.Local).Day() != 16 {
		t.Fatalf("unexpected local-day buckets: %+v", points)
	}
}

func TestScannerStateFallbackAndSchemaChange(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(home, "sessions", "one.jsonl")
	content := strings.Join([]string{
		`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"session-state","cwd":"/project/state","originator":"codex_desktop"}}`,
		tokenLine("2026-07-30T01:01:00Z", usage(80, 20, 0, 20, 5, 100), usage(80, 20, 0, 20, 5, 100)),
	}, "\n") + "\n"
	if err := os.WriteFile(rollout, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(home, "state_5.sqlite")
	db, err := sql.Open("sqlite", statePath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE threads (
		id TEXT PRIMARY KEY, rollout_path TEXT, cwd TEXT, title TEXT, model TEXT,
		source TEXT, thread_source TEXT, cli_version TEXT, tokens_used INTEGER,
		created_at INTEGER, updated_at INTEGER, archived INTEGER, future_column TEXT
	)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO threads VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"session-state", rollout, "/project/state", "狀態資料庫對話串", "gpt-5.4",
		"codex_desktop", "main", "0.145.0", 150, 100, 200, 0, "ignored")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	scanner := &Scanner{Store: st}
	result, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Files != 1 {
		t.Fatalf("canonical state path not used: %+v", result)
	}
	summary, _ := st.Summary(context.Background(), model.Filter{})
	if summary.Usage.Total != 100 || summary.GrandTotal != 100 {
		t.Fatalf("state tokens_used affected JSONL-only totals: %+v", summary)
	}
	sessions, err := st.Sessions(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Title != "狀態資料庫對話串" || sessions[0].ProjectPath != "/project/state" {
		t.Fatalf("metadata mismatch: %+v", sessions)
	}
}

func TestMultipleHomesDuplicateRolloutCountsOnce(t *testing.T) {
	root := t.TempDir()
	homes := []string{filepath.Join(root, "a"), filepath.Join(root, "b")}
	for _, home := range homes {
		dir := filepath.Join(home, "sessions")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		content := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"shared-session","cwd":"/p","originator":"codex_cli_rs"}}` + "\n" +
			tokenLine("2026-07-30T01:00:01Z", usage(40, 5, 0, 10, 1, 50), usage(40, 5, 0, 10, 1, 50)) + "\n"
		if err := os.WriteFile(filepath.Join(dir, "same.jsonl"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	result, err := (&Scanner{Store: st}).Scan(context.Background(), homes, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, _ := st.Summary(context.Background(), model.Filter{})
	if summary.Usage.Total != 50 || result.Duplicates == 0 {
		t.Fatalf("duplicate home was double counted: summary=%+v scan=%+v", summary, result)
	}
}

func TestResumedSessionUsesSessionWideCumulativeBaseline(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"resumed-session","cwd":"/p","originator":"codex_cli_rs"}}` + "\n"
	first := meta + tokenLine("2026-07-30T01:00:01Z",
		usage(80, 10, 0, 20, 2, 100), usage(80, 10, 0, 20, 2, 100)) + "\n"
	second := meta + tokenLine("2026-07-30T02:00:01Z",
		usage(120, 20, 0, 30, 4, 150), usage(40, 10, 0, 10, 2, 50)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "a.jsonl"), []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.jsonl"), []byte(second), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	scanner := &Scanner{Store: st}
	result, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, _ := st.Summary(context.Background(), model.Filter{})
	if summary.Usage.Total != 150 || result.EventsInserted != 2 {
		t.Fatalf("resumed session double counted old cumulative: summary=%+v scan=%+v", summary, result)
	}
}

func TestStateSchemaMismatchFallsBackToSessionDirectories(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"schema-fallback","cwd":"/p","originator":"codex_cli_rs"}}` + "\n" +
		tokenLine("2026-07-30T01:00:01Z", usage(8, 1, 0, 2, 0, 10), usage(8, 1, 0, 2, 0, 10)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "fallback.jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDB, err := sql.Open("sqlite", filepath.Join(home, "state_99.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stateDB.Exec(`CREATE TABLE unrelated(id TEXT)`); err != nil {
		t.Fatal(err)
	}
	stateDB.Close()
	discovery := DiscoverHome(context.Background(), home)
	if !discovery.Fallback || discovery.Warning == "" || len(discovery.Paths) != 1 {
		t.Fatalf("schema mismatch did not fall back: %+v", discovery)
	}
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	summary, _ := st.Summary(context.Background(), model.Filter{})
	if summary.Usage.Total != 10 {
		t.Fatalf("fallback scan missed data: %+v", summary)
	}
}

func TestStateStaleRolloutPathSupplementsSessionDirectory(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	actual := filepath.Join(dir, "actual.jsonl")
	if err := os.WriteFile(actual, []byte(
		`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"actual","cwd":"/p","originator":"codex_cli_rs"}}`+"\n"+
			tokenLine("2026-07-30T01:00:01Z", usage(8, 1, 0, 2, 0, 10), usage(8, 1, 0, 2, 0, 10))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDB, err := sql.Open("sqlite", filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stateDB.Exec(`CREATE TABLE threads (id TEXT, rollout_path TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := stateDB.Exec(`INSERT INTO threads VALUES('stale','missing.jsonl')`); err != nil {
		t.Fatal(err)
	}
	stateDB.Close()

	discovery := DiscoverHome(context.Background(), home)
	if len(discovery.Paths) != 1 || discovery.Paths[0] != actual || discovery.Warning == "" {
		t.Fatalf("stale canonical path was not supplemented: %+v", discovery)
	}
}

func TestStateIndexOmittedRowStillSupplementsSessionDirectory(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	indexed := filepath.Join(dir, "indexed.jsonl")
	omitted := filepath.Join(dir, "omitted.jsonl")
	for _, path := range []string{indexed, omitted} {
		if err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"`+filepath.Base(path)+`"}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE threads (id TEXT, rollout_path TEXT); INSERT INTO threads VALUES('indexed',?)`, indexed); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	discovery := DiscoverHome(context.Background(), home)
	if len(discovery.Paths) != 2 || discovery.Warning != "" {
		t.Fatalf("state omission was not supplemented: %+v", discovery)
	}
}

func TestForkReplayPrefixIsSkippedAndFileOwnerNeverChanges(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	parent := strings.Join([]string{
		`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"parent","cwd":"/parent","originator":"codex_cli_rs"}}`,
		`{"timestamp":"2026-07-30T01:00:01Z","type":"turn_context","payload":{"turn_id":"parent-turn","cwd":"/parent","model":"gpt-5.4","service_tier":"priority"}}`,
		tokenLine("2026-07-30T01:00:02Z", usage(120, 20, 0, 30, 3, 150), usage(120, 20, 0, 30, 3, 150)),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "z-parent.jsonl"), []byte(parent), 0o600); err != nil {
		t.Fatal(err)
	}
	for index, total := range []int64{180, 170, 160} {
		childID := fmt.Sprintf("child-%d", index)
		tierField := []string{`,"service_tier":"default"`, `,"service_tier":"priority"`, ""}[index]
		content := strings.Join([]string{
			fmt.Sprintf(`{"timestamp":"2026-07-30T02:00:00Z","type":"session_meta","payload":{"id":%q,"forked_from_id":"parent","cwd":"/child","source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent"}}}}}`, childID),
			`{"type":"turn_context","payload":{"turn_id":"parent-turn","model":"gpt-5.4","service_tier":"priority"}}`,
			tokenLine("2026-07-30T01:00:02Z", usage(120, 20, 0, 30, 3, 150), usage(120, 20, 0, 30, 3, 150)),
			`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"parent","cwd":"/parent","originator":"codex_cli_rs"}}`,
			fmt.Sprintf(`{"timestamp":"2026-07-30T02:00:01Z","type":"turn_context","payload":{"turn_id":%q,"cwd":"/child","model":"gpt-5.6-terra"%s}}`, "turn-"+childID, tierField),
			tokenLine("2026-07-30T02:00:02Z", usage(total-30, 25, 0, 30, 3, total), usage(total-150, 5, 0, 0, 0, total-150)),
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("a-fork-%d.jsonl", index)), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	result, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, _ := st.Summary(context.Background(), model.Filter{})
	if summary.GrandTotal != 210 || result.EventsInserted != 4 {
		t.Fatalf("fork replay was counted as new usage: summary=%+v scan=%+v", summary, result)
	}
	if summary.Modes.Fast.Total != 170 || summary.Modes.Regular.Total != 40 || summary.Modes.Unknown.Total != 10 {
		t.Fatalf("fork children inherited parent mode: %+v", summary.Modes)
	}
	sessions, err := st.Sessions(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	usageBySession := map[string]int64{}
	for _, session := range sessions {
		usageBySession[session.SessionID] = session.Usage.Total
		if strings.HasPrefix(session.SessionID, "child-") && (session.AgentType != "subagent" || session.ProjectPath != "/child") {
			t.Fatalf("fork continuation attribution changed to parent: %+v", session)
		}
	}
	if usageBySession["parent"] != 150 || usageBySession["child-0"] != 30 || usageBySession["child-1"] != 20 || usageBySession["child-2"] != 10 {
		t.Fatalf("unexpected per-session usage: %+v", usageBySession)
	}
}

// A fork can be scanned before its first line, the owner's session_meta, is
// complete. Whether it is a fork is unknown then, so nothing may be committed
// as a non-fork; a cursor an older version saved at that point is read again.
func TestForkSeenBeforeItsMetadataIsCompleteSkipsReplay(t *testing.T) {
	childMeta := `{"timestamp":"2026-07-30T02:00:00Z","type":"session_meta","payload":{"id":"child","forked_from_id":"parent","cwd":"/child"}}`
	content := strings.Join([]string{
		childMeta,
		`{"type":"turn_context","payload":{"turn_id":"parent-turn","model":"gpt-5.4"}}`,
		tokenLine("2026-07-30T01:00:02Z", usage(120, 20, 0, 30, 3, 150), usage(120, 20, 0, 30, 3, 150)),
		`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"parent","cwd":"/parent"}}`,
		`{"timestamp":"2026-07-30T02:00:01Z","type":"turn_context","payload":{"turn_id":"child-turn","cwd":"/child","model":"gpt-5.4"}}`,
		tokenLine("2026-07-30T02:00:02Z", usage(150, 25, 0, 30, 3, 180), usage(30, 5, 0, 0, 0, 30)),
	}, "\n") + "\n"
	for _, test := range []struct {
		name        string
		early       string
		olderCursor bool
	}{
		{"empty", "", false},
		{"partial metadata", childMeta[:40], false},
		{"cursor from an older version", childMeta[:40], true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			home := filepath.Join(root, ".codex")
			dir := filepath.Join(home, "sessions")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			parent := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"parent","cwd":"/parent"}}` + "\n" +
				tokenLine("2026-07-30T01:00:02Z", usage(120, 20, 0, 30, 3, 150), usage(120, 20, 0, 30, 3, 150)) + "\n"
			if err := os.WriteFile(filepath.Join(dir, "z-parent.jsonl"), []byte(parent), 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "a-fork.jsonl")
			if err := os.WriteFile(path, []byte(test.early), 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(filepath.Join(root, "usage.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if test.olderCursor {
				// What an older version saved: a non-fork cursor that read nothing.
				info, _ := os.Stat(path)
				prefix, _ := hashFilePrefix(path, info.Size())
				if err := st.PutCursor(ctx, store.FileCursor{Path: path, CodexHome: home, Size: info.Size(),
					ModifiedNanos: info.ModTime().UnixNano(), PrefixHash: prefix}); err != nil {
					t.Fatal(err)
				}
			}
			scanner := &Scanner{Store: st}
			if _, err := scanner.Scan(ctx, []string{home}, false); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := scanner.Scan(ctx, []string{home}, false); err != nil {
				t.Fatal(err)
			}
			summary, err := st.Summary(ctx, model.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			if summary.GrandTotal != 180 {
				t.Fatalf("copied parent history counted as child usage: total=%d want 180", summary.GrandTotal)
			}
		})
	}
}

func TestModernForkReplayBeforeChildTaskIsSkipped(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	parentID := "01900000-1000-7000-8000-000000000001"
	childID := "01900000-3000-7000-8000-000000000002"
	parent := strings.Join([]string{
		fmt.Sprintf(`{"timestamp":"2026-08-13T01:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":"/parent"}}`, parentID),
		tokenLine("2026-08-13T01:00:01Z", usage(240, 180, 0, 60, 10, 300), usage(240, 180, 0, 60, 10, 300)),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "z-parent.jsonl"), []byte(parent), 0o600); err != nil {
		t.Fatal(err)
	}
	childPath := filepath.Join(dir, "a-modern-child.jsonl")
	replayed := strings.Join([]string{
		fmt.Sprintf(`{"timestamp":"2026-08-13T02:00:00Z","type":"session_meta","payload":{"id":%q,"forked_from_id":%q,"cwd":"/child","source":{"subagent":{"thread_spawn":{"parent_thread_id":%q}}}}}`, childID, parentID, parentID),
		fmt.Sprintf(`{"timestamp":"2026-08-13T02:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":"/parent"}}`, parentID),
		`{"timestamp":"2026-08-13T02:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"01900000-1100-7000-8000-000000000003"}}`,
		tokenLine("2026-08-13T02:00:00Z", usage(120, 90, 0, 30, 5, 150), usage(120, 90, 0, 30, 5, 150)),
		`{"timestamp":"2026-08-13T02:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"01900000-2000-7000-8000-000000000004"}}`,
		tokenLine("2026-08-13T02:00:00Z", usage(240, 180, 0, 60, 10, 300), usage(120, 90, 0, 30, 5, 150)),
	}, "\n") + "\n"
	if err := os.WriteFile(childPath, []byte(replayed), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanner := &Scanner{Store: st}
	first, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.GrandTotal != 300 || first.EventsInserted != 1 {
		t.Fatalf("modern replay was exposed before the child task boundary: scan=%+v summary=%+v", first, summary)
	}
	cursor, ok, err := st.GetCursor(context.Background(), childPath)
	if err != nil || !ok || cursor.Offset != 0 || cursor.ReplayOffset != 0 {
		t.Fatalf("modern replay cursor should remain pending: ok=%v cursor=%+v err=%v", ok, cursor, err)
	}

	pending, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, err = st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if pending.EventsInserted != 0 || summary.GrandTotal != 300 {
		t.Fatalf("unchanged pending modern fork exposed replay history: scan=%+v summary=%+v", pending, summary)
	}
	cursor, ok, err = st.GetCursor(context.Background(), childPath)
	if err != nil || !ok || cursor.Offset != 0 || cursor.ReplayOffset != 0 {
		t.Fatalf("unchanged pending modern fork advanced unexpectedly: ok=%v cursor=%+v err=%v", ok, cursor, err)
	}

	file, err := os.OpenFile(childPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	continuation := strings.Join([]string{
		`{"timestamp":"2026-08-13T02:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"01900000-3100-7000-8000-000000000005"}}`,
		`{"timestamp":"2026-08-13T02:00:02Z","type":"turn_context","payload":{"turn_id":"01900000-3100-7000-8000-000000000005","cwd":"/child","model":"gpt-5.6-sol"}}`,
		tokenLine("2026-08-13T02:00:03Z", usage(264, 198, 0, 66, 11, 330), usage(24, 18, 0, 6, 1, 30)),
		tokenLine("2026-08-13T02:00:04Z", usage(280, 210, 0, 70, 12, 350), usage(16, 12, 0, 4, 1, 20)),
	}, "\n") + "\n"
	_, writeErr := file.WriteString(continuation)
	closeErr := file.Close()
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	second, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, err = st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.GrandTotal != 350 || second.EventsInserted != 2 {
		t.Fatalf("modern child continuation was not isolated from replay: scan=%+v summary=%+v", second, summary)
	}
	sessions, err := st.Sessions(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range sessions {
		if session.SessionID == childID && (session.Usage.Total != 50 || session.AgentType != "subagent") {
			t.Fatalf("modern child attribution mismatch: %+v", session)
		}
	}
}

func TestSingleMetadataForkFixturesUseImplicitFirstSnapshotBaseline(t *testing.T) {
	tests := []struct {
		name        string
		fixture     string
		sessionID   string
		want        model.TokenUsage
		appendTotal string
		appendLast  string
		wantAfter   model.TokenUsage
	}{
		{
			name:        "zero inherited baseline counts the complete child cumulative",
			fixture:     "single-meta-fork-zero-baseline.jsonl",
			sessionID:   "fork-child-zero-baseline",
			want:        model.TokenUsage{Input: 370, CachedInput: 300, Output: 55, ReasoningOutput: 10, Total: 425},
			appendTotal: usage(410, 330, 0, 65, 12, 475),
			appendLast:  usage(40, 30, 0, 10, 2, 50),
			wantAfter:   model.TokenUsage{Input: 410, CachedInput: 330, Output: 65, ReasoningOutput: 12, Total: 475},
		},
		{
			name:        "inherited baseline is removed while first last usage remains",
			fixture:     "single-meta-fork-inherited-baseline.jsonl",
			sessionID:   "fork-child-inherited-baseline",
			want:        model.TokenUsage{Input: 264, CachedInput: 230, Output: 32, ReasoningOutput: 7, Total: 296},
			appendTotal: usage(630, 550, 0, 78, 16, 708),
			appendLast:  usage(40, 30, 0, 10, 2, 50),
			wantAfter:   model.TokenUsage{Input: 304, CachedInput: 260, Output: 42, ReasoningOutput: 9, Total: 346},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, ".codex")
			dir := filepath.Join(home, "sessions")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			fixture, err := os.ReadFile(filepath.Join("testdata", test.fixture))
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, test.fixture)
			if err := os.WriteFile(path, fixture, 0o600); err != nil {
				t.Fatal(err)
			}

			st, err := store.Open(filepath.Join(root, "usage.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			scanner := &Scanner{Store: st}
			result, err := scanner.Scan(context.Background(), []string{home}, false)
			if err != nil {
				t.Fatal(err)
			}
			summary, err := st.Summary(context.Background(), model.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			if result.EventsInserted != 2 || result.Warnings != 0 || summary.Usage != test.want {
				t.Fatalf("implicit fork baseline mismatch: scan=%+v want=%+v got=%+v", result, test.want, summary.Usage)
			}
			cursor, ok, err := st.GetCursor(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			if !ok || cursor.SessionID != test.sessionID || cursor.ReplayOffset != implicitForkReplayOffset {
				t.Fatalf("implicit fork cursor mismatch: ok=%v cursor=%+v", ok, cursor)
			}

			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := file.WriteString(tokenLine("2026-08-01T00:00:00Z", test.appendTotal, test.appendLast) + "\n")
			closeErr := file.Close()
			if writeErr != nil {
				t.Fatal(writeErr)
			}
			if closeErr != nil {
				t.Fatal(closeErr)
			}
			incremental, err := scanner.Scan(context.Background(), []string{home}, false)
			if err != nil {
				t.Fatal(err)
			}
			summary, err = st.Summary(context.Background(), model.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			if incremental.EventsInserted != 1 || incremental.Warnings != 0 || summary.Usage != test.wantAfter {
				t.Fatalf("implicit fork incremental scan drifted: scan=%+v want=%+v got=%+v", incremental, test.wantAfter, summary.Usage)
			}
		})
	}
}

// What a fork opens with is written at once. A scan in the middle of that waits
// for what follows, which tells where the fork's own records begin.
func TestForkReadWhileItOpensWaits(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	parent := []string{`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"parent","cwd":"/parent"}}`,
		tokenLine("2026-07-30T01:00:01Z", usage(120, 20, 0, 30, 3, 150), usage(120, 20, 0, 30, 3, 150))}
	writeRollout(t, dir, rolloutFile{"parent.jsonl", parent}, len(parent))
	for name, at := range map[string]string{"with the times of the copy": "2026-07-30T02:00:00.100Z", "with those of the parent": "2026-07-30T01:00:01Z"} {
		t.Run(name, func(t *testing.T) {
			child := []string{
				`{"timestamp":"2026-07-30T02:00:00Z","type":"session_meta","payload":{"id":"019fb0bf-fd00-7000-8000-000000000001","forked_from_id":"parent","cwd":"/child"}}`,
				tokenLine(at, usage(120, 20, 0, 30, 3, 150), usage(120, 20, 0, 30, 3, 150)),
				taskStarted("2026-07-30T02:00:00.200Z", "019fb0bf-fdc8-7000-8000-000000000002"),
				tokenLine("2026-07-30T02:00:07Z", usage(145, 25, 0, 35, 4, 180), usage(25, 5, 0, 5, 1, 30)),
			}
			st, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			scanner := &Scanner{Store: st}
			for _, written := range []int{1, 2, 4} {
				writeRollout(t, dir, rolloutFile{"child.jsonl", child}, written)
				if result, err := scanner.Scan(context.Background(), []string{home}, false); err != nil || result.Warnings != 0 {
					t.Fatalf("%d lines: %+v, %v", written, result, err)
				}
				want := int64(150)
				if written == 4 {
					want = 180
				}
				if summary, err := st.Summary(context.Background(), model.Filter{}); err != nil || summary.GrandTotal != want {
					t.Errorf("%d lines count %d, want %d: %v", written, summary.GrandTotal, want, err)
				}
			}
		})
	}
}

func TestImplicitForkWaitsForApprovalIfExplicitParentBoundaryArrivesLater(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	parent := strings.Join([]string{
		`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"staged-parent","cwd":"/parent"}}`,
		tokenLine("2026-07-30T01:00:01Z", usage(120, 20, 0, 30, 3, 150), usage(120, 20, 0, 30, 3, 150)),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "z-parent.jsonl"), []byte(parent), 0o600); err != nil {
		t.Fatal(err)
	}
	childPath := filepath.Join(dir, "a-staged-child.jsonl")
	staged := strings.Join([]string{
		`{"timestamp":"2026-07-30T02:00:00Z","type":"session_meta","payload":{"id":"staged-child","forked_from_id":"staged-parent","cwd":"/child"}}`,
		tokenLine("2026-07-30T02:00:05Z", usage(120, 20, 0, 30, 3, 150), usage(120, 20, 0, 30, 3, 150)),
	}, "\n") + "\n"
	if err := os.WriteFile(childPath, []byte(staged), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	provisional, _ := st.Summary(context.Background(), model.Filter{})
	if provisional.GrandTotal != 150 { // The fork's request is its parent's, which is read after it.
		t.Fatalf("staged prefix was not represented by the provisional implicit interpretation: %+v", provisional)
	}

	file, err := os.OpenFile(childPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	continuation := strings.Join([]string{
		`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"staged-parent","cwd":"/parent"}}`,
		`{"timestamp":"2026-07-30T02:00:06Z","type":"turn_context","payload":{"turn_id":"child-turn","cwd":"/child","model":"gpt-test"}}`,
		tokenLine("2026-07-30T02:00:07Z", usage(145, 25, 0, 35, 4, 180), usage(25, 5, 0, 5, 1, 30)),
	}, "\n") + "\n"
	_, writeErr := file.WriteString(continuation)
	closeErr := file.Close()
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	result, err := scanner.Scan(context.Background(), []string{home}, false)
	var rebuildErr *RebuildRequiredError
	if !errors.As(err, &rebuildErr) || rebuildErr.Kind != "fork_replay_detected" {
		t.Fatalf("late explicit boundary did not request approval: result=%+v err=%v", result, err)
	}
	preserved, err := st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if preserved.GrandTotal != 150 || result.Warnings == 0 {
		t.Fatalf("history changed before rebuild approval: scan=%+v summary=%+v", result, preserved)
	}
	warnings, err := st.Warnings(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) == 0 || warnings[0].Kind != "fork_replay_detected" {
		t.Fatalf("pending rebuild was not visible: %+v", warnings)
	}
	approved, err := scanner.Scan(context.Background(), []string{home}, true)
	if err != nil {
		t.Fatal(err)
	}
	corrected, err := st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if corrected.GrandTotal != 180 || approved.EventsInserted == 0 {
		t.Fatalf("approved rebuild did not correct history: scan=%+v summary=%+v", approved, corrected)
	}
}

func TestSameTotalClassificationCorrectionPersists(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "correction.jsonl")
	content := strings.Join([]string{
		`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"corrected","cwd":"/p","originator":"codex_cli_rs"}}`,
		tokenLine("2026-07-30T01:00:01Z", usage(80, 10, 0, 20, 2, 100), usage(80, 10, 0, 20, 2, 100)),
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(tokenLine("2026-07-30T01:00:02Z", usage(80, 12, 0, 20, 3, 100), usage(0, 2, 0, 0, 1, 0)) + "\n"); err != nil {
		file.Close()
		t.Fatal(err)
	}
	file.Close()
	result, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, _ := st.Summary(context.Background(), model.Filter{})
	if result.Corrections != 1 || summary.Usage.CachedInput != 12 || summary.Usage.ReasoningOutput != 3 || summary.GrandTotal != 100 {
		t.Fatalf("classification correction was lost: summary=%+v scan=%+v", summary, result)
	}
}

func TestSameTotalClassificationCorrectionCanReachEarlierEvents(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "correction-across-events.jsonl")
	content := strings.Join([]string{
		`{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"corrected-across-events","cwd":"/p","originator":"codex_cli_rs"}}`,
		tokenLine("2026-07-30T01:00:01Z", usage(80, 10, 0, 20, 2, 100), usage(80, 10, 0, 20, 2, 100)),
		tokenLine("2026-07-30T01:00:02Z", usage(160, 10, 0, 40, 2, 200), usage(80, 0, 0, 20, 0, 100)),
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	correction := tokenLine("2026-07-30T01:00:03Z",
		usage(150, 0, 0, 50, 2, 200), usage(0, 0, 0, 0, 0, 0)) + "\n"
	if _, err := file.WriteString(correction); err != nil {
		file.Close()
		t.Fatal(err)
	}
	file.Close()
	result, err := scanner.Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	want := model.TokenUsage{Input: 150, Output: 50, ReasoningOutput: 2, Total: 200}
	if result.Corrections != 1 || summary.Usage != want {
		t.Fatalf("cross-event classification correction was lost: want=%+v summary=%+v scan=%+v", want, summary, result)
	}
}

// A file that takes over the session's counter from another file also takes
// over its segment; a later same-total correction must apply there and not to
// the file's own last event, which lies in the earlier segment.
func TestCorrectionAfterInheritingAnotherFilesSegment(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"shared","cwd":"/p","originator":"codex_cli_rs"}}` + "\n"
	first := filepath.Join(dir, "a-first.jsonl")
	if err := os.WriteFile(first, []byte(meta+
		tokenLine("2026-07-30T01:00:01Z", usage(800, 0, 0, 200, 0, 1000), usage(800, 0, 0, 200, 0, 1000))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The counter falls back, opening a new segment, and goes on from there.
	if err := os.WriteFile(filepath.Join(dir, "b-second.jsonl"), []byte(meta+
		tokenLine("2026-07-30T02:00:01Z", usage(720, 0, 0, 180, 0, 900), usage(80, 0, 0, 20, 0, 100))+"\n"+
		tokenLine("2026-07-30T02:00:02Z", usage(960, 0, 0, 240, 0, 1200), usage(240, 0, 0, 60, 0, 300))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	appendAccounting(t, first, tokenLine("2026-07-30T03:00:01Z", usage(960, 100, 0, 240, 0, 1200), usage(0, 0, 0, 0, 0, 0))+"\n")
	result, err := scanner.Scan(ctx, []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := st.Summary(ctx, model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Corrections != 1 || summary.Usage.CachedInput != 100 || summary.GrandTotal != 1400 {
		t.Fatalf("correction in the inherited segment was lost: summary=%+v scan=%+v", summary, result)
	}
}

func TestRewriteAndTruncationWaitForApprovalBeforeReplacingHistory(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rewrite.jsonl")
	makeContent := func(input, output, total int64) string {
		return `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"rewrite","cwd":"/p","originator":"codex_cli_rs"}}` + "\n" +
			tokenLine("2026-07-30T01:00:01Z", usage(input, 0, 0, output, 0, total), usage(input, 0, 0, output, 0, total)) + "\n"
	}
	if err := os.WriteFile(path, []byte(makeContent(700, 200, 900)), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if err := os.WriteFile(path, []byte(makeContent(600, 200, 800)), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := info.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err == nil {
		t.Fatal("same-size rewrite did not request rebuild approval")
	}
	summary, _ := st.Summary(context.Background(), model.Filter{})
	if summary.GrandTotal != 900 {
		t.Fatalf("same-size rewrite changed history before approval: %+v", summary)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, true); err != nil {
		t.Fatal(err)
	}
	summary, _ = st.Summary(context.Background(), model.Filter{})
	if summary.GrandTotal != 800 {
		t.Fatalf("approved same-size rewrite left stale usage: %+v", summary)
	}
	if err := os.WriteFile(path, []byte(makeContent(40, 10, 50)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err == nil {
		t.Fatal("truncation did not request rebuild approval")
	}
	summary, _ = st.Summary(context.Background(), model.Filter{})
	if summary.GrandTotal != 800 {
		t.Fatalf("truncation changed history before approval: %+v", summary)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, true); err != nil {
		t.Fatal(err)
	}
	summary, _ = st.Summary(context.Background(), model.Filter{})
	if summary.GrandTotal != 50 {
		t.Fatalf("approved truncation left stale usage: %+v", summary)
	}
}

// Backup, sync and security tools can rewrite only a file's timestamp. That
// must not stop scanning or ask for a rebuild that could drop history.
func TestTimestampOnlyChangeKeepsScanning(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	touched := filepath.Join(dir, "a-touched.jsonl")
	content := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"touched","cwd":"/p","originator":"codex_cli_rs"}}` + "\n" +
		tokenLine("2026-07-30T01:00:01Z", usage(700, 0, 0, 200, 0, 900), usage(700, 0, 0, 200, 0, 900)) + "\n" +
		tokenLine("2026-07-30T01:00:02Z", usage(1000, 0, 0, 300, 0, 1300), usage(300, 0, 0, 100, 0, 400)) + "\n"
	if err := os.WriteFile(touched, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(touched)
	changed := info.ModTime().Add(10 * time.Millisecond)
	if err := os.Chtimes(touched, changed, changed); err != nil {
		t.Fatal(err)
	}
	later := filepath.Join(dir, "b-later.jsonl")
	if err := os.WriteFile(later, []byte(`{"timestamp":"2026-07-30T02:00:00Z","type":"session_meta","payload":{"id":"later","cwd":"/p","originator":"codex_cli_rs"}}`+"\n"+
		tokenLine("2026-07-30T02:00:01Z", usage(40, 0, 0, 10, 0, 50), usage(40, 0, 0, 10, 0, 50))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatalf("timestamp-only change requested a rebuild: %v", err)
	}
	summary, _ := st.Summary(context.Background(), model.Filter{})
	if summary.GrandTotal != 1350 {
		t.Fatalf("usage after a timestamp-only change = %d, want 1350", summary.GrandTotal)
	}
	cursor, _, _ := st.GetCursor(context.Background(), touched)
	if cursor.ModifiedNanos != changed.UnixNano() {
		t.Fatal("cursor did not adopt the new timestamp")
	}
}

// A token_count whose total is all zeros is skipped when scanning, so it is not
// the file's last counter either.
func TestTimestampOnlyChangeAfterZeroSnapshotKeepsScanning(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	touched := filepath.Join(dir, "a-touched.jsonl")
	content := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"touched","cwd":"/p","originator":"codex_cli_rs"}}` + "\n" +
		tokenLine("2026-07-30T01:00:01Z", usage(700, 0, 0, 200, 0, 900), usage(700, 0, 0, 200, 0, 900)) + "\n" +
		tokenLine("2026-07-30T01:00:02Z", usage(0, 0, 0, 0, 0, 0), usage(0, 0, 0, 0, 0, 0)) + "\n"
	if err := os.WriteFile(touched, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(touched)
	changed := info.ModTime().Add(10 * time.Millisecond)
	if err := os.Chtimes(touched, changed, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatalf("timestamp-only change requested a rebuild: %v", err)
	}
	if summary, _ := st.Summary(context.Background(), model.Filter{}); summary.GrandTotal != 900 {
		t.Fatalf("usage after a timestamp-only change = %d, want 900", summary.GrandTotal)
	}
}

// A file that goes on with a session can hold no counter of its own, or one
// below what the session already reached; its cursor then carries the
// session's counter as an inherited baseline. A new time alone on it must not
// stop scanning either.
func TestTimestampOnlyChangeOnInheritedBaselineKeepsScanning(t *testing.T) {
	meta := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"continued","cwd":"/p","originator":"codex_cli_rs"}}` + "\n"
	for _, test := range []struct{ name, body string }{
		{"no counter", ""},
		{"replayed counter", tokenLine("2026-07-30T02:00:01Z", usage(80, 0, 0, 20, 0, 100), usage(0, 0, 0, 0, 0, 0)) + "\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			home := filepath.Join(root, ".codex")
			dir := filepath.Join(home, "sessions")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			first := meta +
				tokenLine("2026-07-30T01:00:01Z", usage(80, 0, 0, 20, 0, 100), usage(80, 0, 0, 20, 0, 100)) + "\n" +
				tokenLine("2026-07-30T01:00:02Z", usage(200, 0, 0, 50, 0, 250), usage(120, 0, 0, 30, 0, 150)) + "\n"
			if err := os.WriteFile(filepath.Join(dir, "a-first.jsonl"), []byte(first), 0o600); err != nil {
				t.Fatal(err)
			}
			touched := filepath.Join(dir, "b-continued.jsonl")
			if err := os.WriteFile(touched, []byte(meta+test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			st := openLedger(t, filepath.Join(root, "usage.sqlite"))
			scanner := &Scanner{Store: st}
			if _, err := scanner.Scan(ctx, []string{home}, false); err != nil {
				t.Fatal(err)
			}
			// Versions before the hash of a file's start saved none.
			execLedger(t, st, `UPDATE file_cursors SET prefix_hash=''`)
			if cursor, _, _ := st.GetCursor(ctx, touched); !cursor.InheritedBaseline {
				t.Fatalf("expected an inherited baseline: %+v", cursor)
			}
			info, _ := os.Stat(touched)
			changed := info.ModTime().Add(10 * time.Millisecond)
			if err := os.Chtimes(touched, changed, changed); err != nil {
				t.Fatal(err)
			}
			later := filepath.Join(dir, "c-later.jsonl")
			if err := os.WriteFile(later, []byte(`{"timestamp":"2026-07-30T03:00:00Z","type":"session_meta","payload":{"id":"later","cwd":"/p","originator":"codex_cli_rs"}}`+"\n"+
				tokenLine("2026-07-30T03:00:01Z", usage(40, 0, 0, 10, 0, 50), usage(40, 0, 0, 10, 0, 50))+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := scanner.Scan(ctx, []string{home}, false); err != nil {
				t.Fatalf("timestamp-only change requested a rebuild: %v", err)
			}
			summary, _ := st.Summary(ctx, model.Filter{})
			if summary.GrandTotal != 300 {
				t.Fatalf("usage after a timestamp-only change = %d, want 300", summary.GrandTotal)
			}
			if cursor, _, _ := st.GetCursor(ctx, touched); cursor.ModifiedNanos != changed.UnixNano() {
				t.Fatal("cursor did not adopt the new timestamp")
			}
		})
	}
}

func TestExtendedWindowsPathPrefixNormalizesToOrdinaryPath(t *testing.T) {
	ordinary := `C:\Users\demo\.codex\sessions\one.jsonl`
	extended := `\\?\C:\Users\demo\.codex\sessions\one.jsonl`
	if fspath.Key(ordinary) != fspath.Key(extended) {
		t.Fatalf("extended path was not normalized: %q != %q", fspath.Key(ordinary), fspath.Key(extended))
	}
}

func TestSelectiveReaderSkipsHugeIrrelevantRecord(t *testing.T) {
	huge := `{"type":"response_item","payload":{"content":"` + strings.Repeat("x", 12<<20) + `"}}` + "\n"
	reader := bufio.NewReaderSize(strings.NewReader(huge), 64<<10)
	record, consumed, complete, tooLarge, err := readSelectiveRecord(reader, 1<<20)
	if err != nil || !complete || tooLarge || len(record) != 0 || consumed != int64(len(huge)) {
		t.Fatalf("unexpected selective read: len=%d consumed=%d complete=%v tooLarge=%v err=%v",
			len(record), consumed, complete, tooLarge, err)
	}
}

func TestSelectiveReaderCapsHugeRelevantRecord(t *testing.T) {
	huge := `{"type":"event_msg","payload":{"type":"token_count","info":{"padding":"` +
		strings.Repeat("x", 2<<20) + `"}}}` + "\n"
	reader := bufio.NewReaderSize(strings.NewReader(huge), 64<<10)
	record, consumed, complete, tooLarge, err := readSelectiveRecord(reader, 1<<20)
	if err != nil || !complete || !tooLarge || len(record) != 0 || consumed != int64(len(huge)) {
		t.Fatalf("unexpected capped read: len=%d consumed=%d complete=%v tooLarge=%v err=%v",
			len(record), consumed, complete, tooLarge, err)
	}
}

func TestSessionSourceClassifiesBackgroundAgentsWithoutPersistingSourceJSON(t *testing.T) {
	for raw, want := range map[string]string{
		`{"subagent":{"other":"guardian"}}`: "guardian",
		`{"subagent":{"thread_spawn":{"parent_thread_id":"secret-parent","agent_role":"worker"}}}`: "subagent",
		`{"subagent":{"other":"memory"}}`: "memory",
	} {
		got := rawText(json.RawMessage(raw))
		if got != want {
			t.Fatalf("rawText(%s)=%q want %q", raw, got, want)
		}
		if strings.Contains(got, "secret-parent") {
			t.Fatal("source descriptor leaked an internal parent id")
		}
	}
}

func TestScannerNeverPersistsConversationOrCredentials(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	conversationSecret := "PROMPT-SECRET-DO-NOT-PERSIST-8d305f"
	authSecret := "AUTH-SECRET-DO-NOT-PERSIST-c71b2e"
	content := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"privacy-session","cwd":"/safe/project","originator":"codex_cli_rs"}}` + "\n" +
		`{"timestamp":"2026-07-30T01:00:01Z","type":"response_item","payload":{"content":"` + conversationSecret + `"}}` + "\n" +
		tokenLine("2026-07-30T01:00:02Z", usage(8, 1, 0, 2, 0, 10), usage(8, 1, 0, 2, 0, 10)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "privacy.jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"token":"`+authSecret+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "usage.sqlite")
	st, _ := store.Open(dbPath)
	if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(dbPath + "*")
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), conversationSecret) || strings.Contains(string(data), authSecret) {
			t.Fatalf("sensitive content leaked into %s", path)
		}
	}
}

func usage(input, cached, cacheWrite, output, reasoning, total int64) string {
	return fmt.Sprintf(`{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"total_tokens":%d}`,
		input, cached, cacheWrite, output, reasoning, total)
}

func tokenLine(timestamp, total, last string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s}}}`,
		timestamp, total, last)
}

// Switching Codex between model providers rewrites the provider name in every
// rollout's first line, in place. The counters are unchanged, so scanning
// continues, including usage appended after the rewrite.
func TestProviderRewriteInHeaderKeepsScanning(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	header := func(provider string) string {
		return `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"provider","cwd":"/p","originator":"codex_cli_rs","model_provider":"` + provider + `"}}` + "\n"
	}
	body := tokenLine("2026-07-30T01:00:01Z", usage(700, 0, 0, 200, 0, 900), usage(700, 0, 0, 200, 0, 900)) + "\n"
	more := tokenLine("2026-07-30T01:00:02Z", usage(1000, 0, 0, 300, 0, 1300), usage(300, 0, 0, 100, 0, 400)) + "\n"
	path := filepath.Join(dir, "provider.jsonl")
	if err := os.WriteFile(path, []byte(header("openai")+body), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	// Same size, new time.
	if err := os.WriteFile(path, []byte(header("magpie")+body), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := info.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatalf("provider rewrite requested a rebuild: %v", err)
	}
	// Rewritten back and grown in the same interval.
	if err := os.WriteFile(path, []byte(header("openai")+body+more), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatalf("provider rewrite with new usage requested a rebuild: %v", err)
	}
	summary, _ := st.Summary(context.Background(), model.Filter{})
	if summary.GrandTotal != 1300 {
		t.Fatalf("usage after provider rewrites = %d, want 1300", summary.GrandTotal)
	}
	// A rewrite that moves the scanned boundary goes on after the last count.
	if err := os.WriteFile(path, []byte(header("other-provider")+body+more), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatalf("shifted provider rewrite requested a rebuild: %v", err)
	}
	if summary, _ = st.Summary(context.Background(), model.Filter{}); summary.GrandTotal != 1300 {
		t.Fatalf("usage after a shifted rewrite = %d, want 1300", summary.GrandTotal)
	}
}

// A fork whose replay boundary has not appeared yet has counted nothing, so a
// later change to only its modification time is not a rewrite. An earlier
// version reported one on every scan; the next scan clears that warning.
func TestPendingForkTimestampTouchIsNotRewrite(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	sessionDir := filepath.Join(home, "sessions", "2026", "09", "06")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessionDir, "rollout-pending-fork.jsonl")
	content := strings.Join([]string{
		`{"timestamp":"2026-09-06T02:00:00Z","type":"session_meta","payload":{"id":"01900000-9000-7000-8000-000000000002","forked_from_id":"01900000-9000-7000-8000-000000000001","cwd":"/project","originator":"codex_cli_rs"}}`,
		`{"timestamp":"2026-09-06T02:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[]}}`,
		`{"timestamp":"2026-09-06T02:00:02Z","type":"event_msg","payload":{"type":"turn_aborted"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanner := &Scanner{Store: st}
	if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	cursor, exists, err := st.GetCursor(context.Background(), path)
	if err != nil || !exists || cursor.Offset != 0 || cursor.Size != int64(len(content)) {
		t.Fatalf("expected a pending fork cursor: %+v exists=%v err=%v", cursor, exists, err)
	}
	if err := st.AddWarning(context.Background(), "rollout_rewritten", path, "historical warning"); err != nil {
		t.Fatal(err)
	}
	touched := time.Unix(0, cursor.ModifiedNanos).Add(1500 * time.Millisecond)
	if err := os.Chtimes(path, touched, touched); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := scanner.Scan(context.Background(), []string{home}, false); err != nil {
			t.Fatalf("scan %d: %v", i, err)
		}
		if warnings, err := st.Warnings(context.Background(), 10); err != nil || len(warnings) != 0 {
			t.Fatalf("scan %d: warnings=%+v err=%v", i, warnings, err)
		}
	}
	cursor, _, err = st.GetCursor(context.Background(), path)
	if err != nil || cursor.ModifiedNanos != touched.UnixNano() {
		t.Fatalf("cursor did not take the new time: %+v err=%v", cursor, err)
	}
}

// A correction the recorded events cannot take is a warning on that record:
// the scan goes on and later records are counted.
func TestCorrectionConflictIsARecordWarning(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".codex")
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := `{"timestamp":"2026-07-30T01:00:00Z","type":"session_meta","payload":{"id":"conflict","cwd":"/p","originator":"codex_cli_rs"}}` + "\n" +
		tokenLine("2026-07-30T01:00:01Z", usage(1000, 0, 0, 0, 0, 1000), usage(1000, 0, 0, 0, 0, 1000)) + "\n" +
		tokenLine("2026-07-30T01:00:02Z", usage(900, 0, 0, 0, 0, 900), usage(100, 0, 0, 0, 0, 100)) + "\n" +
		tokenLine("2026-07-30T01:00:03Z", usage(900, 500, 0, 0, 0, 900), usage(0, 0, 0, 0, 0, 0)) + "\n" +
		tokenLine("2026-07-30T01:00:04Z", usage(950, 500, 0, 0, 0, 950), usage(50, 0, 0, 0, 0, 50)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "a.jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(filepath.Join(root, "usage.sqlite"))
	defer st.Close()
	if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatalf("a correction conflict stopped the scan: %v", err)
	}
	if summary, _ := st.Summary(context.Background(), model.Filter{}); summary.GrandTotal != 1150 {
		t.Fatalf("usage = %d, want 1150", summary.GrandTotal)
	}
	warnings, err := st.Warnings(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range warnings {
		found = found || w.Kind == "jsonl_record"
	}
	if !found {
		t.Fatalf("no record warning: %+v", warnings)
	}
}
