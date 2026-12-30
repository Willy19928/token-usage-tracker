package usage

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

const (
	// maxRelevantRecord bounds a record the scanner uses.
	maxRelevantRecord = 8 << 20
	recordProbeLimit  = 16 << 10
)

// Records reads a rollout line by line and stops at each record the scanner
// uses: the metadata, a turn's context, start, settings or end, a request, a
// token count, or a compaction, of which only the small fields are kept.
type Records struct {
	// Line is the record read last, unless it was too large to keep.
	Line     []byte
	TooLarge bool
	// Start is where that record starts. Offset is where the complete lines
	// read end, those not used included.
	Start, Offset int64
	// Partial is set when what is left is a last line still being written that
	// can become one of these records.
	Partial bool
	// Timed asks for Latest, the latest time of the complete lines read, those
	// not used included.
	Timed  bool
	Latest time.Time
	// Err is why reading failed, if it did.
	Err error

	ctx      context.Context
	file     io.Closer
	buffered *bufio.Reader
	lines    int64 // the complete lines read
	ended    bool
}

// OpenRecords reads the records between two offsets of a rollout, or up to its
// end when to is negative.
func OpenRecords(ctx context.Context, path string, from, to int64) (*Records, error) {
	file, err := openRolloutAt(path, from)
	if err != nil {
		return nil, err
	}
	var content io.Reader = file
	if to >= 0 {
		content = io.LimitReader(file, to-from)
	}
	return &Records{ctx: ctx, file: file, buffered: bufio.NewReaderSize(content, 64<<10), Start: from, Offset: from}, nil
}

func (r *Records) Close() { _ = r.file.Close() }

// Next reads the next record. It returns false at the end or when Err is set.
func (r *Records) Next() bool {
	for !r.ended {
		if r.Err = r.ctx.Err(); r.Err != nil {
			break
		}
		var at time.Time
		if r.Timed {
			head, _ := r.buffered.Peek(compactedHeadSize)
			at = lineTime(head)
		}
		line, consumed, complete, tooLarge, err := readSelectiveRecord(r.buffered, maxRelevantRecord)
		if err != nil && !errors.Is(err, io.EOF) {
			r.Err = err
			break
		}
		r.ended = err != nil
		if !complete {
			// A later append makes the line whole; it is read then.
			r.Partial = consumed > 0
			break
		}
		r.Start, r.Offset = r.Offset, r.Offset+consumed
		r.lines++
		if at.After(r.Latest) {
			r.Latest = at
		}
		if tooLarge || len(line) > 0 {
			r.Line, r.TooLarge = line, tooLarge
			return true
		}
	}
	r.ended, r.Line, r.TooLarge = true, nil, false
	return false
}

// lineTime is the time a line's start gives, or the zero time.
func lineTime(head []byte) time.Time {
	head, _, _ = bytes.Cut(head, []byte{'\n'})
	fields := newCompactedFields()
	fields.feed(head)
	var value string
	if json.Unmarshal(fields.fields["timestamp"], &value) != nil {
		return time.Time{}
	}
	at, _ := parseTimestamp(value)
	return at
}

// envelope is the record read last; ok is false when it is too large or
// damaged.
func (r *Records) envelope() (env envelope, ok bool) {
	ok = !r.TooLarge && json.Unmarshal(r.Line, &env) == nil
	return env, ok
}

