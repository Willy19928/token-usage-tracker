package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/ledger"
	"tokenusage/internal/limits"
	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
)

// limitWindow is one window on the page. Antigravity reports several models
// that share one quota, so identical readings are folded into one row.
type limitWindow struct {
	Account       string    `json:"account"`
	Plan          string    `json:"plan"`
	Keys          []string  `json:"keys"`
	Labels        []string  `json:"labels"`
	WindowMinutes int       `json:"window_minutes"`
	StartsAt      time.Time `json:"starts_at,omitzero"`
	ResetsAt      time.Time `json:"resets_at"`
	EndedAt       time.Time `json:"ended_at,omitzero"` // an early reset ended it before ResetsAt
	FirstSeen     time.Time `json:"first_seen"`
	LastSeen      time.Time `json:"last_seen"`
	MaxPercent    float64   `json:"max_percent"`
	LastPercent   float64   `json:"last_percent"`
	Active        bool      `json:"active"`
	// members are the limits' own windows, one per key.
	members []limits.Window
	Tokens  *int64 `json:"tokens,omitempty"`
	// The API-equivalent cost of the same usage, priced like the dashboard.
	Estimate *pricing.Estimate `json:"estimate,omitempty"`
}

type limitsResponse struct {
	Provider      string           `json:"provider"`
	Status        limits.Status    `json:"status"`
	ClaudeEnabled *bool            `json:"claude_enabled,omitempty"`
	Accounts      []limits.Account `json:"accounts"`
	Current       []limitWindow    `json:"current"`
	Windows       []limitWindow    `json:"windows"`
}

