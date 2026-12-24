package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
)

var modeUsageSQL = func() string {
	var columns []string
	for _, mode := range []string{"fast", "unknown"} {
		for _, column := range []string{"input_tokens", "cached_input_tokens", "cache_write_input_tokens", "output_tokens", "reasoning_output_tokens", "total_tokens"} {
			columns = append(columns, "COALESCE(SUM(CASE WHEN e.service_mode='"+mode+"' THEN e."+column+" ELSE 0 END),0)")
		}
	}
	return strings.Join(columns, ",")
}()

func modeUsageDest(m *model.ModeUsage) []any {
	return []any{&m.Fast.Input, &m.Fast.CachedInput, &m.Fast.CacheWriteInput, &m.Fast.Output, &m.Fast.ReasoningOutput, &m.Fast.Total,
		&m.Unknown.Input, &m.Unknown.CachedInput, &m.Unknown.CacheWriteInput, &m.Unknown.Output, &m.Unknown.ReasoningOutput, &m.Unknown.Total}
}

func migrateServiceModes(ctx context.Context, tx *sql.Tx) error {
	if err := execMigration(ctx, tx,
		`CREATE TABLE IF NOT EXISTS mode_file_backfills (path TEXT PRIMARY KEY)`,
		`ALTER TABLE usage_events ADD COLUMN service_mode TEXT NOT NULL DEFAULT 'unknown'`,
		`ALTER TABLE usage_events ADD COLUMN service_tier TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE usage_events ADD COLUMN mode_source TEXT NOT NULL DEFAULT 'unavailable'`,
		`ALTER TABLE file_cursors ADD COLUMN service_tier TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE file_cursors ADD COLUMN boundary_hash TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE file_cursors ADD COLUMN context_turn TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE file_cursors ADD COLUMN settings_model TEXT NOT NULL DEFAULT ''`,
	); err != nil {
		return err
	}
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_events_turn_mode ON usage_events(session_id,turn_id,codex_home)`,
		`CREATE TABLE IF NOT EXISTS turn_service_modes (
			codex_home TEXT NOT NULL, session_id TEXT NOT NULL, turn_id TEXT NOT NULL,
			service_mode TEXT NOT NULL, service_tier TEXT NOT NULL, mode_source TEXT NOT NULL,
			PRIMARY KEY(codex_home,session_id,turn_id))`,
		`CREATE TABLE IF NOT EXISTS diagnostic_cursors (
			path TEXT PRIMARY KEY, last_id INTEGER NOT NULL DEFAULT 0, last_ts INTEGER NOT NULL DEFAULT 0,
			target_id INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT 'pending')`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if err := execMigration(ctx, tx, `ALTER TABLE turn_service_modes ADD COLUMN since INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	// Newer Codex writes the service tier only in thread settings, which
	// earlier passes ignored: read every rollout's modes once more.
	return resetBackfills(ctx, tx, "mode_backfill_version", modeBackfillVersion, "mode_file_backfills")
}

// Version 3 reads every rollout again to drop modes that version 2 gave a turn
// from a token count without usage, to keep the thread state at each offset,
// and to remove another thread's counter copied into a thread's opening.
// Version 4 reads them again to keep the mode of a turn that goes on from the
// session's earlier file, and to keep the counter a thread opening on another
// thread's compacted context inherits in place of the rewrite mark versions
// before 1.1.19 gave it. Version 5 reads them again to give each request the
// tier in effect at its own record, where earlier versions left a turn whose
// tier was switched while it ran unknown. Version 6 reads them again so the
// requests a turn ran before a tier was applied within it keep no tier.
// Version 7 reads them again to time that by the turn in a rollout Codex
// rewrote with one time on every record, and to keep the time with the turn.
// Version 8 reads them again to give every event a record names, including
// those counted from the thread's counter, the tier in effect at that record
// rather than by its time, and to follow a turn from its start. Version 9
// reads them again to move the requests a turn made before its turn_context to
// that turn and its model, to time every rollout Codex rewrote with one time on
// every record by its turns, and to count forks from their own first turn.
// Version 10 reads them again to end such a rollout's interrupted turns when
// they were, to remove a snapshot a new turn repeated and was counted for, and
// to find the first turn of a fork whose parent's turns do not tell their start.
const modeBackfillVersion = "10"

