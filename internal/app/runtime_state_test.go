package app

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"tokenusage/internal/config"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
)

// Settings saved at the same time, such as custom rates and the Claude usage
// switch, all reach the config file.
func TestSettingsKeepConcurrentChanges(t *testing.T) {
	dir := t.TempDir()
	paths := config.Paths{StateDir: dir, ConfigPath: filepath.Join(dir, "config.json")}
	saved := &settings{paths: paths}
	var wg sync.WaitGroup
	for index := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			change := func(current *config.Config) {
				if current.PricingOverrides == nil {
					current.PricingOverrides = map[string]pricing.Override{}
				}
				current.PricingOverrides[fmt.Sprintf("model-%d", index)] = pricing.Override{Unpriced: true}
			}
			if index%2 == 1 {
				change = func(current *config.Config) { current.ClaudeUsageAPI = true }
			}
			if err := saved.change(change); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	written, err := config.Load(paths)
	if err != nil {
		t.Fatal(err)
	}
	if len(written.PricingOverrides) != 10 || !written.ClaudeUsageAPI {
		t.Fatalf("saved overrides %d, Claude usage %v", len(written.PricingOverrides), written.ClaudeUsageAPI)
	}
}

// A command that opens the service state releases every database it opened:
// the usage store, the ledgers and the window records.
func TestRuntimeStateCloseReleasesEveryDatabase(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	t.Setenv("TOKEN_USAGE_HOME", state)
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	t.Setenv("USERPROFILE", dir)
	t.Setenv("HOME", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "claude"))
	t.Setenv("ANTIGRAVITY_TRACKER_HOME", filepath.Join(dir, "gemini"))
	for _, name := range []string{"CLAUDE_TRACKER_DATA", "ANTIGRAVITY_TRACKER_DATA", "LIMITS_TRACKER_DATA"} {
		t.Setenv(name, "")
	}
	opened, err := openState()
	if err != nil {
		t.Fatal(err)
	}
	opened.Close()
	// Windows cannot remove a database file that is still open.
	if err := os.RemoveAll(state); err != nil {
		t.Fatalf("state folder still in use: %v", err)
	}
}

// doctor looks at the service folder and leaves it as it is, and summary opens
// no database but the one it adds up, and makes none.
func TestReportsLeaveTheRestAlone(t *testing.T) {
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
	files := func() (names []string) {
		_ = filepath.WalkDir(state, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				names = append(names, entry.Name())
			}
			return nil
		})
		return names
	}
	run := func(want int, command string) string {
		t.Helper()
		var out bytes.Buffer
		if code := (CLI{Stdout: &out, Stderr: &out}).Run([]string{command, "--json"}); code != want {
			t.Fatalf("%s: %d %s", command, code, out.String())
		}
		return out.String()
	}
	if out := run(0, "doctor"); !strings.Contains(out, "尚未建立") || strings.Contains(out, `"permissions"`) || fileExists(state) {
		t.Fatalf("doctor before the service: %s left %v", out, files())
	}
	if out := run(1, "summary"); !strings.Contains(out, "尚未建立") || fileExists(state) {
		t.Fatalf("summary before the service: %s left %v", out, files())
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if out := run(0, "doctor"); !strings.Contains(out, `"permissions"`) || len(files()) != 0 {
		t.Fatalf("doctor before the database: %s left %v", out, files())
	}
	ledger, err := store.Open(filepath.Join(state, "codex", "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	ledger.Close()
	run(0, "summary")
	if got := files(); len(got) != 1 || got[0] != "usage.sqlite" {
		t.Fatalf("summary left %v", got)
	}
	if out := run(0, "doctor"); !strings.Contains(out, "events=0") || slices.Contains(files(), ".token-usage-state") {
		t.Fatalf("doctor: %s left %v", out, files())
	}
}
