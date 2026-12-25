//go:build windows

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const (
	windowsHelperEnvironment   = "TOKEN_USAGE_WINDOWS_PROCESS_HELPER"
	windowsLauncherEnvironment = "TOKEN_USAGE_WINDOWS_LAUNCHER_HELPER"
	windowsStopEnvironment     = "TOKEN_USAGE_WINDOWS_STOP_HELPER"
)

// TestMain lets a copy of this program stand in for the service a launcher
// starts: it notes how it was started and ends.
func TestMain(m *testing.M) {
	if os.Getenv(windowsLauncherEnvironment) == "1" {
		started := filepath.Join(os.Getenv("TOKEN_USAGE_HOME"), "started")
		if err := os.WriteFile(started, []byte(strings.Join(os.Args[1:], " ")+" "+os.Getenv("LIMITS_TRACKER_DATA")), 0o600); err != nil {
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestWindowsProcessHelper(t *testing.T) {
	if os.Getenv(windowsHelperEnvironment) != "1" {
		return
	}
	if report := os.Getenv(windowsStopEnvironment); report != "" {
		stopped := make(chan struct{})
		OnStopRequest(func() { close(stopped) })
		if err := os.WriteFile(report, []byte("listening"), 0o600); err != nil {
			t.Fatal(err)
		}
		<-stopped
		if err := os.WriteFile(report, []byte("saved"), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestStopWindowsExecutableFindsProcessWithoutPIDFile(t *testing.T) {
	target, command := startWindowsProcessHelper(t)
	waitForWindowsProcessPath(t, command.Process.Pid, target)

	if err := stopWindowsExecutable(target); err != nil {
		t.Fatal(err)
	}
	waitForWindowsProcessExit(t, command)
}

func TestStopWindowsExecutableDoesNotStopSameNameAtAnotherPath(t *testing.T) {
	target, targetCommand := startWindowsProcessHelper(t)
	otherTarget, otherCommand := startWindowsProcessHelper(t)
	waitForWindowsProcessPath(t, targetCommand.Process.Pid, target)
	waitForWindowsProcessPath(t, otherCommand.Process.Pid, otherTarget)

	if err := stopWindowsExecutable(target); err != nil {
		t.Fatal(err)
	}
	waitForWindowsProcessExit(t, targetCommand)
	if path, err := windowsProcessExecutable(uint32(otherCommand.Process.Pid)); err != nil ||
		!strings.EqualFold(filepath.Clean(path), filepath.Clean(otherTarget)) {
		t.Fatalf("same-name process at another path was stopped: path=%q err=%v", path, err)
	}
	if err := stopWindowsExecutable(otherTarget); err != nil {
		t.Fatal(err)
	}
	waitForWindowsProcessExit(t, otherCommand)
}

func TestUninstallServicePreservesMetadataWhenStopFails(t *testing.T) {
	target, command := startWindowsProcessHelper(t)
	waitForWindowsProcessPath(t, command.Process.Pid, target)
	stateDir := t.TempDir()
	pidPath := filepath.Join(stateDir, "token-usage.pid")
	launcher := launcherPath(stateDir)
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", command.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, []byte("test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	originalTerminate := terminateWindowsProcessByPID
	terminateWindowsProcessByPID = func(uint32) error { return windows.ERROR_ACCESS_DENIED }
	err := UninstallService(target, stateDir)
	terminateWindowsProcessByPID = originalTerminate
	if err == nil || !strings.Contains(err.Error(), "以系統管理員身分執行") {
		t.Fatalf("expected actionable access error, got %v", err)
	}
	for _, path := range []string{pidPath, launcher} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("metadata %s was removed after stop failure: %v", path, statErr)
		}
	}
	if err := stopWindowsExecutable(target); err != nil {
		t.Fatal(err)
	}
	waitForWindowsProcessExit(t, command)
}

// foreignDir is a folder whose name no single system code page can spell.
func foreignDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "測試 é ж")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatal(what)
}

// The login launcher of an earlier version is written anew, once, and starts
// the program wherever it is installed.
func TestLoginLauncherStartsAnyPath(t *testing.T) {
	dir := foreignDir(t)
	stateDir, target := filepath.Join(dir, "state"), filepath.Join(dir, "token-usage.exe")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	copyTestProgram(t, target)
	if err := syncLauncher(target, stateDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(launcherPath(stateDir)); !os.IsNotExist(err) {
		t.Fatalf("a launcher was added where there was none: %v", err)
	}
	earlier := `shell.Environment("Process")("LIMITS_TRACKER_DATA") = "` + dir + `"` + "\r\n" +
		`shell.Run Chr(34) & "` + target + `" & Chr(34) & " daemon", 0, False` + "\r\n"
	if err := os.WriteFile(launcherPath(stateDir), []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syncLauncher(filepath.Join(dir, "other.exe"), stateDir); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(launcherPath(stateDir)); string(data) != earlier {
		t.Fatal("the launcher of another copy was changed")
	}
	if err := syncLauncher(target, stateDir); err != nil {
		t.Fatal(err)
	}
	if got, ok := ServiceExecutable(stateDir); !ok || got != target {
		t.Fatalf("launcher starts %q, %v", got, ok)
	}
	command := exec.Command(system32("wscript.exe"), "//B", "//Nologo", launcherPath(stateDir))
	command.Env = append(os.Environ(), windowsLauncherEnvironment+"=1")
	if err := command.Run(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the launcher did not start the program for its folder", func() bool {
		data, _ := os.ReadFile(filepath.Join(stateDir, "started"))
		return string(data) == "daemon "+dir
	})
}

// The launcher carries the settings only this shell has; Windows gives the
// service the saved ones.
func TestUnsavedSettingsAreTheShellsOwn(t *testing.T) {
	for _, name := range serviceSettings {
		t.Setenv(name, "")
	}
	if got := unsavedSettings(); len(got) != 0 {
		t.Fatalf("no settings = %q", got)
	}
	only := t.TempDir()
	t.Setenv("LIMITS_TRACKER_DATA", only)
	if got := unsavedSettings(); len(got) != 1 || got[0] != "LIMITS_TRACKER_DATA="+only {
		t.Fatalf("settings = %q", got)
	}
}

func TestRemoveInstalledExecutableAtAnyPath(t *testing.T) {
	dir := foreignDir(t)
	target := filepath.Join(dir, "token-usage", "token-usage.exe")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "100% & state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		target: "program", filepath.Join(stateDir, ".token-usage-state"): "token-usage-state-v1\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveInstalledExecutable(target, stateDir, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the installed program or its folder is still there", func() bool {
		left, err := os.ReadDir(dir)
		return err == nil && len(left) == 0
	})
}

func copyTestProgram(t *testing.T, target string) {
	t.Helper()
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0o700); err != nil {
		t.Fatal(err)
	}
}

func startWindowsProcessHelper(t *testing.T) (string, *exec.Cmd) {
	t.Helper()
	target := filepath.Join(t.TempDir(), "token-usage.exe")
	copyTestProgram(t, target)
	command := exec.Command(target, "-test.run=^TestWindowsProcessHelper$")
	command.Env = append(os.Environ(), windowsHelperEnvironment+"=1")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_, _ = command.Process.Wait()
	})
	return target, command
}

