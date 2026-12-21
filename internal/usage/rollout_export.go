package usage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

// WalkRollouts lists the logical rollout paths of a Codex home, mapping a
// compressed copy to its .jsonl name the same way the accounting scanner does.
func WalkRollouts(home string) []string { return walkRollouts(home) }

// StatRollout stats a logical rollout path; a compressed copy reports its
// decompressed size.
func StatRollout(path string) (os.FileInfo, error) { return statRollout(path) }

// OpenRolloutAt opens a logical rollout path positioned at offset in its
// decompressed content.
func OpenRolloutAt(path string, offset int64) (io.ReadCloser, error) {
	return openRolloutAt(path, offset)
}

// RolloutBoundary identifies the bytes of a rollout that end at offset, so a
// reader resuming there can tell whether what it read is still in place.
func RolloutBoundary(path string, offset int64) (string, error) { return hashBoundary(path, offset) }

// ReadRecord reads the next line of a rollout and returns it when the scanner
// uses its kind of record: a turn's start, settings or end, a request, a token
// count, or a compaction, of which only the small fields are kept. complete is
// false for a last line still being written.
func ReadRecord(reader *bufio.Reader) (line []byte, consumed int64, complete bool, err error) {
	line, consumed, complete, _, err = readSelectiveRecord(reader, defaultMaxRelevantRecord)
	return line, consumed, complete, err
}

// RolloutOpenedAt is the outer timestamp of a rollout's session_meta line.
// Codex repeats it on every record of a rollout it rewrote from a later
// compaction window.
func RolloutOpenedAt(path string) (time.Time, bool) {
	file, err := openRollout(path)
	if err != nil {
		return time.Time{}, false
	}
	defer file.Close()
	head := make([]byte, compactedHeadSize)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	if end := bytes.IndexByte(head, '\n'); end >= 0 {
		head = head[:end]
	}
	fields := newCompactedFields()
	fields.feed(head)
	var at string
	if fields.topLevelType() != "session_meta" || json.Unmarshal(fields.fields["timestamp"], &at) != nil {
		return time.Time{}, false
	}
	parsed, err := parseTimestamp(at)
	return parsed, err == nil
}

// TurnClock follows the turns of a rollout's records, so a record of a
// rewritten rollout can take its turn's own time instead of the repeated
// session_meta time.
type TurnClock struct {
	turn      string
	opened    map[string]bool
	started   map[string]int64
	completed map[string]int64
}

// Observe reads the turn a record belongs to and the times a turn reports. It
// returns the turn a record ends, if it ends one.
func (c *TurnClock) Observe(line []byte) (ended string) {
	var record struct {
		Type    string `json:"type"`
		Payload struct {
			Type        string `json:"type"`
			TurnID      string `json:"turn_id"`
			StartedAt   int64  `json:"started_at"`
			CompletedAt int64  `json:"completed_at"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &record) != nil || record.Payload.TurnID == "" {
		return ""
	}
	turn := record.Payload.TurnID
	switch {
	case record.Type == "turn_context", record.Type == "token_usage_record", record.Payload.Type == "token_count":
		c.turn = turn
	case record.Payload.Type == "task_started":
		c.turn = turn
		if c.opened == nil {
			c.opened = map[string]bool{}
		}
		c.opened[turn] = true
		c.remember(&c.started, turn, record.Payload.StartedAt)
	case record.Payload.Type == "task_complete":
		c.remember(&c.started, turn, record.Payload.StartedAt)
		c.remember(&c.completed, turn, record.Payload.CompletedAt)
		return turn
	}
	return ""
}

func (c *TurnClock) remember(times *map[string]int64, turn string, at int64) {
	if at <= 0 {
		return
	}
	if *times == nil {
		*times = map[string]int64{}
	}
	(*times)[turn] = at
}

// Started reports whether the turn's start was among the records read.
func (c *TurnClock) Started(turn string) bool { return c.opened[turn] }

// Turn is the turn of the records read last.
func (c *TurnClock) Turn() string { return c.turn }

// TimeOf is when a record of turn written at outer time at happened: at,
// unless at is the flattened time of a rewritten rollout and the turn reports
// a later completion or, failing that, start.
func (c *TurnClock) TimeOf(turn string, at, flat time.Time) time.Time {
	if turn == "" || strings.HasPrefix(turn, "rollout-") || flat.IsZero() || !at.Equal(flat) {
		return at
	}
	for _, times := range []map[string]int64{c.completed, c.started} {
		if inner := time.Unix(times[turn], 0).UTC(); times[turn] > 0 && inner.After(flat) {
			return inner
		}
	}
	return at
}
