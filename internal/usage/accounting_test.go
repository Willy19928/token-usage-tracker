package usage

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

func accountingFixture(t *testing.T) (*store.Store, string, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "codex")
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	return openLedger(t, filepath.Join(root, "usage.sqlite")), home, filepath.Join(home, "sessions", "a.jsonl")
}

// ledgerFiles are the files of the ledgers openLedger opened.
var ledgerFiles sync.Map

// openLedger opens a ledger until the test ends; dbPath names its file.
func openLedger(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ledgerFiles.Store(st, path)
	t.Cleanup(func() { st.Close() })
	return st
}

func appendAccounting(t *testing.T, path, value string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(value); err != nil {
		t.Fatal(err)
	}
}

// dbPath is the file of a test's ledger.
func dbPath(t *testing.T, st *store.Store) string {
	t.Helper()
	path, ok := ledgerFiles.Load(st)
	if !ok {
		t.Fatal("not a ledger of openLedger")
	}
	return path.(string)
}

// execLedger changes a test's ledger directly.
func execLedger(t *testing.T, st *store.Store, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath(t, st))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func countRows(t *testing.T, st *store.Store, table string) (n int) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath(t, st))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// listEvents returns the ledger's events, newest first.
func listEvents(t *testing.T, st *store.Store) (events []model.UsageEvent) {
	t.Helper()
	if err := st.WalkEvents(context.Background(), model.Filter{}, func(event model.UsageEvent) error {
		events = append(events, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return events
}

func accountingTotal(t *testing.T, st *store.Store, want int64) {
	t.Helper()
	summary, err := st.Summary(context.Background(), model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Usage.Total != want {
		t.Fatalf("total=%d want=%d", summary.Usage.Total, want)
	}
}

const accountingMeta = `{"type":"session_meta","payload":{"id":"scope-test"}}` + "\n"

func accountingTurn(id string) string {
	return fmt.Sprintf(`{"type":"turn_context","payload":{"turn_id":%q,"model":"gpt-5.4","service_tier":"fast"}}`, id) + "\n"
}
func accountingToken(n, last int64) string {
	return tokenLine("2026-09-08T01:00:00Z", usage(n, 0, 0, 0, 0, n), usage(last, 0, 0, 0, 0, last)) + "\n"
}

func TestTurnCountersSmallerEqualLargerAndRestart(t *testing.T) {
	for _, next := range []int64{50, 101, 200} {
		t.Run(fmt.Sprint(next), func(t *testing.T) {
			st, home, path := accountingFixture(t)
			appendAccounting(t, path, accountingMeta+accountingTurn("one")+accountingToken(100, 100))
			if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
				t.Fatal(err)
			}
			appendAccounting(t, path, accountingTurn("two")+accountingToken(next, next)+accountingToken(next, next))
			if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
				t.Fatal(err)
			}
			accountingTotal(t, st, 100+next)
			// A new Scanner and a later snapshot of the same turn must only add its delta.
			appendAccounting(t, path, accountingToken(next+20, 20))
			if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
				t.Fatal(err)
			}
			accountingTotal(t, st, 120+next)
			warnings, _ := st.Warnings(context.Background(), 100)
			for _, w := range warnings {
				if strings.Contains(w.Kind, "cumulative") {
					t.Fatal(w)
				}
			}
		})
	}
}

func TestMixedCounterBoundariesReevaluateEachTurn(t *testing.T) {
	for _, incremental := range []bool{false, true} {
		t.Run(fmt.Sprintf("incremental=%v", incremental), func(t *testing.T) {
			st, home, path := accountingFixture(t)
			ctx := context.Background()
			appendAccounting(t, path, accountingMeta)
			steps := []struct {
				turn        string
				total, last int64
				want        int64
			}{
				{"one", 100, 100, 100},
				{"two", 20, 20, 120},    // A real reset does not classify later turns.
				{"three", 50, 30, 150},  // Continue the preceding cumulative series.
				{"four", 50, 30, 150},   // A new turn can initially repeat the old snapshot.
				{"four", 60, 10, 160},   // Only this new increment belongs to turn four.
				{"five", 200, 200, 360}, // Reset larger than the preceding total.
				{"six", 250, 50, 410},   // Session continuity can return after that reset.
				{"seven", 300, 50, 460},
				{"eight", 300, 300, 760}, // Equal totals can still be a proven fresh counter.
				{"nine", 300, 300, 760},  // The same request over again is only a repeated snapshot,
				{"ten", 300, 300, 760},   // in every turn that repeats it,
				{"ten", 320, 320, 1080},  // and leaves open whether the turn's counter is fresh.
				{"eleven", 320, 320, 1080},
				{"eleven", 330, 10, 1090},
			}
			for _, step := range steps {
				appendAccounting(t, path, accountingTurn(step.turn)+accountingToken(step.total, step.last))
				if incremental {
					if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); err != nil {
						t.Fatal(err)
					}
					accountingTotal(t, st, step.want)
				}
			}
			for repeat := 0; repeat < 2; repeat++ {
				if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); err != nil {
					t.Fatal(err)
				}
				accountingTotal(t, st, 1090)
			}
			if warnings, err := st.Warnings(ctx, 100); err != nil || len(warnings) != 0 {
				t.Fatalf("unexpected warnings: %v, %v", warnings, err)
			}
		})
	}
}

