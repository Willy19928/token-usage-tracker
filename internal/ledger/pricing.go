package ledger

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"tokenusage/internal/pricing"
)

// RateCard is one built-in rate row in USD per million tokens, as shown in the
// pricing dialog. CacheWrite1h is set only where the source prices it apart.
type RateCard struct {
	Model           string   `json:"model"`
	ValidFrom       string   `json:"valid_from"`
	MinPromptTokens int64    `json:"min_prompt_tokens"`
	Input           float64  `json:"input"`
	Output          float64  `json:"output"`
	CacheRead       float64  `json:"cache_read"`
	CacheWrite      float64  `json:"cache_write"`
	CacheWrite1h    *float64 `json:"cache_write_1h,omitempty"`
	Source          string   `json:"source"`
}

// UnpricedModel groups saved requests that no rate covers, by model and reason.
type UnpricedModel struct {
	Model      string `json:"model"`
	ReasonKind string `json:"reason_kind"`
	Reason     string `json:"reason"`
	Requests   int64  `json:"requests"`
	Tokens     int64  `json:"tokens"`
}

// PricingInfo is a ledger's rate catalog, user overrides and unpriced usage.
type PricingInfo struct {
	Provider      string                `json:"provider"`
	Label         string                `json:"label"`
	Currency      string                `json:"currency"`
	Separate1h    bool                  `json:"separate_1h_cache_write"`
	Catalog       []RateCard            `json:"catalog"`
	Overrides     []DatedOverride       `json:"overrides"`
	Unpriced      []UnpricedModel       `json:"unpriced_models"`
	AutoMapped    []pricing.AutoMapping `json:"auto_mapped"`
	Notes         []string              `json:"notes"`
	PricedTokens  int64                 `json:"priced_tokens"`
	UnpricedTotal int64                 `json:"unpriced_tokens"`
}

