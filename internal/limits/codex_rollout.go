package limits

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"tokenusage/internal/usage"
)

type codexRecord struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		codexRequest
		Type       string `json:"type"`
		RateLimits *struct {
			LimitID   string       `json:"limit_id"`
			PlanType  string       `json:"plan_type"`
			Primary   *codexWindow `json:"primary"`
			Secondary *codexWindow `json:"secondary"`
		} `json:"rate_limits"`
		Info struct {
			Total tokenTotals `json:"total_token_usage"`
		} `json:"info"`
		Compaction *codexRequest `json:"latest_token_usage_record"`
	} `json:"payload"`

	at time.Time
}

// codexRequest is a request's own record, or the copy a compaction carries.
type codexRequest struct {
	ThreadID string `json:"thread_id"`
	TurnID   string `json:"turn_id"`
	// Thread is the thread's counter after the request.
	Thread tokenTotals `json:"thread_token_usage"`
}

// tokenTotals tells one state of a thread's counter from another.
type tokenTotals struct {
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
}

// tokenCounter is how far a rollout's token counts have come: the last total
// it told, and whether a request told of since is still to be counted in one.
type tokenCounter struct {
	tokenTotals
	told bool
	// copied is another thread's total, whose token count may follow the copy
	// of its request, until a request of this thread.
	copied tokenTotals
}

type codexWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int     `json:"window_minutes"`
	ResetsAt      int64   `json:"resets_at"`
}

// UnmarshalJSON reads a window. One that does not tell its use, which is then
// unknown and not 0%, tells nothing: it is read as one without a reset.
func (w *codexWindow) UnmarshalJSON(data []byte) error {
	type plain codexWindow
	var told struct {
		plain
		UsedPercent *float64 `json:"used_percent"`
	}
	if err := json.Unmarshal(data, &told); err != nil || told.UsedPercent == nil {
		return err
	}
	*w = codexWindow(told.plain)
	w.UsedPercent = *told.UsedPercent
	return nil
}

// parseCodexRecord reads a rollout line; at is zero when it has no time.
func parseCodexRecord(line []byte) codexRecord {
	var record codexRecord
	if json.Unmarshal(line, &record) != nil {
		return codexRecord{}
	}
	record.at, _ = time.Parse(time.RFC3339Nano, record.Timestamp)
	return record
}

// request is the request the record tells of, if it does.
func (r *codexRecord) request() *codexRequest {
	switch r.Type {
	case "token_usage_record":
		return &r.Payload.codexRequest
	case "compacted":
		return r.Payload.Compaction
	}
	return nil
}

// total is the thread's counter in a token count.
func (r *codexRecord) total() tokenTotals {
	if r.Payload.Type != "token_count" {
		return tokenTotals{}
	}
	return r.Payload.Info.Total
}

// codexSnapshot is the rate-limit snapshot written with one token count.
type codexSnapshot struct {
	plan        string
	limitID     string
	anchorKey   string
	anchorReset time.Time
	anchorUsed  float64
	// anchorMinutes is the length of the longest window.
	anchorMinutes int
	// windows are the limits the snapshot reports.
	windows []*codexWindow
}

// snapshot is the rate-limit snapshot of a token count that has one.
func (r *codexRecord) snapshot() (codexSnapshot, bool) {
	limits := r.Payload.RateLimits
	if r.Payload.Type != "token_count" || limits == nil || r.at.IsZero() {
		return codexSnapshot{}, false
	}
	// Every account has its own long window, so a snapshot's account is
	// identified by the reset of its longest window, plus the plan.
	var anchor *codexWindow
	var windows []*codexWindow
	for _, window := range []*codexWindow{limits.Primary, limits.Secondary} {
		if window == nil || window.ResetsAt == 0 {
			continue
		}
		if anchor == nil || window.WindowMinutes > anchor.WindowMinutes {
			anchor = window
		}
		if window.WindowMinutes != 0 {
			windows = append(windows, window)
		}
	}
	if anchor == nil {
		return codexSnapshot{}, false
	}
	s := codexSnapshot{plan: limits.PlanType, limitID: cmp.Or(limits.LimitID, "codex"), windows: windows,
		anchorReset: time.Unix(anchor.ResetsAt, 0), anchorUsed: anchor.UsedPercent, anchorMinutes: anchor.WindowMinutes}
	s.anchorKey = s.key(anchor)
	return s, true
}

