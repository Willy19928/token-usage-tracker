package ledger

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
)

// Claude Code usage comes from the project JSONL transcripts; each request is
// identified by message and request ID so duplicated content blocks count once.

// claudeSyntheticModel marks messages Claude Code writes locally (such as
// usage-limit notices) without calling the API; they carry no tokens.
const claudeSyntheticModel = "<synthetic>"

var dottedClaude = regexp.MustCompile(`^(claude-(?:opus|sonnet)-)(\d)\.(\d)$`)

// canonicalModel is the model name both ledgers show, so the same Claude
// model reported by Claude Code and by Antigravity merges into one key.
func canonicalModel(name string) string {
	return dottedClaude.ReplaceAllString(strings.ToLower(name), "$1$2-$3")
}

var (
	claudeVersionDots = regexp.MustCompile(`^claude-(opus|sonnet|haiku|fable|mythos)-(\d)\.(\d)`)
	claudeDateSuffix  = regexp.MustCompile(`-\d{8}$`)
	claudeZero        = regexp.MustCompile(`^(claude-(?:opus|sonnet)-\d)-0$`)
	// The names Bedrock and Vertex give the models they serve.
	claudeBedrock   = regexp.MustCompile(`^(?:[a-z-]+\.)?anthropic\.(claude-.+?)(?:-v\d+(?::\d+)?)?$`)
	claudeVertex    = regexp.MustCompile(`^(claude-.+)@(?:\d{8}|default)$`)
	claudeFamily    = regexp.MustCompile(`^claude-(opus|sonnet|haiku|fable|mythos)-\d`)
	claudeMessageID = regexp.MustCompile(`^(msg_|resp_)`)
)

// claudeCanonical is the Claude model key: saved, shown, priced and matched to
// custom rates. It has one spelling of the version, and nothing of what may
// come with a name: a date, Claude Code's mark of a long context ("[1m]") or
// what the cloud that serves the model adds.
func claudeCanonical(name string) string {
	name = strings.TrimSuffix(canonicalModel(strings.TrimSpace(name)), "[1m]")
	name = claudeBedrock.ReplaceAllString(name, "$1")
	name = claudeVertex.ReplaceAllString(name, "$1")
	name = claudeVersionDots.ReplaceAllString(name, "claude-$1-$2-$3")
	return claudeZero.ReplaceAllString(claudeDateSuffix.ReplaceAllString(name, ""), "$1")
}

type ClaudeRecord struct {
	ID                 string `json:"id"`
	Session            string `json:"session"`
	MessageKey         string `json:"messageKey"`
	IsSidechain        bool   `json:"isSidechain"`
	Timestamp          string `json:"timestamp"`
	Model              string `json:"model"`
	SelectedModel      string `json:"selectedModel"`
	ReportedModel      string `json:"reportedModel"`
	Precision          string `json:"precision"`
	OutputSplit        string `json:"outputSplit"`
	TokenSource        string `json:"tokenSource"`
	Cache5m            int64  `json:"cache5m"`
	Cache1h            int64  `json:"cache1h"`
	CacheDurationKnown bool   `json:"cacheDurationKnown"`
	Speed              string `json:"speed"`
	Geo                string `json:"geo"`
	Tier               string `json:"tier"`
	Source             string `json:"source"`
	SourceLine         int64  `json:"sourceLine"`
	WebSearch          int64  `json:"webSearch"`
	Totals             totals `json:"totals"`
	Excluded           string `json:"excluded,omitempty"`
}

func claudeRoots() []string {
	var out []string
	for _, dir := range fspath.SplitList(os.Getenv("CLAUDE_CONFIG_DIR")) {
		if abs, err := filepath.Abs(dir); err == nil {
			out = append(out, abs)
		}
	}
	if len(out) > 0 {
		return out
	}
	home, _ := os.UserHomeDir()
	return []string{filepath.Join(home, ".claude"), filepath.Join(home, ".config/claude")}
}

