package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/store"
	"tokenusage/internal/usage"
)

// An export that fails partway must not look like a complete file.
func TestFailedExportIsNotComplete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for index := range 3 {
		if _, err := st.InsertEvent(context.Background(), model.UsageEvent{
			ID: fmt.Sprint("event-", index), Timestamp: at.Add(time.Duration(index) * time.Minute), ObservedAt: at,
			SessionID: "session", Model: "gpt-5.4", Usage: model.TokenUsage{Input: 10, Total: 10},
			Provenance: model.ProvenanceSessionJSONL, Confidence: model.ConfidenceExact,
		}, "fixture.jsonl"); err != nil {
			t.Fatal(err)
		}
	}
	httpServer := httptest.NewServer(testServer(t, &Server{Store: st, Scanner: &usage.Scanner{Store: st}}).Handler())
	defer httpServer.Close()
	read := func(format string) ([]byte, error) {
		response, err := http.Get(httpServer.URL + "/api/v1/export?format=" + format)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		return io.ReadAll(response.Body)
	}
	for _, format := range []string{"json", "csv"} {
		if body, err := read(format); err != nil || !strings.Contains(string(body), "session") {
			t.Fatalf("%s export = %s, %v", format, body, err)
		}
	}
	// The oldest row, read last, cannot be read.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE usage_events SET observed_at='damaged' WHERE id='event-0'`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"json", "csv"} {
		if body, err := read(format); err == nil {
			t.Errorf("%s export of unreadable events ended normally: %s", format, body)
		}
	}
}

// A rebuild can take longer than an ordinary answer may; its result still
// reaches the page.
func TestRescanAnswersAfterTheWriteLimit(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const limit = 100 * time.Millisecond
	srv := testServer(t, &Server{Store: st, Scanner: &usage.Scanner{Store: st}, Homes: func() ([]string, error) {
		time.Sleep(3 * limit)
		return []string{filepath.Join(root, ".codex")}, nil
	}})
	httpServer := httptest.NewUnstartedServer(srv.Handler())
	httpServer.Config.WriteTimeout = limit
	httpServer.Start()
	defer httpServer.Close()
	response, err := http.Post(httpServer.URL+"/api/v1/rescan", "application/json", strings.NewReader(`{"rebuild":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var result usage.ScanResult
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("status %d, %v", response.StatusCode, err)
	}
}

// A ledger that cannot be read is named in the status and does not keep the
// others from being read.
func TestRescanGoesOnPastALedgerThatFails(t *testing.T) {
	srv, _ := ledgerTestServer(t)
	srv.Ledgers[0].Close()
	handler := srv.Handler()
	do := func(method, path, body string, out any) {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, "http://127.0.0.1/api/v1/"+path, strings.NewReader(body)))
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	var result usage.ScanResult
	do("POST", "rescan", `{"rebuild":false}`, &result)
	var status struct {
		Ledgers []ledgerStatus `json:"ledgers"`
	}
	do("GET", "status", "", &status)
	if len(status.Ledgers) != 2 || len(status.Ledgers[0].Problems) == 0 || len(status.Ledgers[1].Problems) != 0 {
		t.Fatalf("ledgers = %+v", status.Ledgers)
	}
}
