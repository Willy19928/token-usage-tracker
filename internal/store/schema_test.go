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
		if st, err := OpenReadOnly(path); err == nil {
			st.Close()
			t.Fatalf("schema %d was opened to look at", version)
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

// Sessions and usage an earlier version saved with the paths as Codex writes
// them take their usual names.
func TestSessionPathsAreRepaired(t *testing.T) {
	path := legacyDatabase(t, schemaVersion)
	rows := map[string][4]string{
		"compressed": {`C:\home\rollout-a.jsonl.zst`, `\\?\C:\work`, `C:\home\rollout-a.jsonl`, `C:\work`},
		"share":      {`C:\home\rollout-b.jsonl`, `\\?\UNC\server\work`, `C:\home\rollout-b.jsonl`, `\\server\work`},
		"extended":   {`\\?\C:\home\rollout-c.jsonl.zst`, `\\?\c:\work`, `C:\home\rollout-c.jsonl`, `C:\work`},
		"shared":     {`\\?\UNC\server\home\rollout-d.jsonl`, `C:\work`, `\\server\home\rollout-d.jsonl`, `C:\work`},
	}
	db, err := sqlitedb.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for id, row := range rows {
		if _, err := db.Exec(`INSERT INTO sessions(session_id,rollout_path,project_path,archived) VALUES(?,?,?,1)`, id, row[0], row[1]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO usage_events(id,session_id,project_path,observed_at,machine_id,provenance,confidence)
			VALUES(?1,?1,?2,0,'machine','session_jsonl','exact')`, id, row[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for id, row := range rows {
			if got, err := st.Session(context.Background(), id); err != nil || got.RolloutPath != row[2] || got.ProjectPath != row[3] || !got.Archived {
				t.Fatalf("session %+v, %v", got, err)
			}
			var project string
			if err := st.db.QueryRow(`SELECT project_path FROM usage_events WHERE id=?`, id).Scan(&project); err != nil || project != row[3] {
				t.Fatalf("usage of %s in %q, %v", id, project, err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Each part of a session is told by the rollout written last that names it, and
// by one nothing was counted of only where no other does.
func TestSessionOriginsArePutTogether(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, cursor := range []FileCursor{
		{Path: "a1", SessionID: "a", Offset: 1, ModifiedNanos: 1, Source: "guardian", AgentType: "guardian", Model: "gpt-5.4", ProjectPath: "/old"},
		{Path: "a2", SessionID: "a", Offset: 1, ModifiedNanos: 2, ProjectPath: `\\?\C:\new`},
		{Path: "a3", SessionID: "a", ModifiedNanos: 3, Source: "vscode", ProjectPath: "/unread"},
		{Path: "b1", SessionID: "b", ModifiedNanos: 1, Source: "Codex Desktop", ProjectPath: `\\?\C:\fork`},
	} {
		if err := st.PutCursor(ctx, cursor); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a", "b", "c"} {
		if err := st.UpsertSession(ctx, model.SessionInfo{SessionID: id, Source: "vscode", Model: "gpt-6-astra", ProjectPath: "/state"}); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]model.SessionInfo{
		"a": {SessionID: "a", Source: "guardian", AgentType: "guardian", Model: "gpt-5.4", ProjectPath: `C:\new`},
		"b": {SessionID: "b", Source: "Codex Desktop", AgentType: "main", Model: "gpt-6-astra", ProjectPath: `C:\fork`},
		"c": {SessionID: "c", Source: "vscode", AgentType: "main", Model: "gpt-6-astra", ProjectPath: "/state"},
	}
	for range 2 {
		if _, err := st.SettleSessionOrigins(ctx); err != nil {
			t.Fatal(err)
		}
		for id := range want {
			if got, err := st.Session(ctx, id); err != nil || got != want[id] {
				t.Fatalf("session %+v, %v\nwant %+v", got, err, want[id])
			}
		}
	}
}

// What earlier versions recorded takes the current rules once: a project has
// one spelling of its drive letter, and Ultrafast is known where its tier was
// kept.
func TestEarlierRecordsAreRepaired(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tier := range []string{"ultrafast", "", "slow"} {
		event := model.UsageEvent{ID: "e" + tier, SessionID: "s", TurnID: "t" + tier, Timestamp: time.Now(), CodexHome: "home",
			Usage: model.TokenUsage{Input: 10, Total: 10}, Provenance: model.ProvenanceSessionJSONL}
		if _, err := st.InsertEvent(ctx, event, ""); err != nil {
			t.Fatal(err)
		}
		if err := st.PutTurnModes(ctx, []TurnMode{{Home: "home", SessionID: "s", TurnID: "t" + tier, Mode: model.ModeFromTier(tier, "jsonl_turn_context")}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range append(eachTable(`UPDATE $ SET service_mode='unknown'`, "usage_events", "turn_service_modes"),
		`UPDATE usage_events SET project_path='c:\work'`,
		`INSERT INTO sessions(session_id,project_path) VALUES('s','d:/work'),('unix','/c:/work'),('share','\\server\work')`,
		`DELETE FROM meta WHERE key IN ('project_paths','ultrafast_mode')`) {
		if _, err := st.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		if st, err = Open(path); err != nil {
			t.Fatal(err)
		}
		summary, err := st.Summary(ctx, model.Filter{Project: `c:\work`})
		if err != nil || summary.Usage.Total != 30 || summary.Modes.Ultrafast.Total != 10 || summary.Modes.Fast.Total != 10 || summary.Modes.Unknown.Total != 20 {
			t.Fatalf("summary %+v, %v", summary, err)
		}
		if values, err := st.Dimensions(ctx); err != nil || len(values.Projects) != 1 || values.Projects[0] != `C:\work` {
			t.Fatalf("projects %q, %v", values.Projects, err)
		}
		for id, want := range map[string]string{"s": "D:/work", "unix": "/c:/work", "share": `\\server\work`} {
			if got, err := st.Session(ctx, id); err != nil || got.ProjectPath != want {
				t.Fatalf("session %s: %+v, %v", id, got, err)
			}
		}
		var turns int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM turn_service_modes WHERE service_mode='ultrafast'`).Scan(&turns); err != nil || turns != 1 {
			t.Fatalf("%d turns, %v", turns, err)
		}
	}
	defer st.Close()
}
