package fspath

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// ReadJSON reads a JSON file that people or other programs write too: some
// editors start it with a UTF-8 byte order mark, which is no JSON.
func ReadJSON(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(bytes.TrimPrefix(data, []byte("\ufeff")), out)
}

// WriteFile replaces path with data in one step: a reader finds the old
// content or the new, and an interruption leaves the old in place.
func WriteFile(path string, data []byte, mode os.FileMode) error {
	return WriteFrom(path, bytes.NewReader(data), mode)
}

// WriteFrom is WriteFile for content that is read as it is written.
func WriteFrom(path string, source io.Reader, mode os.FileMode) error {
	return writeFrom(path, source, mode, time.Now().Add(heldWait))
}

// CopyFile replaces destination with source in one step, and waits altogether
// so long for the files that other programs hold. What is written is written
// once: a new file would only be looked through anew.
func CopyFile(source, destination string, mode os.FileMode, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	in, err := openHeld(deadline, source)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeFrom(destination, in, mode, deadline)
}

func writeFrom(path string, source io.Reader, mode os.FileMode, deadline time.Time) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".token-usage-*")
	if err != nil {
		return err
	}
	// What held it until the deadline can be done with it a moment later.
	defer func() {
		_ = whileHeld(later(deadline, time.Now().Add(heldWait)), func() error { return os.Remove(temp.Name()) })
	}()
	_, err = io.Copy(temp, source)
	err = errors.Join(err, temp.Chmod(mode), temp.Sync(), temp.Close())
	if err != nil {
		return err
	}
	return replace(temp.Name(), path, deadline)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// replace renames temp over path, also over a read-only file, which Windows
// refuses. One that cannot be replaced stays read-only.
func replace(temp, path string, deadline time.Time) error {
	var readOnly os.FileInfo
	err := whileHeld(deadline, func() error {
		err := os.Rename(temp, path)
		if !held(err) || readOnly != nil {
			return err
		}
		info, statErr := os.Stat(path)
		if statErr != nil || info.Mode().Perm()&0o200 != 0 || os.Chmod(path, 0o600) != nil {
			return err
		}
		readOnly = info
		return os.Rename(temp, path)
	})
	if err != nil && readOnly != nil {
		_ = os.Chmod(path, readOnly.Mode().Perm())
	}
	return err
}

// heldWait is how long a file another program holds is waited for.
var heldWait = 5 * time.Second

// WhileHeld runs action again while Windows refuses it a file that another
// program holds: one that was just written is often looked through first, for a
// moment.
func WhileHeld(action func() error) error { return WhileHeldFor(heldWait, action) }

// WhileHeldFor is WhileHeld with a wait of its own.
func WhileHeldFor(wait time.Duration, action func() error) error {
	return whileHeld(time.Now().Add(wait), action)
}

func whileHeld(deadline time.Time, action func() error) error {
	for {
		err := action()
		if !held(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// held reports whether an error is how Windows refuses a file in use.
func held(err error) bool {
	const accessDenied, sharingViolation, lockViolation = syscall.Errno(5), syscall.Errno(32), syscall.Errno(33)
	return runtime.GOOS == "windows" &&
		(errors.Is(err, accessDenied) || errors.Is(err, sharingViolation) || errors.Is(err, lockViolation))
}

// OpenHeld opens a file for reading, one another program holds once it can.
func OpenHeld(path string) (*os.File, error) { return openHeld(time.Now().Add(heldWait), path) }

// briefWait is how long is waited for one of many files, which are looked at
// again later anyway.
const briefWait = 500 * time.Millisecond

// OpenBriefly is OpenHeld for one of many files that are read again and again:
// it does not wait long for each.
func OpenBriefly(path string) (*os.File, error) { return openHeld(time.Now().Add(briefWait), path) }

func openHeld(deadline time.Time, path string) (file *os.File, err error) {
	err = whileHeld(deadline, func() error {
		file, err = os.Open(path)
		return err
	})
	return file, err
}
