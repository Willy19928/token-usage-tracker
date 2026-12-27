package limits

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tokenusage/internal/fspath"
)

// Claude Code's own OAuth settings; the token is refreshed exactly the way
// Claude Code refreshes it.
const (
	claudeUsageURL   = "https://api.anthropic.com/api/oauth/usage"
	claudeProfileURL = "https://api.anthropic.com/api/oauth/profile"
	claudeTokenURL   = "https://platform.claude.com/v1/oauth/token"
	claudeClientID   = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	claudeOAuthBeta  = "oauth-2025-04-20"
	// Refresh this long before expiry so a poll never uses a dying token.
	claudeRefreshMargin = 10 * time.Minute
	claudeTimeout       = 20 * time.Second
)

// ErrClaudeSignedOut means Claude Code has no saved login on this computer.
var ErrClaudeSignedOut = errors.New("claude code is not signed in")

var errClaudeUnauthorized = errors.New("claude usage: HTTP 401")

// ClaudeCollector polls the official usage endpoint with the login Claude
// Code saved, refreshing that login when it is about to expire.
type ClaudeCollector struct {
	Store     *Store
	ConfigDir string
	Client    *http.Client
	Now       func() time.Time
	UsageURL  string
	TokenURL  string
	Profile   string

	profileFor string
	account    Account
}

type claudeLimit struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    *string  `json:"resets_at"`
}

// claudeLimits are the windows the usage endpoint reports by name.
var claudeLimits = []struct {
	key     string
	minutes int
}{
	{"five_hour", 300}, {"seven_day", 10080}, {"seven_day_opus", 10080},
	{"seven_day_sonnet", 10080}, {"seven_day_oauth_apps", 10080}, {"seven_day_cowork", 10080},
}

// claudeConfigDir is the configuration folder CLAUDE_CONFIG_DIR sets, or "".
// Of several, which only this program takes, it is the first with a login.
func claudeConfigDir() string {
	dirs := fspath.SplitList(os.Getenv("CLAUDE_CONFIG_DIR"))
	for _, dir := range dirs {
		if _, err := os.Stat(filepath.Join(dir, claudeCredentials)); err == nil {
			return dir
		}
	}
	return cmp.Or(dirs...)
}

// claudeCredentials is the file Claude Code keeps its login in.
const claudeCredentials = ".credentials.json"

func (c *ClaudeCollector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *ClaudeCollector) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: claudeTimeout}
}

// configFile is a file Claude Code keeps in its configuration folder when one
// is set, and otherwise in fallback, under the home folder.
func (c *ClaudeCollector) configFile(fallback, name string) string {
	dir := cmp.Or(c.ConfigDir, claudeConfigDir())
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, fallback)
	}
	return filepath.Join(dir, name)
}

func (c *ClaudeCollector) credentialsPath() string { return c.configFile(".claude", claudeCredentials) }

// statePath is Claude Code's state file, which is in the home folder itself.
func (c *ClaudeCollector) statePath() string { return c.configFile("", ".claude.json") }

// localAccount reads the signed-in account Claude Code keeps in its state
// file. Only the account's identity and plan are read.
func (c *ClaudeCollector) localAccount() (Account, bool) {
	var state struct {
		OAuthAccount struct {
			AccountUUID      string `json:"accountUuid"`
			EmailAddress     string `json:"emailAddress"`
			OrganizationUUID string `json:"organizationUuid"`
			OrganizationType string `json:"organizationType"`
			OrganizationTier string `json:"organizationRateLimitTier"`
			SeatTier         any    `json:"seatTier"`
		} `json:"oauthAccount"`
	}
	if fspath.ReadJSON(c.statePath(), &state) != nil || state.OAuthAccount.AccountUUID == "" {
		return Account{}, false
	}
	a := state.OAuthAccount
	id := a.AccountUUID
	if a.OrganizationUUID != "" {
		id += "/" + a.OrganizationUUID
	}
	seat, _ := a.SeatTier.(string)
	return Account{ID: id, Email: a.EmailAddress, Plan: claudePlanLabel("", a.OrganizationType, a.OrganizationTier, seat, false, false)}, true
}

