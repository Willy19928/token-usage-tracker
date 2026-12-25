package store

import (
	"context"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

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
	var since time.Time
	_, err := sqlitedb.Row(ctx, s.reader(), []any{&m.ServiceMode, &m.ServiceTier, &m.ModeSource, sqlitedb.Unix(&since)},
		`SELECT service_mode,service_tier,mode_source,since FROM turn_service_modes
		WHERE codex_home=? AND session_id=? AND turn_id=?`, fspath.Key(home), session, turn)
	return m.Normalized(), since, err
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

// ReplaceThreadSettingsModes sets the modes a file's thread settings give its
// turns and requests afresh, in one transaction: the turns it names lose their
// thread settings rows, and the requests read from path in those turns the
// modes thread settings gave them. Then the turns take items, and the requests
// whose records the file holds take events, which also undoes what a turn's
// tier gave a request made before it. Explicit and diagnostic modes stay.
func (s *Store) ReplaceThreadSettingsModes(ctx context.Context, home, session, path string, turns map[string]bool, items []TurnMode, events []EventMode) error {
	return s.write(ctx, func(tx sqlitedb.Querier) error {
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
		return nil
	})
}

// Metadata-only transaction: no token, ownership, timestamp or dedupe fields change.
func (s *Store) PutTurnModes(ctx context.Context, items []TurnMode) error {
	if len(items) == 0 {
		return nil
	}
	return s.write(ctx, func(tx sqlitedb.Querier) error { return putTurnModes(ctx, tx, items) })
}

func putTurnModes(ctx context.Context, tx sqlitedb.Querier, items []TurnMode) error {
	for _, item := range items {
		if item.SessionID == "" || item.TurnID == "" {
			continue
		}
		key := fspath.Key(item.Home)
		m := item.Mode.Normalized()
		rank := modeRank(m.ModeSource)
		var old model.ServiceMode
		known, err := sqlitedb.Row(ctx, tx, []any{&old.ServiceMode, &old.ServiceTier, &old.ModeSource},
			`SELECT service_mode,service_tier,mode_source FROM turn_service_modes
			WHERE codex_home=? AND session_id=? AND turn_id=?`, key, item.SessionID, item.TurnID)
		if err != nil {
			return err
		}
		if known {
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
		since := sqlitedb.Seconds(item.Since)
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
