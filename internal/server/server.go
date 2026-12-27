// Package server answers the dashboard's requests on this computer alone.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tokenusage/internal/ledger"
	"tokenusage/internal/limits"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
	"tokenusage/internal/updater"
	"tokenusage/internal/usage"
	usageweb "tokenusage/internal/web"
)

// Server answers the dashboard. The service sets every field; one without
// Updates or Limits has no use for the routes that ask them.
type Server struct {
	Store                *store.Store
	Scanner              *usage.Scanner
	Homes                func() ([]string, error)
	Address              string
	Port                 int
	Version              string
	Ledgers              []*ledger.Provider
	Updates              *updater.Manager
	Limits               *limits.Manager
	ClaudeUsageAPI       func() bool
	SetClaudeUsageAPI    func(bool) error
	LoadPricingOverrides func() (map[string]pricing.Override, error)
	SavePricingOverrides func(map[string]pricing.Override) error

	scanMu   sync.Mutex
	scanning atomic.Bool

	// Answers kept for what they were counted from, which their keys name.
	dimensionCache cache[uint64, store.DimensionValues]
	sessionCache   cache[string, sessionList]
	estimateCache  cache[string, map[string]pricing.Estimate]
	// Ended limit windows' totals by provider, each under a key of its own.
	limitCache cache[string, map[string]limitUsageTotal]
}

// host is the address the service listens on, always the loopback one.
func (s *Server) host() string {
	if s.Address == "" || s.Address == "localhost" {
		return "127.0.0.1"
	}
	return s.Address
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": s.Version})
	})
	for _, route := range []struct {
		method, path string
		answer       answer
	}{
		{http.MethodGet, "status", s.status},
		{http.MethodGet, "summary", s.summary},
		{http.MethodGet, "timeseries", s.timeseries},
		{http.MethodGet, "breakdown", s.breakdown},
		{http.MethodGet, "dimensions", s.filterValues},
		{http.MethodGet, "sessions", s.sessionPage},
		{http.MethodGet, "session-estimates", s.sessionEstimates},
		{http.MethodGet, "session-tree", s.sessionTree},
		{http.MethodGet, "warnings", s.warnings},
		{http.MethodGet, "cost-estimate", s.costEstimate},
		{http.MethodGet, "export", s.export},
		{http.MethodPost, "rescan", s.rescan},
		{http.MethodGet, "pricing", s.pricing},
		{http.MethodPut, "pricing/overrides", s.savePricing},
		{http.MethodGet, "limits", s.limits},
		{http.MethodGet, "limits/series", s.limitSeries},
		{http.MethodPost, "limits/hidden", s.hideLimitAccount},
		{http.MethodPost, "limits/claude", s.switchClaudeLimits},
		{http.MethodGet, "updates", s.updates},
		{http.MethodPost, "updates/check", s.checkUpdates},
		{http.MethodPost, "updates/open-directory", s.openUpdateDirectory},
		{http.MethodPost, "updates/preferences", s.setUpdatePreferences},
		{http.MethodPost, "updates/install", s.installUpdate},
	} {
		mux.HandleFunc("/api/v1/"+route.path, on(route.method, route.answer))
	}
	mux.HandleFunc("/api/", unknown)
	mux.HandleFunc("/v1/", unknown)
	mux.Handle("/", usageweb.Handler())

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		// Checked before routing so no page, API or health response is readable
		// through a DNS-rebound name.
		if !loopbackHost(r.Host) {
			http.Error(w, "只接受 127.0.0.1 或 localhost 位址 / Only 127.0.0.1 or localhost is accepted", http.StatusMisdirectedRequest)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Method != http.MethodGet && !safeOrigin(r) {
			refuse(w, http.StatusForbidden, "拒絕非本機來源")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Listen takes the service's port. Only the process that holds it is the
// service, so nothing else is started or recorded before.
func (s *Server) Listen() (net.Listener, error) {
	if host := s.host(); host != "127.0.0.1" {
		return nil, fmt.Errorf("拒絕綁定非 loopback 位址 %q", host)
	}
	return net.Listen("tcp4", net.JoinHostPort(s.host(), strconv.Itoa(s.Port)))
}

// Run answers requests on listener until ctx ends.
func (s *Server) Run(ctx context.Context, listener net.Listener) error {
	httpServer := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpServer.Serve(listener)
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func safeOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return !strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site")
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if parsed.Scheme != "http" || parsed.Host == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	if !loopbackHost(parsed.Host) {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}

// loopbackHost reports whether a Host header or origin host names this
// machine's loopback interface by literal address or localhost, with or
// without a port. Any other name may have been rebound to 127.0.0.1 by a
// page on that site, which then counts as same-origin in the browser.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}
