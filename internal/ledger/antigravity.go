package ledger

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
)

// Antigravity usage comes from each conversation's transcript and database.

// AntigravityRecord is one billed step of a conversation.
type AntigravityRecord struct {
	Line          int64   `json:"line"`
	StepIndex     *int64  `json:"stepIndex,omitempty"`
	ResponseID    *string `json:"responseId"`
	Timestamp     string  `json:"timestamp"`
	Model         string  `json:"model"`
	SelectedModel *string `json:"selectedModel"`
	ReportedModel *string `json:"reportedModel"`
	Precision     string  `json:"precision"`
	TokenSource   string  `json:"tokenSource"`
	ModelCode     *int64  `json:"modelCode"`
	OutputSplit   string  `json:"outputSplit"`
	Totals        totals  `json:"totals"`
	Session       string  `json:"session"`
	// Source is agSourceDatabase for a step read from its conversation
	// database alone; it is empty for one read from its transcript.
	Source string `json:"source,omitempty"`
	// Superseded is set on a planner response whose step index the
	// conversation later reused, to the response's own time. Antigravity
	// reuses step indexes after a rewind to a checkpoint, and the CLI numbers
	// each turn from zero; the database keeps only the latest use.
	Superseded string `json:"superseded,omitempty"`
}

const agSourceDatabase = "database"

// key identifies a step. The latest use of a step index keeps the plain key,
// so trimming the start of a transcript never changes it; an earlier use is
// told apart by its time.
func (r AntigravityRecord) key() string {
	id := "step-v2:" + r.Session + ":" + strconv.FormatInt(r.Line, 10)
	if r.StepIndex != nil {
		id = "step-v2:" + r.Session + ":" + strconv.FormatInt(*r.StepIndex, 10)
	}
	if r.Superseded != "" {
		id += "@" + r.Superseded
	}
	return id
}

// fromDatabaseUsage reports a record whose usage came from the conversation
// database, with its response ID and thinking split.
func (r AntigravityRecord) fromDatabaseUsage() bool {
	return r.TokenSource == agUsageFromGeneration || r.TokenSource == agUsageFromStep
}

func (r AntigravityRecord) responseID() string {
	if r.ResponseID == nil {
		return ""
	}
	return *r.ResponseID
}

// agClockGap is how far apart the transcript and the database can put one
// step: the transcript keeps whole seconds, and the two are written one after
// the other.
const agClockGap = 2 * time.Second

// sameUse reports whether two records of one step key are the same request:
// the same response ID, or without one, the same second, or as good as the
// same time with no recorded counts that differ.
func (r AntigravityRecord) sameUse(other AntigravityRecord) bool {
	if r.responseID() != "" && other.responseID() != "" {
		return r.responseID() == other.responseID()
	}
	a, okA := parseJSTime(r.Timestamp)
	b, okB := parseJSTime(other.Timestamp)
	if !okA || !okB {
		return false
	}
	comparable := r.Precision == "recorded" && other.Precision == "recorded"
	return a.Unix() == b.Unix() || (a.Sub(b).Abs() <= agClockGap && (!comparable || r.sameCounts(other)))
}

// sameCounts compares the counts both a transcript and a database record; a
// transcript has neither cache writes nor the thinking split.
func (r AntigravityRecord) sameCounts(other AntigravityRecord) bool {
	a, b := r.Totals, other.Totals
	return a.Input == b.Input && a.Cached == b.Cached && a.Output+a.Reasoning == b.Output+b.Reasoning
}

// setTurn copies what the conversation database reported for the step.
func (r *AntigravityRecord) setTurn(turn *agTurn) {
	if turn.Usage != nil && turn.Usage.ResponseID != nil && *turn.Usage.ResponseID != "" {
		r.ResponseID = turn.Usage.ResponseID
	}
	if turn.Model != "" {
		r.ReportedModel = &turn.Model
	}
	if turn.Usage != nil {
		r.ModelCode = turn.Usage.ModelCode
	}
}

func OpenAntigravity(directory, geminiHome string) (*Provider, error) {
	db, err := openLedger(directory, `
CREATE TABLE IF NOT EXISTS record_revisions(id TEXT NOT NULL,old_hash TEXT NOT NULL,old_payload TEXT NOT NULL,new_payload TEXT NOT NULL,reason TEXT NOT NULL,changed_at TEXT NOT NULL,PRIMARY KEY(id,old_hash));`)
	if err != nil {
		return nil, err
	}
	if geminiHome == "" {
		home, _ := os.UserHomeDir()
		geminiHome = filepath.Join(home, ".gemini")
	}
	p := &Provider{
		Name: ProviderAntigravity, Label: "Antigravity", ledger: db, rules: antigravityRules,
		notes: []string{"gemini_long_context", "routing_model"},
	}
	p.scan = func(ctx context.Context) (scanned, error) { return scanAntigravity(ctx, db, geminiHome) }
	p.load = func(ctx context.Context) ([]Entry, error) { return loadAntigravity(ctx, db, p.location()) }
	return p, nil
}

func priceAntigravity(r AntigravityRecord, at time.Time, overrides []DatedOverride, loc *time.Location) pricing.Cost {
	// The routing ID alone is ambiguous; price only the records with an
	// explicit Gemini 3.1 Pro choice, never guess from the ID.
	if r.ReportedModel != nil && *r.ReportedModel == agRoutingModel &&
		!(r.Model == "gemini-3.1-pro" && r.SelectedModel != nil && agProRouteLabel.MatchString(*r.SelectedModel)) {
		return unpriced("ambiguous_routing_model", "路由模型缺少可確認的歷史選擇")
	}
	// Unlike Claude's, this prompt size leaves out cache writes.
	rate, manual, none := antigravityRules.rateFor(overrides, r.Model, at, loc, r.Totals.Input+r.Totals.Cached)
	if rate == nil {
		return none
	}
	if manual == nil && r.Totals.CacheCreation > 0 && rate.CacheWrite == 0 {
		return unpriced("cache_write_rate_missing", "快取寫入費率未確認")
	}
	return rate.price(r.Totals, 0)
}

