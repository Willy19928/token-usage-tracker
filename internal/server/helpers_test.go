package server

import (
	"path/filepath"
	"testing"

	"tokenusage/internal/limits"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
	"tokenusage/internal/updater"
	"tokenusage/internal/usage"
)

// testServer completes a server with what the service always has, for what a
// test leaves out.
func testServer(t *testing.T, s *Server) *Server {
	t.Helper()
	var err error
	if s.Store == nil {
		if s.Store, err = store.Open(filepath.Join(t.TempDir(), "usage.sqlite")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Store.Close() })
	}
	if s.Limits == nil {
		st, err := limits.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		s.Limits = &limits.Manager{Store: st}
	}
	if s.Scanner == nil {
		s.Scanner = &usage.Scanner{Store: s.Store}
	}
	if s.Updates == nil {
		s.Updates = updater.New(t.TempDir(), "1.0.0", "windows", "amd64", nil)
	}
	if s.Homes == nil {
		s.Homes = func() ([]string, error) { return nil, nil }
	}
	if s.LoadPricingOverrides == nil {
		s.LoadPricingOverrides = func() (map[string]pricing.Override, error) { return nil, nil }
	}
	if s.SavePricingOverrides == nil {
		s.SavePricingOverrides = func(map[string]pricing.Override) error { return nil }
	}
	if s.ClaudeUsageAPI == nil {
		s.ClaudeUsageAPI = func() bool { return false }
	}
	return s
}
