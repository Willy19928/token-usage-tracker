package ledger

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// agTestUsageID is agTestUsage with a response ID.
func agTestUsageID(input, cached, thinking, response uint64, id string) []byte {
	return append(agTestUsage(input, cached, thinking, response), pbBytes(11, []byte(id))...)
}

func agScanOnce(t *testing.T, p *Provider, home string) scanInfo {
	t.Helper()
	scanOK(t, p)
	return savedScan(t, p)
}

// agSavedRecord returns the saved record of a key.
func agSavedRecord(t *testing.T, p *Provider, id string) (AntigravityRecord, bool) {
	t.Helper()
	var payload string
	if err := p.ledger.db.QueryRow(`SELECT payload FROM records WHERE id=?`, id).Scan(&payload); err != nil {
		return AntigravityRecord{}, false
	}
	var r AntigravityRecord
	if err := jsonUnmarshal(payload, &r); err != nil {
		t.Fatal(err)
	}
	return r, true
}

// A checkpoint summarizes a long conversation with a model call of its own,
// recorded in its step metadata; one without usage is no request.
func TestAntigravityCountsCheckpointsFromTheDatabase(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
		agTestStep{idx: 1, at: at, model: "gemini-4-neon", label: "Gemini 4 Neon (XHigh)", genUsage: agTestUsageID(100, 0, 5, 10, "resp-1")},
		agTestStep{idx: 2, at: at.Add(time.Minute), noGenMeta: true, checkpoint: true, stepUsage: agTestUsageID(3000, 1000, 40, 200, "resp-2")},
		agTestStep{idx: 3, at: at.Add(2 * time.Minute), noGenMeta: true, checkpoint: true},
		agTestStep{idx: 4, at: at.Add(3 * time.Minute), model: "gemini-4-neon", genUsage: agTestUsageID(300, 0, 0, 30, "resp-3")},
	)
	entries := antigravityEntries(t, openAntigravityHome(t, home))
	if len(entries) != 3 {
		t.Fatalf("entries = %+v", entries)
	}
	checkpoint := entries["2"]
	if checkpoint.Model != "gemini-4-neon" || checkpoint.TokenSource != "steps-metadata" || checkpoint.Usage.Total != 4240 ||
		checkpoint.Usage.CachedInput != 1000 || checkpoint.Usage.ReasoningOutput != 40 || !checkpoint.Price.Priced {
		t.Fatalf("checkpoint = %+v", checkpoint)
	}
	if entries["1"].Usage.Total != 115 || entries["4"].Usage.Total != 330 {
		t.Fatalf("planner responses = %+v, %+v", entries["1"], entries["4"])
	}
}

// In a transcript a checkpoint takes the model chosen before it, and its
// database usage; without usage it is skipped.
func TestAntigravityCountsCheckpointsInTheTranscript(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
		agTestStep{idx: 1, at: at, model: "gemini-3.8-flash-n", label: "Gemini 3.8 Flash (High)", genUsage: agTestUsageID(100, 0, 0, 10, "resp-1")},
		agTestStep{idx: 3, at: at.Add(2 * time.Minute), noGenMeta: true, checkpoint: true, stepUsage: agTestUsageID(2000, 0, 30, 70, "resp-2")},
	)
	writeLines(t, agTranscriptPath(home, "conv-1"),
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-12-01T00:00:00Z","input_tokens":100,"cache_read_tokens":0,"output_tokens":10}`,
		"{\"type\":\"USER_INPUT\",\"step_index\":2,\"created_at\":\"2026-12-01T00:01:00Z\",\"content\":\"The user changed setting `Model Selection` from Gemini 3.8 Flash (High) to Gemini 4 Neon (XHigh).\"}",
		`{"type":"CHECKPOINT","step_index":3,"created_at":"2026-12-01T00:02:00Z","input_tokens":2000,"cache_read_tokens":0,"output_tokens":100,"content":"summary"}`,
		`{"type":"CHECKPOINT","step_index":4,"created_at":"2026-12-01T00:03:00Z","content":"summary"}`,
		`{"type":"CHECKPOINT","step_index":5,"created_at":"2026-12-01T00:04:00Z","input_tokens":500,"cache_read_tokens":0,"output_tokens":50,"content":"summary"}`,
	)
	entries := antigravityEntries(t, openAntigravityHome(t, home))
	if len(entries) != 3 {
		t.Fatalf("entries = %+v", entries)
	}
	if e := entries["3"]; e.Model != "gemini-4-neon" || e.TokenSource != "steps-metadata" ||
		e.Usage.Total != 2100 || e.Usage.ReasoningOutput != 30 {
		t.Fatalf("checkpoint with database usage = %+v", e)
	}
	if e := entries["5"]; e.TokenSource != "transcript-counters" || e.Usage.Total != 550 || e.Model != "gemini-4-neon" {
		t.Fatalf("checkpoint with transcript counters = %+v", e)
	}
	if e := entries["1"]; e.Model != "gemini-3.8-flash" || e.Usage.Total != 110 {
		t.Fatalf("planner response = %+v", e)
	}
}

