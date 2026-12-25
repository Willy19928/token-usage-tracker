package pricing

import (
	"fmt"
	"maps"
	"strings"
)

// Override is a price or a mapping the user set for a model.
type Override struct {
	// Unpriced keeps a model unpriced that would otherwise map to a built-in
	// model automatically.
	Unpriced                     bool   `json:"unpriced,omitempty"`
	AliasOf                      string `json:"alias_of,omitempty"`
	InputUSDPerMillion           string `json:"input_usd_per_million,omitempty"`
	CachedInputUSDPerMillion     string `json:"cached_input_usd_per_million,omitempty"`
	CacheWriteInputUSDPerMillion string `json:"cache_write_input_usd_per_million,omitempty"`
	OutputUSDPerMillion          string `json:"output_usd_per_million,omitempty"`
}

// WithoutBuiltInOverrides drops saved overrides for models that now have a
// built-in official price. A model without a price could be given one locally;
// once a later version prices it, the official price applies instead, and the
// saved entry must not stop the configuration from loading.
func WithoutBuiltInOverrides(input map[string]Override) map[string]Override {
	out := maps.Clone(input)
	maps.DeleteFunc(out, func(name string, _ Override) bool { return fixed(name) })
	return out
}

// fixed says whether a model has an official price, which the user cannot
// change.
func fixed(name string) bool {
	entry, ok := builtIn(name)
	return ok && entry.Model != autoReview
}

// NormalizeOverrides checks overrides as entered and gives them in the form
// they are saved and looked up in.
func NormalizeOverrides(input map[string]Override) (map[string]Override, error) {
	if len(input) == 0 {
		return nil, nil
	}
	out := make(map[string]Override, len(input))
	for rawModel, raw := range input {
		model := strings.ToLower(strings.TrimSpace(rawModel))
		if model == "" || len(model) > 200 || strings.ContainsAny(model, "\x00\r\n") {
			return nil, fmt.Errorf("無效定價覆寫模型 %q", rawModel)
		}
		if _, exists := out[model]; exists {
			return nil, fmt.Errorf("重複定價覆寫模型 %q", model)
		}
		raw.AliasOf = strings.ToLower(strings.TrimSpace(raw.AliasOf))
		raw.InputUSDPerMillion = strings.TrimSpace(raw.InputUSDPerMillion)
		raw.CachedInputUSDPerMillion = strings.TrimSpace(raw.CachedInputUSDPerMillion)
		raw.CacheWriteInputUSDPerMillion = strings.TrimSpace(raw.CacheWriteInputUSDPerMillion)
		raw.OutputUSDPerMillion = strings.TrimSpace(raw.OutputUSDPerMillion)
		if fixed(model) {
			return nil, fmt.Errorf("內建官方模型 %q 不能被本機覆寫", model)
		}
		hasRates := raw.InputUSDPerMillion != "" || raw.CachedInputUSDPerMillion != "" ||
			raw.CacheWriteInputUSDPerMillion != "" || raw.OutputUSDPerMillion != ""
		if raw.Unpriced {
			if raw.AliasOf != "" || hasRates {
				return nil, fmt.Errorf("模型 %q 設為未定價時不能同時設定對應或單價", model)
			}
		} else if raw.AliasOf != "" {
			if hasRates {
				return nil, fmt.Errorf("模型 %q 的 alias_of 與自訂單價不能同時設定", model)
			}
			entry, ok := builtIn(raw.AliasOf)
			if !ok {
				return nil, fmt.Errorf("模型 %q 的 alias_of 必須指向內建公開模型", model)
			}
			raw.AliasOf = entry.Model
		} else {
			if raw.InputUSDPerMillion == "" || raw.CachedInputUSDPerMillion == "" ||
				raw.CacheWriteInputUSDPerMillion == "" || raw.OutputUSDPerMillion == "" {
				return nil, fmt.Errorf("模型 %q 必須填寫 input、cached input、cache write 和 output 單價", model)
			}
			for label, value := range map[string]string{
				"input": raw.InputUSDPerMillion, "cached input": raw.CachedInputUSDPerMillion,
				"cache write": raw.CacheWriteInputUSDPerMillion, "output": raw.OutputUSDPerMillion,
			} {
				if _, err := parseUSDPerMillion(value); err != nil {
					return nil, fmt.Errorf("模型 %q 的 %s 單價: %w", model, label, err)
				}
			}
		}
		out[model] = raw
	}
	return out, nil
}
