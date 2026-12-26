package usage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"

	"tokenusage/internal/fspath"
	"tokenusage/internal/fspath/heldtest"
	"tokenusage/internal/store"
)

func writeZstd(t *testing.T, path string, frames ...string) {
	t.Helper()
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	var data []byte
	for _, frame := range frames {
		data = encoder.EncodeAll([]byte(frame), data)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCompressedRolloutContinuesFromSavedOffset(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	plain := filepath.Join(home, "sessions", "2026", "rollout-a.jsonl")
	writeDiscoveryState(t, home, "a", plain)
	if err := os.MkdirAll(filepath.Dir(plain), 0o700); err != nil {
		t.Fatal(err)
	}
	scanned := `{"type":"session_meta","payload":{"id":"a"}}` + "\n" +
		tokenLine("2026-10-19T01:00:00Z", usage(8, 1, 0, 2, 0, 10), usage(8, 1, 0, 2, 0, 10)) + "\n" +
		tokenLine("2026-10-19T01:01:00Z", usage(20, 5, 0, 5, 0, 25), usage(12, 4, 0, 3, 0, 15)) + "\n"
	tail := tokenLine("2026-10-19T01:02:00Z", usage(30, 9, 0, 10, 0, 40), usage(10, 4, 0, 5, 0, 15)) + "\n"
	if err := os.WriteFile(plain, []byte(scanned), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scanner := &Scanner{Store: st}
	if first, err := scanner.Scan(ctx, []string{home}, false); err != nil || first.EventsInserted != 2 {
		t.Fatalf("first scan = %+v, %v", first, err)
	}

	// Codex appends the last turn while the tracker is stopped, then replaces
	// the rollout with a compressed copy. Two frames exercise the size walk.
	writeZstd(t, plain+".zst", scanned, tail)
	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	info, err := StatRollout(plain)
	if err != nil || info.Size() != int64(len(scanned+tail)) || !IsCompressedRollout(info) {
		t.Fatalf("compressed stat = %v, %v", info, err)
	}
	second, err := scanner.Scan(ctx, []string{home}, false)
	if err != nil || second.EventsInserted != 1 || second.Duplicates != 0 {
		t.Fatalf("compressed scan = %+v, %v", second, err)
	}
	if third, err := scanner.Scan(ctx, []string{home}, false); err != nil || third.EventsInserted != 0 || third.Records != 0 {
		t.Fatalf("unchanged compressed rollout was read again: %+v, %v", third, err)
	}
	warnings, err := st.Warnings(ctx, 10)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("warnings = %+v, %v", warnings, err)
	}
}

func TestPlainRolloutWinsOverCompressedCopy(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "rollout-b.jsonl")
	if err := os.WriteFile(plain, []byte("plain\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeZstd(t, plain+".zst", "compressed copy\n")
	if _, ok := logicalRolloutPath(plain + ".zst"); ok {
		t.Fatal("compressed copy listed while the plain rollout exists")
	}
	if info, err := StatRollout(plain); err != nil || IsCompressedRollout(info) {
		t.Fatalf("stat = %v, %v", info, err)
	}
}

// A rollout whose compressed copy is there but cannot be read for now is not
// gone: not to whoever looks for it, not to one that reads how it opens, and not
// to the scan, which counts it as neither missing nor moved.
func TestHeldCompressedRolloutIsNotGone(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	plain := filepath.Join(home, "sessions", "rollout-a.jsonl")
	writeDiscoveryRollout(t, plain, "a")
	content, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	// The state database names the folder it was in before.
	writeDiscoveryState(t, home, "a", filepath.Join(home, "sessions", "2026", "rollout-a.jsonl"))
	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	if opening, err := ReadRolloutOpening(ctx, plain); !errors.Is(err, os.ErrNotExist) || opening != (RolloutOpening{}) || !rolloutGone(plain) {
		t.Fatalf("a missing rollout: %+v, %v", opening, err)
	}
	writeZstd(t, plain+".zst", string(content))
	release := heldtest.Hold(t, plain+".zst")
	for name, look := range map[string]func() error{
		"stat":    func() error { _, err := StatRollout(plain); return err },
		"open":    func() error { _, err := openRollout(plain); return err },
		"opening": func() error { _, err := ReadRolloutOpening(ctx, plain); return err },
	} {
		if err := look(); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v; want that it cannot be read", name, err)
		}
	}
	if rolloutGone(plain) {
		t.Error("the held rollout counts as gone")
	}
	if found := DiscoverHome(ctx, home); found.Warning != "" || len(found.Paths) != 1 {
		t.Errorf("discovery = %+v", found)
	}
	release()
	if opening, err := ReadRolloutOpening(ctx, plain); err != nil || opening.Owner != "a" {
		t.Errorf("released: %+v, %v", opening, err)
	}
	if found := DiscoverHome(ctx, home); found.Warning != "" || found.Sessions[0].RolloutPath != plain {
		t.Errorf("released: %+v", found)
	}
}

// What keeps a copy from being looked at is told, too.
func TestCompressedRolloutThatCannotBeLookedAtIsNotGone(t *testing.T) {
	plain := filepath.Join(t.TempDir(), "rollout-a.jsonl")
	if err := os.Symlink(plain+".zst", plain+".zst"); err != nil {
		t.Skip("symbolic links are not allowed here")
	}
	if _, err := StatRollout(plain); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat = %v", err)
	}
	if _, err := openRollout(plain); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("open = %v", err)
	}
}

