package platform

import (
	"os"
	"path/filepath"
	"testing"

	"tokenusage/internal/statedir"
)

// A service that ends removes its own record, not that of the service that
// took its place.
func TestWritePIDRemovesOnlyItsOwnRecord(t *testing.T) {
	dir := t.TempDir()
	remove, err := WritePID(dir)
	if err != nil {
		t.Fatal(err)
	}
	if pid, err := ReadPID(dir); err != nil || pid != os.Getpid() {
		t.Fatalf("recorded PID = %d, %v", pid, err)
	}
	path := filepath.Join(dir, "token-usage.pid")
	if err := os.WriteFile(path, []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remove()
	if pid, err := ReadPID(dir); err != nil || pid != 4242 {
		t.Fatalf("the later service's record = %d, %v", pid, err)
	}
	if remove, err = WritePID(dir); err != nil {
		t.Fatal(err)
	}
	remove()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("own record left: %v", err)
	}
}

func TestProcessRunsExecutableComparesTheProgram(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "token-usage")
	if !ProcessRunsExecutable(os.Getpid(), other, self) {
		t.Error("this program is not recognised")
	}
	if ProcessRunsExecutable(os.Getpid(), other, "") || ProcessRunsExecutable(0, self) {
		t.Error("another program, or no process, is taken for the service")
	}
}

// Uninstall removes only this program, and a whole folder only when it is
// marked as the service folder.
func TestCheckRemoval(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "token-usage")
	if err := checkRemoval(program, dir, false); err != nil {
		t.Fatal(err)
	}
	if err := checkRemoval(filepath.Join(dir, "other"), dir, false); err == nil {
		t.Fatal("another program is removed")
	}
	if err := checkRemoval(program, dir, true); err == nil {
		t.Fatal("a folder without the marker is removed")
	}
	if err := statedir.Mark(dir); err != nil {
		t.Fatal(err)
	}
	if err := checkRemoval(program, dir, true); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := statedir.Mark(home); err != nil {
		t.Fatal(err)
	}
	if err := checkRemoval(program, home, true); err == nil {
		t.Fatal("the home folder is removed")
	}
}

func TestPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if private, err := Private(dir); err != nil || private {
		t.Fatalf("a common folder: private=%v, %v", private, err)
	}
	if err := LockDown(dir); err != nil {
		t.Fatal(err)
	}
	if private, err := Private(dir); err != nil || !private {
		t.Fatalf("after LockDown: private=%v, %v", private, err)
	}
	if _, err := Private(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("a missing folder passed")
	}
}
