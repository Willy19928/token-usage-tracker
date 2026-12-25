package limits

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"tokenusage/internal/sqlitedb"
	"tokenusage/internal/usage"
)

// compress replaces a rollout with a compressed copy of content.
func (r *switchRig) compress(file, content string) {
	r.t.Helper()
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		r.t.Fatal(err)
	}
	defer encoder.Close()
	path := filepath.Join(r.dir, file)
	if err := os.WriteFile(path+".zst", encoder.EncodeAll([]byte(content), nil), 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
}

func (r *switchRig) cursors() string {
	r.t.Helper()
	paths, err := sqlitedb.Column[string](context.Background(), r.st.db, `SELECT path||'@'||offset FROM file_cursors ORDER BY path`)
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.Join(paths, " ")
}

// A rollout that lost its end is read again from its start, compressed or not.
func TestCodexShortenedCompressedRolloutIsReadAgain(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	first := rateLine(start.Add(time.Minute), "plus", weekly(20, reset), nil)
	r.compress("rollout-a.jsonl", first+rateLine(start.Add(2*time.Minute), "plus", weekly(21, reset), nil)+rateLine(start.Add(3*time.Minute), "plus", weekly(22, reset), nil))
	r.collect(start.Add(5 * time.Minute))
	r.compress("rollout-a.jsonl", first+rateLine(start.Add(4*time.Minute), "plus", weekly(23, reset), nil))
	r.collect(start.Add(10 * time.Minute))
	if got := readingTimes(t, r.st); got != "00:01:00=20 00:02:00=21 00:03:00=22 00:04:00=23 " {
		t.Fatalf("readings = %s", got)
	}
}

// A rollout that moved goes on from where it was read, under its new path
// alone; another one of the same name is read from its start.
func TestCodexMovedRolloutKeepsItsCursor(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	for _, moved := range []bool{true, false} {
		r := newSwitchRig(t, start, false)
		r.signIn("a", "plus", start)
		read := rateLine(start.Add(time.Minute), "plus", weekly(20, reset), nil)
		r.write("rollout-a.jsonl", read)
		r.collect(start.Add(5 * time.Minute))
		old := filepath.Join(r.dir, "rollout-a.jsonl")
		if moved {
			if err := os.Remove(old); err != nil {
				t.Fatal(err)
			}
		}
		r.dir = filepath.Join(r.home, "archived_sessions")
		if err := os.MkdirAll(r.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		r.write("rollout-a.jsonl", read, rateLine(start.Add(6*time.Minute), "plus", weekly(21, reset), nil))
		r.collect(start.Add(10 * time.Minute))
		if got := readingTimes(t, r.st); got != "00:01:00=20 00:06:00=21 " {
			t.Errorf("moved %v: readings = %s", moved, got)
		}
		archived := filepath.Join(r.dir, "rollout-a.jsonl")
		info, err := os.Stat(archived)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("%s@%d", archived, info.Size())
		if !moved {
			want += fmt.Sprintf(" %s@%d", old, len(read))
		}
		if got := r.cursors(); got != want {
			t.Errorf("moved %v: cursors = %s, want %s", moved, got, want)
		}
	}
}

// The token count that repeats another thread's counter, copied with its
// compaction, is that thread's reading, not this one's.
func TestCodexCountCopiedWithACompactionIsNoReading(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes)*time.Minute + 7*time.Second) }
	count := func(at time.Time, total int, percent float64) string {
		return strings.Replace(rateLine(at, "plus", weekly(percent, reset), nil), `"info":null`,
			fmt.Sprintf(`"info":{"total_token_usage":{"input_tokens":%d}}`, total), 1)
	}
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.collect(start)
	r.write("rollout-a.jsonl", codexLine(at(1), "session_meta", `{"id":"own"}`),
		codexLine(at(1), "compacted", `{"latest_token_usage_record":{"thread_id":"other","turn_id":"x","thread_token_usage":{"input_tokens":500}}}`),
		count(at(1), 500, 90), count(at(10), 700, 20))
	r.collect(start.Add(20 * time.Minute))
	if got := readingTimes(t, r.st); got != "00:10:07=20 " {
		t.Fatalf("readings = %s", got)
	}
	if usedBy(t, r.st, at(1)) != "" || usedBy(t, r.st, at(10)) == "" {
		t.Fatalf("used by %q and %q", usedBy(t, r.st, at(1)), usedBy(t, r.st, at(10)))
	}
}

// The same holds when a pass ends between the two.
func TestCodexCountCopiedAcrossPassesIsNoReading(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes)*time.Minute + 7*time.Second) }
	count := func(at time.Time, total int, percent float64) string {
		return strings.Replace(rateLine(at, "plus", weekly(percent, reset), nil), `"info":null`,
			fmt.Sprintf(`"info":{"total_token_usage":{"input_tokens":%d}}`, total), 1)
	}
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.collect(start)
	r.write("rollout-a.jsonl", codexLine(at(1), "session_meta", `{"id":"own"}`),
		codexLine(at(1), "compacted", `{"latest_token_usage_record":{"thread_id":"other","turn_id":"x","thread_token_usage":{"input_tokens":500}}}`))
	r.collect(start.Add(5 * time.Minute))
	r.write("rollout-a.jsonl", count(at(1), 500, 90), count(at(10), 700, 20))
	r.collect(start.Add(20 * time.Minute))
	if got := readingTimes(t, r.st); got != "00:10:07=20 " {
		t.Fatalf("readings = %s", got)
	}
}

