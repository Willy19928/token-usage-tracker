package app

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"tokenusage/internal/config"
	"tokenusage/internal/updater"
)

// stageJob lays out a run folder the way the server does and returns the job
// path and the helper inside it.
func stageJob(t *testing.T, stateDir, realStateDir string, job updateJob) (string, string) {
	t.Helper()
	run := filepath.Join(realStateDir, ".token-usage-updates", "run-test")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(run, "update-helper")
	if runtime.GOOS == "windows" {
		helper += ".exe"
	}
	if err := os.WriteFile(helper, []byte("program bytes"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stateDir, ".token-usage-updates", "run-test", "job.json")
	if err := updater.WriteJSON(path, job); err != nil {
		t.Fatal(err)
	}
	return path, helper
}

func readResult(t *testing.T, stateDir string) updater.Result {
	t.Helper()
	var result updater.Result
	data, err := os.ReadFile(updater.ResultPath(stateDir))
	if err != nil {
		t.Fatalf("no result recorded: %v", err)
	}
	if err = json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func withVersion(t *testing.T, version string) {
	t.Helper()
	previous := Version
	Version = version
	t.Cleanup(func() { Version = previous })
}

// A state folder reached through a symlink (common on Linux) gives the job a
// different path from the helper's own, which the system reports resolved.
// Every rejection after the job is read must still be recorded, or the
// dashboard keeps showing "installing".
func TestUpdateHelperAcceptsASymlinkedStateFolderAndRecordsRejection(t *testing.T) {
	withVersion(t, "2.4.1")
	root := t.TempDir()
	real := filepath.Join(root, "real")
	link := filepath.Join(root, "link")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		// Windows allows symlinks only with a privilege; a junction needs none.
		if runtime.GOOS != "windows" || exec.Command("cmd", "/c", "mklink", "/J", link, real).Run() != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	path, helper := stageJob(t, link, real, updateJob{Version: "2.4.0"})
	paths := config.Paths{StateDir: link, InstalledEXE: filepath.Join(link, "bin", "token-usage")}
	err := applyJob(paths, path, helper)
	if err == nil || !strings.Contains(err.Error(), "只能更新到較新的穩定版") {
		t.Fatalf("err = %v", err)
	}
	if result := readResult(t, link); result.Phase != "failed" || result.Target != "2.4.0" || result.Error != err.Error() {
		t.Fatalf("result = %+v", result)
	}
}

// A portable copy may keep the release asset's name. The server allowed the
// install because it runs as that file, so the helper must accept it too,
// and record a failure for a target that is not the program it came from.
func TestUpdateHelperTargetsTheProgramItWasCopiedFrom(t *testing.T) {
	withVersion(t, "2.4.1")
	for _, tc := range []struct {
		name, content, want string
	}{
		// The bad digest stops the transaction before anything is touched.
		{"renamed portable copy", "program bytes", "更新檔的 SHA256 校驗不符"},
		{"another program", "other bytes", "更新目標不是本程式"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			state := filepath.Join(root, "Token Usage", "data")
			target := filepath.Join(root, "Token Usage", "token-usage-windows-amd64.exe")
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte(tc.content), 0o700); err != nil {
				t.Fatal(err)
			}
			path, helper := stageJob(t, state, state, updateJob{Version: "2.5.0", Digest: strings.Repeat("0", 64), Executable: target})
			candidate := filepath.Join(filepath.Dir(path), "candidate")
			if runtime.GOOS == "windows" {
				candidate += ".exe"
			}
			if err := os.WriteFile(candidate, []byte("new"), 0o700); err != nil {
				t.Fatal(err)
			}
			paths := config.Paths{StateDir: state, InstalledEXE: filepath.Join(state, "bin", "token-usage.exe")}
			err := applyJob(paths, path, helper)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if result := readResult(t, state); result.Phase != "failed" || result.Target != "2.5.0" || result.Error != err.Error() {
				t.Fatalf("result = %+v", result)
			}
			if data, _ := os.ReadFile(target); string(data) != tc.content {
				t.Fatal("target changed")
			}
		})
	}
}
