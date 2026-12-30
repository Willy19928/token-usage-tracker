package server

import (
	"net/http/httptest"
	"regexp"
	"testing"
)

// With no usage, every list a page reads is empty, never null.
func TestEmptyListsAreNotNull(t *testing.T) {
	srv, _ := ledgerTestServer(t)
	handler := srv.Handler()
	null := regexp.MustCompile(`"(\w+)":null`)
	for _, query := range []string{
		"status", "warnings", "dimensions", "dimensions?provider=claude", "cost-estimate", "pricing", "pricing?provider=claude",
		"timeseries?bucket=day", "timeseries?bucket=hour", "timeseries?bucket=day&provider=claude",
		"breakdown?dimension=model", "breakdown?dimension=model&provider=claude", "breakdown?dimension=model&provider=antigravity",
		"breakdown?dimension=project&provider=claude", "breakdown?dimension=thread&provider=antigravity",
		"breakdown?dimension=thread", "breakdown?dimension=thread&provider=codex",
		"sessions", "sessions?provider=antigravity", "session-estimates", "session-estimates?provider=antigravity", "session-tree",
		"limits?provider=codex", "limits?provider=claude&current_only=1", "limits/series",
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/"+query, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body.String())
		}
		for _, found := range null.FindAllStringSubmatch(w.Body.String(), -1) {
			// A chart of whole days has no hour window.
			if found[1] != "window" {
				t.Errorf("%s: %s is null", query, found[1])
			}
		}
	}
}
