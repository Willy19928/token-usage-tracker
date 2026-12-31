package usage

import (
	"context"
	"encoding/json"
	"maps"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// Codex can rewrite a rollout, cut to its latest compaction window. Every
// record of such a file repeats the session_meta time, so its requests take
// their times from what the turns themselves tell.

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

// recordTime is when a record happened. A rewritten rollout repeats the
// session_meta time on every record, so a record of a turn that has started
// takes the turn's own start time instead.
func recordTime(cursor *store.FileCursor, turn string, at time.Time) time.Time {
	if cursor.Rewrite.MetaAt == "" || turn == "" {
		return at
	}
	flat, err := parseTimestamp(cursor.Rewrite.MetaAt)
	if err != nil || !at.Equal(flat) {
		return at
	}
	if started := time.Unix(cursor.Rewrite.TurnStarts[turn], 0).UTC(); started.After(flat) {
		return started
	}
	return at
}

// written is when a record of a turn with the outer time at was written, as far
// as it tells: a rewritten rollout does by the turn's start, and not at all when
// that was not read now.
func (f *fileScan) written(turn string, at time.Time) time.Time {
	if !f.cursor.Rewrite.Flat {
		return at
	}
	if flat, err := parseTimestamp(f.cursor.Rewrite.MetaAt); err != nil || !at.Equal(flat) {
		return at
	}
	if started := f.began[turn]; started > 0 {
		return time.Unix(started, 0).UTC()
	}
	return time.Time{}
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
func (f *fileScan) observeTurnTime(ctx context.Context, payload eventPayload, at string) error {
	rewrite, turn := &f.cursor.Rewrite, payload.TurnID
	if rewrite.MetaAt == "" || turn == "" {
		return nil
	}
	flat, err := parseTimestamp(rewrite.MetaAt)
	if err != nil {
		return nil
	}
	if payload.Type == "task_started" {
		// A turn can start before the first request tells the file is flat.
		if at == rewrite.MetaAt && payload.StartedAt > flat.Unix() {
			rewrite.TurnStarts = withTurnStart(rewrite.TurnStarts, turn, payload.StartedAt)
		}
		return nil
	}
	if !rewrite.Flat {
		return nil
	}
	started, ended := payload.StartedAt, payload.CompletedAt
	if started <= 0 {
		started = rewrite.TurnStarts[turn]
	}
	if ended <= 0 {
		ended = started
	}
	rewrite.TurnStarts = withTurnStart(rewrite.TurnStarts, turn, 0)
	moved, err := f.retimeTurn(ctx, turn, flat, started, ended)
	f.result.Corrections += moved
	return err
}

// retimeTurn moves a turn's events to when it ended, whether they were read
// before its start was known (flattened) or after (at its start).
func (f *fileScan) retimeTurn(ctx context.Context, turn string, flat time.Time, started, ended int64) (int64, error) {
	to := time.Unix(ended, 0).UTC()
	if !to.After(flat) {
		return 0, nil
	}
	from := []time.Time{flat}
	if started > 0 {
		from = append(from, time.Unix(started, 0).UTC())
	}
	return f.store.RetimeTurnEvents(ctx, f.cursor.SessionID, turn, to, from...)
}

// retimeTurns moves the events an earlier version left at a rewritten file's
// one time to the times its turns report, as observeTurnTime does while
// reading, and returns the starts of the turns that have not ended.
func (f *fileScan) retimeTurns(ctx context.Context, clock *TurnClock, flat time.Time) (map[string]int64, error) {
	open := map[string]int64{}
	for turn, started := range clock.started {
		if clock.completed[turn] == 0 && time.Unix(started, 0).After(flat) {
			open[turn] = started
			if _, err := f.retimeTurn(ctx, turn, flat, 0, started); err != nil {
				return nil, err
			}
		}
	}
	for turn, ended := range clock.completed {
		if _, err := f.retimeTurn(ctx, turn, flat, clock.started[turn], ended); err != nil {
			return nil, err
		}
	}
	return open, nil
}

// bookTrimmedWindow counts what a file's first token count, written at, does not
// tell of the usage before the compaction with the response ID that the file now
// starts with: counters leave out what compactions used. When that happened is
// not known.
func (f *fileScan) bookTrimmedWindow(ctx context.Context, untold model.TokenUsage, responseID, at string) error {
	if !untold.NonNegative() || untold.Total == 0 {
		return nil
	}
	event := f.fileEvent()
	event.Usage = untold
	if when, err := parseTimestamp(at); err == nil {
		event.Timestamp = recordTime(&f.cursor, f.cursor.TurnID, when)
	}
	event.ID, event.TurnID = trimmedEventID(event.SessionID, responseID), ""
	event.Segment, event.Confidence = f.cursor.Segment, model.ConfidenceGapFallback
	return f.insertEvent(ctx, event)
}

// trimmedEventID is the identity of what was cut off before a compaction.
func trimmedEventID(sessionID, responseID string) string {
	return "jsonl-trimmed:" + hashBytes([]byte(sessionID+"\x00"+responseID))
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
	if json.Unmarshal(line, &record) != nil || record.Payload.TurnID == "" || rewriteTurn(record.Payload.TurnID) {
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
	case record.Payload.Type == "task_complete", record.Payload.Type == "turn_aborted":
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

// Ended reports whether the turn told when it ended.
func (c *TurnClock) Ended(turn string) bool { return c.completed[turn] > 0 }

// Begun is when the turn told it started, zero when it did not.
func (c *TurnClock) Begun(turn string) time.Time {
	if c.started[turn] == 0 {
		return time.Time{}
	}
	return time.Unix(c.started[turn], 0).UTC()
}

// Turn is the turn of the records read last.
func (c *TurnClock) Turn() string { return c.turn }

// TimeOf is when a record of turn written at outer time at happened: at,
// unless at is the flattened time of a rewritten rollout and the turn reports
// a later completion or, failing that, start.
func (c *TurnClock) TimeOf(turn string, at, flat time.Time) time.Time {
	if turn == "" || flat.IsZero() || !at.Equal(flat) {
		return at
	}
	for _, times := range []map[string]int64{c.completed, c.started} {
		if inner := time.Unix(times[turn], 0).UTC(); times[turn] > 0 && inner.After(flat) {
			return inner
		}
	}
	return at
}
