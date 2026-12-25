package platform

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// ManagedUpdateService reports whether this process is the LaunchAgent's
// daemon. launchd restarts that one as soon as it stops, so an update must
// unload the agent rather than stop the process. The agent marks its daemon;
// one installed by an earlier version has no mark and is recognised by asking
// launchd which process the agent runs.
func ManagedUpdateService() bool {
	if os.Getenv("TOKEN_USAGE_LAUNCHD") == "1" {
		return true
	}
	if os.Getppid() != 1 {
		return false
	}
	output, err := exec.Command("/bin/launchctl", "print", launchDomain()+"/"+launchAgentLabel).Output()
	return err == nil && launchctlPrintMatchesPID(string(output), os.Getpid())
}

// RemoveFinishedUpdateHelpers unloads the one-off jobs earlier updates ran
// in. launchd keeps a job that has exited loaded until the next login.
func RemoveFinishedUpdateHelpers() {
	output, err := exec.Command("/bin/launchctl", "list").Output()
	if err != nil {
		return
	}
	for _, label := range finishedUpdateHelpers(string(output)) {
		_ = launchctl("bootout", launchDomain()+"/"+label)
	}
}

func StartUpdateHelper(executable, job, stateDir string, managed bool) error {
	if !managed {
		return StartDetached(executable, "_apply-update", job)
	}
	label := fmt.Sprintf("%s.update-%d", launchAgentLabel, time.Now().UnixNano())
	content, err := launchPlist(label, executable, stateDir, []string{"_apply-update", job}, false)
	if err != nil {
		return err
	}
	path := filepath.Join(filepath.Dir(job), "helper.plist")
	if err = os.WriteFile(path, []byte(content), 0600); err != nil {
		return err
	}
	return launchctl("bootstrap", launchDomain(), path)
}

func StopForUpdate(executable, stateDir string, managed bool) error {
	pid, _ := ReadPID(stateDir)
	if managed {
		// A missing service is normal for the first install or a rollback retry.
		if loaded, err := bootoutLaunchAgent(pid, executable); loaded || err != nil {
			return err
		}
	}
	return stopDarwinProcess(pid, executable)
}

func StartAfterUpdate(executable string, managed bool) error {
	if !managed {
		return StartDetached(executable, "daemon")
	}
	path, err := launchAgentPath()
	if err != nil {
		return err
	}
	return launchctl("bootstrap", launchDomain(), path)
}
