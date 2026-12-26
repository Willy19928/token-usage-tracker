package limits

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// antigravityRig is a language server whose summary answers as reply says.
type antigravityRig struct {
	collector *AntigravityCollector
	now       time.Time
	status    int
	summary   string
	models    string
}

func newAntigravityRig(t *testing.T) *antigravityRig {
	t.Helper()
	r := &antigravityRig{now: time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC), status: http.StatusOK}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == antigravityStatusPath:
			fmt.Fprintf(w, `{"userStatus":{"email":"me@example.test","cascadeModelConfigData":{"clientModelConfigs":[%s]}}}`, r.models)
		case r.status != http.StatusOK:
			http.Error(w, "failed", r.status)
		default:
			fmt.Fprint(w, r.summary)
		}
	}))
	t.Cleanup(server.Close)
	gemini := t.TempDir()
	daemon := filepath.Join(AntigravityHome(gemini), "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"httpPort": server.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": "csrf"})
	if err := os.WriteFile(filepath.Join(daemon, "hub_1.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	r.collector = &AntigravityCollector{Store: openTestStore(t), GeminiHome: gemini, Now: func() time.Time { return r.now }}
	return r
}

// keys lists the limits recorded, each with its last percentage.
func (r *antigravityRig) keys(t *testing.T) string {
	t.Helper()
	windows, err := r.collector.Store.Windows(context.Background(), Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	out := ""
	for _, w := range windows {
		out += fmt.Sprintf("%s=%v ", w.Key, w.LastPercent)
	}
	return out
}

const (
	weeklySummary = `{"response":{"groups":[{"displayName":"Gemini Models","buckets":[
		{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.9,"resetTime":"2026-12-14T00:00:00Z"}]}]}}`
	argonModels = `{"label":"Gemini 4 Argon (XHigh)","modelId":"gemini-4-argon-xhigh","quotaInfo":{"remainingFraction":0.7,"resetTime":"2026-12-14T00:00:00Z"}},
		{"label":"Gemini 4 Argon (High)","modelId":"gemini-4-argon-high","quotaInfo":{"remainingFraction":0.7,"resetTime":"2026-12-14T00:00:00Z"}}`
)

// A summary that fails once is an error of that pass: the models' own quotas
// are the same limits, and would be recorded again under other names.
func TestAntigravityFailedSummaryRecordsNoModels(t *testing.T) {
	ctx := context.Background()
	r := newAntigravityRig(t)
	r.models, r.summary = argonModels, weeklySummary
	if err := r.collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	for _, failure := range []struct {
		status  int
		summary string
	}{
		{http.StatusInternalServerError, ""}, {http.StatusServiceUnavailable, ""}, {http.StatusOK, `{"response":{}}`},
		{http.StatusOK, `not json`}, {http.StatusOK, `{"response":{"groups":[{"buckets":[{"bucketId":"x","window":"monthly"}]}]}}`},
	} {
		r.now = r.now.Add(2 * time.Minute)
		r.status, r.summary = failure.status, failure.summary
		if err := r.collector.Collect(ctx); err == nil {
			t.Errorf("%+v was not reported", failure)
		}
		if got := r.keys(t); got != "gemini-weekly=10 " {
			t.Fatalf("after %+v: windows = %s", failure, got)
		}
	}
	latest, err := r.collector.Store.Latest(ctx, Antigravity, r.now)
	if err != nil || len(latest) != 1 || latest[0].LastPercent != 10 {
		t.Fatalf("latest = %+v, %v; want the last reading kept", latest, err)
	}
}

// Of several language servers, one that lags behind has used less of the same
// window. After an early reset it is the other way round: the copy that
// changed last is the one that knows, however often the others repeat theirs.
func TestAntigravityServersAfterAnEarlyReset(t *testing.T) {
	ctx := context.Background()
	st, gemini := openTestStore(t), t.TempDir()
	daemon := filepath.Join(AntigravityHome(gemini), "daemon")
	if err := os.MkdirAll(daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	used := map[string]int{}
	start := func(name string, percent int) {
		t.Helper()
		used[name] = percent
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == antigravityStatusPath {
				fmt.Fprint(w, `{"userStatus":{"email":"me@example.test"}}`)
				return
			}
			fmt.Fprintf(w, `{"response":{"groups":[{"buckets":[{"bucketId":"weekly","window":"weekly","remainingFraction":%v,"resetTime":"2026-12-14T00:00:00Z"}]}]}}`,
				float64(100-used[name])/100)
		}))
		t.Cleanup(server.Close)
		data, _ := json.Marshal(map[string]any{"httpPort": server.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": name})
		path := filepath.Join(daemon, "hub_"+name+".json")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now, now); err != nil {
			t.Fatal(err)
		}
	}
	collector := &AntigravityCollector{Store: st, GeminiHome: gemini, Now: func() time.Time { return now }}
	read := func(step string, want float64) {
		t.Helper()
		now = now.Add(2 * time.Minute)
		if err := collector.Collect(ctx); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		latest, err := st.Latest(ctx, Antigravity, now)
		if err != nil || len(latest) != 1 || latest[0].LastPercent != want {
			t.Fatalf("%s: latest = %+v, %v; want %v%%", step, latest, err, want)
		}
	}
	start("a", 2)
	start("b", 2)
	read("alike", 2)
	used["b"] = 12
	read("one lags behind", 12)
	read("and does not catch up", 12)
	used["b"] = 95
	read("used up elsewhere", 95)
	used["a"] = 5
	read("reset, and one knows", 5)
	read("the other repeats its own", 5)
	used["a"] = 6
	read("used after the reset", 6)
	used["b"] = 6
	read("both know", 6)
	used["a"], used["b"] = 90, 90
	read("used again", 90)
	start("c", 0)
	read("a server started after the next reset", 0)
	if err := os.Remove(filepath.Join(daemon, "hub_c.json")); err != nil {
		t.Fatal(err)
	}
	used["a"], used["b"] = 1, 1
	read("the server is gone", 1)
	if len(collector.said) != 2 {
		t.Errorf("still kept: %v", collector.said)
	}
}

// Only a language server without a summary, or one whose account never had
// any, is read per model; a model's variants share one limit.
func TestAntigravityWithoutASummaryReadsModels(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		status    int
		hadBefore bool
	}{{http.StatusNotFound, false}, {http.StatusNotImplemented, true}, {http.StatusInternalServerError, false}} {
		r := newAntigravityRig(t)
		r.models, r.summary = argonModels, weeklySummary
		want := "gemini-4-argon:10080=30 "
		if c.hadBefore {
			want = "gemini-4-argon:10080=30 gemini-weekly=10 "
			if err := r.collector.Collect(ctx); err != nil {
				t.Fatal(err)
			}
		}
		r.status = c.status
		if err := r.collector.Collect(ctx); err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		if got := r.keys(t); got != want {
			t.Errorf("%+v: windows = %s, want %s", c, got, want)
		}
		r.models = ""
		if err := r.collector.Collect(ctx); err == nil {
			t.Errorf("%+v: a pass that read nothing was a success", c)
		}
	}
}

