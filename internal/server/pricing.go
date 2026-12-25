package server

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"slices"

	"tokenusage/internal/ledger"
	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
)

type codexPricing struct {
	Currency       string                      `json:"currency"`
	CatalogAsOf    string                      `json:"catalog_as_of"`
	Catalog        []pricing.CatalogEntry      `json:"catalog"`
	Overrides      map[string]pricing.Override `json:"overrides"`
	UnpricedModels []model.BreakdownItem       `json:"unpriced_models"`
	AutoMapped     []pricing.AutoMapping       `json:"auto_mapped"`
}

// pricedSource is the source whose prices a request is about: a ledger, or
// nil for Codex, whose rates live in the configuration.
func (s *Server) pricedSource(r *http.Request) (*ledger.Provider, error) {
	query := r.URL.Query()
	if query.Get("provider") == "" {
		return nil, nil
	}
	sel, err := s.selection(query)
	switch {
	case err != nil:
		return nil, err
	case !sel.codex:
		return sel.ledgers[0], nil
	case len(sel.ledgers) > 0:
		return nil, badRequest("provider: 定價覆寫須指定單一來源")
	}
	return nil, nil
}

func (s *Server) pricing(_ http.ResponseWriter, r *http.Request) (any, error) {
	source, err := s.pricedSource(r)
	if err != nil {
		return nil, err
	}
	if source != nil {
		return source.Pricing(r.Context())
	}
	overrides, err := s.LoadPricingOverrides()
	if err != nil {
		return nil, err
	}
	return s.codexPricing(r.Context(), overrides)
}

// savePricing replaces the overrides of one source and answers with the
// prices that then apply.
func (s *Server) savePricing(w http.ResponseWriter, r *http.Request) (any, error) {
	source, err := s.pricedSource(r)
	if err != nil {
		return nil, err
	}
	if source != nil {
		rows, err := readOverrides[[]ledger.DatedOverride](w, r)
		if err != nil {
			return nil, err
		}
		if err := source.SetOverrides(r.Context(), rows); err != nil {
			return nil, badRequest("%w", err)
		}
		return source.Pricing(r.Context())
	}
	entered, err := readOverrides[map[string]pricing.Override](w, r)
	if err != nil {
		return nil, err
	}
	overrides, err := pricing.NormalizeOverrides(entered)
	if err != nil {
		return nil, badRequest("%w", err)
	}
	if err := s.SavePricingOverrides(overrides); err != nil {
		return nil, err
	}
	return s.codexPricing(r.Context(), overrides)
}

func readOverrides[T any](w http.ResponseWriter, r *http.Request) (overrides T, err error) {
	var body struct {
		Overrides *T `json:"overrides"`
	}
	if err := readBody(w, r, &body); err != nil {
		return overrides, err
	}
	if body.Overrides == nil {
		return overrides, badRequest("請求內容必須包含 overrides")
	}
	return *body.Overrides, nil
}

func (s *Server) codexPricing(ctx context.Context, overrides map[string]pricing.Override) (codexPricing, error) {
	out := codexPricing{
		Currency: pricing.Currency, CatalogAsOf: pricing.CatalogAsOf, Catalog: pricing.Catalog(),
		Overrides: map[string]pricing.Override{}, UnpricedModels: []model.BreakdownItem{}, AutoMapped: []pricing.AutoMapping{},
	}
	maps.Copy(out.Overrides, overrides)
	items, err := s.Store.Breakdown(ctx, model.Filter{}, "model")
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	for _, item := range mergeBreakdown(items, pricing.ModelKey) {
		key := pricing.ModelKey(item.Key)
		seen[key] = true
		if target, ok := pricing.AutoTarget(key); ok {
			_, overridden := overrides[key]
			out.AutoMapped = append(out.AutoMapped, pricing.AutoMapping{Model: item.Key, Target: target, Overridden: overridden, Requests: item.Events, Tokens: item.Usage.Total})
		}
		if _, found := pricing.Resolve(item.Key, overrides); !found {
			out.UnpricedModels = append(out.UnpricedModels, item)
		}
	}
	// Saved overrides for models with no usage yet can still restore their
	// automatic mapping.
	for key := range overrides {
		if target, ok := pricing.AutoTarget(key); ok && !seen[key] {
			out.AutoMapped = append(out.AutoMapped, pricing.AutoMapping{Model: key, Target: target, Overridden: true})
		}
	}
	slices.SortStableFunc(out.AutoMapped, func(a, b pricing.AutoMapping) int {
		return cmp.Or(cmp.Compare(b.Tokens, a.Tokens), cmp.Compare(a.Model, b.Model))
	})
	return out, nil
}
