package pricing

import (
	"strings"
	"time"
)

// The days the prices and the multipliers of Fast and Ultrafast were last checked. The
// multipliers are those of
// https://learn.chatgpt.com/docs/pricing?codex-pricing-speed=fast#speed-multipliers
const (
	CatalogAsOf   = "2026-12-27"
	FastRulesAsOf = "2026-12-27"
	Currency      = "USD"
)

// A request with more input than LongContextOver, cached input included, is
// charged at the long-context prices as a whole. None can have more than
// MaxRequestInput: an event above it adds up several requests, of which it is
// not known how many were long, and stays at the standard prices.
const (
	LongContextOver = 272_000
	MaxRequestInput = 922_000
)

// autoReview is the model Codex reports its own reviews under. It is free
// unless the user prices it, matches by its exact name only, and no other name
// maps to it.
const autoReview = "codex-auto-review"

// CatalogEntry is a built-in model with its public standard API prices.
type CatalogEntry struct {
	Model                        string `json:"model"`
	DisplayName                  string `json:"display_name"`
	InputUSDPerMillion           string `json:"input_usd_per_million"`
	CachedInputUSDPerMillion     string `json:"cached_input_usd_per_million"`
	CacheWriteInputUSDPerMillion string `json:"cache_write_input_usd_per_million,omitempty"`
	OutputUSDPerMillion          string `json:"output_usd_per_million"`
	Source                       string `json:"source"`
	// Alias is another public name of the model.
	Alias string `json:"-"`
	// LongContext says that the model has prices of its own for long requests.
	LongContext bool `json:"-"`
	// Fast and Ultrafast are what these modes count for against the usage a
	// plan includes, where OpenAI has published it.
	Fast      multiple `json:"-"`
	Ultrafast multiple `json:"-"`
}

