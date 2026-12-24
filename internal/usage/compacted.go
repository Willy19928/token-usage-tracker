package usage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// A compacted record carries the replaced history first and its usage record
// last, often megabytes into the line. maxCompactedField bounds each kept
// field; the usage record and resume metadata are small.
const maxCompactedField = 1 << 20

// compactedHeadSize is how much of a line's start holds its envelope type.
const compactedHeadSize = 512

// compactedFields walks one JSONL line as it streams and keeps only the top
// level timestamp and type and a few payload fields, never the history.
type compactedFields struct {
	depth     int
	object    [3]bool // whether the container at depth 1 and 2 is an object
	expectKey [3]bool
	pending   [3]bool // a ':' was read and its value has not started
	keys      [3]string

	inString, escape, keying bool
	key                      []byte

	capturing     bool
	captureName   string
	captureDepth  int
	captureScalar bool
	capture       []byte
	fields        map[string][]byte
}

func newCompactedFields() *compactedFields {
	return &compactedFields{fields: map[string][]byte{}}
}

func (f *compactedFields) wanted(depth int) string {
	switch {
	case depth == 1 && (f.keys[1] == "timestamp" || f.keys[1] == "type"):
		return f.keys[1]
	case depth == 2 && f.keys[1] == "payload":
		switch f.keys[2] {
		case "window_number", "latest_token_usage_record", "resume_metadata":
			return "payload." + f.keys[2]
		}
	}
	return ""
}

// valueStarts is called at the first byte of a value at the current depth.
func (f *compactedFields) valueStarts(scalar bool) {
	d := f.depth
	if d < 1 || d > 2 || !f.pending[d] {
		return
	}
	f.pending[d] = false
	if name := f.wanted(d); name != "" && !f.capturing {
		f.capturing, f.captureName, f.captureDepth, f.captureScalar = true, name, d, scalar
		f.capture = f.capture[:0]
	}
}

func (f *compactedFields) finish() {
	if f.capturing && len(f.capture) <= maxCompactedField {
		f.fields[f.captureName] = append([]byte(nil), f.capture...)
	}
	f.capturing = false
}

func (f *compactedFields) feed(data []byte) {
	for _, c := range data {
		finishAfter := false
		switch {
		case f.inString:
			switch {
			case f.escape:
				f.escape = false
			case c == '\\':
				f.escape = true
			case c == '"':
				f.inString = false
				if f.keying {
					f.keys[f.depth] = string(f.key)
					f.keying = false
				}
				finishAfter = f.capturing && f.captureScalar && f.depth == f.captureDepth
			}
			if f.keying && len(f.key) < 64 {
				f.key = append(f.key, c)
			}
		case c == '"':
			d := f.depth
			if d >= 1 && d <= 2 && f.object[d] && f.expectKey[d] {
				f.keying = true
				f.key = f.key[:0]
			} else {
				f.valueStarts(true)
			}
			f.inString = true
		case c == '{' || c == '[':
			f.valueStarts(false)
			f.depth++
			// A damaged line may close more than it opened.
			if f.depth >= 1 && f.depth <= 2 {
				f.object[f.depth] = c == '{'
				f.expectKey[f.depth] = c == '{'
				f.pending[f.depth] = false
				f.keys[f.depth] = ""
			}
		case c == '}' || c == ']':
			if f.capturing && f.captureScalar && f.depth == f.captureDepth {
				f.finish()
			}
			f.depth--
			finishAfter = f.capturing && !f.captureScalar && f.depth == f.captureDepth
		case c == ':':
			if d := f.depth; d >= 1 && d <= 2 && f.object[d] {
				f.expectKey[d] = false
				f.pending[d] = true
			}
		case c == ',':
			if f.capturing && f.captureScalar && f.depth == f.captureDepth {
				f.finish()
			}
			if d := f.depth; d >= 1 && d <= 2 && f.object[d] {
				f.expectKey[d] = true
			}
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			if f.capturing && f.captureScalar && f.depth == f.captureDepth && !f.inString {
				f.finish()
			}
		default:
			f.valueStarts(true)
		}
		if f.capturing {
			if len(f.capture) <= maxCompactedField {
				f.capture = append(f.capture, c)
			}
		}
		if finishAfter {
			f.finish()
		}
	}
}

// topLevelType is the envelope type once it has been read, or "".
func (f *compactedFields) topLevelType() string {
	var value string
	if raw, ok := f.fields["type"]; ok && json.Unmarshal(raw, &value) == nil {
		return value
	}
	return ""
}

