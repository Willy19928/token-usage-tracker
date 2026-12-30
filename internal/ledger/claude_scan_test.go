package ledger

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
)

// claudeUsageLine is one assistant line of a synthetic request with the given
// usage object.
func claudeUsageLine(id, timestamp, usage string) string {
	return `{"type":"assistant","sessionId":"s1","uuid":"u-` + id + `-` + timestamp + `","requestId":"req_` + id + `","timestamp":"` + timestamp + `",` +
		`"message":{"id":"msg_` + id + `","model":"claude-opus-5-5","usage":` + usage + `}}`
}

func openClaudeHome(t *testing.T, home string) *Provider {
	t.Helper()
	p, err := OpenClaude(t.TempDir(), []string{home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func scanOK(t *testing.T, p *Provider) {
	t.Helper()
	if err := p.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// thinking_tokens is part of output_tokens. A later copy that first reports
// the thinking split moves tokens from text to thinking; it still follows the
// earlier copy and must replace it.
func TestClaudeThinkingSplitReportedLaterReplacesEarlierCopy(t *testing.T) {
	early := claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":100}`)
	final := claudeUsageLine("a", "2026-10-01T00:00:05Z", `{"input_tokens":10,"output_tokens":150,"output_tokens_details":{"thinking_tokens":120}}`)
	p := openClaudeFixture(t, early, final)
	entries := p.Entries()
	want := model.TokenUsage{Input: 10, Output: 150, ReasoningOutput: 120, Total: 160}
	if len(entries) != 1 || entries[0].Usage != want {
		t.Fatalf("entries = %+v, want one with usage %+v", entries, want)
	}
	if !entries[0].Timestamp.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("timestamp = %v, want the first copy's", entries[0].Timestamp)
	}
	if issues := p.Problems(context.Background()); len(issues) != 0 {
		t.Fatalf("issues = %v", issues)
	}
}

// A request rebuilt from iterations where only some carry the 5m/1h split is
// kept with its cache duration unknown; when the iterations without a split
// wrote nothing to the cache, the split is complete.
func TestClaudeIterationsWithPartialCacheSplit(t *testing.T) {
	usage := func(secondWrites string) string {
		return `{"input_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":0,"iterations":[` +
			`{"type":"message","input_tokens":10,"output_tokens":50,"cache_read_input_tokens":1000,"cache_creation_input_tokens":100,` +
			`"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":100}},` +
			`{"type":"message","input_tokens":5,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":` + secondWrites + `}]}`
	}
	p := openClaudeFixture(t,
		claudeUsageLine("a", "2026-10-01T00:00:00Z", usage("40")),
		claudeUsageLine("b", "2026-10-01T00:01:00Z", usage("0")),
	)
	entries := p.Entries()
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2 (scan issues %v)", len(entries), savedScan(t, p))
	}
	if e := entries[0]; e.Usage.CacheWriteInput != 140 || e.Price.ReasonKind != "cache_duration_unknown" {
		t.Errorf("partial split entry = %+v", e)
	}
	if e := entries[1]; e.Usage.CacheWriteInput != 100 || !e.Price.Priced {
		t.Errorf("complete split entry = %+v", e)
	}
}

// A custom rate saved without a one-hour write rate leaves requests with
// one-hour writes unpriced instead of costing those writes nothing.
func TestClaudeCustomRateWithoutOneHourRate(t *testing.T) {
	ctx := context.Background()
	fiveMinutes := strings.Replace(claudeLine("b", "req_b", "2026-10-01T00:01:00Z", ""),
		`"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":100`, `"ephemeral_5m_input_tokens":100,"ephemeral_1h_input_tokens":0`, 1)
	p := openClaudeFixture(t, claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""), fiveMinutes)
	if err := p.SetOverrides(ctx, []DatedOverride{{Model: "claude-opus-5-5", ValidFrom: "2026-09-01",
		Input: 4, Output: 20, CacheRead: .2, CacheWrite: 5}}); err != nil {
		t.Fatal(err)
	}
	entries := p.Entries()
	if e := entries[0]; e.Price.Priced || e.Price.ReasonKind != "cache_write_rate_missing" {
		t.Errorf("one-hour writes priced without a rate: %+v", e.Price)
	}
	// 10×4 + 1000×0.2 + 50×20 + 100×5 USD per million = $0.00174.
	e := entries[1]
	if cost := e.Price.Nano; !e.Price.Priced || cost != 1_740_000 {
		t.Errorf("five-minute writes = %+v (nano %d)", e.Price, cost)
	}
}

// A transcript that did not change since it was read is not read again, and
// a scan that imports nothing keeps the loaded view and its revision.
func TestClaudeScanSkipsUnchangedTranscripts(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "projects", "demo", "session-a.jsonl")
	first := claudeLine("a", "req_a", "2026-10-01T00:00:00Z", "")
	writeLines(t, file, first)
	p := openClaudeHome(t, home)
	scanOK(t, p)
	if scan := savedScan(t, p); scan.FilesProcessed != 1 || scan.UnchangedSources != 0 || scan.Inserted != 1 {
		t.Fatalf("first scan = %+v", scan)
	}
	revision := p.Revision()
	scanOK(t, p)
	if scan := savedScan(t, p); scan.FilesProcessed != 0 || scan.UnchangedSources != 1 || scan.Observations != 0 {
		t.Fatalf("unchanged scan = %+v", scan)
	}
	if p.Revision() != revision || len(p.Entries()) != 1 {
		t.Fatalf("unchanged scan reloaded: revision %d -> %d, entries %d", revision, p.Revision(), len(p.Entries()))
	}
	writeLines(t, file, first, claudeLine("b", "req_b", "2026-10-01T00:01:00Z", ""))
	scanOK(t, p)
	if scan := savedScan(t, p); scan.FilesProcessed != 1 || scan.Inserted != 1 {
		t.Fatalf("scan after append = %+v", scan)
	}
	if p.Revision() == revision || len(p.Entries()) != 2 {
		t.Fatalf("append not loaded: revision %d -> %d, entries %d", revision, p.Revision(), len(p.Entries()))
	}
}

