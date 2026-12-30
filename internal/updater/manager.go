package updater

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"tokenusage/internal/fspath"
)

type Status struct {
	DownloadDir        string    `json:"download_dir"`
	CustomDownloadDir  string    `json:"custom_download_dir"`
	DefaultDownloadDir string    `json:"default_download_dir"`
	LastDownload       string    `json:"last_download,omitempty"`
	CanOpenDownloadDir bool      `json:"can_open_download_dir"`
	Current            string    `json:"current_version"`
	Latest             string    `json:"latest_version"`
	ReleaseURL         string    `json:"release_url"`
	AutoCheck          bool      `json:"auto_check"`
	Available          bool      `json:"available"`
	CanInstall         bool      `json:"can_install"`
	Checking           bool      `json:"checking"`
	CheckedAt          time.Time `json:"checked_at"`
	Phase              string    `json:"phase"`
	Error              string    `json:"error,omitempty"`
	Target             string    `json:"target_version,omitempty"`
	Backup             bool      `json:"backup"` // whether an update that failed left one
}
type Result struct {
	PID     int       `json:"pid"`
	Phase   string    `json:"phase"`
	Target  string    `json:"target_version"`
	Error   string    `json:"error,omitempty"`
	Updated time.Time `json:"updated_at"`
}
type Manager struct {
	mu                       sync.Mutex
	stateDir, version, asset string
	client                   *http.Client
	endpoint                 string
	apply                    func(string, string, string) error
	status                   Status
	release                  Release
	openDirectory            func(string) error
	retryAt                  time.Time // when a check that failed is made again
}
type saved struct {
	DownloadDir  string    `json:"download_dir,omitempty"`
	LastDownload string    `json:"last_download,omitempty"`
	AutoCheck    bool      `json:"auto_check"`
	CheckedAt    time.Time `json:"checked_at"`
	Release      Release   `json:"release"`
}

func New(stateDir, version, goos, arch string, apply func(string, string, string) error) *Manager {
	m := &Manager{stateDir: stateDir, version: version, asset: AssetName(goos, arch), client: HTTPClient(), endpoint: LatestURL, apply: apply}
	s := saved{AutoCheck: true}
	if data, err := os.ReadFile(m.file()); err == nil {
		_ = json.Unmarshal(data, &s)
	}
	m.release = s.Release
	m.status = Status{Current: version, AutoCheck: s.AutoCheck, CheckedAt: s.CheckedAt, Phase: "idle", CanInstall: apply != nil && m.asset != ""}
	m.status.DefaultDownloadDir = defaultDownloadDirectory(stateDir)
	m.status.CustomDownloadDir = s.DownloadDir
	m.status.DownloadDir = m.effectiveDownloadDir(s.DownloadDir)
	m.status.LastDownload = s.LastDownload
	m.setRelease()
	return m
}
func (m *Manager) file() string { return filepath.Join(m.stateDir, ".token-usage-updates.json") }
func (m *Manager) setRelease() {
	m.status.Latest = strings.TrimPrefix(m.release.Tag, "v")
	m.status.Available = !m.release.Draft && !m.release.Prerelease && Newer(m.release.Tag, m.version)
	m.status.ReleaseURL = RepositoryURL + "/releases"
	if stableTag.MatchString(m.release.Tag) {
		m.status.ReleaseURL = RepositoryURL + "/releases/tag/" + m.release.Tag
	}
}
func WriteJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return fspath.WriteFile(path, data, 0600)
}
func (m *Manager) save() error {
	return WriteJSON(m.file(), saved{AutoCheck: m.status.AutoCheck, CheckedAt: m.status.CheckedAt, Release: m.release, DownloadDir: m.status.CustomDownloadDir, LastDownload: m.status.LastDownload})
}

// WorkDir holds a folder of its own, run-*, for each update, and as kept-* those
// with the backup of one that could not be put back.
func WorkDir(stateDir string) string { return filepath.Join(stateDir, ".token-usage-updates") }

