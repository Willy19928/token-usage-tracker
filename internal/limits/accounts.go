package limits

import (
	"context"
	"database/sql"
	"time"

	"tokenusage/internal/sqlitedb"
)

// RecordAccount notes that account was signed in at observedAt within scope
// (a Codex home, for example) and keeps its latest email and plan.
func (s *Store) RecordAccount(ctx context.Context, provider, scope string, account Account, observedAt time.Time) error {
	return s.RecordAccountChange(ctx, provider, scope, account, observedAt, time.Time{})
}

// RecordAccountChange is RecordAccount for a sign-in whose file was last
// written at changedAt. When the account differs from the one before, the
// switch is logged at changedAt rather than when it was noticed, provided it
// falls after the previous entry and no later than observedAt: a restored
// file can keep an old modification time, which must not rewrite history.
func (s *Store) RecordAccountChange(ctx context.Context, provider, scope string, account Account, observedAt, changedAt time.Time) error {
	if account.ID == "" {
		return nil
	}
	at := observedAt.Unix()
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO accounts(provider,id,email,plan,first_seen,last_seen) VALUES(?,?,?,?,?,?)
		ON CONFLICT(provider,id) DO UPDATE SET email=CASE WHEN excluded.email<>'' THEN excluded.email ELSE email END,
		plan=CASE WHEN excluded.plan<>'' THEN excluded.plan ELSE plan END,
		first_seen=MIN(first_seen, excluded.first_seen), last_seen=MAX(last_seen, excluded.last_seen)`,
			provider, account.ID, account.Email, account.Plan, at, at); err != nil {
			return err
		}
		var current string
		var previous int64
		known, err := sqlitedb.Row(ctx, tx, []any{&current, &previous}, `SELECT account,observed_at FROM account_log
		WHERE provider=? AND scope=? ORDER BY observed_at DESC LIMIT 1`, provider, scope)
		if err != nil || (known && current == account.ID) {
			return err
		}
		switched := at
		if changed := changedAt.Unix(); known && !changedAt.IsZero() && changed > previous && changed <= at {
			switched = changed
		}
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO account_log(provider,scope,observed_at,account) VALUES(?,?,?,?)`,
			provider, scope, switched, account.ID)
		return err
	})
}

// signIn is one entry of the log of accounts signed in within a scope.
type signIn struct {
	at      time.Time
	account string
}

// accountLogEntries lists who signed in within scope and when, oldest first.
func (s *Store) accountLogEntries(ctx context.Context, provider, scope string) ([]signIn, error) {
	return sqlitedb.Collect(ctx, s.db, func(rows *sql.Rows, e *signIn) error {
		return rows.Scan(sqlitedb.Unix(&e.at), &e.account)
	}, `SELECT observed_at,account FROM account_log WHERE provider=? AND scope=? ORDER BY observed_at`, provider, scope)
}

// AccountRanges returns the spans within [since, until) in which account was
// the one signed in within scope. Time before the first recorded sign-in
// belongs to the first account recorded. With nothing recorded, ok is false.
func (s *Store) AccountRanges(ctx context.Context, provider, scope, account string, since, until time.Time) (ranges []TimeRange, ok bool, err error) {
	log, err := s.accountLogEntries(ctx, provider, scope)
	if err != nil || len(log) == 0 {
		return nil, false, err
	}
	for i, e := range log {
		if e.account != account {
			continue
		}
		start, end := e.at, until
		if i == 0 {
			start = since
		}
		if i+1 < len(log) {
			end = log[i+1].at
		}
		if start.Before(since) {
			start = since
		}
		if end.After(until) {
			end = until
		}
		if !end.After(start) {
			continue
		}
		if n := len(ranges); n > 0 && !ranges[n-1].Until.Before(start) {
			ranges[n-1].Until = end
		} else {
			ranges = append(ranges, TimeRange{Since: start, Until: end})
		}
	}
	return ranges, true, nil
}

// accountPlan returns the plan last recorded for an account, or "".
func (s *Store) accountPlan(ctx context.Context, provider, id string) (string, error) {
	var plan string
	_, err := sqlitedb.Row(ctx, s.db, []any{&plan}, `SELECT plan FROM accounts WHERE provider=? AND id=?`, provider, id)
	return plan, err
}

// Accounts lists the accounts seen for a provider.
func (s *Store) Accounts(ctx context.Context, provider string) ([]Account, error) {
	return sqlitedb.Collect(ctx, s.db, func(rows *sql.Rows, a *Account) error {
		return rows.Scan(&a.Provider, &a.ID, &a.Email, &a.Plan, sqlitedb.Unix(&a.FirstSeen), sqlitedb.Unix(&a.LastSeen))
	}, `SELECT provider,id,email,plan,first_seen,last_seen FROM accounts WHERE provider=? ORDER BY last_seen DESC`, provider)
}

// HideAccount removes an account from the current view until a reading newer
// than at arrives; its windows and readings are kept.
func (s *Store) HideAccount(ctx context.Context, provider, account string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO hidden_accounts(provider,account,hidden_at) VALUES(?,?,?)
		ON CONFLICT(provider,account) DO UPDATE SET hidden_at=excluded.hidden_at`, provider, account, at.Unix())
	return err
}

// ShowAccount returns a removed account to the current view.
func (s *Store) ShowAccount(ctx context.Context, provider, account string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM hidden_accounts WHERE provider=? AND account=?`, provider, account)
	return err
}

