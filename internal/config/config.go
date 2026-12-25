package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/pricing"
	"tokenusage/internal/statedir"
)

const (
	DefaultPort     = 43189
	minScanInterval = 10 * time.Minute
)

type Config struct {
	ListenAddress       string                      `json:"listen_address"`
	Port                int                         `json:"port"`
	ScanIntervalSeconds int                         `json:"scan_interval_seconds"` // at least minScanInterval
	ExtraCodexHomes     []string                    `json:"extra_codex_homes,omitempty"`
	PricingOverrides    map[string]pricing.Override `json:"pricing_overrides,omitempty"`
	// ClaudeUsageAPI lets the service read Claude Code's saved login to poll
	// the official usage endpoint, refreshing that login when it expires.
	ClaudeUsageAPI bool `json:"claude_usage_api,omitempty"`
}

type Paths struct {
	StateDir     string
	ConfigPath   string
	Database     string
	InstallDir   string
	InstalledEXE string
}

func Default() Config {
	return Config{
		ListenAddress:       "127.0.0.1",
		Port:                DefaultPort,
		ScanIntervalSeconds: int(minScanInterval.Seconds()),
	}
}

// ScanInterval is the time between background scans of the Codex fallback
// and the ledgers.
func (c Config) ScanInterval() time.Duration {
	return time.Duration(c.ScanIntervalSeconds) * time.Second
}

// ResolvePaths finds the service folder: TOKEN_USAGE_HOME, the portable data
// folder beside the program, or the per-user application folder. The service
// keeps its own files at the top of it and each ledger in a subfolder.
//
// A portable copy's service is started with TOKEN_USAGE_HOME naming that data
// folder, and is still the portable copy.
func ResolvePaths() (Paths, error) {
	name := "token-usage"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	override := strings.TrimSpace(os.Getenv("TOKEN_USAGE_HOME"))
	if override != "" {
		var err error
		if override, err = filepath.Abs(override); err != nil {
			return Paths{}, err
		}
	}
	if data, executable, ok := portable(); ok && (override == "" || fspath.Same(override, data)) {
		return servicePaths(data, executable)
	}
	if override != "" {
		return servicePaths(override, filepath.Join(override, "bin", name))
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, err
	}
	var stateDir, installDir string
	if runtime.GOOS == "windows" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Local")
		}
		stateDir = filepath.Join(base, "token-usage")
		installDir = filepath.Join(base, "Programs", "token-usage")
	} else if runtime.GOOS == "darwin" {
		stateDir = filepath.Join(home, "Library", "Application Support", "token-usage")
		installDir = filepath.Join(stateDir, "bin")
	} else {
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			data = filepath.Join(home, ".local", "share")
		}
		stateDir = filepath.Join(data, "token-usage")
		installDir = filepath.Join(home, ".local", "bin")
	}
	return servicePaths(stateDir, filepath.Join(installDir, name))
}

// servicePaths lays out a service folder, which must be used for nothing else.
func servicePaths(stateDir, executable string) (Paths, error) {
	if err := validateDedicatedStateDir(stateDir); err != nil {
		return Paths{}, err
	}
	return Paths{
		StateDir:     stateDir,
		ConfigPath:   filepath.Join(stateDir, "config.json"),
		Database:     filepath.Join(stateDir, "codex", "usage.sqlite"),
		InstallDir:   filepath.Dir(executable),
		InstalledEXE: executable,
	}, nil
}

// portable finds the "data" folder beside the running program, which makes it
// a portable copy: every ledger is kept there (one subfolder per source), so
// the program and its data can live together in a synced folder.
func portable() (data, executable string, ok bool) {
	executable, err := fspath.Executable()
	if err != nil {
		return "", "", false
	}
	data = filepath.Join(filepath.Dir(executable), "data")
	info, err := os.Stat(data)
	return data, executable, err == nil && info.IsDir()
}

// Portable reports whether the running program is a portable copy.
func Portable() bool {
	_, _, ok := portable()
	return ok
}

// stateNames are the files and folders any version keeps in the service
// folder, besides those named .token-usage-*.
var stateNames = []string{
	"bin", "config.json", "daemon.log",
	"codex", "claude", "antigravity", "limits",
	"token-usage.pid", "token-usage-start.vbs",
}

func validateDedicatedStateDir(path string) error {
	if err := statedir.Check(path); err != nil {
		return err
	}
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if statedir.Marked(path) {
		return nil
	}
	for _, entry := range entries {
		if name := entry.Name(); !slices.Contains(stateNames, name) && !strings.HasPrefix(name, ".token-usage-") {
			return fmt.Errorf("%s 不是 Token Usage 專用的服務資料夾（發現 %q）；請選擇新的空資料夾", path, name)
		}
	}
	return nil
}

func EnsurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	return os.Chmod(path, 0o700)
}

func Load(paths Paths) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(paths.ConfigPath)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return Config{}, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("解析 %s: %w", paths.ConfigPath, err)
	}
	if cfg.ListenAddress == "" {
		cfg.ListenAddress = "127.0.0.1"
	}
	if cfg.ListenAddress != "127.0.0.1" && cfg.ListenAddress != "localhost" {
		return Config{}, fmt.Errorf("拒絕非 loopback 監聽位址 %q", cfg.ListenAddress)
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return Config{}, fmt.Errorf("無效連接埠 %d", cfg.Port)
	}
	cfg.PricingOverrides = pricing.WithoutBuiltInOverrides(cfg.PricingOverrides)
	return cfg.normalized()
}

// normalized is the configuration as it is used and saved.
func (c Config) normalized() (Config, error) {
	c.ScanIntervalSeconds = max(c.ScanIntervalSeconds, int(minScanInterval.Seconds()))
	c.ExtraCodexHomes = cleanHomes(c.ExtraCodexHomes)
	var err error
	if c.PricingOverrides, err = pricing.NormalizeOverrides(c.PricingOverrides); err != nil {
		return Config{}, fmt.Errorf("無效 pricing_overrides: %w", err)
	}
	return c, nil
}

func Save(paths Paths, cfg Config) error {
	if err := EnsurePrivateDir(paths.StateDir); err != nil {
		return err
	}
	cfg, err := cfg.normalized()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := fspath.WriteFile(paths.ConfigPath, data, 0o600); err != nil {
		return err
	}
	return statedir.Mark(paths.StateDir)
}

func AddHome(paths Paths, raw string) (string, error) {
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s 不是目錄", abs)
	}
	cfg, err := Load(paths)
	if err != nil {
		return "", err
	}
	cfg.ExtraCodexHomes = append(cfg.ExtraCodexHomes, abs)
	if err := Save(paths, cfg); err != nil {
		return "", err
	}
	return abs, nil
}

func CodexHomes(cfg Config) ([]string, error) {
	var homes []string
	if explicit := strings.TrimSpace(os.Getenv("CODEX_HOME")); explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return nil, err
		}
		homes = append(homes, abs)
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		homes = append(homes, filepath.Join(home, ".codex"))
	}
	homes = append(homes, cfg.ExtraCodexHomes...)
	return cleanHomes(homes), nil
}

func cleanHomes(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		abs, err := filepath.Abs(value)
		if err != nil {
			continue
		}
		key := fspath.Key(abs)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, abs)
	}
	sort.Strings(out)
	return out
}