// SessionFileBefore returns the turn and the thread's service tier where the
// session's file read just before path left off: the one whose name sorts
// last no later than path's, rollout names starting with their time.
func (s *Store) SessionFileBefore(ctx context.Context, sessionID, path string) (turn, tier string, err error) {
	if sessionID == "" {
		return "", "", nil
	}
	rows, err := s.reader().QueryContext(ctx, `SELECT path,turn_id,service_tier FROM file_cursors WHERE session_id=? AND offset>0`, sessionID)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	name, best := filepath.Base(path), ""
	for rows.Next() {
		var other, otherTurn, otherTier string
		if err := rows.Scan(&other, &otherTurn, &otherTier); err != nil {
			return "", "", err
		}
		base := filepath.Base(other)
		if fspath.Key(other) == fspath.Key(path) || base > name || (best != "" && base <= best) {
			continue
		}
		best, turn, tier = base, otherTurn, otherTier
	}
	return turn, tier, rows.Err()
}

func (s *Store) ModeFileChecked(ctx context.Context, path string) bool {
	var count int
	return s.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM mode_file_backfills WHERE path=?`, path).Scan(&count) == nil && count > 0
}
func (s *Store) MarkModeFileChecked(ctx context.Context, path string) error {
	_, err := s.writer().ExecContext(ctx, `INSERT OR IGNORE INTO mode_file_backfills VALUES(?)`, path)
	return err
}

// SQLite's lower() folds only ASCII, so events are matched to a home with the
// same key the Go side uses. tu_mode_rank lets an update keep the modes that
// rest on stronger evidence.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("tu_home_key", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		home, _ := args[0].(string)
		return fspath.Key(home), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("tu_mode_rank", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		source, _ := args[0].(string)
		return int64(modeRank(source)), nil
	})
}

type TurnMode struct {
	Home, SessionID, TurnID string
	Mode                    model.ServiceMode
	// Since, when set, is when thread settings gave the turn this tier: the
	// turn's requests up to then had none, and keep none. A request already
	// read in the same second is one of them; those read later carry the tier
	// themselves or take it when stored.
	Since time.Time
}

// EventMode is the mode the thread settings in effect at an event's record
// give it: none when Mode is empty.
type EventMode struct {
	ID   string
	Mode model.ServiceMode
}

// ModeForTurn is a turn's mode, and when thread settings gave it (zero for
// any other source).
func (s *Store) ModeForTurn(ctx context.Context, home, session, turn string) (model.ServiceMode, time.Time, error) {
	m := model.ServiceMode{}
	var since int64
	err := s.reader().QueryRowContext(ctx, `SELECT service_mode,service_tier,mode_source,since FROM turn_service_modes
		WHERE codex_home=? AND session_id=? AND turn_id=?`, fspath.Key(home), session, turn).Scan(&m.ServiceMode, &m.ServiceTier, &m.ModeSource, &since)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	var at time.Time
	if since > 0 {
		at = time.Unix(since, 0).UTC()
	}
	return m.Normalized(), at, err
}

// Service modes come from three sources. An explicit turn_context tier and a
// diagnostic TurnInput tier describe a whole turn. Thread settings apply from
// the record that applies them on, so each request takes the tier in effect at
// its own record, and a tier switched within a turn splits it. The turn's
// thread settings row holds the tier applied to it last; it stands in for
// requests read with no tier in effect, such as the first requests of a file
// that goes on with a turn of the session's earlier file, but not for those
// of the turn read before any tier was applied.
const rankThreadSettings = 2

func modeRank(source string) int {
	if strings.HasPrefix(source, "jsonl_turn_context") {
		return 3
	}
	if strings.HasPrefix(source, "jsonl_thread_settings") {
		return rankThreadSettings
	}
	if strings.HasPrefix(source, "diagnostic_turn_input") {
		return 1
	}
	return 0
}

// EventFix gives an event read under OldTurn, with the ID From, the turn it
// belongs to and the ID that turn gives it. An empty Model leaves the model.
type EventFix struct {
	From, ID, OldTurn, Turn, Model string
}

// FixEvents applies fixes to the events counted from path. One whose new ID
// is taken stays: the same request was counted under it.
func (s *Store) FixEvents(ctx context.Context, path string, fixes []EventFix) error {
	for _, f := range fixes {
		if _, err := s.writer().ExecContext(ctx, `UPDATE usage_events SET id=?1,turn_id=?2,model=CASE WHEN ?3='' THEN model ELSE ?3 END
			WHERE id=?4 AND origin_path=?5 AND turn_id=?6 AND (id<>?1 OR turn_id<>?2 OR (?3<>'' AND model<>?3))
			AND (?4=?1 OR NOT EXISTS (SELECT 1 FROM usage_events WHERE id=?1))`,
			f.ID, f.Turn, f.Model, f.From, path, f.OldTurn); err != nil {
			return err
		}
	}
	return nil
}

// ReplaceThreadSettingsModes sets the modes a file's thread settings give its
// turns and requests afresh, in one transaction: the turns it names lose their
// thread settings rows, and the requests read from path in those turns the
// modes thread settings gave them. Then the turns take items, and the requests
// whose records the file holds take events, which also undoes what a turn's
// tier gave a request made before it. Explicit and diagnostic modes stay.
func (s *Store) ReplaceThreadSettingsModes(ctx context.Context, home, session, path string, turns map[string]bool, items []TurnMode, events []EventMode) error {
	tx, commit, rollback, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer rollback()
	if session != "" && len(turns) > 0 {
		key := fspath.Key(home)
		for turn := range turns {
			if _, err := tx.ExecContext(ctx, `DELETE FROM turn_service_modes WHERE codex_home=? AND session_id=? AND turn_id=?
				AND mode_source LIKE 'jsonl\_thread\_settings%' ESCAPE '\'`, key, session, turn); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE usage_events SET service_mode='unknown',service_tier='',mode_source='unavailable'
				WHERE session_id=? AND turn_id=? AND tu_home_key(codex_home)=? AND origin_path=?
				AND mode_source LIKE 'jsonl\_thread\_settings%' ESCAPE '\'`, session, turn, key, path); err != nil {
				return err
			}
		}
	}
	if err := putTurnModes(ctx, tx, items); err != nil {
		return err
	}
	for _, event := range events {
		m := event.Mode.Normalized()
		if _, err := tx.ExecContext(ctx, `UPDATE usage_events SET service_mode=?,service_tier=?,mode_source=?
			WHERE id=? AND origin_path=? AND (tu_mode_rank(mode_source)=? OR tu_mode_rank(mode_source)<?)`, m.ServiceMode, m.ServiceTier, m.ModeSource,
			event.ID, path, rankThreadSettings, modeRank(m.ModeSource)); err != nil {
			return err
		}
	}
	return commit()
}

