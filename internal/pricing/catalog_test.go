package pricing

import "testing"

func TestBuiltInRates(t *testing.T) {
	for _, tt := range []struct {
		name                              string
		input, cached, cacheWrite, output int64
		fast                              multiple
	}{
		{"gpt-6.3-astra", 8000, 400, 10000, 40000, multiple{2, 1}},
		{"gpt-6.2-astra", 8000, 400, 10000, 40000, multiple{2, 1}},
		{"gpt-6.2-sol", 2000, 100, 2500, 10000, multiple{2, 1}},
		{"gpt-6.1-sol", 2000, 100, 2500, 10000, multiple{5, 2}},
		{"gpt-6.1-terra", 1000, 50, 1250, 5000, multiple{5, 2}},
		{"gpt-6-astra", 10000, 1000, 12500, 50000, multiple{5, 2}},
		{"gpt-6-sol", 2000, 200, 2500, 10000, multiple{5, 2}},
		{"gpt-6-luna", 100, 10, 125, 500, multiple{5, 2}},
		{"gpt-5.6-sol", 5000, 500, 6250, 30000, multiple{5, 2}},
		{"gpt-5.6-terra", 2000, 200, 2500, 12000, multiple{5, 2}},
		{"gpt-5.6-luna", 200, 20, 250, 1200, multiple{5, 2}},
	} {
		overrides, err := NormalizeOverrides(map[string]Override{"internal": {AliasOf: tt.name}})
		if err != nil {
			t.Fatal(err)
		}
		// Itself, a dated snapshot, a relay's name for it, and the user's alias.
		for _, name := range []string{tt.name, tt.name + "-2026-09-22", "relay/" + tt.name, "internal"} {
			rate, ok := Resolve(name, overrides)
			if !ok || rate.Model != tt.name || rate.Input != tt.input || rate.Cached != tt.cached ||
				rate.CacheWrite == nil || *rate.CacheWrite != tt.cacheWrite || rate.Output != tt.output || rate.Fast != tt.fast {
				t.Errorf("%s: %+v %v", name, rate, ok)
			}
		}
	}
}

func TestEveryCatalogModelResolvesToItself(t *testing.T) {
	for _, entry := range Catalog() {
		names := []string{entry.Model}
		if entry.Model != autoReview {
			names = append(names, entry.Model+"-2026-07-31")
		}
		if entry.Alias != "" {
			names = append(names, entry.Alias, entry.Alias+"-2026-07-31")
		}
		for _, name := range names {
			if rate, ok := Resolve(name, nil); !ok || rate.Model != entry.Model {
				t.Errorf("%q did not resolve to %q: %+v %v", name, entry.Model, rate, ok)
			}
		}
	}
	if rate, ok := Resolve("gpt-5.6", nil); !ok || rate.Model != "gpt-5.6-sol" {
		t.Errorf("gpt-5.6 = %+v %v", rate, ok)
	}
}

func TestNormalizeOverrides(t *testing.T) {
	overrides, err := NormalizeOverrides(map[string]Override{
		" CODEX-AUTO-REVIEW ": {AliasOf: " GPT-5.6-LUNA "},
		"internal-model": {
			InputUSDPerMillion:           "1.00",
			CachedInputUSDPerMillion:     "0.10",
			CacheWriteInputUSDPerMillion: "1.25",
			OutputUSDPerMillion:          "6.00",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if overrides["codex-auto-review"].AliasOf != "gpt-5.6-luna" {
		t.Fatalf("alias was not normalized: %#v", overrides)
	}
	rate, ok := Resolve("codex-auto-review", overrides)
	if !ok || rate.Model != "gpt-5.6-luna" {
		t.Fatalf("unexpected alias resolution: rate=%#v ok=%v", rate, ok)
	}
	rate, ok = Resolve("internal-model", overrides)
	if !ok || rate.Model != "internal-model" || rate.Input != 1000 || rate.CacheWrite == nil || *rate.CacheWrite != 1250 {
		t.Fatalf("unexpected custom rate: rate=%#v ok=%v", rate, ok)
	}
}

func TestNormalizeOverridesRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]Override
	}{
		{"negative", map[string]Override{"x": {InputUSDPerMillion: "-1", CachedInputUSDPerMillion: "0.1", CacheWriteInputUSDPerMillion: "1", OutputUSDPerMillion: "1"}}},
		{"too many decimals", map[string]Override{"x": {InputUSDPerMillion: "0.0001", CachedInputUSDPerMillion: "0.1", CacheWriteInputUSDPerMillion: "1", OutputUSDPerMillion: "1"}}},
		{"missing rate", map[string]Override{"x": {InputUSDPerMillion: "1", OutputUSDPerMillion: "1"}}},
		{"missing cache write", map[string]Override{"x": {InputUSDPerMillion: "1", CachedInputUSDPerMillion: "0.1", OutputUSDPerMillion: "1"}}},
		{"alias to custom", map[string]Override{"x": {AliasOf: "y"}, "y": {InputUSDPerMillion: "1", CachedInputUSDPerMillion: "0.1", CacheWriteInputUSDPerMillion: "1", OutputUSDPerMillion: "1"}}},
		{"alias cycle", map[string]Override{"x": {AliasOf: "y"}, "y": {AliasOf: "x"}}},
		{"alias and rate", map[string]Override{"x": {AliasOf: "gpt-5.6-luna", InputUSDPerMillion: "1"}}},
		{"unpriced and alias", map[string]Override{"x": {Unpriced: true, AliasOf: "gpt-6-luna"}}},
		{"unpriced and rate", map[string]Override{"x": {Unpriced: true, InputUSDPerMillion: "1"}}},
		{"built-in override", map[string]Override{"gpt-5.4": {InputUSDPerMillion: "1", CachedInputUSDPerMillion: "0.1", OutputUSDPerMillion: "1"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NormalizeOverrides(test.overrides); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestModelMatchingDoesNotGuessFamilies(t *testing.T) {
	for _, name := range []string{"gpt-6", "gpt-6-sol-preview", "gpt-6-luna-turbo", "gpt-6-luna-2026-02-30", "gpt-5.6-turbo", "gpt-5.4-pro", "gpt-6.1-sol-preview", "gpt-6.2", "gpt-6.2-astra-preview", "codex-auto-review-2026-10-07", "internal-review", ""} {
		if rate, ok := Resolve(name, nil); ok {
			t.Fatalf("model %q should remain unpriced, got %+v", name, rate)
		}
	}
}
