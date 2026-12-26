package limits

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/sqlitedb"
)

// HistoryPrefix marks an account recorded before account tracking began. It
// is named after its plan and the reset of its longest window.
const HistoryPrefix = "history:"

// historyAccount returns the account of a snapshot taken before account
// tracking began. A window that already belongs to a known account (adopted
// earlier, or assigned directly) keeps that account, so reading old
// conversations again, as when Codex rewrites them, does not split it off.
// Otherwise it is the unknown account whose window anchorKey resets at reset,
// reusing an existing one when the reset drifted by a few seconds.
func (s *Store) historyAccount(ctx context.Context, plan, anchorKey string, reset time.Time) (string, error) {
	account, err := s.windowAccount(ctx, plan, anchorKey, reset)
	if err != nil || account != "" {
		return account, err
	}
	// A window still at 0% has no row in windows yet, but its minutes may
	// already be recorded under the reset Codex reported then.
	used, err := s.historyUsers(ctx, plan, reset.Unix())
	if err != nil || len(used) > 0 {
		return cmp.Or(used...), err
	}
	return HistoryPrefix + plan + ":" + strconv.FormatInt(reset.Unix(), 10), nil
}

// windowAccount returns the account whose recorded window anchorKey resets at
// reset, preferring a known account to an unknown one, or "" when no account
// has that window.
func (s *Store) windowAccount(ctx context.Context, plan, anchorKey string, reset time.Time) (string, error) {
	var account string
	r := reset.Unix()
	known, err := sqlitedb.Row(ctx, s.db, []any{&account}, `SELECT account FROM windows WHERE provider=? AND account<>'' AND account NOT LIKE ?
		AND limit_key=? AND resets_at BETWEEN ? AND ? AND (plan=? OR plan='' OR ?='')
		ORDER BY ABS(resets_at-?) LIMIT 1`,
		Codex, HistoryPrefix+"%", anchorKey, r-toleranceSeconds, r+toleranceSeconds, plan, plan, r)
	if err != nil || known {
		return account, err
	}
	// A snapshot that names no plan (a subscription's review agent) is in
	// the window of any plan, and one that names a plan in the window of none.
	_, err = sqlitedb.Row(ctx, s.db, []any{&account}, `SELECT account FROM windows WHERE provider=? AND limit_key=? AND resets_at BETWEEN ? AND ?
		AND (account LIKE ? OR account LIKE ? OR (?='' AND account LIKE ?))
		ORDER BY account LIKE ? DESC, ABS(resets_at-?) LIMIT 1`,
		Codex, anchorKey, r-toleranceSeconds, r+toleranceSeconds, HistoryPrefix+plan+":%", HistoryPrefix+":%", plan, HistoryPrefix+"%",
		HistoryPrefix+plan+":%", r)
	return account, err
}

// historyUsers returns the unknown accounts that used Codex in some minute
// and are named after a reset within resetTolerance of r, closest first, whose
// plan can be plan.
func (s *Store) historyUsers(ctx context.Context, plan string, r int64) ([]string, error) {
	// A range rather than LIKE, so the account index is used.
	accounts, err := sqlitedb.Column[string](ctx, s.db, `SELECT DISTINCT account FROM codex_usage_accounts WHERE account>=? AND account<?`,
		HistoryPrefix, HistoryPrefix[:len(HistoryPrefix)-1]+";")
	if err != nil {
		return nil, err
	}
	distance := func(account string) int64 {
		_, reset, _ := parseHistory(account)
		return abs64(reset - r)
	}
	accounts = slices.DeleteFunc(accounts, func(account string) bool {
		named, _, ok := parseHistory(account)
		return !ok || !historyFitsPlan(named, plan) || distance(account) > toleranceSeconds
	})
	slices.SortStableFunc(accounts, func(a, b string) int { return cmp.Compare(distance(a), distance(b)) })
	return accounts, nil
}

// parseHistory is the plan and the reset an unknown account is named after.
func parseHistory(account string) (plan string, reset int64, ok bool) {
	name := strings.TrimPrefix(account, HistoryPrefix)
	cut := strings.LastIndexByte(name, ':')
	if cut < 0 {
		return "", 0, false
	}
	reset, err := strconv.ParseInt(name[cut+1:], 10, 64)
	return name[:cut], reset, err == nil
}

// historyFitsPlan reports whether an unknown account named after a plan can be
// one on plan: the two are the same, or either is not known.
func historyFitsPlan(named, plan string) bool {
	return plan == "" || named == "" || named == plan
}

