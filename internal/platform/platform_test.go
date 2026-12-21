package platform

import (
	"os"
	"path/filepath"
	"testing"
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

func TestValidatePurgeStateDirRequiresExactMarker(t *testing.T) {
	dir := t.TempDir()
	if err := ValidatePurgeStateDir(dir); err == nil {
		t.Fatal("expected missing marker rejection")
	}
	if err := os.WriteFile(filepath.Join(dir, ".token-usage-state"), []byte("wrong\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePurgeStateDir(dir); err == nil {
		t.Fatal("expected invalid marker rejection")
	}
	if err := os.WriteFile(filepath.Join(dir, ".token-usage-state"), []byte("token-usage-state-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePurgeStateDir(dir); err != nil {
		t.Fatal(err)
	}
}

func TestValidatePurgeStateDirRejectsBroadDirectories(t *testing.T) {
	root := filepath.Clean(filepath.VolumeName(t.TempDir()) + string(os.PathSeparator))
	if err := ValidatePurgeStateDir(root); err == nil {
		t.Fatal("expected filesystem root rejection")
	}
	if home, err := os.UserHomeDir(); err == nil {
		if err := ValidatePurgeStateDir(home); err == nil {
			t.Fatal("expected user home rejection")
		}
	}
}
