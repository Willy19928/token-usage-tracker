package store

import (
	"context"
	"strings"

	"tokenusage/internal/sqlitedb"
)

// Billing splits Codex usage into subscription and API requests. Each
// response's rate limits name the ChatGPT plan it was served under; a
// response whose rate limits name no plan was billed through an API (a relay
// or an API key). Turns record what their responses named in turn_plans: the
// plan, or "-" for none. Requests of turns without rate limits fall back to
// the session's provider and the model name: Codex records the provider a
// session was started with ("openai", or the id of a configured provider such
// as a relay), and relays name models with routing parts.
//
// billedByAPI is 1 for an event e billed through an API, 0 for the others.
const billedByAPI = `COALESCE(
	(SELECT p.plan='` + planUnset + `' FROM turn_plans p WHERE p.session_id=e.session_id AND p.turn_id=e.turn_id),
	(e.session_id IN (SELECT session_id FROM sessions WHERE lower(model_provider) NOT IN ('','openai')) OR tu_relay_model(e.model)=1))`

const planUnset = "-"

// TurnPlan is the plan a turn's responses named: a plan name, or "" when the
// rate limits named none.
type TurnPlan struct {
	SessionID, TurnID, Plan string
}

// PutTurnPlans records turn plans. A named plan wins over none, so a turn
// that ever named its plan counts as a subscription turn.
func (s *Store) PutTurnPlans(ctx context.Context, items []TurnPlan) error {
	return s.ReplaceTurnPlans(ctx, "", nil, items)
}

// ReplaceTurnPlans records turn plans after dropping the "no plan" recorded
// for the given turns of a session, which were read again in full.
func (s *Store) ReplaceTurnPlans(ctx context.Context, session string, turns []string, items []TurnPlan) error {
	if len(items) == 0 && len(turns) == 0 {
		return nil
	}
	return s.write(ctx, func(tx sqlitedb.Querier) error {
		for _, turn := range turns {
			if _, err := tx.ExecContext(ctx, `DELETE FROM turn_plans WHERE session_id=? AND turn_id=? AND plan='`+planUnset+`'`, session, turn); err != nil {
				return err
			}
		}
		for _, item := range items {
			if item.SessionID == "" || item.TurnID == "" {
				continue
			}
			plan := strings.TrimSpace(item.Plan)
			if plan == "" {
				plan = planUnset
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO turn_plans VALUES(?,?,?)
				ON CONFLICT(session_id,turn_id) DO UPDATE SET plan=excluded.plan
				WHERE turn_plans.plan='`+planUnset+`' AND excluded.plan<>'`+planUnset+`'`, item.SessionID, item.TurnID, plan); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteTurnPlans removes the plans of turns that are not the session's own.
func (s *Store) DeleteTurnPlans(ctx context.Context, session string, turns map[string]bool) error {
	for turn := range turns {
		if _, err := s.writer().ExecContext(ctx, `DELETE FROM turn_plans WHERE session_id=? AND turn_id=?`, session, turn); err != nil {
			return err
		}
	}
	return nil
}