// Collect takes one reading of every reported window.
func (c *ClaudeCollector) Collect(ctx context.Context) error {
	token, err := c.accessToken(ctx, "")
	if err != nil {
		return err
	}
	if token, err = c.readAccount(ctx, token); err != nil {
		return err
	}
	var body map[string]json.RawMessage
	err = c.get(ctx, cmp.Or(c.UsageURL, claudeUsageURL), token, &body)
	if errors.Is(err, errClaudeUnauthorized) {
		// The saved expiry can be wrong, for example after another program
		// refreshed the login, and the login saved now may be another
		// account's: take it, read its account again and retry once.
		if token, err = c.accessToken(ctx, token); err == nil {
			c.profileFor = ""
			if token, err = c.readAccount(ctx, token); err == nil {
				err = c.get(ctx, cmp.Or(c.UsageURL, claudeUsageURL), token, &body)
			}
		}
	}
	if err != nil {
		return err
	}
	now := c.now().UTC()
	if c.account.ID != "" {
		if err := c.Store.RecordAccount(ctx, Claude, "", c.account, now); err != nil {
			return err
		}
	}
	meters := claudeRows(body)
	if len(meters) == 0 {
		if named := claudeNamedLimits(body); named != nil {
			meters = named
		}
	}
	if meters == nil {
		return errors.New("回應沒有說明用量額度")
	}
	current := map[string]bool{}
	for _, meter := range meters {
		o := meter.Observation
		current[o.Key] = true
		o.Provider, o.Account, o.Plan, o.ObservedAt = Claude, c.account.ID, c.account.Plan, now
		switch {
		case meter.unused:
			err = c.Store.ObserveUnused(ctx, o)
		case o.ResetsAt.IsZero():
			err = c.Store.StillReported(ctx, Claude, o.Account, o.Key, now)
		default:
			err = c.Store.Observe(ctx, o)
		}
		if err != nil {
			return err
		}
	}
	// A reply lists every meter the account has, so one it leaves out is gone,
	// and so are all when it says there are none.
	return c.Store.retireLatest(ctx, Claude, c.account.ID, "", current, now)
}

// claudeRow is one meter of the usage endpoint's limits[]: the server decides
// which meters apply, so plan-specific ones (such as a model's own weekly
// limit on Max plans) appear without client changes.
type claudeRow struct {
	Kind     string          `json:"kind"`
	Group    string          `json:"group"`
	Percent  *float64        `json:"percent"`
	ResetsAt *string         `json:"resets_at"`
	Scope    json.RawMessage `json:"scope"`
}

// claudeMeter is what the endpoint tells of one limit. One that has no
// percentage or no reset for now, as before its first use, is still a limit of
// the account, and its observation has no reset.
type claudeMeter struct {
	Observation
	// unused is set for one at 0% with no reset: none of its windows runs.
	unused bool
}

func claudeReading(key, label string, minutes int, percent *float64, resetsAt *string) claudeMeter {
	m := claudeMeter{Observation: Observation{Key: key, Label: label, WindowMinutes: minutes}}
	switch {
	case percent == nil:
	case resetsAt != nil && strings.TrimSpace(*resetsAt) != "":
		m.UsedPercent = *percent
		m.ResetsAt, _ = time.Parse(time.RFC3339Nano, *resetsAt)
	default:
		m.unused = *percent == 0
	}
	return m
}

// claudeMinutes is the length of a meter's window, or 0 when neither its group
// nor its kind names it.
func claudeMinutes(group, kind string) int {
	for _, name := range []string{group, kind} {
		switch {
		case name == "session" || strings.HasPrefix(name, "session_"):
			return 300
		case name == "weekly" || strings.HasPrefix(name, "weekly_"):
			return 10080
		}
	}
	return 0
}