// Opening the store once drops the per-model limits recorded while a quota
// summary was being read, with their readings. The ones from before there was
// a summary stay, and so do the summary's own that have since been regrouped.
func TestOpenDropsStandInsForTheSummary(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	ctx := context.Background()
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return start.Add(time.Duration(h) * time.Hour) }
	observe := func(account, key string, minutes int, percent float64, resets, at time.Time) {
		t.Helper()
		if err := st.Observe(ctx, Observation{Provider: Antigravity, Account: account, Key: key, WindowMinutes: minutes,
			UsedPercent: percent, ResetsAt: resets, ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	// An Antigravity without a summary, then one with it.
	observe("a", "gemini-4-argon:10080", 10080, 30, hour(100), hour(1))
	observe("a", "gemini-4-argon-xhigh:300", 300, 5, hour(8), hour(3))
	observe("a", "gemini-4-argon:300", 300, 5, hour(16), hour(12))
	observe("a", "gemini-4-argon-xhigh:300", 300, 6, hour(16), hour(12))
	for h := 20; h <= 40; h += 5 {
		observe("a", "gemini-weekly", 10080, float64(h), hour(150), hour(h))
		observe("a", "gemini-argon-wtu-weekly", 10080, float64(h), hour(140), hour(h))
	}
	// Two passes in between failed.
	for _, h := range []int{27, 33} {
		observe("a", "gemini-4-argon:10080", 10080, float64(h), hour(150), hour(h))
		observe("a", "claude-opus-5-5:300", 300, float64(h), hour(h+4), hour(h))
	}
	observe("a", "gpt-6:300", 300, 0, hour(38), hour(33))
	// Another account has no summary.
	observe("b", "gemini-4-argon:10080", 10080, 40, hour(150), hour(30))
	list := func(query string) string {
		t.Helper()
		var out []string
		rows, err := st.db.QueryContext(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var text string
			if err := rows.Scan(&text); err != nil {
				t.Fatal(err)
			}
			out = append(out, text)
		}
		return strings.Join(out, " ")
	}
	reopen := func() string {
		t.Helper()
		st.Close()
		if st, err = Open(dir); err != nil {
			t.Fatal(err)
		}
		return list(`SELECT account||'/'||limit_key||'@'||((resets_at-1793491200)/3600) FROM windows ORDER BY 1`) + "\n" +
			list(`SELECT account||'/'||limit_key||'@'||((resets_at-1793491200)/3600)||'x'||COUNT(*) FROM readings GROUP BY account,limit_key,resets_at ORDER BY 1`) + "\n" +
			list(`SELECT account||'/'||limit_key FROM latest ORDER BY 1`)
	}
	if _, err := st.db.Exec(`DELETE FROM meta WHERE key IN ('antigravity_xhigh_shared','antigravity_summary_stand_ins_dropped')`); err != nil {
		t.Fatal(err)
	}
	want := "a/gemini-4-argon:10080@100 a/gemini-4-argon:300@16 a/gemini-4-argon:300@8 a/gemini-argon-wtu-weekly@140 a/gemini-weekly@150 b/gemini-4-argon:10080@150\n" +
		"a/gemini-4-argon:10080@100x1 a/gemini-4-argon:300@16x1 a/gemini-4-argon:300@8x1 a/gemini-argon-wtu-weekly@140x5 a/gemini-weekly@150x5 b/gemini-4-argon:10080@150x1\n" +
		"a/gemini-4-argon:300 a/gemini-argon-wtu-weekly a/gemini-weekly b/gemini-4-argon:10080"
	for _, pass := range []string{"first", "second"} {
		if got := reopen(); got != want {
			t.Fatalf("after the %s opening:\n%s\nwant\n%s", pass, got, want)
		}
	}
}