// Antigravity 2.42 names Gemini 4 models without their generation, and
// served IDs add variants, tiers and thinking levels; each names the one
// model its history is kept under. A distinct model keeps its own name.
func TestAntigravityGeminiModelNames(t *testing.T) {
	for name, want := range map[string]string{
		"gemini-neon":                    "gemini-4-neon",
		"gemini-carbon":                  "gemini-4-carbon",
		"gemini-hydrogen":                "gemini-4-hydrogen",
		"gemini-argon":                   "gemini-4-argon",
		"gemini-4-helium":                "gemini-helium",
		"gemini-4-neon-a":                "gemini-4-neon",
		"gemini-neon-s":                  "gemini-4-neon",
		"gemini-4-hydrogen-tiered-xhigh": "gemini-4-hydrogen",
		"gemini-4-hydrogen-tiered":       "gemini-4-hydrogen",
		"gemini-4-neon-high":             "gemini-4-neon",
		"gemini-4-neon-extra-low":        "gemini-4-neon",
		"gemini-4-neon-control":          "gemini-4-neon",
		"gemini-neon-control":            "gemini-4-neon",
		"gemini-4-neon-extra-high":       "gemini-4-neon",
		"gemini-xenon-control":           "gemini-xenon-control",
		"gemini-4-neon-extra":            "gemini-4-neon", // as versions before 1.2.4 saved it
		"gemini-neon-tiered-thinking":    "gemini-4-neon",
		"gemini-helium-tiered-xhigh":     "gemini-helium",
		"gemini-3.8-flash-n":             "gemini-3.8-flash",
		"gemini-pro-orchestrator-neon":   "gemini-4-neon",
		"gemini-pro-orchestrator-neon-a": "gemini-4-neon",
		"gemini-pro-orchestrator-g1-pro": "gemini-pro-orchestrator-g1-pro",
		"gemini-3.5-flash-lite":          "gemini-3.5-flash-lite",
		"gemini-3.8-flash-lite-tts":      "gemini-3.8-flash-lite-tts",
		"gemini-xenon-s":                 "gemini-xenon-s",
	} {
		if got := agCanonical(name); got != want {
			t.Errorf("agCanonical(%q) = %q, want %q", name, got, want)
		}
	}
	for label, want := range map[string]string{
		"Gemini Neon (XHigh)":            "gemini-neon",
		"Gemini Carbon (High)":           "gemini-carbon",
		"gemini-4-hydrogen-tiered-xhigh": "gemini-4-hydrogen",
		"gemini-helium-tiered-xhigh":     "gemini-helium",
		"gemini-4-neon-a":                "gemini-4-neon",
		"gemini-4-neon-extra-low":        "gemini-4-neon",
		"Gemini 4 Neon Extra High":       "gemini-4-neon",
		"gemini-4-neon-thinking":         "gemini-4-neon",
		"gemini-xenon-extra-low":         "gemini-xenon",
	} {
		if got := normalizeAGModel(label); got != want {
			t.Errorf("normalizeAGModel(%q) = %q, want %q", label, got, want)
		}
	}
}

// Steps saved under the old and the new name are one model, priced alike.
func TestAntigravityRenamedGeminiKeepsItsHistory(t *testing.T) {
	ctx := context.Background()
	p := openAntigravityHome(t, t.TempDir())
	for i, name := range []string{"gemini-4-neon", "gemini-neon", "gemini-4-neon-a"} {
		r := AntigravityRecord{Line: int64(i + 1), Timestamp: "2026-12-1" + strconv.Itoa(i) + "T00:00:00Z", Model: name, Precision: "recorded",
			TokenSource: "gen-metadata", Session: "s1", Totals: totals{Input: 1000, Output: 100, Total: 1100}}
		payload, err := marshalJS(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.ledger.db.ExecContext(ctx, `INSERT INTO records(id,payload) VALUES(?,?)`, r.key(), payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	entries := p.Entries()
	if len(entries) != 3 {
		t.Fatalf("entries = %+v", entries)
	}
	for _, e := range entries {
		if e.Model != "gemini-4-neon" || !e.Price.Priced || e.Price.Nano != usdNano(1000, 3)+usdNano(100, 15) {
			t.Fatalf("entry = %+v", e)
		}
	}
}

func TestAntigravityPricesHeliumCacheWritesAndFlashLite(t *testing.T) {
	writes := AntigravityRecord{Model: "gemini-helium", Totals: totals{CacheCreation: 1000000, Total: 1000000}}
	if p := priceAntigravity(writes, time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC), nil, time.UTC); p.Priced || p.ReasonKind != "cache_write_rate_missing" {
		t.Errorf("helium cache writes before 2027-01-12 = %+v", p)
	}
	if p := priceAntigravity(writes, time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC), nil, time.UTC); !p.Priced || p.Nano != usdNano(1000000, 1.875) {
		t.Errorf("helium cache writes from 2027-01-12 = %+v", p)
	}
	lite := AntigravityRecord{Model: "gemini-3.5-flash-lite", Totals: totals{Input: 1000, Cached: 2000, Output: 100, Total: 3100}}
	if p := priceAntigravity(lite, time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC), nil, time.UTC); p.Priced {
		t.Errorf("flash-lite before its release = %+v", p)
	}
	p := priceAntigravity(lite, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), nil, time.UTC)
	if !p.Priced || p.Nano != usdNano(1000, .3)+usdNano(2000, .03)+usdNano(100, 2.5) {
		t.Errorf("flash-lite = %+v", p)
	}
}

