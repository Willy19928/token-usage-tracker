package store

import (
	"context"
	"database/sql"
	"time"

	"tokenusage/internal/model"
)

// RolloutRewrite follows a rollout that Codex rewrote. Such a file repeats the
// session_meta time as the outer timestamp of every record. One rewritten to
// start at a later compaction window also has a first token count that leaves
// out the compaction of the window that was cut off.
type RolloutRewrite struct {
	// MetaAt is the outer timestamp of the owner session_meta, kept until the
	// first request shows whether the file repeats it, and after that if so.
	MetaAt string `json:"meta_at,omitempty"`
	// Flat is set when it does: the turns' own times then tell when.
	Flat bool `json:"flat,omitempty"`
	// TurnStarts are the starts, in Unix seconds, of its turns that have not
	// ended.
	TurnStarts map[string]int64 `json:"turn_starts,omitempty"`
	// Opening is set while nothing but metadata has been read.
	Opening bool `json:"opening,omitempty"`
	// Rewritten marks a file that opened with a later compaction window.
	Rewritten bool `json:"rewritten,omitempty"`
	// Trimmed is the thread usage before that compaction, waiting for the
	// first token count, and TrimmedID the compaction's response.
	Trimmed   *model.TokenUsage `json:"trimmed,omitempty"`
	TrimmedID string            `json:"trimmed_id,omitempty"`
	// Inherited is the thread counter of another thread whose compacted
	// context this file opened on: the thread's own counter starts from it.
	Inherited *model.TokenUsage `json:"inherited,omitempty"`
}

func migrateRewrites(ctx context.Context, tx *sql.Tx) error {
	return execMigration(ctx, tx, `ALTER TABLE file_cursors ADD COLUMN rewrite_json TEXT NOT NULL DEFAULT '{}'`)
}

// RetimeTurnEvents moves a turn's events that are still at one of the times
// from, the flattened time or the turn's start, to the turn's own time to,
// and with them the time its thread settings were applied.
func (s *Store) RetimeTurnEvents(ctx context.Context, sessionID, turnID string, to time.Time, from ...time.Time) (int64, error) {
	if sessionID == "" || turnID == "" || to.IsZero() {
		return 0, nil
	}
	local := to.In(s.Location())
	var moved int64
	for _, at := range from {
		if at.IsZero() || at.Unix() == to.Unix() {
			continue
		}
		result, err := s.writer().ExecContext(ctx, `UPDATE usage_events SET usage_at=?,local_date=?,local_hour=?,hour_start=?
			WHERE provenance='session_jsonl' AND session_id=? AND turn_id=? AND usage_at=?`,
			to.Unix(), local.Format("2006-01-02"), local.Format("2006-01-02T15"), unixOrZero(HourStart(local)),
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
