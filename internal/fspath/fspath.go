// Package fspath compares local paths, names SQLite files as URIs and
// replaces files, the same way on every platform.
package fspath

import (
	"net/url"
	"os"
	"path/filepath"
	"runtime"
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

// SplitList is the folders a comma-separated setting names, without the blanks.
func SplitList(value string) (paths []string) {
	for _, path := range strings.Split(value, ",") {
		if path = strings.TrimSpace(path); path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

// SQLiteURI names a database file as a file: URI with the given query,
// including drive-letter and UNC paths on Windows.
func SQLiteURI(path, rawQuery string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	normalized := filepath.ToSlash(path)
	if runtime.GOOS == "windows" && strings.HasPrefix(normalized, "//") {
		parts := strings.SplitN(strings.TrimPrefix(normalized, "//"), "/", 2)
		value := &url.URL{Scheme: "file", Host: parts[0], RawQuery: rawQuery}
		if len(parts) == 2 {
			value.Path = "/" + parts[1]
		}
		return value.String()
	}
	if runtime.GOOS == "windows" && len(normalized) >= 2 && normalized[1] == ':' {
		normalized = "/" + normalized
	}
	return (&url.URL{Scheme: "file", Path: normalized, RawQuery: rawQuery}).String()
}
