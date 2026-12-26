//go:build !windows

// Package heldtest lets a test keep a file from being read, as another program
// can.
package heldtest

import (
	"os"
	"testing"
)

// Hold keeps a file from being opened until the function it returns is called.
func Hold(t *testing.T, path string) (release func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can read every file")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Chmod(path, info.Mode().Perm()) }
}