// A conversation without a transcript reuses a step index for a new CLI
// turn; the database then holds only the new use, and the saved one stays.
func TestAntigravityKeepsTheEarlierUseOfAStepInADatabaseOnlyConversation(t *testing.T) {
	home := t.TempDir()
	db := filepath.Join(home, "antigravity-cli", "conversations", "conv-1.db")
	first := time.Date(2026, 12, 1, 0, 0, 0, 250_000_000, time.UTC)
	writeAntigravityDB(t, db, agTestStep{idx: 1, at: first, model: "gemini-4-neon", genUsage: agTestUsageID(100, 0, 5, 10, "resp-1")})
	p := openAntigravityHome(t, home)
	agScanOnce(t, p, home)
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	writeAntigravityDB(t, db, agTestStep{idx: 1, at: first.Add(time.Minute), model: "gemini-4-neon", genUsage: agTestUsageID(200, 0, 0, 20, "resp-2")})
	agScanOnce(t, p, home)
	if got := agEntryTotals(t, p); !agSameTotals(got, 115, 220) {
		t.Fatalf("totals = %v", got)
	}
	session := hashText("conv-1")
	earlier, ok := agSavedRecord(t, p, "step-v2:"+session+":1@"+jsISOTime(first))
	if !ok || earlier.ResponseID == nil || *earlier.ResponseID != "resp-1" || earlier.Totals.Reasoning != 5 || earlier.TokenSource != "gen-metadata" {
		t.Fatalf("earlier use = %+v (found %v)", earlier, ok)
	}
	// Scanning the same files again changes nothing.
	if err := os.Chtimes(db, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := agEntryTotals(t, p); !agSameTotals(got, 115, 220) {
		t.Fatalf("totals after a rescan = %v", got)
	}
}

// A step read from the database alone, whose index is used again before its
// transcript is read, counts once: the transcript tells it by whole seconds.
func TestAntigravityEarlierUseToldTwiceCountsOnce(t *testing.T) {
	first := time.Date(2026, 12, 1, 0, 0, 0, 250_000_000, time.UTC)
	for name, told := range map[string]struct {
		id    string
		lines []string
		want  []int64
	}{
		"without counters":      {"resp-1", []string{`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-12-01T00:00:00Z","content":"ok"}`}, []int64{115, 220}},
		"without a response":    {"", []string{agPlannerLine(1, "2026-12-01T00:00:00Z", 100, 15)}, []int64{115, 220}},
		"another use before it": {"", []string{agPlannerLine(1, "2026-11-30T23:59:59Z", 7, 1), agPlannerLine(1, "2026-12-01T00:00:00Z", 100, 15)}, []int64{8, 115, 220}},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			db := filepath.Join(home, "antigravity", "conversations", "conv-1.db")
			usage := func(id string, input, thinking, output uint64) []byte {
				if id == "" {
					return agTestUsage(input, 0, thinking, output)
				}
				return agTestUsageID(input, 0, thinking, output, id)
			}
			writeAntigravityDB(t, db, agTestStep{idx: 1, at: first, model: "gemini-4-neon", genUsage: usage(told.id, 100, 5, 10)})
			p := openAntigravityHome(t, home)
			agScanOnce(t, p, home)
			if err := os.Remove(db); err != nil {
				t.Fatal(err)
			}
			writeAntigravityDB(t, db, agTestStep{idx: 1, at: first.Add(time.Minute), model: "gemini-4-neon", genUsage: usage(strings.Replace(told.id, "1", "2", 1), 200, 0, 20)})
			writeLines(t, agTranscriptPath(home, "conv-1"), append(told.lines, agPlannerLine(1, "2026-12-01T00:01:00Z", 200, 20))...)
			if got := agEntryTotals(t, p); !agSameTotals(got, told.want...) {
				t.Fatalf("totals = %v, want %v", got, told.want)
			}
		})
	}
}

