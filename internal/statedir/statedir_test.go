package statedir

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMarkedRequiresTheExactMarker(t *testing.T) {
	dir := t.TempDir()
	if Marked(dir) {
		t.Fatal("a folder without the marker is taken for the service folder")
	}
	if err := os.WriteFile(filepath.Join(dir, markerName), []byte("wrong\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if Marked(dir) {
		t.Fatal("a wrong marker is accepted")
	}
	if err := Mark(dir); err != nil {
		t.Fatal(err)
	}
	if !Marked(dir) {
		t.Fatal("the marker is not recognised")
	}
}

func TestCheckRefusesBroadFolders(t *testing.T) {
	dir := t.TempDir()
	if err := Check(dir); err != nil {
		t.Fatal(err)
	}
	if err := Check(filepath.VolumeName(dir) + string(os.PathSeparator)); err == nil {
		t.Fatal("the file system root is accepted")
	}
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	if err := Check(dir); err == nil {
		t.Fatal("the home folder is accepted")
	}
}