// adoptHistory gives a known account on plan the unknown history whose longest
// window is the one this account is in now.
func (s *Store) adoptHistory(ctx context.Context, account, plan, anchorKey string, reset time.Time) error {
	r := reset.Unix()
	unknown, err := sqlitedb.Column[string](ctx, s.db, `SELECT DISTINCT account FROM windows WHERE provider=? AND account LIKE ? AND limit_key=?
		AND resets_at BETWEEN ? AND ?`, Codex, HistoryPrefix+"%", anchorKey, r-toleranceSeconds, r+toleranceSeconds)
	if err != nil {
		return err
	}
	unknown = slices.DeleteFunc(unknown, func(id string) bool {
		named, _, _ := parseHistory(id)
		return !historyFitsPlan(named, plan)
	})
	// Minutes recorded while the window still read 0% are adopted with it.
	used, err := s.historyUsers(ctx, plan, r)
	if err != nil {
		return err
	}
	for _, id := range used {
		if !slices.Contains(unknown, id) {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	defer s.forgetSpans()
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error { return mergeAccounts(ctx, tx, account, unknown) })
}

// mergeAccounts gives a Codex account everything recorded of others, which are
// the same one.
func mergeAccounts(ctx context.Context, tx *sql.Tx, account string, others []string) error {
	for _, id := range others {
		for table, join := range joins {
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(`+readingColumns+`)
				SELECT provider,?,limit_key,plan,label,window_minutes,used_percent,resets_at,observed_at FROM `+table+`
				WHERE provider=? AND account=?`+join, account, Codex, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE provider=? AND account=?`, Codex, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE windows SET account=? WHERE provider=? AND account=?`, account, Codex, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE codex_usage_accounts SET account=? WHERE account=?`, account, id); err != nil {
			return err
		}
	}
	// The adopted window may already exist under the known account too, more
	// than once: the first copy takes in all the others.
	// What a window says now is what the copy read last says.
	if _, err := tx.ExecContext(ctx, `WITH copies AS (SELECT k.id AS keep, x.*
			FROM windows AS k JOIN windows AS x ON x.provider=k.provider AND x.account=k.account AND x.limit_key=k.limit_key
			AND x.started_at=k.started_at AND x.id>=k.id AND ABS(x.resets_at-k.resets_at)<=?
			WHERE k.provider=? AND k.account=?)
		UPDATE windows AS w SET first_seen=d.first_seen, last_seen=d.last_seen, max_percent=d.max_percent,
		resets_at=d.resets_at, window_minutes=d.window_minutes, last_percent=d.last_percent, ended_at=d.ended_at,
		plan=COALESCE(d.plan, w.plan), label=COALESCE(d.label, w.label)
		FROM (SELECT keep, MIN(first_seen) AS first_seen, MAX(last_seen) AS last_seen, MAX(max_percent) AS max_percent,
			MIN(resets_at) AS resets_at, MAX(window_minutes) AS window_minutes,
			(SELECT c.last_percent FROM copies AS c WHERE c.keep=g.keep ORDER BY c.last_seen DESC, c.last_percent DESC LIMIT 1) AS last_percent,
			(SELECT c.ended_at FROM copies AS c WHERE c.keep=g.keep ORDER BY c.last_seen DESC, c.id LIMIT 1) AS ended_at,
			(SELECT c.plan FROM copies AS c WHERE c.keep=g.keep AND c.plan<>'' ORDER BY c.last_seen DESC, c.id LIMIT 1) AS plan,
			(SELECT c.label FROM copies AS c WHERE c.keep=g.keep AND c.label<>'' ORDER BY c.last_seen DESC, c.id LIMIT 1) AS label
			FROM copies AS g GROUP BY keep HAVING COUNT(*)>1) AS d WHERE w.id=d.keep`, toleranceSeconds, Codex, account); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM windows WHERE provider=? AND account=? AND EXISTS (
		SELECT 1 FROM windows AS keep WHERE keep.provider=windows.provider AND keep.account=windows.account
		AND keep.limit_key=windows.limit_key AND keep.started_at=windows.started_at AND keep.id<windows.id
		AND ABS(keep.resets_at-windows.resets_at)<=?)`,
		Codex, account, toleranceSeconds); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, endAtTheirReset(`w.provider=?2 AND w.account=?3`), toleranceSeconds, Codex, account); err != nil {
		return err
	}
	return chartLastReadings(ctx, tx, Codex, account, 0)
}

// HistoryAccounts lists the unknown accounts that still own windows.
func (s *Store) HistoryAccounts(ctx context.Context, provider string) ([]Account, error) {
	return sqlitedb.Collect(ctx, s.db, func(rows *sql.Rows, a *Account) error {
		a.Provider, a.Unknown = provider, true
		if err := rows.Scan(&a.ID, &a.Plan, sqlitedb.Unix(&a.FirstSeen), sqlitedb.Unix(&a.LastSeen)); err != nil {
			return err
		}
		if plan, reset, ok := parseHistory(a.ID); ok {
			// A name without a plan keeps the plan its windows report.
			a.Plan, a.AnchorResetsAt = cmp.Or(plan, a.Plan), time.Unix(reset, 0).UTC()
		}
		return nil
	}, `SELECT account, MAX(plan), MIN(first_seen), MAX(last_seen) FROM windows
		WHERE provider=? AND account LIKE ? GROUP BY account ORDER BY MAX(last_seen) DESC`, provider, HistoryPrefix+"%")
}
