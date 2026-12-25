package fspath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func onlyFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("content = %q, %v; want %q", data, err, want)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("files left beside it: %v, %v", entries, err)
	}
}

func TestWriteFileCreatesAndReplaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "config.json")
	for _, content := range []string{"one", "two"} {
		if err := WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		onlyFile(t, path, content)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("three"), 0o600); err != nil {
		t.Fatalf("read-only file: %v", err)
	}
	onlyFile(t, path, "three")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o200 == 0 {
		t.Fatalf("mode = %v, %v", info.Mode(), err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("disk error") }

func TestFailedWriteKeepsTheOldFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrom(path, failingReader{}, 0o600); err == nil {
		t.Fatal("no error")
	}
	onlyFile(t, path, "old")
}

// The file is there all the time it is being replaced.
func TestReplacingNeverLeavesAGap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for range 100 {
			if err := WriteFile(path, []byte("content"), 0o600); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			t.Fatal("the file was gone while it was replaced")
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
	}
}

func TestReplaceWaitsForABusyFile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows refuses to replace an open file")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	busy, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	previous := heldWait
	heldWait = 100 * time.Millisecond
	err = WriteFile(path, []byte("new"), 0o600)
	heldWait = previous
	if err == nil {
		busy.Close()
		t.Skip("this Windows version replaces open files")
	}
	onlyFile(t, path, "old")
	go func() { time.Sleep(200 * time.Millisecond); busy.Close() }()
	if err := WriteFile(path, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	onlyFile(t, path, "new")
}

// A file just written can be held, against reading too, while it is looked
// through.
func TestHeldFilesAreWaitedFor(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows refuses a file in use")
	}
	previous := heldWait
	defer func() { heldWait = previous }()
	for _, code := range []syscall.Errno{5, 32, 33} {
		heldWait = time.Minute
		tries := 0
		err := WhileHeld(func() error {
			if tries++; tries < 3 {
				return &os.PathError{Op: "open", Path: "new.exe", Err: code}
			}
			return nil
		})
		if err != nil || tries != 3 {
			t.Fatalf("error %d: %d tries, %v", code, tries, err)
		}
		heldWait = 50 * time.Millisecond
		if err := WhileHeld(func() error { return code }); !errors.Is(err, code) {
			t.Fatalf("error %d held for good: %v", code, err)
		}
	}
	heldWait = time.Minute
	if _, err := OpenHeld(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
}
