package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/statedir"
)

// StopTime is how long the service goes on with what it is at once told to
// stop: Claude can take 20 seconds to renew a login, and saving it 10 more
// while other programs hold its files. Whoever stops the service waits longer.
const StopTime = 32 * time.Second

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

// StartDetached runs executable apart from this process, which it outlives.
func StartDetached(executable string, args ...string) error {
	return startDetached(nil, executable, args...)
}

// startUpdateHelper runs the helper that does job for the service of stateDir.
// It and the service it starts again find that folder by the environment, also
// when this process was started without it.
func startUpdateHelper(executable, job, stateDir string) error {
	return startDetached(append(os.Environ(), "TOKEN_USAGE_HOME="+stateDir), executable, "_apply-update", job)
}

// WritePID records this process as the service of stateDir. The function it
// returns withdraws that, unless a later service has taken its place.
func WritePID(stateDir string) (func(), error) {
	path := pidPath(stateDir)
	if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		return nil, err
	}
	return func() {
		if pid, err := ReadPID(stateDir); err == nil && pid == os.Getpid() {
			_ = os.Remove(path)
		}
	}, nil
}

func pidPath(stateDir string) string { return filepath.Join(stateDir, "token-usage.pid") }

// ReadPID returns the process WritePID last recorded for stateDir.
func ReadPID(stateDir string) (int, error) {
	data, err := os.ReadFile(pidPath(stateDir))
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("無效 PID 檔案")
	}
	return pid, nil
}

// checkRemoval refuses to remove a program that is not this one, or a whole
// service folder that is not marked as one.
func checkRemoval(executable, stateDir string, purge bool) error {
	if name := filepath.Base(executable); !strings.EqualFold(strings.TrimSuffix(name, filepath.Ext(name)), "token-usage") {
		return fmt.Errorf("拒絕清理非 token-usage 執行檔")
	}
	if !purge {
		return nil
	}
	if err := statedir.Check(stateDir); err != nil {
		return fmt.Errorf("拒絕 purge：%w", err)
	}
	if !statedir.Marked(stateDir) {
		return fmt.Errorf("拒絕 purge：%s 沒有 token-usage 的狀態標記", stateDir)
	}
	return nil
}
