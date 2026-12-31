package fspath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"tokenusage/internal/fspath/heldtest"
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

// A copy is written once, however long the source, what is there or the new
// file is held, and leaves nothing beside it.
func TestCopyWaitsForHeldFilesAndIsWrittenOnce(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows refuses a file in use")
	}
	previous := heldWait
	defer func() { heldWait = previous }()
	files := func(t *testing.T) (source, path string) {
		source, path = filepath.Join(t.TempDir(), "source"), filepath.Join(t.TempDir(), "program")
		if err := errors.Join(os.WriteFile(source, []byte("new"), 0o600), os.WriteFile(path, []byte("old"), 0o600)); err != nil {
			t.Fatal(err)
		}
		return source, path
	}
	// written waits for the new file to be there, and returns all there are.
	written := func(path string, done <-chan error) (temps []string) {
		for len(temps) == 0 && len(done) == 0 {
			temps, _ = filepath.Glob(filepath.Join(filepath.Dir(path), ".token-usage-*"))
			time.Sleep(time.Millisecond)
		}
		return temps
	}
	copying := func(source, path string, wait time.Duration) <-chan error {
		done := make(chan error, 1)
		go func() { done <- CopyFile(source, path, 0o700, wait) }()
		return done
	}

	t.Run("long enough", func(t *testing.T) {
		heldWait = time.Millisecond // Only the wait asked for is long enough.
		source, path := files(t)
		releaseSource, releasePath := heldtest.Hold(t, source), heldtest.Hold(t, path)
		done := copying(source, path, time.Minute)
		time.Sleep(50 * time.Millisecond)
		if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 || len(done) != 0 {
			t.Errorf("it did not wait for the source: %v, %v", entries, err)
		}
		releaseSource()
		first := written(path, done)
		time.Sleep(50 * time.Millisecond)
		if again := written(path, done); len(first) != 1 || !slices.Equal(first, again) {
			t.Errorf("the new file was %v, then %v", first, again)
		}
		releasePath()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		onlyFile(t, path, "new")
	})
	t.Run("too short", func(t *testing.T) {
		heldWait = time.Minute // What holds the new file past the wait is waited for to remove it.
		source, path := files(t)
		release := heldtest.Hold(t, path)
		const wait = 200 * time.Millisecond
		done := copying(source, path, wait)
		if temps := written(path, done); len(temps) == 1 {
			if file, err := os.Open(temps[0]); err == nil {
				time.AfterFunc(2*wait, func() { file.Close() })
			}
		}
		if err := <-done; err == nil {
			t.Error("it replaced a file that is held")
		}
		release()
		onlyFile(t, path, "old")
	})
}

// A read-only file that cannot be replaced stays read-only.
func TestReadOnlyFileThatStays(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows refuses to replace one")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("old"), 0o400); err != nil {
		t.Fatal(err)
	}
	release := heldtest.Hold(t, path)
	err := writeFrom(path, strings.NewReader("new"), 0o600, time.Now())
	release()
	if err == nil {
		t.Error("it replaced a file that is held")
	}
	onlyFile(t, path, "old")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o200 != 0 {
		t.Errorf("mode = %v, %v", info.Mode(), err)
	}
}
