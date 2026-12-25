package usage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func sessionMeta(id string) string {
	return `{"type":"session_meta","payload":{"id":"` + id + `"}}` + "\n"
}

// touch gives a file another modification time.
func touch(t *testing.T, path string) {
	t.Helper()
	at := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// One file that needs a rebuild, or cannot be read, keeps what it counted; the
// files after it and the other homes go on being counted.
func TestFileThatCannotBeCountedDoesNotHoldBackTheOthers(t *testing.T) {
	ctx := context.Background()
	for _, broken := range []string{"cut", "unreadable"} {
		t.Run(broken, func(t *testing.T) {
			st, home, path := accountingFixture(t)
			dir := filepath.Dir(path)
			next, other := filepath.Join(dir, "b.jsonl"), filepath.Join(filepath.Dir(home), "other")
			if err := os.MkdirAll(filepath.Join(other, "sessions"), 0700); err != nil {
				t.Fatal(err)
			}
			third := filepath.Join(other, "sessions", "c.jsonl")
			appendAccounting(t, path, sessionMeta("one")+accountingToken(100, 100))
			appendAccounting(t, next, sessionMeta("two")+accountingToken(10, 10))
			appendAccounting(t, third, sessionMeta("three")+accountingToken(1, 1))
			scan, homes := &Scanner{Store: st}, []string{home, other}
			if _, err := scan.Scan(ctx, homes, false); err != nil {
				t.Fatal(err)
			}
			if broken == "cut" {
				if err := os.WriteFile(path, []byte(sessionMeta("one")), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(dir, "0.jsonl.zst"), []byte("no frame"), 0600); err != nil {
				t.Fatal(err)
			}
			appendAccounting(t, next, accountingToken(30, 20))
			appendAccounting(t, third, accountingToken(5, 4))
			_, err := scan.Scan(ctx, homes, false)
			if _, asked := isRebuildRequired(err); asked != (broken == "cut") {
				t.Fatalf("scan with a file that is %s: %v", broken, err)
			}
			accountingTotal(t, st, 100+30+5)
			state, err := st.Status(ctx)
			if err != nil || state.LastScan == nil {
				t.Fatalf("scan state not kept: %+v, %v", state, err)
			}
			warnings, err := st.Warnings(ctx, 10)
			if err != nil || len(warnings) != 1 {
				t.Fatalf("warnings=%+v, %v", warnings, err)
			}
		})
	}
}

// A rollout that Codex moves while its folder is scanned is no problem to note.
func TestFileMovedDuringTheScanIsNotAProblem(t *testing.T) {
	ctx := context.Background()
	st, _, path := accountingFixture(t)
	pass := scanPass{Scanner: &Scanner{Store: st}}
	_, missing := openRolloutAt(path, 0)
	pass.fail(ctx, path, missing)
	if warnings, err := st.Warnings(ctx, 10); err != nil || len(warnings) != 0 || pass.failed != nil {
		t.Fatalf("warnings=%+v failed=%v, %v", warnings, pass.failed, err)
	}
	// The same error for a file still in place is one.
	appendAccounting(t, path, accountingMeta)
	pass.fail(ctx, path, missing)
	if warnings, err := st.Warnings(ctx, 10); err != nil || len(warnings) != 1 || pass.failed == nil {
		t.Fatalf("warnings=%+v failed=%v, %v", warnings, pass.failed, err)
	}
}

// What kept a file from being read is settled once it was read where it moved.
func TestMovedFileTakesItsWarningsAlong(t *testing.T) {
	ctx := context.Background()
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingToken(100, 100))
	scan := &Scanner{Store: st}
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	if err := st.AddWarning(ctx, "rollout_scan", path, "in use"); err != nil {
		t.Fatal(err)
	}
	archiveRollout(t, path, newArchive(t, home), false)
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 100)
	if warnings, err := st.Warnings(ctx, 10); err != nil || len(warnings) != 0 {
		t.Fatalf("warnings=%+v, %v", warnings, err)
	}
}

// The metadata can name its thread by session_id alone.
func TestTimestampOnlyChangeOfAFileNamedBySessionID(t *testing.T) {
	ctx := context.Background()
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, `{"type":"session_meta","payload":{"session_id":"one"}}`+"\n"+accountingToken(100, 100))
	scan := &Scanner{Store: st}
	for range 2 {
		if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
			t.Fatal(err)
		}
		touch(t, path)
	}
	accountingTotal(t, st, 100)
}

