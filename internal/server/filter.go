package server

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/ledger"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// selection is the dashboard's provider switch: all, codex, claude or
// antigravity. Codex lives in the main store; the others are ledgers.
type selection struct {
	codex   bool
	ledgers []*ledger.Provider
}

func (s *Server) selection(query url.Values) (selection, error) {
	switch value := query.Get("provider"); value {
	case "", "all":
		return selection{codex: true, ledgers: s.Ledgers}, nil
	case "codex":
		return selection{codex: true}, nil
	default:
		for _, p := range s.Ledgers {
			if p.Name == value {
				return selection{ledgers: []*ledger.Provider{p}}, nil
			}
		}
		return selection{}, badRequest("provider: 不支援的來源 %q", value)
	}
}

func (s *Server) location() *time.Location { return s.Store.Location() }

// request reads what a usage request asks for: the filter and the sources.
func (s *Server) request(r *http.Request) (model.Filter, selection, error) {
	filter, err := parseFilter(r.URL.Query(), s.location())
	if err != nil {
		return filter, selection{}, badRequest("%w", err)
	}
	sel, err := s.selection(r.URL.Query())
	return filter, sel, err
}

func parseFilter(query url.Values, loc *time.Location) (model.Filter, error) {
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
			filter.SinceDate = filter.Since.Format(time.DateOnly)
		}
	}
	if value := query.Get("until"); value != "" {
		filter.Until, err = parseTime(value, loc)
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
		dayStart, _ := time.ParseInLocation(time.DateOnly, value, loc)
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
			dayEndValue := dayEnd.Format(time.DateOnly)
			if filter.UntilDate == "" || dayEndValue < filter.UntilDate {
				filter.UntilDate = dayEndValue
				filter.Until = dayEnd
			}
		}
	}
	// A date outside the range leaves nothing, like a range that ends before
	// it starts.
	if !filter.Since.IsZero() && !filter.Until.IsZero() && !filter.Since.Before(filter.Until) {
		return filter, fmt.Errorf("until: 結束時間必須晚於開始時間")
	}
	filter.Mode = query.Get("mode")
	if !slices.Contains([]string{"", "regular", "fast", "fast_only", "ultrafast", "unknown"}, filter.Mode) {
		return filter, fmt.Errorf("mode: 不支援的模式 %q", filter.Mode)
	}
	filter.Model = query.Get("model")
	filter.Source = query.Get("source")
	filter.AgentType = query.Get("agent_type")
	if filter.AgentType != "" && !slices.Contains(model.AgentTypes, filter.AgentType) {
		return filter, fmt.Errorf("agent_type: 不支援的 Agent 類型 %q", filter.AgentType)
	}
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
	if !slices.Contains([]string{"", model.ConfidenceExact, model.ConfidenceGapFallback, model.ConfidenceEstimated}, filter.Confidence) {
		return filter, fmt.Errorf("confidence: 不支援的精確度 %q", filter.Confidence)
	}
	return filter, nil
}

func isDateOnly(value string) bool {
	if len(value) != len(time.DateOnly) {
		return false
	}
	_, err := time.Parse(time.DateOnly, value)
	return err == nil
}

// ParseSince reads the start of a range: today, all, a number of days or weeks
// back such as 7d or 2w, or a time.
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
	return parseTime(value, loc)
}

func parseTime(value string, loc *time.Location) (time.Time, error) {
	// datetime-local values have no offset: interpret them in the ledger's
	// accounting timezone, never in the remote browser's timezone.
	const minuteLayout = "2006-01-02T15:04"
	if len(value) == len(minuteLayout) {
		if parsed, err := time.ParseInLocation(minuteLayout, value, loc); err == nil {
			if parsed.Format(minuteLayout) != value {
				return time.Time{}, fmt.Errorf("計量時區 %s 中不存在該時間 %q", loc, value)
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
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, time.DateOnly} {
		if parsed, err := time.ParseInLocation(layout, value, loc); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("無法解析 %q", value)
}

// hourWindow is the hours of one day a chart shows.
type hourWindow struct {
	Date  string    `json:"date"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Hours int       `json:"complete_hours"`
}

// makeHourWindow is a day in loc; complete leaves out the hours not over yet.
func makeHourWindow(date string, loc *time.Location, now time.Time, complete bool) hourWindow {
	start, _ := time.ParseInLocation(time.DateOnly, date, loc)
	end := start.AddDate(0, 0, 1)
	if complete {
		if current := store.HourStart(now.In(loc)); current.Before(end) {
			end = current
		}
		if end.Before(start) {
			end = start
		}
	}
	return hourWindow{Date: date, Start: start.UTC(), End: end.UTC(), Hours: int(end.Sub(start) / time.Hour)}
}
