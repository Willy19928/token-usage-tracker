package usage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"tokenusage/internal/model"
)

// What a session's rollout tells of it stays while Codex's state database says
// otherwise: an idle scan changes nothing, and what earlier versions let the
// database replace is put right.
func TestIdleScansKeepWhatTheRolloutTellsOfItsSession(t *testing.T) {
	ctx := context.Background()
	st, home, path := accountingFixture(t)
	appendAccounting(t, path, `{"type":"session_meta","payload":{"id":"told","cwd":"C:\\p","originator":"Codex Desktop"}}`+"\n"+
		newerTurnContext("one", "gpt-6.3-astra")+accountingToken(100, 100))
	db, err := sql.Open("sqlite", filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE threads(id TEXT, rollout_path TEXT, cwd TEXT, title TEXT, model TEXT, source TEXT);
		INSERT INTO threads VALUES('told',?,'\\?\C:\p','title','gpt-6-astra','{"subagent":{"other":"guardian"}}'),
		('unread','','\\?\C:\q','other','gpt-6-astra','vscode')`, `\\?\`+path); err != nil {
		t.Fatal(err)
	}
	check := func(when string) uint64 {
		t.Helper()
		told, err := st.Session(ctx, "told")
		if err != nil {
			t.Fatal(err)
		}
		want := model.SessionInfo{SessionID: "told", RolloutPath: path, CodexHome: home, Title: "title", ProjectPath: "/p",
			Model: "gpt-6.3-astra", Source: "Codex Desktop", AgentType: "main"}
		if told != want {
			t.Fatalf("%s: session %+v\nwant %+v", when, told, want)
		}
		if unread, err := st.Session(ctx, "unread"); err != nil || unread.ProjectPath != `C:\q` || unread.Source != "vscode" {
			t.Fatalf("%s: session known from the database alone %+v, %v", when, unread, err)
		}
		revision, err := st.DataRevision(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return revision
	}
	scanResponses(t, st, home)
	before := check("first scan")
	for range 2 {
		scanResponses(t, st, home)
		if after := check("idle scan"); after != before {
			t.Fatalf("idle scan moved the revision from %d to %d", before, after)
		}
	}
	execLedger(t, st, `UPDATE sessions SET source='guardian',agent_type='guardian',model='gpt-6-astra',project_path='\\?\C:\p' WHERE session_id='told'`)
	if _, err := db.Exec(`DELETE FROM threads WHERE id='told'`); err != nil {
		t.Fatal(err)
	}
	scanResponses(t, st, home)
	check("scan after an earlier version")
}
