package usage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"tokenusage/internal/fspath"
	"tokenusage/internal/store"
)

// Codex archives a conversation by moving its rollout from sessions/ to
// archived_sessions/, compressed or not, and the conversation can go on in the
// moved file. These tests start from a ledger read before session points
// existed, so nothing but the file's own position keeps it from being read
// again.

type archiveMode struct {
	name     string
	compress bool
	tail     bool // the main file grows after the move
}

var archiveModes = []archiveMode{
	{name: "moved"},
	{name: "compressed", compress: true},
	{name: "moved then grown", tail: true},
	{name: "compressed then grown", compress: true, tail: true},
}

// archiveRollout moves a rollout into archive the way Codex does and returns
// the path the scanner tracks it by.
func archiveRollout(t *testing.T, from, archive string, compress bool) string {
	t.Helper()
	to := filepath.Join(archive, filepath.Base(from))
	if !compress {
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
		return to
	}
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	writeZstd(t, to+fspath.CompressedSuffixes[0], string(data))
	if err := os.Remove(from); err != nil {
		t.Fatal(err)
	}
	return to
}

func appendRollout(t *testing.T, path string, compressed bool, line string) {
	t.Helper()
	if !compressed {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
		return
	}
	reader, err := openRollout(path)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 0, 1<<16)
	buf := make([]byte, 1<<16)
	for {
		n, readErr := reader.Read(buf)
		data = append(data, buf[:n]...)
		if readErr != nil {
			break
		}
	}
	reader.Close()
	writeZstd(t, path+fspath.CompressedSuffixes[0], string(data), line+"\n")
}

func newArchive(t *testing.T, home string) string {
	t.Helper()
	archive := filepath.Join(home, "archived_sessions")
	if err := os.MkdirAll(archive, 0o700); err != nil {
		t.Fatal(err)
	}
	return archive
}

func sessionSegment(t *testing.T, st *store.Store) int64 {
	t.Helper()
	_, segment, _, err := st.GetSessionProgress(context.Background(), rollbackSession)
	if err != nil {
		t.Fatal(err)
	}
	return segment
}

// Every file of a forked conversation, an undo branch included, is moved
// after it was read; the main file may grow afterwards.
func TestArchivedRolloutsKeepTheirPosition(t *testing.T) {
	for _, mode := range archiveModes {
		t.Run(mode.name, func(t *testing.T) {
			files, want := rollbackScenario()
			home, dir, st := newRollbackHome(t)
			var paths []string
			for _, file := range files {
				paths = append(paths, writeRollout(t, dir, file, len(file.lines)))
			}
			scanOnce(t, st, home, false)
			checkOutcome(t, "before the move", outcome(t, st), want)
			segment := sessionSegment(t, st)
			forgetSessionPoints(t, st)

			archive := newArchive(t, home)
			var moved []string
			for _, path := range paths {
				moved = append(moved, archiveRollout(t, path, archive, mode.compress))
			}
			if mode.tail {
				// A request of 50 from the last state, 1210.
				appendRollout(t, moved[0], mode.compress, snapshot("2026-10-01T03:00:00Z", state(1260), state(1260).sub(state(1210))))
				want += 50
			}
			scanOnce(t, st, home, false)
			checkOutcome(t, "after the move", outcome(t, st), want)
			if got := sessionSegment(t, st); got != segment {
				t.Fatalf("segment = %d, want %d", got, segment)
			}
			for index, path := range paths {
				if _, found, err := st.GetCursor(context.Background(), path); err != nil || found {
					t.Fatalf("cursor left at the old path %s: %v %v", path, found, err)
				}
				if n := countRows(t, st, `sessions WHERE rollout_path='`+path+`'`); n != 0 {
					t.Fatalf("%d sessions left at the old path %s", n, path)
				}
				if cursor, found, err := st.GetCursor(context.Background(), moved[index]); err != nil || !found || cursor.Offset != cursor.Size {
					t.Fatalf("cursor at the new path %s: %+v %v %v", moved[index], cursor, found, err)
				}
			}
			scanOnce(t, st, home, false)
			checkOutcome(t, "rescan", outcome(t, st), want)
			scanOnce(t, st, home, true)
			checkOutcome(t, "rebuild", outcome(t, st), want)
		})
	}
}

