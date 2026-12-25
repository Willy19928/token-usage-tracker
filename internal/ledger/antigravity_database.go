package ledger

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/sqlitedb"
)

type protoField struct {
	num    uint64
	varint bool
	value  uint64
	safe   bool
	bytes  []byte
}

var errProto = errors.New("invalid Antigravity protobuf")

func protoVarint(buf []byte, offset int) (uint64, int, error) {
	var result uint64
	for count := 0; count < 10; count++ {
		if offset >= len(buf) {
			return 0, 0, errProto
		}
		b := buf[offset]
		offset++
		if count == 9 && b > 1 {
			return 0, 0, errProto
		}
		result |= uint64(b&0x7f) << (7 * count)
		if b&0x80 == 0 {
			return result, offset, nil
		}
	}
	return 0, 0, errProto
}

func protoFields(buf []byte) ([]protoField, error) {
	var fields []protoField
	offset := 0
	for offset < len(buf) {
		tag, next, err := protoVarint(buf, offset)
		if err != nil {
			return nil, err
		}
		if tag > 9007199254740991 {
			return nil, errProto
		}
		offset = next
		num, wire := tag/8, tag&7
		if num == 0 {
			return nil, errProto
		}
		switch wire {
		case 0:
			value, next, err := protoVarint(buf, offset)
			if err != nil {
				return nil, err
			}
			offset = next
			fields = append(fields, protoField{num: num, varint: true, value: value, safe: value <= 9007199254740991})
		case 2:
			length, next, err := protoVarint(buf, offset)
			if err != nil {
				return nil, err
			}
			offset = next
			if length > uint64(len(buf)-offset) {
				return nil, errProto
			}
			fields = append(fields, protoField{num: num, bytes: buf[offset : offset+int(length)]})
			offset += int(length)
		case 1:
			if len(buf)-offset < 8 {
				return nil, errProto
			}
			offset += 8
		case 5:
			if len(buf)-offset < 4 {
				return nil, errProto
			}
			offset += 4
		default:
			return nil, errProto
		}
	}
	return fields, nil
}

func firstField(fields []protoField, num uint64) (protoField, bool) {
	for _, f := range fields {
		if f.num == num {
			return f, true
		}
	}
	return protoField{}, false
}

// messageField returns a length-delimited field. A zero varint in its place
// counts as absent; any other varint makes the whole decode fail.
func messageField(fields []protoField, num uint64) ([]byte, bool, error) {
	f, ok := firstField(fields, num)
	if !ok {
		return nil, false, nil
	}
	if f.varint {
		if f.value == 0 {
			return nil, false, nil
		}
		return nil, false, errProto
	}
	return f.bytes, true, nil
}

func countField(fields []protoField, num uint64) (int64, bool) {
	f, ok := firstField(fields, num)
	if !ok || !f.varint || !f.safe {
		return 0, false
	}
	return int64(f.value), true
}

// Where a step's recorded usage comes from, as its TokenSource says.
const (
	agUsageFromGeneration = "gen-metadata"
	agUsageFromStep       = "steps-metadata"
	agUsageFromTranscript = "transcript-counters"
	agUsageEstimated      = "text-estimate"
)

type agUsage struct {
	ModelCode     *int64
	Uncached      int64
	Cached        int64
	CacheCreation int64
	TextOutput    int64
	Reasoning     int64
	OutputSplit   string
	ResponseID    *string
}

// ModelUsageStats field numbers as written by Antigravity:
// 1=model enum (NOT tokens), 2=input, 3=total output, 4=cache write,
// 5=cache read, 9=thinking output, 10=response output, 11=response ID.
func agUsageStats(buf []byte) (*agUsage, error) {
	fields, err := protoFields(buf)
	if err != nil {
		return nil, err
	}
	any := false
	for _, n := range []uint64{2, 3, 4, 5, 9, 10} {
		if _, ok := countField(fields, n); ok {
			any = true
		}
	}
	if !any {
		return nil, nil
	}
	total, hasTotal := countField(fields, 3)
	reasoning, hasReasoning := countField(fields, 9)
	text, hasText := countField(fields, 10)
	if !hasTotal {
		total = reasoning + text
	}
	if !hasReasoning && hasText && total >= text {
		reasoning, hasReasoning = total-text, true
	}
	if !hasText && hasReasoning && total >= reasoning {
		text, hasText = total-reasoning, true
	}
	split := "split"
	if !hasReasoning || !hasText || reasoning+text != total {
		reasoning, text, split = 0, total, "combined"
	}
	out := &agUsage{TextOutput: text, Reasoning: reasoning, OutputSplit: split}
	if code, ok := countField(fields, 1); ok {
		out.ModelCode = &code
	}
	out.Uncached, _ = countField(fields, 2)
	out.Cached, _ = countField(fields, 5)
	out.CacheCreation, _ = countField(fields, 4)
	if f, ok := firstField(fields, 11); ok && !f.varint {
		id := string(f.bytes)
		out.ResponseID = &id
	}
	return out, nil
}

