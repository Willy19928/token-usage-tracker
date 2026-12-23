package ledger

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func agChoiceLine(kind, choice, at string) string {
	return `{"type":"` + kind + `","content":"The user changed setting ` + "`Model Selection`" + ` from A to ` + choice + `.","created_at":"` + at + `"}`
}

// The model a step reports outweighs a choice made at an earlier one: the
// conversation can go on with another model without a choice being recorded.
func TestAntigravityReportedModelOutweighsAnEarlierChoice(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
		agTestStep{idx: 1, at: at, model: "gemini-4-argon", genUsage: agTestUsage(100, 0, 0, 10)},
		agTestStep{idx: 2, at: at.Add(time.Minute), model: "gemini-4-neon", genUsage: agTestUsage(200, 0, 0, 20)})
	writeLines(t, agTranscriptPath(home, "conv-1"),
		agChoiceLine("USER_INPUT", "Gemini 4 Argon (High)", "2026-12-05T00:00:00Z"),
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-12-05T00:00:00Z","content":"ok"}`,
		`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-12-05T00:01:00Z","content":"ok"}`)
	entries := antigravityEntries(t, openAntigravityHome(t, home))
	if entries["1"].Model != "gemini-4-argon" || entries["2"].Model != "gemini-4-neon" {
		t.Fatalf("models = %q, %q", entries["1"].Model, entries["2"].Model)
	}
}

// A choice made between turns replaces one still waiting for the next turn.
func TestAntigravityChoiceBetweenTurnsReplacesAWaitingOne(t *testing.T) {
	home := t.TempDir()
	writeLines(t, agTranscriptPath(home, "conv-1"),
		agChoiceLine("USER_INPUT", "Gemini 4 Argon (High)", "2026-12-05T00:00:00Z"),
		agPlannerLine(1, "2026-12-05T00:00:01Z", 100, 10),
		agChoiceLine("USER_SETTINGS_CHANGE", "Gemini 4 Hydrogen (High)", "2026-12-05T00:00:02Z"),
		`{"type":"TURN_END","created_at":"2026-12-05T00:00:03Z"}`,
		agChoiceLine("USER_SETTINGS_CHANGE", "Gemini 4 Neon (High)", "2026-12-05T00:00:04Z"),
		`{"type":"USER_INPUT","content":"go on","created_at":"2026-12-05T00:00:05Z"}`,
		agPlannerLine(2, "2026-12-05T00:00:06Z", 200, 20))
	entries := antigravityEntries(t, openAntigravityHome(t, home))
	if entries["1"].Model != "gemini-4-argon" || entries["2"].Model != "gemini-4-neon" {
		t.Fatalf("models = %q, %q", entries["1"].Model, entries["2"].Model)
	}
}

// The transcript and the database can put one step on two sides of a second:
// that is one request, unless its counts differ.
func TestAntigravityStepAcrossASecondCountsOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input uint64
		gap   time.Duration
		want  []int64
	}{
		{"same counts", 100, 1200 * time.Millisecond, []int64{110}},
		{"other counts", 300, 1200 * time.Millisecond, []int64{110, 310}},
		{"long after", 100, time.Minute, []int64{110, 110}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			at := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
			transcript := agTranscriptPath(home, "conv-1")
			writeLines(t, transcript, agPlannerLine(1, at.Format(time.RFC3339), 100, 10))
			p := openAntigravityHome(t, home)
			agScanOnce(t, p, home)
			// The step is now read from the database, which has its response ID.
			writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
				agTestStep{idx: 1, at: at.Add(tc.gap), model: "gemini-4-neon", genUsage: agTestUsageID(tc.input, 0, 0, 10, "resp-1")})
			writeLines(t, transcript, `{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"`+at.Add(tc.gap).Format(time.RFC3339Nano)+`","content":"ok"}`)
			agScanOnce(t, p, home)
			if got := agEntryTotals(t, p); !agSameTotals(got, tc.want...) {
				t.Fatalf("totals = %v, want %v", got, tc.want)
			}
		})
	}
}

