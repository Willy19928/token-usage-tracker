package ledger

import (
	"bytes"
	"cmp"
	"math"
)

// Antigravity transcripts: one JSON event a line, without a response ID, a
// thinking split or cache writes, and often without any usage at all, which is
// then estimated from the text.

func isCJK(r rune) bool {
	return (r >= 0x3400 && r <= 0x4dbf) || (r >= 0x4e00 && r <= 0x9fff) || (r >= 0x3040 && r <= 0x30ff)
}

func estimateTokens(text string) int64 {
	var cjk, other int64
	for _, r := range text {
		if isCJK(r) {
			cjk++
		} else {
			other++
		}
	}
	return cjk + (other+3)/4
}

func valueTokens(value jsValue, ok bool) int64 {
	if !ok || value.kind == 'n' {
		return 0
	}
	if value.kind == 's' {
		return estimateTokens(value.s)
	}
	return estimateTokens(value.stringify())
}

// contextTokensOf estimates what an event adds to the context.
func contextTokensOf(event jsValue) int64 {
	tokens := valueTokens(event.get("content"))
	if kind, _ := event.str("type"); kind == agPlannerResponse {
		if calls, ok := event.get("tool_calls"); ok && calls.truthy() {
			tokens += valueTokens(calls, true)
		}
	}
	return tokens
}

const (
	agPlannerResponse = "PLANNER_RESPONSE"
	agCheckpoint      = "CHECKPOINT"
)

// agEvent is one event of a transcript, with its line, not counting blank
// ones.
type agEvent struct {
	jsValue
	line int64
}

// readAntigravityEvents reads a transcript's events. A line that is not JSON
// is skipped and counted in invalid; unfinished is set when that line is the
// last one and has no line end yet, so it may still be being written.
func readAntigravityEvents(data []byte) (events []agEvent, invalid int, unfinished bool) {
	lines := bytes.Split(data, []byte("\n"))
	line := int64(0)
	for i, text := range lines {
		text := jsTrim(string(text))
		if text == "" {
			continue
		}
		line++
		switch value, err := parseJS([]byte(text)); {
		case err == nil:
			events = append(events, agEvent{value, line})
		case i == len(lines)-1:
			unfinished = true
		default:
			invalid++
		}
	}
	return events, invalid, unfinished
}

// selectionChoices finds the model choices a transcript records, on the line
// where each takes effect: a choice made during a turn applies from the next
// input. Lines where none takes effect hold "". A choice is an event, not a
// state: choosing a model again after a picker choice the transcript never
// saw still applies.
func selectionChoices(events []agEvent) []string {
	pending, active := "", false
	out := make([]string, len(events))
	for i, event := range events {
		kind, _ := event.str("type")
		change := ""
		if kind == "USER_INPUT" || kind == "USER_SETTINGS_CHANGE" {
			if content, ok := event.str("content"); ok {
				if m := agSelectionChange.FindStringSubmatch(content); m != nil {
					change = jsTrim(m[1])
				}
			}
		}
		switch {
		case kind == "USER_INPUT":
			out[i] = cmp.Or(change, pending)
			pending, active = "", true
		case change != "":
			if active {
				pending = change
			} else {
				out[i], pending = change, ""
			}
		case kind == "TASK_COMPLETED" || kind == "TURN_END" || kind == "CANCELLED":
			active = false
		}
	}
	return out
}

