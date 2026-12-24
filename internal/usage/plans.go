package usage

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"tokenusage/internal/store"
)

// planOf returns the ChatGPT plan named by a token_count's rate limits: the
// plan, "" when the rate limits name none and hold no windows or credits (an
// API request), and ok false when the record carries no rate limits or names
// no plan beside a plan's windows, as a subscription's review agent does.
func planOf(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false
	}
	var limits struct {
		PlanType  *string         `json:"plan_type"`
		Primary   json.RawMessage `json:"primary"`
		Secondary json.RawMessage `json:"secondary"`
		Credits   json.RawMessage `json:"credits"`
	}
	if json.Unmarshal(raw, &limits) != nil {
		return "", false
	}
	if limits.PlanType != nil {
		return *limits.PlanType, true
	}
	for _, part := range []json.RawMessage{limits.Primary, limits.Secondary, limits.Credits} {
		if part = bytes.TrimSpace(part); len(part) > 0 && !bytes.Equal(part, []byte("null")) {
			return "", false
		}
	}
	return "", true
}

func (s *Scanner) recordPlan(ctx context.Context, session, turn string, raw json.RawMessage) error {
	plan, ok := planOf(raw)
	if !ok || session == "" || turn == "" {
		return nil
	}
	key := session + "\x00" + turn + "\x00" + plan
	if s.lastPlan == key {
		return nil
	}
	if err := s.Store.PutTurnPlans(ctx, []store.TurnPlan{{SessionID: session, TurnID: turn, Plan: plan}}); err != nil {
		return err
	}
	s.lastPlan = key
	return nil
}

// backfillPlans records the turn plans of the part of a file read before
// plans were kept. A fork's own records start after the parent history it
// replays, whose plans are the parent's; earlier versions could give those to
// the fork.
func (s *Scanner) backfillPlans(ctx context.Context, path string, cursor store.FileCursor) error {
	checked, err := s.Store.PlanFileChecked(ctx, path)
	if err != nil || checked || cursor.SessionID == "" {
		return err
	}
	start, copied := int64(0), map[string]bool(nil)
	if cursor.ForkedFromID != "" {
		inspection, err := s.inspectRollout(ctx, path)
		if err != nil {
			return err
		}
		if start = inspection.ReplayOffset; start <= 0 {
			// The fork's boundary is not known yet.
			return nil
		}
		copied = inspection.copied
	}
	if cursor.Offset > start {
		f, err := openRolloutAt(path, start)
		if err != nil {
			return err
		}
		defer f.Close()
		reader := bufio.NewReaderSize(io.LimitReader(f, cursor.Offset-start), 64<<10)
		plans := map[string]string{}
		var order, seen []string
		counted := map[string]bool{}
		var state store.FileCursor // follows the live scan's turn
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			record, n, complete, large, err := readSelectiveRecord(reader, s.MaxRelevantRecord)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if n == 0 {
				break
			}
			if !complete || large {
				continue
			}
			var env envelope
			if json.Unmarshal(record, &env) != nil {
				continue
			}
			switch env.Type {
			case "turn_context":
				var p turnContextPayload
				if json.Unmarshal(env.Payload, &p) == nil {
					enterTurn(&state, p.TurnID)
				}
			case "token_usage_record":
				// As in the live scan, a request record moves the file to the
				// turn it names.
				var r responseUsageRecord
				if json.Unmarshal(env.Payload, &r) == nil && r.ThreadID == cursor.SessionID {
					enterTurn(&state, r.TurnID)
				}
			case "event_msg":
				var p eventPayload
				if json.Unmarshal(env.Payload, &p) != nil {
					continue
				}
				if p.Type == "task_started" {
					enterTurn(&state, p.TurnID)
				}
				if p.Type != "token_count" {
					continue
				}
				// A token count the live scan does not count names no plan.
				if _, counted, err := countedInfo(p.Info); err != nil || !counted {
					continue
				}
				enterTurn(&state, p.TurnID)
				turn := state.TurnID
				if turn == "" {
					continue
				}
				if !counted[turn] {
					counted[turn] = true
					seen = append(seen, turn)
				}
				plan, ok := planOf(p.RateLimits)
				if !ok {
					continue
				}
				old, named := plans[turn]
				if !named {
					order = append(order, turn)
				}
				if !named || old == "" {
					plans[turn] = plan
				}
			}
		}
		items := make([]store.TurnPlan, 0, len(order))
		for _, turn := range order {
			items = append(items, store.TurnPlan{SessionID: cursor.SessionID, TurnID: turn, Plan: plans[turn]})
		}
		// The file's turns are read again in full, so what they say replaces
		// a "no plan" recorded for them by earlier rules.
		if err := s.Store.ReplaceTurnPlans(ctx, cursor.SessionID, seen, items); err != nil {
			return err
		}
		for _, turn := range seen {
			delete(copied, turn)
		}
		if err := s.Store.DeleteTurnPlans(ctx, cursor.SessionID, copied); err != nil {
			return err
		}
	}
	return s.Store.MarkPlanFileChecked(ctx, path)
}