func (u *agUsage) totals() totals {
	return newTotals(u.Uncached, u.Cached, u.CacheCreation, u.TextOutput, u.Reasoning)
}

type agTurn struct {
	Model         string
	SelectedLabel string
	ContextTokens int64
	Usage         *agUsage
	UsageSource   string
}

func agGenInfo(buf []byte) (turn agTurn, lastStep int64, hasStep bool, ok bool) {
	root, err := protoFields(buf)
	if err != nil {
		return
	}
	f1, present, err := messageField(root, 1)
	if err != nil || !present {
		return
	}
	inner, err := protoFields(f1)
	if err != nil {
		return
	}
	if value, present, err := messageField(inner, 19); err != nil {
		return
	} else if present {
		turn.Model = jsTrim(string(value))
	}
	if value, present, err := messageField(inner, 21); err != nil {
		return
	} else if present {
		turn.SelectedLabel = jsTrim(string(value))
	}
	if f9, present, err := messageField(inner, 9); err != nil {
		return
	} else if present {
		fields9, err := protoFields(f9)
		if err != nil {
			return
		}
		if f10, present, err := messageField(fields9, 10); err != nil {
			return
		} else if present {
			fields10, err := protoFields(f10)
			if err != nil {
				return
			}
			if tok, ok := countField(fields10, 1); ok {
				turn.ContextTokens = tok
			}
		}
	}
	for _, f := range inner {
		if f.num != 20 || (f.varint && f.value == 0) {
			continue
		}
		if f.varint {
			return
		}
		kv, err := protoFields(f.bytes)
		if err != nil {
			return
		}
		k, hasK, errK := messageField(kv, 1)
		v, hasV, errV := messageField(kv, 2)
		if errK != nil || (hasK && string(k) == "last_step_index" && errV != nil) {
			return
		}
		if hasK && string(k) == "last_step_index" && hasV {
			raw := jsTrim(string(v))
			if raw != "" && strings.Trim(raw, "0123456789") == "" {
				if parsed, err := strconv.ParseFloat(raw, 64); err == nil {
					if n, safe := safeIntFloat(parsed); safe {
						lastStep, hasStep = n, true
					}
				}
			}
		}
	}
	if f4, present, err := messageField(inner, 4); err != nil {
		return
	} else if present {
		usage, err := agUsageStats(f4)
		if err != nil {
			return
		}
		turn.Usage = usage
	}
	return turn, lastStep, hasStep, true
}

// agConversation is what a conversation database says about its turns.
type agConversation struct {
	// Turns holds the usage metadata by step. It is nil when the database is
	// missing or unreadable, so transcript counters are used instead; an empty
	// map means it was read fine but holds no usage metadata yet.
	Turns map[int64]agTurn
	// Billed lists the steps that call a model, in order: planner responses
	// and checkpoints, which summarize a long conversation. Times holds the
	// time each one recorded.
	Billed []int64
	Times  map[int64]time.Time
}

// agStepTime reads a step's google.protobuf.Timestamp (field 1 of its
// metadata).
func agStepTime(fields []protoField) (time.Time, bool) {
	value, present, err := messageField(fields, 1)
	if err != nil || !present {
		return time.Time{}, false
	}
	stamp, err := protoFields(value)
	if err != nil {
		return time.Time{}, false
	}
	seconds, ok := countField(stamp, 1)
	if !ok || seconds <= 0 {
		return time.Time{}, false
	}
	nanos, _ := countField(stamp, 2)
	if nanos >= int64(time.Second) {
		return time.Time{}, false
	}
	return time.Unix(seconds, nanos).UTC(), true
}