// claudeRows reads limits[]; nil when the reply has no such list, or one that
// names nothing.
func claudeRows(body map[string]json.RawMessage) []claudeMeter {
	raw, ok := body["limits"]
	var rows []claudeRow
	if !ok || json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil
	}
	if len(rows) == 0 {
		return []claudeMeter{}
	}
	var out []claudeMeter
	for _, row := range rows {
		if row.Kind == "" {
			continue
		}
		// The two plan-wide meters keep the names of the endpoint's fields.
		key, label := row.Kind, row.Kind
		switch row.Kind {
		case "session":
			key, label = "five_hour", "five_hour"
		case "weekly_all":
			key, label = "seven_day", "seven_day"
		default:
			if id, name := claudeScope(row.Scope); id != "" {
				key, label = row.Kind+":"+id, cmp.Or(name, id)
			}
		}
		out = append(out, claudeReading(key, label, claudeMinutes(row.Group, row.Kind), row.Percent, row.ResetsAt))
	}
	return out
}

// claudeScope names what a scoped meter is for, a model or a surface.
func claudeScope(raw json.RawMessage) (id, label string) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, text
	}
	var scope map[string]any
	if json.Unmarshal(raw, &scope) != nil {
		return "", ""
	}
	// The endpoint nests the name under what the meter is for, such as
	// {"model":{"id":null,"display_name":"Fable"},"surface":null}.
	for _, kind := range []string{"model", "surface"} {
		if inner, ok := scope[kind].(map[string]any); ok {
			scope = inner
			break
		}
	}
	pick := func(names ...string) string {
		for _, name := range names {
			if value, ok := scope[name].(string); ok && value != "" {
				return value
			}
		}
		return ""
	}
	id = pick("id", "key", "model", "surface", "name", "value")
	label = pick("display_label", "display_name", "label", "name")
	return cmp.Or(id, strings.ToLower(label)), label
}

// claudeNamedLimits reads the endpoint's named fields, for replies that
// predate limits[]; nil when the reply has none of them.
func claudeNamedLimits(body map[string]json.RawMessage) []claudeMeter {
	var out []claudeMeter
	for _, limit := range claudeLimits {
		var value *claudeLimit
		if raw, ok := body[limit.key]; !ok || json.Unmarshal(raw, &value) != nil {
			continue
		}
		if out == nil {
			out = []claudeMeter{}
		}
		// A limit the account does not have is null.
		if value != nil {
			out = append(out, claudeReading(limit.key, limit.key, limit.minutes, value.Utilization, value.ResetsAt))
		}
	}
	return out
}

// readAccount sets the account the login of token belongs to, unless it was
// read for token already, and returns the token to use: a rejected one is
// refreshed first. Readings are kept only under the account they belong to:
// one without it would show as a separate, unrecorded account.
func (c *ClaudeCollector) readAccount(ctx context.Context, token string) (string, error) {
	if c.profileFor == token {
		return token, nil
	}
	account, err := c.fetchProfile(ctx, token)
	if errors.Is(err, errClaudeUnauthorized) {
		// Without a refreshed login the usage request fails the same way.
		if token, err = c.accessToken(ctx, token); err != nil {
			return "", err
		}
		account, err = c.fetchProfile(ctx, token)
	}
	if err == nil && account.ID == "" {
		err = errors.New("沒有帳號識別碼")
	}
	if err == nil {
		c.account, c.profileFor = account, token
		return token, nil
	}
	// The profile request can fail or hang for a while. Claude Code keeps the
	// signed-in account in its own state file; use it, and ask for the
	// profile again next pass. With neither, this pass records nothing.
	local, ok := c.localAccount()
	if !ok {
		return "", fmt.Errorf("claude profile: %w", err)
	}
	c.account, c.profileFor = local, ""
	return token, nil
}

