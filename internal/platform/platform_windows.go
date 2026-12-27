//go:build windows

package platform

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"tokenusage/internal/fspath"
)

const showWindowHide = 0

// UnseenCommand is a console program that runs with a console of its own that
// has no window, and so does what it starts in turn. Windows opens a window
// for one started without a console to share, as in the background.
func UnseenCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, name, args...)
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return command
}

func unseenCommand(name string, args ...string) *exec.Cmd {
	return UnseenCommand(context.Background(), name, args...)
}

// launcherPath is the script that starts the service at login.
func launcherPath(stateDir string) string { return filepath.Join(stateDir, "token-usage-start.vbs") }

func InstallService(executable, stateDir string) (ServiceResult, error) {
	if strings.ContainsAny(executable+stateDir, "\x00\r\n") {
		return ServiceResult{}, fmt.Errorf("服務路徑包含不安全的控制字元")
	}
	launcher := launcherPath(stateDir)
	if err := fspath.WriteFile(launcher, vbsLauncher(executable, stateDir, unsavedSettings()), 0o600); err != nil {
		return ServiceResult{}, err
	}
	command := `"` + system32("wscript.exe") + `" //B //Nologo "` + launcher + `"`
	args := []string{"add", `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`,
		"/v", "TokenUsage", "/t", "REG_SZ", "/d", command, "/f"}
	output, err := unseenCommand(system32("reg.exe"), args...).CombinedOutput()
	if err != nil {
		return ServiceResult{}, fmt.Errorf("註冊目前使用者登入啟動項目: %w: %s", err, strings.TrimSpace(string(output)))
	}
	result := ServiceResult{Detail: "HKCU 目前使用者登入啟動項目"}
	if err := StartDetached(executable, "daemon"); err != nil {
		result.Warning = "啟動項目已安裝，但本次背景服務啟動失敗: " + err.Error()
		return result, nil
	}
	return result, nil
}

