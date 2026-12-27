package pricing

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Rate is what a model's tokens cost in nano-USD.
type Rate struct {
	Model                 string // the built-in model it is priced as, or the user's own
	Input, Cached, Output int64
	CacheWrite            *int64 // nil when no price is known
	LongContext           bool   // long requests have prices of their own
	Fast, Ultrafast       multiple
}

// longContext is the rate of a request with a long context: twice as much for
// all input, and half as much again for the output.
func (r Rate) longContext() Rate {
	if !r.LongContext {
		return r
	}
	r.Input, r.Cached, r.Output = r.Input*2, r.Cached*2, r.Output*3/2
	if r.CacheWrite != nil {
		write := *r.CacheWrite * 2
		r.CacheWrite = &write
	}
	return r
}

// free says whether a model costs nothing, whatever it is used for.
func (r Rate) free() bool {
	return r.Input == 0 && r.Cached == 0 && r.Output == 0 && r.CacheWrite != nil && *r.CacheWrite == 0
}

// ModelKey is what tells the models of prices apart: neither the case of a
// name nor the space around it does.
func ModelKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// Resolve finds the rate of a model name: the user's override, then the
// built-in model of that name, then the one it maps to automatically. The
// overrides are normalized, as the configuration keeps them.
func Resolve(name string, overrides map[string]Override) (Rate, bool) {
	name = ModelKey(name)
	if override, ok := overrides[name]; ok {
		switch {
		case override.Unpriced:
			return Rate{}, false
		case override.AliasOf == "":
			// The user's own price has no multiplier of a mode: none is guessed.
			return newRate(CatalogEntry{Model: name, InputUSDPerMillion: override.InputUSDPerMillion,
				CachedInputUSDPerMillion:     override.CachedInputUSDPerMillion,
				CacheWriteInputUSDPerMillion: override.CacheWriteInputUSDPerMillion, OutputUSDPerMillion: override.OutputUSDPerMillion})
		}
		name = override.AliasOf
	} else if target, ok := AutoTarget(name); ok {
		name = target
	}
	entry, ok := builtIn(name)
	if !ok {
		return Rate{}, false
	}
	return newRate(entry)
}

// newRate reads the prices of a model, which are checked before they are
// saved; ok is false when they cannot be read.
func newRate(entry CatalogEntry) (rate Rate, ok bool) {
	rate = Rate{Model: entry.Model, LongContext: entry.LongContext, Fast: entry.Fast, Ultrafast: entry.Ultrafast}
	for _, price := range []struct {
		text string
		nano *int64
	}{
		{entry.InputUSDPerMillion, &rate.Input},
		{entry.CachedInputUSDPerMillion, &rate.Cached},
		{entry.OutputUSDPerMillion, &rate.Output},
	} {
		var err error
		if *price.nano, err = parseUSDPerMillion(price.text); err != nil {
			return Rate{}, false
		}
	}
	if entry.CacheWriteInputUSDPerMillion != "" {
		write, err := parseUSDPerMillion(entry.CacheWriteInputUSDPerMillion)
		if err != nil {
			return Rate{}, false
		}
		rate.CacheWrite = &write
	}
	return rate, true
}

// parseUSDPerMillion converts a USD/1M-token decimal with at most three
// fractional digits to nano-USD/token. For example, 0.075 becomes 75.
func parseUSDPerMillion(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-") || strings.ContainsAny(value, "eE") {
		return 0, fmt.Errorf("必須是非負十進位字串")
	}
	parts := strings.Split(value, ".")
	if len(parts) > 2 || parts[0] == "" {
		return 0, fmt.Errorf("必須是非負十進位字串")
	}
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if errors.Is(err, strconv.ErrSyntax) {
		return 0, fmt.Errorf("必須是非負十進位字串")
	}
	fraction := ""
	if len(parts) == 2 {
		fraction = parts[1]
		if fraction == "" || strings.Trim(fraction, "0123456789") != "" {
			return 0, fmt.Errorf("必須是非負十進位字串")
		}
		if len(fraction) > 3 {
			return 0, fmt.Errorf("最多保留三位小數")
		}
	}
	thousandths, _ := strconv.ParseInt(fraction+strings.Repeat("0", 3-len(fraction)), 10, 64)
	if err != nil || whole > 1_000_000 || whole == 1_000_000 && thousandths > 0 {
		return 0, fmt.Errorf("數值超出範圍")
	}
	return whole*1000 + thousandths, nil
}