// Metadata-only transaction: no token, ownership, timestamp or dedupe fields change.
func (s *Store) PutTurnModes(ctx context.Context, items []TurnMode) error {
	if len(items) == 0 {
		return nil
	}
	tx, commit, rollback, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer rollback()
	if err := putTurnModes(ctx, tx, items); err != nil {
		return err
	}
	return commit()
}

func putTurnModes(ctx context.Context, tx database, items []TurnMode) error {
	for _, item := range items {
		if item.SessionID == "" || item.TurnID == "" {
			continue
		}
		key := fspath.Key(item.Home)
		m := item.Mode.Normalized()
		rank := modeRank(m.ModeSource)
		var old model.ServiceMode
		err := tx.QueryRowContext(ctx, `SELECT service_mode,service_tier,mode_source FROM turn_service_modes
			WHERE codex_home=? AND session_id=? AND turn_id=?`, key, item.SessionID, item.TurnID).Scan(&old.ServiceMode, &old.ServiceTier, &old.ModeSource)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if modeRank(old.ModeSource) > rank {
				continue
			}
			// The thread settings row follows the tier applied last; two
			// different whole-turn tiers leave the turn unknown.
			if modeRank(old.ModeSource) == rank && rank != rankThreadSettings {
				if strings.HasSuffix(old.ModeSource, "_conflict") {
					continue
				}
				if old.ServiceMode != m.ServiceMode {
					m.ServiceMode, m.ServiceTier, m.ModeSource = model.ModeUnknown, "", m.ModeSource+"_conflict"
				}
			}
			if old.ServiceMode == m.ServiceMode && old.ServiceTier == m.ServiceTier && old.ModeSource == m.ModeSource {
				continue
			}
		}
		since := int64(0)
		if !item.Since.IsZero() {
			since = item.Since.Unix()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO turn_service_modes(codex_home,session_id,turn_id,service_mode,service_tier,mode_source,since)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(codex_home,session_id,turn_id) DO UPDATE SET service_mode=excluded.service_mode,
			service_tier=excluded.service_tier,mode_source=excluded.mode_source,since=excluded.since`,
			key, item.SessionID, item.TurnID, m.ServiceMode, m.ServiceTier, m.ModeSource, since); err != nil {
			return err
		}
		// A whole-turn mode reaches every request with weaker or equal
		// evidence. The thread settings row reaches only requests read with no
		// tier of their own; each of the others keeps the tier at its record.
		below := rank + 1
		if rank == rankThreadSettings {
			below = rank
		}
		_, err = tx.ExecContext(ctx, `UPDATE usage_events SET service_mode=?,service_tier=?,mode_source=?
			WHERE session_id=? AND turn_id=? AND tu_home_key(codex_home)=? AND tu_mode_rank(mode_source)<? AND (?=0 OR usage_at>?)`,
			m.ServiceMode, m.ServiceTier, m.ModeSource, item.SessionID, item.TurnID, key, below, since, since)
		if err != nil {
			return err
		}
	}
	return nil
}

type DiagnosticProgress struct {
	Path     string `json:"path"`
	LastID   int64  `json:"last_id"`
	LastTS   int64  `json:"-"`
	TargetID int64  `json:"target_id"`
	State    string `json:"state"`
}

func (s *Store) DiagnosticCursor(ctx context.Context, path string) (DiagnosticProgress, error) {
	p := DiagnosticProgress{Path: path, State: "pending"}
	err := s.reader().QueryRowContext(ctx, `SELECT last_id,last_ts,target_id,state FROM diagnostic_cursors WHERE path=?`, path).Scan(&p.LastID, &p.LastTS, &p.TargetID, &p.State)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return p, err
}

func (s *Store) PutDiagnosticCursor(ctx context.Context, p DiagnosticProgress) error {
	_, err := s.writer().ExecContext(ctx, `INSERT INTO diagnostic_cursors VALUES(?,?,?,?,?) ON CONFLICT(path)
		DO UPDATE SET last_id=excluded.last_id,last_ts=excluded.last_ts,target_id=excluded.target_id,state=excluded.state`, p.Path, p.LastID, p.LastTS, p.TargetID, p.State)
	return err
}

func (s *Store) DiagnosticProgress(ctx context.Context) ([]DiagnosticProgress, error) {
	rows, err := s.reader().QueryContext(ctx, `SELECT path,last_id,last_ts,target_id,state FROM diagnostic_cursors ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DiagnosticProgress{}
	for rows.Next() {
		var p DiagnosticProgress
		if err := rows.Scan(&p.Path, &p.LastID, &p.LastTS, &p.TargetID, &p.State); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func OpenDiagnostics(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", fspath.SQLiteURI(path, "mode=ro&_pragma=busy_timeout(500)&_pragma=query_only(1)"))
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}
