package usage

import (
	"context"
	"encoding/json"
	"maps"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// What earlier versions read of a file they did not keep in full, or by other
// rules. Each part is read again once (store.Backfill).

// backfill brings what is known of the file's session and its turns' plans up
// to date.
func (f *fileScan) backfill(ctx context.Context) error {
	if f.cursor.SessionID == "" {
		return nil
	}
	for _, part := range []struct {
		store.Backfill
		run func(context.Context) (done bool, err error)
	}{
		{store.BackfillRelationships, f.backfillRelationship},
		{store.BackfillProviders, f.backfillProvider},
		{store.BackfillPlans, f.backfillPlans},
	} {
		done, err := f.store.Backfilled(ctx, part.Backfill, f.path)
		if err != nil {
			return err
		}
		if done {
			continue
		}
		if done, err = part.run(ctx); err != nil {
			return err
		}
		if done {
			if err := f.store.MarkBackfilled(ctx, f.path, part.Backfill); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *fileScan) backfillRelationship(ctx context.Context) (done bool, err error) {
	meta, found, err := f.ownSessionMeta(ctx)
	if err != nil || !found {
		return false, err
	}
	return true, f.store.PutRelationship(ctx, f.cursor.SessionID, model.SpawnParent(meta.Source), meta.ForkedFromID)
}

func (f *fileScan) backfillProvider(ctx context.Context) (done bool, err error) {
	meta, found, err := f.ownSessionMeta(ctx)
	if err != nil || !found {
		return false, err
	}
	return true, f.store.PutModelProvider(ctx, f.cursor.SessionID, meta.ModelProvider)
}

// ownSessionMeta reads the session metadata that owns the file, within the part
// already read. The first metadata owns the physical file, including copied
// fork prefixes; found is false when that is not the cursor's session's.
func (f *fileScan) ownSessionMeta(ctx context.Context) (meta sessionMetaPayload, found bool, err error) {
	records, err := OpenRecords(ctx, f.path, 0, f.cursor.Offset)
	if err != nil {
		return meta, false, err
	}
	defer records.Close()
	for records.Next() {
		if env, ok := records.envelope(); ok && env.Type == "session_meta" {
			found = json.Unmarshal(env.Payload, &meta) == nil && meta.thread() == f.cursor.SessionID
			return meta, found, nil
		}
	}
	return meta, false, records.Err
}

// backfillPlans records the turn plans of the part of a file read before
// plans were kept. A fork's own records start after the parent history it
// replays, whose plans are the parent's; earlier versions could give those to
// the fork.
func (f *fileScan) backfillPlans(ctx context.Context) (done bool, err error) {
	session, start := f.cursor.SessionID, int64(0)
	var copied map[string]bool
	if f.cursor.ForkedFromID != "" {
		in, err := f.inspect(ctx)
		if err != nil {
			return false, err
		}
		if start = in.ReplayOffset; start <= 0 {
			// The fork's boundary is not known yet.
			return false, nil
		}
		copied = maps.Clone(in.copied)
	}
	if f.cursor.Offset <= start {
		return true, nil
	}
	plans, turns, err := f.readPlans(ctx, start)
	if err != nil {
		return false, err
	}
	var items []store.TurnPlan
	for _, turn := range turns {
		if plan, named := plans[turn]; named {
			items = append(items, store.TurnPlan{SessionID: session, TurnID: turn, Plan: plan})
		}
		delete(copied, turn)
	}
	// The file's turns are read again in full, so what they say replaces
	// a "no plan" recorded for them by earlier rules.
	if err := f.store.ReplaceTurnPlans(ctx, session, turns, items); err != nil {
		return false, err
	}
	return true, f.store.DeleteTurnPlans(ctx, session, copied)
}

// readPlans returns the turns whose requests the file counted from start on,
// and the plans those named.
func (f *fileScan) readPlans(ctx context.Context, start int64) (plans map[string]string, turns []string, err error) {
	records, err := OpenRecords(ctx, f.path, start, f.cursor.Offset)
	if err != nil {
		return nil, nil, err
	}
	defer records.Close()
	plans = map[string]string{}
	counted := map[string]bool{}
	var state store.FileCursor // follows the live scan's turn
	for records.Next() {
		env, ok := records.envelope()
		if !ok {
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
			if json.Unmarshal(env.Payload, &r) == nil && r.ThreadID == f.cursor.SessionID {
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
			if _, counts, err := countedInfo(p.Info); err != nil || !counts {
				continue
			}
			enterTurn(&state, p.TurnID)
			turn := state.TurnID
			if turn == "" {
				continue
			}
			if !counted[turn] {
				counted[turn] = true
				turns = append(turns, turn)
			}
			if plan, ok := planOf(p.RateLimits); ok && plans[turn] == "" {
				plans[turn] = plan
			}
		}
	}
	return plans, turns, records.Err
}
