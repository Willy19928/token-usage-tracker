package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

// ErrCorrectionConflict marks a classification correction the recorded events
// cannot take; it is a fact of the data, not a storage failure.
var ErrCorrectionConflict = errors.New("classification correction conflict")

type correctedEvent struct {
	id            string
	before, after model.TokenUsage
}

// CorrectEventUsage applies a later same-total classification snapshot across
// the preceding events of the same turn, or of the same cumulative segment
// where there is none. Corrections are spread newest-first while every stored
// row remains internally consistent, so a correction larger than the last delta
// is not silently lost.
func (s *Store) CorrectEventUsage(ctx context.Context, eventID, sessionID string, segment int64, difference model.TokenUsage, turnID string) (corrected bool, err error) {
	if difference.IsZero() {
		return false, nil
	}
	if difference.Total != 0 || difference.Input+difference.Output != 0 {
		return false, fmt.Errorf("%w: changed additive totals: %s", ErrCorrectionConflict, difference)
	}
	err = s.write(ctx, func(tx sqlitedb.Querier) error {
		corrected, err = correctEvents(ctx, tx, eventID, sessionID, segment, difference, turnID)
		return err
	})
	return corrected && err == nil, err
}

func correctEvents(ctx context.Context, tx sqlitedb.Querier, eventID, sessionID string, segment int64, difference model.TokenUsage, turnID string) (bool, error) {
	if eventID != "" {
		var anchorSession, anchorTurn string
		var anchorSegment int64
		found, err := sqlitedb.Row(ctx, tx, []any{&anchorSession, &anchorSegment, &anchorTurn}, `SELECT session_id,segment,turn_id FROM usage_events
			WHERE id=? AND provenance='session_jsonl'`, eventID)
		if err != nil || !found {
			return false, err
		}
		if sessionID == "" {
			sessionID = anchorSession
		}
		if sessionID != anchorSession || (turnID == "" && segment != anchorSegment) || (turnID != "" && turnID != anchorTurn) {
			return false, fmt.Errorf("%w: anchor does not match session segment", ErrCorrectionConflict)
		}
	}
	if sessionID == "" {
		return false, nil
	}

	scope, scopeArgs := "e.session_id=? AND e.segment=?", []any{sessionID, segment}
	if turnID != "" {
		scope, scopeArgs = "e.session_id=? AND e.turn_id=?", []any{sessionID, turnID}
	}
	events, err := sqlitedb.Collect(ctx, tx, func(rows *sql.Rows, event *correctedEvent) error {
		err := rows.Scan(row(&event.id, tokenDest(&event.before))...)
		event.after = event.before
		return err
	}, `SELECT e.id,`+tokenSQL+` FROM usage_events e
		WHERE `+scope+` AND e.provenance='session_jsonl' AND e.id NOT LIKE 'jsonl-response:%'
		ORDER BY e.usage_at DESC,e.observed_at DESC,e.rowid DESC`, scopeArgs...)
	if err != nil || len(events) == 0 {
		return false, err
	}

	// Decreases first: they make the room the increases need.
	remaining := difference
	for _, part := range usageParts {
		correctPart(events, part, &remaining, false)
	}
	correctCategories(events, &remaining)
	for _, part := range usageParts {
		correctPart(events, part, &remaining, true)
	}
	if !remaining.IsZero() {
		return false, fmt.Errorf("%w: exceeds preceding session capacity: remaining=(%s)", ErrCorrectionConflict, remaining)
	}
	// Check every row before the first write, so a conflict changes nothing.
	for _, event := range events {
		if !event.after.Consistent() {
			return false, fmt.Errorf("%w: would make event %s inconsistent: %s", ErrCorrectionConflict, event.id, event.after)
		}
	}
	for _, event := range events {
		if event.after.Equal(event.before) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE usage_events SET `+strings.Join(tokenColumns, "=?,")+`=? WHERE id=?`,
			row(tokenValues(event.after), event.id)...); err != nil {
			return false, err
		}
	}
	return true, nil
}

// usageParts are the counts that are part of another one, each with the room
// left for it there.
var usageParts = []func(*model.TokenUsage) (part *int64, room int64){
	func(u *model.TokenUsage) (*int64, int64) { return &u.CachedInput, uncached(u) },
	func(u *model.TokenUsage) (*int64, int64) { return &u.CacheWriteInput, uncached(u) },
	func(u *model.TokenUsage) (*int64, int64) { return &u.ReasoningOutput, u.Output - u.ReasoningOutput },
}

func uncached(u *model.TokenUsage) int64 { return u.Input - u.CachedInput - u.CacheWriteInput }

// correctPart spreads the change one part still needs over the events, if it
// is an increase or a decrease as asked for.
func correctPart(events []correctedEvent, part func(*model.TokenUsage) (*int64, int64), remaining *model.TokenUsage, increase bool) {
	left, _ := part(remaining)
	if (*left > 0) != increase {
		return
	}
	for i := range events {
		value, room := part(&events[i].after)
		take := limit(*left, *value, room)
		*value += take
		*left -= take
	}
}

// correctCategories moves counts between input and output.
func correctCategories(events []correctedEvent, remaining *model.TokenUsage) {
	for i := range events {
		usage := &events[i].after
		take := limit(remaining.Input, uncached(usage), usage.Output-usage.ReasoningOutput)
		usage.Input += take
		usage.Output -= take
		remaining.Input -= take
		remaining.Output += take
	}
}

// limit holds a change to what can be taken away and what can be added.
func limit(change, removable, room int64) int64 {
	return max(min(change, max(room, 0)), -max(removable, 0))
}
