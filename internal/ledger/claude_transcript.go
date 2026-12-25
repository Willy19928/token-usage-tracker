package ledger

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var errClaudeInvalid = errors.New("invalid Claude usage")

var claudeUsageCounts = []string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"}

// claudeMessageUsage returns the usage of the message itself. Some entries
// carry zeros in the top-level counters while the request's real usage is in
// its "message" iterations; those are summed in place of the zeros. Every
// other field (speed, tier, thinking, tools) stays as recorded.
func claudeMessageUsage(u jsValue) jsValue {
	for _, key := range claudeUsageCounts {
		if v, ok := u.get(key); ok && v.kind == 'f' && v.f != 0 {
			return u
		}
	}
	iterations, ok := u.get("iterations")
	if !ok || iterations.kind != 'a' {
		return u
	}
	sums := map[string]float64{}
	found, hasSplit, splitMissing := false, false, false
	for _, item := range iterations.items {
		if kind, _ := item.str("type"); kind != "message" {
			continue
		}
		for _, key := range claudeUsageCounts {
			if v, ok := item.get(key); ok && v.kind == 'f' {
				sums[key] += v.f
				found = found || v.f != 0
			}
		}
		if split, ok := item.get("cache_creation"); ok && split.kind == 'o' {
			hasSplit = true
			for _, key := range []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"} {
				if v, ok := split.get(key); ok && v.kind == 'f' {
					sums[key] += v.f
				}
			}
		} else if v, ok := item.get("cache_creation_input_tokens"); ok && v.kind == 'f' && v.f != 0 {
			splitMissing = true
		}
	}
	if !found {
		return u
	}
	out := jsValue{kind: 'o', values: map[string]*jsValue{}}
	set := func(key string, value jsValue) {
		if _, exists := out.values[key]; !exists {
			out.keys = append(out.keys, key)
		}
		v := value
		out.values[key] = &v
	}
	for _, key := range u.keys {
		// The top-level split describes the zero counters being replaced.
		if key != "cache_creation" {
			set(key, *u.values[key])
		}
	}
	for _, key := range claudeUsageCounts {
		set(key, jsValue{kind: 'f', f: sums[key]})
	}
	// The cache duration stays unknown unless every iteration that wrote
	// to the cache says for how long.
	if !hasSplit || splitMissing {
		return out
	}
	split := jsValue{kind: 'o', values: map[string]*jsValue{}}
	for _, key := range []string{"ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens"} {
		v := jsValue{kind: 'f', f: sums[key]}
		split.keys = append(split.keys, key)
		split.values[key] = &v
	}
	set("cache_creation", split)
	return out
}

func claudeCount(v jsValue, ok bool) (int64, error) {
	if !ok || v.kind != 'f' {
		return 0, errClaudeInvalid
	}
	n, safe := safeIntFloat(v.f)
	if !safe || n < 0 {
		return 0, errClaudeInvalid
	}
	return n, nil
}

// optionalCount mirrors `value ?? 0` followed by the safe-integer check.
func optionalCount(parent jsValue, key string) (int64, error) {
	v, ok := parent.get(key)
	if !ok || v.kind == 'n' {
		return 0, nil
	}
	return claudeCount(v, true)
}

func jsString(v jsValue, ok bool) string {
	if !ok {
		return ""
	}
	switch v.kind {
	case 's':
		return v.s
	case 'f':
		return jsNumber(v.f)
	case 'b':
		return strconv.FormatBool(v.b)
	case 'n':
		return "null"
	}
	return v.stringify()
}

func truthyField(parent jsValue, key string) (jsValue, bool) {
	v, ok := parent.get(key)
	if !ok || !v.truthy() {
		return jsValue{}, false
	}
	return v, true
}

// orString mirrors `a || b || fallback` over string-valued fields.
func orString(fallback string, values ...jsValue) string {
	for _, value := range values {
		if value.truthy() {
			return jsString(value, true)
		}
	}
	return fallback
}

// claudeTranscriptName is the conversation a transcript is named after.
func claudeTranscriptName(file string) string {
	return strings.TrimSuffix(filepath.Base(file), ".jsonl")
}

