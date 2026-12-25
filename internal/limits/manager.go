package limits

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Collection states shown on the page.
const (
	StateIdle      = "idle"
	StateRunning   = "running"
	StateOK        = "ok"
	StateDisabled  = "disabled"
	StateSignedOut = "signed_out"
	StateClosed    = "closed"
	StateError     = "error"
)

// Status describes the latest collection attempt for one provider.
type Status struct {
	State       string    `json:"state"`
	LastAttempt time.Time `json:"last_attempt,omitzero"`
	LastSuccess time.Time `json:"last_success,omitzero"`
	Error       string    `json:"error,omitempty"`
}

type collector interface {
	Collect(ctx context.Context) error
}

// Manager runs the collectors on their own schedules.
type Manager struct {
	Store         *Store
	Codex         *CodexCollector
	Claude        *ClaudeCollector
	Antigravity   *AntigravityCollector
	ClaudeEnabled func() bool

	mu       sync.Mutex
	statuses map[string]Status
	running  map[string]*sync.Mutex
	wakes    map[string]chan struct{}
}

func (m *Manager) init() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.statuses == nil {
		m.statuses = map[string]Status{}
		m.running = map[string]*sync.Mutex{Codex: {}, Claude: {}, Antigravity: {}}
		m.wakes = map[string]chan struct{}{Codex: make(chan struct{}, 1), Claude: make(chan struct{}, 1), Antigravity: make(chan struct{}, 1)}
	}
}

// claudeInterval is the time between two readings of Claude's limits.
const claudeInterval = 5 * time.Minute

// Run collects until ctx ends: Codex every minute, Antigravity every two
// minutes and Claude every five minutes, and each at once when it is woken.
func (m *Manager) Run(ctx context.Context) {
	m.init()
	var wg sync.WaitGroup
	for provider, interval := range map[string]time.Duration{Codex: time.Minute, Antigravity: 2 * time.Minute, Claude: claudeInterval} {
		wg.Go(func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				m.Collect(ctx, provider)
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				case <-m.wakes[provider]:
				}
			}
		})
	}
	if m.Codex != nil && m.Codex.Homes != nil {
		wg.Go(func() { m.watchCodexAuth(ctx) })
	}
	wg.Wait()
}

// codexAuthCheck is how often auth.json is checked for a switch of account,
// far more often than Codex is collected, so a switch is logged before Codex
// writes many snapshots of the new account.
const codexAuthCheck = 5 * time.Second

// watchCodexAuth collects Codex as soon as a home's auth.json changes.
func (m *Manager) watchCodexAuth(ctx context.Context) {
	ticker := time.NewTicker(codexAuthCheck)
	defer ticker.Stop()
	// The time each home's auth.json was written, zero for one without it;
	// nil until the first look, which only the pass at start needs.
	var seen map[string]time.Time
	for {
		if homes, err := m.Codex.Homes(); err == nil {
			now := map[string]time.Time{}
			changed := false
			for _, home := range homes {
				if info, err := os.Stat(filepath.Join(home, "auth.json")); err == nil {
					now[home] = info.ModTime()
					changed = changed || !seen[home].Equal(now[home])
				}
			}
			if changed && seen != nil {
				m.Wake(Codex)
			}
			seen = now
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Wake asks for an immediate collection, for example after enabling Claude.
func (m *Manager) Wake(provider string) {
	m.init()
	select {
	case m.wakes[provider] <- struct{}{}:
	default:
	}
}

// Collect runs one provider's collector now and records the outcome.
func (m *Manager) Collect(ctx context.Context, provider string) {
	m.init()
	// A collector left unset is skipped; stored as an interface, a nil pointer
	// would not compare equal to nil.
	var c collector
	switch provider {
	case Codex:
		if m.Codex != nil {
			c = m.Codex
		}
	case Claude:
		if m.Claude != nil {
			c = m.Claude
		}
	case Antigravity:
		if m.Antigravity != nil {
			c = m.Antigravity
		}
	}
	if c == nil {
		return
	}
	lock := m.running[provider]
	if !lock.TryLock() {
		return
	}
	defer lock.Unlock()
	disabled := func() bool {
		if provider != Claude || m.ClaudeEnabled == nil || m.ClaudeEnabled() {
			return false
		}
		m.setStatus(provider, func(s *Status) { s.State, s.Error = StateDisabled, "" })
		return true
	}
	if disabled() {
		return
	}
	started := time.Now().UTC()
	// The first pass can take minutes, for example a Codex backfill.
	m.setStatus(provider, func(s *Status) {
		if s.LastSuccess.IsZero() {
			s.State = StateRunning
		}
	})
	err := c.Collect(ctx)
	// It can be turned off while a pass runs, which then does not say so.
	if errors.Is(err, context.Canceled) || disabled() {
		return
	}
	m.setStatus(provider, func(s *Status) {
		s.LastAttempt = started
		switch {
		case err == nil:
			s.State, s.Error, s.LastSuccess = StateOK, "", started
		case errors.Is(err, ErrClaudeSignedOut), errors.Is(err, ErrAntigravitySignedOut):
			s.State, s.Error = StateSignedOut, ""
		case errors.Is(err, ErrAntigravityClosed):
			s.State, s.Error = StateClosed, ""
		default:
			s.State, s.Error = StateError, err.Error()
			log.Printf("%s limits: %v", provider, err)
		}
	})
}

func (m *Manager) setStatus(provider string, update func(*Status)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := m.statuses[provider]
	update(&status)
	m.statuses[provider] = status
}

// Status reports the latest attempt for provider.
func (m *Manager) Status(provider string) Status {
	m.init()
	m.mu.Lock()
	defer m.mu.Unlock()
	status, ok := m.statuses[provider]
	if !ok {
		status.State = StateIdle
	}
	return status
}