func TestMissingFirstSnapshotDoesNotSilentlyAssumeAnotherTurnReset(t *testing.T) {
	st, home, path := accountingFixture(t)
	ctx := context.Background()
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+accountingToken(100, 100)+
		accountingTurn("two")+accountingToken(20, 20)+accountingTurn("three")+accountingToken(50, 10))
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 150)
	warnings, err := st.Warnings(ctx, 100)
	if err != nil || len(warnings) != 1 || warnings[0].Kind != "cumulative_boundary_unverified" {
		t.Fatalf("uncertain boundary was silently treated as exact: %v, %v", warnings, err)
	}
	rows, err := st.Sessions(ctx, model.Filter{})
	if err != nil || len(rows) != 1 || rows[0].Confidence != model.ConfidenceGapFallback {
		t.Fatalf("uncertain usage confidence: %v, %v", rows, err)
	}
}

func TestRepeatedSnapshotAfterResetDoesNotCreateUsageOrMoveCorrections(t *testing.T) {
	st, home, path := accountingFixture(t)
	ctx := context.Background()
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+accountingToken(100, 100)+
		accountingTurn("two")+accountingToken(20, 20)+accountingToken(50, 30))
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	// Copied totals at a new turn must not inherit the preceding turn's scope.
	appendAccounting(t, path, accountingTurn("three")+accountingToken(50, 30))
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 150)
	if u, err := st.TurnUsage(ctx, "scope-test", "three"); err != nil || !u.IsZero() {
		t.Fatalf("repeated snapshot created new-turn usage: %+v, %v", u, err)
	}
	correction := tokenLine("2026-09-08T01:01:00Z", usage(50, 15, 0, 0, 0, 50), usage(0, 15, 0, 0, 0, 0)) + "\n"
	next := tokenLine("2026-09-08T01:02:00Z", usage(60, 15, 0, 0, 0, 60), usage(10, 0, 0, 0, 0, 10)) + "\n"
	appendAccounting(t, path, correction+next)
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 160)
	if u, err := st.TurnUsage(ctx, "scope-test", "two"); err != nil || u.CachedInput != 15 {
		t.Fatalf("classification correction missed original usage: %+v, %v", u, err)
	}
}

func TestMixedCounterVectorsDoNotRecountPreviousTurn(t *testing.T) {
	st, home, path := accountingFixture(t)
	ctx := context.Background()
	// A counter reset followed by a mixed vector. The final snapshot's
	// six-field difference is exactly last_token_usage, despite an earlier reset.
	first := usage(11400000, 10950000, 0, 60000, 30000, 11460000)
	reset := usage(150000, 20000, 0, 600, 50, 150600)
	previous := usage(11300000, 11000000, 0, 20000, 7000, 11320000)
	current := usage(11500000, 11190000, 0, 21000, 7500, 11521000)
	last := usage(200000, 190000, 0, 1000, 500, 201000)
	content := accountingMeta + accountingTurn("one") + tokenLine("2026-09-03T03:00:00Z", first, first) + "\n" +
		accountingTurn("two") + tokenLine("2026-09-03T03:30:00Z", reset, reset) + "\n" +
		tokenLine("2026-09-03T03:56:00Z", previous, usage(11150000, 10980000, 0, 19400, 6950, 11169400)) + "\n" +
		accountingTurn("three") + tokenLine("2026-09-03T03:58:00Z", current, last) + "\n"
	appendAccounting(t, path, content)
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 22981000)
	want := model.TokenUsage{Input: 200000, CachedInput: 190000, Output: 1000, ReasoningOutput: 500, Total: 201000}
	if got, err := st.TurnUsage(ctx, "scope-test", "three"); err != nil || !got.Equal(want) {
		t.Fatalf("new turn recounted preceding cumulative vector: %+v, %v", got, err)
	}
}

