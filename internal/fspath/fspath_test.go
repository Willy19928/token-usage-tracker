package fspath

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSameIgnoresSpellingDifferences(t *testing.T) {
	dir := t.TempDir()
	if !Same(dir, filepath.Join(dir, "x", "..")) {
		t.Fatal("cleaned paths differ")
	}
	if Same(dir, filepath.Join(dir, "x")) {
		t.Fatal("different paths are the same")
	}
	if runtime.GOOS == "windows" {
		if !Same(`C:\Data\Home`, `\\?\c:\data\home`) {
			t.Fatal("extended-length or case spelling differs")
		}
		if got := StripExtended(`\\?\UNC\server\share\x`); got != `\\server\share\x` {
			t.Fatalf("StripExtended = %q", got)
		}
	}
}

func TestSQLiteURI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a b", "usage.sqlite")
	got := SQLiteURI(path, "mode=ro")
	if !strings.HasPrefix(got, "file:") || !strings.HasSuffix(got, "usage.sqlite?mode=ro") || !strings.Contains(got, "a%20b") {
		t.Fatalf("SQLiteURI = %q", got)
	}
	if runtime.GOOS == "windows" {
		if got := SQLiteURI(`\\server\share\usage.sqlite`, ""); got != "file://server/share/usage.sqlite" {
			t.Fatalf("UNC SQLiteURI = %q", got)
		}
	}
}
