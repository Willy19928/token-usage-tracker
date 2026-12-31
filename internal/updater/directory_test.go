package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/fspath/heldtest"
)

func TestDownloadDirectoryPersistsValidatesAndOpens(t *testing.T) {
	m, _ := testManager(t, false, nil)
	want := filepath.Join(t.TempDir(), "updates with spaces", "下载")
	off := false
	if err := m.SetPreferences(&off, &want); err != nil {
		t.Fatal(err)
	}
	n := New(m.stateDir, "2.4.1", "windows", "amd64", nil)
	if s := n.Status(); s.DownloadDir != want || s.CustomDownloadDir != want || s.AutoCheck {
		t.Fatal(s)
	}
	opened := ""
	n.SetDirectoryOpener(func(path string) error { opened = path; return nil })
	if err := n.OpenDownloadDirectory(); err != nil || opened != want {
		t.Fatal(opened, err)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"relative/path", file, want + "\nwrong"} {
		on := true
		if err := n.SetPreferences(&on, &bad); err == nil {
			t.Fatal("accepted invalid directory", bad)
		}
		if s := n.Status(); s.DownloadDir != want || s.AutoCheck {
			t.Fatal("partial preferences saved", s)
		}
	}
	if err := WriteResult(n.stateDir, Result{Phase: "installing", Target: "2.5.0"}); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	if err := n.SetPreferences(nil, &other); err == nil {
		t.Fatal("changed directory during installation")
	}
	if err := WriteResult(n.stateDir, Result{Phase: "failed", Target: "2.5.0"}); err != nil {
		t.Fatal(err)
	}
	// Use an isolated default for this test; never create directories in the real Downloads.
	n.status.DefaultDownloadDir = filepath.Join(t.TempDir(), "default")
	empty := ""
	if err := n.SetPreferences(nil, &empty); err != nil {
		t.Fatal(err)
	}
	if s := n.Status(); s.DownloadDir != s.DefaultDownloadDir || s.CustomDownloadDir != "" {
		t.Fatal(s)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatal("old download directory removed", err)
	}
}

func TestDownloadUsesSelectedDirectoryAndPrivateStaging(t *testing.T) {
	applied := make(chan string, 1)
	m, _ := testManager(t, false, func(path, version, digest string) error {
		if err := Verify(path, digest); err != nil {
			return err
		}
		applied <- path
		return nil
	})
	if err := m.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Install("2.5.0"); err != nil {
		t.Fatal(err)
	}
	until(t, func() bool { return len(applied) > 0 })
	private := <-applied
	if !strings.HasPrefix(private, filepath.Join(m.stateDir, ".token-usage-updates")+string(os.PathSeparator)) {
		t.Fatal("helper staging escaped state directory", private)
	}
	s := m.Status()
	if filepath.Dir(filepath.Dir(s.LastDownload)) != s.DownloadDir || filepath.Base(s.LastDownload) != m.asset || !strings.HasPrefix(filepath.Base(filepath.Dir(s.LastDownload)), "token-usage-v2.5.0-") {
		t.Fatal(s)
	}
	entries, err := os.ReadDir(filepath.Dir(s.LastDownload))
	if err != nil || len(entries) != 1 {
		t.Fatal("backup/helper leaked into download folder", entries, err)
	}
	if New(m.stateDir, "2.5.0", "windows", "amd64", nil).Status().LastDownload != s.LastDownload {
		t.Fatal("last download path not persisted")
	}
	if err := os.WriteFile(s.LastDownload, []byte("tampered public copy"), 0600); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(private)
	if err != nil || string(content) != "test binary contents" {
		t.Fatal("public changes affected staged installer", err)
	}
	if err := stageDownload(filepath.Join(t.TempDir(), "gone"), filepath.Join(t.TempDir(), "staged"), ""); err == nil || !strings.HasPrefix(err.Error(), "複製更新檔: ") {
		t.Fatal("the step is not told", err)
	}
	if err := stageDownload(s.LastDownload, filepath.Join(t.TempDir(), "staged"), strings.Repeat("0", 64)); err == nil {
		t.Fatal("modified download passed staging check")
	}
}

