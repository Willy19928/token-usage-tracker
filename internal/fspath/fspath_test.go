package fspath

import (
	"path/filepath"
	"runtime"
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