// slidingSlack is how far an untouched window's reset may fall short of a
// full window after the snapshot's time: the snapshot can be written, or
// retimed to its turn's end, a while after Codex read the limit.
const slidingSlack = time.Hour

// counting reports whether the longest window resets clearly sooner than one
// window from the snapshot's time: it started earlier and is counting down,
// rather than sliding with every reading.
func (s codexSnapshot) counting(at time.Time) bool {
	return s.anchorMinutes > 0 && s.anchorReset.Before(at.Add(time.Duration(s.anchorMinutes)*time.Minute-slidingSlack))
}

// usesReset reports whether the snapshot has a used window of this length
// that resets at reset.
func (s *codexSnapshot) usesReset(minutes int, reset time.Time) bool {
	for _, window := range s.windows {
		if window.WindowMinutes == minutes && window.UsedPercent > 0 && sameReset(window.ResetsAt, reset.Unix()) {
			return true
		}
	}
	return false
}

// observation is what the snapshot, taken at at, tells of one of its windows.
func (s *codexSnapshot) observation(window *codexWindow, account string, at time.Time) Observation {
	return Observation{Provider: Codex, Account: account, Plan: s.plan, Key: s.key(window), Label: s.limitID,
		WindowMinutes: window.WindowMinutes, UsedPercent: window.UsedPercent, ResetsAt: time.Unix(window.ResetsAt, 0), ObservedAt: at}
}

// key names one of the snapshot's windows.
func (s *codexSnapshot) key(window *codexWindow) string {
	return s.limitID + ":" + strconv.Itoa(window.WindowMinutes)
}

// usagePoint is a time a rollout shows Codex in use: a token count with its
// rate-limit snapshot, or a request or a token count without one, which names
// no account.
type usagePoint struct {
	at time.Time
	// written is the record's outer time, which is not at in a rollout Codex
	// rewrote; begun is then when its turn started, if it told.
	written, begun time.Time
	turn           string
	snapshot       *codexSnapshot
	// undated is set for a snapshot of a rewritten rollout known only to come
	// some time after at: its turn never told its end, and at is that of the
	// turn's first snapshot. It names an account and is no reading.
	undated bool
	// start is where the record starts.
	start int64
	// account used Codex then, once known.
	account string
}

// rolloutRead is what a rollout holds from some offset on.
type rolloutRead struct {
	points []usagePoint
	// foreign are the copies of another thread's records it holds.
	foreign []usagePoint
	// committed is the offset up to which complete lines were read.
	committed int64
	// flat is set when a record has the rollout's opening time: Codex rewrote
	// it with that one time on every record.
	flat bool
	// partial is set when only the part of such a rollout before offset tells
	// when a record happened, or holds records a turn that ended in this part
	// times: the rollout must be read from its start.
	partial bool
	// ended are the turns that ended in this part and began before it.
	ended map[string]bool
	// unstarted is set for a fork that holds none of its own records yet.
	unstarted bool
	// counters are the states of the counter, each from an offset on.
	counters []counterFrom
}

type counterFrom struct {
	offset  int64
	counter tokenCounter
}

// counterAt is the state of the counter at an offset of the part read.
func (r *rolloutRead) counterAt(offset int64) tokenCounter {
	for _, c := range slices.Backward(r.counters) {
		if c.offset <= offset {
			return c.counter
		}
	}
	return tokenCounter{}
}