// parseAntigravityTranscript walks one transcript from the start, giving one
// record per billed planner response and checkpoint.
func parseAntigravityTranscript(session string, conv agConversation, events []agEvent) (out []AntigravityRecord) {
	choices := selectionChoices(events)
	billedStep := func(event agEvent) (int64, bool) {
		kind, _ := event.str("type")
		if kind != agPlannerResponse && kind != agCheckpoint {
			return 0, false
		}
		n, ok := event.safeInt("step_index")
		// A checkpoint that records no usage made no model call, so it is no
		// use of its step index.
		if ok && kind == agCheckpoint && transcriptUsage(event.jsValue) == nil && conv.Turns[n].Usage == nil {
			return 0, false
		}
		return n, ok
	}
	// The latest billed step for each step index. Only that step may take the
	// step's database record.
	latest := map[int64]int{}
	first := int64(math.MaxInt64)
	for i, event := range events {
		if n, ok := billedStep(event); ok {
			latest[n] = i
			first = min(first, n)
		}
	}
	// Steps that Antigravity trimmed from the transcript's start set where the
	// model begins.
	var followed agFollowed
	if len(latest) > 0 {
		followed = agModelBefore(conv, first)
	}
	var contextTokens, eventTokens, previousContext int64
	lastPlannerModel := ""
	for i, event := range events {
		// What an event adds to the context counts from the next one on.
		contextTokens += eventTokens
		eventTokens = contextTokensOf(event.jsValue)
		kind, _ := event.str("type")
		timestamp, _ := event.str("created_at")
		var turn *agTurn
		superseded := ""
		if n, ok := billedStep(event); ok {
			if use := latest[n]; use == i {
				if found, ok := conv.Turns[n]; ok {
					turn = &found
				}
			} else {
				// An earlier use of a reused step index; the database holds
				// the latest use, not this one.
				if at, _ := events[use].str("created_at"); at == timestamp {
					continue // the same response written twice
				}
				superseded = timestamp
			}
		}
		modelName := followed.step(turn, choices[i])
		if _, ok := parseJSTime(timestamp); !ok {
			continue
		}
		usage, source := transcriptUsage(event.jsValue), agUsageFromTranscript
		if turn != nil && turn.Usage != nil {
			usage, source = turn.Usage, turn.UsageSource
		}
		record := AntigravityRecord{
			Line: event.line, Timestamp: timestamp, Model: modelName, Session: session, Superseded: superseded,
		}
		switch {
		case kind == agPlannerResponse:
			if turn != nil && turn.ContextTokens > 0 {
				contextTokens = turn.ContextTokens
			} else if usage != nil {
				contextTokens = usage.Uncached + usage.Cached
			}
		case kind != agCheckpoint || usage == nil:
			// A checkpoint is billed only by its recorded usage, and leaves
			// the context estimate of the planner responses as it was.
			continue
		}
		if usage != nil {
			record.Precision, record.TokenSource, record.OutputSplit = "recorded", source, usage.OutputSplit
			record.Totals = usage.totals()
		} else {
			if lastPlannerModel != "" && agCanonical(modelName) != agCanonical(lastPlannerModel) {
				previousContext = 0
			}
			record.Precision, record.TokenSource, record.OutputSplit = "estimated", agUsageEstimated, "estimated"
			// Only string content counts as planner output; tool calls are re-encoded.
			content, _ := event.str("content")
			thinking, _ := event.str("thinking")
			record.Totals = newTotals(max(0, contextTokens-previousContext), 0, 0,
				estimateTokens(content)+valueTokens(event.get("tool_calls")), estimateTokens(thinking))
		}
		if record.Totals.Total == 0 {
			continue
		}
		if n, ok := event.safeInt("step_index"); ok {
			record.StepIndex = &n
		}
		if label := agStepLabel(turn, followed.selected); label != "" {
			record.SelectedModel = &label
		}
		if turn != nil {
			record.setTurn(turn)
		}
		out = append(out, record)
		if kind == agPlannerResponse {
			previousContext, lastPlannerModel = contextTokens, modelName
		}
	}
	return out
}

// transcriptUsage is the usage an event records itself, nil without any.
func transcriptUsage(event jsValue) *agUsage {
	input, ok1 := event.safeInt("input_tokens")
	cached, ok2 := event.safeInt("cache_read_tokens")
	output, ok3 := event.safeInt("output_tokens")
	if !ok1 || !ok2 || !ok3 || input < 0 || cached < 0 || output < 0 || input+cached+output == 0 {
		return nil
	}
	write := int64(0)
	if value, ok := event.get("cache_write_tokens"); ok && value.kind != 'n' {
		if write, ok = event.safeInt("cache_write_tokens"); !ok || write < 0 {
			return nil
		}
	}
	return &agUsage{Uncached: input, Cached: cached, CacheCreation: write, TextOutput: output, OutputSplit: "combined"}
}
