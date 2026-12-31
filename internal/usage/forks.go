package usage

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/model"
)

// implicitForkReplayOffset marks, in a cursor, a fork that names no boundary:
// its first token snapshot supplied an implicit inherited baseline. Explicit
// boundaries are kept as their positive byte offset.
const implicitForkReplayOffset = -1

// rolloutInspection is how a rollout opens: whose it is and, for a fork, where
// its own records begin.
type rolloutInspection struct {
	Owner   sessionMetaPayload
	OwnerID string
	// MetaAt is the outer timestamp of the owner's session_meta.
	MetaAt       string
	ForkedFromID string
	ReplayOffset int64
	Baseline     model.TokenUsage
	Implicit     bool
	// HeaderPending means not even the first line, the owner's session_meta,
	// is complete yet, so whether the file is a fork is still unknown.
	HeaderPending bool

	implicitCandidate bool
	implicitOffset    int64
	implicitBaseline  model.TokenUsage
	legacyOffset      int64
	legacyBaseline    model.TokenUsage
	modernPrefix      bool
	// contextTurn is the turn of the turn_context read last, at contextOffset.
	contextTurn   string
	contextOffset int64
	// settings are the owner's own thread settings, which a fork can write
	// before the copied parent history it replays.
	settings []ownedSettings
	// replayed is set once a turn that began before the fork opened was read,
	// and copied holds every turn named before the fork's own records.
	replayed bool
	copied   map[string]bool
	// lastAt is the latest time of a line, and rewritten is set for a file
	// whose records may all have the time it was written anew.
	lastAt    time.Time
	rewritten bool
}

type ownedSettings struct {
	offset      int64
	tier, model string
}

// settingsBefore is the owner's service tier and model last applied before
// offset, where reading a fork's own records begins.
func (in *rolloutInspection) settingsBefore(offset int64) (tier, settingsModel string) {
	for _, applied := range in.settings {
		if applied.offset < offset {
			tier, settingsModel = applied.tier, firstNonEmpty(applied.model, settingsModel)
		}
	}
	return tier, settingsModel
}

func (in *rolloutInspection) persistedReplayOffset() int64 {
	if in.Implicit {
		return implicitForkReplayOffset
	}
	return in.ReplayOffset
}

// inspectRollout reads only metadata and token_count records. A fork file owns
// the first session_meta. Older writers put a copied parent session_meta after
// the replayed token prefix. Newer multi-agent writers put it before a complete
// parent transcript snapshot; the child's first task_started record then
// terminates that replay: one with a UUIDv7 no older than the child's, or, as
// some turns have other IDs, one that started once the fork was open. Its first
// turn_context or request does in a file whose first turn lost its start. Some
// writers omit both explicit boundaries; for those files, the first total-last
// snapshot establishes an implicit inherited baseline and the first
// last_token_usage remains child usage, once anything follows the history a fork
// opens with.
func inspectRollout(ctx context.Context, path string) (*rolloutInspection, error) {
	in := &rolloutInspection{}
	records, err := OpenRecords(ctx, path, 0, -1)
	if err != nil {
		return in, err
	}
	defer records.Close()
	records.Timed = true
	for records.Next() {
		env, ok := records.envelope()
		if !ok {
			continue
		}
		if in.read(env, records.Start, records.Offset) {
			return in, nil
		}
	}
	in.lastAt = records.Latest
	in.HeaderPending = records.Offset == 0
	if records.Err == nil && !records.Partial {
		in.finalize()
	}
	return in, records.Err
}