// A rollout found in one home is not the one that left another, nor one whose
// name only ends the same.
func TestCodexCursorMovesWithinItsHome(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	r := newSwitchRig(t, start, false)
	content := rateLine(start, "plus", weekly(20, start.Add(time.Hour)), nil)
	r.write("rollout-a.jsonl", content)
	path := filepath.Join(r.dir, "rollout-a.jsonl")
	boundary, err := usage.HashBoundary(path, int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	cursor := fileCursor{offset: int64(len(content)), size: int64(len(content)), boundary: boundary}
	inHome := filepath.Join(r.home, "archived_sessions", "rollout-a.jsonl")
	for _, old := range []string{filepath.Join(t.TempDir(), "sessions", "rollout-a.jsonl"), filepath.Join(r.home+"-other", "rollout-a.jsonl"),
		filepath.Join(r.dir, "old-rollout-a.jsonl"), inHome} {
		if err := r.st.putCursor(ctx, old, cursor); err != nil {
			t.Fatal(err)
		}
		got, err := r.collector.movedCursor(ctx, r.home, path)
		if err != nil || (got.offset > 0) != (old == inHome) {
			t.Errorf("cursor from %s = %+v, %v", old, got, err)
		}
	}
}

// A rollout that moved since the last pass is still read again by a rebuild,
// which removes what an earlier version took wrongly from it.
func TestCodexRebuildFollowsAMovedRollout(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.collect(start)
	r.write("rollout-a.jsonl", codexLine(at(1), "session_meta", `{"id":"own"}`),
		codexLine(at(1), "compacted", `{"latest_token_usage_record":{"thread_id":"other","turn_id":"x","thread_token_usage":{"input_tokens":500}}}`),
		strings.Replace(rateLine(at(1), "plus", weekly(90, reset), nil), `"info":null`, `"info":{"total_token_usage":{"input_tokens":500}}`, 1),
		rateLine(at(10), "plus", weekly(20, reset), nil))
	r.collect(at(20))
	// An earlier version took the copy as a reading.
	if err := r.st.Observe(ctx, Observation{Provider: Codex, Account: switchAccountID("a"), Plan: "plus", Key: "codex:10080", Label: "codex",
		WindowMinutes: 10080, UsedPercent: 90, ResetsAt: reset, ObservedAt: at(1)}); err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.SetMeta(ctx, r.st.db, codexReadingsRebuilt, "3"); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(r.home, "archived_sessions")
	if err := os.MkdirAll(archive, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(r.dir, "rollout-a.jsonl"), filepath.Join(archive, "rollout-a.jsonl")); err != nil {
		t.Fatal(err)
	}
	r.collect(at(30))
	if got := readingTimes(t, r.st); got != "00:10:00=20 " {
		t.Fatalf("readings = %s", got)
	}
}

// A fork that held nothing of its own is read again when it changed, even to
// the same size.
func TestCodexUnstartedForkIsReadAgainWhenItChanges(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	r := newSwitchRig(t, start, false)
	r.signIn("a", "plus", start)
	r.write("rollout-a.jsonl", forkMeta(start))
	path := filepath.Join(r.dir, "rollout-a.jsonl")
	state := func() fileState { return r.collector.unstarted[path] }
	r.collect(start.Add(time.Minute))
	first := state()
	if first.size == 0 {
		t.Fatal("the fork was not left as unstarted")
	}
	later := start.Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	r.collect(start.Add(2 * time.Minute))
	if got := state(); got.size != first.size || got.modified == first.modified {
		t.Fatalf("state = %+v after %+v", got, first)
	}
}

// Once a turn of a rewritten rollout ends, what was read of it at its start is
// taken back; another rollout's reading of that time stays.
func TestCodexRewrittenTurnThatEndsKeepsNoReadingAtItsStart(t *testing.T) {
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	begun := start.Add(2 * time.Hour)
	turn := "01900000-0000-7000-8000-0000000000a1"
	for _, other := range []bool{false, true} {
		r := newSwitchRig(t, start, false)
		r.signIn("a", "plus", start)
		r.write("rollout-a.jsonl", codexLine(start, "session_meta", `{"id":"01900000-0000-7000-8000-0000000000f0"}`),
			codexLine(start, "event_msg", fmt.Sprintf(`{"type":"task_started","turn_id":%q,"started_at":%d}`, turn, begun.Unix())),
			codexLine(start, "turn_context", fmt.Sprintf(`{"turn_id":%q}`, turn)),
			rateLine(start, "plus", weekly(12, reset), nil))
		before, after := "02:00:00=12 ", "02:01:40=12 "
		if other {
			r.write("rollout-b.jsonl", rateLine(begun, "plus", weekly(12, reset), nil))
			after = before // the same percent is no new reading
		}
		r.collect(begun.Add(time.Minute))
		if got := readingTimes(t, r.st); got != before {
			t.Fatalf("readings during the turn = %s", got)
		}
		r.write("rollout-a.jsonl", codexLine(start, "event_msg", fmt.Sprintf(`{"type":"turn_aborted","turn_id":%q,"completed_at":%d}`, turn, begun.Unix()+100)))
		r.collect(begun.Add(5 * time.Minute))
		r.collect(begun.Add(6 * time.Minute))
		if got := readingTimes(t, r.st); got != after {
			t.Errorf("another reading %v: readings after the turn = %s, want %s", other, got, after)
		}
		if got := usedBy(t, r.st, begun); (got != "") != other {
			t.Errorf("another reading %v: used at the turn's start by %q", other, got)
		}
	}
}

// Stopping while Antigravity is asked says nothing about whether it runs.
func TestAntigravityStoppedWhileAskedIsNotClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		cancel()
		<-req.Context().Done()
	}))
	defer server.Close()
	gemini := t.TempDir()
	daemon := filepath.Join(AntigravityHome(gemini), "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	port := server.URL[strings.LastIndex(server.URL, ":")+1:]
	if err := os.WriteFile(filepath.Join(daemon, "hub_1.json"), []byte(`{"httpPort":`+port+`,"csrfToken":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	collector := &AntigravityCollector{Store: openTestStore(t), GeminiHome: gemini}
	if err := collector.Collect(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped error = %v", err)
	}
}

// The readings are rebuilt only when a turn told of an end that moves what was
// taken at its start: also when the part read before was itself rewritten, and
// not when the turn was interrupted without telling when.
func TestCodexTurnEndRebuildsOnlyWhatItMoves(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	reset := start.Add(3 * 24 * time.Hour)
	begun := start.Add(2 * time.Hour)
	turn := "01900000-0000-7000-8000-0000000000a1"
	startedAt := func(at time.Time, id, end string) string {
		return codexLine(start, "session_meta", `{"id":"`+id+`"}`) +
			codexLine(start, "event_msg", fmt.Sprintf(`{"type":"task_started","turn_id":%q,"started_at":%d}`, turn, at.Unix())) +
			codexLine(start, "turn_context", fmt.Sprintf(`{"turn_id":%q}`, turn)) +
			rateLine(start, "plus", weekly(20, reset), nil) + end
	}
	content := func(id, end string) string { return startedAt(begun, id, end) }
	// A turn that told no start, or one no later than the opening, was taken at
	// the opening.
	untold := func(end string) string {
		return strings.Replace(content("own", end), fmt.Sprintf(`,"started_at":%d`, begun.Unix()), "", 1)
	}
	early := func(end string) string { return startedAt(start.Add(-time.Second), "own", end) }
	ended := codexLine(start, "event_msg", fmt.Sprintf(`{"type":"task_complete","turn_id":%q,"completed_at":%d}`, turn, begun.Unix()+100))
	aborted := codexLine(start, "event_msg", fmt.Sprintf(`{"type":"turn_aborted","turn_id":%q}`, turn))
	for _, c := range []struct {
		name          string
		before, after string
		taken         time.Time
		rebuild       bool
	}{
		{"ended", content("own", ""), content("own", ended), begun, true},
		{"rewritten and ended", content("own", ""), content("new", ended), begun, true},
		{"rewritten further on and ended", content("own", ""), content(strings.Repeat("new", 500), ended), begun, true},
		{"interrupted", content("own", ""), content("own", aborted), begun, false},
		{"rewritten and still running", content("own", ""), content("new", ""), begun, false},
		{"ended without a start", untold(""), untold(ended), start, true},
		{"ended after an early start", early(""), early(ended), start, true},
		{"interrupted without a start", untold(""), untold(aborted), start, false},
	} {
		r := newSwitchRig(t, start, false)
		r.signIn("a", "plus", start)
		r.collect(start)
		r.write("rollout-a.jsonl", c.before)
		r.collect(begun.Add(time.Minute))
		if usedBy(t, r.st, c.taken) == "" {
			t.Fatalf("%s: the turn was not taken at its start", c.name)
		}
		if err := os.WriteFile(filepath.Join(r.dir, "rollout-a.jsonl"), []byte(c.after), 0o600); err != nil {
			t.Fatal(err)
		}
		r.collect(begun.Add(5 * time.Minute))
		done, err := sqlitedb.Meta(ctx, r.st.db, codexReadingsRebuilt)
		if err != nil || (done == "") != c.rebuild {
			t.Errorf("%s: rebuild done = %q, %v", c.name, done, err)
		}
		// The next pass leaves the turn at its end alone.
		r.collect(begun.Add(10 * time.Minute))
		if c.rebuild && (usedBy(t, r.st, c.taken) != "" || usedBy(t, r.st, begun.Add(100*time.Second)) == "") {
			t.Errorf("%s: the turn is still at its start", c.name)
		}
	}
}