// A transcript read by an older parser is read again.
func TestClaudeScanRereadsAfterParserChange(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	writeLines(t, filepath.Join(home, "projects", "demo", "session-a.jsonl"), claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""))
	p := openClaudeHome(t, home)
	scanOK(t, p)
	var fingerprints map[string]claudeFingerprint
	if _, err := p.ledger.state(ctx, "source-fingerprints", &fingerprints); err != nil || len(fingerprints) != 1 {
		t.Fatalf("fingerprints = %v, %v", fingerprints, err)
	}
	for key, fp := range fingerprints {
		fp.Parser--
		fingerprints[key] = fp
	}
	tx, err := p.ledger.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := putState(ctx, tx, "source-fingerprints", fingerprints); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	scanOK(t, p)
	if scan := savedScan(t, p); scan.FilesProcessed != 1 || scan.Inserted != 0 || scan.Updated != 0 {
		t.Fatalf("scan after parser change = %+v", scan)
	}
}

// A request saved from a transcript that is not read again is merged with a
// copy of it in a changed transcript, as if both had been read: a smaller
// copy is a duplicate, a larger one replaces the saved row.
func TestClaudeCopyInChangedTranscriptMergesWithSavedRow(t *testing.T) {
	home := t.TempDir()
	full := claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":50}`)
	writeLines(t, filepath.Join(home, "projects", "demo", "session-a.jsonl"), full)
	p := openClaudeHome(t, home)
	scanOK(t, p)
	resumed := filepath.Join(home, "projects", "demo", "session-b.jsonl")
	partial := claudeUsageLine("a", "2026-10-01T00:00:01Z", `{"input_tokens":10,"output_tokens":5}`)
	writeLines(t, resumed, partial)
	scanOK(t, p)
	scan := savedScan(t, p)
	if issues := p.Problems(context.Background()); len(issues) != 0 || scan.Updated != 0 || scan.Inserted != 0 {
		t.Fatalf("smaller copy scan = %+v, issues %v", scan, issues)
	}
	if e := p.Entries(); len(e) != 1 || e[0].Usage.Output != 50 {
		t.Fatalf("entries after smaller copy = %+v", e)
	}
	larger := claudeUsageLine("a", "2026-10-01T00:00:02Z", `{"input_tokens":10,"output_tokens":80}`)
	writeLines(t, resumed, partial, larger)
	scanOK(t, p)
	if scan, issues := savedScan(t, p), p.Problems(context.Background()); len(issues) != 0 || scan.Updated != 1 {
		t.Fatalf("larger copy scan = %+v, issues %v", scan, issues)
	}
	e := p.Entries()
	if len(e) != 1 || e[0].Usage.Output != 80 || !e[0].Timestamp.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("entries after larger copy = %+v", e)
	}
}

