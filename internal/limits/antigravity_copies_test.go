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
	"slices"
	"strings"
	"testing"
	"time"

	"tokenusage/internal/sqlitedb"
)

// antigravityServers are the language servers running for one account, each
// with its own copy of one weekly limit.
type antigravityServers struct {
	collector *AntigravityCollector
	daemon    string
	now       time.Time
	copies    map[string]*serverSays
}

// serverSays is a server's copy: its use, and how long after the others' it
// resets, or the bucket itself.
type serverSays struct {
	used   float64
	drift  time.Duration
	bucket string
	close  func()
}

func (s *serverSays) json() string {
	if s.bucket != "" {
		return s.bucket
	}
	return fmt.Sprintf(`{"bucketId":"weekly","window":"weekly","remainingFraction":%v,"resetTime":"%s"}`,
		(100-s.used)/100, weeklyReset.Add(s.drift).Format(time.RFC3339))
}

var weeklyReset = time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

func newAntigravityServers(t *testing.T) *antigravityServers {
	t.Helper()
	gemini := t.TempDir()
	r := &antigravityServers{now: time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC), copies: map[string]*serverSays{}, daemon: filepath.Join(AntigravityHome(gemini), "daemon")}
	if err := os.MkdirAll(r.daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	r.collector = &AntigravityCollector{Store: openTestStore(t), GeminiHome: gemini, Now: func() time.Time { return r.now }}
	return r
}

func (r *antigravityServers) file(name string) string {
	return filepath.Join(r.daemon, "hub_"+name+".json")
}

func (r *antigravityServers) start(t *testing.T, name string, says *serverSays) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == antigravityStatusPath {
			fmt.Fprint(w, `{"userStatus":{"email":"me@example.test"}}`)
			return
		}
		fmt.Fprintf(w, `{"response":{"groups":[{"buckets":[%s]}]}}`, says.json())
	}))
	t.Cleanup(server.Close)
	says.close = server.Close
	r.copies[name] = says
	data, _ := json.Marshal(map[string]any{"httpPort": server.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": name})
	if err := os.WriteFile(r.file(name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *antigravityServers) stop(t *testing.T, name string) {
	t.Helper()
	r.copies[name].close()
	delete(r.copies, name)
	if err := os.Remove(r.file(name)); err != nil {
		t.Fatal(err)
	}
}

// orders are the ways to ask three servers one after another. A fourth is asked
// last.
var orders = [][]string{{"a", "b", "c"}, {"a", "c", "b"}, {"b", "a", "c"}, {"b", "c", "a"}, {"c", "a", "b"}, {"c", "b", "a"}}

// read collects once, with the servers asked in the order given, and returns
// what the limit is at then.
func (r *antigravityServers) read(t *testing.T, order []string) float64 {
	t.Helper()
	ctx := context.Background()
	r.now = r.now.Add(2 * time.Minute)
	for name := range r.copies {
		at := r.now.Add(-time.Duration(slices.Index(order, name)+1) * time.Second)
		if !slices.Contains(order, name) {
			at = r.now.Add(-time.Minute)
		}
		if err := os.Chtimes(r.file(name), at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	latest, err := r.collector.Store.Latest(ctx, Antigravity, r.now)
	if err != nil || len(latest) != 1 {
		t.Fatalf("latest = %+v, %v", latest, err)
	}
	return latest[0].LastPercent
}

// peaks lists how far each window got, the oldest first.
func (r *antigravityServers) peaks(t *testing.T) string {
	t.Helper()
	rows, err := sqlitedb.Column[string](context.Background(), r.collector.Store.db, `SELECT CAST(ROUND(max_percent) AS INT) FROM windows ORDER BY started_at,first_seen`)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(rows, " ")
}

// Of several language servers, one that lags behind has used less of the same
// window. After an early reset it is the other way round, and what is read must
// not go back to a server that does not know of the reset yet, in whatever
// order they are asked and with the service started anew in between.
func TestAntigravityServersAfterAnEarlyReset(t *testing.T) {
	type says map[string]float64 // what the servers named say from then on
	const gone = -1
	type step struct {
		says says
		want float64
	}
	for name, c := range map[string]struct {
		steps []step
		peaks string
	}{
		"one lags behind": {[]step{{says{"a": 2, "b": 2}, 2}, {says{"b": 12}, 12}, {nil, 12}, {says{"b": 95}, 95}}, "95"},
		"both learn of the reset": {[]step{{says{"a": 2, "b": 95}, 95}, {says{"a": 95}, 95}, {says{"b": 5}, 5}, {nil, 5}, {says{"b": 6}, 6}, {says{"a": 6}, 6},
			{says{"a": 90, "b": 90}, 90}, {says{"c": 0}, 0}, {says{"a": 1, "b": 1, "c": gone}, 1}}, "95 90 1"},
		"each at a different height":      {[]step{{says{"a": 95, "b": 50, "c": 15}, 95}, {says{"b": 95}, 95}, {says{"c": 3}, 3}, {says{"b": 4}, 4}, {nil, 4}}, "95 4"},
		"used on past a fifth of the old": {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": 19}, 19}, {says{"b": 20}, 20}, {says{"b": 60}, 60}, {says{"a": 60}, 60}}, "95 60"},
		"a little given back":             {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 94.99}, 5}, {says{"a": 94.5}, 5}, {says{"b": 7}, 7}}, "95 7"},
		"a late rise":                     {[]step{{says{"a": 92, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 95}, 5}, {nil, 5}, {says{"a": 5}, 5}}, "95 5"},
		"a lot given back":                {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 83}, 5}, {says{"a": 71}, 5}, {says{"a": 5}, 5}}, "95 5"},
		"passed again":                    {[]step{{says{"a": 30, "b": 60}, 60}, {says{"b": 2}, 2}, {says{"b": 40}, 40}, {says{"a": 45}, 45}, {says{"b": 50}, 50}}, "60 50"},
		"started after the reset": {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": gone, "c": 5}, 5}, {says{"c": 8}, 8},
			{says{"c": gone, "d": 9}, 9}}, "95 9"},
		"the one that knows is gone":         {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": gone}, 5}, {nil, 5}, {says{"a": 6}, 6}}, "95 6"},
		"the one that read the most is gone": {[]step{{says{"a": 50, "b": 95}, 95}, {says{"b": gone}, 95}, {nil, 95}, {says{"a": 96}, 96}}, "96"},
		"given back after a start":           {[]step{{says{"a": 95}, 95}, {says{"a": gone, "b": 90}, 90}, {nil, 90}, {says{"b": 89.5}, 89.5}, {nil, 89.5}}, "95"},
		"gone once it passed the other":      {[]step{{says{"a": 30, "b": 60}, 60}, {says{"b": 2}, 2}, {says{"b": 40}, 40}, {says{"b": gone}, 40}, {nil, 40}, {says{"a": 45}, 45}}, "60 45"},
		"reset twice":                        {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": 80}, 80}, {says{"b": 3}, 3}, {says{"a": 4}, 4}}, "95 80 4"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for i, asked := range orders {
				// The service starting anew keeps only what is stored.
				restarted := i%2 == 1
				r := newAntigravityServers(t)
				for i, s := range c.steps {
					for server, used := range s.says {
						switch {
						case used == gone:
							r.stop(t, server)
						case r.copies[server] == nil:
							r.start(t, server, &serverSays{used: used})
						default:
							r.copies[server].used = used
						}
					}
					if restarted {
						r.collector = &AntigravityCollector{Store: r.collector.Store, GeminiHome: r.collector.GeminiHome, Now: r.collector.Now}
					}
					if got := r.read(t, asked); got < s.want-0.001 || got > s.want+0.001 {
						t.Fatalf("asked %v, restarted %v: step %d reads %v, want %v", asked, restarted, i, got, s.want)
					}
				}
				if got := r.peaks(t); got != c.peaks {
					t.Errorf("asked %v, restarted %v: windows got to %s, want %s", asked, restarted, got, c.peaks)
				}
				r.stopAll(t)
			}
		})
	}
}

