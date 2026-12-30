package platform

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

func ManagedUpdateService() bool {
	data, _ := os.ReadFile("/proc/self/cgroup")
	return strings.Contains(string(data), "/token-usage.service")
}

func StartUpdateHelper(executable, job, stateDir string, managed bool) error {
	if !managed {
		return startUpdateHelper(executable, job, stateDir)
	}
	// A detached child remains in the original unit's cgroup. A transient unit
	// keeps the helper alive when token-usage.service is stopped.
	args := []string{"--user", "--collect", "--unit", fmt.Sprintf("token-usage-update-%d", time.Now().UnixNano()), "--setenv=TOKEN_USAGE_HOME=" + stateDir}
	settings := serviceEnvironment()
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		if value := os.Getenv(name); value != "" {
			settings = append(settings, name+"="+value)
		}
	}
	for _, setting := range settings {
		args = append(args, "--setenv="+setting)
	}
	args = append(args, "--", executable, "_apply-update", job)
	output, err := exec.Command("systemd-run", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func StopForUpdate(executable, stateDir string, managed bool) error {
	pid, _ := ReadPID(stateDir)
	if managed {
		if output, err := exec.Command("systemctl", "--user", "stop", "token-usage.service").CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl stop: %w: %s", err, strings.TrimSpace(string(output)))
		}
	}
	running, live := runningExecutable(pid)
	if !live || pid == os.Getpid() {
		return nil
	}
	if !runs(running, executable) {
		return fmt.Errorf("服務處理程序與安裝的程式不符")
	}
	return stopProcess(pid, running)
}

func StartAfterUpdate(executable string, managed bool) error {
	if !managed {
		return StartDetached(executable, "daemon")
	}
	output, err := exec.Command("systemctl", "--user", "start", "token-usage.service").CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl start: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func RemoveFinishedUpdateHelpers() {}