// record rebuilds a small compacted envelope from the kept fields.
func (f *compactedFields) record() []byte {
	var out bytes.Buffer
	out.WriteString(`{"type":"compacted"`)
	if raw, ok := f.fields["timestamp"]; ok && json.Valid(raw) {
		out.WriteString(`,"timestamp":`)
		out.Write(raw)
	}
	out.WriteString(`,"payload":{`)
	first := true
	for _, name := range []string{"window_number", "latest_token_usage_record", "resume_metadata"} {
		raw, ok := f.fields["payload."+name]
		if !ok || !json.Valid(raw) {
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.WriteString(`"` + name + `":`)
		out.Write(raw)
	}
	out.WriteString(`}}`)
	return out.Bytes()
}

// compactedHead reports whether a line's first bytes start a compacted
// envelope, whose type Codex writes before the payload.
func compactedHead(fragment []byte) bool {
	head := fragment
	if len(head) > compactedHeadSize {
		head = head[:compactedHeadSize]
	}
	if !bytes.Contains(head, []byte(`"type":"compacted"`)) {
		return false
	}
	probe := newCompactedFields()
	probe.feed(head)
	return probe.topLevelType() == "compacted"
}

type compactedPayload struct {
	WindowNumber   int64                `json:"window_number"`
	Record         *responseUsageRecord `json:"latest_token_usage_record"`
	ResumeMetadata *struct {
		PreviousTurnSettings *struct {
			Model string `json:"model"`
		} `json:"previous_turn_settings"`
	} `json:"resume_metadata"`
}

// foreignTo reports whether the record names a thread other than the file's.
func (r *responseUsageRecord) foreignTo(sessionID string) bool {
	return r != nil && r.ThreadID != "" && sessionID != "" && r.ThreadID != sessionID
}

// inheritedBase is the thread counter a compacted record carries over.
func (r *responseUsageRecord) inheritedBase() (model.TokenUsage, bool) {
	if r == nil {
		return model.TokenUsage{}, false
	}
	base := r.ThreadUsage.usage()
	return base, validTokenUsage(base) && !base.IsZero()
}

func (p compactedPayload) previousModel() string {
	if p.ResumeMetadata == nil || p.ResumeMetadata.PreviousTurnSettings == nil {
		return ""
	}
	return p.ResumeMetadata.PreviousTurnSettings.Model
}

// processCompacted counts the compaction request a compacted record embeds.
// A normal rollout writes the same record just before it, so the response
// identity keeps it from counting twice. A rollout Codex rewrote to start at a
// later window has lost that earlier line, and this copy is the only one.
func (s *Scanner) processCompacted(ctx context.Context, env envelope, path, home string, meta model.SessionInfo, cursor *store.FileCursor, result *fileScanResult) error {
	var payload compactedPayload
	if err := json.Unmarshal(env.Payload, &payload); err != nil {
		return &recordError{err}
	}
	opening := cursor.Rewrite.Opening
	record := payload.Record
	foreign := record.foreignTo(cursor.SessionID)
	if opening && payload.WindowNumber > 1 && !foreign {
		cursor.Rewrite.Rewritten = true
	}
	cursor.Rewrite.Opening = false
	if !foreign {
		settleTimes(cursor, env.Timestamp)
	}
	if cursor.Model == "" {
		// The rewrite puts this record before the turn's own settings.
		cursor.Model = payload.previousModel()
	}
	if foreign {
		// A thread that opens on another thread's compacted context (a new
		// guardian takes over its predecessor's) first repeats that thread's
		// counter, which the other thread's own rollout counted.
		if base, ok := record.inheritedBase(); ok && opening {
			// Its own thread counter goes on from there, also past a turn
			// counter that restarts.
			cursor.Rewrite.Inherited = &base
			if cursor.Cumulative.IsZero() {
				cursor.Cumulative, cursor.InheritedBaseline = base, true
			}
		}
		return nil
	}
	if record == nil || record.ResponseID == "" {
		return nil
	}
	if known, err := s.Store.ResponseRecorded(ctx, cursor.SessionID, record.ResponseID); err != nil {
		return err
	} else if known {
		result.Duplicates++
		return nil
	}
	if opening && cursor.Rewrite.Rewritten && record.ThreadID == cursor.SessionID &&
		cursor.Cumulative.IsZero() && !cursor.InheritedBaseline {
		// The thread total before this compaction includes the compaction of
		// the window that was cut off, which no token count of this file has.
		accounted, err := s.Store.SessionUsage(ctx, cursor.SessionID)
		if err != nil {
			return err
		}
		thread, u := record.ThreadUsage.usage(), record.Usage.usage()
		if accounted.IsZero() && validTokenUsage(thread) && thread.MonotonicFrom(u) {
			if before := thread.Sub(u); !before.IsZero() {
				cursor.Rewrite.Trimmed, cursor.Rewrite.TrimmedID = &before, record.ResponseID
			}
		}
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return &recordError{err}
	}
	// The record belongs to the turn it names, but the file's turn and token
	// counter stay where they are: the first token count may still follow.
	turn, contextTurn := cursor.TurnID, cursor.ContextTurn
	err = s.processResponse(ctx, envelope{Timestamp: env.Timestamp, Type: "token_usage_record", Payload: raw}, path, home, meta, cursor, result)
	cursor.TurnID, cursor.ContextTurn = turn, contextTurn
	return err
}

// settleTimes tells from the file's first request, written at, whether Codex
// rewrote the file with its session_meta time on every record: no request is
// that quick. Another thread's compacted context and counter, which a new
// guardian opens on, are written at once and tell nothing.
func settleTimes(cursor *store.FileCursor, at string) {
	if cursor.Rewrite.MetaAt == "" || cursor.Rewrite.Flat {
		return
	}
	if at == cursor.Rewrite.MetaAt {
		cursor.Rewrite.Flat = true
	} else {
		cursor.Rewrite.MetaAt, cursor.Rewrite.TurnStarts = "", nil
	}
}

// bookTrimmedWindow counts what the cut-off window's compaction used: the
// thread total before the rewrite's first compaction less the first token
// count, which leaves compactions out. When it happened is not known.
func (s *Scanner) bookTrimmedWindow(ctx context.Context, first model.UsageEvent, trimmed model.TokenUsage, responseID string, current model.TokenUsage, path string, result *fileScanResult) error {
	if !trimmed.MonotonicFrom(current) {
		return nil
	}
	gap := trimmed.Sub(current)
	if gap.Total <= 0 {
		return nil
	}
	event := first
	event.ID = fmt.Sprintf("jsonl-trimmed:%x", sha256.Sum256([]byte(first.SessionID+"\x00"+responseID)))
	event.TurnID = ""
	event.Usage = gap
	event.Confidence = model.ConfidenceGapFallback
	return s.insertEvent(ctx, event, path, result)
}

// recordTime is when a record happened. A rewritten rollout repeats the
// session_meta time on every record, so a record of a turn that has started
// takes the turn's own start time instead.
func (s *Scanner) recordTime(cursor *store.FileCursor, turnID string, at time.Time) time.Time {
	if cursor.Rewrite.MetaAt == "" || turnID == "" {
		return at
	}
	flat, err := parseTimestamp(cursor.Rewrite.MetaAt)
	if err != nil || !at.Equal(flat) {
		return at
	}
	if started := time.Unix(cursor.Rewrite.TurnStarts[turnID], 0).UTC(); started.After(flat) {
		return started
	}
	return at
}

// withTurnStart returns starts with the turn's start, or without the turn at 0.
// The map given stays as it is: a record that fails takes its cursor back.
func withTurnStart(starts map[string]int64, turn string, at int64) map[string]int64 {
	starts = maps.Clone(starts)
	if at <= 0 {
		delete(starts, turn)
		return starts
	}
	if starts == nil {
		starts = map[string]int64{}
	}
	starts[turn] = at
	return starts
}

// observeTurnTime keeps the inner times of a rewritten rollout's turns. A
// record takes its turn's start time when that is known, and every event of
// the turn moves to its end once task_complete or turn_aborted is read. A turn cut
// by the rewrite has no task_started, so only the second step applies to it.
// An end that leaves out the start has it from the turn's task_started, read
// earlier in the file.
func (s *Scanner) observeTurnTime(ctx context.Context, payload eventPayload, at string, cursor *store.FileCursor, result *fileScanResult) error {
	turn := payload.TurnID
	if cursor.Rewrite.MetaAt == "" || turn == "" {
		return nil
	}
	flat, err := parseTimestamp(cursor.Rewrite.MetaAt)
	if err != nil {
		return nil
	}
	switch payload.Type {
	case "task_started":
		// A turn can start before the first request tells the file is flat.
		if at != cursor.Rewrite.MetaAt {
			return nil
		}
		if payload.StartedAt > flat.Unix() {
			cursor.Rewrite.TurnStarts = withTurnStart(cursor.Rewrite.TurnStarts, turn, payload.StartedAt)
		}
	case "task_complete", "turn_aborted":
		if !cursor.Rewrite.Flat {
			return nil
		}
		// The turn's events end at its completion, whether they were read
		// before its start was known (flattened) or after (at its start).
		started := payload.StartedAt
		if started <= 0 {
			started = cursor.Rewrite.TurnStarts[turn]
		}
		cursor.Rewrite.TurnStarts = withTurnStart(cursor.Rewrite.TurnStarts, turn, 0)
		at := payload.CompletedAt
		if at <= 0 {
			at = started
		}
		if when := time.Unix(at, 0).UTC(); at > 0 && when.After(flat) {
			from := []time.Time{flat}
			if started > 0 {
				from = append(from, time.Unix(started, 0).UTC())
			}
			moved, err := s.Store.RetimeTurnEvents(ctx, cursor.SessionID, turn, when, from...)
			if err != nil {
				return err
			}
			result.Corrections += moved
		}
	}
	return nil
}