// ResultPath is where the update in progress, or the last one, is recorded.
func ResultPath(stateDir string) string {
	return filepath.Join(stateDir, ".token-usage-update-result.json")
}

func readResult(stateDir string) (result Result, ok bool) {
	data, err := os.ReadFile(ResultPath(stateDir))
	return result, err == nil && json.Unmarshal(data, &result) == nil
}

// finished reports whether an update left the program working, the new version
// or the one before.
func (r Result) finished() bool { return r.Phase == "updated" || r.Phase == "rolled_back" }

// WriteResult records r as written by this process now.
func WriteResult(dir string, r Result) error {
	r.PID = os.Getpid()
	r.Updated = time.Now().UTC()
	return WriteJSON(ResultPath(dir), r)
}

// Status is the updater's state together with what the update helper, another
// process, recorded last.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.status
	result, ok := readResult(m.stateDir)
	if ok && result.Target != "" {
		if m.current(result) {
			s.Phase, s.Target = result.Phase, result.Target
			if result.Error != "" {
				s.Error = result.Error
			}
			if busy(s.Phase) && (!processAlive(result.PID) || abandoned(result)) {
				s.Phase = "failed"
				s.Error = "更新中斷；請先確認目前執行的版本再重試。"
			}
		} else {
			// This process may have shown that result before it went stale.
			s.Phase = "idle"
		}
	}
	m.status.Phase = s.Phase
	s.Backup = false
	if s.Phase == "failed" || s.Phase == "rolled_back" || s.Phase == "idle" {
		left := "" // the folders whose backups stay
		if result.finished() {
			left = "kept-"
		}
		s.Backup = slices.ContainsFunc(foldersIn(WorkDir(m.stateDir), left), hasBackup)
	}
	return s
}
func busy(phase string) bool { return phase == "downloading" || phase == "installing" }

// current reports whether a saved result still describes this program. The
// file outlives the attempt that wrote it, so once a manual install or a
// newer release has moved past its target it would otherwise keep showing
// an old failure, or an old "updated", in place of what is available now.
func (m *Manager) current(r Result) bool {
	switch {
	case Newer(m.version, r.Target):
		return false
	case busy(r.Phase):
		// The restarted new version runs while its helper still checks it.
		return true
	case r.Phase == "updated":
		return !Newer(r.Target, m.version)
	default:
		// A failure matters while its target is still the release to install.
		return Newer(r.Target, m.version) && !Newer(m.status.Latest, r.Target)
	}
}

// helperStartTimeout bounds the hand-off from this server to the update
// helper, which records "installing" under its own PID as soon as it starts:
// copying it and starting it can each wait for a held file (WhileHeld).
const helperStartTimeout = 3 * time.Minute

// abandoned reports a hand-off the helper never took over: the result still
// carries this server's PID long after it started the helper.
func abandoned(r Result) bool {
	return r.Phase == "installing" && r.PID == os.Getpid() && time.Since(r.Updated) > helperStartTimeout
}

func (m *Manager) Check(ctx context.Context) error {
	m.Status()
	m.mu.Lock()
	if m.status.Checking || busy(m.status.Phase) {
		m.mu.Unlock()
		return fmt.Errorf("更新作業正在進行")
	}
	m.status.Checking = true
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r, err := fetchRelease(ctx, m.client, m.endpoint, m.asset)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status.Checking = false
	if err != nil {
		m.status.Error = err.Error()
		m.retryAt = time.Now().Add(checkRetry)
		return err
	}
	m.status.CheckedAt = time.Now().UTC()
	m.release = r
	m.setRelease()
	m.status.Error = ""
	return m.save()
}

// The latest version is asked for every checkInterval, and again after
// checkRetry when that failed.
const (
	checkInterval = 6 * time.Hour
	checkRetry    = 10 * time.Minute
)

