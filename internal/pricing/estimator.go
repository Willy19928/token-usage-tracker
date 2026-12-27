package pricing

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"tokenusage/internal/model"
)

// Cost is what a request costs in nano-USD. Without a price, Priced is false
// and the reason says why.
type Cost struct {
	Priced             bool
	Nano               int64
	ReasonKind, Reason string
}

// UnpricedReason is why some tokens are left out of an estimate.
type UnpricedReason struct {
	Kind   string `json:"kind"`
	Model  string `json:"model,omitempty"`
	Tokens int64  `json:"tokens"`
	Detail string `json:"detail"`
}

// Estimate is what usage would cost at public API prices, with Fast mode at
// its credit multiplier.
type Estimate struct {
	USD            string `json:"usd"`
	RegularModeUSD string `json:"regular_mode_usd"`
	// FastModeUSD holds what Ultrafast costs too.
	FastModeUSD      string           `json:"fast_mode_usd"`
	UltrafastModeUSD string           `json:"ultrafast_mode_usd"`
	PricedTokens     int64            `json:"priced_tokens"`
	UnpricedTokens   int64            `json:"unpriced_tokens"`
	CoverageRatio    float64          `json:"coverage_ratio"`
	Reasons          []UnpricedReason `json:"reasons,omitempty"`
}

type ReportPoint struct {
	Modes    model.ModeUsage  `json:"modes"`
	Date     string           `json:"date"`
	Time     time.Time        `json:"time"`
	Usage    model.TokenUsage `json:"usage"`
	Estimate Estimate         `json:"estimate"`
}

type ModelEstimate struct {
	Modes    model.ModeUsage  `json:"modes"`
	Key      string           `json:"key"`
	Usage    model.TokenUsage `json:"usage"`
	Estimate Estimate         `json:"estimate"`
}

type Report struct {
	FastRulesAsOf string          `json:"fast_rules_as_of"`
	CatalogAsOf   string          `json:"catalog_as_of"`
	Modes         model.ModeUsage `json:"modes"`
	Summary       Estimate        `json:"summary"`
	Points        []ReportPoint   `json:"points"`
	Models        []ModelEstimate `json:"models"`
}

// Builder adds up the cost of requests, in all, by day and by model.
type Builder struct {
	location  *time.Location
	overrides map[string]Override
	summary   aggregate
	points    map[string]*aggregate
	models    map[string]*aggregate
}

// NewBuilder prices with the user's overrides and dates usage in loc.
func NewBuilder(overrides map[string]Override, loc *time.Location) *Builder {
	return &Builder{location: loc, overrides: overrides, points: map[string]*aggregate{}, models: map[string]*aggregate{}}
}

// Add prices a Codex request, or several added up that are priced alike. long
// says that each had a long context.
func (b *Builder) Add(event model.UsageEvent, long bool) error {
	priced, err := evaluate(event, long, b.overrides)
	if err != nil {
		return err
	}
	return b.add(event, priced)
}

// AddCost takes a request in at the cost its own source gave it, which holds
// any speed multiplier already.
func (b *Builder) AddCost(event model.UsageEvent, cost Cost) error {
	out := evaluated{usage: event.Usage, mode: event.ServiceMode.Normalized().ServiceMode}
	if cost.Priced {
		out.nano, out.priced = cost.Nano, event.Usage.Total
	} else {
		out.leaveOut(max(event.Usage.Total, 0), cost.ReasonKind, event.Model, cost.Reason)
	}
	return b.add(event, out)
}

func (b *Builder) add(event model.UsageEvent, priced evaluated) error {
	to := []*aggregate{&b.summary, at(b.models, cmp.Or(strings.TrimSpace(event.Model), model.Unknown))}
	if !event.Timestamp.IsZero() {
		to = append(to, at(b.points, cmp.Or(event.LocalDate, event.Timestamp.In(b.location).Format(time.DateOnly))))
	}
	for _, sum := range to {
		if err := sum.add(priced); err != nil {
			return err
		}
	}
	return nil
}

func at(sums map[string]*aggregate, key string) *aggregate {
	if sums[key] == nil {
		sums[key] = &aggregate{}
	}
	return sums[key]
}

func (b *Builder) Report() Report {
	points := make([]ReportPoint, 0, len(b.points))
	for date, sum := range b.points {
		// A point starts at its local midnight, as the days without usage do.
		start, _ := time.ParseInLocation(time.DateOnly, date, b.location)
		points = append(points, ReportPoint{Date: date, Time: start.UTC(), Usage: sum.usage, Modes: sum.modes, Estimate: sum.estimate()})
	}
	slices.SortFunc(points, func(a, b ReportPoint) int { return cmp.Compare(a.Date, b.Date) })
	models := make([]ModelEstimate, 0, len(b.models))
	for name, sum := range b.models {
		models = append(models, ModelEstimate{Key: name, Usage: sum.usage, Modes: sum.modes, Estimate: sum.estimate()})
	}
	slices.SortFunc(models, func(a, b ModelEstimate) int {
		return cmp.Or(cmp.Compare(b.Usage.Total, a.Usage.Total), cmp.Compare(a.Key, b.Key))
	})
	return Report{FastRulesAsOf: FastRulesAsOf, CatalogAsOf: CatalogAsOf,
		Modes: b.summary.modes, Summary: b.summary.estimate(), Points: points, Models: models}
}