func TestIngestFailureRollsBackEventModesAndCursor(t *testing.T) {
	for _, failure := range []struct{ name, target string }{
		{"event", "INSERT ON usage_events"},
		{"progress", "UPDATE ON session_cursors"},
		{"cursor", "UPDATE ON file_cursors"},
	} {
		t.Run(failure.name, func(t *testing.T) {
			st, home, path := accountingFixture(t)
			appendAccounting(t, path, accountingMeta+accountingTurn("one")+accountingToken(100, 100))
			scan := &Scanner{Store: st}
			ctx := context.Background()
			if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
				t.Fatal(err)
			}
			before, _, _ := st.GetCursor(ctx, path)
			db, err := sql.Open("sqlite", dbPath(t, st))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err = db.Exec(`CREATE TRIGGER fail_ingest BEFORE ` + failure.target + ` BEGIN SELECT RAISE(FAIL,'injected disk error'); END`); err != nil {
				t.Fatal(err)
			}
			appendAccounting(t, path, accountingTurn("two")+accountingToken(90, 90))
			if _, err = scan.Scan(ctx, []string{home}, false); err == nil {
				t.Fatal("storage error was swallowed")
			}
			accountingTotal(t, st, 100)
			after, _, _ := st.GetCursor(ctx, path)
			if after.Offset != before.Offset {
				t.Fatal("cursor advanced on rollback")
			}
			mode, _, err := st.ModeForTurn(ctx, home, "scope-test", "two")
			if err != nil || mode.ServiceMode != "unknown" {
				t.Fatalf("mode escaped rollback: %+v %v", mode, err)
			}
			if _, err = db.Exec(`DROP TRIGGER fail_ingest`); err != nil {
				t.Fatal(err)
			}
			if _, err = scan.Scan(ctx, []string{home}, false); err != nil {
				t.Fatal(err)
			}
			accountingTotal(t, st, 190)
		})
	}
}

// A file that cannot be ingested rolls back alone: the files and homes after
// it are still counted, and the failure is still reported.
func TestFailingFileDoesNotBlockLaterFilesOrHomes(t *testing.T) {
	st, home, path := accountingFixture(t)
	ctx := context.Background()
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"failing"}}`+"\n"+accountingToken(100, 100))
	appendAccounting(t, filepath.Join(home, "sessions", "b.jsonl"), `{"type":"session_meta","payload":{"id":"later-file"}}`+"\n"+accountingToken(20, 20))
	other := filepath.Join(filepath.Dir(home), "other")
	if err := os.MkdirAll(filepath.Join(other, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	appendAccounting(t, filepath.Join(other, "sessions", "c.jsonl"), `{"type":"session_meta","payload":{"id":"later-home"}}`+"\n"+accountingToken(3, 3))
	db, err := sql.Open("sqlite", dbPath(t, st))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TRIGGER fail_one BEFORE INSERT ON usage_events WHEN NEW.session_id='failing' BEGIN SELECT RAISE(FAIL,'injected disk error'); END`); err != nil {
		t.Fatal(err)
	}
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home, other}, false); err == nil {
		t.Fatal("storage error was swallowed")
	}
	accountingTotal(t, st, 23)
	warnings, err := st.Warnings(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	reported := false
	for _, warning := range warnings {
		reported = reported || warning.Kind == "rollout_scan" && fspath.Same(warning.Path, path)
	}
	if !reported {
		t.Fatalf("failing file was not reported: %+v", warnings)
	}
	if _, err = db.Exec(`DROP TRIGGER fail_one`); err != nil {
		t.Fatal(err)
	}
	if _, err := scan.Scan(ctx, []string{home, other}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 123)
}

