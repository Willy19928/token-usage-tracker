//go:build !windows

package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func LockDown(path string) error { return os.Chmod(path, 0o700) }

// Private reports whether only the current user has access to a folder.
func Private(path string) (bool, error) {
	info, err := os.Stat(path)
	return err == nil && info.Mode().Perm()&0o077 == 0, err
}

func SetPrivateUmask() { syscall.Umask(0o077) }

// startDetached runs executable in a session of its own, with this process's
// environment when env is nil. While this process lives it collects the other
// one's exit, which would otherwise still count as running.
func startDetached(env []string, executable string, args ...string) error {
	command := exec.Command(executable, args...)
	command.Env = env
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		return err
	}
	go func() { _ = command.Wait() }()
	return nil
}

func RemoveInstalledExecutable(executable, stateDir string, purge bool) error {
	if err := checkRemoval(executable, stateDir, purge); err != nil {
		return err
	}
	if err := os.Remove(executable); err != nil && !os.IsNotExist(err) {
		return err
	}
	if purge {
		return os.RemoveAll(stateDir)
	}
	return nil
}

// waitExit waits until running reports that the service process is gone.
func waitExit(running func() (bool, error)) error {
	deadline := time.Now().Add(StopTime + 8*time.Second)
	for time.Now().Before(deadline) {
		if live, err := running(); err != nil || !live {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("服務沒有停止，已取消操作")
}

// OnStopRequest is for Windows: elsewhere the program is stopped by a signal.
func OnStopRequest(stop func()) {}

// UnseenCommand is for Windows, where a program can open a window of its own.
func UnseenCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

// The Installed apps entry, message boxes and a console window of its own
// exist only on Windows.

func RegisterUninstallEntry(executable, version string) error     { return nil }
func ListedVersion(executable string) string                      { return "" }
func SyncInstallation(executable, stateDir, version string) error { return nil }
func ConfirmDialog(title, text string) bool                       { return false }
func NoticeDialog(title, text string, isError bool)               {}
func OwnsConsole() bool                                           { return false }
func HideConsole()                                                {}