// HiddenAccounts lists the accounts currently removed from the current view:
// those with no reading since their removal.
func (s *Store) HiddenAccounts(ctx context.Context, provider string) (map[string]bool, error) {
	accounts, err := sqlitedb.Column[string](ctx, s.db, `SELECT h.account FROM hidden_accounts AS h WHERE h.provider=?
		AND h.hidden_at>=COALESCE((SELECT MAX(observed_at) FROM latest AS l WHERE l.provider=h.provider AND l.account=h.account),0)`, provider)
	out := map[string]bool{}
	for _, account := range accounts {
		out[account] = true
	}
	return out, err
}

// putUsageAccounts records which account used Codex at each time (Unix
// seconds) in a home.
func (s *Store) putUsageAccounts(ctx context.Context, home string, times map[int64]string) error {
	if len(times) == 0 {
		return nil
	}
	defer s.forgetSpans()
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		for at, account := range times {
			if _, err := tx.ExecContext(ctx, `INSERT INTO codex_usage_accounts(home,at,account) VALUES(?,?,?)
				ON CONFLICT(home,at) DO UPDATE SET account=excluded.account WHERE account<>excluded.account`, home, at, account); err != nil {
				return err
			}
		}
		return nil
	})
}

// usedAt reports whether an account is recorded to have used Codex in home at
// the second of at.
func (s *Store) usedAt(ctx context.Context, home string, at time.Time) (bool, error) {
	return sqlitedb.Exists(ctx, s.db, `SELECT 1 FROM codex_usage_accounts WHERE home=? AND at=?`, home, at.Unix())
}

// dropUsageAccounts removes the times of a home that its rollouts, read again,
// do not have: those in wrong, and a minute written before 1.1.24 that times
// or wrong now tell to the second. Those in times stay, and so do those in
// pending, whose account is still to be told.
func (s *Store) dropUsageAccounts(ctx context.Context, home string, times map[int64]string, pending, wrong map[int64]bool) error {
	gone := map[int64]bool{}
	for at := range wrong {
		gone[at], gone[at-at%60] = true, true
	}
	for at := range times {
		gone[at-at%60] = true
	}
	defer s.forgetSpans()
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		for at := range gone {
			if times[at] != "" || pending[at] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM codex_usage_accounts WHERE home=? AND at=?`, home, at); err != nil {
				return err
			}
		}
		return nil
	})
}

// usageSpan is a run of recorded times in one home that all name the same
// account, from the first to the last of them.
type usageSpan struct {
	home, account string
	first, last   time.Time
}

// usageSpans returns every home's runs, oldest first.
func (s *Store) usageSpans(ctx context.Context) ([]usageSpan, error) {
	s.spansMu.Lock()
	defer s.spansMu.Unlock()
	if s.spans != nil {
		return s.spans, nil
	}
	spans := []usageSpan{}
	if err := sqlitedb.Each(ctx, s.db, func(rows *sql.Rows) error {
		var next usageSpan
		if err := rows.Scan(&next.home, sqlitedb.Unix(&next.first), &next.account); err != nil {
			return err
		}
		next.last = next.first
		if n := len(spans); n > 0 && spans[n-1].home == next.home && spans[n-1].account == next.account {
			spans[n-1].last = next.last
		} else {
			spans = append(spans, next)
		}
		return nil
	}, `SELECT home,at,account FROM codex_usage_accounts ORDER BY home,at`); err != nil {
		return nil, err
	}
	s.spans = spans
	return spans, nil
}

// forgetSpans has the runs read again after the recorded times changed.
func (s *Store) forgetSpans() {
	s.spansMu.Lock()
	defer s.spansMu.Unlock()
	s.spans = nil
}

// TimeRange is a half-open span of time.
type TimeRange struct{ Since, Until time.Time }

// HomeRange is a span of time in one Codex home.
type HomeRange struct {
	Home string
	TimeRange
}

// CodexUsageRanges returns the spans within [since, until) in which account
// was the one counting Codex usage, each in the home where it did: two homes
// signed in to different accounts at once count each to its own account.
// Each recorded time holds until the home's next one: up to a minute when it
// is another account's, as a time written before 1.1.24 stands for its whole
// minute, and on to the next time when it is the same account's.
func (s *Store) CodexUsageRanges(ctx context.Context, account string, since, until time.Time) ([]HomeRange, error) {
	spans, err := s.usageSpans(ctx)
	if err != nil {
		return nil, err
	}
	var out []HomeRange
	for i, span := range spans {
		if span.account != account {
			continue
		}
		start, end := span.first, span.last.Add(time.Minute)
		if i+1 < len(spans) && spans[i+1].home == span.home && spans[i+1].first.Before(end) {
			end = spans[i+1].first
		}
		if start.Before(since) {
			start = since
		}
		if end.After(until) {
			end = until
		}
		if end.After(start) {
			out = append(out, HomeRange{Home: span.home, TimeRange: TimeRange{Since: start, Until: end}})
		}
	}
	return out, nil
}
