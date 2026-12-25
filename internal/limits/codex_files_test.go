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
