package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// startNamed runs a copy of sleep under name and records it as the service of
// stateDir.
func startNamed(t *testing.T, stateDir, name string) (executable string, done chan struct{}) {
	t.Helper()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip(err)
	}
	data, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	executable = filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(executable, data, 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "60")
	if err := command.Start(); err != nil {
		t.Skip(err)
	}
	done = make(chan struct{})
	go func() { _ = command.Wait(); close(done) }()
	t.Cleanup(func() { _ = command.Process.Kill(); <-done })
	if err := os.WriteFile(filepath.Join(stateDir, "token-usage.pid"), []byte(strconv.Itoa(command.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	return executable, done
}

func ended(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the service still runs")
	}
}

func TestStopForUpdateThroughASymlink(t *testing.T) {
	state := t.TempDir()
	executable, done := startNamed(t, state, "token-usage")
	link := filepath.Join(t.TempDir(), "token-usage")
	if err := os.Symlink(executable, link); err != nil {
		t.Fatal(err)
	}
	if err := StopForUpdate("/bin/other", state, false); err == nil {
		t.Fatal("stopped a process that runs something else")
	}
	if err := StopForUpdate(link, state, false); err != nil {
		t.Fatal(err)
	}
	ended(t, done)
}

// The installed program may have any name; what runs under another one, which
// took over the recorded PID, is left alone.
func TestUninstallStopsAServiceOfAnyName(t *testing.T) {
	state, others := t.TempDir(), t.TempDir()
	executable, done := startNamed(t, state, "my-usage")
	_, other := startNamed(t, others, "my-usage")
	t.Setenv("PATH", "") // no systemctl: the test has no part in real services
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := UninstallService(executable, state); err != nil {
		t.Fatal(err)
	}
	ended(t, done)
	if err := UninstallService(executable, others); err != nil {
		t.Fatal(err)
	}
	select {
	case <-other:
		t.Fatal("stopped another program")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestStopFindsAServiceWhoseFileWasReplaced(t *testing.T) {
	state := t.TempDir()
	executable, done := startNamed(t, state, "token-usage")
	if err := os.Remove(executable); err != nil {
		t.Fatal(err)
	}
	pid, _ := ReadPID(state)
	if running, live := runningExecutable(pid); !live || running != executable {
		t.Fatalf("running %q, %v; want %q", running, live, executable)
	}
	if err := StopForUpdate(executable, state, false); err != nil {
		t.Fatal(err)
	}
	ended(t, done)
}
