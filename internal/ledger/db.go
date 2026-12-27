// Package ledger keeps the durable Claude Code and Antigravity usage ledgers.
// Both ledgers keep a stable SQLite layout (records, state and revision
// audit tables) and JSON payloads, so the saved history, revision audit rows
// and pricing overrides stay readable across versions.
package ledger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"tokenusage/internal/sqlitedb"
)

// schema is what both ledgers keep: a JSON document for each request, and the
// state of scans and of the pricing dialog.
const schema = `
CREATE TABLE IF NOT EXISTS records(id TEXT PRIMARY KEY,payload TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS state(id TEXT PRIMARY KEY,payload TEXT NOT NULL);`

// retired clears what releases before 1.2.0 kept and nothing reads now. Their
// triggers ignored a record without the accountingRevision they wrote in each.
const retired = `
DROP TRIGGER IF EXISTS records_revision_guard_update;
DROP TRIGGER IF EXISTS records_revision_guard_insert;
DELETE FROM state WHERE id IN ('sources','known-sources','accounting-revision');`

type ledgerDB struct {
	db *sql.DB
}

// openLedger opens a ledger with the table of its own that keeps what
// corrections replaced.
func openLedger(directory string, revisions string) (*ledgerDB, error) {
	path := filepath.Join(directory, "usage.sqlite")
	db, err := sqlitedb.Create(path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := db.ExecContext(ctx, schema+revisions+retired); err != nil {
		db.Close()
		return nil, err
	}
	return &ledgerDB{db: db}, nil
}

func (l *ledgerDB) Close() error { return l.db.Close() }

type rawRecord struct {
	ID      string
	Payload string
}

// records lists the saved requests in the order they were recorded.
func records(ctx context.Context, db sqlitedb.Querier) ([]rawRecord, error) {
	return sqlitedb.Collect(ctx, db, func(rows *sql.Rows, r *rawRecord) error {
		return rows.Scan(&r.ID, &r.Payload)
	}, `SELECT id,payload FROM records ORDER BY rowid`)
}

// putRecord saves a request, which keeps its place when it was saved before.
func putRecord(ctx context.Context, tx *sql.Tx, id, payload string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO records(id,payload) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET payload=excluded.payload`, id, payload)
	return err
}

// state reads one JSON document from the state table. found is false when the
// key has never been written.
func (l *ledgerDB) state(ctx context.Context, id string, out any) (found bool, err error) {
	return state(ctx, l.db, id, out)
}

func state(ctx context.Context, db sqlitedb.Querier, id string, out any) (found bool, err error) {
	var payload string
	found, err = sqlitedb.Row(ctx, db, []any{&payload}, `SELECT payload FROM state WHERE id=?`, id)
	if err != nil || !found {
		return false, err
	}
	return true, jsonUnmarshal(payload, out)
}

func putState(ctx context.Context, db sqlitedb.Querier, id string, value any) error {
	encoded, err := marshalJS(value)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO state(id,payload) VALUES(?,?)`, id, encoded)
	return err
}

// scanInfo is the latest scan of a ledger, kept in its state table.
type scanInfo struct {
	SourceFiles      int `json:"sourceFiles"`
	FilesProcessed   int `json:"filesProcessed"`
	UnchangedSources int `json:"unchangedSources"`
	// InvalidLines are lines read this scan that hold no valid usage; each is
	// skipped.
	InvalidLines int `json:"invalidLines"`
	Observations int `json:"observations"`
	Inserted     int `json:"inserted"`
	Updated      int `json:"updated"`
	// Issues are what a scan came across that may need a look, other than in
	// what it read.
	Issues []string `json:"issues,omitempty"`
	scanMark
}

func (s *scanInfo) issue(text string) {
	if !slices.Contains(s.Issues, text) {
		s.Issues = append(s.Issues, text)
	}
}

// scanMark tells one scan of a ledger from the others, whatever process made it.
// Two can be made at the same time by the clock, so they are counted as well.
type scanMark struct {
	Number   int64  `json:"number"`
	LastScan string `json:"lastScan"`
}

// scanned is a scan and the one before it, and whether it found nothing to save.
type scanned struct {
	mark, before scanMark
	idle         bool
}

// saveScan saves a scan: what it read, by save, and the fingerprints its
// sources now have. An idle one, which found all as it was, leaves those alone.
func saveScan[F comparable](ctx context.Context, db *ledgerDB, scan *scanInfo, fingerprints map[string]F, idle bool, save func(tx *sql.Tx) error) (s scanned, err error) {
	s.idle = idle
	err = sqlitedb.Tx(ctx, db.db, func(tx *sql.Tx) error {
		var last scanInfo
		if _, err := state(ctx, tx, "scan", &last); err != nil {
			return err
		}
		scan.scanMark = scanMark{last.Number + 1, jsISOTime(time.Now())}
		s.mark, s.before = scan.scanMark, last.scanMark
		if !s.idle {
			if err := save(tx); err != nil {
				return err
			}
			if err := putState(ctx, tx, "source-fingerprints", fingerprints); err != nil {
				return err
			}
		}
		return putState(ctx, tx, "scan", scan)
	})
	return s, err
}

func jsonUnmarshal(payload string, out any) error { return json.Unmarshal([]byte(payload), out) }

func hashText(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// marshalJS encodes like JSON.stringify: no HTML escaping, no trailing newline.
func marshalJS(value any) (string, error) {
	var builder strings.Builder
	encoder := json.NewEncoder(&builder)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(builder.String(), "\n"), nil
}

// jsISOTime mirrors Date.prototype.toISOString.
func jsISOTime(value time.Time) string {
	return value.UTC().Format("2006-01-02T15:04:05.000Z")
}

// parseJSTime accepts the ISO forms Claude Code and Antigravity write.
func parseJSTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04", "2006-01-02"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}
