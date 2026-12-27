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

	"tokenusage/internal/fspath"
)

const (
	windowsHelperEnvironment   = "TOKEN_USAGE_WINDOWS_PROCESS_HELPER"
	windowsLauncherEnvironment = "TOKEN_USAGE_WINDOWS_LAUNCHER_HELPER"
	windowsStopEnvironment     = "TOKEN_USAGE_WINDOWS_STOP_HELPER"
	windowsConsoleEnvironment  = "TOKEN_USAGE_WINDOWS_CONSOLE_HELPER"
)

// TestMain lets a copy of this program stand in for the service a launcher
// starts: it notes how it was started and ends.
func TestMain(m *testing.M) {
	if os.Getenv(windowsLauncherEnvironment) == "1" {
		started := filepath.Join(os.Getenv("TOKEN_USAGE_HOME"), "started")
		if err := writeReport(started, strings.Join(os.Args[1:], " ")+" "+os.Getenv("LIMITS_TRACKER_DATA")); err != nil {
			os.Exit(1)
		}
		return
	}
	if report := os.Getenv(windowsConsoleEnvironment); report != "" {
		window, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow").Call()
		if err := writeReport(report, fmt.Sprintf("console %t, window %t", OwnsConsole(), window != 0)); err != nil {
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

// writeReport leaves a report whole or not at all for the test that waits for
// it.
func writeReport(path, text string) error {
	if err := os.WriteFile(path+".part", []byte(text), 0o600); err != nil {
		return err
	}
	return fspath.WhileHeld(func() error { return os.Rename(path+".part", path) })
}

func TestWindowsProcessHelper(t *testing.T) {
	if os.Getenv(windowsHelperEnvironment) != "1" {
		return
	}
	if report := os.Getenv(windowsStopEnvironment); report != "" {
		stopped := make(chan struct{})
		OnStopRequest(func() { close(stopped) })
		if err := writeReport(report, "listening"); err != nil {
			t.Fatal(err)
		}
		<-stopped
		if err := writeReport(report, "saved"); err != nil {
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

// waitUntilEnded waits for a program that is not a child of this test to end:
// only then can its file be removed, and the folder it is in.
func waitUntilEnded(t *testing.T, program string) {
	t.Helper()
	waitFor(t, "the program started did not end", func() bool { return os.Remove(program) == nil })
}

// The login launcher of an earlier version is written anew, once, and starts
// the program wherever it is installed, also in a folder named like a variable.
func TestLoginLauncherStartsAnyPath(t *testing.T) {
	dir := filepath.Join(foreignDir(t), "100% %OS% & %")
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
	waitUntilEnded(t, target)
}

// The entry under Installed apps is added only for the program that starts at
// login for the folder, not for another copy that uses it.
func TestStartsAtLogin(t *testing.T) {
	stateDir := t.TempDir()
	installed, other := filepath.Join(stateDir, "bin", "token-usage.exe"), filepath.Join(stateDir, "token-usage.exe")
	command := `"C:\Windows\System32\wscript.exe" //B //Nologo "` + strings.ToUpper(launcherPath(stateDir)) + `"`
	if startsAtLogin(command, installed, stateDir) {
		t.Error("a folder without a launcher starts the program")
	}
	if err := os.WriteFile(launcherPath(stateDir), vbsLauncher(installed, stateDir, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		command, executable string
		want                bool
	}{
		{command, installed, true},
		{command, strings.ToUpper(installed), true},
		{command, other, false},
		{`wscript.exe "` + launcherPath(filepath.Join(stateDir, "other")) + `"`, installed, false},
	} {
		if got := startsAtLogin(c.command, c.executable, stateDir); got != c.want {
			t.Errorf("startsAtLogin(%s, %s) = %v", c.command, c.executable, got)
		}
	}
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

// Windows opens a window for a console program that has no console to share,
// so a service in the background has one, without a window, for what it starts.
func TestDetachedProgramsHaveAConsoleWithoutAWindow(t *testing.T) {
	dir := t.TempDir()
	target, report := filepath.Join(dir, "token-usage.exe"), filepath.Join(dir, "report")
	copyTestProgram(t, target)
	t.Setenv(windowsConsoleEnvironment, report)
	if err := StartDetached(target); err != nil {
		t.Fatal(err)
	}
	var got string
	waitFor(t, "the program did not report its console", func() bool {
		data, _ := os.ReadFile(report)
		got = string(data)
		return got != ""
	})
	if got != "console true, window false" {
		t.Fatal(got)
	}
	waitUntilEnded(t, target)
}

// The update helper finds the service folder, whatever this process was told.
func TestUpdateHelperIsToldTheServiceFolder(t *testing.T) {
	dir, state, other := t.TempDir(), t.TempDir(), t.TempDir()
	target := filepath.Join(dir, "update-helper.exe")
	copyTestProgram(t, target)
	t.Setenv(windowsLauncherEnvironment, "1")
	t.Setenv("LIMITS_TRACKER_DATA", "")
	t.Setenv("TOKEN_USAGE_HOME", other)
	if err := StartUpdateHelper(target, "job.json", state, false); err != nil {
		t.Fatal(err)
	}
	var got string
	waitFor(t, "the helper did not start for the service folder", func() bool {
		data, _ := os.ReadFile(filepath.Join(state, "started"))
		got = string(data)
		return got != ""
	})
	if home := os.Getenv("TOKEN_USAGE_HOME"); got != "_apply-update job.json " || home != other {
		t.Errorf("started with %q; this process now has %q", got, home)
	}
	waitUntilEnded(t, target)
}

// A folder is private when nothing gives anyone else access to it.
func TestPrivateLooksAtEveryKindOfEntry(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	own := "(A;OICI;FA;;;" + user.User.Sid.String() + ")"
	const object = "bf967aba-0de6-11d0-a285-00aa003049e2"
	private := []string{
		"D:P" + own,
		"D:P(D;OICI;FW;;;AN)" + own,
		"D:P(OD;OICI;FW;" + object + ";;AN)" + own,
		"D:P(XD;OICI;FW;;;AN;(Member_of {SID(WD)}))" + own,
	}
	open := []string{
		"D:P" + own + "(A;OICI;FA;;;WD)",
		"D:P" + own + "(OA;OICI;FA;" + object + ";;WD)",
		"D:P" + own + "(XA;OICI;FA;;;WD;(Member_of {SID(WD)}))",
		"D:NO_ACCESS_CONTROL",
	}
	for i, access := range append(private, open...) {
		want := i < len(private)
		descriptor, err := windows.SecurityDescriptorFromString(access)
		if err != nil {
			t.Fatalf("%s: %v", access, err)
		}
		list, _, err := descriptor.DACL()
		if err != nil {
			t.Fatalf("%s: %v", access, err)
		}
		dir := t.TempDir()
		if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, list, nil); err != nil {
			t.Fatalf("%s: %v", access, err)
		}
		if got, err := Private(dir); got != want || err != nil {
			t.Errorf("%s: private = %v, %v; want %v", access, got, err, want)
		}
	}
}

// A service that ends on its own just before it is stopped is stopped.
func TestTerminatingAnEndedProcessIsNoError(t *testing.T) {
	_, command := startWindowsProcessHelper(t)
	pid := uint32(command.Process.Pid)
	held, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"running", "ended, still known", "gone"} {
		if when == "gone" {
			waitForWindowsProcessExit(t, command)
			windows.CloseHandle(held)
		}
		if err := terminateWindowsProcess(pid); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
	}
}

// The program can still be running and its folders in use at first, and
// nothing is left of the removal itself.
func TestRemoveInstalledExecutableAtAnyPath(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMP", temp)
	t.Setenv("TEMP", temp)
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
	var held []*os.File
	for _, path := range []string{target, filepath.Join(stateDir, ".token-usage-state")} {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		held = append(held, file)
	}
	t.Chdir(temp)
	if err := os.Chdir(filepath.Dir(target)); err != nil {
		t.Fatal(err)
	}
	if err := RemoveInstalledExecutable(target, stateDir, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(temp); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	for _, file := range held {
		file.Close()
	}
	waitFor(t, "the installed program or its folder is still there", func() bool {
		left, err := os.ReadDir(dir)
		return err == nil && len(left) == 0
	})
	if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
		t.Fatalf("left in the temporary folder: %v, %v", left, err)
	}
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

// The tools of Windows are named by their place in it, never looked up.
func TestWindowsToolsAreNamedInFull(t *testing.T) {
	for root, folder := range map[string]string{"": `C:\Windows`, `D:\Win`: `D:\Win`} {
		t.Setenv("SystemRoot", root)
		if got, want := system32("whoami.exe"), folder+`\System32\whoami.exe`; got != want {
			t.Errorf("system32 = %q, want %q", got, want)
		}
		command, err := directoryCommand(`E:\updates`)
		if want := folder + `\explorer.exe`; err != nil || command.Path != want || command.Args[1] != `E:\updates` {
			t.Errorf("folder opened with %q %q, %v; want %q", command.Path, command.Args, err, want)
		}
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
