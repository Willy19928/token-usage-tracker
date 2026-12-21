package limits

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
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
	if err := c.rebuildUsageAccounts(ctx, homes, tracked, now); err != nil {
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
		log, err := c.signIns(ctx, home, tracked)
		if err != nil {
			return err
		}
		for _, path := range usage.WalkRollouts(home) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := c.collectFile(ctx, home, path, log, now); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// signIns is the log of the accounts signed in to home, whose entries say
// nothing about the time before tracking began.
func (c *CodexCollector) signIns(ctx context.Context, home string, tracked time.Time) (signInLog, error) {
	entries, err := c.Store.accountLogEntries(ctx, Codex, home)
	return signInLog{entries: entries, tracked: tracked}, err
}

// signInLog is who was signed in to one home, oldest first.
type signInLog struct {
	entries []signIn
	tracked time.Time
}

// at returns the account signed in at t ("" before tracking began), and the
// other accounts the home switched to within switchLag after it. Entries are
// kept to the second.
func (l signInLog) at(t time.Time) (account string, later []string) {
	if t.Before(l.tracked) {
		return "", nil
	}
	t = t.Truncate(time.Second)
	for _, e := range l.entries {
		switch {
		case !e.at.After(t):
			account = e.account
		case !e.at.After(t.Add(switchLag)):
			if e.account != account && !slices.Contains(later, e.account) {
				later = append(later, e.account)
			}
		}
	}
	return account, later
}

// pendingRequest is how long a request that nothing yet tells the account of
// waits for its turn's token count: a tool call can run for many minutes
// between a request and its token count.
const pendingRequest = 2 * time.Hour

func (c *CodexCollector) collectFile(ctx context.Context, home, path string, log signInLog, now time.Time) error {
	info, err := usage.StatRollout(path)
	if err != nil {
		return err
	}
	cursor, err := c.Store.cursor(ctx, path)
	if err != nil {
		return err
	}
	size, modified := info.Size(), info.ModTime().UnixNano()
	if size == cursor.size && cursor.offset == size && cursor.modified == modified {
		return nil
	}
	offset := cursor.offset
	if offset > 0 {
		// Readings are idempotent: a rollout whose read part was rewritten or
		// cut is read again from the start, and so is one that grew since a
		// version that kept nothing to tell by.
		boundary, err := usage.RolloutBoundary(path, offset)
		if err != nil {
			return err
		}
		known := cursor.boundary != "" || size == cursor.size
		if size < offset || !known || (cursor.boundary != "" && boundary != cursor.boundary) {
			offset = 0
		}
	}
	read, err := readRollout(path, offset, cursor.flat)
	if err != nil {
		return err
	}
	times, committed, complete, err := c.usageTimes(ctx, read, log, now)
	if err != nil {
		return err
	}
	if offset > 0 && (read.partial || !complete) {
		if read, err = readRollout(path, 0, false); err != nil {
			return err
		}
		if times, committed, _, err = c.usageTimes(ctx, read, log, now); err != nil {
			return err
		}
		offset = 0
	}
	if err := c.Store.putUsageAccounts(ctx, home, times); err != nil {
		return err
	}
	boundary, err := usage.RolloutBoundary(path, committed)
	if err != nil {
		return err
	}
	return c.Store.putCursor(ctx, path, fileCursor{offset: committed, size: size, modified: modified, boundary: boundary,
		flat: read.flat || (offset > 0 && cursor.flat)})
}

// usageTimes records the snapshots of a read rollout and returns which
// account used Codex at each of its times, and the offset up to which the
// rollout is done with: a record that has to wait is read again next pass.
// complete is false when a time's account may be told by what comes before the
// part read.
func (c *CodexCollector) usageTimes(ctx context.Context, read rolloutRead, log signInLog, now time.Time) (times map[int64]string, committed int64, complete bool, err error) {
	if read.partial {
		return nil, read.committed, false, nil
	}
	committed = read.committed
	points := read.points
	attribution := attribute(points, log)
	for i := range points {
		snapshot := points[i].snapshot
		if snapshot == nil {
			continue
		}
		account, decided, err := attribution.account(ctx, c.Store, i)
		if err != nil {
			return nil, 0, false, err
		}
		if !decided && now.Sub(points[i].at) < switchLag {
			// Written just before a switch, with nothing yet to tell whose it
			// is: read it again next pass, when the snapshots after the switch
			// show which windows the new account is in.
			committed = points[i].start
			points = points[:i]
			break
		}
		if points[i].account, err = c.observe(ctx, *snapshot, points[i].at, account); err != nil {
			return nil, 0, false, err
		}
	}
	times, waiting, complete := attribution.usageAccounts(points, now)
	if waiting < len(points) {
		committed = points[waiting].start
	}
	return times, committed, complete, nil
}

// usagePoint is a time a rollout shows Codex in use: a token count with its
// rate-limit snapshot, or a request, whose own record names no account.
type usagePoint struct {
	at       time.Time
	turn     string
	snapshot *codexSnapshot
	// start is where the record starts.
	start int64
	// account used Codex then, once known.
	account string
}

// rolloutRead is what a rollout holds from some offset on.
type rolloutRead struct {
	points []usagePoint
	// committed is the offset up to which complete lines were read.
	committed int64
	// flat is set when a record has the rollout's opening time: Codex rewrote
	// it with that one time on every record.
	flat bool
	// partial is set when only the part of such a rollout before offset tells
	// when a record happened, or holds records a turn that ended in this part
	// times: the rollout must be read from its start.
	partial bool
}

// readRollout reads the rate-limit snapshots and requests of a rollout from
// offset. flat says the part before offset has records at the opening time.
func readRollout(path string, offset int64, flat bool) (rolloutRead, error) {
	reader, err := usage.OpenRolloutAt(path, offset)
	if err != nil {
		return rolloutRead{}, err
	}
	defer reader.Close()
	buffered := bufio.NewReaderSize(reader, 256<<10)
	out := rolloutRead{committed: offset}
	var clock usage.TurnClock
	for {
		line, consumed, complete, err := usage.ReadRecord(buffered)
		if err != nil && !errors.Is(err, io.EOF) {
			return rolloutRead{}, err
		}
		if !complete {
			break
		}
		if len(line) > 0 {
			ended := clock.Observe(line)
			if flat && ended != "" && !clock.Started(ended) {
				out.partial = true
			}
			point := usagePoint{start: out.committed, turn: clock.Turn()}
			if snapshot, at, ok := parseCodexSnapshot(line); ok {
				point.at, point.snapshot = at, &snapshot
				out.points = append(out.points, point)
			} else if at, turn, ok := parseCodexRequest(line); ok {
				point.at, point.turn = at, cmp.Or(turn, point.turn)
				out.points = append(out.points, point)
			}
		}
		out.committed += consumed
		if err != nil {
			break
		}
	}
	if len(out.points) == 0 {
		return out, nil
	}
	// A rollout Codex rewrote repeats its session_meta time on every record;
	// each record takes the time its turn reports instead, which is unknown
	// here for a turn that began before offset.
	opened, ok := usage.RolloutOpenedAt(path)
	if !ok {
		return out, nil
	}
	for i := range out.points {
		p := &out.points[i]
		if !p.at.Equal(opened) {
			continue
		}
		out.flat = true
		p.at = clock.TimeOf(p.turn, p.at, opened)
		if offset > 0 && p.at.Equal(opened) {
			out.partial = true
		}
	}
	return out, nil
}

// parseCodexRequest reads a request's own record, or the copy a compaction
// carries of its request's: when it was written, and its turn.
func parseCodexRequest(line []byte) (time.Time, string, bool) {
	type request struct {
		TurnID string `json:"turn_id"`
	}
	var record struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			request
			Compaction *request `json:"latest_token_usage_record"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &record) != nil {
		return time.Time{}, "", false
	}
	turn := record.Payload.TurnID
	switch {
	case record.Type == "compacted" && record.Payload.Compaction != nil:
		turn = record.Payload.Compaction.TurnID
	case record.Type != "token_usage_record":
		return time.Time{}, "", false
	}
	at, err := time.Parse(time.RFC3339Nano, record.Timestamp)
	return at, turn, err == nil
}

// rebuildUsageAccounts runs once: 1.1.24 gave some requests the account that
// used their conversation before a switch. Each rollout already read is read
// again up to where it was, and its times are recorded afresh by the current
// rules; what follows is read with them anyway. Times of rollouts that are
// gone, and the minutes versions before 1.1.24 recorded, stay.
func (c *CodexCollector) rebuildUsageAccounts(ctx context.Context, homes []string, tracked, now time.Time) error {
	const key = "codex_usage_accounts_rebuilt"
	done, err := c.Store.meta(ctx, key)
	if err != nil || done != "" {
		return err
	}
	for _, home := range homes {
		log, err := c.signIns(ctx, home, tracked)
		if err != nil {
			return err
		}
		times := map[int64]string{}
		for _, path := range usage.WalkRollouts(home) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := c.rebuildFile(ctx, path, log, now, times); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := c.Store.putUsageAccounts(ctx, home, times); err != nil {
			return err
		}
	}
	return c.Store.setMeta(ctx, key, "1")
}

func (c *CodexCollector) rebuildFile(ctx context.Context, path string, log signInLog, now time.Time, times map[int64]string) error {
	cursor, err := c.Store.cursor(ctx, path)
	if err != nil || cursor.offset == 0 {
		return err
	}
	read, err := readRollout(path, 0, false)
	if err != nil {
		return err
	}
	points := read.points
	if end := slices.IndexFunc(points, func(p usagePoint) bool { return p.start >= cursor.offset }); end >= 0 {
		points = points[:end]
	}
	attribution := attribute(points, log)
	for i := range points {
		if points[i].snapshot == nil {
			continue
		}
		account, _, err := attribution.account(ctx, c.Store, i)
		if err != nil {
			return err
		}
		if _, points[i].account, err = c.identify(ctx, *points[i].snapshot, points[i].at, account); err != nil {
			return err
		}
	}
	found, _, _ := attribution.usageAccounts(points, now)
	maps.Copy(times, found)
	if read.flat && !cursor.flat {
		cursor.flat = true
		return c.Store.putCursor(ctx, path, cursor)
	}
	return nil
}

// codexSnapshot is the rate-limit snapshot written with one token count.
type codexSnapshot struct {
	plan        string
	limitID     string
	anchorKey   string
	anchorReset time.Time
	anchorUsed  float64
	// anchorMinutes is the length of the longest window.
	anchorMinutes int
	windows       []*codexWindow
}

func parseCodexSnapshot(line []byte) (codexSnapshot, time.Time, bool) {
	var record codexRecord
	if json.Unmarshal(line, &record) != nil || record.Payload.Type != "token_count" || record.Payload.RateLimits == nil {
		return codexSnapshot{}, time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, record.Timestamp)
	if err != nil {
		return codexSnapshot{}, time.Time{}, false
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
		return codexSnapshot{}, time.Time{}, false
	}
	limitID := cmp.Or(limits.LimitID, "codex")
	return codexSnapshot{
		plan: limits.PlanType, limitID: limitID,
		anchorKey: limitID + ":" + strconv.Itoa(anchor.WindowMinutes), anchorReset: time.Unix(anchor.ResetsAt, 0), anchorUsed: anchor.UsedPercent, anchorMinutes: anchor.WindowMinutes,
		windows: []*codexWindow{limits.Primary, limits.Secondary},
	}, at, true
}

// identify names the account a snapshot taken at at is recorded under, given
// the one signed in then ("" before account tracking began), and the account
// that used the token count on the same line, or none when that is not known.
func (c *CodexCollector) identify(ctx context.Context, snapshot codexSnapshot, at time.Time, signedIn string) (account, used string, err error) {
	if signedIn != "" {
		return signedIn, signedIn, nil
	}
	// Before tracking, the account is unknown but still distinct: name it
	// after its window until a tracked reading of that window claims it.
	if account, err = c.Store.historyAccount(ctx, snapshot.plan, snapshot.anchorKey, snapshot.anchorReset); err != nil {
		return "", "", err
	}
	// An untouched window read at 0% keeps sliding and names no account; the
	// conversation's other snapshots do. A window already counting down is
	// that account's, even while its use still rounds to 0%.
	if snapshot.anchorUsed > 0 || snapshot.counting(at) {
		used = account
	}
	return account, used, nil
}

// observe records a snapshot's windows and returns the account that used its
// token count, as identify does.
func (c *CodexCollector) observe(ctx context.Context, snapshot codexSnapshot, at time.Time, signedIn string) (string, error) {
	account, used, err := c.identify(ctx, snapshot, at, signedIn)
	if err != nil {
		return "", err
	}
	if signedIn != "" {
		if err := c.Store.adoptHistory(ctx, account, snapshot.plan, snapshot.anchorKey, snapshot.anchorReset); err != nil {
			return "", err
		}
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
			UsedPercent: window.UsedPercent, ResetsAt: time.Unix(window.ResetsAt, 0), ObservedAt: at,
		}); err != nil {
			return "", err
		}
	}
	// A snapshot lists every window of its limit the account has, so a limit
	// it no longer reports, like a 5-hour one after a change of plan, is gone.
	return used, c.Store.retireLatest(ctx, Codex, account, snapshot.limitID+":", current, at)
}

// slidingSlack is how far an untouched window's reset may fall short of a
// full window after the snapshot's time: the snapshot can be written, or
// retimed to its turn's end, a while after Codex read the limit.
const slidingSlack = time.Hour

// counting reports whether the longest window resets clearly sooner than one
// window from the snapshot's time: it started earlier and is counting down,
// rather than sliding with every reading.
func (s codexSnapshot) counting(at time.Time) bool {
	return s.anchorMinutes > 0 && s.anchorReset.Before(at.Add(time.Duration(s.anchorMinutes)*time.Minute-slidingSlack))
}

// switchLag is how long a switch of auth.json can go unnoticed: one
// collection interval, plus the time a pass takes.
const switchLag = 3 * time.Minute

// codexAttribution decides which account wrote each point of one batch. The
// account log says who was signed in, but it learns of a switch only when a
// pass notices it, and Codex may already have written the new account's first
// snapshots by then. A snapshot followed by a switch within switchLag is
// therefore checked against what each account is known to be in.
type codexAttribution struct {
	points []usagePoint
	// logged is the account the log names for each point; later lists the
	// accounts it switched to within switchLag after it.
	logged []string
	later  [][]string
	// settled holds, per account, the snapshots with no switch soon after
	// them, which show the windows that account is in.
	settled map[string][]*codexSnapshot
}

func attribute(points []usagePoint, log signInLog) *codexAttribution {
	a := &codexAttribution{points: points, logged: make([]string, len(points)),
		later: make([][]string, len(points)), settled: map[string][]*codexSnapshot{}}
	for i, p := range points {
		a.logged[i], a.later[i] = log.at(p.at)
		if account := a.logged[i]; p.snapshot != nil && account != "" && len(a.later[i]) == 0 {
			a.settled[account] = append(a.settled[account], p.snapshot)
		}
	}
	return a
}

// account returns the account that wrote the snapshot of point i, or "" before tracking.
// Snapshots are resolved in order, after the ones before them were recorded.
// decided is false when a switch followed it and nothing told the accounts
// apart, so the account is the logged one only for want of better.
func (a *codexAttribution) account(ctx context.Context, st *Store, i int) (account string, decided bool, err error) {
	logged := a.logged[i]
	if logged == "" || len(a.later[i]) == 0 {
		return logged, true, nil
	}
	snapshot := a.points[i].snapshot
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
func (a *codexAttribution) owns(ctx context.Context, st *Store, account string, snapshot *codexSnapshot) (bool, error) {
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
func (s *codexSnapshot) usesReset(minutes int, reset time.Time) bool {
	for _, window := range s.windows {
		if window != nil && window.WindowMinutes == minutes && window.UsedPercent > 0 &&
			abs64(window.ResetsAt-reset.Unix()) <= int64(resetTolerance.Seconds()) {
			return true
		}
	}
	return false
}

// usageAccounts names the account that used Codex at the time of each point,
// a prefix of the batch whose snapshots' accounts are known. A point with none
// of its own takes the account signed in then, once no switch can still turn
// up that was made within switchLag of it; else that of the next token count
// of its turn, which reports the same request. Before tracking, a token count
// with neither takes the account of the one before it. A request with neither
// waits for one, and after pendingRequest takes the log's account, or else
// that of the nearest token count, the one before first.
//
// waiting is the first point that waits, or the number of points. complete is
// false when some point is left with no account.
func (a *codexAttribution) usageAccounts(points []usagePoint, now time.Time) (times map[int64]string, waiting int, complete bool) {
	times, waiting, complete = map[int64]string{}, len(points), true
	next := make([]*usagePoint, len(points))
	var following *usagePoint
	for i := len(points) - 1; i >= 0; i-- {
		next[i] = following
		if points[i].account != "" {
			following = &points[i]
		}
	}
	last := ""
	for i, p := range points {
		account, age := p.account, now.Sub(p.at)
		switch {
		case account != "":
			last = account
		case a.logged[i] != "" && len(a.later[i]) == 0 && age >= switchLag:
			account = a.logged[i]
		case next[i] != nil && p.sameTurn(*next[i]):
			account = next[i].account
		case p.snapshot != nil && last != "":
			account = last
		case age < pendingRequest:
			waiting = min(waiting, i)
			continue
		default:
			account = cmp.Or(a.logged[i], last)
			if account == "" && next[i] != nil {
				account = next[i].account
			}
		}
		if account == "" {
			complete = false
			continue
		}
		times[p.at.Unix()] = account
	}
	return times, waiting, complete
}

// sameTurn reports whether a later token count belongs to the point's turn.
// Where a turn is not named, a request's is the one that came soon enough.
func (p usagePoint) sameTurn(count usagePoint) bool {
	if p.turn != "" && count.turn != "" {
		return p.turn == count.turn
	}
	return p.snapshot == nil && count.at.Sub(p.at) < pendingRequest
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