// The main file is moved before the undo branches are written. Reading the
// first branch needs the main file's earlier states, found at its new path.
func TestUndoAfterArchiveReadsTheMovedFile(t *testing.T) {
	for _, compress := range []bool{false, true} {
		t.Run(map[bool]string{false: "moved", true: "compressed"}[compress], func(t *testing.T) {
			files, want := rollbackScenario()
			home, dir, st := newRollbackHome(t)
			main := writeRollout(t, dir, files[0], len(files[0].lines))
			scanOnce(t, st, home, false)
			forgetSessionPoints(t, st)
			archiveRollout(t, main, newArchive(t, home), compress)
			for _, file := range files[1:] {
				writeRollout(t, dir, file, len(file.lines))
			}
			scanOnce(t, st, home, false)
			checkOutcome(t, "undo after the move", outcome(t, st), want)
			scanOnce(t, st, home, true)
			checkOutcome(t, "rebuild", outcome(t, st), want)
		})
	}
}

// A conversation with no turn ids is moved: its events carry the segment in
// their identity, so reading it again would count it twice.
func TestArchivedConversationWithoutTurnsCountsOnce(t *testing.T) {
	for _, mode := range archiveModes {
		t.Run(mode.name, func(t *testing.T) {
			const session = "01a0dd00-0000-7000-8000-000000000003"
			file := rolloutFile{name: "rollout-2026-10-01T08-00-00-" + session + ".jsonl", lines: []string{
				`{"timestamp":"2026-10-01T00:00:00Z","type":"session_meta","payload":{"id":"` + session + `","cwd":"/p","originator":"codex_cli_rs"}}`,
				filler("2026-10-01T00:00:00Z"),
				snapshot("2026-10-01T00:00:01Z", state(100), state(100)),
				snapshot("2026-10-01T00:00:02Z", state(250), state(250).sub(state(100))),
				snapshot("2026-10-01T00:00:04Z", state(400), state(400).sub(state(250))),
			}}
			home, dir, st := newRollbackHome(t)
			path := writeRollout(t, dir, file, len(file.lines))
			scanOnce(t, st, home, false)
			forgetSessionPoints(t, st)
			moved := archiveRollout(t, path, newArchive(t, home), mode.compress)
			want := int64(400)
			if mode.tail {
				appendRollout(t, moved, mode.compress, snapshot("2026-10-01T00:00:05Z", state(460), state(460).sub(state(400))))
				want = 460
			}
			scanOnce(t, st, home, false)
			checkOutcome(t, "after the move", outcome(t, st), want)
			scanOnce(t, st, home, true)
			checkOutcome(t, "rebuild", outcome(t, st), want)
		})
	}
}

// A copy leaves the original in place: the copy is a file of its own whose
// content was already counted.
func TestCopiedRolloutIsNotAMove(t *testing.T) {
	files, want := rollbackScenario()
	home, dir, st := newRollbackHome(t)
	main := writeRollout(t, dir, files[0], len(files[0].lines))
	for _, file := range files[1:] {
		writeRollout(t, dir, file, len(file.lines))
	}
	scanOnce(t, st, home, false)
	data, err := os.ReadFile(main)
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(newArchive(t, home), filepath.Base(main))
	if err := os.WriteFile(copied, data, 0o600); err != nil {
		t.Fatal(err)
	}
	scanOnce(t, st, home, false)
	checkOutcome(t, "after the copy", outcome(t, st), want)
	for _, path := range []string{main, copied} {
		if _, found, err := st.GetCursor(context.Background(), path); err != nil || !found {
			t.Fatalf("cursor for %s: %v %v", path, found, err)
		}
	}
}
