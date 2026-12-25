package usage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

func billingTotal(t *testing.T, st *store.Store, billing string) int64 {
	t.Helper()
	summary, err := st.Summary(context.Background(), model.Filter{Billing: billing})
	if err != nil {
		t.Fatal(err)
	}
	return summary.Usage.Total
}

// billingSession writes one session with one turn of n tokens. limits is the
// token_count's rate_limits JSON, or "" for none.
func billingSession(t *testing.T, home, name, provider, modelName, limits string, n int64) {
	t.Helper()
	meta := `{"type":"session_meta","payload":{"id":"` + name + `"`
	if provider != "" {
		meta += `,"model_provider":"` + provider + `"`
	}
	meta += "}}\n"
	turn := strings.Replace(accountingTurn("one"), `"gpt-5.4"`, `"`+modelName+`"`, 1)
	token := accountingToken(n, n)
	if limits != "" {
		token = strings.Replace(token, `"payload":{"type":"token_count",`, `"payload":{"type":"token_count","rate_limits":`+limits+`,`, 1)
	}
	appendAccounting(t, filepath.Join(home, "sessions", name+".jsonl"), meta+turn+token)
}

const (
	plusLimits = `{"limit_id":"codex","plan_type":"plus"}`
	noPlan     = `{"limit_id":"codex","plan_type":null}`
	// A subscription's review agent names no plan beside the plan's windows.
	reviewLimits = `{"limit_id":"codex","plan_type":null,"primary":{"used_percent":1,"window_minutes":300,"resets_at":1},"secondary":null,"credits":{"has_credits":false}}`
)

func TestBillingFilterSplitsSubscriptionAndAPIRequests(t *testing.T) {
	st, home, _ := accountingFixture(t)
	ctx := context.Background()
	billingSession(t, home, "plus-session", "openai", "gpt-5.4", plusLimits, 1)
	// The provider name does not tell: a session started on "openai" can be
	// served through a relay, which names no plan.
	billingSession(t, home, "relayed-session", "openai", "gpt-5.4", noPlan, 10)
	// A configured provider that serves a plan counts as subscription.
	billingSession(t, home, "pooled-session", "example-relay", "gpt-5.4", `{"plan_type":"team"}`, 100)
	// Without rate limits, the provider and the model name decide.
	billingSession(t, home, "relay-provider", "example-relay", "gpt-5.4", "", 1000)
	billingSession(t, home, "relay-name", "openai", "relay/gpt-5.4", "", 10000)
	billingSession(t, home, "older-session", "", "gpt-5.4", "", 100000)
	billingSession(t, home, "review-session", "openai", "gpt-5.4", reviewLimits, 1000000)
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	all, sub, api := billingTotal(t, st, ""), billingTotal(t, st, "subscription"), billingTotal(t, st, "api")
	if all != 1111111 || sub != 1100101 || api != 11010 {
		t.Fatalf("all=%d subscription=%d api=%d", all, sub, api)
	}
}

