package server

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"tokenusage/internal/limits"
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

// foldLimitWindows merges Antigravity's per-model readings of one shared quota
// (same account, reset and readings), and marks windows that have not reset yet.
func foldLimitWindows(windows []limits.Window, now time.Time) []limitWindow {
	// Shared quotas report resets a few seconds apart.
	same := func(f limitWindow, w limits.Window) bool {
		return perModelQuota(w) && perModelQuota(f.members[0]) &&
			f.Account == w.Account && f.WindowMinutes == w.WindowMinutes && nearby(f.ResetsAt, w.ResetsAt) && f.EndedAt.Equal(w.EndedAt) &&
			samePercent(f.MaxPercent, w.MaxPercent) && samePercent(f.LastPercent, w.LastPercent)
	}
	out := []limitWindow{}
	for _, window := range windows {
		if i := slices.IndexFunc(out, func(f limitWindow) bool { return same(f, window) }); i >= 0 {
			out[i].Keys = append(out[i].Keys, window.Key)
			out[i].Labels = append(out[i].Labels, window.Label)
			out[i].members = append(out[i].members, window)
			continue
		}
		out = append(out, limitWindow{
			Account: window.Account, Plan: window.Plan, Keys: []string{window.Key}, Labels: []string{window.Label},
			WindowMinutes: window.WindowMinutes, StartsAt: windowStart(window), ResetsAt: window.ResetsAt, EndedAt: window.EndedAt,
			FirstSeen: window.FirstSeen, LastSeen: window.LastSeen, MaxPercent: window.MaxPercent, LastPercent: window.LastPercent,
			Active: windowEnd(window).After(now), members: []limits.Window{window},
		})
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

// samePercent compares two readings to two decimals.
func samePercent(a, b float64) bool { return math.Round(a*100) == math.Round(b*100) }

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
// keeps what was written until then (see countedUntil). A window that starts
// within another one, or at an early reset that kept the reset time, counts
// exactly from its start, so no request counts twice.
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
			// The second of the reading counts whole.
			end = minTime(countedUntil(p.Window, w).Add(time.Second), start)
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

// countedUntil is the last reading of a window that shows what it counted
// before an early reset led into next. An Antigravity window takes in nothing
// after it last grew, as its percentage tells every request apart, while a
// language server can go on reporting it for minutes. Codex rounds to whole
// percents, so a window goes on counting without growing, and each reading
// comes with a request it counted: the last one does, unless next was read by
// then or it came too long after the reset to tell of it.
func countedUntil(w, next limits.Window) time.Time {
	start := windowStart(next)
	if w.Provider == limits.Codex && w.LastSeen.After(w.GrewAt) && w.LastSeen.Before(next.FirstSeen) &&
		(w.LastSeen.Before(start) || nearby(w.LastSeen, start)) {
		return w.LastSeen
	}
	return w.GrewAt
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