// readSelectiveRecord streams a JSONL record. It keeps only a small probe for
// irrelevant records and never allocates an entire prompt/reply/tool-output
// line. Relevant metadata, task-boundary, and token records are capped separately.
// A last line that is not whole consumes nothing when it will not be used either.
func readSelectiveRecord(reader *bufio.Reader, maxRelevant int) (record []byte, consumed int64, complete, tooLarge bool, finalErr error) {
	var probe []byte
	var kept []byte
	relevant := false
	decided := false
	// The envelope type comes first. A compacted line is streamed apart, so
	// its first bytes are held until there are enough to tell.
	var head []byte
	headDecided := false
	for {
		fragment, err := reader.ReadSlice('\n')
		if !headDecided {
			if len(head)+len(fragment) < compactedHeadSize && errors.Is(err, bufio.ErrBufferFull) {
				head = append(head, fragment...)
			} else {
				headDecided = true
				if compactedHead(append(append([]byte(nil), head...), fragment...)) {
					return readCompactedRecord(reader, head, fragment, err)
				}
			}
		}
		consumed += int64(len(fragment))
		if !decided {
			if !tooLarge && len(kept)+len(fragment) <= maxRelevant {
				kept = append(kept, fragment...)
			} else {
				tooLarge = true
				kept = nil
			}
			remaining := recordProbeLimit - len(probe)
			if remaining > 0 {
				if len(fragment) < remaining {
					probe = append(probe, fragment...)
				} else {
					probe = append(probe, fragment[:remaining]...)
				}
			}
			relevant = interestingProbe(probe)
			if relevant || len(probe) >= recordProbeLimit || bytes.Contains(fragment, []byte{'\n'}) || err == io.EOF {
				decided = true
				if !relevant {
					kept = nil
					tooLarge = false
				}
			}
		} else if relevant && !tooLarge {
			if len(kept)+len(fragment) <= maxRelevant {
				kept = append(kept, fragment...)
			} else {
				tooLarge = true
				kept = nil
			}
		}
		if err == nil {
			record = bytes.TrimSuffix(kept, []byte{'\n'})
			record = bytes.TrimSuffix(record, []byte{'\r'})
			return record, consumed, true, tooLarge, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if !relevant {
				if unusedTail(probe) {
					consumed = 0
				}
				return nil, consumed, false, false, io.EOF
			}
			if tooLarge {
				return nil, consumed, false, true, io.EOF
			}
			// JSONL writers can finish a valid final line without '\n'. It is
			// complete only when the JSON itself is syntactically complete.
			if last := bytes.TrimSpace(kept); json.Valid(last) {
				return last, consumed, true, false, io.EOF
			}
			return nil, consumed, false, false, io.EOF
		}
		return nil, consumed, false, tooLarge, err
	}
}

// unusedTail reports whether a last line without a line break, which names no
// record the scanner uses in its probe, does not come to name one either: it is
// blank, whole, or longer than the probe.
func unusedTail(probe []byte) bool {
	line := bytes.TrimSpace(probe)
	return len(probe) >= recordProbeLimit || len(line) == 0 || json.Valid(line)
}

// readCompactedRecord streams the rest of a compacted line and returns only
// its small fields. The replaced history it carries is never kept.
func readCompactedRecord(reader *bufio.Reader, head, fragment []byte, err error) ([]byte, int64, bool, bool, error) {
	fields := newCompactedFields()
	fields.feed(head)
	consumed := int64(len(head))
	for {
		consumed += int64(len(fragment))
		fields.feed(fragment)
		switch {
		case err == nil:
			return fields.record(), consumed, true, false, nil
		case errors.Is(err, bufio.ErrBufferFull):
			fragment, err = reader.ReadSlice('\n')
		case errors.Is(err, io.EOF):
			// A final line without '\n' is complete once its JSON closes.
			if fields.depth == 0 && consumed > 0 {
				return fields.record(), consumed, true, false, io.EOF
			}
			return nil, consumed, false, false, io.EOF
		default:
			return nil, consumed, false, false, err
		}
	}
}

// usedRecords are the kinds of records the scanner uses, as a line names them.
// A compaction, which can be very large, is told by compactedHead.
var usedRecords = [][]byte{
	[]byte(`"session_meta"`), []byte(`"turn_context"`), []byte(`"task_started"`), []byte(`"task_complete"`),
	[]byte(`"turn_aborted"`), []byte(`"thread_settings_applied"`), []byte(`"token_usage_record"`), []byte(`"token_count"`),
}

func interestingProbe(probe []byte) bool {
	for _, kind := range usedRecords {
		if bytes.Contains(probe, kind) {
			return true
		}
	}
	return false
}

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
