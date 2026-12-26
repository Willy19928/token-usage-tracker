package ledger

import (
	"cmp"
	"regexp"
	"strings"
)

var (
	agSelectionChange = regexp.MustCompile("(?i)changed setting `Model Selection` from .*? to ([^`\\n]+?)\\.(?:\\s+|$)")
	agParenthetical   = regexp.MustCompile(`\([^)]*\)`)
	agEffortWords     = regexp.MustCompile(`(?i)\b(thinking|xhigh|(?:extra[ -])?(?:high|low)|medium|fast)\b`)
	agNonSlug         = regexp.MustCompile(`[^a-z0-9.]+`)
	agEdgeDashes      = regexp.MustCompile(`^-+|-+$`)
	agDashRuns        = regexp.MustCompile(`-{2,}`)
	agKnownPrefix     = regexp.MustCompile(`^(gemini|claude|gpt)-`)
	agProRouteLabel   = regexp.MustCompile(`(?i)^Gemini 3\.1 Pro(?: \((?:High|Medium|Low)\))?$`)
)

func normalizeAGModel(name string) string {
	slug := jsTrim(name)
	if slug == "" {
		return ""
	}
	slug = agParenthetical.ReplaceAllString(slug, " ")
	slug = agEffortWords.ReplaceAllString(slug, " ")
	slug = agNonSlug.ReplaceAllString(strings.ToLower(slug), "-")
	slug = agEdgeDashes.ReplaceAllString(slug, "")
	slug = agDashRuns.ReplaceAllString(slug, "-")
	if slug == "" {
		return ""
	}
	slug = agServedBase(slug)
	for _, marker := range []string{"gemini", "claude", "gpt"} {
		if index := strings.Index(slug, marker); index >= 0 {
			slug = slug[index:]
			break
		}
	}
	if agKnownPrefix.MatchString(slug) {
		return slug
	}
	return "antigravity-" + slug
}

// A step that names no choice reports the model ID it was served by, which
// may add to the model's name a serving variant ("gemini-4-argon-s",
// "gemini-4-neon-control"), its state ("gemini-3-flash-preview"), a tier ("gemini-3.8-flash-tiered") or a thinking
// level ("gemini-4-hydrogen-tiered-xhigh", "gemini-4-neon-extra-low"). An
// Orchestrator planner reports its role and model
// ("gemini-pro-orchestrator-neon").
var (
	agServingSuffix      = regexp.MustCompile(`-(?:s|trial|control|preview|a|n|tiered|thinking|xhigh|high|medium|low|extra)$`)
	agOrchestratorServed = regexp.MustCompile(`^gemini-pro-orchestrator-([a-z]+)$`)
	agGeminiGeneration   = regexp.MustCompile(`^gemini-(?:4-)?([a-z]+)$`)
)

// agServedBase returns the Gemini model a served ID stands for, as named in
// the ID. Only parts that leave a known model are removed, so a distinct
// model ("gemini-3.5-flash-lite") keeps its own name.
func agServedBase(slug string) string {
	if !strings.HasPrefix(slug, "gemini-") {
		return slug
	}
	base := slug
	for {
		if m := agOrchestratorServed.FindStringSubmatch(base); m != nil {
			base = "gemini-" + m[1]
		}
		if _, ok := agGeminiModel(base); ok {
			return base
		}
		trimmed := agServingSuffix.ReplaceAllString(base, "")
		if trimmed == base {
			return slug
		}
		base = trimmed
	}
}

// agGeminiModels are the Gemini models with built-in rates.
var agGeminiModels = func() map[string]bool {
	out := map[string]bool{}
	for _, row := range geminiRateCards {
		out[row.Model] = true
	}
	return out
}()

// agGeminiModel returns the rate-card key of a Gemini model. Gemini 4 models
// are named with and without their generation ("gemini-4-neon", and
// "gemini-neon" since Antigravity 2.42); both name one model.
func agGeminiModel(name string) (string, bool) {
	if agGeminiModels[name] {
		return name, true
	}
	if m := agGeminiGeneration.FindStringSubmatch(name); m != nil {
		for _, key := range []string{"gemini-4-" + m[1], "gemini-" + m[1]} {
			if agGeminiModels[key] {
				return key, true
			}
		}
	}
	return "", false
}

