package app

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"tokenusage/internal/cliui"
	"tokenusage/internal/config"
	"tokenusage/internal/platform"
	"tokenusage/internal/updater"
)

// An installation that fails, wherever it does, leaves the program that was
// installed and its data as they were and serving, and says so only when it is.
// Only one that succeeds removes what an earlier one could not put back.
func TestInstallOverAnEarlierVersion(t *testing.T) {
	defer func(install func(string, string) (platform.ServiceResult, error), uninstall, register func(string, string) error, listed func(string) string, limit time.Duration) {
		installService, uninstallService, registerUninstallEntry, listedVersion, serviceStartLimit = install, uninstall, register, listed, limit
	}(installService, uninstallService, registerUninstallEntry, listedVersion, serviceStartLimit)
	serviceStartLimit = 500 * time.Millisecond
	const answers, silent, refuses = "answers", "silent", "refuses"
	for _, tt := range []struct {
		name     string
		database func(path string) error
		services []string // what each service started does
		want     []string
		back     bool
	}{
		{"database that cannot be copied", func(path string) error { return os.Mkdir(path, 0o700) },
			[]string{answers}, []string{"stop earlier", "list earlier 1.0.0", "start earlier"}, true},
		{"database that cannot be opened", func(path string) error { return os.WriteFile(path, []byte("no database"), 0o600) },
			[]string{answers}, []string{"stop earlier", "list earlier 1.0.0", "start earlier"}, true},
		{"service that does not start", nil,
			[]string{refuses, answers}, []string{"stop earlier", "start new", "list earlier 1.0.0", "start earlier"}, true},
		{"service that does not answer", func(string) error {
			opened, err := openState()
			if err == nil {
				opened.Close()
			}
			return err
		},
			[]string{silent, answers}, []string{"stop earlier", "start new", "stop new", "list earlier 1.0.0", "start earlier"}, true},
		{"service that answers", nil,
			[]string{answers}, []string{"stop earlier", "start new", "list new " + Version}, false},
		{"neither answers", nil,
			[]string{silent, silent}, []string{"stop earlier", "start new", "stop new", "list earlier 1.0.0", "start earlier"}, false},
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
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			address := listener.Addr().String()
			_ = listener.Close()
			cfg := config.Default()
			cfg.Port = listener.Addr().(*net.TCPAddr).Port
			if err := errors.Join(os.MkdirAll(filepath.Dir(paths.Database), 0o700), os.MkdirAll(paths.InstallDir, 0o700), os.WriteFile(paths.InstalledEXE, []byte("earlier"), 0o700),
				config.Save(paths, cfg)); err != nil {
				t.Fatal(err)
			}
			if tt.database != nil {
				if err := tt.database(paths.Database); err != nil {
					t.Fatal(err)
				}
			}
			data := func() (kept [2]string) {
				for i, path := range []string{paths.ConfigPath, paths.Database} {
					content, _ := os.ReadFile(path)
					kept[i] = string(content)
				}
				return kept
			}
			before := data()
			kept := filepath.Join(state, installBackup+"kept")
			if err := os.Mkdir(kept, 0o700); err != nil {
				t.Fatal(err)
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
			listedVersion = func(string) string { return "1.0.0" }
			registerUninstallEntry = func(executable, version string) error {
				steps = append(steps, "list"+which(executable)+" "+version)
				return nil
			}
			services := tt.services
			installService = func(executable, _ string) (platform.ServiceResult, error) {
				does := services[0]
				services = services[1:]
				steps = append(steps, "start"+which(executable))
				if which(executable) == " new" {
					if err := os.WriteFile(paths.Database, []byte("a later layout"), 0o600); err != nil {
						t.Error(err)
					}
				} else if data() != before {
					t.Error("the earlier version started with the data of the new one")
				}
				if does == refuses {
					return platform.ServiceResult{}, errors.New("refused")
				}
				if does == answers {
					listener, err := net.Listen("tcp4", address)
					if err != nil {
						return platform.ServiceResult{}, err
					}
					server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						_, _ = io.WriteString(w, `{"ok":true}`)
					})}
					go func() { _ = server.Serve(listener) }()
					t.Cleanup(func() { _ = server.Close() })
				}
				return platform.ServiceResult{}, nil
			}
			var told bytes.Buffer
			cli := CLI{Stdout: io.Discard, Stderr: &told, locale: cliui.English}
			installs, program, left := slices.Contains(tt.want, "list new "+Version), " earlier", []string{kept}
			if installs {
				program, left = " new", nil
			}
			if err := cli.install([]string{"--skip-scan"}); (err == nil) != installs {
				t.Fatal(err)
			}
			if !slices.Equal(steps, tt.want) || bytes.Contains(told.Bytes(), []byte("runs again")) != tt.back {
				t.Fatalf("%q, told %q", steps, told.String())
			}
			if entries, err := os.ReadDir(paths.InstallDir); err != nil || len(entries) != 1 || which(paths.InstalledEXE) != program {
				t.Fatalf("installed %v, %v", entries, err)
			}
			if backups, _ := filepath.Glob(filepath.Join(state, installBackup+"*")); !slices.Equal(backups, left) {
				t.Fatalf("left %v", backups)
			}
		})
	}
}

// Installed again from where it is installed, the program is the one that runs.
// Windows lets nothing take its place, and nothing has to.
func TestRestoreLeavesTheProgramThatStayed(t *testing.T) {
	state := t.TempDir()
	paths := config.Paths{StateDir: state, InstalledEXE: filepath.Join(state, "token-usage")}
	if err := os.WriteFile(paths.InstalledEXE, []byte("earlier"), 0o700); err != nil {
		t.Fatal(err)
	}
	written := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	if err := os.Chtimes(paths.InstalledEXE, written, written); err != nil {
		t.Fatal(err)
	}
	earlier, err := keepProgram(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := earlier.restore(paths); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(paths.InstalledEXE); err != nil || !info.ModTime().Equal(written) {
		t.Errorf("it was written again, %v", err)
	}
}

// What cannot be put back is kept, and the user is told where.
func TestFailedInstallKeepsWhatItCannotPutBack(t *testing.T) {
	state := t.TempDir()
	paths := config.Paths{StateDir: state, InstalledEXE: filepath.Join(state, "bin", "token-usage"), Database: filepath.Join(state, "usage.sqlite")}
	if err := errors.Join(os.Mkdir(filepath.Dir(paths.InstalledEXE), 0o700), os.WriteFile(paths.InstalledEXE, []byte("earlier"), 0o700),
		os.WriteFile(paths.Database, []byte("data"), 0o600)); err != nil {
		t.Fatal(err)
	}
	earlier, err := keepProgram(paths)
	if err != nil {
		t.Fatal(err)
	}
	refused := false
	if earlier.data, err = updater.TakeBackup(earlier.directory, []string{paths.Database}, func(source, destination string) error {
		if refused {
			return errors.New("disk full")
		}
		return copyUpdateFile(source, destination)
	}); err != nil {
		t.Fatal(err)
	}
	refused, earlier.replaced = true, true
	var told bytes.Buffer
	cli := CLI{Stdout: io.Discard, Stderr: &told, locale: cliui.English}
	if cli.bringBack(paths, earlier) || !bytes.Contains(told.Bytes(), []byte("disk full")) || !bytes.Contains(told.Bytes(), []byte(earlier.directory)) {
		t.Fatalf("told %q", told.String())
	}
	if kept, err := os.ReadFile(filepath.Join(earlier.directory, "backup-0")); err != nil || string(kept) != "data" {
		t.Fatalf("kept %q, %v", kept, err)
	}
}