// unsavedSettings are the settings only the installing shell has. Windows
// gives a service started at login the ones saved for the user or the computer,
// which are left to change later.
func unsavedSettings() []string {
	saved := map[string]string{}
	for _, place := range []struct {
		root registry.Key
		path string
	}{
		{registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`},
		{registry.CURRENT_USER, `Environment`},
	} {
		key, err := registry.OpenKey(place.root, place.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		for _, name := range serviceSettings {
			value, kind, err := key.GetStringValue(name)
			if err != nil {
				continue
			}
			if kind == registry.EXPAND_SZ {
				if expanded, err := registry.ExpandString(value); err == nil {
					value = expanded
				}
			}
			saved[name] = value
		}
		key.Close()
	}
	return slices.DeleteFunc(serviceEnvironment(), func(setting string) bool {
		name, value, _ := strings.Cut(setting, "=")
		return saved[name] == value
	})
}

// windowsTool resolves a tool of Windows by absolute path, so a different one
// of its name earlier on PATH (for example a Unix-style whoami) is never used.
func windowsTool(path ...string) string {
	root := cmp.Or(os.Getenv("SystemRoot"), `C:\Windows`)
	return filepath.Join(append([]string{root}, path...)...)
}

func system32(name string) string { return windowsTool("System32", name) }

func LockDown(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("讀取目前使用者 SID: %w", err)
	}
	sid := user.User.Sid.String()
	if !strings.HasPrefix(strings.ToUpper(sid), "S-1-") {
		return fmt.Errorf("無效目前使用者 SID")
	}
	acl := "*" + sid + ":(OI)(CI)F"
	result, err := unseenCommand(system32("icacls.exe"), path, "/inheritance:r", "/grant:r", acl).CombinedOutput()
	if err != nil {
		return fmt.Errorf("icacls: %w: %s", err, strings.TrimSpace(string(result)))
	}
	return nil
}

// Private reports whether only the current user has access to a folder. One
// without an access list, as on a drive that keeps none, is open to everyone.
func Private(path string) (bool, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false, err
	}
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil || descriptor == nil {
		return false, err
	}
	list, _, err := descriptor.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) {
		return false, nil
	}
	if err != nil || list == nil {
		return false, err
	}
	for i := range uint32(list.AceCount) {
		var entry *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(list, i, &entry); err != nil {
			return false, err
		}
		switch entry.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE, accessDeniedObject, accessDeniedCallback, accessDeniedCallbackObject:
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			if !(*windows.SID)(unsafe.Pointer(&entry.SidStart)).Equals(user.User.Sid) {
				return false, nil
			}
		default:
			return false, nil
		}
	}
	return true, nil
}

// The other kinds of entry that only deny access.
const (
	accessDeniedObject         = 0x6
	accessDeniedCallback       = 0xA
	accessDeniedCallbackObject = 0xC
)

func SetPrivateUmask() {}

func UninstallService(executable, stateDir string) error {
	if err := stopWindowsExecutable(executable); err != nil {
		return err
	}
	_, _ = unseenCommand(system32("reg.exe"), "delete",
		`HKCU\Software\Microsoft\Windows\CurrentVersion\Run`, "/v", "TokenUsage", "/f").CombinedOutput()
	if err := removeUninstallEntry(); err != nil {
		return err
	}
	for _, path := range []string{pidPath(stateDir), launcherPath(stateDir)} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func stopEventName(pid uint32) (*uint16, error) {
	return windows.UTF16PtrFromString(fmt.Sprintf(`Local\token-usage-stop-%d`, pid))
}

// OnStopRequest calls stop once the program is to end: Windows has no signal
// for one without a console, so whoever stops it sets an event of its name.
func OnStopRequest(stop func()) {
	name, err := stopEventName(uint32(os.Getpid()))
	if err != nil {
		return
	}
	event, _ := windows.CreateEvent(nil, 1, 0, name)
	if event == 0 {
		return
	}
	go func() {
		if result, err := windows.WaitForSingleObject(event, windows.INFINITE); err == nil && result == windows.WAIT_OBJECT_0 {
			stop()
		}
	}()
}

// endWindowsProcess asks a process to end and reports whether it did. Versions
// before 1.2.2 do not listen.
func endWindowsProcess(pid uint32) bool {
	name, err := stopEventName(pid)
	if err != nil {
		return false
	}
	event, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, name)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(event)
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	if err := windows.SetEvent(event); err != nil {
		return false
	}
	result, err := windows.WaitForSingleObject(process, uint32((StopTime + 3*time.Second).Milliseconds()))
	return err == nil && result == windows.WAIT_OBJECT_0
}

var terminateWindowsProcessByPID = terminateWindowsProcess

func stopWindowsExecutable(executable string) error {
	target, err := filepath.Abs(executable)
	if err != nil {
		return fmt.Errorf("解析背景服務路徑: %w", err)
	}
	target = filepath.Clean(target)
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return fmt.Errorf("列舉背景處理程序: %w", err)
	}
	defer windows.CloseHandle(snapshot)

	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	if err := windows.Process32First(snapshot, &entry); err != nil {
		if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			return nil
		}
		return fmt.Errorf("讀取背景處理程序列表: %w", err)
	}
	for {
		pid := entry.ProcessID
		if pid != 0 && pid != uint32(os.Getpid()) {
			processPath, queryErr := windowsProcessExecutable(pid)
			if queryErr == nil && strings.EqualFold(filepath.Clean(processPath), target) {
				if !endWindowsProcess(pid) {
					if err := terminateWindowsProcessByPID(pid); err != nil {
						return stopError(pid, err)
					}
				}
			}
		}
		if err := windows.Process32Next(snapshot, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			return fmt.Errorf("讀取背景處理程序列表: %w", err)
		}
	}
	return nil
}

func windowsProcessExecutable(pid uint32) (string, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	buffer := make([]uint16, 32768)
	size := uint32(len(buffer))
	if err := windows.QueryFullProcessImageName(handle, 0, &buffer[0], &size); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buffer[:size]), nil
}

// ProcessRunsExecutable reports whether process pid is alive and runs one of
// the given executables.
func ProcessRunsExecutable(pid int, executables ...string) bool {
	if pid <= 0 {
		return false
	}
	path, err := windowsProcessExecutable(uint32(pid))
	if err != nil {
		return false
	}
	for _, executable := range executables {
		if executable != "" && strings.EqualFold(filepath.Clean(path), filepath.Clean(executable)) {
			return true
		}
	}
	return false
}

func terminateWindowsProcess(pid uint32) error {
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil // It has ended meanwhile.
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	// One that is ending on its own refuses to be ended.
	refused := windows.TerminateProcess(handle, 0)
	result, err := windows.WaitForSingleObject(handle, 5000)
	if err != nil {
		return err
	}
	if result != windows.WAIT_OBJECT_0 {
		return cmp.Or(refused, fmt.Errorf("等待處理程序退出逾時 (wait=%d)", result))
	}
	return nil
}

func stopError(pid uint32, err error) error {
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return fmt.Errorf("停止背景服務 PID %d 被拒絕存取；請右鍵選擇「以系統管理員身分執行」後重試 install: %w", pid, err)
	}
	return fmt.Errorf("停止背景服務 PID %d: %w", pid, err)
}

// startDetached runs executable apart from this process's console, with its
// environment when env is nil.
func startDetached(env []string, executable string, args ...string) error {
	return fspath.WhileHeld(func() error {
		command := unseenCommand(executable, args...)
		command.Env = env
		return command.Start()
	})
}

func HideConsole() {
	kernel32 := windows.NewLazySystemDLL("kernel32.dll")
	user32 := windows.NewLazySystemDLL("user32.dll")
	getConsoleWindow := kernel32.NewProc("GetConsoleWindow")
	showWindow := user32.NewProc("ShowWindow")
	window, _, _ := getConsoleWindow.Call()
	if window != 0 {
		showWindow.Call(window, showWindowHide)
	}
}

func HasGUI() bool { return true }

func OpenURL(rawURL string) error {
	return exec.Command(system32("rundll32.exe"), "url.dll,FileProtocolHandler", rawURL).Start()
}

func directoryCommand(path string) (*exec.Cmd, error) {
	return exec.Command(windowsTool("explorer.exe"), path), nil
}

func RemoveInstalledExecutable(executable, stateDir string, purge bool) error {
	// A running Windows executable cannot delete itself. A narrowly scoped
	// command outlives this process, removes only the resolved install file and
	// optionally the token-usage service folder, and tries again while they are
	// in use.
	exeAbs, err := filepath.Abs(executable)
	if err != nil {
		return err
	}
	stateAbs, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	if err := checkRemoval(exeAbs, stateAbs, purge); err != nil {
		return err
	}
	// The paths reach the command as variables, which can spell any of them.
	remove := func(tries int, delete, variable string) string {
		return fmt.Sprintf(`(for /l %%i in (1,1,%d) do if exist "%%%[3]s%%" (%[2]s "%%%[3]s%%" 2>nul & if exist "%%%[3]s%%" ping 127.0.0.1 -n 2 >nul))`,
			tries, delete, variable)
	}
	steps := []string{remove(30, "del /f /q", "TOKEN_USAGE_PROGRAM")}
	if purge {
		steps = append(steps, remove(30, "rmdir /s /q", "TOKEN_USAGE_STATE"))
	}
	if strings.EqualFold(filepath.Base(filepath.Dir(exeAbs)), "token-usage") {
		// It stays when it holds something else.
		steps = append(steps, remove(5, "rmdir", "TOKEN_USAGE_PROGRAM_DIR"))
	}
	command := unseenCommand(system32("cmd.exe"))
	command.SysProcAttr.CmdLine = `cmd.exe /d /q /v:off /s /c "` + strings.Join(steps, " & ") + `"`
	command.Dir = system32("") // A folder in use as this one cannot be removed.
	command.Env = append(os.Environ(), "TOKEN_USAGE_PROGRAM="+exeAbs,
		"TOKEN_USAGE_PROGRAM_DIR="+filepath.Dir(exeAbs), "TOKEN_USAGE_STATE="+stateAbs)
	return command.Start()
}

// ServiceExecutable returns the executable the login launcher in stateDir
// starts as the background service.
func ServiceExecutable(stateDir string) (string, bool) {
	data, err := os.ReadFile(launcherPath(stateDir))
	if err != nil {
		return "", false
	}
	executable, _, ok := parseVBSLauncher(data)
	return executable, ok
}
