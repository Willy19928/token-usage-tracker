package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"tokenusage/internal/ledger"
	"tokenusage/internal/limits"
	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
)

type limitUsageTotal struct {
	tokens   int64
	estimate pricing.Estimate
}

// limitUsage totals the usage of one provider's windows for one response.
type limitUsage struct {
	server    *Server
	provider  string
	overrides map[string]pricing.Override
	prices    string // names the prices in each total's key
	index     windowIndex
	apart     map[string][]geminiFamilySpan
	now       time.Time
	ledger    *ledger.Provider // nil for Codex
	// cached holds the totals of ended windows from earlier responses, and
	// ended those of this one; running holds those of windows still running.
	// Each is kept under a key naming everything it was counted from.
	cached, ended, running map[string]limitUsageTotal
}

func (s *Server) newLimitUsage(provider string, windows []limits.Window, now time.Time) (*limitUsage, error) {
	overrides, err := s.LoadPricingOverrides()
	if err != nil {
		return nil, err
	}
	prices, err := json.Marshal(overrides)
	if err != nil {
		return nil, err
	}
	u := &limitUsage{server: s, provider: provider, overrides: overrides, prices: string(prices),
		index: indexWindows(windows), now: now, ended: map[string]limitUsageTotal{}, running: map[string]limitUsageTotal{}}
	u.apart = u.index.geminiFamilySpans()
	u.cached, _ = s.limitCache.get(provider)
	for _, p := range s.Ledgers {
		if p.Name == provider {
			u.ledger = p
		}
	}
	return u, nil
}

// fill sets a window's tokens and their API-equivalent cost, when the
// provider's usage is recorded and tells what counts toward the limit.
func (u *limitUsage) fill(ctx context.Context, window *limitWindow) error {
	spans := u.apart[window.Account]
	match, ok := limitModelMatcher(u.provider, window.Keys, spans)
	if !ok || window.StartsAt.IsZero() || (u.ledger == nil && u.provider != limits.Codex) {
		return nil
	}
	since, end := u.index.span(window)
	until := minTime(end, u.now)
	ranges, state, err := u.ranges(ctx, window.Account, since, until)
	if err != nil {
		return err
	}
	keys := slices.Sorted(slices.Values(window.Keys))
	key := fmt.Sprint(u.prices, window.Account, keys, state, spans, ranges)
	total, ok := u.cached[key]
	if !ok {
		total, ok = u.running[key]
	}
	if !ok {
		if total, err = u.sum(ctx, ranges, match); err != nil {
			return err
		}
	}
	if end.After(u.now) {
		u.running[key] = total
	} else {
		u.ended[key] = total
	}
	window.Tokens, window.Estimate = &total.tokens, &total.estimate
	return nil
}

// ranges are the times within [since, until) the window's own account was the
// one in use, with the state of the usage recorded there: a total counted from
// the same ranges and state is still right.
func (u *limitUsage) ranges(ctx context.Context, account string, since, until time.Time) ([]limits.HomeRange, uint64, error) {
	if !until.After(since) {
		return nil, 0, nil
	}
	if u.provider == limits.Codex {
		// Each Codex token count is written with the snapshot that names its
		// account, in the home it was used in.
		state, err := u.server.Store.UsageRevision(ctx, since, until)
		if err != nil {
			return nil, 0, err
		}
		ranges, err := u.server.Limits.Store.CodexUsageRanges(ctx, account, since, until)
		return ranges, state, err
	}
	// Claude Code and Antigravity are signed in to one account at a time.
	state := u.ledger.Revision()
	spans, ok, err := u.server.Limits.Store.AccountRanges(ctx, u.provider, "", account, since, until)
	if err != nil {
		return nil, 0, err
	}
	if !ok {
		spans = []limits.TimeRange{{Since: since, Until: until}}
	}
	ranges := make([]limits.HomeRange, len(spans))
	for i, span := range spans {
		ranges[i].TimeRange = span
	}
	return ranges, state, nil
}

// sum totals the usage within the ranges, counting only the models match
// accepts when it is set, and prices it the way the dashboard's cost views do.
// Only subscription requests count: requests billed through an API never use a
// subscription's limits.
func (u *limitUsage) sum(ctx context.Context, ranges []limits.HomeRange, match func(string, time.Time) bool) (limitUsageTotal, error) {
	s := u.server
	builder := pricing.NewBuilder(u.overrides, s.location())
	var tokens int64
	var entries []ledger.Entry
	for _, span := range ranges {
		filter := model.Filter{Since: span.Since, Until: span.Until, Billing: "subscription", CodexHome: span.Home}
		if u.ledger == nil {
			summary, err := s.Store.Summary(ctx, filter)
			if err != nil {
				return limitUsageTotal{}, err
			}
			if err := s.Store.WalkPricingAggregates(ctx, filter, builder.Add); err != nil {
				return limitUsageTotal{}, err
			}
			tokens += summary.GrandTotal
			continue
		}
		for _, entry := range u.ledger.Select(filter, s.location()) {
			if match == nil || match(entry.Model, entry.Timestamp) {
				tokens += entry.Usage.Total
				entries = append(entries, entry)
			}
		}
	}
	if u.ledger != nil {
		if err := s.addCosts(builder, u.ledger, entries); err != nil {
			return limitUsageTotal{}, err
		}
	}
	return limitUsageTotal{tokens: tokens, estimate: builder.Report().Summary}, nil
}
