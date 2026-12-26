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

func TestProjectHasOneSpellingOfItsDrive(t *testing.T) {
	for path, want := range map[string]string{
		`c:\Work`: `C:\Work`, `C:\Work`: `C:\Work`, `\\?\d:\Work`: `D:\Work`, `c:/work`: `C:/work`,
		`/home/me`: `/home/me`, `c:`: `c:`, `a:b`: `a:b`, `\\server\share`: `\\server\share`, "": "",
	} {
		if got := Project(path); got != want {
			t.Errorf("Project(%q) = %q, want %q", path, got, want)
		}
	}
}
