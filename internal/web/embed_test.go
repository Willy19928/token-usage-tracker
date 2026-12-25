package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestHandlerUsesContentVersionedAssets(t *testing.T) {
	server := httptest.NewServer(Handler())
	defer server.Close()

	response, err := http.Get(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := response.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("index cache control=%q", got)
	}
	text := string(body)
	// Every file the page asks for is named with the version of its content.
	if found := regexp.MustCompile(`(?:src|href)="/[^"]+\.\w+"`).FindString(text); found != "" {
		t.Fatalf("index names %s without its version", found)
	}
	for _, asset := range []string{"/styles.css?v=test", "/i18n.js?v=test", "/app.js?v=test", "/limits.js?v=test", "/pricing.js?v=test", "/updates.js?v=test", "/icon.svg?v=test", "/favicon-32.png?v=test", "/apple-touch-icon.png?v=test", "/manifest.json?v=test", "/icon-192.png", "/icon-512.png"} {
		assetResponse, err := http.Get(server.URL + asset)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, assetResponse.Body)
		assetResponse.Body.Close()
		if assetResponse.StatusCode != http.StatusOK {
			t.Fatalf("%s status=%d", asset, assetResponse.StatusCode)
		}
		if got := assetResponse.Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
			t.Fatalf("%s cache control=%q", asset, got)
		}
		if strings.Contains(asset, ".svg") && assetResponse.Header.Get("Content-Type") != "image/svg+xml" {
			t.Fatalf("%s is not served as SVG", asset)
		}
		if strings.Contains(asset, ".png") && assetResponse.Header.Get("Content-Type") != "image/png" {
			t.Fatalf("%s is not served as PNG", asset)
		}
	}
}
