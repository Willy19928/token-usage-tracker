package ledger

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/pricing"
)

// DatedOverride is a user-entered date-effective rate (USD per million tokens)
// kept in the ledger state table. valid_to is exclusive.
type DatedOverride struct {
	Model string `json:"model"`
	// AliasOf prices the model as this built-in model, following its dated
	// rates. Unpriced keeps the model unpriced instead of mapping it
	// automatically. Rows with either carry no dates, threshold or rates.
	AliasOf         string   `json:"alias_of,omitempty"`
	Unpriced        bool     `json:"unpriced,omitempty"`
	ValidFrom       string   `json:"valid_from"`
	ValidTo         *string  `json:"valid_to"`
	MinPromptTokens int64    `json:"min_prompt_tokens"`
	Input           float64  `json:"input"`
	Output          float64  `json:"output"`
	CacheRead       float64  `json:"cache_read"`
	CacheWrite      float64  `json:"cache_write"`
	CacheWrite1h    *float64 `json:"cache_write_1h,omitempty"`
}

// overrides reads the saved rows. A model that was mapped or kept unpriced
// before its official rates were built in has these now.
func (l *ledgerDB) overrides(ctx context.Context, rules modelRules) ([]DatedOverride, error) {
	rows := []DatedOverride{}
	if _, err := l.state(ctx, "pricing-overrides", &rows); err != nil {
		return nil, fmt.Errorf("讀取自訂單價: %w", err)
	}
	return slices.DeleteFunc(rows, func(row DatedOverride) bool {
		return (row.AliasOf != "" || row.Unpriced) && rules.builtIn(rules.canonical(row.Model))
	}), nil
}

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
	Provider   string                `json:"provider"`
	Label      string                `json:"label"`
	Currency   string                `json:"currency"`
	Separate1h bool                  `json:"separate_1h_cache_write"`
	Catalog    []RateCard            `json:"catalog"`
	Overrides  []DatedOverride       `json:"overrides"`
	Unpriced   []UnpricedModel       `json:"unpriced_models"`
	AutoMapped []pricing.AutoMapping `json:"auto_mapped"`
	// ModelKeys has the model of every name, in lower case, that is spelled
	// otherwise.
	ModelKeys     map[string]string `json:"model_keys"`
	Notes         []string          `json:"notes"`
	PricedTokens  int64             `json:"priced_tokens"`
	UnpricedTotal int64             `json:"unpriced_tokens"`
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
func (p *Provider) Pricing(ctx context.Context) (PricingInfo, error) {
	overrides, err := p.ledger.overrides(ctx, p.rules)
	if err != nil {
		return PricingInfo{}, err
	}
	info := PricingInfo{
		Provider: p.Name, Label: p.Label, Currency: "USD", Overrides: overrides,
		Separate1h: p.separate1h, Catalog: p.rules.catalog(p.separate1h), Notes: p.notes,
		ModelKeys: map[string]string{},
	}
	// The names of one model add up under the first of them by the alphabet.
	rules := p.rules
	keyOf := func(name string) string {
		key := rules.canonical(name)
		if spelled := strings.ToLower(strings.TrimSpace(name)); spelled != key {
			info.ModelKeys[spelled] = key
		}
		return key
	}
	groups := map[[2]string]*UnpricedModel{}
	models := map[string]*pricing.AutoMapping{}
	for _, e := range p.Entries() {
		name := keyOf(e.Model)
		row := models[name]
		if row == nil {
			row = &pricing.AutoMapping{Model: e.Model}
			models[name] = row
		}
		row.Model = min(row.Model, e.Model)
		row.Requests++
		row.Tokens += e.Usage.Total
		if e.Price.Priced {
			info.PricedTokens += e.Usage.Total
			continue
		}
		info.UnpricedTotal += e.Usage.Total
		key := [2]string{name, e.Price.ReasonKind}
		group := groups[key]
		if group == nil {
			group = &UnpricedModel{Model: e.Model, ReasonKind: e.Price.ReasonKind, Reason: e.Price.Reason}
			groups[key] = group
		}
		group.Model = min(group.Model, e.Model)
		group.Requests++
		group.Tokens += e.Usage.Total
	}
	info.Unpriced = make([]UnpricedModel, 0, len(groups))
	for _, group := range groups {
		info.Unpriced = append(info.Unpriced, *group)
	}
	slices.SortFunc(info.Unpriced, func(a, b UnpricedModel) int {
		return cmp.Or(cmp.Compare(b.Tokens, a.Tokens), cmp.Compare(a.Model, b.Model), cmp.Compare(a.ReasonKind, b.ReasonKind))
	})
	// Saved rows for models with no usage yet can still restore their
	// automatic mapping.
	for _, row := range info.Overrides {
		if name := keyOf(row.Model); models[name] == nil {
			models[name] = &pricing.AutoMapping{Model: row.Model}
		}
	}
	info.AutoMapped = []pricing.AutoMapping{}
	for _, row := range models {
		target, ok := rules.auto(row.Model)
		if !ok {
			continue
		}
		_, how := rules.resolve(info.Overrides, row.Model)
		row.Target, row.Overridden = target, how != mapAuto
		info.AutoMapped = append(info.AutoMapped, *row)
	}
	slices.SortFunc(info.AutoMapped, func(a, b pricing.AutoMapping) int {
		return cmp.Or(cmp.Compare(b.Tokens, a.Tokens), cmp.Compare(a.Model, b.Model))
	})
	return info, nil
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
			_, places, _ := strings.Cut(strconv.FormatFloat(rate, 'f', -1, 64), ".")
			if !(rate >= 0 && rate <= 1e6) || len(places) > 4 {
				return fmt.Errorf("%s 的單價必須是 0 到 1,000,000 之間、最多四位小數的數字", row.Model)
			}
		}
		if row.MinPromptTokens < 0 {
			return fmt.Errorf("%s 的提示門檻不能是負數", row.Model)
		}
		clean = append(clean, row)
	}
	if err := putState(ctx, p.ledger.db, "pricing-overrides", clean); err != nil {
		return err
	}
	return p.Reload(ctx)
}
