package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

// legacyDatabase makes a database of 1.0.0 with one event of a session.
func legacyDatabase(t *testing.T, version int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db, err := sqlitedb.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range append(baseSchema[:len(baseSchema):len(baseSchema)],
		fmt.Sprintf(`INSERT INTO meta VALUES('schema_version','%d')`, version),
		`INSERT INTO sessions(session_id,title) VALUES('session','title')`,
		`INSERT INTO usage_events(id,usage_at,local_date,local_hour,observed_at,machine_id,session_id,turn_id,
			input_tokens,output_tokens,total_tokens,provenance,confidence)
			VALUES('event',1767265200,'2026-01-01','2026-01-01T11',1767265200,'machine','session','turn',100,70,170,'session_jsonl','exact')`,
	) {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	return path
}

func TestDatabaseOfTheFirstReleaseIsUpgraded(t *testing.T) {
	ctx := context.Background()
	path := legacyDatabase(t, schemaVersion)
	// The second time finds nothing left to add.
	for range 2 {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		summary, err := st.Summary(ctx, model.Filter{Search: "title"})
		if err != nil || summary.GrandTotal != 170 || summary.Modes.Unknown.Total != 170 {
			t.Fatalf("summary=%+v err=%v", summary, err)
		}
		for _, bucket := range []string{"day", "hour"} {
			points, err := st.Timeseries(ctx, model.Filter{}, bucket)
			if err != nil || len(points) != 1 || points[0].Usage.Total != 170 {
				t.Fatalf("%s: points=%+v err=%v", bucket, points, err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDatabaseOfAnotherSchemaIsRefusedUnchanged(t *testing.T) {
	for _, version := range []int{schemaVersion - 1, schemaVersion + 1} {
		path := legacyDatabase(t, version)
		if st, err := Open(path); err == nil {
			st.Close()
			t.Fatalf("schema %d was opened", version)
		}
		db, err := sqlitedb.OpenReadOnly(path, 1, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		var kept, columns int
		err = db.QueryRow(`SELECT (SELECT value FROM meta WHERE key='schema_version'),
			(SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name='model_provider')`).Scan(&kept, &columns)
		db.Close()
		if err != nil || kept != version || columns != 0 {
			t.Fatalf("schema %d: kept=%d columns=%d err=%v", version, kept, columns, err)
		}
	}
}
