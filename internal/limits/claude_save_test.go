package limits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// claudeTokenServer rotates refresh tokens the way the real endpoint does: a
// refresh token works once, and using it again is refused.
type claudeTokenServer struct {
	*httptest.Server
	refreshes int
	// onRefresh, when set, runs before a refresh is answered.
	onRefresh func()
}

func newClaudeTokenServer(t *testing.T) *claudeTokenServer {
	t.Helper()
	s := &claudeTokenServer{}
	used := map[string]bool{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			var body map[string]string
			data, _ := io.ReadAll(r.Body)
			json.Unmarshal(data, &body)
			if used[body["refresh_token"]] {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"invalid_grant","error_description":"refresh token `+body["refresh_token"]+` was revoked"}`)
				return
			}
			used[body["refresh_token"]] = true
			s.refreshes++
			if s.onRefresh != nil {
				s.onRefresh()
			}
			fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"refresh-%d","expires_in":28800}`, s.refreshes, s.refreshes)
		case "/usage":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer access-") {
				http.Error(w, "stale token", http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"five_hour":{"utilization":5,"resets_at":"2026-11-08T10:00:00Z"}}`)
		case "/profile":
			fmt.Fprint(w, `{"account":{"uuid":"u1","has_claude_pro":true}}`)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func writeClaudeLogin(t *testing.T, dir, refresh string, expires time.Time) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "access-for-" + refresh, "refreshToken": refresh, "expiresAt": expires.UnixMilli(), "subscriptionType": "pro"},
		"otherTool":     map[string]any{"keep": true},
	})
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func savedClaudeRefresh(t *testing.T, dir string) string {
	t.Helper()
	var saved struct {
		OAuth     map[string]any `json:"claudeAiOauth"`
		OtherTool map[string]any `json:"otherTool"`
	}
	data, err := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.OtherTool == nil || saved.OAuth["subscriptionType"] != "pro" {
		t.Fatalf("credentials = %s, %v", data, err)
	}
	refresh, _ := saved.OAuth["refreshToken"].(string)
	return refresh
}

// failCredentialWrites makes replacing the credentials file fail as it does
// while another program holds it open, and overwriting it too when inPlace.
func failCredentialWrites(t *testing.T, inPlace bool) (restore func()) {
	t.Helper()
	busy := errors.New("Access is denied.")
	previousReplace, previousOverwrite := replaceFile, overwriteFile
	replaceFile = func(path string, data []byte, mode os.FileMode) error {
		if filepath.Base(path) == ".credentials.json" {
			return busy
		}
		return previousReplace(path, data, mode)
	}
	if inPlace {
		overwriteFile = func(string, []byte) error { return busy }
	}
	restore = func() {
		replaceFile, overwriteFile = previousReplace, previousOverwrite
	}
	t.Cleanup(restore)
	return restore
}

func leftoverFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, entry := range entries {
		if entry.Name() != ".credentials.json" {
			out = append(out, entry.Name())
		}
	}
	return out
}

// The refresh revokes the old refresh token, so a credentials file that
// cannot be replaced must not lose the new login.
func TestClaudeRefreshSurvivesABusyCredentialsFile(t *testing.T) {
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	newCollector := func(t *testing.T, dir string, server *claudeTokenServer) *ClaudeCollector {
		return &ClaudeCollector{Store: openTestStore(t), ConfigDir: dir, Now: func() time.Time { return now },
			UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	}

	t.Run("overwritten in place", func(t *testing.T) {
		dir, server := t.TempDir(), newClaudeTokenServer(t)
		writeClaudeLogin(t, dir, "refresh-0", now.Add(time.Minute))
		failCredentialWrites(t, false)
		if err := newCollector(t, dir, server).Collect(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := savedClaudeRefresh(t, dir); got != "refresh-1" {
			t.Fatalf("saved refresh token = %q", got)
		}
		if left := leftoverFiles(t, dir); len(left) != 0 {
			t.Fatalf("files left beside the credentials: %v", left)
		}
	})

	t.Run("kept aside until the file is free", func(t *testing.T) {
		dir, server := t.TempDir(), newClaudeTokenServer(t)
		writeClaudeLogin(t, dir, "refresh-0", now.Add(time.Minute))
		restore := failCredentialWrites(t, true)
		collector := newCollector(t, dir, server)
		if err := collector.Collect(context.Background()); err != nil {
			t.Fatalf("collect while the file is busy: %v", err)
		}
		if got := savedClaudeRefresh(t, dir); got != "refresh-0" {
			t.Fatalf("busy file was changed: %q", got)
		}
		if left := leftoverFiles(t, dir); len(left) != 1 || left[0] != claudePendingName {
			t.Fatalf("files beside the credentials: %v", left)
		}
		// Still busy: the kept login is used, and the revoked token never is.
		if err := collector.Collect(context.Background()); err != nil || server.refreshes != 1 {
			t.Fatalf("second pass: %v, refreshes %d", err, server.refreshes)
		}
		restore()
		if err := collector.Collect(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := savedClaudeRefresh(t, dir); got != "refresh-1" || server.refreshes != 1 {
			t.Fatalf("saved refresh token = %q after %d refreshes", got, server.refreshes)
		}
		if left := leftoverFiles(t, dir); len(left) != 0 {
			t.Fatalf("files left beside the credentials: %v", left)
		}
	})

	// The kept login expires in turn, with the file still busy or freed while
	// the second refresh runs. Either way the second refresh is the login.
	for _, freed := range []bool{false, true} {
		t.Run(fmt.Sprintf("refreshed again, freed meanwhile %v", freed), func(t *testing.T) {
			dir, server := t.TempDir(), newClaudeTokenServer(t)
			writeClaudeLogin(t, dir, "refresh-0", now.Add(time.Minute))
			restore := failCredentialWrites(t, true)
			collector := newCollector(t, dir, server)
			at := now
			collector.Now = func() time.Time { return at }
			if token, err := collector.accessToken(context.Background(), ""); err != nil || token != "access-1" {
				t.Fatalf("first refresh = %q, %v", token, err)
			}
			if freed {
				server.onRefresh = restore
			}
			at = at.Add(8 * time.Hour)
			if token, err := collector.accessToken(context.Background(), ""); err != nil || token != "access-2" {
				t.Fatalf("second refresh = %q, %v", token, err)
			}
			if !freed {
				if left := leftoverFiles(t, dir); len(left) != 1 || left[0] != claudePendingName {
					t.Fatalf("files beside the credentials: %v", left)
				}
				restore()
			}
			at = at.Add(time.Hour)
			if token, err := collector.accessToken(context.Background(), ""); err != nil || token != "access-2" {
				t.Fatalf("saved login = %q, %v", token, err)
			}
			if got := savedClaudeRefresh(t, dir); got != "refresh-2" || server.refreshes != 2 {
				t.Fatalf("saved refresh token = %q after %d refreshes", got, server.refreshes)
			}
			if left := leftoverFiles(t, dir); len(left) != 0 {
				t.Fatalf("files left beside the credentials: %v", left)
			}
		})
	}

	t.Run("a newer login wins over the kept one", func(t *testing.T) {
		dir, server := t.TempDir(), newClaudeTokenServer(t)
		writeClaudeLogin(t, dir, "refresh-0", now.Add(time.Minute))
		restore := failCredentialWrites(t, true)
		collector := newCollector(t, dir, server)
		if err := collector.Collect(context.Background()); err != nil {
			t.Fatal(err)
		}
		restore()
		// The user signs in again before the kept login could be saved.
		writeClaudeLogin(t, dir, "signed-in-again", now.Add(6*time.Hour))
		if err := collector.Collect(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := savedClaudeRefresh(t, dir); got != "signed-in-again" {
			t.Fatalf("the newer login was overwritten: %q", got)
		}
		if left := leftoverFiles(t, dir); len(left) != 0 {
			t.Fatalf("files left beside the credentials: %v", left)
		}
	})
}

// A refused refresh names the OAuth error, never anything else of the reply.
func TestClaudeRefreshErrorNamesOnlyTheCode(t *testing.T) {
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	dir, server := t.TempDir(), newClaudeTokenServer(t)
	writeClaudeLogin(t, dir, "refresh-0", now.Add(time.Minute))
	collector := &ClaudeCollector{Store: openTestStore(t), ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	if _, err := collector.accessToken(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	// Put the used-up token back, as a lost save would have left it.
	writeClaudeLogin(t, dir, "refresh-0", now.Add(time.Minute))
	_, err := collector.accessToken(context.Background(), "")
	if err == nil || err.Error() != "claude token refresh: HTTP 400 (invalid_grant)" {
		t.Fatalf("error = %v", err)
	}
	for body, want := range map[string]string{
		`{"error":{"type":"invalid_request_error","message":"secret detail"}}`: "invalid_request_error",
		`{"error":"Bad Token abc"}`: "",
		`not json`:                  "",
	} {
		if got := oauthErrorCode([]byte(body)); got != want {
			t.Errorf("oauthErrorCode(%s) = %q, want %q", body, got, want)
		}
	}
}

// The account read for one login does not stand for it after another login's
// account came from the state file.
func TestClaudeFallbackAccountForgetsTheProfile(t *testing.T) {
	dir := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer first" {
			http.Error(w, "busy", http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"account":{"uuid":"u1"}}`)
	}))
	defer server.Close()
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"u2"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	collector := &ClaudeCollector{Store: openTestStore(t), ConfigDir: dir, Profile: server.URL}
	for _, step := range []struct{ token, account string }{{"first", "u1"}, {"second", "u2"}, {"first", "u1"}} {
		if _, err := collector.readAccount(context.Background(), step.token); err != nil || collector.account.ID != step.account {
			t.Fatalf("%s: account = %q, %v", step.token, collector.account.ID, err)
		}
	}
}