// accessToken returns a valid access token, refreshing and saving the login
// first when it expires soon or is rejected, the token a request was just
// refused with. A rejected token is refreshed only while it is still the
// saved one: Claude Code may have refreshed the login meanwhile, and a
// refresh token works only once. Every field Claude Code keeps is preserved.
func (c *ClaudeCollector) accessToken(ctx context.Context, rejected string) (string, error) {
	path := c.credentialsPath()
	_, oauth, _, err := loadClaudeLogin(path)
	if err != nil {
		return "", err
	}
	access, _ := oauth["accessToken"].(string)
	refresh, _ := oauth["refreshToken"].(string)
	expires, _ := oauth["expiresAt"].(float64)
	if access == "" {
		return "", ErrClaudeSignedOut
	}
	if access != rejected && (expires == 0 || c.now().Add(claudeRefreshMargin).Before(time.UnixMilli(int64(expires)))) {
		return access, nil
	}
	if refresh == "" {
		return "", fmt.Errorf("claude login expired and has no refresh token")
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	request := map[string]any{"grant_type": "refresh_token", "refresh_token": refresh, "client_id": claudeClientID}
	if scopes, ok := oauth["scopes"].([]any); ok && len(scopes) > 0 {
		names := make([]string, 0, len(scopes))
		for _, scope := range scopes {
			if name, ok := scope.(string); ok {
				names = append(names, name)
			}
		}
		request["scope"] = strings.Join(names, " ")
	}
	// Once sent, the refresh uses up the old refresh token, so stopping does
	// not end it before the new login is saved.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claudeTimeout)
	defer cancel()
	payload, _ := json.Marshal(request)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cmp.Or(c.TokenURL, claudeTokenURL), strings.NewReader(string(payload)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		if code := oauthErrorCode(data); code != "" {
			return "", fmt.Errorf("claude token refresh: HTTP %d (%s)", res.StatusCode, code)
		}
		return "", fmt.Errorf("claude token refresh: HTTP %d", res.StatusCode)
	}
	var refreshed struct {
		AccessToken           string `json:"access_token"`
		RefreshToken          string `json:"refresh_token"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	}
	if err := json.Unmarshal(data, &refreshed); err != nil || refreshed.AccessToken == "" || refreshed.ExpiresIn <= 0 {
		return "", fmt.Errorf("claude token refresh: unexpected response")
	}
	// The refresh has used up the old refresh token: from here on the new
	// login must reach the disk, or Claude Code is signed out.
	now := c.now()
	owned := map[string]any{
		"accessToken":  refreshed.AccessToken,
		"refreshToken": cmp.Or(refreshed.RefreshToken, refresh),
		"expiresAt":    now.Add(time.Duration(refreshed.ExpiresIn) * time.Second).UnixMilli(),
	}
	if refreshed.RefreshTokenExpiresIn > 0 {
		owned["refreshTokenExpiresAt"] = now.Add(time.Duration(refreshed.RefreshTokenExpiresIn) * time.Second).UnixMilli()
	}
	// Re-read right before writing so a concurrent Claude Code save wins
	// for every field this refresh does not own. A login that changed
	// meanwhile, refreshed by Claude Code or another sign-in, is newer than
	// this refresh and stays.
	file, oauth, onDisk, err := loadClaudeLogin(path)
	if err != nil {
		return "", err
	}
	if current, _ := oauth["refreshToken"].(string); current != refresh {
		access, _ := oauth["accessToken"].(string)
		if access == "" {
			return "", ErrClaudeSignedOut
		}
		return access, nil
	}
	for key, value := range owned {
		oauth[key] = value
	}
	file["claudeAiOauth"] = oauth
	if _, err := saveClaudeLogin(path, file, &claudePending{Replaces: onDisk, OAuth: owned}); err != nil {
		return "", err
	}
	return refreshed.AccessToken, nil
}

// oauthErrorCode returns the error code of a failed token request, such as
// invalid_grant, and nothing else of the reply.
func oauthErrorCode(body []byte) string {
	var reply struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &reply) != nil {
		return ""
	}
	var code string
	if json.Unmarshal(reply.Error, &code) != nil {
		var nested struct {
			Type string `json:"type"`
		}
		json.Unmarshal(reply.Error, &nested)
		code = nested.Type
	}
	if len(code) == 0 || len(code) > 40 {
		return ""
	}
	for _, r := range code {
		if (r < 'a' || r > 'z') && r != '_' {
			return ""
		}
	}
	return code
}

// claudePendingName keeps a refreshed login that could not be written to the
// credentials file yet, for example while another program held it open.
const claudePendingName = ".credentials.pending.json"

// claudePending is a refreshed login waiting to be saved: the fields the
// refresh set, and the refresh token the credentials file held when it ran.
// It applies only while the file still holds that token; once Claude Code
// saves a login of its own, the pending one is stale.
type claudePending struct {
	Replaces string         `json:"replaces"`
	OAuth    map[string]any `json:"oauth"`
}

func claudePendingPath(path string) string {
	return filepath.Join(filepath.Dir(path), claudePendingName)
}

// loadClaudeLogin reads the credentials with any pending refreshed login
// applied, saving it now when the file can be written. onDisk is the refresh
// token the file itself holds, which is older than the login's while the
// pending one still waits.
func loadClaudeLogin(path string) (file, oauth map[string]any, onDisk string, err error) {
	file, oauth, err = readClaudeCredentials(path)
	if err != nil {
		return nil, nil, "", err
	}
	onDisk, _ = oauth["refreshToken"].(string)
	pendingPath := claudePendingPath(path)
	data, err := os.ReadFile(pendingPath)
	if errors.Is(err, os.ErrNotExist) {
		return file, oauth, onDisk, nil
	}
	if err != nil {
		return nil, nil, "", err
	}
	var pending claudePending
	if json.Unmarshal(data, &pending) != nil || pending.Replaces != onDisk || len(pending.OAuth) == 0 {
		// Claude Code has saved a login of its own since; it wins.
		os.Remove(pendingPath)
		return file, oauth, onDisk, nil
	}
	for key, value := range pending.OAuth {
		oauth[key] = value
	}
	file["claudeAiOauth"] = oauth
	saved, err := saveClaudeLogin(path, file, nil)
	if saved {
		onDisk, _ = oauth["refreshToken"].(string)
	}
	return file, oauth, onDisk, err
}

// saveClaudeLogin writes the credentials file. When it cannot be replaced,
// pending (the refreshed login, when this save is a refresh) is kept beside it
// first and the file is then overwritten in place; when that fails too, the
// pending login is saved on a later pass. Either way the new login is on disk
// before this returns without an error; saved says whether it is in the
// credentials file itself.
func saveClaudeLogin(path string, file map[string]any, pending *claudePending) (saved bool, err error) {
	data, err := json.Marshal(file)
	if err != nil {
		return false, err
	}
	pendingPath := claudePendingPath(path)
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	replaceErr := replaceFile(path, data, mode)
	if replaceErr == nil {
		os.Remove(pendingPath)
		return true, nil
	}
	if pending != nil {
		kept, err := json.Marshal(pending)
		if err == nil {
			err = replaceFile(pendingPath, kept, 0o600)
		}
		if err != nil {
			return false, fmt.Errorf("save refreshed claude login: %v; keep it aside: %w", replaceErr, err)
		}
	}
	if err := overwriteFile(path, data); err != nil {
		log.Printf("claude limits: credentials file is busy (%v); the refreshed login is kept in %s until it can be saved", replaceErr, claudePendingName)
		return false, nil
	}
	os.Remove(pendingPath)
	return true, nil
}

func readClaudeCredentials(path string) (map[string]any, map[string]any, error) {
	var file map[string]any
	if err := fspath.ReadJSON(path, &file); errors.Is(err, os.ErrNotExist) {
		return nil, nil, ErrClaudeSignedOut
	} else if err != nil {
		return nil, nil, fmt.Errorf("claude credentials: %w", err)
	}
	oauth, ok := file["claudeAiOauth"].(map[string]any)
	if !ok {
		return nil, nil, ErrClaudeSignedOut
	}
	return file, oauth, nil
}

// Replaced by tests with writes that fail as they do on a file held open.
var (
	replaceFile   = fspath.WriteFile
	overwriteFile = overwriteInPlace
)

// overwriteInPlace writes data over an existing file, which works where
// replacing it does not: some programs open a file without letting it be
// renamed over, yet still let it be written.
func overwriteInPlace(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func (c *ClaudeCollector) get(ctx context.Context, url, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", claudeOAuthBeta)
	req.Header.Set("User-Agent", "token-usage-tracker")
	res, err := c.client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		return errClaudeUnauthorized
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("claude usage: HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}

func (c *ClaudeCollector) fetchProfile(ctx context.Context, token string) (Account, error) {
	var profile struct {
		Account struct {
			UUID  string `json:"uuid"`
			Email string `json:"email"`
			Max   bool   `json:"has_claude_max"`
			Pro   bool   `json:"has_claude_pro"`
		} `json:"account"`
		Organization struct {
			UUID            string `json:"uuid"`
			Type            string `json:"organization_type"`
			RateLimitTier   string `json:"rate_limit_tier"`
			PlanDisplayName string `json:"plan_display_name"`
			SeatTier        any    `json:"seat_tier"`
		} `json:"organization"`
	}
	if err := c.get(ctx, cmp.Or(c.Profile, claudeProfileURL), token, &profile); err != nil {
		return Account{}, err
	}
	id := profile.Account.UUID
	if profile.Organization.UUID != "" {
		id += "/" + profile.Organization.UUID
	}
	seat, _ := profile.Organization.SeatTier.(string)
	plan := claudePlanLabel(profile.Organization.PlanDisplayName, profile.Organization.Type,
		profile.Organization.RateLimitTier, seat, profile.Account.Max, profile.Account.Pro)
	return Account{ID: id, Email: profile.Account.Email, Plan: plan}, nil
}

// claudePlanLabel names the plan the way Claude does: the server's own display
// name when it sends one, else the organization type with the Max usage tier
// (5x, 20x) or the Team/Enterprise seat type.
func claudePlanLabel(display, orgType, rateTier, seatTier string, max, pro bool) string {
	if display = strings.TrimSpace(display); display != "" {
		return display
	}
	plan := map[string]string{"claude_max": "Max", "claude_pro": "Pro", "claude_team": "Team", "claude_enterprise": "Enterprise"}[orgType]
	if plan == "" {
		switch {
		case max:
			plan = "Max"
		case pro:
			plan = "Pro"
		default:
			return ""
		}
	}
	switch plan {
	case "Max":
		if strings.Contains(rateTier, "20x") {
			return "Max 20x"
		}
		if strings.Contains(rateTier, "5x") {
			return "Max 5x"
		}
	case "Team", "Enterprise":
		if seat := claudeSeat(seatTier); seat != "" {
			return plan + " · " + seat
		}
	}
	return plan
}

// claudeSeat groups Claude's seat tiers the way Claude Code does.
func claudeSeat(tier string) string {
	switch tier {
	case "team_tier_1", "team_bendep_nonprofit_premium", "team_labs_premium", "enterprise_tier_1", "enterprise_bendep_premium":
		return "Premium"
	case "team_standard", "team_bendep_nonprofit_standard", "team_labs_standard", "enterprise_standard", "enterprise_nonprofit", "enterprise_higher_ed":
		return "Standard"
	case "enterprise_usage_based", "enterprise_usage_based_chat", "enterprise_hipaa_chat", "enterprise_hipaa_chat_and_code":
		return "Usage-based"
	}
	return ""
}