// A new time alone is no rewrite, also while the last line is still being
// written: its start is not counted yet and is read once whole.
func TestTimestampOnlyChangeWithAnUnfinishedLineKeepsScanning(t *testing.T) {
	ctx := context.Background()
	st, home, path := accountingFixture(t)
	line := accountingToken(150, 50)
	appendAccounting(t, path, accountingMeta+accountingToken(100, 100)+line[:len(line)/2])
	scan := &Scanner{Store: st}
	for range 3 {
		if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
			t.Fatal(err)
		}
		touch(t, path)
	}
	accountingTotal(t, st, 100)
	appendAccounting(t, path, line[len(line)/2:])
	if _, err := scan.Scan(ctx, []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 150)
}

// The sessions folder can be a link, as when it was moved to another disk.
func TestLinkedSessionsFolderIsRead(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, accountingMeta+accountingToken(100, 100))
	moved, sessions := filepath.Join(t.TempDir(), "moved"), filepath.Join(home, "sessions")
	if err := os.Rename(sessions, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, sessions); err != nil {
		// Windows can require rights for a symlink, never for a junction.
		if runtime.GOOS != "windows" || exec.Command("cmd", "/c", "mklink", "/J", sessions, moved).Run() != nil {
			t.Skip(err)
		}
	}
	if paths := WalkRollouts(home); len(paths) != 1 || paths[0] != path {
		t.Fatalf("paths=%q", paths)
	}
	if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	accountingTotal(t, st, 100)
}

// A status line without usage among the history a fork copied leaves the
// counter the fork goes on from as it was.
func TestEmptyTokenCountInAForksHistoryKeepsItsBaseline(t *testing.T) {
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"child","forked_from_id":"parent"}}`+"\n"+
		tokenLine("2026-09-08T01:00:00Z", usage(100, 60, 0, 0, 0, 100), usage(100, 60, 0, 0, 0, 100))+"\n"+
		`{"timestamp":"2026-09-08T01:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{},"last_token_usage":{}}}}`+"\n"+
		sessionMeta("parent")+
		tokenLine("2026-09-08T02:00:00Z", usage(130, 80, 0, 0, 0, 130), usage(30, 20, 0, 0, 0, 30))+"\n")
	if _, err := (&Scanner{Store: st}).Scan(context.Background(), []string{home}, false); err != nil {
		t.Fatal(err)
	}
	events := listEvents(t, st)
	if len(events) != 1 || events[0].Usage.Total != 30 || events[0].Usage.CachedInput != 20 {
		t.Fatalf("events=%+v", events)
	}
}

// A turn without usage, read before the thread's first token count, does not
// make that count look like a restarted counter: a resumed file goes on from it.
func TestFirstCountReadAfterAnIdleTurnIsNotARestart(t *testing.T) {
	for _, inSteps := range []bool{false, true} {
		st, home, path := accountingFixture(t)
		appendAccounting(t, path, accountingMeta+startedLine("idle"))
		if inSteps {
			scanResponses(t, st, home)
		}
		appendAccounting(t, path, startedLine("first")+accountingToken(100, 100))
		appendAccounting(t, filepath.Join(filepath.Dir(path), "b.jsonl"), accountingMeta+startedLine("second")+accountingToken(150, 50))
		scanResponses(t, st, home)
		accountingTotal(t, st, 150)
	}
}

// A counter that restarted goes on in the next file of its thread, which can
// repeat where it was left before a request adds to it.
func TestResumedFileGoesOnWithARestartedCounter(t *testing.T) {
	for _, repeats := range []bool{false, true} {
		st, home, path := accountingFixture(t)
		appendAccounting(t, path, accountingMeta+startedLine("one")+accountingToken(1000, 1000)+
			startedLine("two")+accountingToken(100, 100)+accountingToken(130, 30))
		resumed := accountingMeta
		if repeats {
			resumed += startedLine("resume") + accountingToken(130, 30)
		}
		next := filepath.Join(filepath.Dir(path), "b.jsonl")
		appendAccounting(t, next, resumed+startedLine("three")+accountingToken(150, 20))
		scanResponses(t, st, home)
		accountingTotal(t, st, 1000+130+20)
		// A counter that restarts again is new usage.
		appendAccounting(t, filepath.Join(filepath.Dir(path), "c.jsonl"), accountingMeta+startedLine("four")+accountingToken(40, 40))
		scanResponses(t, st, home)
		accountingTotal(t, st, 1000+130+20+40)
	}
}
