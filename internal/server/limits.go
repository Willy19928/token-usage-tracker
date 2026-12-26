package server

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/limits"
)

type limitsResponse struct {
	Provider      string           `json:"provider"`
	Status        limits.Status    `json:"status"`
	ClaudeEnabled *bool            `json:"claude_enabled,omitempty"`
	Accounts      []limits.Account `json:"accounts"`
	Current       []limitWindow    `json:"current"`
	Windows       []limitWindow    `json:"windows"`
}

// limitProviders are the services with limits.
var limitProviders = []string{limits.Codex, limits.Claude, limits.Antigravity}

func checkLimitProvider(provider string) error {
	if !slices.Contains(limitProviders, provider) {
		return badRequest("provider: 不支援的來源 %s", provider)
	}
	return nil
}

// limits answers with one service's accounts and windows, and the usage
// counted in each.
func (s *Server) limits(_ http.ResponseWriter, r *http.Request) (any, error) {
	provider := r.URL.Query().Get("provider")
	if err := checkLimitProvider(provider); err != nil {
		return nil, err
	}
	ctx, now := r.Context(), time.Now()
	out := limitsResponse{Provider: provider, Status: s.Limits.Status(provider), Windows: []limitWindow{}}
	var err error
	if out.Accounts, err = s.limitAccounts(ctx, provider); err != nil {
		return nil, err
	}
	latest, err := s.Limits.Store.Latest(ctx, provider, now)
	if err != nil {
		return nil, err
	}
	// Current is about signed-in accounts; unidentified ones stay in history.
	out.Current = foldLimitWindows(slices.DeleteFunc(latest, func(w limits.Window) bool {
		return strings.HasPrefix(w.Account, limits.HistoryPrefix)
	}), now)
	windows, err := s.Limits.Store.Windows(ctx, provider)
	if err != nil {
		return nil, err
	}
	// The overview shows only what is running now, not the history.
	history := r.URL.Query().Get("current_only") != "1"
	if history {
		out.Windows = foldLimitWindows(windows, now)
	}
	if provider == limits.Claude {
		enabled := s.ClaudeUsageAPI()
		out.ClaudeEnabled = &enabled
	}
	// Tokens used so far in each window and their API-equivalent cost:
	// current windows up to now, past windows up to their reset.
	usage, err := s.newLimitUsage(provider, windows, now)
	if err != nil {
		return nil, err
	}
	for i := range out.Current {
		// A current limit past its reset has no window in progress yet.
		if out.Current[i].Active {
			if err := usage.fill(ctx, &out.Current[i]); err != nil {
				return nil, err
			}
		}
	}
	for i := range out.Windows {
		if err := usage.fill(ctx, &out.Windows[i]); err != nil {
			return nil, err
		}
	}
	if history {
		s.limitCache.put(provider, usage.ended)
	}
	return out, nil
}

// limitAccounts lists a service's accounts, then the ones recorded before
// accounts were told apart.
func (s *Server) limitAccounts(ctx context.Context, provider string) ([]limits.Account, error) {
	accounts, err := s.Limits.Store.Accounts(ctx, provider)
	if err != nil {
		return nil, err
	}
	hidden, err := s.Limits.Store.HiddenAccounts(ctx, provider)
	if err != nil {
		return nil, err
	}
	for i := range accounts {
		accounts[i].Hidden = hidden[accounts[i].ID]
	}
	unknown, err := s.Limits.Store.HistoryAccounts(ctx, provider)
	return append(accounts, unknown...), err
}

type limitPoint struct {
	Time     time.Time `json:"t"`
	Percent  float64   `json:"percent"`
	ResetsAt time.Time `json:"resets_at"`
}

type limitSeries struct {
	Provider      string       `json:"provider"`
	Account       string       `json:"account"`
	Email         string       `json:"email"`
	Plan          string       `json:"plan"`
	Key           string       `json:"key"`
	Label         string       `json:"label"`
	WindowMinutes int          `json:"window_minutes"`
	Points        []limitPoint `json:"points"`
}

