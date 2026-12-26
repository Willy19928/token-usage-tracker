// Package heldtest lets a test keep a file from being read, as another program
// can.
package heldtest

import (
	"testing"

	"golang.org/x/sys/windows"
)

// Hold keeps a file from being opened until the function it returns is called.
func Hold(t *testing.T, path string) (release func()) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { windows.CloseHandle(handle) }
}
