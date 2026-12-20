package store

import (
	"context"
	"strings"
)

// CursorPathsEndingWith lists the paths of cursors whose path ends with
// suffix, compared without ASCII case. Callers check the exact file name.
func (s *Store) CursorPathsEndingWith(ctx context.Context, suffix string) ([]string, error) {
	escaped := strings.NewReplacer("~", "~~", "%", "~%", "_", "~_").Replace(suffix)
	rows, err := s.writer().QueryContext(ctx, `SELECT path FROM file_cursors WHERE path LIKE ? ESCAPE '~' ORDER BY offset DESC, path`, "%"+escaped)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		out = append(out, path)
	}
	return out, rows.Err()
}

// MoveCursor addresses a rollout's cursor, per-file markers and the events
// read from it by the path the file moved to.
func (s *Store) MoveCursor(ctx context.Context, from, to string) error {
	if _, err := s.writer().ExecContext(ctx, `UPDATE file_cursors SET path=? WHERE path=?`, to, from); err != nil {
		return err
	}
	if _, err := s.writer().ExecContext(ctx, `UPDATE usage_events SET origin_path=? WHERE origin_path=?`, to, from); err != nil {
		return err
	}
	for _, table := range []string{"mode_file_backfills", "plan_backfills", "relationship_backfills", "provider_backfills"} {
		if _, err := s.writer().ExecContext(ctx, `INSERT OR IGNORE INTO `+table+`(path) SELECT ? FROM `+table+` WHERE path=?`, to, from); err != nil {
			return err
		}
		if _, err := s.writer().ExecContext(ctx, `DELETE FROM `+table+` WHERE path=?`, from); err != nil {
			return err
		}
	}
	return nil
}

// EventExists reports whether an event with this identity is recorded.
func (s *Store) EventExists(ctx context.Context, id string) (bool, error) {
	var found bool
	err := s.writer().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_events WHERE id=?)`, id).Scan(&found)
	return found, err
}
