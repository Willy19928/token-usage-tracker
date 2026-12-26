package ledger

import (
	"math"
	"slices"
	"sort"
	"time"

	"tokenusage/internal/pricing"
)

const (
	anthropicPricingSource = "https://platform.claude.com/docs/en/about-claude/pricing"
	geminiPricingSource    = "https://aistudio.google.com/docs/pricing"
)

// rateRow is one built-in rate in USD per million tokens, effective from
// ValidFrom for a request whose prompt reaches MinPromptTokens. Write1h is
// the one-hour cache write, for a ledger that prices it apart.
type rateRow struct {
	Model                                         string
	ValidFrom                                     time.Time
	MinPromptTokens                               int64
	Input, Output, CacheRead, CacheWrite, Write1h float64
	source                                        string
}

func mustDate(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return parsed
}

// Anthropic official Standard API rates (USD per million tokens), effective
// from each model's verified date. The 10/7 announcement explicitly changed
// Sonnet cache pricing; it is not back-applied. Models whose rate has never
// changed since release start at claudeLaunchRate, since no usage can predate
// the release itself.
var claudeRateCards = []rateRow{
	{Model: "claude-fable-5-2", ValidFrom: claudeLaunchRate, Input: 8, Output: 40, CacheRead: .2, CacheWrite: 10, Write1h: 16},
	{Model: "claude-mythos-5-2", ValidFrom: claudeLaunchRate, Input: 8, Output: 40, CacheRead: .2, CacheWrite: 10, Write1h: 16},
	{Model: "claude-mythos-5-1", ValidFrom: claudeLaunchRate, Input: 10, Output: 50, CacheRead: .25, CacheWrite: 12.5, Write1h: 20},
	{Model: "claude-fable-5-1", ValidFrom: claudeLaunchRate, Input: 10, Output: 50, CacheRead: .25, CacheWrite: 12.5, Write1h: 20},
	{Model: "claude-fable-5", ValidFrom: claudeLaunchRate, Input: 10, Output: 50, CacheRead: 1, CacheWrite: 12.5, Write1h: 20},
	{Model: "claude-mythos-5", ValidFrom: claudeLaunchRate, Input: 10, Output: 50, CacheRead: 1, CacheWrite: 12.5, Write1h: 20},
	{Model: "claude-opus-5-6", ValidFrom: claudeLaunchRate, Input: 4, Output: 20, CacheRead: .2, CacheWrite: 5, Write1h: 8},
	{Model: "claude-sonnet-5-6", ValidFrom: claudeLaunchRate, Input: 2, Output: 10, CacheRead: .1, CacheWrite: 2.5, Write1h: 4},
	{Model: "claude-opus-5", ValidFrom: claudeLaunchRate, Input: 5, Output: 25, CacheRead: .5, CacheWrite: 6.25, Write1h: 10},
	{Model: "claude-opus-4-8", ValidFrom: claudeLaunchRate, Input: 5, Output: 25, CacheRead: .5, CacheWrite: 6.25, Write1h: 10},
	{Model: "claude-opus-4-7", ValidFrom: claudeLaunchRate, Input: 5, Output: 25, CacheRead: .5, CacheWrite: 6.25, Write1h: 10},
	{Model: "claude-opus-4-6", ValidFrom: mustDate("2026-02-05T00:00:00Z"), Input: 5, Output: 25, CacheRead: .5, CacheWrite: 6.25, Write1h: 10},
	{Model: "claude-opus-4-5", ValidFrom: claudeLaunchRate, Input: 5, Output: 25, CacheRead: .5, CacheWrite: 6.25, Write1h: 10},
	{Model: "claude-opus-4-1", ValidFrom: claudeLaunchRate, Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75, Write1h: 30},
	{Model: "claude-opus-4", ValidFrom: claudeLaunchRate, Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75, Write1h: 30},
	{Model: "claude-sonnet-5", ValidFrom: claudeLaunchRate, Input: 2, Output: 10, CacheRead: .2, CacheWrite: 2.5, Write1h: 4},
	{Model: "claude-sonnet-4-6", ValidFrom: claudeLaunchRate, Input: 3, Output: 15, CacheRead: .3, CacheWrite: 3.75, Write1h: 6},
	{Model: "claude-sonnet-4-5", ValidFrom: claudeLaunchRate, Input: 3, Output: 15, CacheRead: .3, CacheWrite: 3.75, Write1h: 6},
	{Model: "claude-sonnet-4", ValidFrom: claudeLaunchRate, Input: 3, Output: 15, CacheRead: .3, CacheWrite: 3.75, Write1h: 6},
	{Model: "claude-haiku-4-5", ValidFrom: claudeLaunchRate, Input: 1, Output: 5, CacheRead: .1, CacheWrite: 1.25, Write1h: 2},
	{Model: "claude-opus-5-5", ValidFrom: mustDate("2026-09-22T00:00:00Z"), Input: 4, Output: 20, CacheRead: .2, CacheWrite: 5, Write1h: 8},
	{Model: "claude-sonnet-5-5", ValidFrom: mustDate("2026-09-28T00:00:00Z"), Input: 2, Output: 10, CacheRead: .1, CacheWrite: 2.5, Write1h: 4},
	{Model: "claude-haiku-5-5", ValidFrom: mustDate("2026-10-07T00:00:00Z"), Input: .1, Output: .5, CacheRead: .01, CacheWrite: .125, Write1h: .2},
	{Model: "claude-haiku-5-5", ValidFrom: mustDate("2026-10-07T00:00:00Z"), MinPromptTokens: 100001, Input: .5, Output: 2.5, CacheRead: .05, CacheWrite: .625, Write1h: 1},
}

