package app

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"tokenusage/internal/config"
	"tokenusage/internal/pricing"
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