func TestUnchangedRolloutBackfillsPlansAndProviderWithoutChangingUsage(t *testing.T) {
	st, home, _ := accountingFixture(t)
	ctx := context.Background()
	billingSession(t, home, "relayed-session", "openai", "gpt-5.4", noPlan, 100)
	billingSession(t, home, "provider-session", "example-relay", "gpt-5.4", "", 7)
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if got := billingTotal(t, st, "api"); got != 107 {
		t.Fatalf("api total after the first scan = %d", got)
	}
	// Simulate a database filled by a version that kept neither.
	db, err := sql.Open("sqlite", dbPath(t, st))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM turn_plans; DELETE FROM plan_backfills; UPDATE sessions SET model_provider=''; DELETE FROM provider_backfills`); err != nil {
		t.Fatal(err)
	}
	if got := billingTotal(t, st, "api"); got != 0 {
		t.Fatalf("api total before the backfill = %d", got)
	}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if got := billingTotal(t, st, "api"); got != 107 {
		t.Fatalf("api total after the backfill = %d", got)
	}
	accountingTotal(t, st, 107)
}

func TestPlanOf(t *testing.T) {
	for raw, want := range map[string]string{
		plusLimits: "plus",
		noPlan:     "",
		`{"plan_type":null,"primary":null,"secondary":null,"credits":null}`: "",
	} {
		if got, ok := planOf([]byte(raw)); !ok || got != want {
			t.Errorf("planOf(%s) = %q, %v; want %q", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "null", "not json", reviewLimits, `{"primary":{}}`} {
		if _, ok := planOf([]byte(raw)); ok {
			t.Errorf("planOf(%q) reported rate limits", raw)
		}
	}
}

// forkRollout writes a fork of another thread that replays the parent's turn,
// with the plan its rate limits name, before its own request of n tokens.
func forkRollout(t *testing.T, home string, n int64) {
	t.Helper()
	parent := strings.Replace(accountingToken(100, 100), `"payload":{"type":"token_count",`,
		`"payload":{"type":"token_count","turn_id":"parent-turn","rate_limits":`+plusLimits+`,`, 1)
	appendAccounting(t, filepath.Join(home, "sessions", "fork.jsonl"),
		`{"type":"session_meta","payload":{"id":"fork-child","forked_from_id":"fork-parent","model_provider":"example-relay"}}`+"\n"+
			accountingTurn("parent-turn")+parent+responseN("fork-parent", "parent-turn", "parent-response", 100, 100)+
			accountingTurn("child-turn")+responseN("fork-child", "child-turn", "child-response", n, n))
}

func forkOrigin(t *testing.T, st *store.Store, session string) string {
	t.Helper()
	sessions, err := st.SessionRelationships(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return sessions[session].ForkedFromID
}

// A fork's own session_meta comes before the parent history it replays, where
// reading its records starts. Its first read still records the fork's origin
// and model provider, also when a rebuild reads it again.
func TestForkFirstReadRecordsOriginAndProvider(t *testing.T) {
	st, home, _ := accountingFixture(t)
	ctx := context.Background()
	forkRollout(t, home, 7)
	for _, rebuild := range []bool{false, true} {
		if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, rebuild); err != nil {
			t.Fatal(err)
		}
		accountingTotal(t, st, 7)
		if got := billingTotal(t, st, "api"); got != 7 {
			t.Fatalf("rebuild=%v: api total = %d, want the relay fork's 7", rebuild, got)
		}
		if got := forkOrigin(t, st, "fork-child"); got != "fork-parent" {
			t.Fatalf("rebuild=%v: fork origin = %q", rebuild, got)
		}
	}
}

// A ledger rebuilt by an earlier version lost a fork's provider while keeping
// the mark that its provider was read. Opening it reads every file's metadata
// once more.
func TestProviderLostByEarlierRebuildIsReadAgain(t *testing.T) {
	st, home, _ := accountingFixture(t)
	ctx := context.Background()
	forkRollout(t, home, 7)
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	path := dbPath(t, st)
	st.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE sessions SET model_provider=''; DELETE FROM meta WHERE key='provider_backfill_version'`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if st, err = store.Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got := billingTotal(t, st, "api"); got != 0 {
		t.Fatalf("api total before reading again = %d", got)
	}
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if got := billingTotal(t, st, "api"); got != 7 {
		t.Fatalf("api total after reading again = %d", got)
	}
}

// The plans of a fork read before plans were kept come from its own records,
// not from the parent history it replays.
func TestForkPlanBackfillSkipsReplayedParent(t *testing.T) {
	st, home, _ := accountingFixture(t)
	ctx := context.Background()
	forkRollout(t, home, 7)
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath(t, st))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM turn_plans; DELETE FROM plan_backfills`); err != nil {
		t.Fatal(err)
	}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	var plans int
	if err := db.QueryRow(`SELECT COUNT(*) FROM turn_plans WHERE session_id='fork-child'`).Scan(&plans); err != nil {
		t.Fatal(err)
	}
	if plans != 0 {
		t.Fatalf("fork took %d plans of its parent's turns", plans)
	}
	var checked int
	if err := db.QueryRow(`SELECT COUNT(*) FROM plan_backfills`).Scan(&checked); err != nil || checked != 1 {
		t.Fatalf("plan backfill marks = %d, %v", checked, err)
	}
}

// Earlier versions took a review agent's turns for API requests. Reading the
// rollouts again corrects them, and leaves the API turns of rollouts that are
// gone as they were.
func TestPlanBackfillCorrectsReviewTurns(t *testing.T) {
	st, home, _ := accountingFixture(t)
	ctx := context.Background()
	billingSession(t, home, "review-session", "openai", "gpt-5.4", reviewLimits, 100)
	billingSession(t, home, "gone-session", "openai", "gpt-5.4", noPlan, 7)
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if got := billingTotal(t, st, "api"); got != 7 {
		t.Fatalf("api total = %d", got)
	}
	// Simulate a database filled by an earlier version, then a removed rollout.
	db, err := sql.Open("sqlite", dbPath(t, st))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO turn_plans SELECT session_id, turn_id, '-' FROM usage_events WHERE session_id='review-session'
		ON CONFLICT DO NOTHING; DELETE FROM plan_backfills; UPDATE meta SET value='1' WHERE key='plan_backfill_version'`); err != nil {
		t.Fatal(err)
	}
	if got := billingTotal(t, st, "api"); got != 107 {
		t.Fatalf("api total as an earlier version left it = %d", got)
	}
	if err := os.Remove(filepath.Join(home, "sessions", "gone-session.jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if got := billingTotal(t, st, "api"); got != 7 {
		t.Fatalf("api total after reading the rollouts again = %d", got)
	}
}

// The plan backfill reads a file as the live scan does: a request record moves
// the file to the turn it names, and a token count with no usage names no plan.
func TestPlanBackfillMatchesLiveScan(t *testing.T) {
	st, home, _ := accountingFixture(t)
	ctx := context.Background()
	const session = "plan-turns"
	at := "2026-09-08T01:00:00Z"
	count := func(limits, info string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","rate_limits":%s,"info":%s}}`, at, limits, info) + "\n"
	}
	appendAccounting(t, filepath.Join(home, "sessions", session+".jsonl"), `{"type":"session_meta","payload":{"id":"`+session+`"}}`+"\n"+
		accountingTurn("first")+
		count(plusLimits, fmt.Sprintf(`{"total_token_usage":%s,"last_token_usage":%s}`, usage(10, 0, 0, 0, 0, 10), usage(10, 0, 0, 0, 0, 10)))+
		accountingTurn("second")+count(noPlan, "null")+
		fmt.Sprintf(`{"timestamp":%q,"type":"token_usage_record","payload":{"thread_id":%q,"turn_id":"third","response_id":"r3","usage":%s,"turn_token_usage":%s}}`,
			at, session, usage(5, 0, 0, 0, 0, 5), usage(5, 0, 0, 0, 0, 5))+"\n"+
		count(plusLimits, fmt.Sprintf(`{"total_token_usage":%s,"last_token_usage":%s}`, usage(15, 0, 0, 0, 0, 15), usage(5, 0, 0, 0, 0, 5))))
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath(t, st))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	plans := func() string {
		t.Helper()
		rows, err := db.Query(`SELECT turn_id, plan FROM turn_plans WHERE session_id=? ORDER BY turn_id`, session)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var turn, plan string
			if err := rows.Scan(&turn, &plan); err != nil {
				t.Fatal(err)
			}
			out = append(out, turn+"="+plan)
		}
		return strings.Join(out, ",")
	}
	const want = "first=plus,third=plus"
	if got := plans(); got != want {
		t.Fatalf("live plans = %s, want %s", got, want)
	}
	if _, err := db.Exec(`DELETE FROM turn_plans; DELETE FROM plan_backfills; UPDATE meta SET value='2' WHERE key='plan_backfill_version'`); err != nil {
		t.Fatal(err)
	}
	path := dbPath(t, st)
	st.Close()
	if st, err = store.Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if got := plans(); got != want {
		t.Fatalf("backfilled plans = %s, want %s", got, want)
	}
}
