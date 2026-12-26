// Package fspath compares local paths and reads and replaces files, the same
// way on every platform.
package fspath

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// StripExtended removes the Windows extended-length prefix (\\?\ or \\?\UNC\).
func StripExtended(path string) string {
	lower := strings.ToLower(path)
	if strings.HasPrefix(lower, `\\?\unc\`) {
		return `\\` + path[len(`\\?\UNC\`):]
	}
	if strings.HasPrefix(lower, `\\?\`) {
		return path[len(`\\?\`):]
	}
	return path
}

// Project is the one spelling the folder of a project goes by. Programs name
// the drive of the same Windows folder in upper or lower case.
func Project(path string) string {
	path = StripExtended(path)
	if len(path) > 2 && path[1] == ':' && (path[2] == '\\' || path[2] == '/') {
		return strings.ToUpper(path[:1]) + path[1:]
	}
	return path
}

// CompressedSuffixes are the spellings of what the name of a file that was
// compressed gets, where file names tell upper case from lower.
var CompressedSuffixes = [...]string{".zst", ".ZST"}

// CutCompressed returns the name a file had before it was compressed, and
// whether path is that of a compressed one.
func CutCompressed(path string) (string, bool) {
	for _, suffix := range CompressedSuffixes {
		if name, ok := strings.CutSuffix(path, suffix); ok {
			return name, true
		}
	}
	return path, false
}

// Key is the spelling every form of one path shares: cleaned, without the
// extended-length prefix and, on case-insensitive Windows, lowercased.
func Key(path string) string {
	clean := filepath.Clean(StripExtended(path))
	if os.PathSeparator == '\\' {
		return strings.ToLower(clean)
	}
	return clean
}

// Same reports whether two paths name the same location.
func Same(a, b string) bool { return Key(a) == Key(b) }

// Within reports whether path is somewhere below dir.
func Within(dir, path string) bool {
	return strings.HasPrefix(Key(path), strings.TrimSuffix(Key(dir), string(filepath.Separator))+string(filepath.Separator))
}

// SplitList is the folders a comma-separated setting names, without the blanks.
func SplitList(value string) (paths []string) {
	for _, path := range strings.Split(value, ",") {
		if path = strings.TrimSpace(path); path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

// Executable is the file this process runs, with symbolic links resolved.
func Executable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved, nil
	}
	return path, nil
}

// IsFile reports whether a folder's entry is a regular file or a link to one.
func IsFile(path string, entry fs.DirEntry) bool {
	if entry.Type()&fs.ModeSymlink == 0 {
		return entry.Type().IsRegular()
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Walk is filepath.WalkDir for a folder that can itself be a link to another
// place, which WalkDir would not follow.
func Walk(root string, visit fs.WalkDirFunc) error {
	return filepath.WalkDir(filepath.Clean(root)+string(filepath.Separator), visit)
}