// What a transcript holds that needs a look is told as long as it holds it,
// not just by the scan that read it.
func TestClaudeIssuesStandUntilTheirTranscriptIsReadAgain(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	path, other := filepath.Join(home, "projects", "demo", "session-a.jsonl"), filepath.Join(home, "projects", "demo", "session-b.jsonl")
	request := func(id string, output int) string {
		return claudeUsageLine(id, "2026-10-01T00:00:00Z", fmt.Sprintf(`{"input_tokens":10,"output_tokens":%d}`, output))
	}
	p := openClaudeHome(t, home)
	for _, step := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"read", []string{request("a", 50)}, nil},
		{"fewer than before", []string{request("a", 5)}, []string{claudeCountsFell}},
		{"not read again", nil, []string{claudeCountsFell}},
		{"whole again", []string{request("a", 50), request("b", 1)}, nil},
		{"fewer once more", []string{request("a", 5)}, []string{claudeCountsFell}},
		{"gone", []string{}, nil},
	} {
		switch {
		case step.lines == nil:
			writeLines(t, other, request("c", 1)) // another one is
		case len(step.lines) == 0:
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		default:
			writeLines(t, path, step.lines...)
		}
		for range 2 {
			scanOK(t, p)
			if got := p.Problems(ctx); !slices.Equal(got, step.want) {
				t.Fatalf("%s: %v, want %v", step.name, got, step.want)
			}
		}
	}
}