// Stopping while the login is refreshed waits for the new one to be saved:
// the server has already revoked the old refresh token.
func TestClaudeRefreshOutlivesStopping(t *testing.T) {
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	writeClaudeLogin(t, dir, "old", now.Add(time.Minute))
	server := newClaudeTokenServer(t)
	ctx, stop := context.WithCancel(context.Background())
	server.onRefresh = func() {
		stop()
		time.Sleep(50 * time.Millisecond)
	}
	collector := &ClaudeCollector{Store: openTestStore(t), ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	if err := collector.Collect(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped error = %v", err)
	}
	if got := savedClaudeRefresh(t, dir); got != "refresh-1" {
		t.Fatalf("saved refresh token = %q, want the new one", got)
	}
	// Once stopped, no refresh is begun.
	writeClaudeLogin(t, dir, "older", now.Add(time.Minute))
	if err := collector.Collect(ctx); !errors.Is(err, context.Canceled) || server.refreshes != 1 {
		t.Fatalf("error = %v after %d refreshes", err, server.refreshes)
	}
}

// Claude turned off during a pass is off once the pass ends.
func TestClaudeTurnedOffDuringAPassStaysOff(t *testing.T) {
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	writeClaudeLogin(t, dir, "old", now.Add(time.Minute))
	server := newClaudeTokenServer(t)
	var off atomic.Bool
	m := &Manager{ClaudeEnabled: func() bool { return !off.Load() }}
	m.Claude = &ClaudeCollector{Store: openTestStore(t), ConfigDir: dir, Now: func() time.Time { return now },
		UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
	server.onRefresh = func() {
		off.Store(true)
		m.Collect(context.Background(), Claude)
	}
	m.Collect(context.Background(), Claude)
	if got := m.Status(Claude).State; got != StateDisabled {
		t.Fatalf("state = %s", got)
	}
}