// limitSeries returns every limit's readings over the last days, for the
// overview chart. A change of resets_at starts a new window.
func (s *Server) limitSeries(_ http.ResponseWriter, r *http.Request) (any, error) {
	since, until, err := s.seriesRange(r.URL.Query())
	if err != nil {
		return nil, badRequest("%w", err)
	}
	ctx := r.Context()
	readings, err := s.Limits.Store.Readings(ctx, since, until)
	if err != nil {
		return nil, err
	}
	emails := map[[2]string]string{}
	for _, provider := range limitProviders {
		accounts, err := s.Limits.Store.Accounts(ctx, provider)
		if err != nil {
			return nil, err
		}
		for _, a := range accounts {
			emails[[2]string{provider, a.ID}] = a.Email
		}
	}
	series := []*limitSeries{}
	byLimit := map[[3]string]*limitSeries{}
	for _, reading := range readings {
		limit := [3]string{reading.Provider, reading.Account, reading.Key}
		item := byLimit[limit]
		if item == nil {
			item = &limitSeries{Provider: reading.Provider, Account: reading.Account, Email: emails[[2]string{reading.Provider, reading.Account}], Key: reading.Key}
			byLimit[limit] = item
			series = append(series, item)
		}
		// Not every reading names them all.
		item.Plan, item.Label = cmp.Or(reading.Plan, item.Plan), cmp.Or(reading.Label, item.Label)
		item.WindowMinutes = cmp.Or(reading.WindowMinutes, item.WindowMinutes)
		item.Points = append(item.Points, limitPoint{Time: reading.ObservedAt, Percent: reading.UsedPercent, ResetsAt: reading.ResetsAt})
	}
	return map[string]any{"since": since, "until": until, "series": series}, nil
}

// The longest range the chart draws; a year of readings is still small.
const maxLimitSeriesRange = 366 * 24 * time.Hour

// seriesRange reads either days=N (the preset buttons) or since/until in
// the formats and accounting timezone the rest of the dashboard uses.
func (s *Server) seriesRange(query url.Values) (time.Time, time.Time, error) {
	now := time.Now().UTC()
	if query.Get("since") == "" && query.Get("until") == "" {
		days := 7
		if value := query.Get("days"); value != "" {
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 1 || parsed > 90 {
				return time.Time{}, time.Time{}, fmt.Errorf("days 只能是 1 到 90")
			}
			days = parsed
		}
		return now.Add(-time.Duration(days) * 24 * time.Hour), now, nil
	}
	since, err := ParseSince(query.Get("since"), s.location())
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("since: %w", err)
	}
	until := now
	if value := query.Get("until"); value != "" {
		if until, err = parseTime(value, s.location()); err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("until: %w", err)
		}
	}
	if !since.Before(until) {
		return time.Time{}, time.Time{}, fmt.Errorf("until: 結束時間必須晚於開始時間")
	}
	if until.Sub(since) > maxLimitSeriesRange {
		return time.Time{}, time.Time{}, fmt.Errorf("區間最長 366 天")
	}
	return since.UTC(), until.UTC(), nil
}

// hideLimitAccount removes a signed-in account from the current view, or
// returns it; a newer reading of the account returns it on its own.
func (s *Server) hideLimitAccount(w http.ResponseWriter, r *http.Request) (any, error) {
	var body struct {
		Provider string `json:"provider"`
		Account  string `json:"account"`
		Hidden   *bool  `json:"hidden"`
	}
	if err := readBody(w, r, &body); err != nil {
		return nil, err
	}
	if body.Hidden == nil || body.Account == "" || strings.HasPrefix(body.Account, limits.HistoryPrefix) {
		return nil, badRequest("無效請求內容")
	}
	if err := checkLimitProvider(body.Provider); err != nil {
		return nil, err
	}
	var err error
	if *body.Hidden {
		err = s.Limits.Store.HideAccount(r.Context(), body.Provider, body.Account, time.Now())
	} else {
		err = s.Limits.Store.ShowAccount(r.Context(), body.Provider, body.Account)
	}
	return map[string]any{"provider": body.Provider, "account": body.Account, "hidden": *body.Hidden}, err
}

// switchClaudeLimits turns the reading of Claude's limits on or off.
func (s *Server) switchClaudeLimits(w http.ResponseWriter, r *http.Request) (any, error) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := readBody(w, r, &body); err != nil {
		return nil, err
	}
	if body.Enabled == nil {
		return nil, badRequest("無效請求內容")
	}
	if err := s.SetClaudeUsageAPI(*body.Enabled); err != nil {
		return nil, err
	}
	s.Limits.Wake(limits.Claude)
	return map[string]bool{"claude_enabled": *body.Enabled}, nil
}
