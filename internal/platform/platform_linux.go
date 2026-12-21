//go:build linux

package platform

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// systemdUnitPath is where the user unit of the background service is kept.
func systemdUnitPath() (string, error) {
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		configHome = filepath.Join(home, ".config")
	}
	return filepath.Join(configHome, "systemd", "user", "token-usage.service"), nil
}

func InstallService(executable, stateDir string) (ServiceResult, error) {
	if strings.ContainsAny(executable+stateDir, "\x00\r\n") {
		return ServiceResult{}, fmt.Errorf("服務路徑包含不安全的控制字元")
	}
	unitPath, err := systemdUnitPath()
	if err != nil {
		return ServiceResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o700); err != nil {
		return ServiceResult{}, err
	}
	if err := os.WriteFile(unitPath, []byte(systemdUnit(executable, stateDir, serviceEnvironment())), 0o600); err != nil {
		return ServiceResult{}, err
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		if startErr := StartDetached(executable, "daemon"); startErr != nil {
			return ServiceResult{Warning: "無 systemd --user，且背景啟動失敗: " + startErr.Error()}, nil
		}
		return ServiceResult{
			Warning: "未偵測到 systemctl；本次已啟動，但需自行設定登入自啟",
			Detail:  unitPath,
		}, nil
	}
	if output, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
		if startErr := StartDetached(executable, "daemon"); startErr != nil {
			return ServiceResult{}, fmt.Errorf("systemctl --user daemon-reload: %w: %s；背景啟動也失敗: %v",
				err, strings.TrimSpace(string(output)), startErr)
		}
		return ServiceResult{
			Detail:  unitPath,
			Warning: "systemd --user 目前不可用；本次已背景啟動，但登入自啟需在 user bus 可用後執行 systemctl --user enable --now token-usage",
		}, nil
	}
	output, err := exec.Command("systemctl", "--user", "enable", "--now", "token-usage.service").CombinedOutput()
	if err != nil {
		if startErr := StartDetached(executable, "daemon"); startErr != nil {
			return ServiceResult{}, fmt.Errorf("systemctl --user enable --now: %w: %s；背景啟動也失敗: %v",
				err, strings.TrimSpace(string(output)), startErr)
		}
		return ServiceResult{
			Detail:  unitPath,
			Warning: "systemd unit 已寫入但 enable --now 失敗；本次已背景啟動，請檢查 user bus/linger 後重試",
		}, nil
	}
	result := ServiceResult{Detail: unitPath}
	if user := os.Getenv("USER"); user != "" {
		if value, err := exec.Command("loginctl", "show-user", user, "-p", "Linger", "--value").Output(); err == nil &&
			strings.TrimSpace(string(value)) != "yes" {
			result.Warning = "目前使用者 linger 未開啟：退出全部登入工作階段後 systemd --user 服務可能停止；可請管理員執行 loginctl enable-linger " + user
		}
	}
	return result, nil
}

func LockDown(path string) error { return os.Chmod(path, 0o700) }

func SetPrivateUmask() { syscall.Umask(0o077) }

func UninstallService(_ string, stateDir string) error {
	if _, err := exec.LookPath("systemctl"); err == nil {
		_, _ = exec.Command("systemctl", "--user", "disable", "--now", "token-usage.service").CombinedOutput()
	}
	if unitPath, err := systemdUnitPath(); err == nil {
		_ = os.Remove(unitPath)
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		_, _ = exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput()
	}
	pid, _ := ReadPID(stateDir)
	if running, live := runningExecutable(pid); live && filepath.Base(running) == "token-usage" {
		if err := stopProcess(pid, running); err != nil {
			return err
		}
	}
	_ = os.Remove(filepath.Join(stateDir, "token-usage.pid"))
	return nil
}

// runningExecutable is the file process pid runs; live is false when there is
// no such process. Linux marks a file replaced or removed since as deleted.
func runningExecutable(pid int) (path string, live bool) {
	if pid <= 0 {
		return "", false
	}
	path, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	return strings.TrimSuffix(path, " (deleted)"), err == nil
}

// runs reports whether running, a process's file, is the one executable
// names, which may be a symbolic link.
func runs(running, executable string) bool {
	resolved, _ := filepath.EvalSymlinks(executable)
	return running == executable || running == resolved
}

// ProcessRunsExecutable reports whether process pid is alive and runs one of
// the given executables.
func ProcessRunsExecutable(pid int, executables ...string) bool {
	running, live := runningExecutable(pid)
	return live && slices.ContainsFunc(executables, func(executable string) bool { return runs(running, executable) })
}

// stopProcess asks process pid, which runs executable, to end and waits until
// it has. A PID that runs something else by then was given to a new process.
func stopProcess(pid int, executable string) error {
	if pid == os.Getpid() {
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
		return err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if running, live := runningExecutable(pid); !live || running != executable {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("服務沒有停止，已取消操作")
}

func StartDetached(executable string, args ...string) error {
	command := exec.Command(executable, args...)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	command.Stdin = nil
	command.Stdout = nil
	command.Stderr = nil
	return command.Start()
}

func HideConsole() {}

func HasGUI() bool {
	return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

func OpenURL(rawURL string) error {
	if !HasGUI() {
		return fmt.Errorf("無圖形環境")
	}
	return exec.Command("xdg-open", rawURL).Start()
}

func RemoveInstalledExecutable(executable, stateDir string, purge bool) error {
	exeAbs, err := filepath.Abs(executable)
	if err != nil {
		return err
	}
	stateAbs, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	if filepath.Base(exeAbs) != "token-usage" {
		return fmt.Errorf("拒絕清理非 token-usage 執行檔")
	}
	if purge {
		if err := ValidatePurgeStateDir(stateAbs); err != nil {
			return err
		}
	}
	if err := os.Remove(exeAbs); err != nil && !os.IsNotExist(err) {
		return err
	}
	if purge {
		return os.RemoveAll(stateAbs)
	}
	return nil
}

// ServiceExecutable returns the executable the systemd user unit starts as
// the background service for stateDir.
func ServiceExecutable(stateDir string) (string, bool) {
	unitPath, err := systemdUnitPath()
	if err != nil {
		return "", false
	}
	data, err := os.ReadFile(unitPath)
	if err != nil {
		return "", false
	}
	return launcherExecutableSystemd(string(data), stateDir)
}