func TestPartialRecordBeforeTypeIsRetried(t *testing.T) {
	st, home, path := accountingFixture(t)
	line := accountingToken(100, 100)
	appendAccounting(t, path, accountingMeta+line[:25])
	scan := &Scanner{Store: st}
	ctx := context.Background()
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 0)
	appendAccounting(t, path, line[25:])
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 100)
}

func TestTurnCounterReplayAndConcurrentWriters(t *testing.T) {
	st, home, path := accountingFixture(t)
	ctx := context.Background()
	content := accountingMeta + accountingTurn("one") + accountingToken(100, 100) + accountingTurn("two") + accountingToken(200, 200)
	appendAccounting(t, path, content)
	if _, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	// A copied physical rollout starts from its own replay position and adds only
	// the previously unseen tail, even after the turn counter scope is known.
	appendAccounting(t, filepath.Join(filepath.Dir(path), "b.jsonl"), content+accountingToken(250, 50))
	other, err := store.Open(dbPath(t, st))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, db := range []*store.Store{st, other} {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := (&Scanner{Store: db}).Scan(ctx, []string{home}, false); errs <- err }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	accountingTotal(t, st, 350)
}

func TestSelectiveReaderKeepsPrefixAcrossFragments(t *testing.T) {
	line := strings.TrimSuffix(accountingToken(100, 100), "\n")
	record, _, complete, large, err := readSelectiveRecord(bufio.NewReaderSize(strings.NewReader(line), 16), 1<<20)
	if !complete || large || string(record) != line {
		t.Fatalf("split prefix lost: complete=%v large=%v err=%v record=%s", complete, large, err, record)
	}
}

func TestTurnClassificationAfterPartialPhysicalRestore(t *testing.T) {
	st, home, path := accountingFixture(t)
	ctx := context.Background()
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+accountingToken(100, 100)+accountingTurn("two")+accountingToken(200, 200))
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	correction := tokenLine("2026-09-08T01:01:00Z", usage(200, 20, 0, 0, 0, 200), usage(0, 20, 0, 0, 0, 0)) + "\n"
	appendAccounting(t, filepath.Join(filepath.Dir(path), "b.jsonl"), accountingMeta+accountingTurn("two")+accountingToken(200, 200)+correction)
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	summary, err := st.Summary(ctx, model.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Usage.Total != 300 || summary.Usage.CachedInput != 20 {
		t.Fatalf("restored turn correction: %+v", summary.Usage)
	}
}

func TestTurnResumeWithoutCopiedSnapshotsUsesSharedTurnProgress(t *testing.T) {
	st, home, path := accountingFixture(t)
	ctx := context.Background()
	appendAccounting(t, path, accountingMeta+accountingTurn("one")+accountingToken(100, 100)+accountingTurn("two")+accountingToken(200, 200))
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	// A restored file may start at a later snapshot without copying the earlier
	// 200-token snapshot whose event ID is already in the ledger.
	appendAccounting(t, filepath.Join(filepath.Dir(path), "b.jsonl"), accountingMeta+accountingTurn("two")+accountingToken(250, 50))
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 350)
	// The original physical file may subsequently catch up and append again.
	appendAccounting(t, path, accountingToken(275, 25))
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 375)
}

func TestUnchangedRolloutBackfillsRelationshipsWithoutChangingUsage(t *testing.T) {
	st, home, path := accountingFixture(t)
	ctx := context.Background()
	meta := `{"type":"session_meta","payload":{"id":"scope-test","source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent"}}},"forked_from_id":""}}` + "\n"
	appendAccounting(t, path, meta+accountingTurn("one")+accountingToken(100, 100))
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	// Simulate the relationship columns added to an already ingested database.
	db, err := sql.Open("sqlite", dbPath(t, st))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE sessions SET parent_session_id=''; DELETE FROM relationship_backfills`); err != nil {
		t.Fatal(err)
	}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	items, err := st.SessionRelationships(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if items["scope-test"].ParentSessionID != "parent" {
		t.Fatal("unchanged file did not backfill its explicit parent")
	}
	accountingTotal(t, st, 100)
}
