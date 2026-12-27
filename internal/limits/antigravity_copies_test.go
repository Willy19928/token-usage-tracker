package limits

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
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
	ports     map[int]string // the server at each port
}

// serverSays is a server's copy: its use, and how long after the others' it
// resets, or the bucket itself.
type serverSays struct {
	used   float64
	drift  time.Duration
	bucket string
	// email is the account signed in, or "" for the usual one.
	email string
	// fails is the method it answers with an error, if any, and breaks how its
	// connections end before an answer, if they do.
	fails  string
	breaks string
}

const (
	noAnswer   = "before the answer"
	halfAnswer = "within the answer"
)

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
	r := &antigravityServers{now: time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC), copies: map[string]*serverSays{}, ports: map[int]string{},
		daemon: filepath.Join(AntigravityHome(gemini), "daemon")}
	if err := os.MkdirAll(r.daemon, 0o700); err != nil {
		t.Fatal(err)
	}
	r.collector = &AntigravityCollector{Store: openTestStore(t), GeminiHome: gemini, Client: &http.Client{Transport: r}, Now: func() time.Time { return r.now }}
	return r
}

func (r *antigravityServers) file(name string) string {
	return filepath.Join(r.daemon, "hub_"+name+".json")
}

// RoundTrip answers a request as the server at its port does. The many servers of
// these tests use no real ports, of which Windows would run out.
func (r *antigravityServers) RoundTrip(req *http.Request) (*http.Response, error) {
	port, _ := strconv.Atoi(req.URL.Port())
	name := r.ports[port]
	says := r.copies[name]
	if says == nil {
		return nil, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	}
	w := httptest.NewRecorder()
	switch {
	case says.breaks == noAnswer:
		return nil, &net.OpError{Op: "read", Err: syscall.ECONNRESET}
	case says.breaks == halfAnswer:
		res := w.Result()
		res.Body = io.NopCloser(io.MultiReader(strings.NewReader("{"), iotest.ErrReader(io.ErrUnexpectedEOF)))
		return res, nil
	case req.Header.Get("X-Codeium-Csrf-Token") != name:
		http.Error(w, "not this server's token", http.StatusForbidden)
	case req.URL.Path == says.fails:
		http.Error(w, "failed", http.StatusInternalServerError)
	case req.URL.Path == antigravityStatusPath:
		fmt.Fprintf(w, `{"userStatus":{"email":%q}}`, cmp.Or(says.email, "me@example.test"))
	default:
		fmt.Fprintf(w, `{"response":{"groups":[{"buckets":[%s]}]}}`, says.json())
	}
	return w.Result(), nil
}

func (r *antigravityServers) start(t *testing.T, name string, says *serverSays) {
	t.Helper()
	port := 1024 + len(r.ports)
	r.copies[name], r.ports[port] = says, name
	r.write(t, name, port, name)
}