func OpenClaude(directory string, roots []string) (*Provider, error) {
	db, err := openLedger(directory, `
CREATE TABLE IF NOT EXISTS revisions(id TEXT,old_payload TEXT,new_payload TEXT,at TEXT);`)
	if err != nil {
		return nil, err
	}
	if roots == nil {
		roots = claudeRoots()
	}
	p := &Provider{
		Name: ProviderClaude, Label: "Claude Code", ledger: db, rules: claudeRules, separate1h: true,
		notes: []string{"fast", "us_region", "haiku_long_context"},
	}
	p.scan = func(ctx context.Context) (scanned, error) { return scanClaude(ctx, db, roots) }
	p.load = func(ctx context.Context) ([]Entry, error) { return loadClaude(ctx, db, p.location()) }
	return p, nil
}

func priceClaude(r ClaudeRecord, overrides []DatedOverride, loc *time.Location) pricing.Cost {
	at, _ := parseJSTime(r.Timestamp)
	prompt := r.Totals.Input + r.Totals.Cached + r.Totals.CacheCreation
	rate, manual, none := claudeRules.rateFor(overrides, r.Model, at, loc, prompt)
	if rate == nil {
		return none
	}
	factor := 1.0
	if manual == nil {
		switch r.Speed {
		case "standard":
		case "fast":
			if !claudeFastModels[rate.Model] {
				return unpriced("unverified_fast", "此模型的快速模式費率尚未核實")
			}
			factor *= 2
		default:
			return unpriced("unknown_speed", "未知速度模式，未猜測加價")
		}
		switch r.Geo {
		// Models from before the choice of a region report "not_available".
		case "global", "not_available":
		case "us":
			factor *= 1.1
		default:
			return unpriced("unknown_geo", "未知推論地區，未猜測加價")
		}
	}
	if !r.CacheDurationKnown {
		return unpriced("cache_duration_unknown", "缺少快取寫入時效，無法區分 5 分鐘與 1 小時費率")
	}
	// A custom rate saved without a one-hour write rate cannot price one-hour
	// writes; they are not costed as free.
	if manual != nil && manual.CacheWrite1h == nil && r.Cache1h > 0 {
		return unpriced("cache_write_rate_missing", "自訂費率缺少 1 小時快取寫入單價")
	}
	return rate.times(factor).price(r.Totals, r.Cache1h)
}

func loadClaude(ctx context.Context, db *ledgerDB, loc *time.Location) ([]Entry, error) {
	rows, err := records(ctx, db.db)
	if err != nil {
		return nil, err
	}
	overrides, err := db.overrides(ctx, claudeRules)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(rows))
	for _, row := range rows {
		var r ClaudeRecord
		if err := jsonUnmarshal(row.Payload, &r); err != nil {
			return nil, err
		}
		if r.Excluded != "" || r.Model == claudeSyntheticModel {
			continue
		}
		at, ok := parseJSTime(r.Timestamp)
		if !ok {
			continue
		}
		mode := model.ModeStandard
		if r.Speed == "fast" {
			mode = model.ModeFast
		}
		out = append(out, Entry{
			ID: "claude:" + r.ID, Session: r.Session, Timestamp: at, Model: claudeCanonical(r.Model), Mode: mode,
			Precision: r.Precision, TokenSource: r.TokenSource,
			Usage: r.Totals.usage(), Price: priceClaude(r, overrides, loc), API: claudeAPI(r),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out, nil
}

// claudeAPI reports a Claude Code request billed through an API. Claude Code
// records neither the server it talks to nor how it signed in, so only the
// name of a relay's or a cloud's model tells, in the request or in the answer;
// other requests count as subscription.
func claudeAPI(r ClaudeRecord) bool {
	return slices.ContainsFunc([]string{r.Model, r.SelectedModel, r.ReportedModel}, func(name string) bool {
		name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), "[1m]")
		return claudeBedrock.MatchString(name) || claudeVertex.MatchString(name) || pricing.RelayName(name, claudeRules.auto)
	})
}
