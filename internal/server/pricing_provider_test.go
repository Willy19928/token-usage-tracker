package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"tokenusage/internal/ledger"
	"tokenusage/internal/pricing"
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
	return &Server{
		Store: data, Scanner: &usage.Scanner{Store: data}, Ledgers: []*ledger.Provider{claude, antigravity},
		Homes:                func() ([]string, error) { return nil, nil },
		LoadPricingOverrides: func() (map[string]pricing.Override, error) { return nil, nil },
		SavePricingOverrides: func(map[string]pricing.Override) error { return nil },
	}, path
}

// provider=all reports every source's pricing; without a provider the dialog
// gets Codex alone, and a saved rate must name one source.
func TestPricingProviderAllCoversEveryLedger(t *testing.T) {
	srv, _ := ledgerTestServer(t)
	handler := srv.Handler()
	get := func(query string) map[string]json.RawMessage {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/pricing"+query, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body.String())
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	var ledgers []ledger.PricingInfo
	if err := json.Unmarshal(get("?provider=all")["ledgers"], &ledgers); err != nil {
		t.Fatal(err)
	}
	if len(ledgers) != 2 || ledgers[0].Provider != ledger.ProviderClaude || ledgers[1].Provider != ledger.ProviderAntigravity {
		t.Fatalf("provider=all ledgers = %+v", ledgers)
	}
	if body := get(""); body["ledgers"] != nil || body["unpriced_models"] == nil {
		t.Fatalf("default pricing is not Codex alone: %v", body)
	}
	if body := get("?provider=claude"); string(body["provider"]) != `"claude"` {
		t.Fatalf("provider=claude = %v", body)
	}
	w := httptest.NewRecorder()
	request := httptest.NewRequest("PUT", "http://127.0.0.1/api/v1/pricing/overrides?provider=all", strings.NewReader(`{"overrides":{}}`))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(w, request)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "單一來源") {
		t.Fatalf("saving rates for all sources: %d %s", w.Code, w.Body.String())
	}
}

// Inside a snapshot the Codex revision is the snapshot's, not one committed
// after the snapshot began.
func TestRevisionInReadsTheSnapshot(t *testing.T) {
	ctx := context.Background()
	srv, path := ledgerTestServer(t)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	sel := selection{codex: true, ledgers: srv.Ledgers}
	err = srv.Store.ReadSnapshot(ctx, func(data *store.Store) error {
		before, err := srv.revisionIn(ctx, data, sel)
		if err != nil {
			return err
		}
		if _, err := raw.Exec(`UPDATE meta SET value=value+1 WHERE key='data_revision'`); err != nil {
			return err
		}
		inside, err := srv.revisionIn(ctx, data, sel)
		if err != nil {
			return err
		}
		outside, err := srv.combinedRevision(ctx, sel)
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