// write leaves the discovery file of a server at port that takes token.
func (r *antigravityServers) write(t *testing.T, name string, port int, token string) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"httpPort": port, "csrfToken": token})
	if err := os.WriteFile(r.file(name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// crash ends a server that leaves its discovery file behind.
func (r *antigravityServers) crash(name string) {
	delete(r.copies, name)
}

// kept counts what is stored of what servers said.
func (r *antigravityServers) kept(t *testing.T) (n int) {
	t.Helper()
	if _, err := sqlitedb.Row(context.Background(), r.collector.Store.db, []any{&n}, `SELECT COUNT(*) FROM antigravity_copies`); err != nil {
		t.Fatal(err)
	}
	return n
}

func (r *antigravityServers) stop(t *testing.T, name string) {
	t.Helper()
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
	const gone, failing = -1, -2 // failing tells no summary until it says something again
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
		"the one that knows is gone":                    {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": gone}, 5}, {nil, 5}, {says{"a": 6}, 6}}, "95 6"},
		"the one that read the most is gone":            {[]step{{says{"a": 50, "b": 95}, 95}, {says{"b": gone}, 95}, {nil, 95}, {says{"a": 96}, 96}}, "96"},
		"given back after a start":                      {[]step{{says{"a": 95}, 95}, {says{"a": gone, "b": 90}, 90}, {nil, 90}, {says{"b": 89.5}, 89.5}, {nil, 89.5}}, "95"},
		"gone once it passed the other":                 {[]step{{says{"a": 30, "b": 60}, 60}, {says{"b": 2}, 2}, {says{"b": 40}, 40}, {says{"b": gone}, 40}, {nil, 40}, {says{"a": 45}, 45}}, "60 45"},
		"reset twice":                                   {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": 80}, 80}, {says{"b": 3}, 3}, {says{"a": 4}, 4}}, "95 80 4"},
		"one that lags behind grows":                    {[]step{{says{"a": 10, "b": 95}, 95}, {says{"a": 12, "b": 96}, 96}, {says{"b": 98}, 98}}, "98"},
		"one that lags behind goes up and down":         {[]step{{says{"a": 15, "b": 95}, 95}, {says{"a": 14}, 95}, {says{"a": 15}, 95}, {says{"a": 14.5}, 95}, {says{"a": 16}, 95}}, "95"},
		"told after more use, the other gone":           {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 20, "b": gone}, 20}, {says{"a": 40}, 40}, {says{"a": 80}, 80}, {says{"a": 100}, 100}}, "95 100"},
		"told after more use, the other idle":           {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 20}, 20}, {says{"a": 40}, 40}, {says{"a": 80}, 80}, {says{"a": 100}, 100}}, "95 100"},
		"told after most of the new use":                {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 60}, 5}, {says{"a": 47}, 47}, {says{"a": 100}, 100}}, "95 100"},
		"used on too close to tell, the other gone":     {[]step{{says{"a": 10, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 8, "b": gone}, 5}, {says{"a": 12}, 5}, {says{"a": 4}, 5}, {says{"a": 60}, 60}}, "95 60"},
		"an old reading late":                           {[]step{{says{"a": 2, "b": 95}, 95}, {says{"b": 5}, 5}, {nil, 5}, {says{"a": 95}, 5}, {says{"b": 7}, 7}, {says{"a": 7}, 7}}, "95 7"},
		"grows after some is given back":                {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 83}, 5}, {says{"a": 84}, 5}, {says{"a": 6, "b": 6}, 6}}, "95 6"},
		"a late rise, the other gone":                   {[]step{{says{"a": 92, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 95, "b": gone}, 5}, {says{"a": 6}, 6}}, "95 6"},
		"reset after some is given back":                {[]step{{says{"a": 95, "b": 95}, 95}, {says{"a": 83}, 95}, {says{"a": 17}, 17}, {says{"a": 18}, 18}, {says{"b": 19}, 19}}, "95 19"},
		"used on too close to tell":                     {[]step{{says{"a": 8, "b": 95}, 95}, {says{"b": 3}, 3}, {nil, 3}, {says{"a": 6}, 3}, {says{"a": 30}, 3}, {says{"b": 31}, 31}, {says{"a": 32}, 32}}, "95 32"},
		"unused in the window before":                   {[]step{{says{"a": 0, "b": 95}, 95}, {says{"b": 5}, 5}, {nil, 5}, {says{"a": 95}, 5}, {says{"b": 7}, 7}, {says{"a": 7}, 7}}, "95 7"},
		"rises to where it was left by a change":        {[]step{{says{"a": 95, "b": 95}, 95}, {says{"a": 45}, 95}, {says{"b": 5}, 5}, {nil, 5}, {says{"b": 6}, 6}, {says{"a": 6}, 6}}, "95 6"},
		"grows after a change":                          {[]step{{says{"a": 95, "b": 95}, 95}, {says{"a": 45}, 95}, {says{"b": 5}, 5}, {says{"a": 46}, 5}, {says{"b": 6}, 6}, {says{"a": 6}, 6}}, "95 6"},
		"a little given back after a change":            {[]step{{says{"a": 95, "b": 95}, 95}, {says{"a": 45}, 95}, {says{"b": 5}, 5}, {says{"a": 44.5}, 5}, {says{"b": 6}, 6}, {says{"a": 6}, 6}}, "95 6"},
		"halves again after a change":                   {[]step{{says{"a": 95, "b": 95}, 95}, {says{"a": 45}, 95}, {says{"b": 5}, 5}, {says{"a": 22}, 22}}, "95 22"},
		"a late rise near the latest":                   {[]step{{says{"a": 89, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": 80}, 80}, {says{"a": 95}, 80}, {says{"b": 81}, 81}}, "95 81"},
		"a little given back near the latest":           {[]step{{says{"a": 89, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": 80}, 80}, {says{"a": 88.99}, 80}, {says{"b": 81}, 81}}, "95 81"},
		"a late jump near the latest":                   {[]step{{says{"a": 29, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": 20}, 20}, {says{"a": 95}, 20}, {says{"b": 21}, 21}}, "95 21"},
		"grows all along":                               {[]step{{says{"a": 12, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 14}, 5}, {says{"a": 95}, 5}, {says{"a": 7, "b": 7}, 7}}, "95 7"},
		"grows all along, the other unused":             {[]step{{says{"a": 9, "b": 95}, 95}, {says{"b": 0}, 0}, {says{"a": 9.5}, 0}, {says{"a": 95}, 0}, {says{"a": 1, "b": 1}, 1}}, "95 1"},
		"a little given back of little use":             {[]step{{says{"a": 14, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 13.99}, 5}, {says{"b": 7}, 7}}, "95 7"},
		"passes one that is gone":                       {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 6}, 6}, {says{"b": 60}, 60}, {says{"b": gone}, 60}, {says{"a": 61}, 61}, {says{"a": 58}, 58}, {nil, 58}}, "95 61"},
		"reset twice, first told by the one behind":     {[]step{{says{"a": 95, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"b": 95}, 95}, {says{"a": 5}, 5}, {says{"b": 6}, 6}}, "95 95 6"},
		"the one that read the most fails once":         {[]step{{says{"a": 50, "b": 95}, 95}, {says{"a": 51, "b": failing}, 95}, {says{"b": 96}, 96}}, "96"},
		"reset by a server that lags behind":            {[]step{{says{"a": 100, "b": 100}, 100}, {says{"a": 35}, 100}, {says{"a": 20}, 20}, {says{"a": 25}, 25}}, "100 25"},
		"silent until the reset, then tells old use":    {[]step{{says{"a": failing, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 95}, 5}, {says{"b": 7}, 7}, {says{"a": 7}, 7}}, "95 7"},
		"silent until the reset, then unused":           {[]step{{says{"a": failing, "b": 95}, 95}, {says{"b": 5}, 5}, {says{"a": 0}, 5}, {says{"a": 60, "b": gone}, 60}}, "95 60"},
		"silent at first, lags behind":                  {[]step{{says{"a": failing, "b": 95}, 95}, {says{"a": 5}, 95}, {says{"b": 96}, 96}}, "96"},
		"silent at first, the other gone after a reset": {[]step{{says{"a": failing, "b": 95}, 95}, {says{"a": 5, "b": gone}, 5}, {says{"a": 8}, 8}}, "95 8"},
		"reset seen once the other is gone": {[]step{{says{"a": failing, "b": 95, "c": 2}, 95}, {says{"a": 5, "b": gone}, 5}, {says{"a": 7, "c": 95}, 7},
			{says{"c": 7}, 7}}, "95 7"},
		"reset seen once the other is gone, one rises": {[]step{{says{"a": failing, "b": 95, "c": 2}, 95}, {says{"a": 5, "b": gone, "c": 10}, 5}, {says{"a": 7, "c": 95}, 7},
			{says{"c": 7}, 7}}, "95 7"},
		"reset seen once the other is gone, one silent": {[]step{{says{"a": failing, "b": 95, "c": failing}, 95}, {says{"a": 5, "b": gone}, 5}, {says{"a": 7, "c": 95}, 7},
			{says{"c": 7}, 7}}, "95 7"},
		"reset seen once the other is gone, by one behind": {[]step{{says{"a": 25, "b": 95, "c": 2}, 95}, {says{"a": 15, "b": gone}, 15}, {says{"a": 16, "c": 95}, 16},
			{says{"c": 16}, 16}}, "95 16"},
		"reset seen once the other is gone, another used more": {[]step{{says{"a": failing, "b": 95, "c": 2}, 95}, {says{"a": 5, "b": gone, "c": 20}, 5}, {says{"a": 7, "c": 95}, 7},
			{says{"c": 7}, 7}}, "95 7"},
		"reset seen by one behind, another read more": {[]step{{says{"a": 25, "b": 95, "c": 20}, 95}, {says{"a": 15, "b": gone}, 15}, {says{"a": 16, "c": 95}, 16},
			{says{"c": 16}, 16}}, "95 16"},
		"reset while the one that read the most fails": {[]step{{says{"a": 50, "b": 95}, 95}, {says{"a": 2, "b": failing}, 2}, {says{"a": 3, "b": 95}, 3}, {says{"b": 4}, 4}}, "95 4"},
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
						case r.copies[server] == nil && used == failing:
							r.start(t, server, &serverSays{fails: antigravitySummaryPath})
						case r.copies[server] == nil:
							r.start(t, server, &serverSays{used: used})
						case used == failing:
							r.copies[server].fails = antigravitySummaryPath
						default:
							r.copies[server].used, r.copies[server].fails = used, ""
						}
					}
					if restarted {
						r.collector = &AntigravityCollector{Store: r.collector.Store, GeminiHome: r.collector.GeminiHome, Client: r.collector.Client, Now: r.collector.Now}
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

// Resets that drift are of one window whichever servers are left to tell of it,
// and it keeps the reset it had first. An unused limit's reset slides on, as
// does its window until it is used.
func TestAntigravityWindowOfServersWhoseResetsDrift(t *testing.T) {
	const gone = -1
	const b, c = 90 * time.Second, 180 * time.Second // how much later than a's theirs is
	type says map[string]float64
	type step struct {
		says says
		want float64
	}
	for name, test := range map[string]struct {
		drifts  map[string]time.Duration
		steps   []step
		windows string
	}{
		"the ones between are gone": {map[string]time.Duration{"b": b, "c": c}, []step{{says{"a": 50, "b": 60, "c": 70}, 70}, {says{"a": 55, "b": gone, "c": gone}, 70},
			{says{"a": 75}, 75}, {says{"a": 90}, 90}}, "90% +0"},
		"the last one passes the first": {map[string]time.Duration{"b": b, "c": c}, []step{{says{"a": 50, "b": 40, "c": 10}, 50}, {says{"c": 60}, 60}, {says{"a": 70}, 70}}, "70% +0"},
		"the one between comes later":   {map[string]time.Duration{"b": b, "c": c}, []step{{says{"a": 10, "c": 70}, 70}, {says{"b": 75}, 75}, {says{"c": 80}, 80}, {says{"a": 85}, 85}}, "85% +180"},
		"one comes once only the last is left": {map[string]time.Duration{"b": b, "c": c}, []step{{says{"a": 50, "b": 40, "c": 70}, 70}, {says{"a": gone, "b": gone}, 70},
			{says{"c": gone, "d": 75}, 75}, {says{"d": 80}, 80}}, "80% +0"},
		"the last one tells of the reset first": {map[string]time.Duration{"b": b, "c": c}, []step{{says{"a": 95, "b": 95, "c": 95}, 95}, {says{"c": 0}, 0}, {nil, 0}, {says{"c": 5}, 5}},
			"95% +0 reset, 5% +0 follows"},
		"the first one tells of the reset first": {map[string]time.Duration{"b": b, "c": c}, []step{{says{"c": 95}, 95}, {says{"a": 95, "b": 95}, 95}, {says{"a": 0, "b": gone}, 0}, {nil, 0},
			{says{"a": 5}, 5}}, "95% +180 reset, 5% +180 follows"},
	} {
		for _, order := range orders {
			r := newAntigravityServers(t)
			for i, s := range test.steps {
				for server, used := range s.says {
					switch {
					case used == gone:
						r.stop(t, server)
					case r.copies[server] == nil:
						r.start(t, server, &serverSays{used: used, drift: test.drifts[server]})
					default:
						r.copies[server].used = used
					}
				}
				if got := r.read(t, order); got != s.want {
					t.Errorf("%s, asked %v: step %d reads %v, want %v", name, order, i, got, s.want)
				}
			}
			if got := r.windows(t); got != test.windows {
				t.Errorf("%s, asked %v: windows %s, want %s", name, order, got, test.windows)
			}
			r.stopAll(t)
		}
	}
	for name, test := range map[string]struct {
		used    float64
		moves   func(i int) time.Duration
		windows string
	}{
		"unused, slides":           {0, func(int) time.Duration { return 2 * time.Minute }, "5% +7200"},
		"unused since the reset":   {50, func(int) time.Duration { return 2 * time.Minute }, "50% +0 reset, 5% +7200"},
		"stays, but for a second":  {50, func(i int) time.Duration { return time.Duration(1-i%2*2) * time.Second }, "50% +0 reset, 5% +1 follows"},
		"unused, all but the same": {0, func(i int) time.Duration { return time.Duration(1-i%2*2) * time.Second }, "5% +0"},
	} {
		r := newAntigravityServers(t)
		r.start(t, "a", &serverSays{used: test.used})
		r.read(t, orders[0])
		r.copies["a"].used = 0
		for i := range 60 {
			r.copies["a"].drift += test.moves(i)
			r.read(t, orders[0])
		}
		r.copies["a"].used = 5
		r.read(t, orders[0])
		if got := r.windows(t); got != test.windows {
			t.Errorf("%s: windows %s, want %s", name, got, test.windows)
		}
		r.stopAll(t)
	}
}

// The window of an unused limit slides on once, however many servers tell of it
// and whenever they do.
func TestAntigravityWindowSlidesOnce(t *testing.T) {
	const gone, failing = -1, -2
	type reads map[string]struct {
		used  float64
		drift int // in seconds, how much later than first told its reset is
	}
	slides := func(server string, from, to, by int) (steps []reads) {
		for drift := from; drift <= to; drift += by {
			steps = append(steps, reads{server: {0, drift}})
		}
		return steps
	}
	for name, test := range map[string]struct {
		steps []reads
		want  int // how much later the window resets in the end
	}{
		"one is silent meanwhile":      {slices.Concat([]reads{{"a": {95, 0}}, {"a": {0, 0}, "b": {0, 0}}, {"b": {failing, 0}}}, slides("a", 120, 480, 120), []reads{{"b": {0, 480}}}), 480},
		"one after another":            {[]reads{{"a": {95, 0}, "b": {95, 0}}, {"a": {0, 0}, "b": {0, 0}}, {"a": {0, 120}}, {"b": {0, 120}}, {"a": {0, 240}}, {"b": {0, 240}}}, 240},
		"together":                     {[]reads{{"a": {95, 0}, "b": {95, 0}}, {"a": {0, 0}, "b": {0, 0}}, {"a": {0, 120}, "b": {0, 120}}, {"a": {0, 240}, "b": {0, 240}}}, 240},
		"one behind catches up":        {[]reads{{"c": {95, 180}}, {"a": {95, 0}, "b": {95, 90}}, {"a": {0, 180}}}, 180},
		"slid when the other was gone": {[]reads{{"a": {failing, 0}, "b": {95, 0}}, {"a": {0, 90}, "b": {gone, 0}}}, 90},
		"the one that slid is gone": {slices.Concat([]reads{{"a": {50, 0}, "b": {50, 0}}, {"a": {0, 0}, "b": {0, 0}}}, slides("b", 120, 360, 120),
			[]reads{{"b": {gone, 0}}, {"a": {0, 360}}}), 360},
		"the later one is gone before the reset": {[]reads{{"b": {50, 60}}, {"a": {50, 0}}, {"a": {55, 0}, "b": {gone, 0}}, {"a": {0, 60}}}, 60},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, order := range orders {
				r := newAntigravityServers(t)
				for _, step := range test.steps {
					for server, read := range step {
						if read.used == gone {
							r.stop(t, server)
							continue
						}
						if r.copies[server] == nil {
							r.start(t, server, &serverSays{})
						}
						says := r.copies[server]
						says.fails = ""
						if read.used == failing {
							says.fails = antigravitySummaryPath
							continue
						}
						says.used, says.drift = read.used, time.Duration(read.drift)*time.Second
					}
					r.read(t, order)
				}
				var window int64
				if err := r.collector.Store.db.QueryRow(`SELECT max(window_resets_at) FROM antigravity_copies`).Scan(&window); err != nil {
					t.Fatal(err)
				}
				if got := window - weeklyReset.Unix(); got != int64(test.want) {
					t.Errorf("asked %v: the window moved %+d, want %+d", order, got, test.want)
				}
				r.stopAll(t)
			}
		})
	}
}

// A server whose connection breaks off is still there: what it said counts, and
// what it says once it answers again can be old.
func TestAntigravityServerWhoseConnectionBreaks(t *testing.T) {
	for _, breaks := range []string{noAnswer, halfAnswer} {
		for _, order := range orders[:3] {
			r := newAntigravityServers(t)
			r.start(t, "a", &serverSays{used: 2})
			r.start(t, "b", &serverSays{used: 95})
			r.read(t, order)
			r.copies["b"].used = 5
			r.read(t, order)
			r.copies["a"].breaks = breaks
			if got := r.read(t, order); got != 5 || r.kept(t) != 2 {
				t.Errorf("it breaks off %s: reads %v with %d copies kept, want 5 and 2", breaks, got, r.kept(t))
			}
			r.copies["a"].breaks, r.copies["a"].used, r.copies["b"].used = "", 95, 7
			if got := r.read(t, order); got != 7 || r.peaks(t) != "95 7" {
				t.Errorf("it broke off %s: reads %v, windows got to %s, want 7 and 95 7", breaks, got, r.peaks(t))
			}
			r.stopAll(t)
		}
	}
}

// A port nothing listens at is one of a server that is gone.
func TestAntigravityServerThatTakesNoConnection(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	hub := antigravityHub{HTTPPort: server.Listener.Addr().(*net.TCPAddr).Port}
	server.Close()
	err := (&AntigravityCollector{}).query(context.Background(), hub, antigravityStatusPath, nil)
	if !errors.Is(err, ErrAntigravityClosed) || errors.Is(err, errAntigravitySilent) {
		t.Errorf("a closed port is %v", err)
	}
}

// Version 1.3.0 kept no window with what a server said: it is the server's.
func TestAntigravityCopiesWithoutAWindow(t *testing.T) {
	r := newAntigravityServers(t)
	r.start(t, "a", &serverSays{used: 50})
	r.read(t, orders[0])
	if _, err := r.collector.Store.db.Exec(`UPDATE antigravity_copies SET window_resets_at=0`); err != nil {
		t.Fatal(err)
	}
	r.copies["a"].used = 60
	if got := r.read(t, orders[0]); got != 60 || r.windows(t) != "60% +0" {
		t.Errorf("reads %v, windows %s", got, r.windows(t))
	}
}

// windows lists how far each window got, when it resets after weeklyReset, in
// seconds, and whether it was reset early or follows one that was.
func (r *antigravityServers) windows(t *testing.T) string {
	t.Helper()
	rows, err := sqlitedb.Column[string](context.Background(), r.collector.Store.db, `SELECT CAST(ROUND(max_percent) AS INT)||'% +'||(resets_at-?)
		||CASE WHEN started_at>0 THEN ' follows' ELSE '' END||CASE WHEN reset_early THEN ' reset' ELSE '' END FROM windows ORDER BY first_seen`, weeklyReset.Unix())
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(rows, ", ")
}

// Each start of Antigravity is a server of another name. What those that are
// gone said is not kept, nor is anything of windows long over.
func TestAntigravityForgetsServersThatAreGone(t *testing.T) {
	r := newAntigravityServers(t)
	for i := range 6 {
		r.start(t, "a", &serverSays{used: float64(10 + i)})
		r.start(t, "b", &serverSays{used: float64(10 + i)})
		if got := r.read(t, []string{"a", "b"}); got != float64(10+i) {
			t.Fatalf("start %d reads %v", i, got)
		}
		if n := r.kept(t); n > 3 {
			t.Errorf("start %d: %d copies kept, want the two servers' and the latest that is gone", i, n)
		}
		r.stopAll(t)
	}
	r.now = weeklyReset.Add(48 * time.Hour)
	r.start(t, "a", &serverSays{used: 1, drift: 7 * 24 * time.Hour})
	if got := r.read(t, []string{"a"}); got != 1 || r.kept(t) != 1 {
		t.Errorf("the next window reads %v with %d copies kept", got, r.kept(t))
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

// Only a server that runs, for this account, is one: not one whose discovery
// file is all that is left, one signed in to another account by now, nor one
// whose port another has taken.
func TestAntigravityServersThatAreNoLongerThere(t *testing.T) {
	for name, leave := range map[string]func(t *testing.T, r *antigravityServers){
		"only its file is left":     func(_ *testing.T, r *antigravityServers) { r.crash("a") },
		"it has another account":    func(_ *testing.T, r *antigravityServers) { r.copies["a"].email = "other@example.test" },
		"another one took its port": func(t *testing.T, r *antigravityServers) { r.crash("a") },
	} {
		for _, order := range [][]string{{"b", "a"}, {"a", "b"}} {
			if order[0] == "a" && strings.Contains(name, "account") {
				continue // The account it has now is the one read.
			}
			r := newAntigravityServers(t)
			r.start(t, "a", &serverSays{used: 95})
			if got := r.read(t, order); got != 95 {
				t.Fatalf("%s: reads %v first, want 95", name, got)
			}
			leave(t, r)
			r.start(t, "b", &serverSays{used: 90})
			if strings.Contains(name, "port") {
				var hub antigravityHub
				data, _ := os.ReadFile(r.file("b"))
				_ = json.Unmarshal(data, &hub)
				r.write(t, "a", hub.HTTPPort, "a")
				at := r.now.Add(time.Hour)
				if order[0] == "b" {
					at = r.now.Add(-time.Hour)
				}
				if err := os.Chtimes(r.file("a"), at, at); err != nil {
					t.Fatal(err)
				}
			}
			for _, used := range []float64{90, 89.5, 89.5} {
				r.copies["b"].used = used
				if got := r.read(t, order); got != used {
					t.Errorf("%s, asked %v: reads %v, want %v", name, order, got, used)
				}
			}
			if n := r.kept(t); n > 1 {
				t.Errorf("%s, asked %v: %d copies kept, want 1", name, order, n)
			}
			r.stopAll(t)
		}
	}
}

// A server that lags behind in the window before says nothing of the one that
// another told of, whether that one is due yet, nor makes it forgotten.
func TestAntigravityServerInTheWindowBefore(t *testing.T) {
	for _, now := range []time.Time{weeklyReset.Add(-time.Hour), weeklyReset.Add(time.Minute)} {
		for _, failing := range []bool{false, true} {
			r := newAntigravityServers(t)
			r.now = now
			r.start(t, "a", &serverSays{used: 10, drift: 7 * 24 * time.Hour})
			r.start(t, "b", &serverSays{used: 95})
			if got := r.read(t, orders[0]); got != 10 {
				t.Fatalf("reads %v, want 10", got)
			}
			if failing {
				r.copies["a"].fails = antigravitySummaryPath
			} else {
				r.stop(t, "a")
			}
			for range 2 {
				if got := r.read(t, orders[0]); got != 10 {
					t.Errorf("from %v, failing %v: reads %v, want 10", now, failing, got)
				}
			}
			latest, err := r.collector.Store.Latest(context.Background(), Antigravity, r.now)
			if err != nil || !latest[0].ResetsAt.Equal(weeklyReset.Add(7*24*time.Hour)) {
				t.Errorf("from %v, failing %v: latest %+v, %v", now, failing, latest, err)
			}
			if resets, err := sqlitedb.Column[int64](context.Background(), r.collector.Store.db, `SELECT DISTINCT resets_at FROM antigravity_copies`); err != nil ||
				!slices.Equal(resets, []int64{weeklyReset.Add(7 * 24 * time.Hour).Unix()}) {
				t.Errorf("from %v, failing %v: copies kept of %v, %v", now, failing, resets, err)
			}
			r.copies["b"].used, r.copies["b"].drift = 12, 7*24*time.Hour
			if got := r.read(t, orders[0]); got != 12 {
				t.Errorf("from %v, failing %v: reads %v, want 12", now, failing, got)
			}
			r.stopAll(t)
		}
	}
}

// A limit that is disabled for now, or tells no reset, is still one of the
// account's, also past its reset.
func TestAntigravityLimitThatTellsNothingStays(t *testing.T) {
	for _, nothing := range []string{`"disabled":true`, `"remainingFraction":1`} {
		limitStays(t, nothing)
	}
}

func limitStays(t *testing.T, nothing string) {
	t.Helper()
	r := newAntigravityServers(t)
	const weekly = `{"bucketId":"weekly","window":"weekly","remainingFraction":0,"resetTime":"2026-12-14T00:00:00Z"}`
	r.start(t, "a", &serverSays{bucket: weekly + `,{"bucketId":"5h","window":"5h","remainingFraction":0.5,"resetTime":"` + r.now.Add(time.Hour).Format(time.RFC3339) + `"}`})
	for _, after := range []time.Duration{0, time.Minute, 2 * time.Hour} {
		if r.now = r.now.Add(after); after > 0 {
			r.copies["a"].bucket = weekly + `,{"bucketId":"5h","window":"5h",` + nothing + `}`
		}
		if err := r.collector.Collect(context.Background()); err != nil {
			t.Fatal(err)
		}
		if latest, err := r.collector.Store.Latest(context.Background(), Antigravity, r.now); err != nil || len(latest) != 2 {
			t.Errorf("%s, %v later: latest %+v, %v", nothing, after, latest, err)
		}
	}
	r.stopAll(t)
}