func (s *Server) handleLimits(w http.ResponseWriter, r *http.Request) {
	if s.Limits == nil {
		http.Error(w, "額度紀錄無法使用", http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/api/v1/limits/claude":
		s.handleClaudeLimitsSetting(w, r)
		return
	case "/api/v1/limits/series":
		s.handleLimitSeries(w, r)
		return
	case "/api/v1/limits/hidden":
		s.handleLimitHidden(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	provider := r.URL.Query().Get("provider")
	switch provider {
	case limits.Codex, limits.Claude, limits.Antigravity:
	default:
		http.Error(w, "provider: 不支援的來源 "+provider, http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	windows, err := s.Limits.Store.Windows(ctx, provider)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	accounts, err := s.Limits.Store.Accounts(ctx, provider)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	unknown, err := s.Limits.Store.HistoryAccounts(ctx, provider)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	now := time.Now()
	latest, err := s.Limits.Store.Latest(ctx, provider, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Current is about signed-in accounts; unidentified ones stay in history.
	kept := latest[:0]
	for _, window := range latest {
		if !strings.HasPrefix(window.Account, limits.HistoryPrefix) {
			kept = append(kept, window)
		}
	}
	latest = kept
	hidden, err := s.Limits.Store.HiddenAccounts(ctx, provider)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for i := range accounts {
		accounts[i].Hidden = hidden[accounts[i].ID]
	}
	out := limitsResponse{Provider: provider, Status: s.Limits.Status(provider), Accounts: append(accounts, unknown...),
		Current: foldLimitWindows(latest, now)}
	// The overview shows only what is running now, not the history.
	currentOnly := r.URL.Query().Get("current_only") == "1"
	if !currentOnly {
		out.Windows = foldLimitWindows(windows, now)
	}
	if out.Accounts == nil {
		out.Accounts = []limits.Account{}
	}
	if out.Current == nil {
		out.Current = []limitWindow{}
	}
	if out.Windows == nil {
		out.Windows = []limitWindow{}
	}
	if provider == limits.Claude && s.ClaudeUsageAPI != nil {
		enabled := s.ClaudeUsageAPI()
		out.ClaudeEnabled = &enabled
	}
	// Tokens used so far in each window and their API-equivalent cost:
	// current windows up to now, past windows up to their reset.
	overrides, err := s.pricingOverrides()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	usage, err := s.newLimitUsage(ctx, provider, overrides, windows, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for n, list := range [][]limitWindow{out.Current, out.Windows} {
		for i := range list {
			// A current limit past its reset has no window in progress yet.
			if list[i].StartsAt.IsZero() || (n == 0 && !list[i].Active) {
				continue
			}
			if err := usage.fill(ctx, &list[i]); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
	}
	if !currentOnly {
		s.limitUsageCache.put(provider, usage.ended)
	}
	writeJSON(w, http.StatusOK, out)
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

// handleLimitSeries returns every limit's readings over the last days, for
// the overview chart. A change of resets_at starts a new window.
func (s *Server) handleLimitSeries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	since, until, err := s.limitSeriesRange(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	readings, err := s.Limits.Store.Readings(ctx, since, until)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	emails := map[string]string{}
	for _, provider := range []string{limits.Codex, limits.Claude, limits.Antigravity} {
		accounts, err := s.Limits.Store.Accounts(ctx, provider)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, a := range accounts {
			emails[provider+"|"+a.ID] = a.Email
		}
	}
	series := []limitSeries{}
	index := map[string]int{}
	for _, reading := range readings {
		id := reading.Provider + "|" + reading.Account + "|" + reading.Key
		i, ok := index[id]
		if !ok {
			i = len(series)
			index[id] = i
			series = append(series, limitSeries{Provider: reading.Provider, Account: reading.Account,
				Email: emails[reading.Provider+"|"+reading.Account], Key: reading.Key})
		}
		item := &series[i]
		item.Plan, item.Label, item.WindowMinutes = reading.Plan, reading.Label, reading.WindowMinutes
		item.Points = append(item.Points, limitPoint{Time: reading.ObservedAt, Percent: reading.UsedPercent, ResetsAt: reading.ResetsAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"since": since, "until": until, "series": series})
}

// The longest range the chart draws; a year of readings is still small.
const maxLimitSeriesRange = 366 * 24 * time.Hour

// limitSeriesRange reads either days=N (the preset buttons) or since/until in
// the formats and accounting timezone the rest of the dashboard uses.
func (s *Server) limitSeriesRange(query url.Values) (time.Time, time.Time, error) {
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
	loc := time.Local
	if s.Store != nil {
		loc = s.location()
	}
	since, err := ParseSince(query.Get("since"), loc)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("since: %w", err)
	}
	until := now
	if value := query.Get("until"); value != "" {
		if until, err = parseAbsoluteTimeIn(value, loc); err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("until: %w", err)
		}
	}
	if !since.Before(until) {
		return time.Time{}, time.Time{}, fmt.Errorf("until: 結束時間必須晚於開始時間 / End time must be after start time")
	}
	if until.Sub(since) > maxLimitSeriesRange {
		return time.Time{}, time.Time{}, fmt.Errorf("區間最長 366 天")
	}
	return since.UTC(), until.UTC(), nil
}

// handleLimitHidden removes a signed-in account from the current view, or
// returns it; a newer reading of the account returns it on its own.
func (s *Server) handleLimitHidden(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Provider string `json:"provider"`
		Account  string `json:"account"`
		Hidden   *bool  `json:"hidden"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || body.Hidden == nil ||
		body.Account == "" || strings.HasPrefix(body.Account, limits.HistoryPrefix) {
		http.Error(w, "無效請求內容", http.StatusBadRequest)
		return
	}
	switch body.Provider {
	case limits.Codex, limits.Claude, limits.Antigravity:
	default:
		http.Error(w, "provider: 不支援的來源 "+body.Provider, http.StatusBadRequest)
		return
	}
	var err error
	if *body.Hidden {
		err = s.Limits.Store.HideAccount(r.Context(), body.Provider, body.Account, time.Now())
	} else {
		err = s.Limits.Store.ShowAccount(r.Context(), body.Provider, body.Account)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": body.Provider, "account": body.Account, "hidden": *body.Hidden})
}

func (s *Server) handleClaudeLimitsSetting(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || s.SetClaudeUsageAPI == nil {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || body.Enabled == nil {
		http.Error(w, "無效請求內容", http.StatusBadRequest)
		return
	}
	if err := s.SetClaudeUsageAPI(*body.Enabled); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.Limits.Wake(limits.Claude)
	writeJSON(w, http.StatusOK, map[string]bool{"claude_enabled": *body.Enabled})
}

// foldLimitWindows merges Antigravity's per-model readings of one shared quota
// (same account, reset and readings), and marks windows that have not reset yet.
func foldLimitWindows(windows []limits.Window, now time.Time) []limitWindow {
	var out []limitWindow
	// Shared quotas report resets a few seconds apart, so compare them within
	// the store's tolerance rather than by fixed time buckets.
	same := func(f limitWindow, w limits.Window) bool {
		gap := f.ResetsAt.Sub(w.ResetsAt)
		return f.Account == w.Account && f.WindowMinutes == w.WindowMinutes && gap <= 2*time.Minute && gap >= -2*time.Minute && f.EndedAt.Equal(w.EndedAt) &&
			formatPercent(f.MaxPercent) == formatPercent(w.MaxPercent) && formatPercent(f.LastPercent) == formatPercent(w.LastPercent)
	}
	for _, window := range windows {
		folded := false
		for i := range out {
			if perModelQuota(window) && perModelQuota(limits.Window{Provider: window.Provider, Key: out[i].Keys[0]}) && same(out[i], window) {
				out[i].Keys = append(out[i].Keys, window.Key)
				out[i].Labels = append(out[i].Labels, window.Label)
				out[i].members = append(out[i].members, window)
				folded = true
				break
			}
		}
		if folded {
			continue
		}
		entry := limitWindow{
			Account: window.Account, Plan: window.Plan, Keys: []string{window.Key}, Labels: []string{window.Label},
			WindowMinutes: window.WindowMinutes, ResetsAt: window.ResetsAt, FirstSeen: window.FirstSeen,
			LastSeen: window.LastSeen, MaxPercent: window.MaxPercent, LastPercent: window.LastPercent,
			EndedAt: window.EndedAt, Active: window.ResetsAt.After(now) && (window.EndedAt.IsZero() || window.EndedAt.After(now)),
		}
		entry.StartsAt, entry.members = windowStart(window), []limits.Window{window}
		out = append(out, entry)
	}
	for i := range out {
		sort.Strings(out[i].Labels)
	}
	return out
}

// perModelQuota says a window is one model's view of a quota it may share.
// Antigravity's summary buckets, Claude's limits and Codex's windows are each
// their own quota, and two of them never merge, even when both are untouched
// and report the same sliding reset.
func perModelQuota(w limits.Window) bool {
	return w.Provider == limits.Antigravity && !strings.HasSuffix(w.Key, "-5h") && !strings.HasSuffix(w.Key, "-weekly")
}

func formatPercent(value float64) string {
	return strconv.FormatFloat(math.Round(value*100)/100, 'f', -1, 64)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// windowStart is when a window began: at an early reset, else a full window
// before its reset. It is zero for a window of unknown length.
func windowStart(w limits.Window) time.Time {
	switch {
	case !w.StartedAt.IsZero():
		return w.StartedAt
	case w.WindowMinutes > 0:
		return w.ResetsAt.Add(-time.Duration(w.WindowMinutes) * time.Minute)
	}
	return time.Time{}
}

// windowEnd is when a window stopped counting: its reset, or earlier when it
// ended before it.
func windowEnd(w limits.Window) time.Time {
	if !w.EndedAt.IsZero() {
		return minTime(w.ResetsAt, w.EndedAt)
	}
	return w.ResetsAt
}

// windowLead is how long before its reported start a window's first request
// can be written. Codex and Antigravity start a window when its first request
// is counted and report the reset from then, while the request is written when
// it was sent (Codex also drops the milliseconds).
const windowLead = 90 * time.Second

// usageWindow is a window with the span of usage that counts toward it.
type usageWindow struct {
	limits.Window
	since, until time.Time
}

// windowIndex holds a provider's windows by account and limit.
type windowIndex map[string][]usageWindow

func windowKey(w limits.Window) string { return w.Account + "\x00" + w.Key }

func indexWindows(windows []limits.Window) windowIndex {
	ix := windowIndex{}
	for _, w := range windows {
		key := windowKey(w)
		ix[key] = append(ix[key], usageWindow{Window: w})
	}
	for _, list := range ix {
		for i := range list {
			list[i].since, list[i].until = ix.usageSince(list[i].Window), windowEnd(list[i].Window)
		}
		// A window's last seconds belong to the one its reset led into, from
		// where that one starts counting.
		for i := range list {
			w, end := &list[i], windowEnd(list[i].Window)
			for _, next := range list {
				if nearby(end, windowStart(next.Window)) && next.since.After(w.since) && next.since.Before(w.until) {
					w.until = next.since
				}
			}
		}
	}
	ix.retireFamilies()
	return ix
}

// nearby says whether two times are one reset, reported seconds apart.
func nearby(a, b time.Time) bool { return a.Sub(b).Abs() <= 2*time.Minute }

// sameWindow says whether two readings of a limit are of one window: its reset
// is rounded differently from reading to reading.
func sameWindow(a, b limits.Window) bool {
	return nearby(a.ResetsAt, b.ResetsAt) && a.StartedAt.Equal(b.StartedAt)
}

// usageSince is when usage starts counting toward a window. A Codex or
// Antigravity window takes in the requests written up to windowLead before its
// start, back to where the same limit's previous window ended. One that ended
// in an early reset did so with the request that started this window, so it
// keeps what was written until it last grew. A window that starts within
// another one, or at an early reset Claude reported, counts exactly from its
// start, so no request counts twice.
func (ix windowIndex) usageSince(w limits.Window) time.Time {
	start := windowStart(w)
	if !w.StartedAt.IsZero() || start.IsZero() || (w.Provider != limits.Codex && w.Provider != limits.Antigravity) {
		return start
	}
	since := start.Add(-windowLead)
	for _, p := range ix[windowKey(w)] {
		if sameWindow(p.Window, w) || !windowStart(p.Window).Before(start) {
			continue
		}
		end := windowEnd(p.Window)
		if end.Before(p.ResetsAt) && nearby(end, start) {
			// GrewAt is the second of a reading that counts whole.
			end = minTime(p.GrewAt.Add(time.Second), start)
		}
		if !end.Before(start) {
			return start
		}
		if end.After(since) {
			since = end
		}
	}
	return since
}

// span is the usage that counts toward a window on the page: that of its
// limits' own windows, or, for one with no usage recorded yet, from its start.
func (ix windowIndex) span(window *limitWindow) (since, until time.Time) {
	for i, w := range window.members {
		start, end := ix.usageSince(w), windowEnd(w)
		for _, known := range ix[windowKey(w)] {
			if known.ResetsAt.Equal(w.ResetsAt) && known.StartedAt.Equal(w.StartedAt) {
				start, end = known.since, known.until
			}
		}
		if i == 0 || start.After(since) {
			since = start
		}
		if i == 0 || end.Before(until) {
			until = end
		}
	}
	return since, until
}

// geminiFamilySpan is a time a Gemini model family had an Antigravity bucket
// of its own, apart from the shared Gemini ones.
type geminiFamilySpan struct {
	family     string
	start, end time.Time
}

// geminiFamily names the model family of an Antigravity bucket kept apart
// from the shared Gemini buckets ("gemini-argon-wtu-weekly" is "argon"). A
// generation number ("gemini-4-argon-weekly") is not a family.
func geminiFamily(key string) string {
	bucket, _, _ := strings.Cut(strings.ToLower(key), ":")
	rest, ok := strings.CutPrefix(bucket, "gemini-")
	if !ok {
		return ""
	}
	trimmed := strings.TrimSuffix(strings.TrimSuffix(rest, "-weekly"), "-5h")
	if trimmed == rest {
		return ""
	}
	rest = trimmed
	for _, part := range strings.Split(rest, "-") {
		if part != "" && strings.Trim(part, "0123456789.") != "" {
			return part
		}
	}
	return ""
}

// sharedGemini says whether a bucket is one of the shared Gemini buckets.
func sharedGemini(bucket string) bool {
	return strings.HasPrefix(bucket, "gemini-weekly") || strings.HasPrefix(bucket, "gemini-5h")
}

// inGeminiFamily says whether a model is of a Gemini family: the family is a
// whole part of its name, so "argon" is not found in other words.
func inGeminiFamily(model, family string) bool {
	return strings.Contains(model, "gemini") && slices.Contains(strings.Split(model, "-"), family)
}

// retireFamilies ends the buckets of families taken back into the shared ones.
// When Antigravity regroups a family, the shared buckets start new windows,
// while a language server can report the family's bucket for minutes more: that
// bucket stopped counting when the first of those windows began. Such a window
// outlives the bucket, and the bucket no longer grew once it was read. It was
// read only after the bucket, or, when another language server reported it
// first, cut the shared limit's previous window short.
func (ix windowIndex) retireFamilies() {
	for _, list := range ix {
		for i := range list {
			w := &list[i]
			if w.Provider != limits.Antigravity || geminiFamily(w.Key) == "" || w.EndedAt.IsZero() || resetEarly(list, w.Window) {
				continue
			}
			for key, shared := range ix {
				account, bucket, _ := strings.Cut(key, "\x00")
				if account != w.Account || !sharedGemini(strings.ToLower(bucket)) {
					continue
				}
				for _, s := range shared {
					start := windowStart(s.Window)
					regrouped := !s.FirstSeen.Before(w.LastSeen) || slices.ContainsFunc(shared, func(p usageWindow) bool {
						return !p.EndedAt.IsZero() && nearby(p.EndedAt, start) && !sameWindow(p.Window, s.Window)
					})
					if regrouped && start.After(windowStart(w.Window)) && windowEnd(s.Window).After(w.EndedAt) &&
						!w.GrewAt.After(s.FirstSeen) && s.since.After(w.since) && s.since.Before(w.until) {
						w.until = s.since
					}
				}
			}
		}
	}
}

// resetEarly says whether another of the limit's windows began when w ended:
// an early reset, which leaves the limit in place.
func resetEarly(list []usageWindow, w limits.Window) bool {
	return slices.ContainsFunc(list, func(next usageWindow) bool {
		return nearby(windowStart(next.Window), w.EndedAt) && !sameWindow(next.Window, w)
	})
}

// geminiFamilySpans lists, per account, when each family had its own bucket.
// While it does, its models use neither shared bucket.
func (ix windowIndex) geminiFamilySpans() map[string][]geminiFamilySpan {
	out := map[string][]geminiFamilySpan{}
	for _, list := range ix {
		for _, w := range list {
			if family := geminiFamily(w.Key); w.Provider == limits.Antigravity && family != "" {
				out[w.Account] = append(out[w.Account], geminiFamilySpan{family: family, start: w.since, end: w.until})
			}
		}
	}
	for _, spans := range out {
		sort.Slice(spans, func(i, j int) bool {
			if !spans[i].start.Equal(spans[j].start) {
				return spans[i].start.Before(spans[j].start)
			}
			return spans[i].family < spans[j].family
		})
	}
	return out
}

// limitModelMatcher says which models a limit counts at a given time. A nil
// matcher counts every model; ok is false for limits on a surface rather than
// on models, whose usage the ledgers cannot separate. Antigravity's shared
// Gemini buckets count every Gemini model except one while its family had a
// bucket of its own, as Antigravity regroups its models from time to time.
func limitModelMatcher(provider string, keys []string, apart []geminiFamilySpan) (match func(model string, at time.Time) bool, ok bool) {
	var parts []func(string, time.Time) bool
	modelOnly := func(f func(string) bool) func(string, time.Time) bool {
		return func(model string, _ time.Time) bool { return f(model) }
	}
	for _, key := range keys {
		key = strings.ToLower(key)
		switch provider {
		case limits.Claude:
			switch {
			case key == "five_hour" || key == "seven_day":
				return nil, true
			case key == "seven_day_opus":
				parts = append(parts, modelOnly(containsAny("opus")))
			case key == "seven_day_sonnet":
				parts = append(parts, modelOnly(containsAny("sonnet")))
			case strings.HasPrefix(key, "weekly_scoped:") || strings.HasPrefix(key, "session_scoped:"):
				id := key[strings.Index(key, ":")+1:]
				if id == "" || strings.Contains(id, "cowork") || strings.Contains(id, "app") {
					return nil, false
				}
				parts = append(parts, modelOnly(containsAny(id)))
			default:
				return nil, false
			}
		case limits.Antigravity:
			bucket, _, _ := strings.Cut(key, ":")
			family := geminiFamily(bucket)
			switch {
			case family != "":
				parts = append(parts, modelOnly(func(model string) bool { return inGeminiFamily(model, family) }))
			case sharedGemini(bucket):
				parts = append(parts, func(model string, at time.Time) bool {
					if !strings.Contains(model, "gemini") {
						return false
					}
					for _, span := range apart {
						if inGeminiFamily(model, span.family) && !at.Before(span.start) && at.Before(span.end) {
							return false
						}
					}
					return true
				})
			case strings.HasPrefix(bucket, "3p-"):
				parts = append(parts, modelOnly(containsAny("claude", "gpt")))
			default:
				// Older Antigravity names each model family itself.
				parts = append(parts, modelOnly(func(model string) bool { return strings.HasPrefix(model, bucket) }))
			}
		default:
			return nil, true
		}
	}
	if len(parts) == 0 {
		return nil, true
	}
	return func(model string, at time.Time) bool {
		model = strings.ToLower(model)
		for _, part := range parts {
			if part(model, at) {
				return true
			}
		}
		return false
	}, true
}

func containsAny(words ...string) func(string) bool {
	return func(model string) bool {
		for _, word := range words {
			if strings.Contains(model, word) {
				return true
			}
		}
		return false
	}
}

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

func (s *Server) newLimitUsage(ctx context.Context, provider string, overrides map[string]pricing.Override,
	windows []limits.Window, now time.Time) (*limitUsage, error) {
	prices, err := json.Marshal(overrides)
	if err != nil {
		return nil, err
	}
	u := &limitUsage{server: s, provider: provider, overrides: overrides, prices: fmt.Sprintf("%x", sha256.Sum256(prices)),
		index: indexWindows(windows), now: now, ended: map[string]limitUsageTotal{}, running: map[string]limitUsageTotal{}}
	u.apart = u.index.geminiFamilySpans()
	u.cached, _ = s.limitUsageCache.get(provider)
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
	if !ok || u.server.Store == nil || (u.ledger == nil && u.provider != limits.Codex) {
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
	// The dashboard's cost views all count Fast mode at its credit multiplier.
	builder, err := pricing.NewBuilderForBasis(u.overrides, pricing.FastWeightedBasis, s.location())
	if err != nil {
		return limitUsageTotal{}, err
	}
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
		if err := s.ledgerPrice(builder, u.ledger, entries); err != nil {
			return limitUsageTotal{}, err
		}
	}
	return limitUsageTotal{tokens: tokens, estimate: builder.Report().Summary}, nil
}