func parseClaudeEntry(e jsValue, file string, line int64) ([]ClaudeRecord, error) {
	if kind, _ := e.str("type"); kind != "assistant" {
		return nil, nil
	}
	m, ok := truthyField(e, "message")
	if !ok {
		return nil, nil
	}
	mainUsage, ok := truthyField(m, "usage")
	if !ok {
		return nil, nil
	}
	session := claudeTranscriptName(file)
	if value, ok := truthyField(e, "sessionId"); ok {
		session = jsString(value, true)
	}
	rawTime, _ := e.get("timestamp")
	at, valid := parseJSTime(jsString(rawTime, rawTime.kind == 's'))
	if !valid || rawTime.kind != 's' {
		return nil, errClaudeInvalid
	}
	requested, hasRequested := e.str("requestedModel")
	mID, hasMID := truthyField(m, "id")
	requestID, hasRequestID := truthyField(e, "requestId")
	uuid, hasUUID := truthyField(e, "uuid")
	timestampText := jsString(rawTime, true)

	build := func(u jsValue, modelName, suffix string) (ClaudeRecord, error) {
		input, err := claudeCount(u.get("input_tokens"))
		if err != nil {
			return ClaudeRecord{}, err
		}
		cache, err := optionalCount(u, "cache_read_input_tokens")
		if err != nil {
			return ClaudeRecord{}, err
		}
		write, err := optionalCount(u, "cache_creation_input_tokens")
		if err != nil {
			return ClaudeRecord{}, err
		}
		output, err := claudeCount(u.get("output_tokens"))
		if err != nil {
			return ClaudeRecord{}, err
		}
		split, hasSplit := truthyField(u, "cache_creation")
		one, five := int64(0), write
		if hasSplit {
			if one, err = optionalCount(split, "ephemeral_1h_input_tokens"); err != nil {
				return ClaudeRecord{}, err
			}
			if five, err = optionalCount(split, "ephemeral_5m_input_tokens"); err != nil {
				return ClaudeRecord{}, err
			}
		}
		if one+five != write {
			return ClaudeRecord{}, errClaudeInvalid
		}
		var thinking int64
		hasThinking := false
		if details, ok := u.get("output_tokens_details"); ok && details.kind != 'n' {
			if value, ok := details.get("thinking_tokens"); ok && value.kind != 'n' {
				if thinking, err = claudeCount(value, true); err != nil {
					return ClaudeRecord{}, err
				}
				if thinking > output {
					return ClaudeRecord{}, errClaudeInvalid
				}
				hasThinking = true
			}
		}
		var identity string
		switch {
		case hasMID && hasRequestID:
			identity = "request:" + jsString(mID, true) + "\x00" + jsString(requestID, true)
		case hasMID:
			id := jsString(mID, true)
			identity = "message:" + session + "\x00" + id
			if !claudeMessageID.MatchString(id) {
				identity += "\x00" + timestampText
			}
		default:
			identity = "uuid:" + session + "\x00" + jsString(uuid, hasUUID)
		}
		if !hasMID && !hasUUID {
			return ClaudeRecord{}, errClaudeInvalid
		}
		reported := claudeCanonical(modelName)
		selected := reported
		if suffix == "" && hasRequested && requested != "" && claudeFamily.MatchString(requested) {
			selected = claudeCanonical(requested)
		}
		messageID := jsString(uuid, hasUUID)
		if hasMID {
			messageID = jsString(mID, true)
		}
		selectedModel := modelName
		if suffix == "" && hasRequested && requested != "" {
			selectedModel = requested
		}
		outputSplit := "combined"
		if hasThinking {
			outputSplit = "split"
		}
		mu, _ := m.get("usage")
		webSearch := int64(0)
		if tools, ok := u.get("server_tool_use"); ok && tools.kind == 'o' {
			if value, ok := tools.get("web_search_requests"); ok && value.truthy() && value.kind == 'f' {
				webSearch = int64(value.f)
			}
		}
		pick := func(key, fallback string) string {
			a, _ := u.get(key)
			b, _ := mu.get(key)
			return orString(fallback, a, b)
		}
		sidechain, _ := e.get("isSidechain")
		return ClaudeRecord{
			ID: hashText(identity + suffix), Session: hashText(session), MessageKey: hashText(session + "\x00" + messageID + suffix),
			IsSidechain: sidechain.truthy(), Timestamp: jsISOTime(at), Model: selected, SelectedModel: selectedModel, ReportedModel: modelName,
			Precision: "recorded", OutputSplit: outputSplit, TokenSource: "claude-jsonl",
			Cache5m: five, Cache1h: one, CacheDurationKnown: hasSplit || write == 0,
			Speed: pick("speed", "standard"), Geo: pick("inference_geo", "global"), Tier: pick("service_tier", "standard"),
			Source: hashText(file), SourceLine: line, WebSearch: webSearch,
			Totals: newTotals(input, cache, write, output-thinking, thinking),
		}, nil
	}
	modelValue, _ := m.get("model")
	modelName := orString("unknown", modelValue)
	first, err := build(claudeMessageUsage(mainUsage), modelName, "")
	if err != nil {
		return nil, err
	}
	out := []ClaudeRecord{first}
	if iterations, ok := mainUsage.get("iterations"); ok && iterations.kind == 'a' {
		advisor, _ := e.get("advisorModel")
		for index, item := range iterations.items {
			if kind, _ := item.str("type"); kind != "advisor_message" {
				continue
			}
			itemModel, _ := item.get("model")
			record, err := build(item, orString("unknown", itemModel, advisor), ":advisor:"+strconv.Itoa(index))
			if err != nil {
				return nil, err
			}
			out = append(out, record)
		}
	}
	return out, nil
}

// readClaudeTranscript returns the records of a transcript's lines and how
// many usage lines could not be read. ok is false when the file could not be
// read. A last line without a line end counts once it is whole JSON;
// otherwise it may still be being written, and unfinished is set so the file
// is read again even if it does not change.
func readClaudeTranscript(file string) (records []ClaudeRecord, invalid int, ok, unfinished bool) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, 0, false, false
	}
	lines := bytes.Split(data, []byte("\n"))
	last := len(lines) - 1
	for index, text := range lines {
		text = bytes.TrimSuffix(text, []byte("\r"))
		if !bytes.Contains(text, []byte(`"usage"`)) {
			continue
		}
		value, err := parseJS(text)
		if err != nil {
			if index == last {
				unfinished = true
			} else {
				invalid++
			}
			continue
		}
		parsed, err := parseClaudeEntry(value, file, int64(index+1))
		if err != nil {
			invalid++
			continue
		}
		records = append(records, parsed...)
	}
	return records, invalid, true, unfinished
}
