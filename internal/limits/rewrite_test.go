package limits

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A rollout Codex rewrote from a later compaction window repeats its
// session_meta time on every record. Readings take their turn's time.
func TestCodexRewrittenRolloutReadingsTakeTurnTimes(t *testing.T) {
	st := openTestStore(t)
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "11", "08")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	flat := start.Add(-10 * time.Hour)
	collector := &CodexCollector{Store: st, Homes: func() ([]string, error) { return []string{home}, nil }, Now: func() time.Time { return start }}
	weekly := func(percent float64) *codexWindow {
		return &codexWindow{UsedPercent: percent, WindowMinutes: 10080, ResetsAt: start.Add(90 * time.Hour).Unix()}
	}
	at := flat.Format(time.RFC3339Nano)
	event := func(payload string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":%s}`+"\n", at, payload)
	}
	f := flat.Unix()
	turn1, turn2 := "01900000-0000-7000-8000-0000000000a1", "01900000-0000-7000-8000-0000000000a2"
	lines := fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"01900000-0000-7000-8000-0000000000f0"}}`+"\n", at) +
		fmt.Sprintf(`{"timestamp":%q,"type":"compacted","payload":{"window_number":2,"replacement_history":"%s"}}`+"\n", at, strings.Repeat("h", 300<<10)) +
		rateLine(flat, "plus", nil, weekly(10)) +
		event(fmt.Sprintf(`{"type":"task_started","turn_id":"rollout-3","started_at":%d}`, f)) +
		fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"turn_id":%q}}`+"\n", at, turn1) +
		rateLine(flat, "plus", nil, weekly(12)) +
		event(fmt.Sprintf(`{"type":"task_complete","turn_id":%q,"started_at":%d,"completed_at":%d}`, turn1, f+7200, f+7220)) +
		event(fmt.Sprintf(`{"type":"task_started","turn_id":%q,"started_at":%d}`, turn2, f+7260)) +
		rateLine(flat, "plus", nil, weekly(14)) +
		event(fmt.Sprintf(`{"type":"task_complete","turn_id":%q,"started_at":%d,"completed_at":%d}`, turn2, f+7260, f+7263))
	if err := os.WriteFile(filepath.Join(dir, "rollout-a.jsonl"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	writeAuth(t, home, "a@example.test", "acct-a", "user-a", "plus")
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	windows, err := st.Windows(context.Background(), Codex)
	if err != nil || len(windows) != 1 {
		t.Fatalf("%+v %v", windows, err)
	}
	w := windows[0]
	// The reading before any turn keeps the file's time.
	if !w.FirstSeen.Equal(flat) || !w.LastSeen.Equal(flat.Add(7263*time.Second)) || w.LastPercent != 14 {
		t.Fatalf("window = %+v", w)
	}
	ranges, err := st.CodexUsageRanges(context.Background(), w.Account, flat.Add(-time.Hour), start)
	if err != nil {
		t.Fatal(err)
	}
	// One account's times are joined; the last, turn 2's end, holds a minute.
	want := []TimeRange{{Since: flat, Until: flat.Add(7263*time.Second + time.Minute)}}
	if fmt.Sprint(timeRanges(ranges)) != fmt.Sprint(want) {
		t.Fatalf("usage ranges = %v, want %v", ranges, want)
	}
}

// A rewritten rollout that grows is read again from its start when a new
// reading belongs to a turn begun in the part already read: only that part
// says when the turn ran. Until the turn tells its end, only its first reading
// has a time.
func TestCodexRewrittenRolloutGrowingInATurnKeepsItsTime(t *testing.T) {
	st := openTestStore(t)
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "11", "08")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	flat := start.Add(-10 * time.Hour)
	collector := &CodexCollector{Store: st, Homes: func() ([]string, error) { return []string{home}, nil }, Now: func() time.Time { return start }}
	weekly := func(percent float64) *codexWindow {
		return &codexWindow{UsedPercent: percent, WindowMinutes: 10080, ResetsAt: start.Add(90 * time.Hour).Unix()}
	}
	at := flat.Format(time.RFC3339Nano)
	turn := "01900000-0000-7000-8000-0000000000a1"
	head := fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"01900000-0000-7000-8000-0000000000f0"}}`+"\n", at) +
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":%q,"started_at":%d}}`+"\n", at, turn, flat.Unix()+7200) +
		fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"turn_id":%q}}`+"\n", at, turn) +
		rateLine(flat, "plus", nil, weekly(12))
	path := filepath.Join(dir, "rollout-a.jsonl")
	if err := os.WriteFile(path, []byte(head), 0o600); err != nil {
		t.Fatal(err)
	}
	writeAuth(t, home, "a@example.test", "acct-a", "user-a", "plus")
	ctx := context.Background()
	if err := collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	end := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"turn_aborted","turn_id":%q,"completed_at":%d}}`+"\n", at, turn, flat.Unix()+7300)
	for _, step := range []struct {
		body    string
		percent float64
		seconds time.Duration
	}{{head + rateLine(flat, "plus", nil, weekly(13)), 12, 7200}, {head + rateLine(flat, "plus", nil, weekly(13)) + end, 13, 7300}} {
		if err := os.WriteFile(path, []byte(step.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := collector.Collect(ctx); err != nil {
			t.Fatal(err)
		}
		windows, err := st.Windows(ctx, Codex)
		if err != nil || len(windows) != 1 || windows[0].LastPercent != step.percent || !windows[0].LastSeen.Equal(flat.Add(step.seconds*time.Second)) {
			t.Fatalf("windows = %+v %v", windows, err)
		}
	}
}
