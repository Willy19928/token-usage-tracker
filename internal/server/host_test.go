package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"tokenusage/internal/store"
	"tokenusage/internal/usage"
)

// A page on another site can rebind its own name to 127.0.0.1 and then read
// the dashboard as same-origin; only the Host header still names that site.
func TestRequestsForAnotherHostAreRefused(t *testing.T) {
	data, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	srv := testServer(t, &Server{Store: data, Scanner: &usage.Scanner{Store: data}, Homes: func() ([]string, error) { return nil, nil }})
	handler := srv.Handler()
	for _, target := range []string{"/", "/healthz", "/api/v1/status", "/api/v1/export?format=json", "/api/v1/limits"} {
		for _, host := range []string{"rebind.example.test:43189", "rebind.example.test", "127.0.0.1.example.test:43189", "localhost.example.test", "0.0.0.0:43189", "[::ffff:7f00:1]:43189", ""} {
			r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:43189"+target, nil)
			r.Host = host
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusMisdirectedRequest {
				t.Errorf("%s with Host %q: %d", target, host, w.Code)
			}
		}
		for _, host := range []string{"127.0.0.1:43189", "127.0.0.1", "localhost:43189", "LocalHost", "[::1]:43189", "[::1]"} {
			r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:43189"+target, nil)
			r.Host = host
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code == http.StatusMisdirectedRequest || w.Code == http.StatusForbidden {
				t.Errorf("%s with Host %q refused: %d", target, host, w.Code)
			}
		}
	}
}
