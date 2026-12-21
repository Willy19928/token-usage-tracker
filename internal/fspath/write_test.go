package fspath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
	previous := replaceWait
	replaceWait = 100 * time.Millisecond
	err = WriteFile(path, []byte("new"), 0o600)
	replaceWait = previous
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