// agSaved is a saved record that counts, or may count with another one.
type agSaved struct {
	AntigravityRecord
	id string
	at time.Time
}

func loadAntigravity(ctx context.Context, db *ledgerDB, loc *time.Location) ([]Entry, error) {
	rows, err := records(ctx, db.db)
	if err != nil {
		return nil, err
	}
	saved := make([]agSaved, 0, len(rows))
	for _, row := range rows {
		s := agSaved{id: row.ID}
		if err := jsonUnmarshal(row.Payload, &s.AntigravityRecord); err != nil {
			return nil, err
		}
		var ok bool
		if s.at, ok = parseJSTime(s.Timestamp); ok {
			saved = append(saved, s)
		}
	}
	overrides, err := db.overrides(ctx, antigravityRules)
	if err != nil {
		return nil, err
	}
	saved = agCountedOnce(agReadOnce(saved))
	out := make([]Entry, 0, len(saved))
	for _, s := range saved {
		out = append(out, Entry{
			ID: "antigravity:" + s.id, Session: s.Session, Timestamp: s.at, Model: agCanonical(s.Model), Mode: model.ModeStandard,
			Precision: s.Precision, TokenSource: s.TokenSource,
			Usage: s.Totals.usage(), Price: priceAntigravity(s.AntigravityRecord, s.at, overrides, loc),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out, nil
}

// agReadOnce drops what a transcript tells of a step that is saved as the
// database told it too. The step index was reused before the transcript was
// read, so either was kept as an earlier use, by its own time: the transcript
// has whole seconds. Two uses the transcript tells are never one.
func agReadOnce(saved []agSaved) []agSaved {
	type step struct {
		session string
		index   int64
	}
	told := map[step][]AntigravityRecord{}
	for _, s := range saved {
		if s.StepIndex != nil && s.Source == agSourceDatabase {
			at := step{s.Session, *s.StepIndex}
			told[at] = append(told[at], s.AntigravityRecord)
		}
	}
	return slices.DeleteFunc(saved, func(s agSaved) bool {
		return s.StepIndex != nil && s.Source != agSourceDatabase && s.responseID() == "" &&
			slices.ContainsFunc(told[step{s.Session, *s.StepIndex}], s.sameUse)
	})
}

// agCountedOnce drops the repeats of a response. A conversation branched or
// copied from another one repeats its steps under a new conversation: the same
// response then appears in both, and counts once, in the conversation that
// started first, or with the same start, the one recorded first. A response
// saved twice in one conversation counts once, at its first time. A step
// without a response ID is told by its time, model and counts: it is the same
// response as a step with an ID and those counts but for its cache writes,
// which not every source tells, of the same second or, for the same step
// index, as good as the same time. Otherwise it counts once, in the first
// conversation that has it. saved is in the order in which it was recorded: an
// original conversation is recorded no later than a copy of it.
func agCountedOnce(saved []agSaved) []agSaved {
	type start struct {
		at       time.Time
		recorded int
	}
	starts := map[string]start{}
	for i, s := range saved {
		began, seen := starts[s.Session]
		if !seen {
			began = start{s.at, i}
		} else if s.at.Before(began.at) {
			began.at = s.at
		}
		starts[s.Session] = began
	}
	earlier := func(a, b agSaved) bool {
		first, second := starts[a.Session], starts[b.Session]
		return cmp.Or(first.at.Compare(second.at), cmp.Compare(first.recorded, second.recorded)) < 0
	}
	type usageKey struct {
		model                    string
		input, cached, outputSum int64
	}
	keyOf := func(s agSaved) usageKey {
		t := s.Totals
		return usageKey{agCanonical(s.Model), t.Input, t.Cached, t.Output + t.Reasoning}
	}
	type useKey struct {
		usageKey
		at int64
	}
	withID := map[usageKey][]agSaved{}
	identified := func(s agSaved) bool {
		return slices.ContainsFunc(withID[keyOf(s)], func(other agSaved) bool {
			sameStep := s.StepIndex != nil && other.StepIndex != nil && *s.StepIndex == *other.StepIndex
			return s.at.Unix() == other.at.Unix() || (sameStep && s.at.Sub(other.at).Abs() <= agClockGap)
		})
	}
	// Which record counts for a response ID, and for a use without one.
	byID, byUse := map[string]int{}, map[useKey]int{}
	for i, s := range saved {
		id := s.responseID()
		if id == "" {
			use := useKey{keyOf(s), s.at.Unix()}
			if j, seen := byUse[use]; !seen || earlier(s, saved[j]) {
				byUse[use] = i
			}
			continue
		}
		withID[keyOf(s)] = append(withID[keyOf(s)], s)
		j, seen := byID[id]
		if !seen || earlier(s, saved[j]) || (s.Session == saved[j].Session && s.at.Before(saved[j].at)) {
			byID[id] = i
		}
	}
	out := make([]agSaved, 0, len(saved))
	for i, s := range saved {
		id := s.responseID()
		if (id != "" && byID[id] == i) || (id == "" && !identified(s) && byUse[useKey{keyOf(s), s.at.Unix()}] == i) {
			out = append(out, s)
		}
	}
	return out
}