// After a rewind the earlier use of a step keeps the database usage saved
// while it was the latest: its response ID and thinking split.
func TestAntigravityEarlierUseKeepsItsDatabaseUsage(t *testing.T) {
	home := t.TempDir()
	db := filepath.Join(home, "antigravity", "conversations", "conv-1.db")
	at := func(minute int) time.Time { return time.Date(2026, 12, 1, 0, minute, 0, 0, time.UTC) }
	transcript := agTranscriptPath(home, "conv-1")
	lines := []string{agPlannerLine(1, at(0).Format(time.RFC3339), 100, 15)}
	writeAntigravityDB(t, db, agTestStep{idx: 1, at: at(0), model: "gemini-4-neon", genUsage: agTestUsageID(100, 0, 5, 10, "resp-1")})
	writeLines(t, transcript, lines...)
	p := openAntigravityHome(t, home)
	agScanOnce(t, p, home)

	// Rewound and step 1 answered again.
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	writeAntigravityDB(t, db, agTestStep{idx: 1, at: at(1), model: "gemini-4-neon", genUsage: agTestUsageID(200, 0, 0, 20, "resp-2")})
	lines = append(lines, agPlannerLine(1, at(1).Format(time.RFC3339), 200, 20))
	writeLines(t, transcript, lines...)
	agScanOnce(t, p, home)
	session := hashText("conv-1")
	earlier, ok := agSavedRecord(t, p, "step-v2:"+session+":1@"+at(0).Format(time.RFC3339))
	if !ok || earlier.ResponseID == nil || *earlier.ResponseID != "resp-1" || earlier.Totals.Reasoning != 5 || earlier.TokenSource != "gen-metadata" {
		t.Fatalf("earlier use = %+v (found %v)", earlier, ok)
	}
	if got := agEntryTotals(t, p); !agSameTotals(got, 115, 220) {
		t.Fatalf("totals = %v", got)
	}
}

// A ledger saved before the fix holds the earlier use with transcript
// counters only, and its database usage in the revision of the step's
// record. Reading the conversation again restores it.
func TestAntigravityEarlierUseRecoversDatabaseUsageFromARevision(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	at := func(minute int) time.Time { return time.Date(2026, 12, 1, 0, minute, 0, 0, time.UTC) }
	writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
		agTestStep{idx: 1, at: at(1), model: "gemini-4-neon", genUsage: agTestUsageID(200, 0, 0, 20, "resp-2")})
	writeLines(t, agTranscriptPath(home, "conv-1"),
		agPlannerLine(1, at(0).Format(time.RFC3339), 100, 15),
		agPlannerLine(1, at(1).Format(time.RFC3339), 200, 20))
	p := openAntigravityHome(t, home)
	session := hashText("conv-1")
	step, response := int64(1), "resp-1"
	old := AntigravityRecord{Line: 1, StepIndex: &step, ResponseID: &response, Timestamp: at(0).Format(time.RFC3339), Model: "gemini-4-neon",
		Precision: "recorded", TokenSource: "gen-metadata", OutputSplit: "split", Session: session,
		Totals: totals{Input: 100, Output: 10, Reasoning: 5, Total: 115}}
	oldPayload, err := marshalJS(old)
	if err != nil {
		t.Fatal(err)
	}
	counters := old
	counters.ResponseID, counters.TokenSource, counters.OutputSplit, counters.Superseded = nil, "transcript-counters", "combined", old.Timestamp
	counters.Totals.Output, counters.Totals.Reasoning = 15, 0
	countersPayload, err := marshalJS(counters)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ledger.db.ExecContext(ctx, `INSERT INTO records(id,payload) VALUES(?,?)`, counters.key(), countersPayload); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ledger.db.ExecContext(ctx, `INSERT INTO record_revisions VALUES(?,?,?,?,?,?)`,
		old.key(), hashText(oldPayload), oldPayload, "{}", "native-usage-schema-v3", "2026-12-01T00:02:00.000Z"); err != nil {
		t.Fatal(err)
	}
	agScanOnce(t, p, home)
	earlier, ok := agSavedRecord(t, p, counters.key())
	if !ok || earlier.ResponseID == nil || *earlier.ResponseID != "resp-1" || earlier.Totals.Reasoning != 5 || earlier.TokenSource != "gen-metadata" {
		t.Fatalf("earlier use = %+v (found %v)", earlier, ok)
	}
	if got := agEntryTotals(t, p); !agSameTotals(got, 115, 220) {
		t.Fatalf("totals = %v", got)
	}
}