func waitForWindowsProcessPath(t *testing.T, pid int, target string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		path, err := windowsProcessExecutable(uint32(pid))
		if err == nil && strings.EqualFold(filepath.Clean(path), filepath.Clean(target)) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("helper process %d did not expose target path %s", pid, target)
}

func waitForWindowsProcessExit(t *testing.T, command *exec.Cmd) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			t.Fatalf("wait for helper process: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("helper process did not exit")
	}
}

func TestSystem32FallsBackToWindowsFolder(t *testing.T) {
	t.Setenv("SystemRoot", "")
	if got, want := system32("whoami.exe"), `C:\Windows\System32\whoami.exe`; got != want {
		t.Fatalf("system32 = %q, want %q", got, want)
	}
}

// A service that listens is asked to end and finishes what it is at.
func TestStopAsksTheServiceToEnd(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report")
	t.Setenv(windowsStopEnvironment, report)
	target, command := startWindowsProcessHelper(t)
	reported := func(want string) bool {
		data, _ := os.ReadFile(report)
		return string(data) == want
	}
	waitFor(t, "the helper does not listen", func() bool { return reported("listening") })
	original := terminateWindowsProcessByPID
	terminateWindowsProcessByPID = func(uint32) error { return errors.New("terminated") }
	defer func() { terminateWindowsProcessByPID = original }()
	if err := stopWindowsExecutable(target); err != nil {
		t.Fatal(err)
	}
	if !reported("saved") {
		t.Fatal("stopping returned before the service had ended")
	}
	waitForWindowsProcessExit(t, command)
}
