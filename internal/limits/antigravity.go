package limits

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrAntigravityClosed means no Antigravity language server is running.
var ErrAntigravityClosed = errors.New("antigravity is not running")

// ErrAntigravitySignedOut means Antigravity runs with no account signed in,
// so its readings would belong to no one.
var ErrAntigravitySignedOut = errors.New("antigravity is not signed in")

// errAntigravityUnsupported means the language server has no such method: it
// is older than the method.
var errAntigravityUnsupported = errors.New("antigravity does not support this request")

const (
	antigravityStatusPath  = "/exa.language_server_pb.LanguageServerService/GetUserStatus"
	antigravitySummaryPath = "/exa.language_server_pb.LanguageServerService/RetrieveUserQuotaSummary"
)

// antigravityWindows maps the quota summary's window names to minutes.
var antigravityWindows = map[string]int{"5h": 300, "weekly": 10080}

// Effort and variant suffixes of one model share its quota.
var antigravityVariant = regexp.MustCompile(`(-(xhigh|high|medium|low|extra-low|tiered|thinking))+$`)
var antigravityLabelVariant = regexp.MustCompile(`\s*\([^)]*\)$`)

// AntigravityCollector asks a running Antigravity for its quotas through the
// discovery files its language server writes for Antigravity's own CLI.
type AntigravityCollector struct {
	Store      *Store
	GeminiHome string
	Client     *http.Client
	Now        func() time.Time

	// What each running language server last said of each bucket.
	said map[antigravityCopy]antigravityReading
}

type antigravityHub struct {
	HTTPPort  int    `json:"httpPort"`
	CSRFToken string `json:"csrfToken"`
	modified  time.Time
}

type antigravityStatus struct {
	UserStatus struct {
		Email string `json:"email"`
		// The server's name for the subscription tier, e.g. "Google AI Pro".
		UserTier struct {
			Name string `json:"name"`
		} `json:"userTier"`
		PlanStatus struct {
			PlanInfo struct {
				PlanName string `json:"planName"`
			} `json:"planInfo"`
		} `json:"planStatus"`
		CascadeModelConfigData struct {
			ClientModelConfigs []antigravityModel `json:"clientModelConfigs"`
		} `json:"cascadeModelConfigData"`
	} `json:"userStatus"`
}

type antigravityModel struct {
	Label     string `json:"label"`
	ModelID   string `json:"modelId"`
	QuotaInfo *struct {
		RemainingFraction *float64 `json:"remainingFraction"`
		ResetTime         string   `json:"resetTime"`
	} `json:"quotaInfo"`
}

// antigravitySummary is the quota summary: model groups that each share a
// weekly and a 5-hour bucket.
type antigravitySummary struct {
	Response struct {
		Groups []struct {
			DisplayName string              `json:"displayName"`
			Buckets     []antigravityBucket `json:"buckets"`
		} `json:"groups"`
	} `json:"response"`
}

type antigravityBucket struct {
	BucketID          string   `json:"bucketId"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remainingFraction"`
	ResetTime         string   `json:"resetTime"`
	// A bucket that does not apply for now, such as the 5-hour limit while
	// the weekly one is exhausted, reports itself empty without being used.
	Disabled bool `json:"disabled"`
}

// antigravityCopy names one language server's copy of a bucket.
type antigravityCopy struct {
	port          int
	token, bucket string
}

// antigravityReading is a bucket with the name of its model group and the time
// its server first said this of it.
type antigravityReading struct {
	label  string
	bucket antigravityBucket
	since  time.Time
}

// laterWindow compares the resets of two readings of one bucket: 1 when r is
// of a later window than other, -1 of an earlier one, 0 of the same.
func (r antigravityReading) laterWindow(other antigravityReading) int {
	// One without a reset time counts as the earliest.
	resets, _ := time.Parse(time.RFC3339Nano, r.bucket.ResetTime)
	previous, _ := time.Parse(time.RFC3339Nano, other.bucket.ResetTime)
	if resets.Sub(previous).Abs() <= resetTolerance {
		return 0
	}
	return resets.Compare(previous)
}

// fresher says r is a later reading of the same bucket than other. Each
// running language server keeps its own copy of the summary, and some lag
// behind the others. The later window wins, and in one window the one with more
// used, unless they lie as far apart as an early reset puts them: then the
// server whose copy changed last knows of it. A disabled bucket reads nothing,
// so any server that still reads the bucket wins over it.
func (r antigravityReading) fresher(other antigravityReading) bool {
	if r.bucket.Disabled != other.bucket.Disabled {
		return other.bucket.Disabled
	}
	if order := r.laterWindow(other); order != 0 {
		return order > 0
	}
	used, before := antigravityUsed(r.bucket.RemainingFraction), antigravityUsed(other.bucket.RemainingFraction)
	if order := r.since.Compare(other.since); order != 0 && fellFar(max(used, before), min(used, before)) {
		return order > 0
	}
	return used > before
}

