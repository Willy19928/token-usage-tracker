package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"

	"tokenusage/internal/limits"
	"tokenusage/internal/store"
	"tokenusage/internal/usage"
)

type ledgerStatus struct {
	Label string `json:"label"`
	// Problems are what kept the latest scan from reading or counting a part.
	Problems []string `json:"problems,omitempty"`
}

// status is what the page polls to see whether anything changed.
func (s *Server) status(_ http.ResponseWriter, r *http.Request) (any, error) {
	status, err := s.Store.Status(r.Context())
	if err != nil {
		return nil, err
	}
	overrides, err := s.LoadPricingOverrides()
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(overrides)
	if err != nil {
		return nil, err
	}
	revision, err := s.revision(r.Context(), s.Store, selection{codex: true, ledgers: s.Ledgers})
	if err != nil {
		return nil, err
	}
	scanning := s.scanning.Load() || s.Scanner.Busy()
	ledgers := make([]ledgerStatus, len(s.Ledgers))
	for i, p := range s.Ledgers {
		scanning = scanning || p.Busy()
		ledgers[i] = ledgerStatus{Label: p.Label, Problems: p.Problems(r.Context())}
	}
	return map[string]any{
		"version":          s.Version,
		"scanning":         scanning,
		"pricing_revision": fmt.Sprintf("%x", sha256.Sum256(encoded)),
		"status": struct {
			store.Status
			DataRevision string `json:"data_revision"`
		}{status, revision},
		"ledgers": ledgers,
	}, nil
}

func (s *Server) warnings(_ http.ResponseWriter, r *http.Request) (any, error) {
	items, err := s.Store.Warnings(r.Context(), number(r.URL.Query(), "limit", 100, 500))
	return map[string]any{"items": items}, err
}

// ScanLedgers imports new Claude Code and Antigravity usage. A ledger that
// fails does not keep the other from being read.
func (s *Server) ScanLedgers(ctx context.Context) error {
	var failed []error
	for _, p := range s.Ledgers {
		if err := p.Scan(ctx); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", p.Label, err))
		}
	}
	return errors.Join(failed...)
}

func (s *Server) rescan(w http.ResponseWriter, r *http.Request) (any, error) {
	var body struct {
		Rebuild bool `json:"rebuild"`
	}
	if err := readBody(w, r, &body); err != nil {
		return nil, err
	}
	if !s.scanMu.TryLock() {
		return nil, refusal{status: http.StatusConflict, reason: "掃描正在進行"}
	}
	defer s.scanMu.Unlock()
	if s.Scanner.Busy() {
		return nil, refusal{status: http.StatusConflict, reason: "背景掃描正在進行"}
	}
	s.scanning.Store(true)
	defer s.scanning.Store(false)
	allowLongResponse(w)
	// Codex limits come from the same rollouts; read them again alongside.
	if s.Limits != nil {
		s.Limits.Wake(limits.Codex)
	}
	// A ledger's problem shows in the status and holds up nothing else.
	if err := s.ScanLedgers(r.Context()); err != nil {
		log.Printf("ledger scan: %v", err)
	}
	homes, err := s.Homes()
	if err != nil {
		return nil, err
	}
	result, err := s.Scanner.Scan(r.Context(), homes, body.Rebuild)
	var rebuild *usage.RebuildRequiredError
	if errors.As(err, &rebuild) {
		return nil, refusal{status: http.StatusConflict, reason: err.Error(), detail: map[string]any{
			"rebuild_required": true, "kind": rebuild.Kind, "path": rebuild.Path, "detail": rebuild.Detail}}
	}
	return result, err
}
