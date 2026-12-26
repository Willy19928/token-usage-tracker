//go:build !windows && !linux && !darwin

package platform

import (
	"errors"
	"os/exec"
)

var errUnsupported = errors.New("這個平台不支援背景服務與自動更新")

func InstallService(executable, stateDir string) (ServiceResult, error) {
	return ServiceResult{}, errUnsupported
}
func UninstallService(executable, stateDir string) error        { return nil }
func ServiceExecutable(stateDir string) (string, bool)          { return "", false }
func ProcessRunsExecutable(pid int, executables ...string) bool { return false }
func HasGUI() bool                                              { return false }
func OpenURL(rawURL string) error                               { return errUnsupported }
func directoryCommand(path string) (*exec.Cmd, error) {
	return nil, errors.New("這個平台無法開啟資料夾")
}
func ManagedUpdateService() bool                                             { return false }
func StartUpdateHelper(executable, job, stateDir string, managed bool) error { return errUnsupported }
func StopForUpdate(executable, stateDir string, managed bool) error          { return errUnsupported }
func StartAfterUpdate(executable string, managed bool) error                 { return errUnsupported }
func RemoveFinishedUpdateHelpers()                                           {}
