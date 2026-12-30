package store

import (
	"context"
	"database/sql"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

// AddWarning notes a problem with a path, again if it was noted before. The
// pages show that there is one, not how often it was met.
func (s *Store) AddWarning(ctx context.Context, kind, path, detail string) error {
	return s.write(ctx, func(db sqlitedb.Querier) error {
		noted, err := sqlitedb.Exists(ctx, db, `SELECT 1 FROM warnings WHERE kind=? AND path=? AND detail=?`, kind, path, detail)
		if err != nil {
			return err
		}
		if _, err := putWarning(ctx, db, kind, path, detail, ""); err != nil || noted {
			return err
		}
		return moveRevision(ctx, db)
	})
}

// Warned reports whether a file has a warning of a kind.
func (s *Store) Warned(ctx context.Context, kind, path string) (bool, error) {
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM warnings WHERE kind=? AND path=?`, kind, path)
}

// moveRevision tells the pages that what they show changed, for what
// revisionTriggers do not cover.
func moveRevision(ctx context.Context, db sqlitedb.Querier) error {
	_, err := db.ExecContext(ctx, `UPDATE meta SET value=CAST(value AS INTEGER)+1 WHERE key='data_revision'`)
	return err
}

// putWarning adds a warning, or updates the one noted of the same kind and
// path when that is within the condition given. It returns how many changed.
func putWarning(ctx context.Context, db sqlitedb.Querier, kind, path, detail, condition string) (int64, error) {
	now := time.Now().Unix()
	result, err := db.ExecContext(ctx, `INSERT INTO warnings(
		created_at,first_seen,occurrences,kind,path,detail,fingerprint) VALUES(?,?,1,?,?,?,?)
		ON CONFLICT(kind,path) DO UPDATE SET created_at=excluded.created_at,
		detail=excluded.detail,fingerprint=excluded.fingerprint,
		occurrences=warnings.occurrences+1`+condition,
		now, now, kind, path, detail, hashString(kind+"\x00"+path+"\x00"+detail))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// Warnings lists the problems noted, the latest first.
func (s *Store) Warnings(ctx context.Context, limit int) ([]model.Warning, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	return sqlitedb.Collect(ctx, s.reader(), func(rows *sql.Rows, item *model.Warning) error {
		return rows.Scan(&item.ID, sqlitedb.Unix(&item.CreatedAt), sqlitedb.Unix(&item.FirstSeen), &item.Occurrences, &item.Kind, &item.Path, &item.Detail)
	}, `SELECT id,created_at,first_seen,occurrences,kind,path,detail
		FROM warnings ORDER BY created_at DESC,id DESC LIMIT ?`, limit)
}

// ClearResolvedFileWarnings removes the warnings that kept a file from being
// read once a later scan has read it. It never clears parser, timestamp, or
// malformed-record warnings that may still describe an accounting gap.
func (s *Store) ClearResolvedFileWarnings(ctx context.Context, path string) error {
	return s.write(ctx, func(db sqlitedb.Querier) error {
		deleted, err := db.ExecContext(ctx, `DELETE FROM warnings
			WHERE path=? AND kind IN ('rollout_rewritten','rollout_truncated','rollout_scan','rollout_stat')`, path)
		if err != nil {
			return err
		}
		if cleared, err := deleted.RowsAffected(); err != nil || cleared == 0 {
			return err
		}
		return moveRevision(ctx, db)
	})
}

// UpdateScanState reconciles discovery warnings only after a successful scan.
// It also replaces legacy state_schema rows and warnings for a previous state
// database in this home, without touching record-level accounting warnings.
func (s *Store) UpdateScanState(ctx context.Context, home, stateDB string, files int64, warningKind, warning string) error {
	return s.write(ctx, func(db sqlitedb.Querier) error {
		deleted, err := db.ExecContext(ctx, `DELETE FROM warnings
			WHERE kind IN ('state_schema','state_rollout_missing')
			AND (path=? OR path=(SELECT state_db FROM scan_state WHERE codex_home=?))
			AND (path<>? OR kind<>? OR ?='')`, stateDB, home, stateDB, warningKind, warning)
		if err != nil {
			return err
		}
		changed, err := deleted.RowsAffected()
		if err != nil {
			return err
		}
		if warning != "" {
			count, err := putWarning(ctx, db, warningKind, stateDB, warning, ` WHERE warnings.detail<>excluded.detail`)
			if err != nil {
				return err
			}
			changed += count
		}
		if changed > 0 {
			if err := moveRevision(ctx, db); err != nil {
				return err
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO scan_state(
			codex_home,last_scan,state_db,files_scanned,warning) VALUES(?,?,?,?,?)
			ON CONFLICT(codex_home) DO UPDATE SET last_scan=excluded.last_scan,
			state_db=excluded.state_db,files_scanned=excluded.files_scanned,warning=excluded.warning`,
			home, time.Now().Unix(), stateDB, files, warning); err != nil {
			return err
		}
		return nil
	})
}
