package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

func responseLine(session, turn, id, at, usage, cumulative string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"token_usage_record","payload":{"thread_id":%q,"session_id":"runtime-id","turn_id":%q,"response_id":%q,"usage":%s,"turn_token_usage":%s}}`+"\n", at, session, turn, id, usage, cumulative)
}
func responseN(session, turn, id string, n, cumulative int64) string {
	return responseLine(session, turn, id, "2026-09-08T01:00:00Z", usage(n, 0, 0, 0, 0, n), usage(cumulative, 0, 0, 0, 0, cumulative))
}
func scanResponses(t *testing.T, st *store.Store, home string) ScanResult {
	t.Helper()
	r, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCompactionResponseVectorsAcrossRestart(t *testing.T) {
	for _, incremental := range []bool{false, true} {
		t.Run(fmt.Sprint(incremental), func(t *testing.T) {
			st, home, path := accountingFixture(t)
			// A four-request turn whose second request is a compaction.
			reqs := []string{usage(220000, 20000, 0, 600, 0, 220600), usage(230000, 220000, 0, 4600, 0, 234600), usage(36000, 20000, 0, 450, 0, 36450), usage(37000, 36000, 0, 600, 140, 37600)}
			totals := []string{reqs[0], usage(450000, 240000, 0, 5200, 0, 455200), usage(486000, 260000, 0, 5650, 0, 491650), usage(523000, 296000, 0, 6250, 140, 529250)}
			old := []string{usage(10560000, 10150000, 0, 89000, 38000, 10649000), usage(10560000, 10150000, 0, 89000, 38000, 10649000), usage(10596000, 10170000, 0, 89450, 38000, 10685450), usage(10633000, 10206000, 0, 90050, 38140, 10723050)}
			appendAccounting(t, path, accountingMeta+accountingTurn("one"))
			for i := range reqs {
				at := fmt.Sprintf("2026-09-05T10:4%d:00Z", i)
				r := responseLine("scope-test", "one", fmt.Sprint(i), at, reqs[i], totals[i])
				appendAccounting(t, path, r)
				if incremental {
					scanResponses(t, st, home)
				}
				last := reqs[i]
				if i == 1 {
					// The mirror is not another model request; its large history is
					// deliberately excluded from the selective metadata reader.
					appendAccounting(t, path, `{"type":"compacted","payload":{"message":"`+strings.Repeat("x", maxRelevantRecord+1)+`","latest_token_usage_record":`+strings.TrimSuffix(strings.SplitN(r, `"payload":`, 2)[1], "}\n")+"}}\n")
					last = usage(0, 0, 0, 0, 0, 23000)
				}
				appendAccounting(t, path, tokenLine(at, old[i], last)+"\n")
				if incremental {
					scanResponses(t, st, home)
				}
			}
			scanResponses(t, st, home)
			accountingTotal(t, st, 529250)
			u, err := st.TurnUsage(context.Background(), "scope-test", "one")
			if err != nil || u != (model.TokenUsage{Input: 523000, CachedInput: 296000, Output: 6250, ReasoningOutput: 140, Total: 529250}) {
				t.Fatalf("%+v %v", u, err)
			}
			if ws, _ := st.Warnings(context.Background(), 100); len(ws) != 0 {
				t.Fatal(ws)
			}
			// Duplicate response delivery and a restored physical file must not add cost.
			appendAccounting(t, path, responseLine("scope-test", "one", "1", "2026-09-05T10:41:00Z", reqs[1], totals[1]))
			b, _ := os.ReadFile(path)
			if err := os.WriteFile(filepath.Join(home, "sessions", "restored.jsonl"), b, 0600); err != nil {
				t.Fatal(err)
			}
			if r := scanResponses(t, st, home); r.EventsInserted != 0 {
				t.Fatal(r)
			}
			accountingTotal(t, st, 529250)
			if r, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, true); err != nil || r.Warnings != 0 {
				t.Fatalf("%+v %v", r, err)
			}
			accountingTotal(t, st, 529250)
		})
	}
}

func TestResponseLegacyTransitionAndTurnScope(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingTurn("old")+accountingToken(100, 100)+accountingTurn("mixed")+accountingToken(120, 20))
	scanResponses(t, st, home)
	// The first detailed record confirms an already-counted request. The
	// compaction has only an independent record and no legacy counterpart.
	appendAccounting(t, path, responseN("scope-test", "mixed", "normal", 20, 20)+responseN("scope-test", "mixed", "compact", 30, 50)+accountingToken(120, 20)+accountingTurn("old-again")+accountingToken(140, 20))
	scanResponses(t, st, home)
	accountingTotal(t, st, 170)
	appendAccounting(t, path, accountingTurn("new")+responseN("scope-test", "new", "new-normal", 10, 10)+accountingToken(10, 10))
	scanResponses(t, st, home)
	accountingTotal(t, st, 180)
	if ws, _ := st.Warnings(context.Background(), 100); len(ws) != 0 {
		t.Fatal(ws)
	}
}

func TestResponseForkOwnershipAndPartialAppend(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"child","forked_from_id":"parent"}}`+"\n"+accountingTurn("parent-turn")+responseN("parent", "parent-turn", "parent-response", 100, 100))
	scanResponses(t, st, home)
	accountingTotal(t, st, 0)
	// Explicit response ownership can resolve a fork with no task_started or token_count.
	r := responseN("child", "child-turn", "child-response", 20, 20)
	appendAccounting(t, path, accountingTurn("child-turn")+r[:len(r)/2])
	scanResponses(t, st, home)
	accountingTotal(t, st, 0)
	appendAccounting(t, path, r[len(r)/2:])
	scanResponses(t, st, home)
	accountingTotal(t, st, 20)
	appendAccounting(t, path, responseN("parent", "parent-turn", "parent-again", 30, 130))
	scanResponses(t, st, home)
	accountingTotal(t, st, 20)
}

