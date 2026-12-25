package app

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"tokenusage/internal/config"
	"tokenusage/internal/ledger"
	"tokenusage/internal/limits"
	"tokenusage/internal/platform"
	"tokenusage/internal/pricing"
	usageServer "tokenusage/internal/server"
	"tokenusage/internal/statedir"
	"tokenusage/internal/store"
	"tokenusage/internal/usage"
)

// runtimeState is the opened service folder: its databases, and the server
// that answers from them.
type runtimeState struct {
	paths  config.Paths
	cfg    config.Config
	server *usageServer.Server
	opened []io.Closer
}

func openState() (*runtimeState, error) {
	paths, err := config.ResolvePaths()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(paths)
	if err != nil {
		return nil, err
	}
	return openStateIn(paths, cfg)
}

// openStateIn is openState for a configuration already read.
func openStateIn(paths config.Paths, cfg config.Config) (state *runtimeState, err error) {
	s := &runtimeState{paths: paths, cfg: cfg}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	st, err := store.Open(paths.Database)
	if err != nil {
		return nil, err
	}
	s.opened = append(s.opened, st)
	if err := statedir.Mark(paths.StateDir); err != nil {
		return nil, err
	}
	if err := platform.LockDown(paths.StateDir); err != nil {
		return nil, fmt.Errorf("限縮服務資料夾權限: %w", err)
	}

	claude, err := ledger.OpenClaude(ledgerDir(paths, "claude"), nil)
	if err != nil {
		return nil, fmt.Errorf("open Claude Code ledger: %w", err)
	}
	s.opened = append(s.opened, claude)
	geminiHome := os.Getenv("ANTIGRAVITY_TRACKER_HOME")
	antigravity, err := ledger.OpenAntigravity(ledgerDir(paths, "antigravity"), geminiHome)
	if err != nil {
		return nil, fmt.Errorf("open Antigravity ledger: %w", err)
	}
	s.opened = append(s.opened, antigravity)
	ledgers := []*ledger.Provider{claude, antigravity}
	for _, p := range ledgers {
		p.Location = st.Location() // the measurement time zone
		if err := p.Reload(context.Background()); err != nil {
			log.Printf("%s ledger load: %v", p.Label, err)
		}
	}

	windows, err := limits.Open(ledgerDir(paths, "limits"))
	if err != nil {
		return nil, fmt.Errorf("open limits: %w", err)
	}
	s.opened = append(s.opened, windows)

	saved := &settings{paths: paths}
	s.server = &usageServer.Server{
		Store: st, Scanner: &usage.Scanner{Store: st}, Ledgers: ledgers,
		Limits: &limits.Manager{
			Store:         windows,
			Codex:         &limits.CodexCollector{Store: windows, Homes: saved.homes},
			Claude:        &limits.ClaudeCollector{Store: windows},
			Antigravity:   &limits.AntigravityCollector{Store: windows, GeminiHome: geminiHome},
			ClaudeEnabled: saved.claudeUsageAPI,
		},
		Homes:                saved.homes,
		LoadPricingOverrides: saved.pricingOverrides,
		SavePricingOverrides: func(overrides map[string]pricing.Override) error {
			return saved.change(func(cfg *config.Config) { cfg.PricingOverrides = overrides })
		},
		ClaudeUsageAPI: saved.claudeUsageAPI,
		SetClaudeUsageAPI: func(enabled bool) error {
			return saved.change(func(cfg *config.Config) { cfg.ClaudeUsageAPI = enabled })
		},
		Address: cfg.ListenAddress, Port: cfg.Port, Version: Version,
	}
	return s, nil
}

// Close closes every database that was opened.
func (s *runtimeState) Close() {
	for _, database := range s.opened {
		_ = database.Close()
	}
}

// scanCodex reads what the Codex homes hold now.
func (s *runtimeState) scanCodex(ctx context.Context, rebuild bool) (usage.ScanResult, error) {
	homes, err := s.server.Homes()
	if err != nil {
		return usage.ScanResult{}, err
	}
	return s.server.Scanner.Scan(ctx, homes, rebuild)
}

// ledgerDir is the folder of one ledger ("claude", "antigravity" or "limits"):
// the one its setting names (CLAUDE_TRACKER_DATA, ANTIGRAVITY_TRACKER_DATA,
// LIMITS_TRACKER_DATA) or a folder inside the service folder.
func ledgerDir(paths config.Paths, name string) string {
	if dir := os.Getenv(strings.ToUpper(name) + "_TRACKER_DATA"); dir != "" {
		return dir
	}
	return filepath.Join(paths.StateDir, name)
}

// settings reads the config file as it is now, and changes it for the
// service: one change at a time, so two saved at once never drop each other.
type settings struct {
	paths config.Paths
	mu    sync.RWMutex
}

// load reads the config file, never while a change is being written.
func (s *settings) load() (config.Config, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return config.Load(s.paths)
}

func (s *settings) homes() ([]string, error) {
	cfg, err := s.load()
	if err != nil {
		return nil, err
	}
	return config.CodexHomes(cfg)
}

func (s *settings) pricingOverrides() (map[string]pricing.Override, error) {
	cfg, err := s.load()
	return cfg.PricingOverrides, err
}

func (s *settings) claudeUsageAPI() bool {
	cfg, err := s.load()
	return err == nil && cfg.ClaudeUsageAPI
}

func (s *settings) change(change func(*config.Config)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := config.Load(s.paths)
	if err != nil {
		return err
	}
	change(&cfg)
	return config.Save(s.paths, cfg)
}
