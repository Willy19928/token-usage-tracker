package limits

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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

const (
	antigravityStatusPath  = "/exa.language_server_pb.LanguageServerService/GetUserStatus"
	antigravitySummaryPath = "/exa.language_server_pb.LanguageServerService/RetrieveUserQuotaSummary"
)

// antigravityWindows maps the quota summary's window names to minutes.
var antigravityWindows = map[string]int{"5h": 300, "weekly": 10080}

// Effort and variant suffixes of one model share its quota.
var antigravityVariant = regexp.MustCompile(`-(high|medium|low|extra-low|tiered|thinking)$`)
var antigravityLabelVariant = regexp.MustCompile(`\s*\([^)]*\)$`)

// AntigravityCollector asks a running Antigravity for its quotas through the
// discovery files its language server writes for Antigravity's own CLI.
type AntigravityCollector struct {
	Store      *Store
	GeminiHome string
	Client     *http.Client
	Now        func() time.Time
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

// fresher says bucket is a later reading of the same bucket than other: a
// later window, or more of the same window used. Each running language server
// keeps its own copy of the summary, and some lag behind the others. A
// disabled bucket reads nothing, so any server that still reads the bucket
// wins over it.
func (bucket antigravityBucket) fresher(other antigravityBucket) bool {
	if bucket.Disabled != other.Disabled {
		return other.Disabled
	}
	resets, err := time.Parse(time.RFC3339Nano, bucket.ResetTime)
	if err != nil {
		return false
	}
	if previous, err := time.Parse(time.RFC3339Nano, other.ResetTime); err == nil {
		if gap := resets.Sub(previous); gap > resetTolerance || gap < -resetTolerance {
			return gap > 0
		}
	}
	return antigravityUsed(bucket.RemainingFraction) > antigravityUsed(other.RemainingFraction)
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
	// fall back to the per-model quota, which names only the binding limit.
	if summaries := c.summaries(ctx, hub, user.Email); len(summaries) > 0 {
		return c.observeSummary(ctx, account, summaries, now)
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

// summaries asks every running language server signed in to email for its
// quota summary, starting with hub.
func (c *AntigravityCollector) summaries(ctx context.Context, hub antigravityHub, email string) []antigravitySummary {
	var out []antigravitySummary
	asked := map[int]bool{}
	for _, candidate := range append([]antigravityHub{hub}, c.hubs()...) {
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
		if err := c.query(ctx, candidate, antigravitySummaryPath, &summary); err == nil && len(summary.Response.Groups) > 0 {
			out = append(out, summary)
		}
	}
	return out
}

func (c *AntigravityCollector) observeSummary(ctx context.Context, account Account, summaries []antigravitySummary, now time.Time) error {
	type reading struct {
		label  string
		bucket antigravityBucket
	}
	// Antigravity regroups its models from time to time, so a bucket is
	// whatever the summary names now; the freshest server's reading wins.
	buckets := map[string]reading{}
	var order []string
	for _, summary := range summaries {
		for _, group := range summary.Response.Groups {
			for _, bucket := range group.Buckets {
				// A disabled bucket may report no reset; it is still there.
				if _, ok := antigravityWindows[bucket.Window]; !ok || bucket.BucketID == "" || (bucket.ResetTime == "" && !bucket.Disabled) {
					continue
				}
				previous, seen := buckets[bucket.BucketID]
				if !seen {
					order = append(order, bucket.BucketID)
				}
				if !seen || bucket.fresher(previous.bucket) {
					buckets[bucket.BucketID] = reading{label: group.DisplayName, bucket: bucket}
				}
			}
		}
	}
	if len(buckets) == 0 {
		return nil
	}
	current := map[string]bool{}
	for _, key := range order {
		r := buckets[key]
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
		seen[key] = true
		resets, err := time.Parse(time.RFC3339Nano, quota.ResetTime)
		if err != nil {
			continue
		}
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