// What a transcript held whose last line was still being written ends with it.
func TestClaudeIssuesOfAnUnfinishedTranscriptEnd(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	path := filepath.Join(home, "projects", "demo", "session-a.jsonl")
	request := func(usage string) string { return claudeUsageLine("a", "2026-10-01T00:00:00Z", usage) }
	writeLines(t, path, request(`{"input_tokens":100,"output_tokens":10}`), request(`{"input_tokens":50,"output_tokens":90}`))
	appendTo(t, path, `{"type":"assistant","message":{"usage":{"input_tok`)
	p := openClaudeHome(t, home)
	for range 2 {
		scanOK(t, p)
		if got := p.Problems(ctx); !slices.Equal(got, []string{claudeCopiesConflict}) {
			t.Fatalf("while it is there: %v", got)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	scanOK(t, p)
	if got := p.Problems(ctx); len(got) != 0 {
		t.Errorf("once it is gone: %v", got)
	}
}

// What a transcript held that could be read but not checked ends with it too.
func TestClaudeIssuesOfAnUncheckedTranscriptEnd(t *testing.T) {
	defer func() { statTranscript = os.Stat }()
	statTranscript = func(string) (os.FileInfo, error) { return nil, os.ErrPermission }
	ctx := context.Background()
	home := t.TempDir()
	path := filepath.Join(home, "projects", "demo", "session-a.jsonl")
	request := func(usage string) string { return claudeUsageLine("a", "2026-10-01T00:00:00Z", usage) }
	writeLines(t, path, request(`{"input_tokens":100,"output_tokens":10}`), request(`{"input_tokens":50,"output_tokens":90}`))
	p := openClaudeHome(t, home)
	for range 2 {
		scanOK(t, p)
		if got := p.Problems(ctx); !slices.Equal(got, []string{claudeCopiesConflict}) {
			t.Fatalf("while it is there: %v", got)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		scanOK(t, p)
		if got := p.Problems(ctx); len(got) != 0 {
			t.Errorf("once it is gone: %v", got)
		}
	}
}

// A conversation continued in another transcript repeats the requests before
// it. They stay the first conversation's however often the other one grows,
// also when its copy tells more about them.
func TestClaudeRepeatedRequestStaysInItsConversation(t *testing.T) {
	home := t.TempDir()
	poor := claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":50}`)
	rich := claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":50,"output_tokens_details":{"thinking_tokens":20}}`)
	inOther := func(line string) string { return strings.Replace(line, `"sessionId":"s1"`, `"sessionId":"s2"`, 1) }
	writeLines(t, filepath.Join(home, "projects", "demo", "first.jsonl"), poor)
	p := openClaudeHome(t, home)
	scanOK(t, p)
	first := p.Entries()[0].Session
	for i, copied := range []string{poor, rich} {
		lines := []string{inOther(copied)}
		for n := range i + 1 {
			lines = append(lines, inOther(claudeUsageLine(string(rune('b'+n)), "2026-10-01T01:00:00Z", `{"input_tokens":1,"output_tokens":1}`)))
		}
		writeLines(t, filepath.Join(home, "projects", "demo", "second.jsonl"), lines...)
		scanOK(t, p)
		entries := p.Entries()
		if len(entries) != len(lines) {
			t.Fatalf("entries = %+v", entries)
		}
		for _, e := range entries {
			if own := e.Usage.Total == 60; own != (e.Session == first) || (own && i == 1 && e.Usage.ReasoningOutput != 20) {
				t.Errorf("pass %d: %+v", i, e)
			}
		}
	}
}

// A transcript removed after it was read is not kept among the fingerprints.
func TestClaudeFingerprintsFollowLiveTranscripts(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	a := filepath.Join(home, "projects", "demo", "session-a.jsonl")
	b := filepath.Join(home, "projects", "demo", "session-b.jsonl")
	writeLines(t, a, claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""))
	writeLines(t, b, claudeLine("b", "req_b", "2026-10-01T00:01:00Z", ""))
	p := openClaudeHome(t, home)
	scanOK(t, p)
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	scanOK(t, p)
	var fingerprints map[string]claudeFingerprint
	if _, err := p.ledger.state(ctx, "source-fingerprints", &fingerprints); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(fingerprints))
	for key := range fingerprints {
		keys = append(keys, key)
	}
	if !slices.Equal(keys, []string{hashText(a)}) || len(p.Entries()) != 2 {
		t.Fatalf("fingerprints = %v, entries = %d", keys, len(p.Entries()))
	}
}

// A last line without a line end counts once it is whole: a transcript can
// stop there for good. One still being written is read once there is more of it.
func TestClaudeLastLineWithoutLineEnd(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "projects", "demo", "session-a.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	first := claudeLine("a", "req_a", "2026-10-01T00:00:00Z", "")
	last := claudeLine("b", "req_b", "2026-10-01T00:01:00Z", "")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(first + "\n" + last[:len(last)/2])
	p := openClaudeHome(t, home)
	scanOK(t, p)
	if got := len(p.Entries()); got != 1 {
		t.Fatalf("entries with a line being written = %d", got)
	}
	if scan := savedScan(t, p); scan.InvalidLines != 0 {
		t.Fatalf("a line being written counted as invalid: %+v", scan)
	}
	write(first + "\n" + last)
	scanOK(t, p)
	if got := len(p.Entries()); got != 2 {
		t.Fatalf("entries once the line is whole = %d", got)
	}
	write(first + "\n" + last + "\n")
	scanOK(t, p)
	if got := len(p.Entries()); got != 2 {
		t.Fatalf("entries once the line ends = %d", got)
	}
}

// A request first saved from a sidechain, then found in its main
// conversation with the same counts, is saved as the main conversation's.
func TestClaudeSidechainRowFoundInMainConversation(t *testing.T) {
	// The main copy has the same counts, or fewer: an earlier streamed copy.
	for name, main := range map[string]string{
		"same":    claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""),
		"earlier": strings.Replace(claudeLine("a", "req_a", "2026-10-01T00:00:00Z", ""), `"output_tokens":50`, `"output_tokens":40`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			writeLines(t, filepath.Join(home, "projects", "demo", "agent-a.jsonl"), claudeLine("a", "req_a", "2026-10-01T00:00:00Z", `,"isSidechain":true`))
			p := openClaudeHome(t, home)
			scanOK(t, p)
			writeLines(t, filepath.Join(home, "projects", "demo", "session-a.jsonl"), main)
			scanOK(t, p)
			rows, err := records(context.Background(), p.ledger.db)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows = %+v, %v", rows, err)
			}
			var r ClaudeRecord
			if err := jsonUnmarshal(rows[0].Payload, &r); err != nil || r.IsSidechain || r.Excluded != "" || r.Totals.Output+r.Totals.Reasoning != 50 {
				t.Fatalf("saved = %+v, %v", r, err)
			}
			scanOK(t, p)
			if got := len(p.Entries()); got != 1 {
				t.Fatalf("entries = %d", got)
			}
		})
	}
}

