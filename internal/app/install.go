package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tokenusage/internal/config"
	"tokenusage/internal/fspath"
	"tokenusage/internal/platform"
	"tokenusage/internal/updater"
)

// Replaceable in tests.
var (
	installService         = platform.InstallService
	uninstallService       = platform.UninstallService
	listedVersion          = platform.ListedVersion
	registerUninstallEntry = platform.RegisterUninstallEntry
	// serviceStartLimit is how long an installed service may take to answer.
	serviceStartLimit = 30 * time.Second
)

func (c CLI) install(args []string) (err error) {
	flags := c.flags("install")
	skipScan := flags.Bool("skip-scan", false, c.tr("flag.skipScan"))
	if err := flags.Parse(args); err != nil {
		return err
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	source, err := os.Executable()
	if err != nil {
		return err
	}
	cfg, err := config.Load(paths)
	if err != nil {
		return err
	}
	destination := paths.InstalledEXE
	if err := config.EnsurePrivateDir(paths.StateDir); err != nil {
		return err
	}
	if err := platform.LockDown(paths.StateDir); err != nil {
		fmt.Fprintln(c.Stderr, c.tr("install.permissions"), err)
	}
	defer func() {
		if err == nil {
			removeInstallBackups(paths.StateDir)
		}
	}()
	if err := config.EnsurePrivateDir(paths.InstallDir); err != nil {
		return err
	}
	if fileExists(destination) {
		// What is installed runs on, with its data, when it cannot be replaced.
		var earlier earlierInstall
		if earlier, err = keepProgram(paths); err != nil {
			return err
		}
		defer func() {
			if err != nil && c.bringBack(paths, earlier) {
				removeHeld(earlier.directory)
			}
		}()
		if err := uninstallService(destination, paths.StateDir); err != nil {
			return errors.New(c.tr("install.stopCurrent", err))
		}
		if earlier.data, err = updater.TakeBackup(earlier.directory, updateDataFiles(paths), copyUpdateFile); err != nil {
			return err
		}
		earlier.replaced = true
	}
	if home := strings.TrimSpace(os.Getenv("CODEX_HOME")); home != "" {
		cfg.ExtraCodexHomes = append(cfg.ExtraCodexHomes, home)
	}
	if err := config.Save(paths, cfg); err != nil {
		return err
	}
	if !sameFile(source, destination) {
		if err := copyExecutable(source, destination); err != nil {
			return err
		}
	}
	fmt.Fprintln(c.Stdout, c.tr("install.installed"), destination)
	if err := writeInstallRecord(paths.StateDir, destination); err != nil {
		fmt.Fprintln(c.Stderr, c.tr("install.warning"), err)
	}
	if err := c.firstScan(*skipScan); err != nil {
		return err
	}

	if err := c.ensurePort(paths, &cfg); err != nil {
		return err
	}
	var service platform.ServiceResult
	started := false
	if err := c.startService(paths, cfg.Port, serviceStartLimit, "install.health", func() (err error) {
		service, err = installService(destination, paths.StateDir)
		started = err == nil
		return err
	}); err != nil {
		if started {
			_ = uninstallService(destination, paths.StateDir)
		}
		return err
	}
	if err := registerUninstallEntry(destination, Version); err != nil {
		fmt.Fprintln(c.Stderr, c.tr("install.warning"), err)
	}
	if service.Detail != "" {
		fmt.Fprintln(c.Stdout, c.tr("install.service"), service.Detail)
	}
	if service.Warning != "" {
		fmt.Fprintln(c.Stderr, c.tr("install.warning"), service.Warning)
	}
	fmt.Fprintln(c.Stdout, "Dashboard:", dashboardURL(cfg.Port))
	fmt.Fprintln(c.Stdout, c.tr("install.done"))
	return nil
}

// earlierInstall is what an installation replaces, kept in a folder of its own
// until the new version serves.
type earlierInstall struct {
	directory string
	data      updater.Backup
	listed    string // the version Installed apps showed, if any
	replaced  bool   // whether the installation went on to change anything
}

func (e earlierInstall) program() string { return filepath.Join(e.directory, "previous-program") }

// keepProgram copies the installed program. Its data can only be copied once
// it has stopped.
func keepProgram(paths config.Paths) (earlierInstall, error) {
	directory, err := os.MkdirTemp(paths.StateDir, installBackup)
	if err != nil {
		return earlierInstall{}, err
	}
	earlier := earlierInstall{directory: directory, listed: listedVersion(paths.InstalledEXE)}
	if err := copyExecutable(paths.InstalledEXE, earlier.program()); err != nil {
		removeHeld(directory)
		return earlierInstall{}, err
	}
	return earlier, nil
}

// installBackup starts the names of the folders that installations keep what
// they replace in.
const installBackup = ".token-usage-install-backup-"

// removeInstallBackups removes, once an installation has succeeded, what it
// replaced, and what earlier ones that failed or were cut off left.
func removeInstallBackups(stateDir string) {
	entries, _ := os.ReadDir(stateDir)
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), installBackup) {
			removeHeld(filepath.Join(stateDir, entry.Name()))
		}
	}
}

func removeHeld(directory string) {
	_ = fspath.WhileHeld(func() error { return os.RemoveAll(directory) })
}

