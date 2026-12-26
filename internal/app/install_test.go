package app

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"tokenusage/internal/cliui"
	"tokenusage/internal/config"
	"tokenusage/internal/platform"
)

// An installation that fails, wherever it does, leaves the program that was
// installed as it was and serving.
func TestFailedInstallBringsThePreviousVersionBack(t *testing.T) {
	defer func(install func(string, string) (platform.ServiceResult, error), uninstall func(string, string) error) {
		installService, uninstallService = install, uninstall
	}(installService, uninstallService)
	failure := errors.New("refused")
	for _, tt := range []struct {
		name     string
		installs []error // what each start of a service answers
		prepare  func(paths config.Paths) error
		want     []string
	}{
		{"database that cannot be opened", []error{nil}, func(paths config.Paths) error { return os.MkdirAll(paths.Database, 0o700) },
			[]string{"stop earlier", "start earlier"}},
		{"service that does not start", []error{failure, nil}, nil, []string{"stop earlier", "start new", "start earlier"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			for name, value := range map[string]string{"TOKEN_USAGE_HOME": state, "CODEX_HOME": t.TempDir(), "CLAUDE_CONFIG_DIR": t.TempDir(),
				"ANTIGRAVITY_TRACKER_HOME": t.TempDir(), "CLAUDE_TRACKER_DATA": "", "ANTIGRAVITY_TRACKER_DATA": "", "LIMITS_TRACKER_DATA": ""} {
				t.Setenv(name, value)
			}
			paths, err := config.ResolvePaths()
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.MkdirAll(paths.InstallDir, 0o700), os.WriteFile(paths.InstalledEXE, []byte("earlier"), 0o700)); err != nil {
				t.Fatal(err)
			}
			if tt.prepare != nil {
				if err := tt.prepare(paths); err != nil {
					t.Fatal(err)
				}
			}
			var steps []string
			which := func(executable string) string {
				if data, _ := os.ReadFile(executable); string(data) == "earlier" {
					return " earlier"
				}
				return " new"
			}
			uninstallService = func(executable, _ string) error {
				steps = append(steps, "stop"+which(executable))
				return nil
			}
			installs := tt.installs
			installService = func(executable, _ string) (platform.ServiceResult, error) {
				steps = append(steps, "start"+which(executable))
				err := installs[0]
				installs = installs[1:]
				return platform.ServiceResult{}, err
			}
			var told bytes.Buffer
			cli := CLI{Stdout: io.Discard, Stderr: &told, locale: cliui.English}
			if err := cli.install([]string{"--skip-scan"}); err == nil {
				t.Fatal("installed")
			}
			if !slices.Equal(steps, tt.want) || !bytes.Contains(told.Bytes(), []byte("runs again")) {
				t.Fatalf("%q, told %q", steps, told.String())
			}
			if entries, err := os.ReadDir(paths.InstallDir); err != nil || len(entries) != 1 || which(paths.InstalledEXE) != " earlier" {
				t.Fatalf("installed %v, %v", entries, err)
			}
		})
	}
}
