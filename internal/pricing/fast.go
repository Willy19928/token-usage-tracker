package pricing

import (
	"fmt"
	"time"

	"tokenusage/internal/model"
)

const FastWeightedBasis = "codex_fast_weighted"
const FastRulesAsOf = "2026-12-12"
const FastRulesSource = "https://learn.chatgpt.com/docs/pricing?codex-pricing-speed=fast#speed-multipliers"

func ValidBasis(basis string) bool {
	return basis == "" || basis == Basis || basis == FastWeightedBasis
}

// NewBuilderForBasis prices on basis and dates usage in loc.
func NewBuilderForBasis(overrides map[string]Override, basis string, loc *time.Location) (*Builder, error) {
	if !ValidBasis(basis) {
		return nil, fmt.Errorf("不支援的計價基準 %q", basis)
	}
	b, err := NewBuilder(overrides)
	if err != nil {
		return nil, err
	}
	b.location = loc
	if basis != "" {
		b.basis = basis
	}
	return b, nil
}

// FastMultiplier returns the Fast multiplier of a model name as the built-in
// catalog resolves it.
func FastMultiplier(name string) (int64, int64, bool) {
	rate, found, err := Resolve(name, nil)
	if err != nil || !found {
		rate = ResolvedRate{CanonicalModel: name}
	}
	return fastMultiplier(rate)
}

// Deliberate allowlist; mini, Spark, future models and custom rates are not
// assigned a subscription multiplier merely by sharing a name prefix. Only
// catalog models, their aliases and dated snapshots resolve to it.
func fastMultiplier(rate ResolvedRate) (int64, int64, bool) {
	if rate.Source == localOverrideSource {
		return 0, 0, false
	}
	switch rate.CanonicalModel {
	case "gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol":
		return 2, 1, true
	case "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gpt-5.5":
		return 5, 2, true
	case "gpt-5.4":
		return 2, 1, true
	default:
		return 0, 0, false
	}
}

func evaluateWithBasis(event model.UsageEvent, overrides map[string]Override, basis string) (evaluatedEvent, error) {
	out, err := evaluateEvent(event, overrides)
	if err != nil {
		return out, err
	}
	out.mode = event.ServiceMode.Normalized().ServiceMode
	for _, n := range []int64{out.regularNano, out.cachedNano, out.cacheWriteNano, out.outputNano} {
		out.baseNano, err = checkedAdd(out.baseNano, n)
		if err != nil {
			return out, err
		}
	}
	if basis != FastWeightedBasis || out.mode != model.ModeFast || out.pricedTokens == 0 {
		return out, nil
	}
	rate, found, err := Resolve(event.Model, overrides)
	if err != nil {
		return out, err
	}
	// A resolved zero rate stays priced at zero even when no Fast multiplier
	// exists (including explicit zero-cost local overrides).
	if found && rate.InputNanoPerToken == 0 && rate.CachedNanoPerToken == 0 &&
		rate.CacheWriteNanoPerToken != nil && *rate.CacheWriteNanoPerToken == 0 && rate.OutputNanoPerToken == 0 {
		return out, nil
	}
	n, d, ok := fastMultiplier(rate)
	if !found || !ok {
		out.reasons = append(out.reasons, UnpricedReason{Kind: "fast_multiplier_missing", Model: event.Model, Tokens: out.pricedTokens, Detail: "沒有已確認的 ChatGPT Codex Fast 額度倍率"})
		out.unpricedTokens += out.pricedTokens
		out.pricedTokens = 0
		out.regularNano, out.cachedNano, out.cacheWriteNano, out.outputNano, out.baseNano = 0, 0, 0, 0, 0
		return out, nil
	}
	for _, cost := range []*int64{&out.regularNano, &out.cachedNano, &out.cacheWriteNano, &out.outputNano} {
		before := *cost
		*cost, err = tokenCost(before, 1, n, d)
		if err != nil {
			return out, err
		}
		out.surchargeNano, err = checkedAdd(out.surchargeNano, *cost-before)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}