const (
	anthropicPricingSource = "https://platform.claude.com/docs/en/about-claude/pricing"
	geminiPricingSource    = "https://ai.google.dev/gemini-api/docs/pricing"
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

// fromSource copies rows tagged with the price page they were checked against.
func fromSource(source string, rows []rateRow) []rateRow {
	out := make([]rateRow, len(rows))
	for index, row := range rows {
		row.source = source
		out[index] = row
	}
	return out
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

// catalog lists the built-in rates as the pricing dialog shows them.
func (m modelRules) catalog(separate1h bool) []RateCard {
	out := make([]RateCard, 0, len(m.rates))
	for _, c := range m.rates {
		validFrom := c.ValidFrom.UTC().Format("2006-01-02")
		if c.ValidFrom.Equal(claudeLaunchRate) {
			validFrom = "" // unchanged since the model's release
		}
		card := RateCard{
			Model: c.Model, ValidFrom: validFrom, MinPromptTokens: c.MinPromptTokens,
			Input: c.Input, Output: c.Output, CacheRead: c.CacheRead, CacheWrite: c.CacheWrite, Source: c.source,
		}
		if separate1h {
			write1h := c.Write1h
			card.CacheWrite1h = &write1h
		}
		out = append(out, card)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		if out[i].ValidFrom != out[j].ValidFrom {
			return out[i].ValidFrom < out[j].ValidFrom
		}
		return out[i].MinPromptTokens < out[j].MinPromptTokens
	})
	return out
}

// Pricing reports the built-in rates, saved overrides and currently unpriced
// usage of this ledger.
func (p *Provider) Pricing(ctx context.Context) PricingInfo {
	info := PricingInfo{
		Provider: p.Name, Label: p.Label, Currency: "USD", Overrides: p.ledger.overrides(ctx),
		Separate1h: p.separate1h, Catalog: p.rules.catalog(p.separate1h), Notes: p.notes,
	}
	if info.Overrides == nil {
		info.Overrides = []DatedOverride{}
	}
	groups := map[[2]string]*UnpricedModel{}
	type usageCount struct{ requests, tokens int64 }
	byModel := map[string]*usageCount{}
	for _, e := range p.Entries() {
		count := byModel[e.Model]
		if count == nil {
			count = &usageCount{}
			byModel[e.Model] = count
		}
		count.requests++
		count.tokens += e.Usage.Total
		if e.Price.Priced {
			info.PricedTokens += e.Usage.Total
			continue
		}
		info.UnpricedTotal += e.Usage.Total
		key := [2]string{e.Model, e.Price.ReasonKind}
		group := groups[key]
		if group == nil {
			group = &UnpricedModel{Model: e.Model, ReasonKind: e.Price.ReasonKind, Reason: e.Price.Reason}
			groups[key] = group
		}
		group.Requests++
		group.Tokens += e.Usage.Total
	}
	info.Unpriced = make([]UnpricedModel, 0, len(groups))
	for _, group := range groups {
		info.Unpriced = append(info.Unpriced, *group)
	}
	sort.Slice(info.Unpriced, func(i, j int) bool { return info.Unpriced[i].Tokens > info.Unpriced[j].Tokens })
	rules := p.rules
	info.AutoMapped = []pricing.AutoMapping{}
	seen := map[string]bool{}
	add := func(name string, count *usageCount) {
		key := rules.canonical(name)
		if seen[key] {
			return
		}
		seen[key] = true
		target, ok := rules.auto(name)
		if !ok {
			return
		}
		_, how := rules.resolve(info.Overrides, name)
		row := pricing.AutoMapping{Model: name, Target: target, Overridden: how != mapAuto}
		if count != nil {
			row.Requests, row.Tokens = count.requests, count.tokens
		}
		info.AutoMapped = append(info.AutoMapped, row)
	}
	for name, count := range byModel {
		add(name, count)
	}
	// Saved rows for models with no usage yet can still restore their
	// automatic mapping.
	for _, row := range info.Overrides {
		add(row.Model, nil)
	}
	sort.SliceStable(info.AutoMapped, func(i, j int) bool {
		if info.AutoMapped[i].Tokens != info.AutoMapped[j].Tokens {
			return info.AutoMapped[i].Tokens > info.AutoMapped[j].Tokens
		}
		return info.AutoMapped[i].Model < info.AutoMapped[j].Model
	})
	return info
}

// SetOverrides validates and replaces this ledger's user-entered rates, then
// reprices every saved request.
func (p *Provider) SetOverrides(ctx context.Context, rows []DatedOverride) error {
	rules := p.rules
	clean := make([]DatedOverride, 0, len(rows))
	mapped := map[string]bool{} // models with an alias or unpriced row
	rated := map[string]bool{}  // models with dated rates
	for index, row := range rows {
		row.Model = strings.TrimSpace(row.Model)
		if row.Model == "" {
			return fmt.Errorf("第 %d 筆覆寫缺少模型名稱", index+1)
		}
		key := rules.canonical(row.Model)
		if row.AliasOf != "" || row.Unpriced {
			if row.AliasOf != "" && row.Unpriced {
				return fmt.Errorf("%s 不能同時設為未定價和對應內建模型", row.Model)
			}
			if rules.builtIn(key) {
				return fmt.Errorf("內建模型 %s 不能對應到其他模型或設為未定價", row.Model)
			}
			if mapped[key] || rated[key] {
				return fmt.Errorf("%s 只能有一筆對應或未定價設定，且不能同時填自訂單價", row.Model)
			}
			if row.AliasOf != "" {
				target := rules.canonical(row.AliasOf)
				if !rules.builtIn(target) {
					return fmt.Errorf("%s 的對應模型 %s 不是內建模型", row.Model, row.AliasOf)
				}
				row.AliasOf = target
			}
			mapped[key] = true
			clean = append(clean, DatedOverride{Model: row.Model, AliasOf: row.AliasOf, Unpriced: row.Unpriced})
			continue
		}
		if mapped[key] {
			return fmt.Errorf("%s 只能有一筆對應或未定價設定，且不能同時填自訂單價", row.Model)
		}
		rated[key] = true
		if _, err := time.Parse("2006-01-02", row.ValidFrom); err != nil {
			return fmt.Errorf("%s 的生效日必須是 YYYY-MM-DD", row.Model)
		}
		if row.ValidTo != nil {
			if *row.ValidTo == "" {
				row.ValidTo = nil
			} else if _, err := time.Parse("2006-01-02", *row.ValidTo); err != nil || *row.ValidTo <= row.ValidFrom {
				return fmt.Errorf("%s 的結束日必須是晚於生效日的 YYYY-MM-DD", row.Model)
			}
		}
		rates := []float64{row.Input, row.Output, row.CacheRead, row.CacheWrite}
		if row.CacheWrite1h != nil {
			rates = append(rates, *row.CacheWrite1h)
		}
		for _, rate := range rates {
			if rate < 0 || rate > 1e6 || math.IsNaN(rate) || math.IsInf(rate, 0) {
				return fmt.Errorf("%s 的單價必須是 0 到 1,000,000 之間的數字", row.Model)
			}
		}
		if row.MinPromptTokens < 0 {
			return fmt.Errorf("%s 的提示門檻不能是負數", row.Model)
		}
		clean = append(clean, row)
	}
	tx, err := p.ledger.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := putState(ctx, tx, "pricing-overrides", clean); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return p.Reload(ctx)
}