// FillDaily inserts quiet zero-value points for local natural days. The until
// bound remains exclusive when it lands exactly at local midnight.
func FillDaily(report Report, since, until, now time.Time, loc *time.Location) (Report, error) {
	localDay := func(value time.Time) time.Time {
		local := value.In(loc)
		return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	}
	var start time.Time
	if !since.IsZero() {
		start = localDay(since)
	} else if len(report.Points) > 0 {
		start, _ = time.ParseInLocation(time.DateOnly, report.Points[0].Date, loc)
	}
	if start.IsZero() {
		return report, nil
	}
	end := localDay(now).AddDate(0, 0, 1)
	if !until.IsZero() {
		if end = localDay(until); !until.Equal(end) {
			end = end.AddDate(0, 0, 1)
		}
	}
	existing := make(map[string]ReportPoint, len(report.Points))
	for _, point := range report.Points {
		existing[point.Date] = point
	}
	const maxPoints = 5000
	points := []ReportPoint{}
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		if len(points) == maxPoints {
			return Report{}, fmt.Errorf("每日費用範圍超過 %d 天", maxPoints)
		}
		date := day.Format(time.DateOnly)
		point, ok := existing[date]
		if !ok {
			point = ReportPoint{Date: date, Time: day.UTC(), Estimate: aggregate{}.estimate()}
		}
		points = append(points, point)
	}
	report.Points = points
	return report, nil
}

// evaluated is what one request adds to an estimate.
type evaluated struct {
	usage            model.TokenUsage
	mode             string
	nano             int64
	priced, unpriced int64
	reasons          []UnpricedReason
}

func (e *evaluated) leaveOut(tokens int64, kind, name, detail string) {
	e.unpriced += tokens
	e.reasons = append(e.reasons, UnpricedReason{Kind: kind, Model: name, Tokens: tokens, Detail: detail})
}

// evaluate prices a Codex request at the API prices of its model, for a long
// context or not. An error means that its numbers are too large to add up.
func evaluate(event model.UsageEvent, long bool, overrides map[string]Override) (evaluated, error) {
	usage, name := event.Usage, strings.TrimSpace(event.Model)
	out := evaluated{usage: usage, mode: event.ServiceMode.Normalized().ServiceMode}
	invalid := func() (evaluated, error) {
		out.leaveOut(max(usage.Total, 0), "invalid_token_categories", name, "Token 分類關係不一致，未參與費用估算")
		return out, nil
	}
	if !usage.NonNegative() {
		return invalid()
	}
	split, err := checkedAdd(usage.Input, usage.Output)
	if err != nil {
		return out, fmt.Errorf("Input 與 Output Token 合計溢出: %w", err)
	}
	if usage.Total == 0 {
		usage.Total, out.usage.Total = split, split
	}
	if usage.CachedInput > usage.Input || usage.CacheWriteInput > usage.Input-usage.CachedInput ||
		usage.ReasoningOutput > usage.Output || (split > 0 && split != usage.Total) {
		return invalid()
	}
	rate, found := Resolve(name, overrides)
	if split == 0 && usage.Total > 0 {
		// A free model needs no split to price a bare total; a paid one does.
		if found && rate.free() {
			out.priced = usage.Total
		} else {
			out.leaveOut(usage.Total, "missing_token_categories", name, "只有累計總量，缺少 Input 與 Output 拆分")
		}
		return out, nil
	}
	if !found {
		out.leaveOut(usage.Total, "unknown_model", name, "沒有公開 API 單價或本機定價覆寫")
		return out, nil
	}
	if long {
		rate = rate.longContext()
	}
	weight := multiple{1, 1}
	if !rate.free() {
		switch out.mode {
		case model.ModeFast:
			weight = rate.Fast
		case model.ModeUltrafast:
			weight = rate.Ultrafast
		}
	}
	add := func(tokens, nanoPerToken int64) {
		if err != nil || tokens == 0 {
			return
		}
		out.priced += tokens
		if nanoPerToken > math.MaxInt64/tokens {
			err = fmt.Errorf("費用計算溢出")
			return
		}
		var cost int64
		if cost, err = weight.of(tokens * nanoPerToken); err == nil {
			out.nano, err = checkedAdd(out.nano, cost)
		}
	}
	add(usage.Input-usage.CachedInput-usage.CacheWriteInput, rate.Input)
	add(usage.CachedInput, rate.Cached)
	add(usage.Output, rate.Output)
	if rate.CacheWrite != nil {
		add(usage.CacheWriteInput, *rate.CacheWrite)
	} else if usage.CacheWriteInput > 0 {
		out.leaveOut(usage.CacheWriteInput, "cache_write_rate_missing", name, "官方模型頁未公開 Cache Write 單價")
	}
	if err == nil && weight == (multiple{}) && out.priced > 0 {
		kind, detail := "fast_multiplier_missing", "沒有已確認的 ChatGPT Codex Fast 額度倍率"
		if out.mode == model.ModeUltrafast {
			kind, detail = "ultrafast_multiplier_missing", "沒有已確認的 ChatGPT Codex Ultrafast 額度倍率"
		}
		out.leaveOut(out.priced, kind, name, detail)
		out.priced = 0
	}
	return out, err
}

