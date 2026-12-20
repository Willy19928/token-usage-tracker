package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// With no usage, every list a page reads is empty, never null.
func TestEmptyListsAreNotNull(t *testing.T) {
	srv, _ := ledgerTestServer(t)
	handler := srv.Handler()
	for _, query := range []string{
		"timeseries?bucket=day", "timeseries?bucket=hour", "timeseries?bucket=day&provider=claude",
		"breakdown?dimension=model", "breakdown?dimension=model&provider=claude", "breakdown?dimension=model&provider=antigravity",
		"warnings", "sessions", "sessions?include_estimate=0", "session-estimates",
		"sessions?provider=antigravity&include_estimate=0", "session-estimates?provider=antigravity",
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/"+query, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body.String())
		}
		if body := w.Body.String(); strings.Contains(body, `"points":null`) || strings.Contains(body, `"items":null`) {
			t.Errorf("%s: %s", query, body)
		}
	}
}
