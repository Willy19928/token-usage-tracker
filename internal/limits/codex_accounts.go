package limits

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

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

// switchLag is how long a switch of auth.json can go unnoticed: one
// collection interval, plus the time a pass takes.
const switchLag = 3 * time.Minute

// pendingRequest is how long a request that nothing yet tells the account of
// waits for its turn's token count: a tool call can run for many minutes
// between a request and its token count.
const pendingRequest = 2 * time.Hour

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
		if window.UsedPercent <= 0 {
			continue
		}
		key, reset := snapshot.key(window), time.Unix(window.ResetsAt, 0)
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
