// Package statedir tells the program's own service folder, which uninstall
// may delete whole, from every other folder.
package statedir

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"tokenusage/internal/fspath"
)

const (
	markerName = ".token-usage-state"
	marker     = "token-usage-state-v1"
)

// Check refuses a folder that holds far more than this program's files.
func Check(dir string) error {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if fspath.Same(absolute, filepath.VolumeName(absolute)+string(os.PathSeparator)) {
		return errors.New("服務資料夾不能是檔案系統根目錄")
	}
	if home, err := os.UserHomeDir(); err == nil && fspath.Same(absolute, home) {
		return errors.New("服務資料夾不能是使用者主目錄")
	}
	return nil
}

// Mark records dir as the service folder.
func Mark(dir string) error {
	return fspath.WriteFile(filepath.Join(dir, markerName), []byte(marker+"\n"), 0o600)
}

// Marked reports whether dir was recorded as the service folder.
func Marked(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, markerName))
	return err == nil && strings.TrimSpace(string(data)) == marker
}