// readConversationDB reads a conversation database. complete is false when
// the database exists but could not be read in full, so its records may be
// worse than a later read would give.
func readConversationDB(ctx context.Context, path string) (conv agConversation, complete bool) {
	if path == "" {
		return conv, true
	}
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return conv, errors.Is(err, fs.ErrNotExist)
	}
	db, err := sqlitedb.OpenReadOnly(path, 1, 15*time.Second)
	if err != nil {
		return conv, false
	}
	defer db.Close()
	steps := map[int64]agTurn{}
	if err := sqlitedb.Each(ctx, db, func(rows *sql.Rows) error {
		var data any
		if err := rows.Scan(&data); err != nil {
			return err
		}
		blob, _ := data.([]byte)
		turn, last, hasStep, ok := agGenInfo(blob)
		if ok && hasStep && (turn.Usage != nil || turn.ContextTokens > 0) {
			turn.UsageSource = agUsageFromGeneration
			steps[last+1] = turn
		}
		return nil
	}, `SELECT data FROM gen_metadata ORDER BY idx`); err != nil {
		return conv, false
	}
	conv.Turns = steps
	conv.Times = map[int64]time.Time{}
	// The steps that call a model: planner responses (15) and checkpoints
	// (23), whose model call summarizes the conversation so far. Field 9 of
	// a step's metadata holds its usage.
	err = sqlitedb.Each(ctx, db, func(rows *sql.Rows) error {
		var idx int64
		var data any
		if rows.Scan(&idx, &data) != nil {
			return nil
		}
		conv.Billed = append(conv.Billed, idx)
		blob, _ := data.([]byte)
		fields, err := protoFields(blob)
		if err != nil {
			return nil
		}
		if at, ok := agStepTime(fields); ok {
			conv.Times[idx] = at
		}
		// The generation metadata may hold only the step's context size;
		// its usage then comes from the step's own metadata.
		turn, exists := steps[idx]
		if exists && turn.Usage != nil {
			return nil
		}
		f9, present, err := messageField(fields, 9)
		if err != nil || !present {
			return nil
		}
		if usage, err := agUsageStats(f9); err == nil && usage != nil {
			turn.Usage, turn.UsageSource = usage, agUsageFromStep
			steps[idx] = turn
		}
		return nil
	}, `SELECT idx, metadata FROM steps WHERE step_type IN (15,23) ORDER BY idx`)
	return conv, err == nil
}

// agModelBefore follows a conversation's model through the database steps
// Antigravity trimmed from the transcript's start: those before first, the
// first step the transcript holds.
func agModelBefore(conv agConversation, first int64) (followed agFollowed) {
	for _, idx := range conv.Billed {
		if idx >= first {
			break
		}
		if turn, ok := conv.Turns[idx]; ok {
			followed.step(&turn, "")
		}
	}
	return followed
}

// agDatabaseRecords reads a conversation from its database alone, emitting one
// record per billed step with recorded usage. The model is followed as the
// transcript would follow it: the choice each step names, and the
// Orchestrator roles. A checkpoint names no model, so the conversation's
// model carries on.
func agDatabaseRecords(conv agConversation, session string) []AntigravityRecord {
	var out []AntigravityRecord
	var followed agFollowed
	for _, idx := range conv.Billed {
		turn, found := conv.Turns[idx]
		if !found {
			continue
		}
		modelName := followed.step(&turn, "")
		at, hasTime := conv.Times[idx]
		if turn.Usage == nil || !hasTime {
			continue
		}
		counts := turn.Usage.totals()
		if counts.Total == 0 {
			continue
		}
		step := idx
		record := AntigravityRecord{
			Line: idx + 1, StepIndex: &step, Timestamp: jsISOTime(at), Model: modelName,
			Precision: "recorded", TokenSource: turn.UsageSource, OutputSplit: turn.Usage.OutputSplit,
			Totals: counts, Session: session, Source: agSourceDatabase,
		}
		if label := agStepLabel(&turn, followed.selected); label != "" {
			record.SelectedModel = &label
		}
		record.setTurn(&turn)
		out = append(out, record)
	}
	return out
}
