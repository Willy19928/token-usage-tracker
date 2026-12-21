package fspath

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// WriteFile replaces path with data in one step: a reader finds the old
// content or the new, and an interruption leaves the old in place.
func WriteFile(path string, data []byte, mode os.FileMode) error {
	return WriteFrom(path, bytes.NewReader(data), mode)
}

// WriteFrom is WriteFile for content that is read as it is written.
func WriteFrom(path string, source io.Reader, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".token-usage-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = io.Copy(temp, source)
	err = errors.Join(err, temp.Chmod(mode), temp.Sync(), temp.Close())
	if err != nil {
		return err
	}
	return replace(temp.Name(), path)
}

// replaceWait is how long a file another program holds open is waited for.
var replaceWait = 3 * time.Second

// replace renames temp over path. Windows refuses that while another program
// has path open, which usually lasts a moment, and for a read-only file.
func replace(temp, path string) error {
	deadline := time.Now().Add(replaceWait)
	for {
		err := os.Rename(temp, path)
		if err == nil || runtime.GOOS != "windows" || time.Now().After(deadline) {
			return err
		}
		if info, statErr := os.Stat(path); statErr == nil && info.Mode().Perm()&0o200 == 0 {
			_ = os.Chmod(path, 0o600)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
