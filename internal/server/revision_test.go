package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"tokenusage/internal/ledger"
	"tokenusage/internal/store"
	"tokenusage/internal/usage"
)

// The dashboard reloads when the revision it polls changes. It decodes JSON
// the way JavaScript does, so a single Antigravity import must stay visible
// even when the Codex ledger has seen many writes.
func TestDashboardSeesOneAntigravityChangeAfterManyCodexWrites(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "usage.sqlite")
	data, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE meta SET value='100000' WHERE key='data_revision'`); err != nil {
		t.Fatal(err)
	}
	claude, err := ledger.OpenClaude(t.TempDir(), []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer claude.Close()
	antigravity, err := ledger.OpenAntigravity(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer antigravity.Close()
	srv := testServer(t, &Server{
		Store: data, Scanner: &usage.Scanner{Store: data}, Ledgers: []*ledger.Provider{claude, antigravity},
		Homes: func() ([]string, error) { return nil, nil },
	})
	handler := srv.Handler()
	// revisions returns data_revision of each endpoint as a browser sees it.
	revisions := func() []any {
		t.Helper()
		var out []any
		for _, target := range []string{"/api/v1/status", "/api/v1/sessions", "/api/v1/session-tree", "/api/v1/session-estimates"} {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1"+target, nil))
			if w.Code != 200 {
				t.Fatalf("%s: %d %s", target, w.Code, w.Body.String())
			}
			var body struct {
				Revision any `json:"data_revision"`
				Status   struct {
					Revision any `json:"data_revision"`
				} `json:"status"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Revision == nil {
				body.Revision = body.Status.Revision
			}
			out = append(out, body.Revision)
		}
		return out
	}
	before := revisions()
	for _, value := range before[1:] {
		if value != before[0] {
			t.Fatalf("endpoints disagree on the revision: %v", before)
		}
	}
	if err := antigravity.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	after := revisions()
	for i := range after {
		if after[i] == before[i] {
			t.Fatalf("endpoint %d did not show the Antigravity change: %v -> %v", i, before[i], after[i])
		}
	}
}