// Downloads in the default temporary folder are removed once staged, and the
// working folders of earlier updates do not pile up.
func TestDefaultDownloadIsRemovedAndOldRunsArePruned(t *testing.T) {
	applied := make(chan string, 1)
	m, _ := testManager(t, false, func(path, version, digest string) error {
		applied <- path
		return nil
	})
	temp := filepath.Join(t.TempDir(), "token-usage-updates")
	m.mu.Lock()
	m.status.DefaultDownloadDir, m.status.DownloadDir, m.status.CustomDownloadDir = temp, temp, ""
	m.mu.Unlock()
	root := filepath.Join(m.stateDir, ".token-usage-updates")
	finished, abandoned := filepath.Join(root, "run-old"), filepath.Join(root, "run-abandoned")
	for _, dir := range []string{finished, abandoned} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// No helper took over that one.
	if err := os.WriteFile(filepath.Join(abandoned, "job.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Install("2.5.0"); err != nil {
		t.Fatal(err)
	}
	until(t, func() bool { return len(applied) > 0 })
	staged := <-applied
	if _, err := os.Stat(staged); err != nil {
		t.Fatal("staged installer missing", err)
	}
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatal("temporary download folder left behind", err)
	}
	if m.Status().LastDownload != "" {
		t.Fatal("last download points to a removed file", m.Status().LastDownload)
	}
	for _, dir := range []string{finished, abandoned} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("folder of an earlier update kept", dir, err)
		}
	}
}

// The backup of an update that could not be put back outlives the next tries,
// until one of them succeeds.
func TestBackupOfAFailedUpdateStaysUntilOneSucceeds(t *testing.T) {
	m, _ := testManager(t, false, func(string, string, string) error { return errors.New("refused") })
	root := WorkDir(m.stateDir)
	failed := filepath.Join(root, "run-1")
	if err := os.MkdirAll(failed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failed, previousProgram), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := m.Install("2.5.0"); err != nil {
			t.Fatal(err)
		}
		until(t, func() bool { return m.Status().Phase == "failed" })
		if !m.Status().Backup {
			t.Fatal("the backup is not told")
		}
	}
	for _, phase := range []string{"rolled_back", "updated"} {
		if err := WriteJSON(ResultPath(m.stateDir), Result{Phase: phase, Target: "2.5.0"}); err != nil {
			t.Fatal(err)
		}
		m.removeFinishedUpdate()
		if kept := len(foldersIn(root, "")) == 1; kept != (phase == "rolled_back") {
			t.Fatalf("%s: kept %v", phase, kept)
		}
	}
	if m.Status().Backup {
		t.Fatal("a backup is told that is gone")
	}
}