// told returns what a server says of a bucket with the time it first said so.
func (c *AntigravityCollector) told(hub antigravityHub, r antigravityReading, now time.Time) antigravityReading {
	place := antigravityCopy{hub.HTTPPort, hub.CSRFToken, r.bucket.BucketID}
	r.since = now
	if last, ok := c.said[place]; ok && last.bucket.Disabled == r.bucket.Disabled && last.laterWindow(r) == 0 &&
		antigravityUsed(last.bucket.RemainingFraction) == antigravityUsed(r.bucket.RemainingFraction) {
		r.since = last.since
	}
	if c.said == nil {
		c.said = map[antigravityCopy]antigravityReading{}
	}
	c.said[place] = r
	return r
}

// AntigravityHome is Antigravity's per-user folder.
func AntigravityHome(geminiHome string) string {
	if geminiHome == "" {
		home, _ := os.UserHomeDir()
		geminiHome = filepath.Join(home, ".gemini")
	}
	return filepath.Join(geminiHome, "antigravity")
}

func (c *AntigravityCollector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *AntigravityCollector) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: 5 * time.Second}
}

// Collect takes one reading from the running language server, if any.
func (c *AntigravityCollector) Collect(ctx context.Context) error {
	hub, status, err := c.signedIn(ctx)
	if err != nil {
		return err
	}
	now := c.now().UTC()
	user := status.UserStatus
	account := Account{ID: user.Email, Email: user.Email, Plan: cmp.Or(strings.TrimSpace(user.UserTier.Name), user.PlanStatus.PlanInfo.PlanName)}
	if err := c.Store.RecordAccount(ctx, Antigravity, "", account, now); err != nil {
		return err
	}
	// The quota summary reports each model group's weekly and 5-hour limits
	// together, exactly as Antigravity shows them. Older versions without it
	// report the quota per model, which names only the binding limit. Those
	// readings are the same limits under other names, so an account that has
	// had a summary takes them only from a server that cannot give one: a
	// summary that failed is asked for again next pass.
	buckets, err := c.summary(ctx, hub, user.Email, now)
	if err == nil {
		return c.observeSummary(ctx, account, buckets, now)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !errors.Is(err, errAntigravityUnsupported) {
		if had, readErr := c.Store.hasSummaryLimits(ctx, account.ID); readErr != nil {
			return readErr
		} else if had {
			return err
		}
	}
	return c.observeModels(ctx, account, user.CascadeModelConfigData.ClientModelConfigs, now)
}

// signedIn returns the newest running language server that has an account
// signed in, and its status. One signed out says so of itself alone.
func (c *AntigravityCollector) signedIn(ctx context.Context) (antigravityHub, antigravityStatus, error) {
	result := ErrAntigravityClosed
	for _, hub := range c.hubs() {
		var status antigravityStatus
		err := c.query(ctx, hub, antigravityStatusPath, &status)
		switch {
		case err == nil && status.UserStatus.Email != "":
			return hub, status, nil
		case ctx.Err() != nil:
			return antigravityHub{}, antigravityStatus{}, ctx.Err()
		case err == nil:
			result = ErrAntigravitySignedOut
		case !errors.Is(err, ErrAntigravityClosed) && !errors.Is(result, ErrAntigravitySignedOut):
			result = err
		}
	}
	return antigravityHub{}, antigravityStatus{}, result
}

// summary asks every running language server signed in to email for its quota
// summary, starting with hub, and returns the buckets they name. Antigravity
// regroups its models from time to time, so a bucket is whatever the summary
// names now; the freshest server's reading wins. The error, when none names a
// bucket, is errAntigravityUnsupported only when every server lacks the method.
func (c *AntigravityCollector) summary(ctx context.Context, hub antigravityHub, email string, now time.Time) ([]antigravityReading, error) {
	var buckets []antigravityReading
	failed := errAntigravityUnsupported
	asked := map[int]bool{}
	hubs := append([]antigravityHub{hub}, c.hubs()...)
	maps.DeleteFunc(c.said, func(place antigravityCopy, _ antigravityReading) bool {
		return !slices.ContainsFunc(hubs, func(h antigravityHub) bool { return h.HTTPPort == place.port && h.CSRFToken == place.token })
	})
	for _, candidate := range hubs {
		if asked[candidate.HTTPPort] {
			continue
		}
		asked[candidate.HTTPPort] = true
		if candidate.HTTPPort != hub.HTTPPort {
			// Another server may be signed in to another account.
			var status antigravityStatus
			if err := c.query(ctx, candidate, antigravityStatusPath, &status); err != nil || status.UserStatus.Email != email {
				continue
			}
		}
		var summary antigravitySummary
		switch err := c.query(ctx, candidate, antigravitySummaryPath, &summary); {
		case errors.Is(err, errAntigravityUnsupported):
			continue
		case errors.Is(err, ErrAntigravityClosed):
			// It has just told its status, so it runs.
			failed = errors.New("antigravity quota summary: no answer")
			continue
		case err != nil:
			failed = err
			continue
		}
		failed = errors.New("antigravity quota summary: no limits")
		for _, group := range summary.Response.Groups {
			for _, bucket := range group.Buckets {
				// A disabled bucket may report no reset; it is still there.
				if _, ok := antigravityWindows[bucket.Window]; !ok || bucket.BucketID == "" || (bucket.ResetTime == "" && !bucket.Disabled) {
					continue
				}
				r := c.told(candidate, antigravityReading{label: group.DisplayName, bucket: bucket}, now)
				if i := slices.IndexFunc(buckets, func(b antigravityReading) bool { return b.bucket.BucketID == bucket.BucketID }); i < 0 {
					buckets = append(buckets, r)
				} else if r.fresher(buckets[i]) {
					buckets[i] = r
				}
			}
		}
	}
	if len(buckets) == 0 {
		return nil, failed
	}
	return buckets, nil
}

func (c *AntigravityCollector) observeSummary(ctx context.Context, account Account, buckets []antigravityReading, now time.Time) error {
	current := map[string]bool{}
	for _, r := range buckets {
		key := r.bucket.BucketID
		current[key] = true
		resets, err := time.Parse(time.RFC3339Nano, r.bucket.ResetTime)
		if err != nil || r.bucket.Disabled {
			continue
		}
		if err := c.Store.Observe(ctx, Observation{
			Provider: Antigravity, Account: account.ID, Plan: account.Plan, Key: key,
			Label: r.label, WindowMinutes: antigravityWindows[r.bucket.Window],
			UsedPercent: antigravityUsed(r.bucket.RemainingFraction), ResetsAt: resets, ObservedAt: now,
		}); err != nil {
			return err
		}
	}
	// A bucket the summary no longer names is gone: its models now count
	// toward another one.
	return c.Store.retireLimits(ctx, Antigravity, account.ID, current, now)
}

func (c *AntigravityCollector) observeModels(ctx context.Context, account Account, models []antigravityModel, now time.Time) error {
	seen := map[string]bool{}
	for _, model := range models {
		quota := model.QuotaInfo
		if quota == nil || quota.ResetTime == "" || model.ModelID == "" {
			continue
		}
		key := antigravityVariant.ReplaceAllString(model.ModelID, "")
		if seen[key] {
			continue
		}
		resets, err := time.Parse(time.RFC3339Nano, quota.ResetTime)
		if err != nil {
			continue
		}
		seen[key] = true
		// Only the binding limit is reported here: the 5-hour window, or the
		// weekly one once that runs out. Each length keeps its own key, and a
		// weekly window in its last five hours is still weekly.
		minutes := 300
		weekly, err := c.Store.hasWindow(ctx, Antigravity, account.ID, key+":10080", resets)
		if err != nil {
			return err
		}
		if weekly || resets.Sub(now) > 5*time.Hour+resetTolerance {
			minutes = 10080
		}
		if err := c.Store.Observe(ctx, Observation{
			Provider: Antigravity, Account: account.ID, Plan: account.Plan, Key: key + ":" + strconv.Itoa(minutes),
			Label: antigravityLabelVariant.ReplaceAllString(model.Label, ""), WindowMinutes: minutes,
			UsedPercent: antigravityUsed(quota.RemainingFraction), ResetsAt: resets, ObservedAt: now,
		}); err != nil {
			return err
		}
	}
	if len(seen) == 0 {
		return errors.New("antigravity reported no quota")
	}
	return nil
}

// antigravityUsed converts a remaining fraction to the percent used; an
// exhausted quota omits the fraction.
func antigravityUsed(remaining *float64) float64 {
	if remaining == nil {
		return 100
	}
	return math.Round((1-*remaining)*10000) / 100
}

// query calls one language server method. A discovery file outlives the server
// that wrote it; one that does not answer is ErrAntigravityClosed.
func (c *AntigravityCollector) query(ctx context.Context, hub antigravityHub, path string, out any) error {
	body := []byte(`{"metadata":{"ideName":"antigravity","extensionName":"antigravity","locale":"en"}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://127.0.0.1:"+strconv.Itoa(hub.HTTPPort)+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("X-Codeium-Csrf-Token", hub.CSRFToken)
	res, err := c.client().Do(req)
	if err != nil {
		return ErrAntigravityClosed
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusNotImplemented {
		return errAntigravityUnsupported
	}
	if res.StatusCode != http.StatusOK || err != nil {
		return fmt.Errorf("antigravity %s: HTTP %d", path[strings.LastIndex(path, "/")+1:], res.StatusCode)
	}
	return json.Unmarshal(data, out)
}

// hubs lists the language servers Antigravity started, newest first.
func (c *AntigravityCollector) hubs() []antigravityHub {
	return readAntigravityHubs(filepath.Join(AntigravityHome(c.GeminiHome), "daemon"))
}

// readAntigravityHubs lists the discovery files, newest first.
func readAntigravityHubs(dir string) []antigravityHub {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var hubs []antigravityHub
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "hub_") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var hub antigravityHub
		if json.Unmarshal(data, &hub) != nil || hub.HTTPPort <= 0 || hub.CSRFToken == "" {
			continue
		}
		if info, err := entry.Info(); err == nil {
			hub.modified = info.ModTime()
		}
		hubs = append(hubs, hub)
	}
	sort.Slice(hubs, func(i, j int) bool { return hubs[i].modified.After(hubs[j].modified) })
	return hubs
}
