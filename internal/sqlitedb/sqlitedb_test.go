package sqlitedb

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestURI(t *testing.T) {
	got := uri(filepath.Join(t.TempDir(), "a b", "usage.sqlite"), "mode=ro")
	if !strings.HasPrefix(got, "file:///") || !strings.HasSuffix(got, "usage.sqlite?mode=ro") || !strings.Contains(got, "a%20b") {
		t.Fatalf("uri = %q", got)
	}
	if runtime.GOOS == "windows" {
		if got := uri(`\\server\share\usage.sqlite`, ""); got != "file:////server/share/usage.sqlite" {
			t.Fatalf("UNC uri = %q", got)
		}
		for path, want := range map[string]string{
			`\\?\C:\data\usage.sqlite`: "file:///C:/data/usage.sqlite", `\\?\UNC\server\share\usage.sqlite`: "file:////server/share/usage.sqlite",
		} {
			if got := uri(path, ""); got != want {
				t.Fatalf("uri of %s = %q", path, got)
			}
		}
	}
}

func TestDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "new folder", "test.sqlite")
	db, err := Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE meta(key TEXT PRIMARY KEY,value TEXT NOT NULL); CREATE TABLE times(at INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if value, err := Meta(ctx, db, "key"); value != "" || err != nil {
		t.Fatalf("missing setting = %q, %v", value, err)
	}
	failed := errors.New("failed")
	err = Tx(ctx, db, func(tx *sql.Tx) error {
		if err := SetMeta(ctx, tx, "key", "dropped"); err != nil {
			return err
		}
		return failed
	})
	if value, _ := Meta(ctx, db, "key"); !errors.Is(err, failed) || value != "" {
		t.Fatalf("a failed transaction kept %q, %v", value, err)
	}
	for _, value := range []string{"one", "two"} {
		if err := Tx(ctx, db, func(tx *sql.Tx) error { return SetMeta(ctx, tx, "key", value) }); err != nil {
			t.Fatal(err)
		}
		if got, err := Meta(ctx, db, "key"); got != value || err != nil {
			t.Fatalf("setting = %q, %v; want %q", got, err, value)
		}
	}
	if empty, err := Column[int64](ctx, db, `SELECT at FROM times`); empty == nil || len(empty) != 0 || err != nil {
		t.Fatalf("no rows = %v, %v", empty, err)
	}
	if _, err := db.Exec(`INSERT INTO times VALUES(0),(60)`); err != nil {
		t.Fatal(err)
	}
	times, err := Collect(ctx, db, func(rows *sql.Rows, at *time.Time) error { return rows.Scan(Unix(at)) }, `SELECT at FROM times ORDER BY at`)
	if err != nil || len(times) != 2 || !times[0].IsZero() || !times[1].Equal(time.Unix(60, 0)) {
		t.Fatalf("times = %v, %v", times, err)
	}
	if columns, err := Columns(ctx, db, "meta"); err != nil || !columns["key"] || !columns["value"] || len(columns) != 2 {
		t.Fatalf("columns = %v, %v", columns, err)
	}
	reader, err := OpenReadOnly(path, 2, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if found, err := Exists(ctx, reader, `SELECT 1 FROM times WHERE at=?`, 60); !found || err != nil {
		t.Fatalf("exists = %v, %v", found, err)
	}
	if err := SetMeta(ctx, reader, "key", "three"); err == nil {
		t.Fatal("a read-only database was written to")
	}
}

// A large transaction does not leave its write-ahead log at its size.
func TestWriteAheadLogIsCutDown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.sqlite")
	db, err := Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	size := func() int64 {
		info, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	if _, err := db.Exec(`CREATE TABLE data(value BLOB); WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<16)
		INSERT INTO data SELECT randomblob(1<<20) FROM n`); err != nil {
		t.Fatal(err)
	}
	if size() <= 2*keptWAL {
		t.Fatalf("fixture left %d bytes", size())
	}
	// A log an earlier version left that large is cut down on opening.
	left := filepath.Join(t.TempDir(), "left.sqlite")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(path + suffix)
		if err == nil {
			err = os.WriteFile(left+suffix, data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := Create(left)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if info, err := os.Stat(left + "-wal"); err != nil || info.Size() != 0 {
		t.Fatalf("the log left is %v, %v", info, err)
	}
	var rows int
	if err := reopened.QueryRow(`SELECT COUNT(*) FROM data`).Scan(&rows); err != nil || rows != 16 {
		t.Fatalf("rows = %d, %v", rows, err)
	}
	// The next transactions start the log over once it is in the database.
	for range 2 {
		if _, err := db.Exec(`INSERT INTO data VALUES('x')`); err != nil {
			t.Fatal(err)
		}
	}
	if size() > keptWAL {
		t.Fatalf("the log keeps %d bytes", size())
	}
}