// Two copies of a request with the same counts keep what either tells about
// them, and the earlier time, whichever is read first.
func TestClaudeEqualCopiesKeepTheRicherOne(t *testing.T) {
	rich := claudeUsageLine("a", "2026-10-01T00:00:05Z", `{"input_tokens":10,"output_tokens":100,"output_tokens_details":{"thinking_tokens":60},`+
		`"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":100}}`)
	poor := claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":100,"cache_creation_input_tokens":100}`)
	first, second := filepath.Join("projects", "demo", "a.jsonl"), filepath.Join("projects", "demo", "b.jsonl")
	for name, lines := range map[string][2]string{"richer first": {rich, poor}, "richer last": {poor, rich}} {
		for _, apart := range []bool{false, true} {
			home := t.TempDir()
			p := openClaudeHome(t, home)
			writeLines(t, filepath.Join(home, first), lines[0])
			if apart {
				scanOK(t, p)
			}
			writeLines(t, filepath.Join(home, second), lines[1])
			scanOK(t, p)
			entries := p.Entries()
			if len(entries) != 1 || entries[0].Usage.ReasoningOutput != 60 || !entries[0].Price.Priced ||
				!entries[0].Timestamp.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
				t.Errorf("%s, read apart %v: %+v", name, apart, entries)
			}
		}
	}
}

// A copy in the main conversation shows a saved sidechain row is that
// conversation's own request, even when the copy's counts are lower or cannot
// be compared: the row keeps its counts and stops being a sidechain's.
func TestClaudeSidechainRowKeepsItsCountsWhenFoundInMain(t *testing.T) {
	sidechain := strings.Replace(claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":100}`), `{"type"`, `{"isSidechain":true,"type"`, 1)
	for name, main := range map[string]string{
		"lower":       claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":40}`),
		"conflicting": claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":30,"output_tokens":40}`),
	} {
		for _, moved := range []bool{false, true} {
			home := t.TempDir()
			p := openClaudeHome(t, home)
			side := filepath.Join(home, "projects", "demo", "agent-a.jsonl")
			writeLines(t, side, sidechain)
			scanOK(t, p)
			if moved {
				if err := os.Remove(side); err != nil {
					t.Fatal(err)
				}
			}
			writeLines(t, filepath.Join(home, "projects", "demo", "main.jsonl"), main)
			scanOK(t, p)
			rows, err := records(context.Background(), p.ledger.db)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows = %+v, %v", rows, err)
			}
			var r ClaudeRecord
			if err := jsonUnmarshal(rows[0].Payload, &r); err != nil || r.IsSidechain || r.Excluded != "" || r.Totals.Total != 110 {
				t.Errorf("%s, sidechain file removed %v: %+v, %v", name, moved, r, err)
			}
		}
	}
}

// Of two copies with the same counts, one can tell the thinking split and the
// other how long the cache writes last: the request has both.
func TestClaudeEqualCopiesCompleteEachOther(t *testing.T) {
	split := claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":100,"output_tokens_details":{"thinking_tokens":60},"cache_creation_input_tokens":100}`)
	lasting := claudeUsageLine("a", "2026-10-01T00:00:05Z", `{"input_tokens":10,"output_tokens":100,"cache_creation_input_tokens":100,`+
		`"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":100}}`)
	for _, lines := range [][2]string{{split, lasting}, {lasting, split}} {
		for _, apart := range []bool{false, true} {
			home := t.TempDir()
			p := openClaudeHome(t, home)
			writeLines(t, filepath.Join(home, "projects", "demo", "a.jsonl"), lines[0])
			if apart {
				scanOK(t, p)
			}
			writeLines(t, filepath.Join(home, "projects", "demo", "b.jsonl"), lines[1])
			scanOK(t, p)
			// 10 input, 100 one-hour cache writes and 100 output tokens at 4, 8 and 20 USD per million.
			if e := p.Entries(); len(e) != 1 || e[0].Usage.ReasoningOutput != 60 || e[0].Usage.Output != 100 || e[0].Price.Nano != 2_840_000 {
				t.Errorf("apart %v: %+v", apart, e)
			}
		}
	}
}