// A response saved twice in one conversation counts once.
func TestAntigravityCountsAResponseOnceWithinAConversation(t *testing.T) {
	ctx := context.Background()
	p := openAntigravityHome(t, t.TempDir())
	for _, row := range []struct{ id, at, response string }{
		{"a", "2026-12-01T00:00:00Z", "resp-1"},
		{"b", "2026-12-01T00:00:00Z", "resp-1"},
		{"c", "2026-12-01T00:01:00Z", "resp-2"},
	} {
		payload := `{"line":1,"timestamp":"` + row.at + `","model":"gemini-4-neon","precision":"recorded","tokenSource":"gen-metadata",` +
			`"totals":{"input_tokens":10,"total_tokens":10},"session":"s1","responseId":"` + row.response + `"}`
		if _, err := p.ledger.db.ExecContext(ctx, `INSERT INTO records(id,payload) VALUES(?,?)`, row.id, payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p.Entries(); len(got) != 2 {
		t.Fatalf("entries = %+v", got)
	}
}

// A line that is not JSON is skipped and counted, and the rest of the
// transcript still counts. A last line still being written is read again.
func TestAntigravitySkipsAnInvalidTranscriptLine(t *testing.T) {
	home := t.TempDir()
	transcript := agTranscriptPath(home, "conv-1")
	writeLines(t, transcript,
		agPlannerLine(1, "2026-12-01T00:00:00Z", 100, 10),
		`{"type":"PLANNER_RESPONSE",`,
		agPlannerLine(2, "2026-12-01T00:01:00Z", 200, 20))
	p := openAntigravityHome(t, home)
	if s := agScanOnce(t, p, home); s.InvalidLines != 1 || s.FilesProcessed != 1 {
		t.Fatalf("scan = %+v", s)
	}
	if got := agEntryTotals(t, p); !agSameTotals(got, 110, 220) {
		t.Fatalf("totals = %v", got)
	}
	if s := agScanOnce(t, p, home); s.UnchangedSources != 1 {
		t.Fatalf("rescan = %+v", s)
	}
	appendTo(t, transcript, `{"type":"PLANNER_RESPONSE","step_index":3`)
	if s := agScanOnce(t, p, home); s.InvalidLines != 1 || s.FilesProcessed != 1 {
		t.Fatalf("scan with an unfinished line = %+v", s)
	}
	if s := agScanOnce(t, p, home); s.FilesProcessed != 0 {
		t.Fatalf("an unfinished line is left until there is more: %+v", s)
	}
	appendTo(t, transcript, `}`+"\n"+agPlannerLine(4, "2026-12-01T00:02:00Z", 300, 30)+"\n")
	if s := agScanOnce(t, p, home); s.FilesProcessed != 1 {
		t.Fatalf("scan once the line is whole = %+v", s)
	}
	if got := agEntryTotals(t, p); !agSameTotals(got, 110, 220, 330) {
		t.Fatalf("totals = %v", got)
	}
}

// A conversation whose database cannot be read is reported and left alone
// while it stays the same, and tried again after a while or once it changes.
func TestAntigravityReportsAnUnreadableConversation(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	db := filepath.Join(home, "antigravity", "conversations", "conv-1.db")
	writeLines(t, db, "not a database")
	writeLines(t, agTranscriptPath(home, "conv-2"), agPlannerLine(1, "2026-12-01T00:00:00Z", 100, 10))
	p := openAntigravityHome(t, home)
	unreadable := []string{antigravityUnreadable}
	problems := func() []string { return p.Problems(context.Background()) }
	if s := agScanOnce(t, p, home); s.FilesProcessed != 2 || !slices.Equal(problems(), unreadable) {
		t.Fatalf("scan = %+v", s)
	}
	if s := agScanOnce(t, p, home); s.FilesProcessed != 0 || s.UnchangedSources != 2 || !slices.Equal(problems(), unreadable) {
		t.Fatalf("scan of the same files = %+v", s)
	}
	var fingerprints map[string]agFingerprint
	if _, err := p.ledger.state(context.Background(), "source-fingerprints", &fingerprints); err != nil {
		t.Fatal(err)
	}
	waiting := fingerprints[db]
	if waiting.Retry <= time.Now().Unix() {
		t.Fatalf("fingerprint = %+v", waiting)
	}
	waiting.Retry = 1
	fingerprints[db] = waiting
	if err := putState(context.Background(), p.ledger.db, "source-fingerprints", fingerprints); err != nil {
		t.Fatal(err)
	}
	if s := agScanOnce(t, p, home); s.FilesProcessed != 1 || !slices.Equal(problems(), unreadable) {
		t.Fatalf("scan once it is time = %+v", s)
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	writeAntigravityDB(t, db, agTestStep{idx: 2, at: at, model: "gemini-4-neon", genUsage: agTestUsageID(100, 0, 5, 10, "resp-1")})
	if s := agScanOnce(t, p, home); s.FilesProcessed != 1 || len(problems()) != 0 {
		t.Fatalf("scan of the mended file = %+v, %v", s, problems())
	}
	if got := len(p.Entries()); got != 2 {
		t.Fatalf("entries = %d", got)
	}
}

// Only an empty log is as good as none, not one that could not be checked.
func TestAntigravityLogThatCannotBeChecked(t *testing.T) {
	db := func(name string) string { return filepath.Join(t.TempDir(), name) }
	none, empty, folder, bad := db("a.db"), db("b.db"), db("c.db"), db("d\x00.db")
	if err := os.WriteFile(empty+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(folder+"-wal", 0o700); err != nil {
		t.Fatal(err)
	}
	missing, checked := agSource{DB: none}.fingerprint()
	if !checked || missing.WAL != missing.DB {
		t.Fatalf("without a log: %+v, %v", missing, checked)
	}
	if fp, checked := (agSource{DB: empty}).fingerprint(); !checked || fp != missing {
		t.Errorf("empty: %+v, %v", fp, checked)
	}
	for _, path := range []string{folder, bad} {
		if fp, checked := (agSource{DB: path}).fingerprint(); checked || fp.WAL == missing.WAL {
			t.Errorf("%q: %+v, %v", path, fp, checked)
		}
	}
}

// A conversation with a database that cannot be read and an unfinished last line
// is left alone too, and one whose empty database goes away has nothing wrong.
func TestAntigravityEmptyDatabaseBesideAnUnfinishedTranscript(t *testing.T) {
	home := t.TempDir()
	transcript, db := agTranscriptPath(home, "conv-1"), filepath.Join(home, "antigravity", "conversations", "conv-1.db")
	writeLines(t, transcript, agPlannerLine(1, "2026-12-01T00:00:00Z", 100, 10))
	appendTo(t, transcript, `{"type":"PLANNER_RESPONSE"`)
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p := openAntigravityHome(t, home)
	for i, processed := range []int{1, 0, 0} {
		if s := agScanOnce(t, p, home); s.FilesProcessed != processed {
			t.Fatalf("scan %d = %+v", i+1, s)
		}
	}
	if got := p.Problems(context.Background()); !slices.Equal(got, []string{antigravityUnreadable}) {
		t.Fatalf("problems = %v", got)
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	agScanOnce(t, p, home)
	if got := p.Problems(context.Background()); len(got) != 0 {
		t.Fatalf("problems without the database = %v", got)
	}
}

// What the database tells counts also when the transcript cannot be read.
func TestAntigravityUnreadableTranscriptKeepsTheDatabase(t *testing.T) {
	db := filepath.Join(t.TempDir(), "conv-1.db")
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeAntigravityDB(t, db, agTestStep{idx: 2, at: at, model: "gemini-4-neon", genUsage: agTestUsageID(100, 0, 5, 10, "resp-1")})
	// A folder in its place cannot be read as a file.
	source := agSource{ID: "conv-1", Path: db, Transcript: t.TempDir(), DB: db}
	records, _, readable := parseAntigravityConversation(context.Background(), source)
	if len(records) != 1 || readable {
		t.Fatalf("records = %+v, readable = %v", records, readable)
	}
}

// A checkpoint without usage made no model call: a planner response before
// it at the same step index stays the step's latest use.
func TestAntigravityCheckpointWithoutUsageIsNoUseOfItsStep(t *testing.T) {
	home := t.TempDir()
	db := filepath.Join(home, "antigravity", "conversations", "conv-1.db")
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	transcript := agTranscriptPath(home, "conv-1")
	lines := []string{agPlannerLine(2, at.Format(time.RFC3339), 100, 15)}
	writeAntigravityDB(t, db, agTestStep{idx: 2, at: at, model: "gemini-4-neon", genUsage: agTestUsageID(100, 0, 5, 10, "resp-1")})
	writeLines(t, transcript, lines...)
	p := openAntigravityHome(t, home)
	agScanOnce(t, p, home)
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	writeAntigravityDB(t, db, agTestStep{idx: 2, at: at.Add(time.Minute), noGenMeta: true, checkpoint: true})
	lines = append(lines, `{"type":"CHECKPOINT","step_index":2,"created_at":"2026-12-01T00:01:00Z","content":"summary"}`)
	writeLines(t, transcript, lines...)
	agScanOnce(t, p, home)
	entries := p.Entries()
	if len(entries) != 1 || entries[0].Usage.Total != 115 || entries[0].Usage.ReasoningOutput != 5 {
		t.Fatalf("entries = %+v", entries)
	}
	var rows int
	if err := p.ledger.db.QueryRow(`SELECT count(*) FROM records`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("saved records = %d, %v", rows, err)
	}
}

// A choice made in the picker reaches only the database. A later step that
// names no choice, a checkpoint or a response the database no longer holds,
// keeps that choice, not the older one the transcript names.
func TestAntigravityPickerChoiceOutlivesTranscriptChoice(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
		agTestStep{idx: 1, at: at, model: "claude-opus-5-5", genUsage: agTestUsageID(100, 0, 0, 10, "resp-1")},
		agTestStep{idx: 2, at: at.Add(time.Minute), model: "gemini-4-neon", label: "Gemini 4 Neon (XHigh)", genUsage: agTestUsageID(200, 0, 0, 20, "resp-2")},
		agTestStep{idx: 3, at: at.Add(2 * time.Minute), noGenMeta: true, checkpoint: true, stepUsage: agTestUsageID(3000, 0, 0, 100, "resp-3")},
	)
	writeLines(t, agTranscriptPath(home, "conv-1"),
		"{\"type\":\"USER_SETTINGS_CHANGE\",\"content\":\"The user changed setting `Model Selection` from A to Claude Opus 5.5 (Thinking).\",\"created_at\":\"2026-12-01T00:00:00Z\"}",
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-12-01T00:00:00Z","content":"a"}`,
		`{"type":"USER_INPUT","created_at":"2026-12-01T00:00:30Z","content":"next"}`,
		`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-12-01T00:01:00Z","content":"b"}`,
		`{"type":"CHECKPOINT","step_index":3,"created_at":"2026-12-01T00:02:00Z","content":"summary"}`,
		`{"type":"TOOL_RESULT","created_at":"2026-12-01T00:02:30Z","content":"done"}`,
		`{"type":"PLANNER_RESPONSE","step_index":4,"created_at":"2026-12-01T00:03:00Z","input_tokens":400,"cache_read_tokens":0,"output_tokens":40}`,
	)
	entries := antigravityEntries(t, openAntigravityHome(t, home))
	if len(entries) != 4 || entries["1"].Model != "claude-opus-5-5" {
		t.Fatalf("entries = %+v", entries)
	}
	for _, step := range []string{"2", "3", "4"} {
		if entries[step].Model != "gemini-4-neon" {
			t.Errorf("step %s = %+v", step, entries[step])
		}
	}
}

// An Orchestrator worker step names its own label; a later step that names
// none is the planner's again, not the worker's.
func TestAntigravityWorkerStepKeepsConversationModel(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
		agTestStep{idx: 1, at: at, model: "gemini-pro-orchestrator-neon-a", label: "Orchestrator (Neon)", genUsage: agTestUsageID(100, 0, 0, 10, "resp-1")},
		agTestStep{idx: 2, at: at.Add(time.Minute), model: "gemini-hydrogen-worker", label: "Gemini Flash", genUsage: agTestUsageID(200, 0, 0, 20, "resp-2")},
		agTestStep{idx: 3, at: at.Add(2 * time.Minute), noGenMeta: true, checkpoint: true, stepUsage: agTestUsageID(3000, 0, 0, 100, "resp-3")},
	)
	entries := antigravityEntries(t, openAntigravityHome(t, home))
	want := map[string]string{"1": "gemini-4-neon", "2": "gemini-4-hydrogen", "3": "gemini-4-neon"}
	for step, model := range want {
		if entries[step].Model != model {
			t.Errorf("step %s = %+v, want %s", step, entries[step], model)
		}
	}
}

// Generation metadata that holds only a step's context size leaves its usage
// to the step's own metadata.
func TestAntigravityStepUsageBesideContextSize(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
		agTestStep{idx: 1, at: at, model: "gemini-4-neon", label: "Gemini 4 Neon (XHigh)", context: 900, stepUsage: agTestUsageID(500, 0, 0, 50, "resp-1")},
	)
	e := antigravityEntries(t, openAntigravityHome(t, home))["1"]
	if e.Model != "gemini-4-neon" || e.TokenSource != "steps-metadata" || e.Usage.Total != 550 {
		t.Fatalf("step = %+v", e)
	}
}

// A model chosen again in the transcript after a picker choice it never saw
// applies again: a choice is an event, not a state the transcript keeps.
func TestAntigravityTranscriptChoiceAfterPickerChoice(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
		agTestStep{idx: 1, at: at, model: "claude-opus-5-5", genUsage: agTestUsageID(100, 0, 0, 10, "resp-1")},
		agTestStep{idx: 2, at: at.Add(time.Minute), model: "gemini-4-neon", label: "Gemini 4 Neon (XHigh)", genUsage: agTestUsageID(200, 0, 0, 20, "resp-2")},
		agTestStep{idx: 3, at: at.Add(3 * time.Minute), noGenMeta: true, checkpoint: true, stepUsage: agTestUsageID(3000, 0, 0, 100, "resp-3")},
	)
	writeLines(t, agTranscriptPath(home, "conv-1"),
		"{\"type\":\"USER_INPUT\",\"content\":\"The user changed setting `Model Selection` from A to Claude Opus 5.5 (Thinking).\",\"created_at\":\"2026-12-01T00:00:00Z\"}",
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-12-01T00:00:00Z","content":"a"}`,
		`{"type":"USER_INPUT","created_at":"2026-12-01T00:00:30Z","content":"next"}`,
		`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-12-01T00:01:00Z","content":"b"}`,
		`{"type":"TASK_COMPLETED","created_at":"2026-12-01T00:01:30Z"}`,
		"{\"type\":\"USER_INPUT\",\"content\":\"The user changed setting `Model Selection` from Gemini 4 Neon (XHigh) to Claude Opus 5.5 (Thinking).\",\"created_at\":\"2026-12-01T00:02:00Z\"}",
		`{"type":"CHECKPOINT","step_index":3,"created_at":"2026-12-01T00:03:00Z","content":"summary"}`,
	)
	entries := antigravityEntries(t, openAntigravityHome(t, home))
	want := map[string]string{"1": "claude-opus-5-5", "2": "gemini-4-neon", "3": "claude-opus-5-5"}
	for step, model := range want {
		if entries[step].Model != model {
			t.Errorf("step %s = %+v, want %s", step, entries[step], model)
		}
	}
}

// Antigravity trims the start of a long conversation from its transcript; the
// steps there still set the model a first step that names none runs on.
func TestAntigravityTrimmedStartSetsTheModel(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
		agTestStep{idx: 1, at: at, model: "gemini-4-neon", label: "Gemini 4 Neon (XHigh)", genUsage: agTestUsageID(100, 0, 0, 10, "resp-1")},
		agTestStep{idx: 2, at: at.Add(time.Minute), noGenMeta: true, checkpoint: true, stepUsage: agTestUsageID(3000, 0, 0, 100, "resp-2")},
	)
	writeLines(t, agTranscriptPath(home, "conv-1"),
		`{"type":"CHECKPOINT","step_index":2,"created_at":"2026-12-01T00:01:00Z","content":"summary"}`,
	)
	entries := antigravityEntries(t, openAntigravityHome(t, home))
	if len(entries) != 2 || entries["1"].Model != "gemini-4-neon" || entries["2"].Model != "gemini-4-neon" {
		t.Fatalf("entries = %+v", entries)
	}
}