var claudeLaunchRate = mustDate("2025-01-01T00:00:00Z")

// Fast mode is priced at 2× standard on these models only.
var claudeFastModels = map[string]bool{"claude-fable-5-2": true, "claude-mythos-5-2": true, "claude-opus-5-6": true, "claude-opus-5-5": true, "claude-opus-5": true, "claude-opus-4-8": true}

// Public Standard API equivalent, never subscription charges.
// Verified 2026-12-27.
// From 2027-01-12 cache writes on all Gemini 4 models cost 1.25x base input.
// Gemini Helium is one: it succeeds Gemini 4 Hydrogen, and Antigravity serves
// it as gemini-4-helium. Gemini 3.5 Flash-Lite is a model of its own, not a
// variant of Gemini 3.8 Flash.
var geminiRateCards = []rateRow{
	{Model: "gemini-4-carbon", ValidFrom: mustDate("2026-11-10T00:00:00Z"), Input: 2, Output: 10, CacheRead: .1},
	{Model: "gemini-4-carbon", ValidFrom: mustDate("2026-12-01T00:00:00Z"), Input: 4, Output: 20, CacheRead: .2},
	{Model: "gemini-4-carbon", ValidFrom: gemini4CacheWrites, Input: 4, Output: 20, CacheRead: .2, CacheWrite: 5},
	{Model: "gemini-4-hydrogen", ValidFrom: mustDate("2026-11-12T00:00:00Z"), Input: 1.5, Output: 7.5, CacheRead: .075},
	{Model: "gemini-4-hydrogen", ValidFrom: gemini4CacheWrites, Input: 1.5, Output: 7.5, CacheRead: .075, CacheWrite: 1.875},
	{Model: "gemini-4-neon", ValidFrom: mustDate("2026-11-18T00:00:00Z"), Input: 3, Output: 15, CacheRead: .15},
	{Model: "gemini-4-neon", ValidFrom: gemini4CacheWrites, Input: 3, Output: 15, CacheRead: .15, CacheWrite: 3.75},
	{Model: "gemini-helium", ValidFrom: mustDate("2026-12-18T00:00:00Z"), Input: 1.5, Output: 7.5, CacheRead: .075},
	{Model: "gemini-helium", ValidFrom: gemini4CacheWrites, Input: 1.5, Output: 7.5, CacheRead: .075, CacheWrite: 1.875},
	{Model: "gemini-3.1-pro", ValidFrom: mustDate("2026-02-19T00:00:00Z"), Input: 2, Output: 12, CacheRead: .2},
	{Model: "gemini-3.1-pro", ValidFrom: mustDate("2026-02-19T00:00:00Z"), MinPromptTokens: 200001, Input: 4, Output: 18, CacheRead: .4},
	{Model: "gemini-4-argon", ValidFrom: mustDate("2026-10-13T00:00:00Z"), Input: 2, Output: 10, CacheRead: .1},
	{Model: "gemini-4-argon", ValidFrom: mustDate("2026-12-01T00:00:00Z"), Input: 4, Output: 20, CacheRead: .2},
	{Model: "gemini-4-argon", ValidFrom: gemini4CacheWrites, Input: 4, Output: 20, CacheRead: .2, CacheWrite: 5},
	{Model: "gemini-3.8-flash", ValidFrom: mustDate("2026-09-02T00:00:00Z"), Input: .75, Output: 3.75, CacheRead: .075},
	{Model: "gemini-3.8-flash", ValidFrom: mustDate("2027-01-01T00:00:00Z"), Input: 1.5, Output: 7.5, CacheRead: .15},
	{Model: "gemini-3.6-flash", ValidFrom: mustDate("2026-07-21T00:00:00Z"), Input: 1.5, Output: 7.5, CacheRead: .15},
	{Model: "gemini-3.6-flash", ValidFrom: mustDate("2026-08-13T00:00:00Z"), Input: .75, Output: 3.75, CacheRead: .075},
	{Model: "gemini-3.6-flash", ValidFrom: mustDate("2027-01-01T00:00:00Z"), Input: 1.5, Output: 7.5, CacheRead: .15},
	{Model: "gemini-3.5-flash-lite", ValidFrom: mustDate("2026-07-21T00:00:00Z"), Input: .3, Output: 2.5, CacheRead: .03},
	{Model: "gemini-3.1-flash-lite", ValidFrom: mustDate("2026-03-03T00:00:00Z"), Input: .25, Output: 1.5, CacheRead: .025},
	{Model: "gemini-3-flash", ValidFrom: mustDate("2025-12-17T00:00:00Z"), Input: .5, Output: 3, CacheRead: .05},
	{Model: "gemini-2.5-flash-lite", ValidFrom: mustDate("2025-07-22T00:00:00Z"), Input: .1, Output: .4, CacheRead: .01},
}

