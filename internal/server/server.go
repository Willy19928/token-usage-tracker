package server

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tokenusage/internal/ledger"
	"tokenusage/internal/limits"
	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
	"tokenusage/internal/updater"
	"tokenusage/internal/usage"
	usageweb "tokenusage/internal/web"
)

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

	scanMu               sync.Mutex
	pricingMu            sync.Mutex
	dimensionMu          sync.Mutex
	dimensionRevision    uint64
	dimensionCache       store.DimensionValues
	sessionRowsCache     boundedCache[sessionQueryKey, []store.SessionRow]
	sessionEstimateCache boundedCache[sessionEstimateCacheKey, []sessionEstimateResponseItem]
	scanning             atomic.Bool

	// Ended limit windows' token and cost totals by provider, each under a key
	// naming the usage and prices it was counted from.
	limitUsageCache boundedCache[string, map[string]limitUsageTotal]
}

func (s *Server) URL() string {
	host := s.Address
	if host == "" || host == "localhost" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(s.Port))
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": s.Version})
	})
	mux.HandleFunc("/api/v1/status", s.handleStatus)
	mux.HandleFunc("/api/v1/summary", s.handleSummary)
	mux.HandleFunc("/api/v1/timeseries", s.handleTimeseries)
	mux.HandleFunc("/api/v1/breakdown", s.handleBreakdown)
	mux.HandleFunc("/api/v1/dimensions", s.handleDimensions)
	mux.HandleFunc("/api/v1/session-tree", s.handleSessionTree)
	mux.HandleFunc("/api/v1/sessions", s.handleSessions)
	mux.HandleFunc("/api/v1/session-estimates", s.handleSessionEstimates)
	mux.HandleFunc("/api/v1/warnings", s.handleWarnings)
	mux.HandleFunc("/api/v1/cost-estimate", s.handleCostEstimate)
	mux.HandleFunc("/api/v1/updates", s.handleUpdates)
	mux.HandleFunc("/api/v1/updates/", s.handleUpdates)
	mux.HandleFunc("/api/v1/limits", s.handleLimits)
	mux.HandleFunc("/api/v1/limits/claude", s.handleLimits)
	mux.HandleFunc("/api/v1/limits/series", s.handleLimits)
	mux.HandleFunc("/api/v1/limits/hidden", s.handleLimits)
	mux.HandleFunc("/api/v1/pricing", s.handlePricing)
	mux.HandleFunc("/api/v1/pricing/overrides", s.handlePricingOverrides)
	mux.HandleFunc("/api/v1/rescan", s.handleRescan)
	mux.HandleFunc("/api/v1/export", s.handleExport)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.Handle("/", usageweb.Handler())

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		// Checked before routing so no page, API or health response is readable
		// through a DNS-rebound name.
		if !loopbackHost(r.Host) {
			http.Error(w, "只接受 127.0.0.1 或 localhost 位址 / Only 127.0.0.1 or localhost is accepted", http.StatusMisdirectedRequest)
			return
		}
		isLocalMutation := strings.HasPrefix(r.URL.Path, "/api/") && r.Method != http.MethodGet
		if isLocalMutation && !safeOrigin(r) {
			http.Error(w, "拒絕非本機來源", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Listen takes the service's port. Only the process that holds it is the
// service, so nothing else is started or recorded before.
func (s *Server) Listen() (net.Listener, error) {
	host := s.Address
	if host == "" || host == "localhost" {
		host = "127.0.0.1"
	}
	if host != "127.0.0.1" {
		return nil, fmt.Errorf("拒絕綁定非 loopback 位址 %q", host)
	}
	return net.Listen("tcp4", net.JoinHostPort(host, strconv.Itoa(s.Port)))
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

// allowLongResponse lifts the time limit on an answer that takes as long as
// the data it goes through.
func allowLongResponse(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	status, err := s.Store.Status(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	overrides, err := s.pricingOverrides()
	if err != nil {
		writeError(w, err)
		return
	}
	encoded, _ := json.Marshal(overrides)
	homes, _ := s.Homes()
	if homes == nil {
		homes = []string{}
	}
	// Clients refresh on any revision change, including ledger imports.
	combined, err := s.combinedRevision(r.Context(), selection{codex: true, ledgers: s.Ledgers})
	if err != nil {
		writeError(w, err)
		return
	}
	scanning := s.scanning.Load() || s.Scanner.Busy()
	for _, p := range s.Ledgers {
		scanning = scanning || p.Busy()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":          s.Version,
		"pricing_revision": fmt.Sprintf("%x", sha256.Sum256(encoded)),
		"url":              s.URL(),
		"scanning":         scanning,
		"status": struct {
			store.Status
			DataRevision string `json:"data_revision"`
		}{status, combined},
		"configured_homes": homes,
		"ledgers":          s.ledgerStatuses(r.Context()),
		"privacy": map[string]any{
			"loopback_only": true,
			"uploads":       false,
			"credentials":   false,
			"content":       false,
		},
	})
}

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	filter, err := parseFilterIn(r.URL.Query(), s.Store.Location())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sel, err := s.selection(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var value model.Summary
	if sel.codex {
		if value, err = s.Store.Summary(r.Context(), filter); err != nil {
			writeError(w, err)
			return
		}
	}
	for _, p := range sel.ledgers {
		value = mergeSummary(value, ledger.Summary(p.Select(filter, s.location())))
	}
	writeJSON(w, http.StatusOK, value)
}

func (s *Server) handleTimeseries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	filter, err := parseFilterIn(r.URL.Query(), s.Store.Location())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	bucket := r.URL.Query().Get("bucket")
	if bucket == "" {
		bucket = "day"
	}
	if bucket != "day" && bucket != "hour" {
		http.Error(w, "bucket 只能是 day 或 hour", http.StatusBadRequest)
		return
	}
	var window *hourWindow
	if bucket == "hour" && r.URL.Query().Get("date") != "" {
		value := makeHourWindow(r.URL.Query().Get("date"), s.Store.Location(), time.Now(), r.URL.Query().Get("complete_hours") == "1")
		window = &value
		filter.SinceDate, filter.UntilDate = "", ""
		if filter.Until.After(value.End) {
			filter.Until = value.End
		}
	}
	sel, err := s.selection(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var points []model.Point
	if sel.codex {
		if points, err = s.Store.Timeseries(r.Context(), filter, bucket); err != nil {
			writeError(w, err)
			return
		}
	}
	for _, p := range sel.ledgers {
		points = mergePoints(points, ledger.Timeseries(p.Select(filter, s.location()), bucket, s.location()))
	}
	writeJSON(w, http.StatusOK, map[string]any{"bucket": bucket, "points": points, "window": window, "time_zone": s.Store.Location().String()})
}

func (s *Server) handleBreakdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	filter, err := parseFilterIn(r.URL.Query(), s.Store.Location())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	dimension := r.URL.Query().Get("dimension")
	if dimension == "" {
		dimension = "model"
	}
	sel, err := s.selection(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	limit := parseInt(r.URL.Query().Get("limit"), 25)
	items := []model.BreakdownItem{}
	if sel.codex {
		if items, err = s.Store.Breakdown(r.Context(), filter, dimension, 500); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	} else if !breakdownDimensions[dimension] {
		http.Error(w, fmt.Sprintf("不支援的分解維度 %q", dimension), http.StatusBadRequest)
		return
	}
	for _, p := range sel.ledgers {
		if dimension == "project" || dimension == "thread" {
			continue
		}
		items = mergeBreakdown(items, p.Breakdown(p.Select(filter, s.location()), dimension))
	}
	items = sortBreakdown(items, limit)
	writeJSON(w, http.StatusOK, map[string]any{"dimension": dimension, "items": items})
}

func (s *Server) handleDimensions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	revision, err := s.Store.DataRevision(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	s.dimensionMu.Lock()
	if s.dimensionRevision != revision {
		values, err := s.Store.Dimensions(r.Context())
		if err != nil {
			s.dimensionMu.Unlock()
			writeError(w, err)
			return
		}
		s.dimensionCache = values
		s.dimensionRevision = revision
	}
	values := s.dimensionCache
	s.dimensionMu.Unlock()
	sel, err := s.selection(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !sel.codex {
		values = store.DimensionValues{}
	}
	for _, p := range sel.ledgers {
		var models []string
		for _, item := range p.Breakdown(p.Entries(), "model") {
			models = append(models, item.Key)
		}
		var sources []string
		if len(p.Entries()) > 0 {
			sources = []string{p.Label}
		}
		values.Models = mergeStrings(values.Models, models)
		values.Sources = mergeStrings(values.Sources, sources)
	}
	if values.Models == nil {
		values.Models = []string{}
	}
	if values.Sources == nil {
		values.Sources = []string{}
	}
	if values.Projects == nil {
		values.Projects = []string{}
	}
	writeJSON(w, http.StatusOK, values)
}

func (s *Server) handleWarnings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	items, err := s.Store.Warnings(r.Context(), parseInt(r.URL.Query().Get("limit"), 100))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCostEstimate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	filter, err := parseFilterIn(r.URL.Query(), s.Store.Location())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	bucket := r.URL.Query().Get("bucket")
	if bucket == "" {
		bucket = "day"
	}
	if bucket != "day" {
		http.Error(w, "bucket 只能是 day", http.StatusBadRequest)
		return
	}
	overrides, err := s.pricingOverrides()
	if err != nil {
		writeError(w, err)
		return
	}
	builder, err := pricing.NewBuilderForBasis(overrides, filter.CostBasis, s.Store.Location())
	if err != nil {
		writeError(w, err)
		return
	}
	sel, err := s.selection(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if sel.codex {
		if err := s.Store.WalkPricingAggregates(r.Context(), filter, builder.Add); err != nil {
			writeError(w, err)
			return
		}
	}
	for _, p := range sel.ledgers {
		if err := s.ledgerPrice(builder, p, p.Select(filter, s.location())); err != nil {
			writeError(w, err)
			return
		}
	}
	report := builder.Report()
	// Custom ranges may span arbitrary dates. Keep their event totals intact
	// without allocating a zero-filled calendar for the entire interval.
	if r.URL.Query().Get("fill_days") != "0" {
		report, err = pricing.FillDaily(report, filter.Since, filter.Until, time.Now(), s.Store.Location())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	writeJSON(w, http.StatusOK, report)
}

type pricingCatalogResponse struct {
	FastRulesAsOf   string                      `json:"fast_rules_as_of"`
	FastRulesSource string                      `json:"fast_rules_source"`
	Basis           string                      `json:"basis"`
	Currency        string                      `json:"currency"`
	CatalogAsOf     string                      `json:"catalog_as_of"`
	Catalog         []pricing.CatalogEntry      `json:"catalog"`
	Overrides       map[string]pricing.Override `json:"overrides"`
	UnpricedModels  []model.BreakdownItem       `json:"unpriced_models"`
	AutoMapped      []pricing.AutoMapping       `json:"auto_mapped"`
	// Ledgers is each ledger's own pricing, for provider=all.
	Ledgers []ledger.PricingInfo `json:"ledgers,omitempty"`
}

func (s *Server) handlePricing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	sel, err := s.pricingSelection(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !sel.codex {
		writeJSON(w, http.StatusOK, sel.ledgers[0].Pricing(r.Context()))
		return
	}
	overrides, err := s.pricingOverrides()
	if err != nil {
		writeError(w, err)
		return
	}
	response, err := s.pricingResponse(r.Context(), overrides)
	if err != nil {
		writeError(w, err)
		return
	}
	for _, p := range sel.ledgers {
		response.Ledgers = append(response.Ledgers, p.Pricing(r.Context()))
	}
	writeJSON(w, http.StatusOK, response)
}

// pricingSelection is the source a pricing request targets. Without a
// provider it is Codex alone, whose rates live in the main store; the pricing
// dialog asks for one source at a time.
func (s *Server) pricingSelection(r *http.Request) (selection, error) {
	query := r.URL.Query()
	if query.Get("provider") == "" {
		return selection{codex: true}, nil
	}
	return s.selection(query)
}

// pricingLedger returns the ledger a pricing change targets; ok is false for
// Codex. Rates are saved for one source at a time.
func (s *Server) pricingLedger(r *http.Request) (*ledger.Provider, bool, error) {
	sel, err := s.pricingSelection(r)
	switch {
	case err != nil:
		return nil, false, err
	case sel.codex && len(sel.ledgers) > 0:
		return nil, false, errors.New("provider: 定價覆寫須指定單一來源")
	case sel.codex:
		return nil, false, nil
	}
	return sel.ledgers[0], true, nil
}

func (s *Server) handleLedgerOverrides(w http.ResponseWriter, r *http.Request, p *ledger.Provider) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var payload struct {
		Overrides *[]ledger.DatedOverride `json:"overrides"`
	}
	if err := decoder.Decode(&payload); err != nil {
		http.Error(w, "無效請求內容: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := ensureJSONEOF(decoder); err != nil {
		http.Error(w, "無效請求內容: "+err.Error(), http.StatusBadRequest)
		return
	}
	if payload.Overrides == nil {
		http.Error(w, "請求內容必須包含 overrides", http.StatusBadRequest)
		return
	}
	if err := p.SetOverrides(r.Context(), *payload.Overrides); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.sessionEstimateCache.clear()
	writeJSON(w, http.StatusOK, p.Pricing(r.Context()))
}

func (s *Server) handlePricingOverrides(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		methodNotAllowed(w, http.MethodPut)
		return
	}
	if p, ok, err := s.pricingLedger(r); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	} else if ok {
		s.handleLedgerOverrides(w, r, p)
		return
	}
	if s.SavePricingOverrides == nil {
		http.Error(w, "目前執行模式不支援儲存定價覆寫", http.StatusNotImplemented)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var payload struct {
		Overrides *map[string]pricing.Override `json:"overrides"`
	}
	if err := decoder.Decode(&payload); err != nil {
		http.Error(w, "無效請求內容: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := ensureJSONEOF(decoder); err != nil {
		http.Error(w, "無效請求內容: "+err.Error(), http.StatusBadRequest)
		return
	}
	if payload.Overrides == nil {
		http.Error(w, "請求內容必須包含 overrides", http.StatusBadRequest)
		return
	}
	normalized, err := pricing.NormalizeOverrides(*payload.Overrides)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.pricingMu.Lock()
	err = s.SavePricingOverrides(normalized)
	s.pricingMu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	s.sessionEstimateCache.clear()
	response, err := s.pricingResponse(r.Context(), normalized)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) pricingOverrides() (map[string]pricing.Override, error) {
	if s.LoadPricingOverrides == nil {
		return nil, nil
	}
	s.pricingMu.Lock()
	defer s.pricingMu.Unlock()
	overrides, err := s.LoadPricingOverrides()
	if err != nil {
		return nil, err
	}
	return pricing.NormalizeOverrides(overrides)
}

func (s *Server) pricingResponse(ctx context.Context, overrides map[string]pricing.Override) (pricingCatalogResponse, error) {
	items, err := s.Store.Breakdown(ctx, model.Filter{}, "model", 500)
	if err != nil {
		return pricingCatalogResponse{}, err
	}
	unpriced := make([]model.BreakdownItem, 0)
	auto := make([]pricing.AutoMapping, 0)
	seen := map[string]bool{}
	for _, item := range items {
		key := strings.ToLower(strings.TrimSpace(item.Key))
		seen[key] = true
		if target, ok := pricing.AutoTarget(key); ok {
			_, overridden := overrides[key]
			auto = append(auto, pricing.AutoMapping{Model: item.Key, Target: target, Overridden: overridden, Requests: item.Events, Tokens: item.Usage.Total})
		}
		_, found, resolveErr := pricing.Resolve(item.Key, overrides)
		if resolveErr != nil {
			return pricingCatalogResponse{}, resolveErr
		}
		if !found {
			unpriced = append(unpriced, item)
		}
	}
	// Saved overrides for models with no usage yet can still restore their
	// automatic mapping.
	for key := range overrides {
		if target, ok := pricing.AutoTarget(key); ok && !seen[key] {
			auto = append(auto, pricing.AutoMapping{Model: key, Target: target, Overridden: true})
		}
	}
	sort.SliceStable(auto, func(i, j int) bool { return auto[i].Tokens > auto[j].Tokens })
	if overrides == nil {
		overrides = map[string]pricing.Override{}
	}
	return pricingCatalogResponse{
		FastRulesAsOf: pricing.FastRulesAsOf, FastRulesSource: pricing.FastRulesSource, Basis: pricing.Basis, Currency: pricing.Currency, CatalogAsOf: pricing.CatalogAsOf,
		Catalog: pricing.Catalog(), Overrides: overrides, UnpricedModels: unpriced, AutoMapped: auto,
	}, nil
}

func (s *Server) handleRescan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if !s.scanMu.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "掃描正在進行"})
		return
	}
	defer s.scanMu.Unlock()
	if s.Scanner.Busy() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "背景掃描正在進行"})
		return
	}
	s.scanning.Store(true)
	defer s.scanning.Store(false)
	allowLongResponse(w)
	var payload struct {
		Rebuild bool `json:"rebuild"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "無效掃描請求: " + err.Error()})
		return
	}
	if err := ensureJSONEOF(decoder); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "無效掃描請求: " + err.Error()})
		return
	}
	// Codex limits come from the same rollouts; read them again alongside.
	if s.Limits != nil {
		s.Limits.Wake(limits.Codex)
	}
	if err := s.ScanLedgers(r.Context()); err != nil {
		writeError(w, err)
		return
	}
	homes, err := s.Homes()
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := s.Scanner.Scan(r.Context(), homes, payload.Rebuild)
	if err != nil {
		var rebuildErr *usage.RebuildRequiredError
		if errors.As(err, &rebuildErr) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": err.Error(), "rebuild_required": true,
				"kind": rebuildErr.Kind, "path": rebuildErr.Path, "detail": rebuildErr.Detail,
			})
			return
		}
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	filter, err := parseFilterIn(r.URL.Query(), s.Store.Location())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sel, err := s.selection(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	forEach := func(fn func(model.UsageEvent) error) error {
		if sel.codex {
			if err := s.Store.WalkEvents(r.Context(), filter, fn); err != nil {
				return err
			}
		}
		machine := s.Store.Machine().ID
		for _, p := range sel.ledgers {
			entries := p.Select(filter, s.location())
			for index := len(entries) - 1; index >= 0; index-- {
				if err := fn(p.Event(entries[index], machine, s.location())); err != nil {
					return err
				}
			}
		}
		return nil
	}
	format := strings.ToLower(r.URL.Query().Get("format"))
	if format == "" {
		format = "json"
	}
	stamp := time.Now().Format("20060102-150405")
	allowLongResponse(w)
	switch format {
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="token-usage-`+stamp+`.csv"`)
		w.Write([]byte{0xEF, 0xBB, 0xBF})
		writer := csv.NewWriter(w)
		_ = writer.Write([]string{
			"timestamp", "machine_id", "session_id", "turn_id", "model", "source", "agent_type",
			"project_path", "thread_title", "input", "cached_input", "cache_write_input",
			"output", "reasoning_output", "total", "provenance", "confidence", "codex_home", "service_mode", "service_tier", "mode_source", "mode_assumed",
		})
		err = forEach(func(event model.UsageEvent) error {
			return writer.Write([]string{
				formatTime(event.Timestamp), CSVText(event.MachineID), CSVText(event.SessionID),
				CSVText(event.TurnID), CSVText(event.Model),
				CSVText(event.Source), CSVText(event.AgentType), CSVText(event.ProjectPath), CSVText(event.ThreadTitle),
				strconv.FormatInt(event.Usage.Input, 10),
				strconv.FormatInt(event.Usage.CachedInput, 10),
				strconv.FormatInt(event.Usage.CacheWriteInput, 10),
				strconv.FormatInt(event.Usage.Output, 10),
				strconv.FormatInt(event.Usage.ReasoningOutput, 10),
				strconv.FormatInt(event.Usage.Total, 10),
				CSVText(event.Provenance), CSVText(event.Confidence), CSVText(event.CodexHome),
				CSVText(event.ServiceMode.ServiceMode), CSVText(event.ServiceTier), CSVText(event.ModeSource), strconv.FormatBool(event.ModeAssumed),
			})
		})
		writer.Flush()
		if err == nil {
			err = writer.Error()
		}
	case "json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="token-usage-`+stamp+`.json"`)
		w.Write([]byte("[\n"))
		first := true
		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false)
		err = forEach(func(event model.UsageEvent) error {
			if !first {
				if _, writeErr := w.Write([]byte(",\n")); writeErr != nil {
					return writeErr
				}
			}
			first = false
			return encoder.Encode(event)
		})
		if err == nil {
			_, err = w.Write([]byte("]\n"))
		}
	default:
		http.Error(w, "format 只能是 json 或 csv", http.StatusBadRequest)
		return
	}
	if err != nil {
		// Part of the file may be sent already. Breaking the connection is what
		// tells the browser that the download is not complete.
		log.Printf("export: %v", err)
		panic(http.ErrAbortHandler)
	}
}