func TestResponseMissingPrefixAndUnmatchedLegacyAreVisible(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+responseN("scope-test", "one", "second", 20, 100)+accountingToken(100, 20)+accountingToken(140, 30)+accountingToken(170, 30))
	scanResponses(t, st, home)
	// The first does not fit the counter, so it is not told which part is new.
	accountingTotal(t, st, 100)
	ws, _ := st.Warnings(context.Background(), 100)
	kinds := map[string]bool{}
	for _, w := range ws {
		kinds[w.Kind] = true
	}
	if !kinds["response_usage_gap"] || !kinds["response_usage_unmatched"] {
		t.Fatal(ws)
	}
	// A late authoritative cumulative recovers the missing request without
	// summing its entire total again.
	appendAccounting(t, path, responseN("scope-test", "one", "third", 30, 130))
	scanResponses(t, st, home)
	accountingTotal(t, st, 130)
}

// A request of a turn with records that has none of its own is counted from its
// token count, a count of several requests with records is not, and a record
// that comes later adds nothing.
func TestRequestWithoutItsRecordIsCounted(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingTurn("zero")+accountingToken(1000, 1000)+accountingTurn("one")+
		responseN("scope-test", "one", "first", 250, 250)+responseN("scope-test", "one", "second", 100, 350)+accountingToken(1350, 350))
	scanResponses(t, st, home)
	accountingTotal(t, st, 1350)
	appendAccounting(t, path, accountingToken(1400, 50))
	scanResponses(t, st, home)
	accountingTotal(t, st, 1400)
	appendAccounting(t, path, accountingToken(1400, 50)+responseN("scope-test", "one", "third", 50, 400)+accountingToken(1400, 50))
	scanResponses(t, st, home)
	accountingTotal(t, st, 1400)
	if n := countRows(t, st, "warnings"); n != 0 {
		t.Errorf("%d warnings", n)
	}
}

func TestResponseConflictRollsBackAndBadShapeDoesNotOwnTurn(t *testing.T) {
	st, home, path := accountingFixture(t)
	bad := strings.Replace(responseN("scope-test", "one", "bad", 10, 10), `"thread_id":"scope-test"`, `"thread_id":""`, 1)
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+bad+accountingToken(10, 10))
	scanResponses(t, st, home)
	accountingTotal(t, st, 10)
	appendAccounting(t, path, responseN("scope-test", "one", "id", 10, 10))
	scanResponses(t, st, home)
	appendAccounting(t, path, responseN("scope-test", "one", "new", 20, 30)+responseN("scope-test", "one", "id", 11, 11))
	if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err == nil {
		t.Fatal("conflicting response identity accepted")
	}
	accountingTotal(t, st, 10)
}

func TestResponseAttributionDateAndMode(t *testing.T) {
	previousLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = previousLocal })
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+responseLine("scope-test", "one", "a", "2026-09-08T01:00:00Z", usage(10, 5, 0, 2, 1, 12), usage(10, 5, 0, 2, 1, 12))+accountingTurn("two")+responseLine("scope-test", "two", "b", "2026-09-09T01:00:00Z", usage(20, 0, 0, 3, 1, 23), usage(20, 0, 0, 3, 1, 23)))
	scanResponses(t, st, home)
	summary, err := st.Summary(context.Background(), model.Filter{SinceDate: "2026-09-09", UntilDate: "2026-09-10"})
	if err != nil || summary.Usage.Total != 23 || summary.Modes.Fast.Total != 23 {
		b, _ := json.Marshal(summary)
		t.Fatalf("%s %v", b, err)
	}
}