// Transcripts are read from the oldest on, whatever their names, so a repeated
// request goes to the conversation that had it first. It stays there when that
// transcript is written to again with the other, and when it is gone.
func TestClaudeRepeatedRequestGoesToTheOldestTranscript(t *testing.T) {
	home := t.TempDir()
	const usage = `{"input_tokens":10,"output_tokens":50}`
	line := claudeUsageLine("a", "2026-10-01T00:00:00Z", usage)
	inOther := func(line string) string { return strings.Replace(line, `"sessionId":"s1"`, `"sessionId":"s2"`, 1) }
	// The one continued from is named last, and the oldest file is the copy.
	first, second := filepath.Join(home, "projects", "demo", "z.jsonl"), filepath.Join(home, "projects", "demo", "a.jsonl")
	at := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	write := func(path string, modified time.Time, lines ...string) {
		t.Helper()
		writeLines(t, path, lines...)
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	more := claudeUsageLine("b", "2026-10-01T02:00:00Z", `{"input_tokens":1,"output_tokens":1}`)
	write(first, at.Add(time.Hour), line)
	write(second, at, inOther(line), inOther(more))
	p := openClaudeHome(t, home)
	check := func(label string, total int) {
		t.Helper()
		scanOK(t, p)
		found := 0
		for _, e := range p.Entries() {
			if e.Usage.Total == 60 && e.Session == hashText("s1") {
				found++
			}
		}
		if found != 1 || len(p.Entries()) != total {
			t.Errorf("%s: %+v", label, p.Entries())
		}
	}
	check("first scan", 2)
	next := claudeUsageLine("c", "2026-10-01T03:00:00Z", `{"input_tokens":2,"output_tokens":1}`)
	write(second, at.Add(2*time.Hour), inOther(line), inOther(more))
	write(first, at.Add(3*time.Hour), line, next)
	check("both written to again", 3)
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	check("first gone", 3)
	write(second, at.Add(4*time.Hour), inOther(line), inOther(more), "")
	check("second read again", 3)
}

// A saved request whose transcript is gone keeps what only it told, and
// follows the transcript when that has only moved.
func TestClaudeSavedRequestOutlivesItsTranscript(t *testing.T) {
	home := t.TempDir()
	rich := claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":50,"output_tokens_details":{"thinking_tokens":20}}`)
	poor := claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":50}`)
	from, to := filepath.Join(home, "projects", "demo", "a.jsonl"), filepath.Join(home, "projects", "moved", "a.jsonl")
	writeLines(t, from, rich)
	p := openClaudeHome(t, home)
	scanOK(t, p)
	if err := os.Remove(from); err != nil {
		t.Fatal(err)
	}
	writeLines(t, to, poor)
	scanOK(t, p)
	if e := p.Entries(); len(e) != 1 || e[0].Usage.ReasoningOutput != 20 {
		t.Errorf("entries = %+v", e)
	}
	if r := onlyClaudeRecord(t, p); r.Source != hashText(to) {
		t.Errorf("record = %+v", r)
	}
}

// A conversation written to again after another was continued from it, or
// restored from a backup, is the newer file; what the other repeats is still
// its own. So it is when the copy, which stopped earlier, names it.
func TestClaudeCopiedRequestsStayWithTheConversationThatMadeThem(t *testing.T) {
	const usage = `{"input_tokens":10,"output_tokens":50}`
	request := func(session, id, hour string) string {
		return strings.Replace(claudeUsageLine(id, "2026-10-01T"+hour+":00:00Z", usage), `"sessionId":"s1"`, `"sessionId":"`+session+`"`, 1)
	}
	for name, copied := range map[string][]string{
		"its end":             {request("copy", "b", "02"), request("copy", "c", "03")},
		"its start, named so": {request("original", "a", "01"), request("original", "b", "02")},
	} {
		home := t.TempDir()
		original, other := filepath.Join(home, "projects", "demo", "original.jsonl"), filepath.Join(home, "projects", "demo", "copy.jsonl")
		writeLines(t, original, request("original", "a", "01"), request("original", "b", "02"), request("original", "c", "03"), request("original", "d", "09"))
		writeLines(t, other, copied...)
		old := time.Date(2026, 10, 1, 4, 0, 0, 0, time.UTC)
		if err := os.Chtimes(other, old, old); err != nil {
			t.Fatal(err)
		}
		p := openClaudeHome(t, home)
		scanOK(t, p)
		rows, err := records(context.Background(), p.ledger.db)
		if err != nil || len(rows) != 4 {
			t.Fatalf("%s: %d rows %v", name, len(rows), err)
		}
		for _, row := range rows {
			var r ClaudeRecord
			if err := jsonUnmarshal(row.Payload, &r); err != nil || r.Session != hashText("original") || r.Source != hashText(original) {
				t.Errorf("%s: %+v %v", name, r, err)
			}
		}
	}
}

// A saved request follows its transcript when that moves, and stays when that
// is gone.
func TestClaudeRequestFollowsItsMovedTranscript(t *testing.T) {
	home := t.TempDir()
	from, to := filepath.Join(home, "projects", "demo", "a.jsonl"), filepath.Join(home, "projects", "moved", "a.jsonl")
	line := claudeUsageLine("a", "2026-10-01T00:00:00Z", `{"input_tokens":10,"output_tokens":50}`)
	writeLines(t, from, line)
	p := openClaudeHome(t, home)
	scanOK(t, p)
	if err := os.Remove(from); err != nil {
		t.Fatal(err)
	}
	scanOK(t, p)
	if r := onlyClaudeRecord(t, p); r.Source != hashText(from) {
		t.Errorf("gone: %+v", r)
	}
	writeLines(t, to, line)
	scanOK(t, p)
	if r := onlyClaudeRecord(t, p); r.Source != hashText(to) {
		t.Errorf("moved: %+v", r)
	}
}

func onlyClaudeRecord(t *testing.T, p *Provider) (record ClaudeRecord) {
	t.Helper()
	rows, err := records(context.Background(), p.ledger.db)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%d records, err %v", len(rows), err)
	}
	if err := jsonUnmarshal(rows[0].Payload, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

// A later copy that wrote as much to the cache without saying for how long
// leaves that as it was told before.
func TestClaudeLaterCopyKeepsTheCacheDuration(t *testing.T) {
	told := ClaudeRecord{ID: "a", Timestamp: "2026-10-01T00:00:00.000Z", Totals: totals{Input: 1, CacheCreation: 30, Output: 5}, Cache5m: 10, Cache1h: 20, CacheDurationKnown: true}
	later := ClaudeRecord{ID: "a", Timestamp: "2026-10-01T00:00:01.000Z", Totals: totals{Input: 1, CacheCreation: 30, Output: 9}, Cache5m: 30}
	for _, pair := range [][2]ClaudeRecord{{told, later}, {later, told}} {
		if kept, ok := mergeClaudeCopies(pair[0], pair[1]); !ok || kept.Totals.Output != 9 || !kept.CacheDurationKnown || kept.Cache5m != 10 || kept.Cache1h != 20 {
			t.Errorf("kept = %+v %v", kept, ok)
		}
	}
	later.Totals.CacheCreation, later.Cache5m = 40, 40
	if kept, _ := mergeClaudeCopies(told, later); kept.CacheDurationKnown || kept.Cache5m != 40 {
		t.Errorf("more written: %+v", kept)
	}
}

// Blanks in CLAUDE_CONFIG_DIR name no folder, least of all the current one.
func TestClaudeRootsPassOverBlanks(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", a+", ,"+b+",")
	if got := claudeRoots(); !slices.Equal(got, []string{a, b}) {
		t.Errorf("roots = %v", got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", " , ")
	blank := claudeRoots()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if got := claudeRoots(); len(got) != 2 || !slices.Equal(got, blank) {
		t.Errorf("without folders = %v, by default = %v", blank, got)
	}
}