var gemini4CacheWrites = mustDate("2027-01-12T00:00:00Z")

// Claude models Antigravity serves, at Anthropic's own rates. Antigravity
// reports no cache duration, so cache writes take the five-minute rate.
var agClaudeModels = []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-5", "claude-sonnet-5-5", "claude-opus-4-6", "claude-sonnet-4-6"}

func claudeRows(models []string) []rateRow {
	var out []rateRow
	for _, row := range claudeRateCards {
		if slices.Contains(models, row.Model) {
			out = append(out, row)
		}
	}
	return out
}

// fromSource copies rows tagged with the price page they were checked against.
func fromSource(source string, rows []rateRow) []rateRow {
	out := make([]rateRow, len(rows))
	for index, row := range rows {
		row.source = source
		out[index] = row
	}
	return out
}

// How a model's price is chosen.
const (
	mapBuiltIn  = "builtin"  // the model has built-in rates
	mapAlias    = "alias"    // the user mapped it to a built-in model
	mapAuto     = "auto"     // its name automatically maps to a built-in model
	mapCustom   = "custom"   // the user entered dated rates
	mapUnpriced = "unpriced" // the user kept it unpriced
	mapNone     = "none"     // nothing prices it
)

// modelRules is how one ledger names and prices its built-in models:
// canonical turns a reported name into a rate-card key, and rates holds its
// built-in rows.
type modelRules struct {
	canonical func(string) string
	rates     []rateRow
	models    map[string]bool
}

func newModelRules(canonical func(string) string, rates []rateRow) modelRules {
	models := map[string]bool{}
	for _, row := range rates {
		models[row.Model] = true
	}
	return modelRules{canonical: canonical, rates: rates, models: models}
}

// builtIn reports a key with built-in rates.
func (m modelRules) builtIn(key string) bool { return m.models[key] }

var (
	claudeRules      = newModelRules(claudeCanonical, fromSource(anthropicPricingSource, claudeRateCards))
	antigravityRules = newModelRules(agCanonical, append(fromSource(geminiPricingSource, geminiRateCards),
		fromSource(anthropicPricingSource, claudeRows(agClaudeModels))...))
)

// auto returns the built-in model an unknown name maps to automatically.
func (m modelRules) auto(name string) (string, bool) {
	if m.builtIn(m.canonical(name)) {
		return "", false
	}
	return pricing.AutoMatch(name, func(part string) (string, bool) {
		key := m.canonical(part)
		return key, m.builtIn(key)
	})
}