// A worker step's record shows the worker's own label whether the
// conversation is read with its transcript or from its database alone.
func TestAntigravityWorkerStepLabelIsTheSameEitherWay(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	db := filepath.Join(home, "antigravity", "conversations", "conv-1.db")
	writeAntigravityDB(t, db,
		agTestStep{idx: 1, at: at, model: "gemini-pro-orchestrator-neon-a", label: "Orchestrator (Neon)", genUsage: agTestUsageID(100, 0, 0, 10, "resp-1")},
		agTestStep{idx: 2, at: at.Add(time.Minute), model: "gemini-hydrogen-worker", label: "Gemini Flash", genUsage: agTestUsageID(200, 0, 0, 20, "resp-2")},
		agTestStep{idx: 3, at: at.Add(2 * time.Minute), model: "gemini-pro-orchestrator-neon-a", genUsage: agTestUsageID(300, 0, 0, 30, "resp-3")},
	)
	transcript := agTranscriptPath(home, "conv-1")
	writeLines(t, transcript,
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-12-01T00:00:00Z","content":"a"}`,
		`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-12-01T00:01:00Z","content":"b"}`,
		`{"type":"PLANNER_RESPONSE","step_index":3,"created_at":"2026-12-01T00:02:00Z","content":"c"}`,
	)
	labels := func(source agSource) map[int64]string {
		t.Helper()
		records, _, _ := parseAntigravityConversation(context.Background(), source)
		out := map[int64]string{}
		for _, r := range records {
			if r.StepIndex != nil && r.SelectedModel != nil {
				out[*r.StepIndex] = *r.SelectedModel
			}
		}
		return out
	}
	with := labels(agSource{Path: transcript, Transcript: transcript, DB: db})
	alone := labels(agSource{Path: transcript, DB: db})
	want := map[int64]string{1: "Orchestrator (Neon)", 2: "Gemini Flash", 3: "Orchestrator (Neon)"}
	if fmt.Sprint(with) != fmt.Sprint(want) || fmt.Sprint(alone) != fmt.Sprint(want) {
		t.Fatalf("with transcript %v, alone %v, want %v", with, alone, want)
	}
}