// multiple is a multiplier as a fraction; its zero value is an unknown one.
type multiple struct{ numerator, denominator int64 }

// of is the amount times the multiple, rounded half up; an unknown multiple
// gives nothing.
func (m multiple) of(amount int64) (int64, error) {
	if m.denominator == 0 {
		return 0, nil
	}
	if amount > math.MaxInt64/m.numerator {
		return 0, fmt.Errorf("費用計算溢出")
	}
	amount *= m.numerator
	whole, rest := amount/m.denominator, amount%m.denominator
	if rest >= m.denominator-rest {
		whole++
	}
	return whole, nil
}

// aggregate adds up evaluated requests.
type aggregate struct {
	usage                 model.TokenUsage
	modes                 model.ModeUsage
	regularNano, fastNano int64
	ultrafastNano         int64 // a part of fastNano
	priced, unpriced      int64
	reasons               map[UnpricedReason]int64 // tokens by reason
}

func (a *aggregate) add(e evaluated) error {
	nano, ultrafast := &a.regularNano, int64(0)
	if model.Accelerated(e.mode) {
		nano = &a.fastNano
	}
	if e.mode == model.ModeUltrafast {
		ultrafast = e.nano
	}
	for _, sum := range []struct {
		to    *int64
		value int64
	}{
		{&a.usage.Input, e.usage.Input}, {&a.usage.CachedInput, e.usage.CachedInput},
		{&a.usage.CacheWriteInput, e.usage.CacheWriteInput}, {&a.usage.Output, e.usage.Output},
		{&a.usage.ReasoningOutput, e.usage.ReasoningOutput}, {&a.usage.Total, e.usage.Total},
		{nano, e.nano}, {&a.ultrafastNano, ultrafast}, {&a.priced, e.priced}, {&a.unpriced, e.unpriced},
	} {
		var err error
		if *sum.to, err = checkedAdd(*sum.to, sum.value); err != nil {
			return err
		}
	}
	if _, err := checkedAdd(a.regularNano, a.fastNano); err != nil {
		return err
	}
	a.modes.Add(e.usage, e.mode)
	for _, reason := range e.reasons {
		if a.reasons == nil {
			a.reasons = map[UnpricedReason]int64{}
		}
		tokens := reason.Tokens
		reason.Tokens = 0
		a.reasons[reason] += tokens
	}
	return nil
}

func (a aggregate) estimate() Estimate {
	out := Estimate{
		USD: formatNanoUSD(a.regularNano + a.fastNano), RegularModeUSD: formatNanoUSD(a.regularNano),
		FastModeUSD: formatNanoUSD(a.fastNano), UltrafastModeUSD: formatNanoUSD(a.ultrafastNano),
		PricedTokens: a.priced, UnpricedTokens: a.unpriced,
	}
	if total := a.priced + a.unpriced; total > 0 {
		out.CoverageRatio = float64(a.priced) / float64(total)
	}
	for reason, tokens := range a.reasons {
		reason.Tokens = tokens
		out.Reasons = append(out.Reasons, reason)
	}
	slices.SortFunc(out.Reasons, func(a, b UnpricedReason) int {
		return cmp.Or(cmp.Compare(b.Tokens, a.Tokens), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Model, b.Model), cmp.Compare(a.Detail, b.Detail))
	})
	return out
}

func checkedAdd(left, right int64) (int64, error) {
	if (right > 0 && left > math.MaxInt64-right) || (right < 0 && left < math.MinInt64-right) {
		return 0, fmt.Errorf("費用或 Token 累計溢出")
	}
	return left + right, nil
}

func formatNanoUSD(value int64) string {
	return fmt.Sprintf("%d.%09d", value/1_000_000_000, value%1_000_000_000)
}
