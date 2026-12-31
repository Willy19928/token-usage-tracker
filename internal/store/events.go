package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

// InsertEvent adds an event read from originPath. It reports false for one
// already recorded, which stays as it is.
func (s *Store) InsertEvent(ctx context.Context, event model.UsageEvent, originPath string) (bool, error) {
	if event.ID == "" {
		return false, errors.New("usage event id is empty")
	}
	if event.ObservedAt.IsZero() {
		event.ObservedAt = time.Now()
	}
	if event.MachineID == "" {
		event.MachineID = s.machine.ID
	}
	// A request keeps the mode found at its own record unless its turn has
	// stronger evidence. Thread settings reach a request read after them,
	// even in the same second (a later file of the turn), but not one older.
	event.ServiceMode = event.ServiceMode.Normalized()
	if turn, since, err := s.ModeForTurn(ctx, event.CodexHome, event.SessionID, event.TurnID); err != nil {
		return false, err
	} else if modeRank(turn.ModeSource) > modeRank(event.ModeSource) && (since.IsZero() || event.Timestamp.Unix() >= since.Unix()) {
		event.ServiceMode = turn
	}
	date, hour, start := s.localTime(event.Timestamp)
	result, err := s.writer().ExecContext(ctx, `INSERT OR IGNORE INTO usage_events(
		id,usage_at,local_date,local_hour,hour_start,segment,observed_at,machine_id,session_id,turn_id,model,source,agent_type,
		project_path,thread_title,provenance,confidence,codex_home,origin_path,service_mode,service_tier,mode_source,
		`+strings.Join(tokenColumns, ",")+`) VALUES(?`+strings.Repeat(",?", 27)+`)`,
		row(event.ID, sqlitedb.Seconds(event.Timestamp), date, hour, start,
			event.Segment, sqlitedb.Seconds(event.ObservedAt), event.MachineID, event.SessionID, event.TurnID, event.Model,
			event.Source, defaultAgent(event.AgentType), fspath.Project(event.ProjectPath), event.ThreadTitle, event.Provenance,
			event.Confidence, event.CodexHome, originPath, event.ServiceMode.ServiceMode, event.ServiceTier, event.ModeSource,
			tokenValues(event.Usage.Compatible()))...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// EventExists reports whether an event with this identity is recorded.
func (s *Store) EventExists(ctx context.Context, id string) (bool, error) {
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM usage_events WHERE id=?`, id)
}

// CountedEvent is an event counted from a rollout.
type CountedEvent struct {
	ID, Turn string
	Segment  int64
	Usage    model.TokenUsage
}

// EventsBefore lists the last events of a session that were before the second
// at, the latest first, up to limit of them.
func (s *Store) EventsBefore(ctx context.Context, session string, at time.Time, limit int) ([]CountedEvent, error) {
	return sqlitedb.Collect(ctx, s.reader(), func(rows *sql.Rows, e *CountedEvent) error {
		return rows.Scan(row(&e.ID, &e.Turn, &e.Segment, tokenDest(&e.Usage))...)
	}, `SELECT e.id,e.turn_id,e.segment,`+tokenSQL+` FROM usage_events e WHERE e.provenance='session_jsonl' AND e.session_id=?
		AND e.usage_at>0 AND e.usage_at<? ORDER BY e.usage_at DESC,e.rowid DESC LIMIT ?`, session, at.Unix(), limit)
}

// EventPaths lists the files that a session's events were counted from.
func (s *Store) EventPaths(ctx context.Context, session string) ([]string, error) {
	return sqlitedb.Column[string](ctx, s.reader(), `SELECT DISTINCT origin_path FROM usage_events
		WHERE provenance='session_jsonl' AND session_id=?`, session)
}

// EventCount is how many events were counted from a session's rollouts.
func (s *Store) EventCount(ctx context.Context, session string) (n int64, err error) {
	err = s.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_events WHERE provenance='session_jsonl' AND session_id=?`, session).Scan(&n)
	return n, err
}

// LastSegment is the last segment that a session's events are in.
func (s *Store) LastSegment(ctx context.Context, session string) (segment int64, err error) {
	err = s.reader().QueryRowContext(ctx, `SELECT COALESCE(MAX(segment),0) FROM usage_events WHERE provenance='session_jsonl' AND session_id=?`, session).Scan(&segment)
	return segment, err
}

// DeleteEvent removes an event counted from path when it holds exactly usage.
func (s *Store) DeleteEvent(ctx context.Context, id, path string, usage model.TokenUsage) error {
	_, err := s.writer().ExecContext(ctx, `DELETE FROM usage_events WHERE id=? AND origin_path=? AND `+strings.Join(tokenColumns, "=? AND ")+`=?`,
		row(id, path, tokenValues(usage.Compatible()))...)
	return err
}

// AdoptEvents gives the events that a session counted from a rollout, when that
// was at a path now unknown, the path of the file with the same name.
func (s *Store) AdoptEvents(ctx context.Context, session, path string) error {
	name := path[strings.LastIndexAny(path, `/\`)+1:]
	_, err := s.writer().ExecContext(ctx, `UPDATE usage_events SET origin_path=?1 WHERE provenance='session_jsonl' AND session_id=?2 AND origin_path<>?1
		AND (origin_path LIKE '%/'||?3 ESCAPE '~' OR origin_path LIKE '%\'||?3 ESCAPE '~') AND NOT EXISTS (SELECT 1 FROM file_cursors c WHERE c.path=origin_path)`,
		path, session, likeEscaper.Replace(name))
	return err
}

// ForgetSession takes back all that was counted of a session, and how far its
// files at paths were read, so that they are read as new ones.
func (s *Store) ForgetSession(ctx context.Context, session string, paths []string) error {
	return s.write(ctx, func(tx sqlitedb.Querier) error {
		for _, table := range []string{"usage_events WHERE provenance='session_jsonl' AND", "turn_service_modes WHERE mode_source LIKE 'jsonl%' AND",
			"response_records WHERE", "session_points WHERE", "session_cursors WHERE", "turn_plans WHERE"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` session_id=?`, session); err != nil {
				return err
			}
		}
		tables := []string{"file_cursors", "warnings"}
		for _, backfill := range backfills {
			tables = append(tables, backfill.table)
		}
		for _, path := range paths {
			for _, table := range tables {
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE path=?`, path); err != nil {
					return err
				}
			}
		}
		// Its points are recorded as its files are read.
		return s.MarkSessionPointsBackfilled(ctx, session)
	})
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

// RetimeTurnEvents moves a turn's events that are still at one of the times
// from, the flattened time or the turn's start, to the turn's own time to,
// and with them the time its thread settings were applied.
func (s *Store) RetimeTurnEvents(ctx context.Context, sessionID, turnID string, to time.Time, from ...time.Time) (int64, error) {
	if sessionID == "" || turnID == "" || to.IsZero() {
		return 0, nil
	}
	date, hour, start := s.localTime(to)
	var moved int64
	for _, at := range from {
		if at.IsZero() || at.Unix() == to.Unix() {
			continue
		}
		result, err := s.writer().ExecContext(ctx, `UPDATE usage_events SET usage_at=?,local_date=?,local_hour=?,hour_start=?
			WHERE provenance='session_jsonl' AND session_id=? AND turn_id=? AND usage_at=?`,
			to.Unix(), date, hour, start,
			sessionID, turnID, at.Unix())
		if err != nil {
			return moved, err
		}
		n, _ := result.RowsAffected()
		moved += n
		if _, err := s.writer().ExecContext(ctx, `UPDATE turn_service_modes SET since=? WHERE session_id=? AND turn_id=?
			AND mode_source='jsonl_thread_settings' AND since=?`, to.Unix(), sessionID, turnID, at.Unix()); err != nil {
			return moved, err
		}
	}
	return moved, nil
}

// ResolveUnknownTurnModel handles context metadata arriving after a response.
// Explicit identities are required; known models and other turns stay intact.
func (s *Store) ResolveUnknownTurnModel(ctx context.Context, sessionID, turnID, modelName string) (int64, error) {
	modelName = strings.TrimSpace(modelName)
	if sessionID == "" || turnID == "" || modelName == "" {
		return 0, nil
	}
	result, err := s.writer().ExecContext(ctx, `UPDATE usage_events SET model=?
		WHERE session_id=? AND turn_id=? AND model='' AND provenance='session_jsonl'`,
		modelName, sessionID, turnID)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// TurnUsage is what a turn's events add up to.
func (s *Store) TurnUsage(ctx context.Context, sessionID, turnID string) (model.TokenUsage, error) {
	return s.sessionUsage(ctx, sessionID, "e.turn_id=?", turnID)
}

// LegacyTurnUsage is what the turn's token counts, not its request records,
// add up to.
func (s *Store) LegacyTurnUsage(ctx context.Context, sessionID, turnID string) (model.TokenUsage, error) {
	return s.sessionUsage(ctx, sessionID, "e.turn_id=? AND e.id NOT LIKE 'jsonl-response:%'", turnID)
}

// SessionUsage verifies a thread-wide cumulative boundary when a producer
// restarts turn_token_usage without assigning a new turn identity.
func (s *Store) SessionUsage(ctx context.Context, sessionID string) (model.TokenUsage, error) {
	return s.sessionUsage(ctx, sessionID, "1=1")
}

func (s *Store) sessionUsage(ctx context.Context, sessionID, condition string, args ...any) (usage model.TokenUsage, err error) {
	err = s.reader().QueryRowContext(ctx, `SELECT `+tokenSumSQL+` FROM usage_events e
		WHERE e.provenance='session_jsonl' AND e.session_id=? AND `+condition, append([]any{sessionID}, args...)...).Scan(tokenDest(&usage)...)
	return usage, err
}