func compactText(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return strings.TrimSpace(string(runes[:limit])) + "…"
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("只能提交一個 JSON 物件")
		}
		return err
	}
	return nil
}

func parseFilterIn(query url.Values, loc *time.Location) (model.Filter, error) {
	var filter model.Filter
	var err error
	if value := query.Get("since"); value != "" && value != "all" {
		filter.Since, err = ParseSince(value, loc)
		if err != nil {
			return filter, fmt.Errorf("since: %w", err)
		}
		if isDateOnly(value) {
			filter.SinceDate = value
		} else if strings.EqualFold(value, "today") {
			filter.SinceDate = time.Now().In(loc).Format("2006-01-02")
		}
	}
	if value := query.Get("until"); value != "" {
		filter.Until, err = parseAbsoluteTimeIn(value, loc)
		if err != nil {
			return filter, fmt.Errorf("until: %w", err)
		}
		if isDateOnly(value) {
			filter.UntilDate = value
		}
	}
	if value := query.Get("date"); value != "" {
		if !isDateOnly(value) {
			return filter, fmt.Errorf("date: 無效日期 %q", value)
		}
		dayStart, _ := time.ParseInLocation("2006-01-02", value, loc)
		dayEnd := dayStart.AddDate(0, 0, 1)
		sinceValue, untilValue := query.Get("since"), query.Get("until")
		hasAbsoluteBounds := (sinceValue != "" && sinceValue != "all" && !isDateOnly(sinceValue)) ||
			(untilValue != "" && !isDateOnly(untilValue))
		if hasAbsoluteBounds {
			filter.SinceDate, filter.UntilDate = "", ""
			if filter.Since.IsZero() || dayStart.After(filter.Since) {
				filter.Since = dayStart
			}
			if filter.Until.IsZero() || dayEnd.Before(filter.Until) {
				filter.Until = dayEnd
			}
		} else {
			if filter.SinceDate == "" || value > filter.SinceDate {
				filter.SinceDate = value
				filter.Since = dayStart
			}
			dayEndValue := dayEnd.Format("2006-01-02")
			if filter.UntilDate == "" || dayEndValue < filter.UntilDate {
				filter.UntilDate = dayEndValue
				filter.Until = dayEnd
			}
		}
	}
	// A date outside the range leaves nothing, like a range that ends before
	// it starts.
	if !filter.Since.IsZero() && !filter.Until.IsZero() && !filter.Since.Before(filter.Until) {
		return filter, fmt.Errorf("until: 結束時間必須晚於開始時間 / End time must be after start time")
	}
	filter.Mode = query.Get("mode")
	if filter.Mode != "" && filter.Mode != "regular" && filter.Mode != "fast" && filter.Mode != "unknown" {
		return filter, fmt.Errorf("mode: 不支援的模式 %q", filter.Mode)
	}
	filter.CostBasis = query.Get("cost_basis")
	if !pricing.ValidBasis(filter.CostBasis) {
		return filter, fmt.Errorf("cost_basis: 不支援的計價基準 %q", filter.CostBasis)
	}
	filter.Model = query.Get("model")
	filter.Source = query.Get("source")
	filter.AgentType = query.Get("agent_type")
	filter.Billing = query.Get("billing")
	if filter.Billing != "" && filter.Billing != "subscription" && filter.Billing != "api" {
		return filter, fmt.Errorf("billing: 不支援的計費方式 %q", filter.Billing)
	}
	filter.Project = query.Get("project")
	filter.SessionID = query.Get("session_id")
	filter.Search = strings.TrimSpace(query.Get("q"))
	if len([]rune(filter.Search)) > 200 {
		return filter, fmt.Errorf("q: 搜尋詞最多 200 個字元")
	}
	filter.Confidence = query.Get("confidence")
	return filter, nil
}

