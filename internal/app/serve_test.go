package app

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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
	for name, answer := range map[string]string{"the service": `{"ok":true}`, "another program": `{}`} {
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
		if data, err := os.ReadFile(pidPath); err != nil || string(data) != recorded {
			t.Fatalf("%s holds the port: PID file = %q, %v", name, data, err)
		}
	}
}