var builtInCatalog = []CatalogEntry{
	{
		// Local accounting policy, not a published API model price.
		Model: autoReview, DisplayName: "Codex Auto-review",
		InputUSDPerMillion: "0.00", CachedInputUSDPerMillion: "0.00",
		CacheWriteInputUSDPerMillion: "0.00", OutputUSDPerMillion: "0.00",
	},
	{
		Model: "gpt-6.3-astra", LongContext: true, Fast: multiple{2, 1}, DisplayName: "GPT-6.3 Astra",
		InputUSDPerMillion: "8.00", CachedInputUSDPerMillion: "0.40",
		CacheWriteInputUSDPerMillion: "10.00", OutputUSDPerMillion: "40.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-6.3-astra",
	},
	{
		Model: "gpt-6.2-astra", LongContext: true, Fast: multiple{2, 1}, Ultrafast: multiple{6, 1}, DisplayName: "GPT-6.2 Astra",
		InputUSDPerMillion: "8.00", CachedInputUSDPerMillion: "0.40",
		CacheWriteInputUSDPerMillion: "10.00", OutputUSDPerMillion: "40.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-6.2-astra",
	},
	{
		Model: "gpt-6.2-sol", LongContext: true, Fast: multiple{2, 1}, Ultrafast: multiple{6, 1}, DisplayName: "GPT-6.2 Sol",
		InputUSDPerMillion: "2.00", CachedInputUSDPerMillion: "0.10",
		CacheWriteInputUSDPerMillion: "2.50", OutputUSDPerMillion: "10.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-6.2-sol",
	},
	{
		Model: "gpt-6.1-sol", LongContext: true, Fast: multiple{5, 2}, Ultrafast: multiple{8, 1}, DisplayName: "GPT-6.1 Sol",
		InputUSDPerMillion: "2.00", CachedInputUSDPerMillion: "0.10",
		CacheWriteInputUSDPerMillion: "2.50", OutputUSDPerMillion: "10.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-6.1-sol",
	},
	{
		Model: "gpt-6.1-terra", LongContext: true, Fast: multiple{5, 2}, DisplayName: "GPT-6.1 Terra",
		InputUSDPerMillion: "1.00", CachedInputUSDPerMillion: "0.05",
		CacheWriteInputUSDPerMillion: "1.25", OutputUSDPerMillion: "5.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-6.1-terra",
	},
	{
		Model: "gpt-6-astra", LongContext: true, Fast: multiple{5, 2}, Ultrafast: multiple{8, 1}, DisplayName: "GPT-6 Astra",
		InputUSDPerMillion: "10.00", CachedInputUSDPerMillion: "1.00",
		CacheWriteInputUSDPerMillion: "12.50", OutputUSDPerMillion: "50.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-6-astra",
	},
	{
		Model: "gpt-6-sol", LongContext: true, Fast: multiple{5, 2}, DisplayName: "GPT-6 Sol",
		InputUSDPerMillion: "2.00", CachedInputUSDPerMillion: "0.20",
		CacheWriteInputUSDPerMillion: "2.50", OutputUSDPerMillion: "10.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-6-sol",
	},
	{
		Model: "gpt-6-luna", LongContext: true, Fast: multiple{5, 2}, DisplayName: "GPT-6 Luna",
		InputUSDPerMillion: "0.10", CachedInputUSDPerMillion: "0.01",
		CacheWriteInputUSDPerMillion: "0.125", OutputUSDPerMillion: "0.50",
		Source: "https://developers.openai.com/api/docs/models/gpt-6-luna",
	},
	{
		Model: "gpt-5.6-sol", LongContext: true, Fast: multiple{5, 2}, DisplayName: "GPT-5.6 Sol", Alias: "gpt-5.6",
		InputUSDPerMillion: "5.00", CachedInputUSDPerMillion: "0.50",
		CacheWriteInputUSDPerMillion: "6.25", OutputUSDPerMillion: "30.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.6-sol",
	},
	{
		Model: "gpt-5.6-terra", LongContext: true, Fast: multiple{5, 2}, DisplayName: "GPT-5.6 Terra",
		InputUSDPerMillion: "2.00", CachedInputUSDPerMillion: "0.20",
		CacheWriteInputUSDPerMillion: "2.50", OutputUSDPerMillion: "12.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.6-terra",
	},
	{
		Model: "gpt-5.6-luna", LongContext: true, Fast: multiple{5, 2}, DisplayName: "GPT-5.6 Luna",
		InputUSDPerMillion: "0.20", CachedInputUSDPerMillion: "0.02",
		CacheWriteInputUSDPerMillion: "0.25", OutputUSDPerMillion: "1.20",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.6-luna",
	},
	{
		Model: "gpt-5.5", LongContext: true, Fast: multiple{5, 2}, DisplayName: "GPT-5.5",
		InputUSDPerMillion: "5.00", CachedInputUSDPerMillion: "0.50", OutputUSDPerMillion: "30.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.5",
	},
	{
		Model: "gpt-5.4-mini", DisplayName: "GPT-5.4 mini",
		InputUSDPerMillion: "0.75", CachedInputUSDPerMillion: "0.075", OutputUSDPerMillion: "4.50",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.4-mini",
	},
	{
		Model: "gpt-5.4-nano", DisplayName: "GPT-5.4 nano",
		InputUSDPerMillion: "0.20", CachedInputUSDPerMillion: "0.02", OutputUSDPerMillion: "1.25",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.4-nano",
	},
	{
		Model: "gpt-5.4", LongContext: true, Fast: multiple{2, 1}, DisplayName: "GPT-5.4",
		InputUSDPerMillion: "2.50", CachedInputUSDPerMillion: "0.25", OutputUSDPerMillion: "15.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.4",
	},
	{
		Model: "gpt-5.3-codex", DisplayName: "GPT-5.3-Codex",
		InputUSDPerMillion: "1.75", CachedInputUSDPerMillion: "0.175", OutputUSDPerMillion: "14.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.3-codex",
	},
	{
		Model: "gpt-5.2-codex", DisplayName: "GPT-5.2-Codex",
		InputUSDPerMillion: "1.75", CachedInputUSDPerMillion: "0.175", OutputUSDPerMillion: "14.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.2-codex",
	},
	{
		Model: "gpt-5.2", DisplayName: "GPT-5.2",
		InputUSDPerMillion: "1.75", CachedInputUSDPerMillion: "0.175", OutputUSDPerMillion: "14.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.2",
	},
	{
		Model: "gpt-5.1", DisplayName: "GPT-5.1",
		InputUSDPerMillion: "1.25", CachedInputUSDPerMillion: "0.125", OutputUSDPerMillion: "10.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.1",
	},
	// Retired, at the prices they had.
	{
		Model: "gpt-5.1-codex-max", DisplayName: "GPT-5.1-Codex-Max",
		InputUSDPerMillion: "1.25", CachedInputUSDPerMillion: "0.125", OutputUSDPerMillion: "10.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.1-codex-max",
	},
	{
		Model: "gpt-5.1-codex", DisplayName: "GPT-5.1-Codex",
		InputUSDPerMillion: "1.25", CachedInputUSDPerMillion: "0.125", OutputUSDPerMillion: "10.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.1-codex",
	},
	{
		Model: "gpt-5.1-codex-mini", DisplayName: "GPT-5.1-Codex mini",
		InputUSDPerMillion: "0.25", CachedInputUSDPerMillion: "0.025", OutputUSDPerMillion: "2.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5.1-codex-mini",
	},
	{
		Model: "gpt-5-codex", DisplayName: "GPT-5-Codex",
		InputUSDPerMillion: "1.25", CachedInputUSDPerMillion: "0.125", OutputUSDPerMillion: "10.00",
		Source: "https://developers.openai.com/api/docs/models/gpt-5-codex",
	},
}

// Catalog lists the built-in models.
func Catalog() []CatalogEntry { return builtInCatalog }

// builtIn finds the built-in model of a name: its own, its alias, or a dated
// snapshot of either. A name that merely resembles one is a model of its own.
func builtIn(name string) (CatalogEntry, bool) {
	name = ModelKey(name)
	for _, entry := range builtInCatalog {
		if name == entry.Model || (entry.Model != autoReview && (snapshotOf(name, entry.Model) ||
			(entry.Alias != "" && (name == entry.Alias || snapshotOf(name, entry.Alias))))) {
			return entry, true
		}
	}
	return CatalogEntry{}, false
}

// snapshotOf says whether a name is a model's with a date after it.
func snapshotOf(name, model string) bool {
	date, ok := strings.CutPrefix(name, model+"-")
	if !ok || len(date) != len(time.DateOnly) {
		return false
	}
	_, err := time.Parse(time.DateOnly, date)
	return err == nil
}