func isDateOnly(value string) bool {
	if len(value) != len("2006-01-02") {
		return false
	}
	_, err := time.Parse("2006-01-02", value)
	return err == nil
}

func ParseSince(value string, loc *time.Location) (time.Time, error) {
	now := time.Now().In(loc)
	switch strings.ToLower(value) {
	case "today":
		y, m, d := now.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, now.Location()), nil
	case "all":
		return time.Time{}, nil
	}
	if strings.HasSuffix(value, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(value, "d"))
		if err != nil || n < 0 {
			return time.Time{}, fmt.Errorf("無效天數 %q", value)
		}
		return now.AddDate(0, 0, -n), nil
	}
	if strings.HasSuffix(value, "w") {
		n, err := strconv.Atoi(strings.TrimSuffix(value, "w"))
		if err != nil || n < 0 {
			return time.Time{}, fmt.Errorf("無效週數 %q", value)
		}
		return now.AddDate(0, 0, -7*n), nil
	}
	if duration, err := time.ParseDuration(value); err == nil {
		return now.Add(-duration), nil
	}
	return parseAbsoluteTimeIn(value, loc)
}

func parseAbsoluteTimeIn(value string, loc *time.Location) (time.Time, error) {
	// datetime-local values have no offset: interpret them in the ledger's
	// accounting timezone, never in the remote browser's timezone.
	const minuteLayout = "2006-01-02T15:04"
	if len(value) == len(minuteLayout) {
		if parsed, err := time.ParseInLocation(minuteLayout, value, loc); err == nil {
			if parsed.Format(minuteLayout) != value {
				return time.Time{}, fmt.Errorf("計量時區 %s 中不存在該時間 / Time does not exist in accounting timezone: %q", loc, value)
			}
			// A repeated wall-clock minute resolves to its first occurrence.
			// Explicit RFC3339 offsets remain available for either occurrence.
			_, offset := parsed.Zone()
			for _, nearby := range []time.Time{parsed.Add(-24 * time.Hour), parsed.Add(24 * time.Hour)} {
				_, otherOffset := nearby.Zone()
				candidate := parsed.Add(time.Duration(offset-otherOffset) * time.Second)
				if candidate.Before(parsed) && candidate.In(loc).Format(minuteLayout) == value {
					parsed = candidate.In(loc)
				}
			}
			return parsed, nil
		}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if parsed, err := time.ParseInLocation(layout, value, loc); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("無法解析 %q", value)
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

func methodNotAllowed(w http.ResponseWriter, methods ...string) {
	w.Header().Set("Allow", strings.Join(methods, ", "))
	http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
}

func writeError(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

func parseInt(value string, fallback int) int {
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return n
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.Format(time.RFC3339Nano)
}

// CSVText keeps a spreadsheet from reading a text cell as a formula.
func CSVText(value string) string {
	if value == "" {
		return ""
	}
	switch value[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + value
	default:
		return value
	}
}
