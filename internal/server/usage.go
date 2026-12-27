package server

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"time"

	"tokenusage/internal/ledger"
	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/store"
)

func (s *Server) summary(_ http.ResponseWriter, r *http.Request) (any, error) {
	filter, sel, err := s.request(r)
	if err != nil {
		return nil, err
	}
	var out model.Summary
	if sel.codex {
		if out, err = s.Store.Summary(r.Context(), filter); err != nil {
			return nil, err
		}
	}
	for _, p := range sel.ledgers {
		out = mergeSummary(out, ledger.Summary(p.Select(filter, s.location())))
	}
	return out, nil
}

func (s *Server) timeseries(_ http.ResponseWriter, r *http.Request) (any, error) {
	filter, sel, err := s.request(r)
	if err != nil {
		return nil, err
	}
	query := r.URL.Query()
	bucket := cmp.Or(query.Get("bucket"), "day")
	if bucket != "day" && bucket != "hour" {
		return nil, badRequest("bucket 只能是 day 或 hour")
	}
	var window *hourWindow
	if date := query.Get("date"); bucket == "hour" && date != "" {
		day := makeHourWindow(date, s.location(), time.Now(), query.Get("complete_hours") == "1")
		window = &day
		filter.SinceDate, filter.UntilDate = "", ""
		if filter.Until.After(day.End) {
			filter.Until = day.End
		}
	}
	points := []model.Point{}
	if sel.codex {
		if points, err = s.Store.Timeseries(r.Context(), filter, bucket); err != nil {
			return nil, err
		}
	}
	for _, p := range sel.ledgers {
		points = mergePoints(points, ledger.Timeseries(p.Select(filter, s.location()), bucket, s.location()))
	}
	return map[string]any{"bucket": bucket, "points": points, "window": window, "time_zone": s.location().String()}, nil
}

func (s *Server) breakdown(_ http.ResponseWriter, r *http.Request) (any, error) {
	filter, sel, err := s.request(r)
	if err != nil {
		return nil, err
	}
	dimension := cmp.Or(r.URL.Query().Get("dimension"), "model")
	if err := store.CheckDimension(dimension); err != nil {
		return nil, badRequest("%w", err)
	}
	items := []model.BreakdownItem{}
	if sel.codex {
		if items, err = s.Store.Breakdown(r.Context(), filter, dimension); err != nil {
			return nil, err
		}
	}
	// The ledgers record neither projects nor titles.
	if dimension != "project" && dimension != "thread" {
		for _, p := range sel.ledgers {
			items = append(items, p.Breakdown(p.Select(filter, s.location()), dimension)...)
		}
		items = mergeBreakdown(items, func(key string) string { return key })
	}
	slices.SortStableFunc(items, func(a, b model.BreakdownItem) int {
		return cmp.Or(cmp.Compare(b.Usage.Total, a.Usage.Total), cmp.Compare(a.Key, b.Key))
	})
	// The count and the total are of all, however many are asked for.
	total := int64(0)
	for _, item := range items {
		total += item.Usage.Total
	}
	shown := items[:min(len(items), number(r.URL.Query(), "limit", 25, 500))]
	return map[string]any{"dimension": dimension, "items": shown, "count": len(items), "total_tokens": total}, nil
}

// filterValues lists what the filters can be set to.
func (s *Server) filterValues(_ http.ResponseWriter, r *http.Request) (any, error) {
	sel, err := s.selection(r.URL.Query())
	if err != nil {
		return nil, err
	}
	out := store.DimensionValues{Projects: []string{}}
	if sel.codex {
		revision, err := s.Store.DataRevision(r.Context())
		if err != nil {
			return nil, err
		}
		if out, err = s.dimensionCache.load(revision, func() (store.DimensionValues, error) { return s.Store.Dimensions(r.Context()) }); err != nil {
			return nil, err
		}
	}
	var models, sources []string
	for _, p := range sel.ledgers {
		entries := p.Entries()
		for _, item := range p.Breakdown(entries, "model") {
			if item.Key != model.Unknown {
				models = append(models, item.Key)
			}
		}
		if len(entries) > 0 {
			sources = append(sources, p.Label)
		}
	}
	out.Models, out.Sources = mergeNames(out.Models, models), mergeNames(out.Sources, sources)
	return out, nil
}