// read takes in the record between two offsets and reports whether it settles
// where the owner's own records begin.
func (in *rolloutInspection) read(env envelope, start, end int64) (settled bool) {
	switch env.Type {
	case "turn_context":
		var payload turnContextPayload
		if json.Unmarshal(env.Payload, &payload) != nil {
			return false
		}
		if in.ForkedFromID != "" && uuidV7AtOrAfter(payload.TurnID, in.OwnerID) {
			// A rewrite can cut off how the fork's first turn started.
			in.ownFrom(start, payload.TurnID)
			return true
		}
		in.contextTurn, in.contextOffset = payload.TurnID, start
		in.copiedTurn(payload.TurnID)
	case "token_usage_record", "compacted":
		request := env.request()
		if request == nil || in.ForkedFromID == "" ||
			request.ThreadID != in.OwnerID || request.TurnID == "" || request.ResponseID == "" {
			return false
		}
		if usage := request.Usage.usage(); !usage.Consistent() || usage.IsZero() {
			return false
		}
		// Explicit request ownership proves a child continuation even
		// when there is no legacy token_count/task_started boundary.
		if in.contextTurn == request.TurnID {
			start = in.contextOffset
		}
		in.ownFrom(start, request.TurnID)
		return true
	case "session_meta":
		var payload sessionMetaPayload
		if json.Unmarshal(env.Payload, &payload) != nil {
			return false
		}
		if in.OwnerID == "" {
			in.Owner, in.MetaAt = payload, env.Timestamp
			in.OwnerID, in.ForkedFromID = payload.thread(), payload.ForkedFromID
			if payload.historyElsewhere() {
				// All that follows is its own.
				in.ReplayOffset = end
				return true
			}
			return in.ForkedFromID == ""
		}
		if thread := payload.thread(); thread != "" && thread != in.OwnerID &&
			(in.ForkedFromID == "" || thread == in.ForkedFromID) {
			if in.Baseline.IsZero() {
				// Modern subagent rollouts copy the parent metadata first,
				// then replay the complete parent transcript. Wait for the
				// child task_started boundary instead of counting that replay.
				in.modernPrefix = true
			} else if in.legacyOffset == 0 {
				// Legacy rollouts put the parent metadata after their copied
				// token prefix. Preserve both the offset and baseline here.
				in.legacyOffset, in.legacyBaseline = end, in.Baseline
			}
		}
	case "event_msg":
		var payload eventPayload
		if in.OwnerID == "" || in.ForkedFromID == "" || json.Unmarshal(env.Payload, &payload) != nil {
			return false
		}
		switch payload.Type {
		case "thread_settings_applied":
			// Only settings that name the owner: copied parent records name
			// the parent.
			if settings := payload.ThreadSettings; settings != nil && payload.ThreadID != "" && payload.ThreadID == in.OwnerID {
				in.settings = append(in.settings, ownedSettings{start, tierName(settings.ServiceTier), settings.Model})
			}
		case "task_started":
			return in.turnStarted(payload, start)
		case "token_count":
			in.tokenCount(payload.Info, start)
			return in.countsOn(env.Timestamp)
		}
	}
	return false
}

// forkedUntold is when a thread was forked whose file tells nothing of what its
// parent had counted by then: neither a counter copied with the history before
// the fork's own records nor, instead of that, what it goes on from. It is zero
// for any other file.
func (in *rolloutInspection) forkedUntold() time.Time {
	if in.ForkedFromID == "" || in.Owner.historyElsewhere() || in.ReplayOffset == 0 || in.Implicit || !in.Baseline.IsZero() {
		return time.Time{}
	}
	at, err := parseTimestamp(in.Owner.Timestamp)
	if err != nil {
		if at = uuidV7Time(in.OwnerID); at.IsZero() {
			at, _ = parseTimestamp(in.MetaAt)
		}
	}
	return at
}

// ownFrom sets where the owner's own records begin, with those of turn.
func (in *rolloutInspection) ownFrom(offset int64, turn string) {
	in.ReplayOffset = offset
	delete(in.copied, turn)
}

// turnStarted reports whether a turn is the first of the fork's own.
func (in *rolloutInspection) turnStarted(payload eventPayload, start int64) bool {
	if rewriteTurn(payload.TurnID) {
		in.rewritten = true
		return false
	}
	opened, _ := parseTimestamp(in.MetaAt)
	// A turn that does not tell its start is the parent's.
	started := payload.StartedAt > 0 && payload.StartedAt >= opened.Unix()
	if uuidV7AtOrAfter(payload.TurnID, in.OwnerID) ||
		(started && (in.replayed || in.modernPrefix) && in.legacyOffset == 0) {
		in.ownFrom(start, payload.TurnID)
		return true
	}
	in.replayed = in.replayed || (payload.StartedAt > 0 && !started)
	in.copiedTurn(payload.TurnID)
	return false
}