// Whatever listing a folder takes for a rollout can be read, also where names
// tell upper case from lower.
func TestCompressedRolloutInUpperCase(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "ROLLOUT-A.JSONL")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	writeZstd(t, path+".ZST", accountingMeta)
	paths := WalkRollouts(home)
	if len(paths) != 1 || paths[0] != path {
		t.Fatalf("rollouts = %v", paths)
	}
	if info, err := StatRollout(path); err != nil || info.Size() != int64(len(accountingMeta)) {
		t.Fatalf("stat = %v, %v", info, err)
	}
	if opening, err := ReadRolloutOpening(context.Background(), path); err != nil || opening.Owner != "scope-test" {
		t.Fatalf("opening = %+v, %v", opening, err)
	}
}

// Two compressed copies of one rollout are that rollout once.
func TestTwoCompressedCopiesAreOneRollout(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "rollout-a.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range fspath.CompressedSuffixes {
		writeZstd(t, path+suffix, accountingMeta)
	}
	if paths := WalkRollouts(home); len(paths) != 1 || paths[0] != path {
		t.Fatalf("rollouts = %v", paths)
	}
}

// A compressed rollout that is cut short, wherever, has no size: it is told as
// damaged rather than taken for the rollout read before.
func TestCompressedRolloutCutShortIsAnError(t *testing.T) {
	ctx := context.Background()
	st, home, plain := accountingFixture(t)
	content := accountingMeta
	for i := int64(1); i <= 200; i++ {
		content += accountingToken(100*i, 100)
	}
	if err := os.WriteFile(plain, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	scanResponses(t, st, home)
	accountingTotal(t, st, 20000)
	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	writeZstd(t, plain+".zst", content)
	whole, err := os.ReadFile(plain + ".zst")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := StatRollout(plain); err != nil || info.Size() != int64(len(content)) {
		t.Fatalf("whole: %v, %v", info, err)
	}
	for cut := range whole {
		copied := filepath.Join(t.TempDir(), "rollout-b.jsonl")
		if err := os.WriteFile(copied+".zst", whole[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		if info, err := StatRollout(copied); err == nil {
			t.Errorf("%d of %d bytes: size %d", cut, len(whole), info.Size())
		}
	}
	if err := os.WriteFile(plain+".zst", whole[:len(whole)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	summary, err := (&Scanner{Store: st}).Scan(ctx, []string{home}, false)
	if err != nil {
		t.Fatal(err)
	}
	if warnings, err := st.Warnings(ctx, 10); err != nil || len(warnings) == 0 {
		t.Errorf("a scan of half a file: %+v, warnings %+v, %v", summary, warnings, err)
	}
	accountingTotal(t, st, 20000)
	// Written in full, it is as before.
	if err := os.WriteFile(plain+".zst", whole, 0o600); err != nil {
		t.Fatal(err)
	}
	scanResponses(t, st, home)
	accountingTotal(t, st, 20000)
	if warnings, err := st.Warnings(ctx, 10); err != nil || len(warnings) != 0 {
		t.Errorf("written in full: warnings %+v, %v", warnings, err)
	}
}

// Codex's state database can name the compressed copy, and its old folder. The
// session is still the rollout's own, and stays archived once the database no
// longer tells of it.
func TestStateDatabaseNamesTheCompressedCopy(t *testing.T) {
	ctx := context.Background()
	for _, folder := range []string{"sessions", "archived_sessions"} {
		t.Run(folder, func(t *testing.T) {
			st, home, _ := accountingFixture(t)
			plain := filepath.Join(home, folder, "rollout-a.jsonl")
			if err := os.MkdirAll(filepath.Dir(plain), 0o700); err != nil {
				t.Fatal(err)
			}
			writeZstd(t, plain+".zst", accountingMeta+accountingToken(100, 100))
			db, err := sql.Open("sqlite", filepath.Join(home, "state_5.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE threads(id TEXT, rollout_path TEXT, title TEXT, archived INTEGER);
				INSERT INTO threads VALUES(?,?,'title',1)`, "scope-test", filepath.Join(home, "sessions", "rollout-a.jsonl.zst")); err != nil {
				t.Fatal(err)
			}
			check := func(when string, archived bool) {
				t.Helper()
				scanResponses(t, st, home)
				session, err := st.Session(ctx, "scope-test")
				if err != nil || session.RolloutPath != plain || session.Title != "title" || session.Archived != archived {
					t.Fatalf("%s: session %+v, %v", when, session, err)
				}
				if warnings, err := st.Warnings(ctx, 10); err != nil || len(warnings) != 0 {
					t.Fatalf("%s: warnings %+v, %v", when, warnings, err)
				}
			}
			check("first scan", true)
			if _, err := db.Exec(`DELETE FROM threads`); err != nil {
				t.Fatal(err)
			}
			writeZstd(t, plain+".zst", accountingMeta+accountingToken(100, 100)+accountingToken(130, 30))
			check("without the database", true)
			accountingTotal(t, st, 130)
			if _, err := db.Exec(`INSERT INTO threads VALUES(?,?,'title',0)`, "scope-test", plain+".zst"); err != nil {
				t.Fatal(err)
			}
			check("taken out of the archive", false)
		})
	}
}