// checkDue reports whether it is time for the next automatic check.
func (m *Manager) checkDue(now time.Time) bool {
	s := m.Status()
	m.mu.Lock()
	defer m.mu.Unlock()
	return s.AutoCheck && !s.Checking && !busy(s.Phase) && now.Sub(s.CheckedAt) >= checkInterval && !now.Before(m.retryAt)
}

// tidyEvery is how often Run looks for something to do.
var tidyEvery = time.Minute

func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(tidyEvery)
	defer ticker.Stop()
	for {
		m.removeOldDownloads()
		m.removeFinishedUpdate()
		if m.checkDue(time.Now()) {
			_ = m.Check(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// No downloads occur until the UI submits an explicitly selected version.
func (m *Manager) Install(version string) error {
	status := m.Status()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.status.CanInstall {
		return fmt.Errorf("這份程式無法自動更新，請從發佈頁下載")
	}
	if busy(m.status.Phase) || busy(status.Phase) || m.status.Checking {
		return fmt.Errorf("更新作業正在進行")
	}
	if !m.status.Available || version != m.status.Latest {
		return fmt.Errorf("請先檢查並選擇可用的版本")
	}
	if _, _, err := m.release.assets(m.asset); err != nil {
		return err
	}
	m.status.Phase = "downloading"
	m.status.Error = ""
	m.status.Target = version
	if err := WriteResult(m.stateDir, Result{Phase: "downloading", Target: version}); err != nil {
		m.status.Phase = "failed"
		return err
	}
	r := m.release
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
		defer cancel()
		err := m.prepare(ctx, r)
		if err != nil {
			m.mu.Lock()
			m.status.Phase = "failed"
			m.status.Error = err.Error()
			m.mu.Unlock()
			_ = WriteResult(m.stateDir, Result{Phase: "failed", Target: version, Error: err.Error()})
		}
	}()
	return nil
}
func (m *Manager) prepare(ctx context.Context, r Release) (err error) {
	m.mu.Lock()
	downloadDir := m.status.DownloadDir
	temporary := downloadDir != "" && fspath.Same(downloadDir, m.status.DefaultDownloadDir)
	m.mu.Unlock()
	if err := ensureDownloadDirectory(downloadDir); err != nil {
		return err
	}
	downloadRun, err := os.MkdirTemp(downloadDir, "token-usage-"+r.Tag+"-")
	if err != nil {
		return err
	}
	discard := func() {
		removeTree(downloadRun)
		if temporary {
			removeEmptyDir(downloadDir)
		}
	}
	downloadPath := filepath.Join(downloadRun, m.asset)
	digest, err := download(ctx, m.client, r, m.asset, downloadPath)
	if err != nil {
		discard()
		return err
	}
	if temporary {
		defer discard()
	}
	m.mu.Lock()
	m.status.LastDownload = downloadPath
	if temporary {
		m.status.LastDownload = ""
	}
	err = m.save()
	m.mu.Unlock()
	if err != nil {
		return err
	}
	root := WorkDir(m.stateDir)
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	if err := keepBackups(root); err != nil {
		return fmt.Errorf("保留先前更新的備份: %w", err)
	}
	removeRuns(root, "run-")
	dir, err := os.MkdirTemp(root, "run-")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			removeTree(dir) // No helper took over.
		}
	}()
	name := "candidate"
	if strings.HasSuffix(m.asset, ".exe") {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err = stageDownload(downloadPath, path, digest); err != nil {
		return err
	}
	if temporary {
		discard() // The helper stops this program before prepare returns.
	}
	version := strings.TrimPrefix(r.Tag, "v")
	if err = WriteResult(m.stateDir, Result{Phase: "installing", Target: version}); err != nil {
		return err
	}
	m.mu.Lock()
	m.status.Phase = "installing"
	m.mu.Unlock()
	return m.apply(path, version, digest)
}