// A ledger that already archived such a step as an earlier use counts it once.
func TestAntigravityArchivedCopyAcrossASecondCountsOnce(t *testing.T) {
	ctx := context.Background()
	p := openAntigravityHome(t, t.TempDir())
	for id, payload := range map[string]string{
		"a": `"stepIndex":1,"timestamp":"2026-12-05T00:00:00Z","superseded":"2026-12-05T00:00:00Z","tokenSource":"transcript-counters"`,
		"b": `"stepIndex":1,"timestamp":"2026-12-05T00:00:01.2Z","responseId":"resp-1","tokenSource":"gen-metadata"`,
		"c": `"stepIndex":2,"timestamp":"2026-12-05T00:00:02Z","tokenSource":"transcript-counters"`,
	} {
		if _, err := p.ledger.db.ExecContext(ctx, `INSERT INTO records(id,payload) VALUES(?,?)`, id, `{`+payload+
			`,"line":1,"model":"gemini-4-neon","precision":"recorded","totals":{"input_tokens":10,"total_tokens":10},"session":"s1"}`); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p.Entries(); len(got) != 2 {
		t.Fatalf("entries = %+v, want steps 1 and 2 once each", got)
	}
}

// A step reporting only the routing ID ran on the latest choice, whether the
// conversation is read with its transcript, with one trimmed at its start, or
// from its database alone.
func TestAntigravityRoutedStepTakesTheLatestChoiceEitherWay(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	step := func(idx int64, label string) agTestStep {
		return agTestStep{idx: idx, at: at.Add(time.Duration(idx) * time.Minute), model: agRoutingModel, label: label,
			genUsage: agTestUsageID(100, 0, 0, 10, "resp-"+strconv.FormatInt(idx, 10))}
	}
	for name, first := range map[string]int{"whole": 1, "trimmed": 3, "database alone": 0} {
		home := t.TempDir()
		writeAntigravityDB(t, filepath.Join(home, "antigravity", "conversations", "conv-1.db"),
			step(1, "Gemini 3.1 Pro (High)"), step(2, ""), step(3, ""))
		if first > 0 {
			var lines []string
			for idx := first; idx <= 3; idx++ {
				lines = append(lines, agPlannerLine(idx, at.Add(time.Duration(idx)*time.Minute).Format(time.RFC3339), 100, 10))
			}
			writeLines(t, agTranscriptPath(home, "conv-1"), lines...)
		}
		entries := antigravityEntries(t, openAntigravityHome(t, home))
		if len(entries) != 3 {
			t.Errorf("%s: entries = %+v", name, entries)
		}
		for id, e := range entries {
			if e.Model != "gemini-3.1-pro" || !e.Price.Priced {
				t.Errorf("%s: step %s = %s %+v", name, id, e.Model, e.Price)
			}
		}
	}
}

// Not every source of a response tells its cache writes: a copy without them
// is still the same response.
func TestAntigravityCopyWithoutCacheWritesCountsOnce(t *testing.T) {
	ctx := context.Background()
	p := openAntigravityHome(t, t.TempDir())
	for id, payload := range map[string]string{
		"a": `"tokenSource":"transcript-counters","totals":{"input_tokens":10,"total_tokens":10}`,
		"b": `"responseId":"resp-1","tokenSource":"gen-metadata","totals":{"input_tokens":10,"cache_creation_input_tokens":5,"total_tokens":15}`,
	} {
		if _, err := p.ledger.db.ExecContext(ctx, `INSERT INTO records(id,payload) VALUES(?,?)`, id, `{`+payload+
			`,"stepIndex":1,"timestamp":"2026-12-05T00:00:00Z","line":1,"model":"gemini-4-neon","precision":"recorded","session":"s1"}`); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p.Entries(); len(got) != 1 || got[0].Usage.CacheWriteInput != 5 {
		t.Fatalf("entries = %+v, want the one with cache writes", got)
	}
}
