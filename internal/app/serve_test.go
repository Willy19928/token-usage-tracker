package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"tokenusage/internal/usage"
)

// Running serve while the service, or another program, has the port fails
// and leaves the record of the running service alone.
func TestServeLeavesARunningServiceAlone(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	t.Setenv("TOKEN_USAGE_HOME", state)
	for name, folder := range map[string]string{
		"CODEX_HOME": "codex", "USERPROFILE": "", "HOME": "", "CLAUDE_CONFIG_DIR": "claude", "ANTIGRAVITY_TRACKER_HOME": "gemini",
	} {
		t.Setenv(name, filepath.Join(dir, folder))
	}
	for _, name := range []string{"CLAUDE_TRACKER_DATA", "ANTIGRAVITY_TRACKER_DATA", "LIMITS_TRACKER_DATA"} {
		t.Setenv(name, "")
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	const recorded = "4242\n"
	pidPath := filepath.Join(state, "token-usage.pid")
	if err := os.WriteFile(pidPath, []byte(recorded), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, holds := range [][2]string{{"the service", `{"ok":true}`}, {"another program", `{}`}} {
		name, answer := holds[0], holds[1]
		holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, answer) }))
		port := holder.Listener.Addr().(*net.TCPAddr).Port
		if err := os.WriteFile(filepath.Join(state, "config.json"), fmt.Appendf(nil, `{"port":%d}`, port), 0o600); err != nil {
			t.Fatal(err)
		}
		err := CLI{Stdout: io.Discard, Stderr: io.Discard}.serve(nil, false)
		holder.Close()
		if err == nil {
			t.Fatalf("%s holds the port: no error", name)
		}
		if _, err := os.Stat(filepath.Join(state, "codex")); name == "the service" && !os.IsNotExist(err) {
			t.Fatalf("the running service's databases were opened: %v", err)
		}
		if data, err := os.ReadFile(pidPath); err != nil || string(data) != recorded {
			t.Fatalf("%s holds the port: PID file = %q, %v", name, data, err)
		}
	}
}

// A scan that Codex stops, because its records must be rebuilt, still reads
// the other sources and says why it failed.
func TestScanReadsTheLedgersWhenCodexNeedsARebuild(t *testing.T) {
	dir := t.TempDir()
	state, codex, claude := filepath.Join(dir, "state"), filepath.Join(dir, "codex"), filepath.Join(dir, "claude")
	for name, value := range map[string]string{
		"TOKEN_USAGE_HOME": state, "CODEX_HOME": codex, "USERPROFILE": dir, "HOME": dir, "CLAUDE_CONFIG_DIR": claude,
		"ANTIGRAVITY_TRACKER_HOME": filepath.Join(dir, "gemini"), "CLAUDE_TRACKER_DATA": "", "ANTIGRAVITY_TRACKER_DATA": "", "LIMITS_TRACKER_DATA": "",
	} {
		t.Setenv(name, value)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rollout := filepath.Join(codex, "sessions", "rollout-a.jsonl")
	meta := `{"timestamp":"2026-10-09T01:00:00Z","type":"session_meta","payload":{"id":"a"}}` + "\n"
	write(rollout, meta+`{"timestamp":"2026-10-09T01:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":80,"output_tokens":20,"total_tokens":100},"last_token_usage":{"input_tokens":80,"output_tokens":20,"total_tokens":100}}}}`+"\n")
	cli := CLI{Stdout: io.Discard, Stderr: io.Discard}
	if err := cli.scan(nil); err != nil {
		t.Fatal(err)
	}
	write(rollout, meta)
	write(filepath.Join(claude, "projects", "p", "s.jsonl"), `{"type":"assistant","sessionId":"s","requestId":"r","timestamp":"2026-10-09T02:00:00Z","message":{"id":"m","model":"claude-opus-5-5","usage":{"input_tokens":10,"output_tokens":5}}}`+"\n")
	var rebuild *usage.RebuildRequiredError
	if err := cli.scan(nil); !errors.As(err, &rebuild) {
		t.Fatalf("scan of a cut rollout: %v", err)
	}
	opened, err := openState()
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	for _, p := range opened.server.Ledgers {
		if p.Name == "claude" && len(p.Entries()) != 1 {
			t.Fatalf("Claude requests = %d", len(p.Entries()))
		}
	}
}

// Stopping waits for the tasks to finish what they are at, but not for ever.
func TestStoppingWaitsForTheTasks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var saved atomic.Bool
	ended := runUntil(ctx, time.Minute, func(ctx context.Context) {
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		saved.Store(true)
	}, func(context.Context) {})
	select {
	case <-ended:
		t.Fatal("ended while the tasks run")
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	if <-ended; !saved.Load() {
		t.Fatal("ended before a task had")
	}

	ctx, cancel = context.WithCancel(context.Background())
	stuck := make(chan struct{})
	defer close(stuck)
	ended = runUntil(ctx, 20*time.Millisecond, func(context.Context) { <-stuck })
	cancel()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("a stuck task keeps the program")
	}
}