// resolve returns the rate-card key that prices name and how it was chosen.
// Saved rows win over built-in rates and automatic mapping. A model with dated
// rates is not mapped: outside their dates it has its built-in rates, if any,
// and is unpriced otherwise.
func (m modelRules) resolve(rows []DatedOverride, name string) (string, string) {
	key := m.canonical(name)
	custom := false
	for _, row := range rows {
		if m.canonical(row.Model) != key {
			continue
		}
		switch {
		case row.Unpriced:
			return key, mapUnpriced
		case row.AliasOf != "":
			return row.AliasOf, mapAlias
		default:
			custom = true
		}
	}
	switch {
	case custom:
		return key, mapCustom
	case m.builtIn(key):
		return key, mapBuiltIn
	}
	if target, ok := m.auto(name); ok {
		return target, mapAuto
	}
	return key, mapNone
}

// rate returns the newest row for key in effect at at whose prompt
// threshold is met. Each ledger counts its own prompt size.
func (m modelRules) rate(key string, at time.Time, prompt int64) *rateRow {
	var card *rateRow
	for index := range m.rates {
		c := &m.rates[index]
		if c.Model != key || c.ValidFrom.After(at) || prompt < c.MinPromptTokens {
			continue
		}
		if card == nil || c.ValidFrom.After(card.ValidFrom) || (c.ValidFrom.Equal(card.ValidFrom) && c.MinPromptTokens > card.MinPromptTokens) {
			card = c
		}
	}
	return card
}

// pickOverride selects the newest effective row whose prompt threshold is met.
func pickOverride(rows []DatedOverride, modelName, day string, prompt int64, canonical func(string) string) *DatedOverride {
	var matches []DatedOverride
	for _, row := range rows {
		if row.AliasOf != "" || row.Unpriced {
			continue
		}
		if canonical(row.Model) != canonical(modelName) || row.ValidFrom > day || prompt < row.MinPromptTokens {
			continue
		}
		if row.ValidTo != nil && *row.ValidTo != "" && day >= *row.ValidTo {
			continue
		}
		matches = append(matches, row)
	}
	if len(matches) == 0 {
		return nil
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].ValidFrom != matches[j].ValidFrom {
			return matches[i].ValidFrom > matches[j].ValidFrom
		}
		return matches[i].MinPromptTokens > matches[j].MinPromptTokens
	})
	return &matches[0]
}

// rateFor returns the rate of a request at at with this prompt size: the
// user's own, which manual then is, or the built-in one. Without either, or
// when the user keeps the model unpriced, rate is nil and none says why.
func (m modelRules) rateFor(overrides []DatedOverride, name string, at time.Time, loc *time.Location, prompt int64) (rate *rateRow, manual *DatedOverride, none pricing.Cost) {
	key, how := m.resolve(overrides, name)
	if how == mapUnpriced {
		return nil, nil, unpriced("manual_unpriced", "已手動設為未定價")
	}
	if manual = pickOverride(overrides, name, dayIn(at, loc), prompt, m.canonical); manual != nil {
		rate = &rateRow{Input: manual.Input, Output: manual.Output, CacheRead: manual.CacheRead, CacheWrite: manual.CacheWrite}
		if manual.CacheWrite1h != nil {
			rate.Write1h = *manual.CacheWrite1h
		}
		return rate, manual, pricing.Cost{}
	}
	if rate = m.rate(key, at, prompt); rate == nil {
		none = unpriced("unverified_rate", "模型或使用日期尚無已核實費率")
	}
	return rate, nil, none
}

// times is the rate of a request billed at a multiple of it.
func (r rateRow) times(factor float64) rateRow {
	for _, rate := range []*float64{&r.Input, &r.Output, &r.CacheRead, &r.CacheWrite, &r.Write1h} {
		*rate *= factor
	}
	return r
}

// price is what the counts cost at this rate; write1h of the cache writes
// last an hour.
func (r rateRow) price(t totals, write1h int64) pricing.Cost {
	return pricing.Cost{Priced: true, Nano: usdNano(t.Input, r.Input) + usdNano(t.Cached, r.CacheRead) +
		usdNano(t.CacheCreation-write1h, r.CacheWrite) + usdNano(write1h, r.Write1h) + usdNano(t.Output+t.Reasoning, r.Output)}
}

// usdNano converts tokens × USD-per-million into nano-USD.
func usdNano(tokens int64, perMillion float64) int64 {
	return int64(math.Round(float64(tokens) * perMillion * 1000))
}

func unpriced(kind, reason string) pricing.Cost {
	return pricing.Cost{ReasonKind: kind, Reason: reason}
}

// dayIn is the calendar day a dated rate set in the pricing dialog is
// matched on: the measurement time zone's, as for Codex.
func dayIn(value time.Time, loc *time.Location) string { return value.In(loc).Format("2006-01-02") }