func (r *antigravityServers) stopAll(t *testing.T) {
	t.Helper()
	for name := range r.copies {
		r.stop(t, name)
	}
}

// Resets that drift from server to server are one window's as long as each lies
// close to the next, however far the first is from the last.
func TestAntigravityServersWhoseResetsDrift(t *testing.T) {
	for _, order := range orders {
		r := newAntigravityServers(t)
		r.start(t, "a", &serverSays{used: 95})
		r.start(t, "b", &serverSays{used: 50, drift: 90 * time.Second})
		r.start(t, "c", &serverSays{used: 10, drift: 180 * time.Second})
		for range 2 {
			if got := r.read(t, order); got != 95 {
				t.Errorf("asked %v: reads %v, want 95", order, got)
			}
		}
		// One that already tells of the next window wins over all of them.
		r.copies["b"].used, r.copies["b"].drift = 1, 7*24*time.Hour
		r.now = weeklyReset.Add(time.Minute)
		if got := r.read(t, order); got != 1 {
			t.Errorf("asked %v: reads %v of the next window, want 1", order, got)
		}
		r.stopAll(t)
	}
}

// Each start of Antigravity is a server of another name. What those that are
// gone said is not kept, nor is anything of windows long over.
func TestAntigravityForgetsServersThatAreGone(t *testing.T) {
	r := newAntigravityServers(t)
	kept := func() (n int) {
		t.Helper()
		if _, err := sqlitedb.Row(context.Background(), r.collector.Store.db, []any{&n}, `SELECT COUNT(*) FROM antigravity_copies`); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i := range 6 {
		r.start(t, "a", &serverSays{used: float64(10 + i)})
		r.start(t, "b", &serverSays{used: float64(10 + i)})
		if got := r.read(t, []string{"a", "b"}); got != float64(10+i) {
			t.Fatalf("start %d reads %v", i, got)
		}
		if n := kept(); n > 3 {
			t.Errorf("start %d: %d copies kept, want the two servers' and the latest that is gone", i, n)
		}
		r.stopAll(t)
	}
	r.now = weeklyReset.Add(48 * time.Hour)
	r.start(t, "a", &serverSays{used: 1, drift: 7 * 24 * time.Hour})
	if got := r.read(t, []string{"a"}); got != 1 || kept() != 1 {
		t.Errorf("the next window reads %v with %d copies kept", got, kept())
	}
	r.stopAll(t)
}

// A disabled bucket reads nothing: whichever server is asked first, one that
// still reads the bucket wins over it.
func TestAntigravityDisabledBucketDoesNotHideAReading(t *testing.T) {
	for _, disabled := range []string{
		`{"bucketId":"weekly","window":"weekly","disabled":true}`,
		`{"bucketId":"weekly","window":"weekly","disabled":true,"resetTime":"2026-12-14T00:00:00Z"}`,
		`{"bucketId":"weekly","window":"weekly","disabled":true,"resetTime":"2026-12-21T00:00:00Z"}`,
	} {
		for _, order := range [][]string{{"reads", "off"}, {"off", "reads"}} {
			r := newAntigravityServers(t)
			r.start(t, "reads", &serverSays{used: 40})
			r.start(t, "off", &serverSays{bucket: disabled})
			for range 2 {
				if got := r.read(t, order); got != 40 {
					t.Errorf("asked %v, disabled %s: reads %v, want 40", order, disabled, got)
				}
			}
			r.stopAll(t)
		}
	}
}
