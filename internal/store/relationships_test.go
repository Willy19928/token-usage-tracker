package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadStateRelationshipsUsesExplicitUnambiguousEdges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE threads(id TEXT PRIMARY KEY, rollout_path TEXT, source TEXT)`,
		`INSERT INTO threads VALUES('metadata','a.jsonl','{"subagent":{"thread_spawn":{"parent_thread_id":"explicit"}}}'),('edge','b.jsonl','cli'),('conflict','c.jsonl','cli'),('plain','d.jsonl','cli')`,
		`CREATE TABLE thread_spawn_edges(parent_thread_id TEXT, child_thread_id TEXT, status TEXT)`,
		`INSERT INTO thread_spawn_edges VALUES('fallback','metadata','complete'),('parent','edge','complete'),('a','conflict','complete'),('b','conflict','complete'),('a',NULL,'complete'),('a','','complete')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]string {
		t.Helper()
		items, err := ReadStateThreads(context.Background(), path, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		parents := map[string]string{}
		for _, item := range items {
			parents[item.SessionID] = item.ParentSessionID
		}
		return parents
	}
	parents := read()
	if parents["metadata"] != "explicit" || parents["edge"] != "parent" || parents["conflict"] != "" || parents["plain"] != "" {
		t.Fatalf("unexpected inferred relationships: %v", parents)
	}
	if _, err := db.Exec(`DROP TABLE thread_spawn_edges`); err != nil {
		t.Fatal(err)
	}
	parents = read()
	if parents["metadata"] != "explicit" || parents["edge"] != "" {
		t.Fatalf("legacy state schema fallback failed: %v", parents)
	}
}

// A rollout goes by one path however Codex's state database writes it.
func TestLogicalRollout(t *testing.T) {
	for path, want := range map[string]string{
		`C:\home\rollout-a.jsonl`:            `C:\home\rollout-a.jsonl`,
		`C:\home\rollout-a.jsonl.zst`:        `C:\home\rollout-a.jsonl`,
		`\\?\C:\home\Rollout-A.JSONL.ZST`:    `C:\home\Rollout-A.JSONL`,
		`\\?\UNC\server\rollout-a.jsonl.zst`: `\\server\rollout-a.jsonl`,
		`/home/me/rollout-a.jsonl.ZST`:       `/home/me/rollout-a.jsonl`,
		`/home/me/rollout-a.jsonl.Zst`:       `/home/me/rollout-a.jsonl.Zst`, // which the folders are not searched for either
		`/home/me/notes.zst`:                 `/home/me/notes.zst`,
	} {
		if got := logicalRollout(path); got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
}

// A conversation goes by the name people gave it: the one its thread has, or
// the last one the home's list of names tells, before the title Codex made.
func TestReadStateThreadsPrefersTheGivenName(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "state_5.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE threads(id TEXT PRIMARY KEY, rollout_path TEXT, title TEXT, name TEXT);
		INSERT INTO threads VALUES('named','a','made','given'),('listed','b','made',NULL),('blank','c','made','  '),('cleared','d','made',''),('listed-first','e','made',NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte("\ufeff"+`{"id":"listed-first","thread_name":"given"}
{"id":"named","thread_name":"older"}
{"id":"listed","thread_name":"first"}
{"id":"cleared","thread_name":"first"}
damaged
{"id":"listed","thread_name":"second"}
{"id":"cleared","thread_name":""}
{"id":"listed","thread_na`), 0o600); err != nil {
		t.Fatal(err)
	}
	items, err := ReadStateThreads(context.Background(), path, home)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if want := map[string]string{"named": "given", "listed": "second", "blank": "made", "cleared": "made", "listed-first": "given"}[item.SessionID]; item.Title != want {
			t.Errorf("%s is called %q, want %q", item.SessionID, item.Title, want)
		}
	}
}

// The database written last counts, in the home or its folder sqlite, whatever
// characters the home's name has. Folders are no databases.
func TestFindLatestStateDB(t *testing.T) {
	home := filepath.Join(t.TempDir(), "[work] home")
	if err := os.MkdirAll(filepath.Join(home, "state_9.sqlite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "sqlite"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Hour)
	write := func(name, content string, minutes int) string {
		t.Helper()
		path := filepath.Join(home, name)
		at := start.Add(time.Duration(minutes) * time.Minute)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		return path
	}
	expect := func(want string) {
		t.Helper()
		if got := FindLatestStateDB(home); got != want {
			t.Errorf("found %q, want %q", got, want)
		}
	}
	expect("")
	old := write("sqlite/state_5.sqlite", "x", 1)
	expect(old)
	current := write("state_5.sqlite", "x", 2)
	expect(current)
	// An empty log is only what opening the older copy left.
	write("sqlite/state_5.sqlite-wal", "", 3)
	expect(current)
	write("sqlite/state_5.sqlite-wal", "x", 3)
	expect(old)
	write("state_5.sqlite-wal", "x", 4)
	expect(current)
	write("state_6.sqlite.bak", "x", 9)
	expect(current)
}
