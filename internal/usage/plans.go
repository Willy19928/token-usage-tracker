package usage

import (
	"context"
	"encoding/json"

	"tokenusage/internal/store"
)

// planOf returns the ChatGPT plan named by a token_count's rate limits: the
// plan, "" when the rate limits name none and hold no windows or credits (an
// API request), and ok false when the record carries no rate limits or names
// no plan beside a plan's windows, as a subscription's review agent does.
func planOf(raw json.RawMessage) (plan string, ok bool) {
	var limits struct {
		PlanType  *string         `json:"plan_type"`
		Primary   json.RawMessage `json:"primary"`
		Secondary json.RawMessage `json:"secondary"`
		Credits   json.RawMessage `json:"credits"`
	}
	if isNull(raw) || json.Unmarshal(raw, &limits) != nil {
		return "", false
	}
	if limits.PlanType != nil {
		return *limits.PlanType, true
	}
	return "", isNull(limits.Primary) && isNull(limits.Secondary) && isNull(limits.Credits)
}

// recordPlan keeps the plan that served a request of the file's turn.
func (f *fileScan) recordPlan(ctx context.Context, rateLimits json.RawMessage) error {
	plan, ok := planOf(rateLimits)
	named := store.TurnPlan{SessionID: f.cursor.SessionID, TurnID: f.cursor.TurnID, Plan: plan}
	if !ok || named.SessionID == "" || named.TurnID == "" || named == f.lastPlan {
		return nil
	}
	if err := f.store.PutTurnPlans(ctx, []store.TurnPlan{named}); err != nil {
		return err
	}
	f.lastPlan = named
	return nil
}