func (in *rolloutInspection) tokenCount(raw json.RawMessage, start int64) {
	info, counted, err := countedInfo(raw)
	if err != nil || !counted {
		return
	}
	current := info.Total.withMissingSubsets(in.Baseline)
	if !in.implicitCandidate {
		if baseline, ok := requestOf(current, info.Last.usage()); ok {
			in.implicitCandidate, in.implicitOffset, in.implicitBaseline = true, start, baseline
		}
	}
	in.Baseline = current
}

// countsOn settles the boundary of a fork without an explicit one by a token
// count written long after the fork opened, which is no copy. A turn of a later
// Codex that goes on in the file would else look like the first of its own.
func (in *rolloutInspection) countsOn(at string) (settled bool) {
	opened, err := parseTimestamp(in.MetaAt)
	written, writtenErr := parseTimestamp(at)
	if in.modernPrefix || err != nil || writtenErr != nil || written.Sub(opened) <= time.Minute {
		return false
	}
	in.lastAt = written
	in.finalize()
	return in.ReplayOffset > 0
}

// finalize settles the boundary of a file read to its end.
func (in *rolloutInspection) finalize() {
	switch {
	case in.ReplayOffset == 0 && in.legacyOffset > 0:
		in.ReplayOffset, in.Baseline = in.legacyOffset, in.legacyBaseline
	case in.modernPrefix:
		// A modern fork may be observed while its replay prefix is still being
		// written. Keep it pending rather than exposing copied parent usage.
		in.ReplayOffset, in.Baseline = 0, model.TokenUsage{}
	case in.ReplayOffset == 0 && in.ForkedFromID != "" && in.implicitCandidate && in.wentOn():
		in.ReplayOffset, in.Baseline = in.implicitOffset, in.implicitBaseline
		in.Implicit, in.copied = true, nil
	}
}

// wentOn reports whether a fork holds more than the history it opened with,
// which Codex writes at once: a boundary can still follow that.
func (in *rolloutInspection) wentOn() bool {
	opened, err := parseTimestamp(in.MetaAt)
	return err != nil || in.rewritten || in.lastAt.Sub(opened) > time.Second
}

// copiedTurn notes a turn named before the fork's own records.
func (in *rolloutInspection) copiedTurn(turn string) {
	if turn == "" || in.legacyOffset > 0 {
		return
	}
	if in.copied == nil {
		in.copied = map[string]bool{}
	}
	in.copied[turn] = true
}

// uuidV7AtOrAfter reports whether candidate and owner are UUIDv7s, which sort
// by their time, and candidate is no older.
func uuidV7AtOrAfter(candidate, owner string) bool {
	return isUUIDv7(candidate) && isUUIDv7(owner) && strings.ToLower(candidate) >= strings.ToLower(owner)
}

// uuidV7Time is when a UUIDv7 was made, zero for any other ID.
func uuidV7Time(id string) time.Time {
	if !isUUIDv7(id) {
		return time.Time{}
	}
	millis, err := strconv.ParseInt(id[:8]+id[9:13], 16, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(millis).UTC()
}

func isUUIDv7(id string) bool {
	if len(id) != 36 || id[14] != '7' {
		return false
	}
	for i := range len(id) {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if id[i] != '-' {
				return false
			}
		} else if !isHex(id[i]) {
			return false
		}
	}
	return true
}

func isHex(value byte) bool {
	return value >= '0' && value <= '9' || value >= 'a' && value <= 'f' || value >= 'A' && value <= 'F'
}

// ForkStart is where a fork's own records begin, or 0 while the rollout does
// not show that yet.
func ForkStart(ctx context.Context, path string) (int64, error) {
	in, err := inspectRollout(ctx, path)
	return in.ReplayOffset, err
}