// readRollout reads the rate-limit snapshots and requests of a rollout from
// where a cursor is; a fork's begin after the history it replays, which is
// its parent's.
func readRollout(ctx context.Context, path string, from fileCursor) (rolloutRead, error) {
	opening, err := usage.ReadRolloutOpening(ctx, path)
	if err != nil {
		return rolloutRead{}, err
	}
	if !opening.Fork || from.offset > 0 {
		return readRecords(ctx, path, opening, from, 0)
	}
	start, err := usage.ForkStart(ctx, path)
	if err != nil || start <= 0 {
		return rolloutRead{unstarted: err == nil}, err
	}
	return readRecords(ctx, path, opening, from, start)
}

// readRecords reads a rollout from where a cursor is, given how it opens and
// where its own records begin.
func readRecords(ctx context.Context, path string, opening usage.RolloutOpening, from fileCursor, start int64) (rolloutRead, error) {
	records, err := usage.OpenRecords(ctx, path, from.offset, -1)
	if err != nil {
		return rolloutRead{}, err
	}
	defer records.Close()
	counter := from.counter
	out := rolloutRead{counters: []counterFrom{{from.offset, counter}}, ended: map[string]bool{}}
	var clock usage.TurnClock
	for records.Next() {
		ended := clock.Observe(records.Line)
		if from.flat && ended != "" && !clock.Started(ended) {
			out.partial, out.ended[ended] = true, true
		}
		record := parseCodexRecord(records.Line)
		point := usagePoint{start: records.Start, turn: clock.Turn(), at: record.at, written: record.at}
		snapshot, limited := record.snapshot()
		total, request := record.total(), record.request()
		// A token count without limits is one more time only when its request
		// has no record of its own, which comes first, and its total is not
		// repeated.
		news := request != nil || (total != tokenTotals{} && total != counter.tokenTotals && !counter.told)
		own := records.Start >= start && (total == tokenTotals{} || total != counter.copied)
		if request != nil {
			point.turn = cmp.Or(request.TurnID, point.turn)
			if foreign := opening.Owner != "" && request.ThreadID != "" && request.ThreadID != opening.Owner; !foreign {
				counter.told, counter.copied = true, tokenTotals{}
			} else if own = false; request.Thread != (tokenTotals{}) {
				// The token count that repeats it may be left out.
				counter.tokenTotals, counter.copied = request.Thread, request.Thread
			} else {
				counter.told = true
			}
		}
		if limited {
			point.snapshot = &snapshot
		}
		switch {
		case record.at.IsZero() || !(limited || news):
		case own:
			out.points = append(out.points, point)
		default:
			out.foreign = append(out.foreign, point)
		}
		if total != (tokenTotals{}) {
			counter.tokenTotals, counter.told = total, false
		}
		if counter != out.counters[len(out.counters)-1].counter {
			out.counters = append(out.counters, counterFrom{records.Offset, counter})
		}
	}
	if records.Err != nil {
		return rolloutRead{}, records.Err
	}
	out.committed = records.Offset
	// A rollout Codex rewrote repeats its session_meta time on every record;
	// each record takes the time its turn reports instead, which is unknown
	// here for a turn that began before the part read.
	settle := func(p *usagePoint) bool {
		if !p.at.Equal(opening.At) {
			return false
		}
		p.at, p.begun = clock.TimeOf(p.turn, p.at, opening.At), clock.Begun(p.turn)
		return true
	}
	for i := range out.foreign {
		settle(&out.foreign[i])
	}
	seen := map[string]bool{}
	for i := range out.points {
		p := &out.points[i]
		if !settle(p) {
			continue
		}
		out.flat = true
		if from.offset > start && p.at.Equal(opening.At) {
			out.partial = true
		}
		if p.snapshot != nil && !clock.Ended(p.turn) {
			p.undated, seen[p.turn] = seen[p.turn], true
		}
	}
	return out, nil
}