// An update does not go on while the backup of an earlier one cannot be set
// apart, and one set apart before is not written over.
func TestBackupThatCannotBeSetApartStopsTheUpdate(t *testing.T) {
	previous := held
	defer func() { held = previous }()
	held = 100 * time.Millisecond
	m, _ := testManager(t, false, func(string, string, string) error { return errors.New("refused") })
	root := WorkDir(m.stateDir)
	files := func() (names []string) {
		found, _ := filepath.Glob(filepath.Join(root, "*", "*"))
		for _, path := range found {
			data, err := os.ReadFile(path)
			if err != nil {
				continue // held
			}
			names = append(names, string(data))
		}
		slices.Sort(names)
		return names
	}
	for _, name := range []string{"kept-1", "run-1"} {
		for _, file := range []string{"candidate.exe", previousProgram, "backup-0"} {
			path := filepath.Join(root, name, file)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(name+" "+file), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := files()
	if err := m.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	install := func() Status {
		if err := m.Install("2.5.0"); err != nil {
			t.Fatal(err)
		}
		until(t, func() bool { return m.Status().Phase == "failed" })
		return m.Status()
	}
	if runtime.GOOS == "windows" {
		release := heldtest.Hold(t, filepath.Join(root, "run-1", "candidate.exe"))
		s := install()
		release()
		if !strings.HasPrefix(s.Error, "保留先前更新的備份: ") || !s.Backup {
			t.Errorf("status %+v", s)
		}
		if got := files(); !slices.Equal(got, want) {
			t.Errorf("left %v", got)
		}
	}
	if s := install(); s.Error != "refused" || !s.Backup {
		t.Errorf("status %+v", s)
	}
	if got := files(); !slices.Equal(got, want) {
		t.Errorf("left %v, want %v", got, want)
	}
	if left := foldersIn(root, "kept-"); len(left) != 2 {
		t.Errorf("set apart: %v", left)
	}
}

// The backup is told as long as it stays, but not that of an update that was
// put back, which goes within a minute.
func TestBackupIsToldWhileItStays(t *testing.T) {
	for _, c := range []struct {
		result, latest, folder string
		phase                  string
		told                   bool
	}{
		{"failed", "2.5.0", "run-1", "failed", true},
		{"failed", "2.5.0", "kept-1", "failed", true},
		{"rolled_back", "2.5.0", "run-1", "rolled_back", false},
		{"rolled_back", "2.5.0", "kept-1", "rolled_back", true},
		{"failed", "2.6.0", "run-1", "idle", true},
		{"rolled_back", "2.6.0", "run-1", "idle", false},
		{"rolled_back", "2.6.0", "kept-1", "idle", true},
		{"updated", "2.4.1", "kept-1", "updated", false},
	} {
		m := New(t.TempDir(), "2.4.1", "windows", "amd64", nil)
		m.release = Release{Tag: "v" + c.latest}
		m.setRelease()
		run := filepath.Join(WorkDir(m.stateDir), c.folder)
		if err := os.MkdirAll(run, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(run, previousProgram), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		target := "2.5.0"
		if c.result == "updated" {
			target = "2.4.1"
		}
		if err := WriteJSON(ResultPath(m.stateDir), Result{Phase: c.result, Target: target}); err != nil {
			t.Fatal(err)
		}
		if s := m.Status(); s.Phase != c.phase || s.Backup != c.told {
			t.Errorf("%+v: %s, backup %v", c, s.Phase, s.Backup)
		}
	}
}

// Whatever stops an update after its download, nothing stays in the temporary
// folder; what earlier versions left there goes too.
func TestNothingStaysInTheTemporaryDownloadFolder(t *testing.T) {
	m, _ := testManager(t, false, func(string, string, string) error { return nil })
	temp := filepath.Join(t.TempDir(), "token-usage-updates")
	m.mu.Lock()
	m.status.DefaultDownloadDir, m.status.DownloadDir, m.status.CustomDownloadDir = temp, temp, ""
	m.mu.Unlock()
	if err := m.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The work folder cannot be made.
	if err := os.WriteFile(WorkDir(m.stateDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Install("2.5.0"); err != nil {
		t.Fatal(err)
	}
	until(t, func() bool { return m.Status().Phase == "failed" })
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatal("download left behind", err)
	}
	old, now := filepath.Join(temp, "token-usage-v1.0.0-1"), filepath.Join(temp, "token-usage-v1.0.0-2")
	for _, dir := range []string{old, now} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(old, before, before); err != nil {
		t.Fatal(err)
	}
	// A service that runs on for long finds them too.
	every := tidyEvery
	defer func() { tidyEvery = every }()
	tidyEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan bool)
	go func() { m.Run(ctx); close(stopped) }()
	for range 2 {
		until(t, func() bool { return len(foldersIn(temp, "")) == 1 })
		if left := foldersIn(temp, ""); left[0] != now {
			t.Errorf("left %v", left)
		}
		if err := os.MkdirAll(old, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(old, before, before); err != nil {
			t.Fatal(err)
		}
	}
	until(t, func() bool { return len(foldersIn(temp, "")) == 1 })
	cancel()
	<-stopped
}

// An update whose helper does not start leaves no work folder.
func TestFailedHandOffLeavesNoWorkFolder(t *testing.T) {
	m, _ := testManager(t, false, func(path, version, digest string) error {
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), "job.json"), []byte("{}"), 0o600); err != nil {
			t.Error(err)
		}
		return errors.New("refused")
	})
	if err := m.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Install("2.5.0"); err != nil {
		t.Fatal(err)
	}
	until(t, func() bool { return m.Status().Phase == "failed" })
	if left, err := os.ReadDir(WorkDir(m.stateDir)); err != nil || len(left) != 0 {
		t.Fatalf("left %v, %v", left, err)
	}
}

// Downloads that earlier versions kept under Downloads are removed when this
// installation's updater wrote there; anything else, other installations'
// folders and a folder the user chose stay.
func TestLegacyDownloadsAreRemoved(t *testing.T) {
	base := t.TempDir()
	saved := legacyDownloadsBase
	legacyDownloadsBase = func() (string, error) { return base, nil }
	defer func() { legacyDownloadsBase = saved }()
	dir := filepath.Join(base, "token-usage")
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	remember := func(m *Manager, path string) {
		m.mu.Lock()
		m.status.LastDownload = path
		m.mu.Unlock()
	}
	old := filepath.Join(dir, "token-usage-v1.1.2-123456", "token-usage-windows-amd64.exe")
	older := filepath.Join(dir, "token-usage-v1.1.1-987", "token-usage-linux-amd64")
	renamed := filepath.Join(base, "codex-usage", "codex-usage-v1.0.4-42", "codex-usage-windows-amd64.exe")
	write(old)
	write(older)
	write(renamed)
	m, _ := testManager(t, false, nil)

	// No remembered download there: another installation's files stay.
	m.RemoveLegacyDownloads()
	if _, err := os.Stat(old); err != nil {
		t.Fatal("cleaned without proof of this installation's downloads", err)
	}

	// Its updater wrote there: both the current and the pre-rename folders go,
	// and the remembered download, now gone, is forgotten.
	remember(m, old)
	m.RemoveLegacyDownloads()
	for _, gone := range []string{dir, filepath.Join(base, "codex-usage")} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatal("legacy download folder kept", gone, err)
		}
	}
	if m.Status().LastDownload != "" {
		t.Fatal("missing last download still shown", m.Status().LastDownload)
	}

	// Unrelated files stay.
	write(old)
	mine := filepath.Join(dir, "notes.txt")
	write(mine)
	remember(m, old)
	m.RemoveLegacyDownloads()
	if _, err := os.Stat(filepath.Dir(old)); !os.IsNotExist(err) {
		t.Fatal("legacy download kept", err)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatal("unrelated file removed", err)
	}

	// A folder the user chose is left alone.
	write(old)
	if err := m.SetPreferences(nil, &dir); err != nil {
		t.Fatal(err)
	}
	remember(m, old)
	m.RemoveLegacyDownloads()
	if _, err := os.Stat(old); err != nil {
		t.Fatal("chosen download folder was cleaned", err)
	}
}