func (e earlierInstall) restore(paths config.Paths) error {
	// The installed program can be the one that runs, which stayed as it was
	// and cannot be replaced.
	if same, err := sameContent(e.program(), paths.InstalledEXE); err != nil || !same {
		if err := copyExecutable(e.program(), paths.InstalledEXE); err != nil {
			return err
		}
	}
	return e.data.Restore()
}

// bringBack puts back the program that was installed, with its data, and has
// it serve again, after the installation of another failed. It reports whether
// the copies are of no more use.
func (c CLI) bringBack(paths config.Paths, earlier earlierInstall) bool {
	pid, err := platform.ReadPID(paths.StateDir)
	running := err == nil && platform.ProcessRunsExecutable(pid, paths.InstalledEXE)
	if earlier.replaced {
		err = errors.New(c.tr("install.stillRuns"))
		if !running {
			err = earlier.restore(paths)
		}
		if err != nil {
			fmt.Fprintln(c.Stderr, c.tr("install.notBroughtBack"), err)
			fmt.Fprintln(c.Stderr, c.tr("install.backupKept"), earlier.directory)
			return false
		}
	} else if running {
		return true // It was never stopped.
	}
	if earlier.listed != "" {
		if err := registerUninstallEntry(paths.InstalledEXE, earlier.listed); err != nil {
			fmt.Fprintln(c.Stderr, c.tr("install.warning"), err)
		}
	}
	cfg, err := config.Load(paths)
	if err == nil {
		err = c.startService(paths, cfg.Port, serviceStartLimit, "install.health", func() error {
			_, err := installService(paths.InstalledEXE, paths.StateDir)
			return err
		})
	}
	if err != nil {
		fmt.Fprintln(c.Stderr, c.tr("install.notBroughtBack"), err)
	} else {
		fmt.Fprintln(c.Stderr, c.tr("install.broughtBack"))
	}
	return true
}

// firstScan makes the databases, and imports the Codex usage so far unless
// skip is set. They are closed again: the service opens them once it starts.
func (c CLI) firstScan(skip bool) error {
	state, err := openState()
	if err != nil {
		return err
	}
	defer state.Close()
	if skip {
		return nil
	}
	fmt.Fprintln(c.Stdout, c.tr("install.scanning"))
	result, err := state.scanCodex(context.Background(), false)
	if err != nil {
		fmt.Fprintln(c.Stderr, c.tr("install.scanWarning"), err)
		return nil
	}
	fmt.Fprint(c.Stdout, c.tr("install.scanDone", result.Files, result.EventsInserted, result.Warnings))
	return nil
}

func (c CLI) uninstall(args []string) error {
	flags := c.flags("uninstall")
	purge := flags.Bool("purge", false, c.tr("flag.purge"))
	gui := flags.Bool("gui", false, c.tr("flag.gui"))
	if err := flags.Parse(args); err != nil {
		return err
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	// A portable copy owns its folder: uninstall only stops it and removes the
	// login start, never the executable or the data folder beside it.
	portable := config.Portable()
	if portable && *purge {
		return errors.New(c.tr("uninstall.portablePurge"))
	}
	if *gui {
		return c.uninstallWithDialogs(paths, portable)
	}
	if err := uninstallService(paths.InstalledEXE, paths.StateDir); err != nil {
		return err
	}
	if portable {
		fmt.Fprintln(c.Stdout, c.tr("uninstall.portable"), paths.InstallDir)
		return nil
	}
	if err := platform.RemoveInstalledExecutable(paths.InstalledEXE, paths.StateDir, *purge); err != nil {
		return err
	}
	if *purge {
		fmt.Fprintln(c.Stdout, c.tr("uninstall.purged"))
	} else {
		fmt.Fprintln(c.Stdout, c.tr("uninstall.kept"), paths.StateDir)
		fmt.Fprintln(c.Stdout, c.tr("uninstall.purgeHint"))
	}
	return nil
}

// uninstallWithDialogs is the Uninstall button in Windows Installed apps:
// confirm in a message box, uninstall keeping the data, report the result.
func (c CLI) uninstallWithDialogs(paths config.Paths, portable bool) error {
	if platform.OwnsConsole() {
		platform.HideConsole()
	}
	title := c.tr("uninstall.title")
	confirm, kept := c.tr("uninstall.confirmStandard", paths.StateDir), c.tr("uninstall.kept")+"\n"+paths.StateDir
	if portable {
		confirm, kept = c.tr("uninstall.confirmPortable", paths.InstallDir), c.tr("uninstall.portable")+"\n"+paths.InstallDir
	}
	if !platform.ConfirmDialog(title, confirm) {
		return nil
	}
	err := uninstallService(paths.InstalledEXE, paths.StateDir)
	if err == nil {
		platform.NoticeDialog(title, kept, false)
		if portable {
			return nil
		}
		// The program file is removed by a helper that waits for this process
		// to exit, so it starts only after the message box is closed.
		err = platform.RemoveInstalledExecutable(paths.InstalledEXE, paths.StateDir, false)
	}
	if err != nil {
		platform.NoticeDialog(title, c.tr("error.prefix")+" "+err.Error(), true)
	}
	return err
}

func sameFile(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

func copyExecutable(source, destination string) error {
	return updater.CopyFile(source, destination, 0o755)
}
