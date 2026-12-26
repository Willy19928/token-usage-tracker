package store

import (
	"slices"
	"strings"

	"tokenusage/internal/model"
)

// tokenColumns are the token counts of an event, in the order tokenDest reads
// them.
var tokenColumns = []string{"input_tokens", "cached_input_tokens", "cache_write_input_tokens",
	"output_tokens", "reasoning_output_tokens", "total_tokens"}

func tokenDest(u *model.TokenUsage) []any {
	return []any{&u.Input, &u.CachedInput, &u.CacheWriteInput, &u.Output, &u.ReasoningOutput, &u.Total}
}

func tokenValues(u model.TokenUsage) []any {
	return []any{u.Input, u.CachedInput, u.CacheWriteInput, u.Output, u.ReasoningOutput, u.Total}
}

// eachToken writes one expression per token column, as a select list.
func eachToken(expression func(column string) string) string {
	list := make([]string, len(tokenColumns))
	for i, column := range tokenColumns {
		list[i] = expression(column)
	}
	return strings.Join(list, ",")
}

var (
	// tokenSQL are the counts of the event e, tokenSumSQL those of all events
	// e, and modeSumSQL the parts of these modeParts tells.
	tokenSQL    = eachToken(func(c string) string { return "e." + c })
	tokenSumSQL = eachToken(func(c string) string { return "COALESCE(SUM(e." + c + "),0)" })
	modeSumSQL  = modeSums()
)

// acceleratedSQL holds for the events e that were sped up.
const acceleratedSQL = "e.service_mode IN ('fast','ultrafast')"

// modeParts are the parts of the usage by mode that are added up, in the order
// modeDest reads them.
var modeParts = []struct{ name, where string }{
	{"fast", acceleratedSQL}, {"ultrafast", "e.service_mode='ultrafast'"}, {"unknown", "e.service_mode='unknown'"},
}

func modeSums() string {
	sums := make([]string, len(modeParts))
	for i, part := range modeParts {
		sums[i] = eachToken(func(c string) string {
			return "COALESCE(SUM(CASE WHEN " + part.where + " THEN e." + c + " ELSE 0 END),0)"
		})
	}
	return strings.Join(sums, ",")
}

func modeDest(m *model.ModeUsage) []any {
	return slices.Concat(tokenDest(&m.Fast), tokenDest(&m.Ultrafast), tokenDest(&m.Unknown))
}

// row gathers the destinations of one row: single values, and lists such as
// tokenDest's.
func row(parts ...any) (dest []any) {
	for _, part := range parts {
		if list, ok := part.([]any); ok {
			dest = append(dest, list...)
		} else {
			dest = append(dest, part)
		}
	}
	return dest
}

// likePattern matches text anywhere in a value, with ESCAPE '~'.
func likePattern(text string) string {
	return "%" + likeEscaper.Replace(text) + "%"
}

var likeEscaper = strings.NewReplacer("~", "~~", "%", "~%", "_", "~_")
