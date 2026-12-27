package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

const helperEnvironment = "TOKEN_USAGE_SERVICE_HELPER"

// TestMain lets a copy of this program stand in for a service: it runs until
// it is stopped.
func TestMain(m *testing.M) {
	if os.Getenv(helperEnvironment) == "1" {
		time.Sleep(time.Minute)
		return
	}
	os.Exit(m.Run())
}

// startNamed runs a copy of this program under name and records it as the
// service of stateDir.
func startNamed(t *testing.T, stateDir, name string) (executable string, done chan struct{}) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	executable = filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(executable, data, 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable)
	command.Env = append(os.Environ(), helperEnvironment+"=1")
	if err := command.Start(); err != nil {
		t.Fatal(err)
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

// The unit goes only once the service has ended: one that does not stop is
// left as it was installed.
func TestUninstallStopsTheServiceBeforeItsUnitGoes(t *testing.T) {
	state, tools, home := t.TempDir(), t.TempDir(), t.TempDir()
	executable, done := startNamed(t, state, "token-usage")
	pid, _ := ReadPID(state)
	calls := filepath.Join(tools, "calls")
	script := fmt.Sprintf("#!/bin/sh\nif [ -e /proc/%d/exe ]; then runs=' while it runs'; fi\necho \"$2$runs\" >> '%s'\n", pid, calls)
	unit := filepath.Join(home, "systemd", "user", "token-usage.service")
	if err := errors.Join(os.WriteFile(filepath.Join(tools, "systemctl"), []byte(script), 0o700),
		os.MkdirAll(filepath.Dir(unit), 0o700), os.WriteFile(unit, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools)
	t.Setenv("XDG_CONFIG_HOME", home)
	if err := UninstallService(executable, state); err != nil {
		t.Fatal(err)
	}
	ended(t, done)
	if got, _ := os.ReadFile(calls); string(got) != "stop while it runs\ndisable\ndaemon-reload\n" {
		t.Fatalf("called %q", got)
	}
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatal("the unit is still there", err)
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