func (s *Server) costEstimate(_ http.ResponseWriter, r *http.Request) (any, error) {
	filter, sel, err := s.request(r)
	if err != nil {
		return nil, err
	}
	overrides, err := s.LoadPricingOverrides()
	if err != nil {
		return nil, err
	}
	builder := pricing.NewBuilder(overrides, s.location())
	if sel.codex {
		if err := s.Store.WalkPricingAggregates(r.Context(), filter, builder.Add); err != nil {
			return nil, err
		}
	}
	for _, p := range sel.ledgers {
		if err := s.addCosts(builder, p, p.Select(filter, s.location())); err != nil {
			return nil, err
		}
	}
	report := builder.Report()
	// Custom ranges may span arbitrary dates. Keep their event totals intact
	// without allocating a zero-filled calendar for the entire interval.
	if r.URL.Query().Get("fill_days") != "0" {
		if report, err = pricing.FillDaily(report, filter.Since, filter.Until, time.Now(), s.location()); err != nil {
			return nil, badRequest("%w", err)
		}
	}
	return report, nil
}

// addCosts adds a ledger's requests to an estimate at the cost the ledger
// gave them.
func (s *Server) addCosts(builder *pricing.Builder, p *ledger.Provider, entries []ledger.Entry) error {
	machine := s.Store.Machine().ID
	for _, e := range entries {
		if err := builder.AddCost(p.Event(e, machine, s.location()), e.Price); err != nil {
			return err
		}
	}
	return nil
}

func mergeSummary(a, b model.Summary) model.Summary {
	a.Usage = a.Usage.Add(b.Usage)
	a.Modes = a.Modes.Plus(b.Modes)
	a.GrandTotal = a.Usage.Total
	a.EventCount += b.EventCount
	a.SessionCount += b.SessionCount
	if a.FirstEvent.IsZero() || (!b.FirstEvent.IsZero() && b.FirstEvent.Before(a.FirstEvent)) {
		a.FirstEvent = b.FirstEvent
	}
	if b.LastEvent.After(a.LastEvent) {
		a.LastEvent = b.LastEvent
	}
	a.CoverageIncomplete = a.CoverageIncomplete || b.CoverageIncomplete
	return a
}

// mergePoints adds points of the same start: an hour's label repeats when
// clocks go back.
func mergePoints(a, b []model.Point) []model.Point {
	byKey := make(map[int64]int, len(a))
	out := append([]model.Point{}, a...)
	for index, point := range out {
		byKey[point.Time.Unix()] = index
	}
	for _, point := range b {
		if index, ok := byKey[point.Time.Unix()]; ok {
			current := &out[index]
			current.Usage = current.Usage.Add(point.Usage)
			current.Modes = current.Modes.Plus(point.Modes)
			continue
		}
		byKey[point.Time.Unix()] = len(out)
		out = append(out, point)
	}
	ledger.SortPoints(out)
	return out
}

// mergeBreakdown adds up the items name tells are the same, under the name of
// the first one.
func mergeBreakdown(items []model.BreakdownItem, name func(string) string) []model.BreakdownItem {
	byName := make(map[string]int, len(items))
	out := make([]model.BreakdownItem, 0, len(items))
	for _, item := range items {
		if index, ok := byName[name(item.Key)]; ok {
			current := &out[index]
			current.Usage = current.Usage.Add(item.Usage)
			current.Modes = current.Modes.Plus(item.Modes)
			current.Events += item.Events
			current.Sessions += item.Sessions
			continue
		}
		byName[name(item.Key)] = len(out)
		out = append(out, item)
	}
	return out
}

// mergeNames joins two lists of names, each name once, in an order regardless
// of the case of their letters. Names that differ only in it stay apart, as the
// filters compare names exactly.
func mergeNames(a, b []string) []string {
	out := append(append([]string{}, a...), b...)
	slices.SortFunc(out, func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a), strings.ToLower(b)), cmp.Compare(a, b))
	})
	return slices.Compact(out)
}
