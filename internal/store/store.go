// Package store is the Codex ledger: the usage read from rollouts, how far each
// rollout was read, and the queries the pages and exports make.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"modernc.org/sqlite"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/pricing"
	"tokenusage/internal/sqlitedb"
)

type Store struct {
	// db is the single writer used by ingestion and migrations. readDB is a
	// small read-only pool so dashboard queries do not queue behind a scan.
	db       *sql.DB
	readDB   *sql.DB
	machine  model.Machine
	tx       *sql.Tx
	location *time.Location
}

// The queries match homes, modes and models by the same rules the Go side
// uses. SQLite's lower() folds only ASCII, so homes are compared by their key;
// tu_mode_rank lets an update keep the modes that rest on stronger evidence.
func init() {
	register := func(name string, value func(string) driver.Value) {
		sqlite.MustRegisterDeterministicScalarFunction(name, 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			text, _ := args[0].(string)
			return value(text), nil
		})
	}
	register("tu_home_key", func(home string) driver.Value { return fspath.Key(home) })
	register("tu_mode_rank", func(source string) driver.Value { return int64(modeRank(source)) })
	register("tu_relay_model", func(name string) driver.Value { return int64(boolInt(pricing.CodexRelayName(name))) })
}

func Open(path string) (*Store, error) {
	db, err := sqlitedb.Create(path)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := s.prepare(path); err != nil {
		_ = s.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	return s, nil
}

// OpenReadOnly opens a ledger to look at, and leaves it as it is.
func OpenReadOnly(path string) (*Store, error) {
	db, err := sqlitedb.OpenReadOnly(path, 1, 5*time.Second)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := s.readSettled(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// readSettled reads what was settled when the ledger was made: its time zone
// and the computer it is of.
func (s *Store) readSettled(ctx context.Context) error {
	if err := checkSchemaVersion(ctx, s.db); err != nil {
		return err
	}
	zone, err := sqlitedb.Meta(ctx, s.db, "accounting_timezone")
	if err != nil {
		return err
	}
	if zone != "" {
		if err := s.countIn(zone); err != nil {
			return err
		}
	}
	machine, err := sqlitedb.Meta(ctx, s.db, "machine")
	_ = json.Unmarshal([]byte(machine), &s.machine)
	return err
}

// prepare brings the database to the current schema and opens the read pool.
func (s *Store) prepare(path string) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, step := range []func(context.Context) error{s.migrate, s.initTimezone, s.ensureMachine} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	if s.readDB, err = sqlitedb.OpenReadOnly(path, 2, 5*time.Second); err != nil {
		return err
	}
	if err := s.readDB.PingContext(ctx); err != nil {
		return fmt.Errorf("開啟唯讀查詢池: %w", err)
	}
	return nil
}

func (s *Store) Close() error {
	var readErr error
	if s.readDB != nil {
		readErr = s.readDB.Close()
	}
	return errors.Join(readErr, s.db.Close())
}

func (s *Store) Machine() model.Machine { return s.machine }

func (s *Store) reader() sqlitedb.Querier {
	if s.tx != nil {
		return s.tx
	}
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

func (s *Store) writer() sqlitedb.Querier {
	if s.tx != nil {
		return s.tx
	}
	return s.db
}

// within is the store bound to a transaction.
func (s *Store) within(tx *sql.Tx) *Store {
	return &Store{db: s.db, tx: tx, machine: s.machine, location: s.location}
}

// write runs fn in a transaction of its own, or in the one the store is bound to.
func (s *Store) write(ctx context.Context, fn func(sqlitedb.Querier) error) error {
	if s.tx != nil {
		return fn(s.tx)
	}
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error { return fn(tx) })
}

// Ingest serializes cursor reads across processes with BEGIN IMMEDIATE. Events,
// classification corrections, turn modes, progress and file offsets commit as
// one unit. A failed file can be retried without losing or duplicating usage.
func (s *Store) Ingest(ctx context.Context, fn func(*Store) error) error {
	return sqlitedb.Tx(ctx, s.db, func(tx *sql.Tx) error { return fn(s.within(tx)) })
}

// ReadSnapshot keeps rows, costs and their revision in the same WAL snapshot.
func (s *Store) ReadSnapshot(ctx context.Context, fn func(*Store) error) error {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(s.within(tx))
}

// DataRevision changes whenever the recorded usage, sessions or plans do.
func (s *Store) DataRevision(ctx context.Context) (uint64, error) {
	var revision uint64
	err := s.reader().QueryRowContext(ctx, `SELECT value FROM meta WHERE key='data_revision'`).Scan(&revision)
	return revision, err
}

func (s *Store) ensureMachine(ctx context.Context) error {
	raw, err := sqlitedb.Meta(ctx, s.writer(), "machine")
	if err != nil {
		return err
	}
	if json.Unmarshal([]byte(raw), &s.machine) == nil && s.machine.ID != "" {
		return nil
	}
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "unknown-host"
	}
	s.machine = model.Machine{
		ID:       newUUID(),
		Label:    hostname + " · " + runtime.GOOS,
		Hostname: hostname,
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
	}
	data, _ := json.Marshal(s.machine)
	return sqlitedb.SetMeta(ctx, s.writer(), "machine", string(data))
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func defaultAgent(value string) string {
	if value == "" {
		return "main"
	}
	return value
}

func newUUID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:]) // never fails
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

func hashString(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
