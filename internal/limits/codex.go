package limits

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/usage"
)

// codexAccountsSince marks when account tracking began. Windows observed
// before it have no recorded account and are shown as history of their plan.
const codexAccountsSince = "codex_accounts_since"

// Token-count records are small; anything larger is a prompt or tool output.
const maxLimitRecord = 4 << 20

// CodexCollector reads the rate-limit snapshots Codex writes with each token
// count and the account signed in to each Codex home.
type CodexCollector struct {
	Store *Store
	Homes func() ([]string, error)
	Now   func() time.Time
}

type codexRecord struct {
	Timestamp string `json:"timestamp"`
	Payload   struct {
		Type       string `json:"type"`
		RateLimits *struct {
			LimitID   string       `json:"limit_id"`
			PlanType  string       `json:"plan_type"`
			Primary   *codexWindow `json:"primary"`
			Secondary *codexWindow `json:"secondary"`
		} `json:"rate_limits"`
	} `json:"payload"`
}

type codexWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int     `json:"window_minutes"`
	ResetsAt      int64   `json:"resets_at"`
}

func (c *CodexCollector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Collect records the current accounts and any snapshots written since the
// previous pass.
func (c *CodexCollector) Collect(ctx context.Context) error {
	homes, err := c.Homes()
	if err != nil {
		return err
	}
	now := c.now().UTC()
	since, err := c.Store.meta(ctx, codexAccountsSince)
	if err != nil {
		return err
	}
	if since == "" {
		since = now.Format(time.RFC3339)
		if err := c.Store.setMeta(ctx, codexAccountsSince, since); err != nil {
			return err
		}
	}
	tracked, _ := time.Parse(time.RFC3339, since)
	if err := c.backfillCountingMinutes(ctx, homes, tracked); err != nil {
		return err
	}
	for _, home := range homes {
		if account, changed, ok := codexAccount(home); ok {
			// Codex can write a new account's first snapshot before this pass
			// notices the switch; the file's write time is when it happened.
			if err := c.Store.RecordAccountChange(ctx, Codex, home, account, now, changed); err != nil {
				return err
			}
		}
		for _, path := range usage.WalkRollouts(home) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := c.collectFile(ctx, home, path, tracked, now); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (c *CodexCollector) collectFile(ctx context.Context, home, path string, tracked, now time.Time) error {
	info, err := usage.StatRollout(path)
	if err != nil {
		return err
	}
	offset, size, err := c.Store.cursor(ctx, path)
	if err != nil {
		return err
	}
	if info.Size() == size && offset == size {
		return nil
	}
	if info.Size() < offset {
		// Rewritten or truncated: readings are idempotent, so start over.
		offset = 0
	}
	snapshots, starts, committed, err := readSnapshots(path, offset)
	if err != nil {
		return err
	}
	attribution, err := c.attribution(ctx, home, snapshots, tracked)
	if err != nil {
		return err
	}
	minutes := make([]usageMinute, 0, len(snapshots))
	for i, snapshot := range snapshots {
		account, decided, err := attribution.account(ctx, c.Store, i)
		if err != nil {
			return err
		}
		if !decided && now.Sub(snapshot.at) < switchLag {
			// Written just before a switch, with nothing yet to tell whose it
			// is: read it again next pass, when the snapshots after the switch
			// show which windows the new account is in.
			committed = starts[i]
			break
		}
		minute, err := c.observe(ctx, snapshot, account)
		if err != nil {
			return err
		}
		minutes = append(minutes, minute)
	}
	if err := c.Store.putUsageAccounts(ctx, home, fillUsageAccounts(minutes), false); err != nil {
		return err
	}
	return c.Store.putCursor(ctx, path, committed, info.Size())
}

// readSnapshots reads the rate-limit snapshots of a rollout from offset, with
// the offset each starts at and the offset up to which complete lines were
// read.
func readSnapshots(path string, offset int64) (snapshots []codexSnapshot, starts []int64, committed int64, err error) {
	reader, err := usage.OpenRolloutAt(path, offset)
	if err != nil {
		return nil, nil, 0, err
	}
	defer reader.Close()
	buffered := bufio.NewReaderSize(reader, 256<<10)
	committed = offset
	var clock usage.TurnClock
	turns := []string{}
	for {
		line, consumed, complete, err := readRecord(buffered)
		if !complete {
			break
		}
		if line != nil {
			clock.Observe(line)
			if snapshot, ok := parseCodexSnapshot(line); ok {
				snapshots = append(snapshots, snapshot)
				turns = append(turns, clock.Turn())
				starts = append(starts, committed)
			}
		}
		committed += consumed
		if err != nil {
			break
		}
	}
	if len(snapshots) > 0 {
		// A rollout Codex rewrote repeats its session_meta time on every
		// record; each reading takes the time its turn reports instead.
		if flat, ok := usage.RolloutOpenedAt(path); ok {
			for i := range snapshots {
				snapshots[i].at = clock.TimeOf(turns[i], snapshots[i].at, flat)
			}
		}
	}
	return snapshots, starts, committed, nil
}

// countingBackfilled marks that the minutes of 0% snapshots of counting
// windows, which earlier versions did not attribute, have been added.
const countingBackfilled = "codex_counting_backfilled"

// backfillCountingMinutes runs once. Rollouts read before account tracking
// began may hold a 0% snapshot of a window already counting down, read by an
// earlier version as naming no account. Each such minute goes to the account
// whose recorded window it is. Only missing minutes are added: windows,
// readings and minutes already recorded stay as they are.
func (c *CodexCollector) backfillCountingMinutes(ctx context.Context, homes []string, tracked time.Time) error {
	done, err := c.Store.meta(ctx, countingBackfilled)
	if err != nil || done != "" {
		return err
	}
	for _, home := range homes {
		for _, path := range usage.WalkRollouts(home) {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Only what was already read; the rest is read with the current rules.
			offset, _, err := c.Store.cursor(ctx, path)
			if err != nil {
				return err
			}
			if offset == 0 {
				continue
			}
			snapshots, _, _, err := readSnapshots(path, 0)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			minutes := map[int64]string{}
			for _, snapshot := range snapshots {
				if !snapshot.at.Before(tracked) || snapshot.anchorUsed > 0 || !snapshot.counting() {
					continue
				}
				account, err := c.Store.windowAccount(ctx, snapshot.plan, snapshot.anchorKey, snapshot.anchorReset)
				if err != nil {
					return err
				}
				if account != "" {
					minutes[snapshot.at.Unix()/60*60] = account
				}
			}
			if err := c.Store.putUsageAccounts(ctx, home, minutes, true); err != nil {
				return err
			}
		}
	}
	return c.Store.setMeta(ctx, countingBackfilled, "1")
}

// readRecord returns the next complete line when it may hold a rate-limit
// snapshot or mark a turn, skipping large unrelated records without keeping
// them in memory. A record's type is at its start, so its first fragment says
// whether it marks a turn; a line longer than the buffer is kept, within
// maxLimitRecord, until its end shows whether it holds a snapshot.
func readRecord(reader *bufio.Reader) (line []byte, consumed int64, complete bool, err error) {
	var kept []byte
	relevant, started, turn := false, false, false
	for {
		fragment, readErr := reader.ReadSlice('\n')
		consumed += int64(len(fragment))
		if !started && len(fragment) > 0 {
			turn = usage.TurnLine(fragment)
			relevant = turn || bytes.Contains(fragment, []byte(`"rate_limits"`)) || errors.Is(readErr, bufio.ErrBufferFull)
			started = true
		}
		if relevant && len(kept)+len(fragment) <= maxLimitRecord {
			kept = append(kept, fragment...)
		} else {
			relevant = false
		}
		switch {
		case errors.Is(readErr, bufio.ErrBufferFull):
			continue
		case readErr == nil:
			if relevant && (turn || bytes.Contains(kept, []byte(`"rate_limits"`))) {
				return kept, consumed, true, nil
			}
			return nil, consumed, true, nil
		default:
			// A final line without a newline may still be being written.
			return nil, 0, false, readErr
		}
	}
}

// codexSnapshot is the rate-limit snapshot written with one token count.
type codexSnapshot struct {
	at          time.Time
	plan        string
	limitID     string
	anchorKey   string
	anchorReset time.Time
	anchorUsed  float64
	// anchorMinutes is the length of the longest window.
	anchorMinutes int
	windows       []*codexWindow
}

func parseCodexSnapshot(line []byte) (codexSnapshot, bool) {
	var record codexRecord
	if json.Unmarshal(line, &record) != nil || record.Payload.Type != "token_count" || record.Payload.RateLimits == nil {
		return codexSnapshot{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, record.Timestamp)
	if err != nil {
		return codexSnapshot{}, false
	}
	limits := record.Payload.RateLimits
	// Every account has its own long window, so a snapshot's account is
	// identified by the reset of its longest window, plus the plan.
	var anchor *codexWindow
	for _, window := range []*codexWindow{limits.Primary, limits.Secondary} {
		if window != nil && window.ResetsAt != 0 && (anchor == nil || window.WindowMinutes > anchor.WindowMinutes) {
			anchor = window
		}
	}
	if anchor == nil {
		return codexSnapshot{}, false
	}
	limitID := cmp.Or(limits.LimitID, "codex")
	return codexSnapshot{
		at: at, plan: limits.PlanType, limitID: limitID,
		anchorKey: limitID + ":" + strconv.Itoa(anchor.WindowMinutes), anchorReset: time.Unix(anchor.ResetsAt, 0), anchorUsed: anchor.UsedPercent, anchorMinutes: anchor.WindowMinutes,
		windows: []*codexWindow{limits.Primary, limits.Secondary},
	}, true
}

// observe records a snapshot's windows under account, the one signed in when
// it was written ("" before account tracking began), and returns the account
// that used the token count on the same line, or none when that is not known.
func (c *CodexCollector) observe(ctx context.Context, snapshot codexSnapshot, account string) (usageMinute, error) {
	var err error
	used := usageMinute{minute: snapshot.at.Unix() / 60 * 60, account: account}
	if account == "" {
		// Before tracking, the account is unknown but still distinct: name it
		// after its window until a tracked reading of that window claims it.
		if account, err = c.Store.historyAccount(ctx, snapshot.plan, snapshot.anchorKey, snapshot.anchorReset); err != nil {
			return usageMinute{}, err
		}
		// An untouched window read at 0% keeps sliding and names no account;
		// the conversation's other snapshots do. A window already counting
		// down is that account's, even while its use still rounds to 0%.
		if snapshot.anchorUsed > 0 || snapshot.counting() {
			used.account = account
		}
	} else if err := c.Store.adoptHistory(ctx, account, snapshot.anchorKey, snapshot.anchorReset); err != nil {
		return usageMinute{}, err
	}
	current := map[string]bool{}
	for _, window := range snapshot.windows {
		if window == nil || window.ResetsAt == 0 || window.WindowMinutes == 0 {
			continue
		}
		key := snapshot.limitID + ":" + strconv.Itoa(window.WindowMinutes)
		current[key] = true
		if err := c.Store.Observe(ctx, Observation{
			Provider: Codex, Account: account, Plan: snapshot.plan,
			Key: key, Label: snapshot.limitID, WindowMinutes: window.WindowMinutes,
			UsedPercent: window.UsedPercent, ResetsAt: time.Unix(window.ResetsAt, 0), ObservedAt: snapshot.at,
		}); err != nil {
			return usageMinute{}, err
		}
	}
	// A snapshot lists every window of its limit the account has, so a limit
	// it no longer reports, like a 5-hour one after a change of plan, is gone.
	if err := c.Store.retireLatest(ctx, Codex, account, snapshot.limitID+":", current, snapshot.at); err != nil {
		return usageMinute{}, err
	}
	return used, nil
}

// slidingSlack is how far an untouched window's reset may fall short of a
// full window after the snapshot's time: the snapshot can be written, or
// retimed to its turn's end, a while after Codex read the limit.
const slidingSlack = time.Hour

// counting reports whether the longest window resets clearly sooner than one
// window from the snapshot: it started earlier and is counting down, rather
// than sliding with every reading.
func (s codexSnapshot) counting() bool {
	return s.anchorMinutes > 0 && s.anchorReset.Before(s.at.Add(time.Duration(s.anchorMinutes)*time.Minute-slidingSlack))
}

// switchLag is how long a switch of auth.json can go unnoticed: one
// collection interval, plus the time a pass takes.
const switchLag = 3 * time.Minute

// codexAttribution decides which account wrote each snapshot of one batch.
// The account log says who was signed in, but it learns of a switch only when
// a pass notices it, and Codex may already have written the new account's
// first snapshots by then. A snapshot followed by a switch within switchLag is
// therefore checked against what each account is known to be in.
type codexAttribution struct {
	snapshots []codexSnapshot
	// logged is the account the log names for each snapshot; later lists the
	// accounts it switched to within switchLag after it.
	logged []string
	later  [][]string
	// settled holds, per account, the snapshots with no switch soon after
	// them, which show the windows that account is in.
	settled map[string][]codexSnapshot
}

func (c *CodexCollector) attribution(ctx context.Context, home string, snapshots []codexSnapshot, tracked time.Time) (*codexAttribution, error) {
	a := &codexAttribution{snapshots: snapshots, logged: make([]string, len(snapshots)),
		later: make([][]string, len(snapshots)), settled: map[string][]codexSnapshot{}}
	for i, snapshot := range snapshots {
		if snapshot.at.Before(tracked) {
			continue
		}
		logged, err := c.Store.AccountAt(ctx, Codex, home, snapshot.at)
		if err != nil {
			return nil, err
		}
		a.logged[i] = logged
		switches, err := c.Store.accountSwitches(ctx, Codex, home, snapshot.at, snapshot.at.Add(switchLag))
		if err != nil {
			return nil, err
		}
		for _, next := range switches {
			if next != logged && !slices.Contains(a.later[i], next) {
				a.later[i] = append(a.later[i], next)
			}
		}
		if logged != "" && len(a.later[i]) == 0 {
			a.settled[logged] = append(a.settled[logged], snapshot)
		}
	}
	return a, nil
}

// account returns the account that wrote snapshot i, or "" before tracking.
// Snapshots are resolved in order, after the ones before them were recorded.
// decided is false when a switch followed it and nothing told the accounts
// apart, so the account is the logged one only for want of better.
func (a *codexAttribution) account(ctx context.Context, st *Store, i int) (account string, decided bool, err error) {
	logged := a.logged[i]
	if logged == "" || len(a.later[i]) == 0 {
		return logged, true, nil
	}
	snapshot := a.snapshots[i]
	candidates := append([]string{logged}, a.later[i]...)
	// An account on another plan did not write it.
	var fits []string
	for _, candidate := range candidates {
		plan, err := st.accountPlan(ctx, Codex, candidate)
		if err != nil {
			return "", false, err
		}
		if snapshot.plan == "" || plan == "" || strings.EqualFold(plan, snapshot.plan) {
			fits = append(fits, candidate)
		}
	}
	if len(fits) == 0 {
		fits = candidates
	}
	// The one account already in a window the snapshot reports as used.
	var owners []string
	for _, candidate := range fits {
		owns, err := a.owns(ctx, st, candidate, snapshot)
		if err != nil {
			return "", false, err
		}
		if owns {
			owners = append(owners, candidate)
		}
	}
	switch {
	case len(owners) == 1:
		return owners[0], true, nil
	case len(fits) == 1:
		return fits[0], true, nil
	case slices.Contains(fits, logged):
		return logged, false, nil
	default:
		return fits[0], false, nil
	}
}

// owns reports whether account is known to be in one of the windows snapshot
// reports as used: recorded, or read in this batch while settled.
func (a *codexAttribution) owns(ctx context.Context, st *Store, account string, snapshot codexSnapshot) (bool, error) {
	for _, window := range snapshot.windows {
		if window == nil || window.ResetsAt == 0 || window.WindowMinutes == 0 || window.UsedPercent <= 0 {
			continue
		}
		key, reset := snapshot.limitID+":"+strconv.Itoa(window.WindowMinutes), time.Unix(window.ResetsAt, 0)
		owns, err := st.ownsReset(ctx, Codex, account, key, reset)
		if err != nil || owns {
			return owns, err
		}
		for _, other := range a.settled[account] {
			if other.limitID == snapshot.limitID && other.usesReset(window.WindowMinutes, reset) {
				return true, nil
			}
		}
	}
	return false, nil
}

// usesReset reports whether the snapshot has a used window of this length
// that resets at reset.
func (s codexSnapshot) usesReset(minutes int, reset time.Time) bool {
	for _, window := range s.windows {
		if window != nil && window.WindowMinutes == minutes && window.UsedPercent > 0 &&
			abs64(window.ResetsAt-reset.Unix()) <= int64(resetTolerance.Seconds()) {
			return true
		}
	}
	return false
}

// usageMinute is the account that used Codex in one minute (Unix seconds).
type usageMinute struct {
	minute  int64
	account string
}

// fillUsageAccounts gives the snapshots of one rollout whose account is not
// known the account of the nearest known one before them, else after them:
// a conversation runs under one sign-in.
func fillUsageAccounts(minutes []usageMinute) map[int64]string {
	out := map[int64]string{}
	last := ""
	for _, m := range minutes {
		if m.account != "" {
			last = m.account
		}
		if last != "" {
			out[m.minute] = last
		}
	}
	next := ""
	for i := len(minutes) - 1; i >= 0; i-- {
		if minutes[i].account != "" {
			next = minutes[i].account
		}
		if _, ok := out[minutes[i].minute]; !ok && next != "" {
			out[minutes[i].minute] = next
		}
	}
	return out
}

// codexAccount reads the signed-in identity from a Codex home's auth.json and
// when the file was last written. Only the identity claims are decoded; no
// token is kept.
func codexAccount(home string) (Account, time.Time, bool) {
	path := filepath.Join(home, "auth.json")
	info, err := os.Stat(path)
	if err != nil {
		return Account{}, time.Time{}, false
	}
	account, ok := codexIdentity(path)
	return account, info.ModTime().UTC(), ok
}

func codexIdentity(path string) (Account, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Account{}, false
	}
	var auth struct {
		Tokens struct {
			IDToken   string `json:"id_token"`
			AccountID string `json:"account_id"`
		} `json:"tokens"`
	}
	if json.Unmarshal(data, &auth) != nil {
		return Account{}, false
	}
	parts := strings.Split(auth.Tokens.IDToken, ".")
	if len(parts) < 2 {
		return Account{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Account{}, false
	}
	var claims struct {
		Email string `json:"email"`
		Auth  struct {
			AccountID string `json:"chatgpt_account_id"`
			UserID    string `json:"chatgpt_user_id"`
			PlanType  string `json:"chatgpt_plan_type"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return Account{}, false
	}
	accountID := cmp.Or(claims.Auth.AccountID, auth.Tokens.AccountID)
	id := accountID
	if claims.Auth.UserID != "" {
		// Members of one team workspace share its account id.
		id += "/" + claims.Auth.UserID
	}
	if id == "" {
		id = claims.Email
	}
	return Account{ID: id, Email: claims.Email, Plan: claims.Auth.PlanType}, id != ""
}
