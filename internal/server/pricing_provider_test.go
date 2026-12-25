package server

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"tokenusage/internal/ledger"
	"tokenusage/internal/store"
	"tokenusage/internal/usage"
)

func ledgerTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	data, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { data.Close() })
	claude, err := ledger.OpenClaude(t.TempDir(), []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { claude.Close() })
	antigravity, err := ledger.OpenAntigravity(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { antigravity.Close() })
	return testServer(t, &Server{
		Store: data, Scanner: &usage.Scanner{Store: data}, Ledgers: []*ledger.Provider{claude, antigravity},
	}), path
}

// Prices are one source's at a time: without a provider the dialog gets Codex.
func TestPricingNamesOneSource(t *testing.T) {
	srv, _ := ledgerTestServer(t)
	handler := srv.Handler()
	do := func(method, path, body string) (int, string) {
		w := httptest.NewRecorder()
		request := httptest.NewRequest(method, "http://127.0.0.1/api/v1/pricing"+path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(w, request)
		return w.Code, w.Body.String()
	}
	if code, body := do("GET", "", ""); code != 200 || !strings.Contains(body, `"unpriced_models"`) {
		t.Fatalf("default pricing is not Codex's: %d %s", code, body)
	}
	if code, body := do("GET", "?provider=claude", ""); code != 200 || !strings.Contains(body, `"provider":"claude"`) {
		t.Fatalf("Claude pricing: %d %s", code, body)
	}
	for _, tc := range [][3]string{{"GET", "?provider=all", ""}, {"PUT", "/overrides?provider=all", `{"overrides":{}}`}} {
		if code, body := do(tc[0], tc[1], tc[2]); code != 400 || !strings.Contains(body, "單一來源") {
			t.Fatalf("%s for all sources: %d %s", tc[0], code, body)
		}
	}
}

// Inside a snapshot the Codex revision is the snapshot's, not one committed
// after the snapshot began.
func TestRevisionReadsTheSnapshot(t *testing.T) {
	ctx := context.Background()
	srv, path := ledgerTestServer(t)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	sel := selection{codex: true, ledgers: srv.Ledgers}
	err = srv.Store.ReadSnapshot(ctx, func(data *store.Store) error {
		before, err := srv.revision(ctx, data, sel)
		if err != nil {
			return err
		}
		if _, err := raw.Exec(`UPDATE meta SET value=value+1 WHERE key='data_revision'`); err != nil {
			return err
		}
		inside, err := srv.revision(ctx, data, sel)
		if err != nil {
			return err
		}
		outside, err := srv.revision(ctx, srv.Store, sel)
		if err != nil {
			return err
		}
		if inside != before || outside == before {
			t.Errorf("revision before %s, in snapshot %s, committed %s", before, inside, outside)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
