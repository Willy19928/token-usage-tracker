// Package limits records the 5-hour and weekly usage windows each service
// reports: Codex in its rollouts, Claude through the official usage endpoint
// and Antigravity through its own local language server.
package limits

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"time"

	"tokenusage/internal/sqlitedb"
)

// Providers in the order the page shows them.
const (
	Codex       = "codex"
	Claude      = "claude"
	Antigravity = "antigravity"
)

// Reported reset times drift by a few seconds between snapshots of the same
// window, so observations this close together belong to one window.
const (
	resetTolerance   = 2 * time.Minute
	toleranceSeconds = int64(resetTolerance / time.Second)
)

// sameReset reports whether two reset times, in Unix seconds, are the same one.
func sameReset(a, b int64) bool { return abs64(a-b) <= toleranceSeconds }

func abs64(value int64) int64 { return max(value, -value) }

// Observation is one reading of one limit.
type Observation struct {
	Provider      string
	Account       string
	Plan          string
	Key           string
	Label         string
	WindowMinutes int
	UsedPercent   float64
	ResetsAt      time.Time
	ObservedAt    time.Time
}

// Window is a limit period with the highest and latest usage observed in it.
type Window struct {
	Provider      string    `json:"provider"`
	Account       string    `json:"account"`
	Plan          string    `json:"plan"`
	Key           string    `json:"key"`
	Label         string    `json:"label"`
	WindowMinutes int       `json:"window_minutes"`
	ResetsAt      time.Time `json:"resets_at"`
	FirstSeen     time.Time `json:"first_seen"`
	LastSeen      time.Time `json:"last_seen"`
	MaxPercent    float64   `json:"max_percent"`
	LastPercent   float64   `json:"last_percent"`
	// StartedAt is set when the window began at an early reset that kept the
	// reset time, rather than a full window before ResetsAt; EndedAt when it
	// ended before ResetsAt.
	StartedAt time.Time `json:"started_at,omitzero"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
	// GrewAt is when the window's highest usage was first read: every request
	// it counted was written by then.
	GrewAt time.Time `json:"-"`
}

// Account is a signed-in identity seen for a provider. An unknown account is
// one recorded before account tracking began, known only by its plan and the
// reset of its longest window.
type Account struct {
	Provider       string    `json:"provider"`
	ID             string    `json:"id"`
	Email          string    `json:"email"`
	Plan           string    `json:"plan"`
	FirstSeen      time.Time `json:"first_seen"`
	LastSeen       time.Time `json:"last_seen"`
	Unknown        bool      `json:"unknown,omitempty"`
	AnchorResetsAt time.Time `json:"anchor_resets_at,omitzero"`
	// Hidden is set when the account was removed from the current view.
	Hidden bool `json:"hidden,omitempty"`
}

type Store struct {
	db *sql.DB

	// spans is codex_usage_accounts as CodexUsageRanges reads it, by home and
	// time; nil when it has to be read again.
	spansMu sync.Mutex
	spans   []usageSpan
}

// Open opens or creates limits.sqlite in directory.
func Open(directory string) (*Store, error) {
	db, err := sqlitedb.Create(filepath.Join(directory, "limits.sqlite"))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := prepare(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// fileCursor is how far a rollout was read: offset into it, its size and
// modification time then (0 when not known), a hash of the bytes before offset
// ("" when not known), whether that part has records at the rollout's opening
// time, and its token counter there.
type fileCursor struct {
	offset, size, modified int64
	boundary               string
	flat                   bool
	counter                tokenCounter
}

func (s *Store) cursor(ctx context.Context, path string) (fileCursor, error) {
	var c fileCursor
	_, err := sqlitedb.Row(ctx, s.db, []any{&c.offset, &c.size, &c.modified, &c.boundary, &c.flat, &c.counter.Input, &c.counter.Output, &c.counter.told,
		&c.counter.copied.Input, &c.counter.copied.Output},
		`SELECT offset,size,modified,boundary,flat,counter_input,counter_output,counter_told,copied_input,copied_output FROM file_cursors WHERE path=?`, path)
	return c, err
}

func (s *Store) putCursor(ctx context.Context, path string, c fileCursor) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO file_cursors(path,offset,size,modified,boundary,flat,counter_input,counter_output,counter_told,
		copied_input,copied_output) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		path, c.offset, c.size, c.modified, c.boundary, c.flat, c.counter.Input, c.counter.Output, c.counter.told,
		c.counter.copied.Input, c.counter.copied.Output)
	return err
}

// dropCursors forgets where the files that gone names were read up to.
func (s *Store) dropCursors(ctx context.Context, gone func(path string) bool) error {
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error {
		paths, err := sqlitedb.Column[string](ctx, tx, `SELECT path FROM file_cursors`)
		if err != nil {
			return err
		}
		for _, path := range paths {
			if !gone(path) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM file_cursors WHERE path=?`, path); err != nil {
				return err
			}
		}
		return nil
	})
}