// A saved use without a time is kept when its step is used again.
func TestAntigravityKeepsAnUndatedEarlierUse(t *testing.T) {
	home := t.TempDir()
	db := filepath.Join(home, "antigravity-cli", "conversations", "conv-1.db")
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := openAntigravityHome(t, home)
	step, first := int64(1), "resp-1"
	record := AntigravityRecord{Session: hashText("conv-1"), StepIndex: &step, ResponseID: &first, Model: "gemini-4-neon", Precision: "recorded", Totals: newTotals(100, 0, 0, 10, 0)}
	payload, err := marshalJS(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ledger.db.Exec(`INSERT INTO records(id,payload) VALUES(?,?)`, record.key(), payload); err != nil {
		t.Fatal(err)
	}
	writeAntigravityDB(t, db, agTestStep{idx: 1, at: at, model: "gemini-4-neon", genUsage: agTestUsageID(200, 0, 0, 20, "resp-2")})
	agScanOnce(t, p, home)
	if latest, ok := agSavedRecord(t, p, record.key()); !ok || latest.responseID() != "resp-2" {
		t.Fatalf("latest use = %+v (found %v)", latest, ok)
	}
	if earlier, ok := agSavedRecord(t, p, record.key()+"@undated"); !ok || earlier.responseID() != "resp-1" || earlier.Totals != record.Totals {
		t.Fatalf("earlier use = %+v (found %v)", earlier, ok)
	}
}
