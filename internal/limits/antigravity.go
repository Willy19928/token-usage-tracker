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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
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

// errAntigravitySilent means the language server is there but tells nothing
// for now.
var errAntigravitySilent = errors.New("antigravity gave no answer")

const (
	antigravityStatusPath  = "/exa.language_server_pb.LanguageServerService/GetUserStatus"
	antigravitySummaryPath = "/exa.language_server_pb.LanguageServerService/RetrieveUserQuotaSummary"
)

// antigravityWindows maps the quota summary's window names to minutes.
var antigravityWindows = map[string]int{"5h": 300, "weekly": 10080}

// Effort and variant suffixes of one model share its quota.
var antigravityVariant = regexp.MustCompile(`(-(xhigh|high|medium|low|extra-high|extra-low|tiered|thinking))+$`)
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

// antigravityReading is a bucket with the name of its model group and its reset
// time. unread is set when it tells nothing of the limit's use for now.
type antigravityReading struct {
	label  string
	bucket antigravityBucket
	resets time.Time
	unread bool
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
	buckets, err := c.summary(ctx, hub, account.ID, now)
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
// names now; the latest of the servers' readings wins. The error, when none names
// a bucket, is errAntigravityUnsupported only when every server lacks the method.
func (c *AntigravityCollector) summary(ctx context.Context, hub antigravityHub, email string, now time.Time) ([]antigravityReading, error) {
	var names []string
	var read []antigravityReading
	var copies []serverCopy
	failed := errAntigravityUnsupported
	// running are the servers of the account that are there. A discovery file
	// can be of one that is gone, whose port another may have by now.
	asked, running := map[int]bool{hub.HTTPPort: true}, map[string]bool{hub.serverID(): true}
	for i, candidate := range append([]antigravityHub{hub}, c.hubs()...) {
		if i > 0 {
			if asked[candidate.HTTPPort] {
				continue
			}
			var status antigravityStatus
			switch err := c.query(ctx, candidate, antigravityStatusPath, &status); {
			case errors.Is(err, errAntigravitySilent):
				running[candidate.serverID()] = true
				continue
			case err != nil:
				continue
			}
			asked[candidate.HTTPPort] = true
			if status.UserStatus.Email != email {
				continue
			}
			running[candidate.serverID()] = true
		}
		var summary antigravitySummary
		switch err := c.query(ctx, candidate, antigravitySummaryPath, &summary); {
		case errors.Is(err, errAntigravityUnsupported):
			delete(running, candidate.serverID())
			continue
		case errors.Is(err, ErrAntigravityClosed):
			if !errors.Is(err, errAntigravitySilent) {
				delete(running, candidate.serverID())
			}
			failed = errors.New("antigravity quota summary: no answer")
			continue
		case err != nil:
			failed = err
			continue
		}
		failed = errors.New("antigravity quota summary: no limits")
		for _, group := range summary.Response.Groups {
			for _, bucket := range group.Buckets {
				// One that reports no reset for now is still there.
				if antigravityWindows[bucket.Window] == 0 || bucket.BucketID == "" {
					continue
				}
				if !slices.Contains(names, bucket.BucketID) {
					names = append(names, bucket.BucketID)
				}
				resets, err := time.Parse(time.RFC3339Nano, bucket.ResetTime)
				if err != nil || bucket.Disabled {
					continue
				}
				read = append(read, antigravityReading{label: group.DisplayName, bucket: bucket, resets: resets})
				copies = append(copies, serverCopy{server: candidate.serverID(), bucket: bucket.BucketID,
					resets: resets.Unix(), window: resets.Unix(), used: antigravityUsed(bucket.RemainingFraction)})
			}
		}
	}
	if len(names) == 0 {
		return nil, failed
	}
	latest, err := c.Store.followCopies(ctx, email, copies, running, now)
	if err != nil {
		return nil, err
	}
	buckets := make([]antigravityReading, len(names))
	for i, name := range names {
		if of, ok := latest[name]; ok {
			buckets[i] = read[of.index]
			buckets[i].resets = of.resets
		} else {
			buckets[i] = antigravityReading{bucket: antigravityBucket{BucketID: name}, unread: true}
		}
	}
	return buckets, nil
}

func (c *AntigravityCollector) observeSummary(ctx context.Context, account Account, buckets []antigravityReading, now time.Time) error {
	current := map[string]bool{}
	for _, r := range buckets {
		key := r.bucket.BucketID
		current[key] = true
		if r.unread {
			if err := c.Store.StillReported(ctx, Antigravity, account.ID, key, now); err != nil {
				return err
			}
			continue
		}
		if err := c.Store.Observe(ctx, Observation{
			Provider: Antigravity, Account: account.ID, Plan: account.Plan, Key: key,
			Label: r.label, WindowMinutes: antigravityWindows[r.bucket.Window],
			UsedPercent: antigravityUsed(r.bucket.RemainingFraction), ResetsAt: r.resets, ObservedAt: now,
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
// that wrote it: one that takes no connection is ErrAntigravityClosed. One whose
// connection fails otherwise is errAntigravitySilent as well.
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
		if connectionFailed(err) {
			return fmt.Errorf("%w: %w", ErrAntigravityClosed, errAntigravitySilent)
		}
		return ErrAntigravityClosed
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	switch res.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return errAntigravityUnsupported
	}
	if res.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("%w: %s: HTTP %d", errAntigravitySilent, path[strings.LastIndex(path, "/")+1:], res.StatusCode)
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("antigravity %s: HTTP %d", path[strings.LastIndex(path, "/")+1:], res.StatusCode)
	}
	if err != nil {
		return fmt.Errorf("%w: %s: %w", errAntigravitySilent, path[strings.LastIndex(path, "/")+1:], err)
	}
	return json.Unmarshal(data, out)
}

// connectionFailed reports whether a server that may be there gave no answer:
// the connection was not refused, and what answered is no other kind of server.
func connectionFailed(err error) bool {
	const refusedOnWindows = syscall.Errno(10061)
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, refusedOnWindows) {
		return false
	}
	var network *net.OpError
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &network)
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