// A turn that opens with a compaction writes the compaction's request record
// and token_count before its own turn_context. The token_count belongs to the
// new turn named by that record, not to the turn before it.
func TestResponseCompactionBeforeTurnContextIsMatched(t *testing.T) {
	for _, incremental := range []bool{false, true} {
		t.Run(fmt.Sprint(incremental), func(t *testing.T) {
			st, home, path := accountingFixture(t)
			parts := []string{
				accountingMeta + accountingTurn("first") + responseN("scope-test", "first", "first-a", 40, 40) + accountingToken(40, 40) +
					responseN("scope-test", "first", "first-b", 60, 100) + accountingToken(100, 60),
				`{"type":"event_msg","payload":{"type":"task_started","turn_id":"second"}}` + "\n" +
					responseN("scope-test", "second", "second-compact", 25, 25) + accountingToken(125, 25),
				accountingTurn("second") + responseN("scope-test", "second", "second-a", 15, 40) + accountingToken(140, 15),
			}
			for _, part := range parts {
				appendAccounting(t, path, part)
				if incremental {
					scanResponses(t, st, home)
				}
			}
			scanResponses(t, st, home)
			accountingTotal(t, st, 140)
			if ws, _ := st.Warnings(context.Background(), 100); len(ws) != 0 {
				t.Fatal(ws)
			}
			u, err := st.TurnUsage(context.Background(), "scope-test", "second")
			if err != nil || u.Total != 40 {
				t.Fatalf("%+v %v", u, err)
			}
		})
	}
}

// A file whose bytes changed within the part already read is accepted only
// while it still yields what the ledger counted from it: its counters and its
// request records. A rewritten request record needs a rebuild decision.
func TestRewrittenRequestRecordNeedsRebuild(t *testing.T) {
	for _, tc := range []struct {
		name              string
		provider, request bool
		grow              bool
	}{
		{"provider rewritten", true, false, true},
		{"request rewritten and grown", true, true, true},
		{"request rewritten in place", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, home, path := accountingFixture(t)
			meta := `{"type":"session_meta","payload":{"id":"scope-test","model_provider":"openai"}}` + "\n"
			first := responseN("scope-test", "one", "first", 10, 10)
			appendAccounting(t, path, meta+accountingTurn("one")+first+
				`{"type":"response_item","payload":{"type":"message","text":"`+strings.Repeat("x", 8192)+`"}}`+"\n")
			scanResponses(t, st, home)
			accountingTotal(t, st, 10)
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			text := string(content)
			if tc.provider {
				text = strings.Replace(text, `"openai"`, `"relay1"`, 1)
			}
			if tc.request {
				text = strings.Replace(text, first, responseN("scope-test", "one", "first", 11, 11), 1)
			}
			if err := os.WriteFile(path, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.grow {
				appendAccounting(t, path, responseN("scope-test", "one", "second", 5, 15))
			} else {
				later := time.Now().Add(time.Hour)
				if err := os.Chtimes(path, later, later); err != nil {
					t.Fatal(err)
				}
			}
			_, err = (&Scanner{Store: st}).Scan(ctx, []string{home}, false)
			var rebuild *RebuildRequiredError
			if !tc.request {
				if err != nil {
					t.Fatal(err)
				}
				accountingTotal(t, st, 15)
				return
			}
			if !errors.As(err, &rebuild) || rebuild.Kind != "rollout_rewritten" {
				t.Fatalf("rewritten request accepted: %v", err)
			}
			accountingTotal(t, st, 10)
		})
	}
}

// A compaction carries the request record it was written with; rewriting that
// record within the part already read needs a rebuild decision too.
func TestRewrittenCompactionRecordNeedsRebuild(t *testing.T) {
	compacted := func(n int64) string {
		line := strings.Replace(responseN("scope-test", "one", "first", n, n),
			`"type":"token_usage_record","payload":{`, `"type":"compacted","payload":{"window_number":1,"latest_token_usage_record":{`, 1)
		return strings.TrimSuffix(line, "\n") + "}\n"
	}
	for _, rewriteRecord := range []bool{false, true} {
		ctx := context.Background()
		st, home, path := accountingFixture(t)
		meta := `{"type":"session_meta","payload":{"id":"scope-test","model_provider":"openai"}}` + "\n"
		appendAccounting(t, path, meta+accountingTurn("one")+compacted(10))
		scanResponses(t, st, home)
		accountingTotal(t, st, 10)
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Replace(string(content), `"openai"`, `"relay1"`, 1)
		if rewriteRecord {
			text = strings.Replace(text, compacted(10), compacted(11), 1)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatal(err)
		}
		_, err = (&Scanner{Store: st}).Scan(ctx, []string{home}, false)
		var rebuild *RebuildRequiredError
		if rewriteRecord != errors.As(err, &rebuild) {
			t.Fatalf("record rewritten=%v: %v", rewriteRecord, err)
		}
		accountingTotal(t, st, 10)
	}
}
