package limits

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A limit of the account stays in the current view while none of its windows
// runs: at 0% and with no reset, from its last reset, due or early, or from the
// first time it was named, until it is used again. One the endpoint tells
// nothing of for now keeps its last reading, also past its reset.
func TestClaudeLimitStaysCurrentWithoutAWindow(t *testing.T) {
	ctx := context.Background()
	at := func(hour, minute int) time.Time { return time.Date(2026, 11, 8, hour, minute, 0, 0, time.UTC) }
	const unused, untold = `{"utilization":0,"resets_at":null}`, `{"utilization":null,"resets_at":null}`
	const blank, left = `{"utilization":0,"resets_at":""}`, `null`
	used := func(percent int, resets string) string {
		return fmt.Sprintf(`{"utilization":%d,"resets_at":"2026-11-08T%s:00Z"}`, percent, resets)
	}
	type poll struct {
		at        time.Time
		fiveHour  string
		percent   float64
		resets    time.Time
		untilThen time.Time // the view is looked at again then
	}
	for name, c := range map[string]struct {
		polls   []poll
		windows string
	}{
		"reset when due": {[]poll{
			{at(9, 59), used(40, "10:00"), 40, at(10, 0), at(9, 59)},
			{at(10, 5), unused, 0, time.Time{}, at(10, 9)},
			{at(10, 10), unused, 0, time.Time{}, at(10, 14)},
			{at(13, 0), unused, 0, time.Time{}, at(13, 4)},
			{at(13, 5), used(3, "18:05"), 3, at(18, 5), at(13, 9)},
		}, "10:00 40 -, 18:05 3 -"},
		"reset early": {[]poll{
			{at(6, 55), used(40, "10:00"), 40, at(10, 0), at(6, 59)},
			{at(7, 0), unused, 0, time.Time{}, at(7, 4)},
			{at(7, 5), unused, 0, time.Time{}, at(7, 9)},
			{at(10, 1), unused, 0, time.Time{}, at(10, 4)},
			{at(10, 10), unused, 0, time.Time{}, at(10, 14)},
		}, "10:00 40 07:00"},
		"never used": {[]poll{
			{at(7, 0), unused, 0, time.Time{}, at(7, 4)},
			{at(7, 5), unused, 0, time.Time{}, at(7, 9)},
			{at(7, 10), used(1, "12:10"), 1, at(12, 10), at(7, 14)},
		}, "12:10 1 -"},
		"nothing told": {[]poll{
			{at(9, 0), used(35, "10:00"), 35, at(10, 0), at(9, 4)},
			{at(9, 55), untold, 35, at(10, 0), at(9, 59)},
			{at(9, 59), untold, 0, at(10, 0), at(10, 4)},
			{at(10, 5), untold, 0, at(10, 0), at(10, 9)},
			{at(12, 0), untold, 0, at(10, 0), at(12, 4)},
			{at(12, 5), unused, 0, time.Time{}, at(12, 9)},
		}, "10:00 35 -"},
		"a blank reset": {[]poll{
			{at(6, 55), used(40, "10:00"), 40, at(10, 0), at(6, 59)},
			{at(7, 0), blank, 0, time.Time{}, at(7, 4)},
		}, "10:00 40 07:00"},
		// Missing from one reading, it is not in the view until it is back.
		"reset early while missing": {[]poll{
			{at(6, 55), used(40, "10:00"), 40, at(10, 0), at(6, 59)},
			{at(7, 0), left, -1, time.Time{}, at(7, 4)},
			{at(7, 5), unused, 0, time.Time{}, at(7, 9)},
			{at(7, 10), used(2, "12:10"), 2, at(12, 10), at(7, 14)},
		}, "10:00 40 07:05, 12:10 2 -"},
	} {
		t.Run(name, func(t *testing.T) {
			st, dir := openTestStore(t), t.TempDir()
			var now time.Time
			var reply string
			data, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": "a", "refreshToken": "r", "expiresAt": at(23, 0).UnixMilli()}})
			if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/profile" {
					fmt.Fprint(w, `{"account":{"uuid":"u1","has_claude_max":true}}`)
					return
				}
				fmt.Fprint(w, reply)
			}))
			defer server.Close()
			collector := &ClaudeCollector{Store: st, ConfigDir: dir, Now: func() time.Time { return now },
				UsageURL: server.URL + "/usage", TokenURL: server.URL + "/token", Profile: server.URL + "/profile"}
			current := func() map[string]Window {
				t.Helper()
				latest, err := st.Latest(ctx, Claude, now)
				if err != nil {
					t.Fatal(err)
				}
				out := map[string]Window{}
				for _, w := range latest {
					out[w.Key] = w
				}
				return out
			}
			for _, p := range c.polls {
				reply = `{"five_hour":` + p.fiveHour + `,"seven_day":{"utilization":83,"resets_at":"2026-11-14T07:00:00Z"}}`
				now = p.at
				if err := collector.Collect(ctx); err != nil {
					t.Fatal(err)
				}
				now = p.untilThen
				if w, ok := current()["five_hour"]; p.percent < 0 && !ok {
					continue
				} else if !ok || w.LastPercent != p.percent || !w.ResetsAt.Equal(p.resets) {
					t.Fatalf("read at %s, looked at %s: %v %+v; want %v resetting at %v", p.at.Format("15:04"), now.Format("15:04"), ok, w, p.percent, p.resets)
				}
			}
			windows, err := st.Windows(ctx, Claude)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for i := len(windows) - 1; i >= 0; i-- {
				if w := windows[i]; w.Key == "five_hour" {
					ended := "-"
					if !w.EndedAt.IsZero() {
						ended = w.EndedAt.Format("15:04")
					}
					if got != "" {
						got += ", "
					}
					got += fmt.Sprintf("%s %v %s", w.ResetsAt.Format("15:04"), w.MaxPercent, ended)
				}
			}
			if got != c.windows {
				t.Errorf("windows = %s; want %s", got, c.windows)
			}
			// A limit the account no longer has goes at once.
			reply = `{"five_hour":null,"seven_day":{"utilization":83,"resets_at":"2026-11-14T07:00:00Z"}}`
			now = now.Add(time.Minute)
			if err := collector.Collect(ctx); err != nil {
				t.Fatal(err)
			}
			if _, ok := current()["five_hour"]; ok {
				t.Error("a limit the account no longer has is still current")
			}
		})
	}
}