// Work folders and backups go once an update has finished and its helper has
// exited; a failed update keeps them, and so does one still in progress.
func TestFinishedUpdateRemovesWorkFolders(t *testing.T) {
	m, _ := testManager(t, false, nil)
	root := filepath.Join(m.stateDir, ".token-usage-updates")
	setup := func() (done string) {
		t.Helper()
		done = filepath.Join(root, "run-done")
		if err := os.MkdirAll(done, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"backup-0", "job.json"} {
			if err := os.WriteFile(filepath.Join(done, name), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return done
	}
	result := func(phase string, pid int) {
		t.Helper()
		if err := WriteJSON(ResultPath(m.stateDir), Result{PID: pid, Phase: phase, Target: "2.5.0"}); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }

	done := setup()
	for _, phase := range []string{"failed", "downloading", "installing"} {
		result(phase, 0)
		m.removeFinishedUpdate()
		if !exists(done) {
			t.Fatalf("an update that is %s lost its backups", phase)
		}
	}
	result("updated", os.Getpid()) // the helper is still running
	m.removeFinishedUpdate()
	if !exists(done) {
		t.Fatal("removed while the helper was running")
	}
	for _, phase := range []string{"updated", "rolled_back"} {
		done = setup()
		result(phase, 0)
		m.removeFinishedUpdate()
		if exists(done) {
			t.Fatalf("%s: work folder kept", phase)
		}
	}

	// Another update can only begin once it is done with, not in between.
	done = setup()
	m.mu.Lock()
	removed := make(chan bool)
	go func() { m.removeFinishedUpdate(); close(removed) }()
	time.Sleep(20 * time.Millisecond)
	result("downloading", 0)
	m.mu.Unlock()
	if <-removed; !exists(done) {
		t.Fatal("the folder of an update that began was removed")
	}
}

// Synced folders can be read-only; emptied folders and finished work folders
// are still removed.
func TestRemovalClearsReadOnlyFolders(t *testing.T) {
	root := t.TempDir()
	empty := filepath.Join(root, "empty")
	tree := filepath.Join(root, "tree")
	inner := filepath.Join(tree, "inner")
	for _, dir := range []string{empty, inner} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(inner, "backup-0"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{empty, inner, tree} {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, dir := range []string{inner, tree, empty} {
			_ = os.Chmod(dir, 0o700)
		}
	})
	removeEmptyDir(empty)
	removeTree(tree)
	for _, dir := range []string{empty, tree} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("read-only folder kept", dir, err)
		}
	}
}

// The service on Linux has a temporary folder of its own, so what is to be
// opened from the page lies elsewhere there.
func TestDefaultDownloadDirectoryCanBeOpened(t *testing.T) {
	state := t.TempDir()
	want := filepath.Join(state, "downloads")
	if runtime.GOOS != "linux" {
		want = filepath.Join(os.TempDir(), "token-usage-updates")
	}
	if got := defaultDownloadDirectory(state); got != want {
		t.Errorf("default folder = %s, want %s", got, want)
	}
}
