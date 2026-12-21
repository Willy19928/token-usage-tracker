package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"tokenusage/internal/fspath"
)

type ServiceResult struct {
	Warning string
	Detail  string
}

// serviceSettings are the documented settings a background service needs from
// the shell that installs it. TOKEN_USAGE_HOME is written by every launcher.
var serviceSettings = []string{
	"CODEX_HOME", "TOKEN_USAGE_TIMEZONE", "TZ",
	"CLAUDE_CONFIG_DIR", "CLAUDE_TRACKER_DATA",
	"ANTIGRAVITY_TRACKER_HOME", "ANTIGRAVITY_TRACKER_DATA",
	"LIMITS_TRACKER_DATA",
}

// serviceEnvironment lists the settings of the installing shell that the
// background service, started without that shell, still needs.
func serviceEnvironment() []string {
	var out []string
	for _, name := range serviceSettings {
		if value := os.Getenv(name); value != "" && !strings.ContainsAny(value, "\x00\r\n") {
			out = append(out, name+"="+value)
		}
	}
	return out
}

// WritePID records this process as the service of stateDir. The function it
// returns withdraws that, unless a later service has taken its place.
func WritePID(stateDir string) (func(), error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(stateDir, "token-usage.pid")
	if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		return nil, err
	}
	return func() {
		if pid, err := readPIDFile(path); err == nil && pid == os.Getpid() {
			_ = os.Remove(path)
		}
	}, nil
}

func ReadPID(stateDir string) (int, error) {
	return readPIDFile(filepath.Join(stateDir, "token-usage.pid"))
}

func readPIDFile(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("無效 PID 檔案")
	}
	return pid, nil
}

func ValidatePurgeStateDir(stateDir string) error {
	absolute, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	clean := filepath.Clean(absolute)
	root := filepath.VolumeName(clean) + string(os.PathSeparator)
	if fspath.Same(clean, root) {
		return fmt.Errorf("拒絕 purge：服務資料夾不能是檔案系統根目錄")
	}
	if home, homeErr := os.UserHomeDir(); homeErr == nil && fspath.Same(clean, home) {
		return fmt.Errorf("拒絕 purge：服務資料夾不能是使用者主目錄")
	}
	data, err := os.ReadFile(filepath.Join(absolute, ".token-usage-state"))
	if err != nil {
		return fmt.Errorf("拒絕 purge：%s 缺少 token-usage 狀態標記", absolute)
	}
	if strings.TrimSpace(string(data)) != "token-usage-state-v1" {
		return fmt.Errorf("拒絕 purge：%s 狀態標記無效", absolute)
	}
	return nil
}