// Orchestrator is a picker option, not a model: a planner (Carbon, Argon or Neon,
// named in the option) plans and reviews, and Gemini 4 Hydrogen implements.
// Its steps report the role in their model id, so each step is priced as the
// model that did it.
var agOrchestratorOption = regexp.MustCompile(`(?i)^\s*orchestrator\s*\(\s*(carbon|argon|neon)\s*\)\s*$`)

// agOrchestratorPlanner returns the planner model of an Orchestrator option.
func agOrchestratorPlanner(label string) string {
	if m := agOrchestratorOption.FindStringSubmatch(label); m != nil {
		return agCanonical("gemini-" + m[1])
	}
	return ""
}

// agRoutingModel is what Antigravity reports for a step it routed to the Pro
// model picked, without naming the model.
const agRoutingModel = "gemini-pro-default"

// agStepModel returns the model of one step while Orchestrator is selected.
func agStepModel(model, planner, reported string) string {
	if planner == "" {
		return model
	}
	switch {
	case agWorkerStep(reported):
		return agCanonical("gemini-hydrogen")
	case strings.Contains(strings.ToLower(reported), "orchestrator"), model == "antigravity-orchestrator":
		return planner
	}
	return model
}

// agNextPlanner tracks whether Orchestrator is selected. Its implementation
// steps carry their own label ("Gemini Flash"); only a choice of another
// model ends it.
func agNextPlanner(planner, selected, reported string) string {
	if selected == "" || agWorkerStep(reported) {
		return planner
	}
	return agOrchestratorPlanner(selected)
}

// agNextModel returns the conversation's model after one step. The step's
// choice wins over the model it reports. An Orchestrator worker step reports
// its own label ("Gemini Flash") and leaves the conversation's model as it
// was, so a later step that names no model is not priced as the worker's.
func agNextModel(model, selected, reported string) string {
	if agWorkerStep(reported) {
		return model
	}
	name := selected
	if name == "" {
		name = reported
	}
	if normalized := normalizeAGModel(name); normalized != "" {
		return normalized
	}
	return model
}

func agWorkerStep(reported string) bool {
	return strings.Contains(strings.ToLower(reported), "worker")
}

// agCanonical is the model key of a saved Antigravity step, for display,
// rates and custom rates alike. Served IDs and both names of a Gemini 4
// model resolve here, not only when parsing, so rows saved with one resolve
// without being parsed again.
func agCanonical(name string) string {
	key := canonicalModel(strings.TrimSpace(name))
	if model, ok := agGeminiModel(agServedBase(key)); ok {
		return model
	}
	return key
}

// agStepLabel is the step's own label, which for an Orchestrator worker is the
// worker's, else selected.
func agStepLabel(turn *agTurn, selected string) string {
	if turn != nil && turn.SelectedLabel != "" {
		return turn.SelectedLabel
	}
	return selected
}

// agFollowed is the model a conversation is on after some step, the
// Orchestrator planner if that is selected, and the latest choice, from the
// transcript or the database: a choice made in the picker reaches only the
// database, and a step that names no choice (a checkpoint, a rewound
// response) keeps it.
type agFollowed struct{ model, planner, selected string }

// step follows one step, given what the database holds of it, if anything,
// and the choice the transcript records there, and returns the model that did
// it. Only a choice made at this step outweighs the model it reports. The
// routing ID names none: it stands for the latest choice.
func (f *agFollowed) step(turn *agTurn, choice string) string {
	f.selected = cmp.Or(choice, f.selected)
	label, reported := agStepLabel(turn, choice), ""
	if turn != nil {
		reported = turn.Model
	}
	if label != "" && !agWorkerStep(reported) {
		f.selected = label
	}
	if label == "" && reported == agRoutingModel {
		label = f.selected
	}
	f.planner = agNextPlanner(f.planner, label, reported)
	f.model = agNextModel(f.model, label, reported)
	return cmp.Or(agStepModel(f.model, f.planner, reported), "antigravity-unknown")
}
