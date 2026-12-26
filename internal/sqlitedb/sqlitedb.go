// Package sqlitedb is what the program's databases share: opening a SQLite
// file, running a transaction, reading rows and the table of settings.
package sqlitedb

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"tokenusage/internal/fspath"
)

// Querier is a database or a transaction in one.
type Querier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Create opens one of the program's own databases for reading and writing,
// making it when it is new. Its single connection takes turns, and it waits
// for another process that is writing.
func Create(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	log, err := os.Stat(path + "-wal")
	large := err == nil && log.Size() > keptWAL
	db, err := open(path, 1, "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"+
		"&_pragma=journal_size_limit("+strconv.Itoa(keptWAL)+")")
	if err == nil && large {
		// SQLite itself would cut down what an earlier version left only once as
		// much is written again. While another program reads the database, it
		// stays as it is.
		_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return db, err
}

// keptWAL is how much of the write-ahead log stays on disk once its content is
// in the database: SQLite empties it at about this size, and a large
// transaction would leave it at its own.
const keptWAL = 4 << 20

// OpenReadOnly opens an existing database without ever writing to it, on up to
// connections at once, waiting at most busy for a writer.
func OpenReadOnly(path string, connections int, busy time.Duration) (*sql.DB, error) {
	return open(path, connections, "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout("+strconv.FormatInt(busy.Milliseconds(), 10)+")")
}

func open(path string, connections int, options string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", uri(path, options))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(connections)
	db.SetMaxIdleConns(connections)
	return db, nil
}

// uri names a database file as a file: URI with the given query, including
// drive-letter and UNC paths on Windows.
func uri(path, query string) string {
	path = fspath.StripExtended(path)
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	name := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: query}
	// SQLite takes no host but its own machine's: a UNC path keeps its server
	// as part of the path, after an empty host.
	if runtime.GOOS == "windows" && !strings.HasPrefix(name.Path, "//") {
		name.Path = "/" + name.Path
	}
	return name.String()
}

// Tx runs fn in a transaction, which is kept only when fn returns no error.
func Tx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Each runs a query and hands its rows to fn one by one.
func Each(ctx context.Context, db Querier, fn func(*sql.Rows) error, query string, args ...any) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Collect gathers the rows of a query, each read into an item by scan. The
// list is never nil, so that it reads as an empty one in JSON.
func Collect[T any](ctx context.Context, db Querier, scan func(*sql.Rows, *T) error, query string, args ...any) ([]T, error) {
	out := []T{}
	err := Each(ctx, db, func(rows *sql.Rows) error {
		var item T
		if err := scan(rows, &item); err != nil {
			return err
		}
		out = append(out, item)
		return nil
	}, query, args...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Column gathers the only column of a query.
func Column[T any](ctx context.Context, db Querier, query string, args ...any) ([]T, error) {
	return Collect(ctx, db, func(rows *sql.Rows, value *T) error { return rows.Scan(value) }, query, args...)
}

// Row reads the first row of a query into dest, and reports whether there is
// one.
func Row(ctx context.Context, db Querier, dest []any, query string, args ...any) (bool, error) {
	err := db.QueryRowContext(ctx, query, args...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Exists reports whether a query has a row.
func Exists(ctx context.Context, db Querier, query string, args ...any) (bool, error) {
	var found bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(`+query+`)`, args...).Scan(&found)
	return found, err
}

// Columns names the columns of a table, none when there is no such table.
func Columns(ctx context.Context, db Querier, table string) (map[string]bool, error) {
	names, err := Column[string](ctx, db, `SELECT name FROM pragma_table_info(?)`, table)
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out, err
}

// Meta returns a setting kept in the meta table, "" when there is none.
func Meta(ctx context.Context, db Querier, key string) (string, error) {
	var value string
	_, err := Row(ctx, db, []any{&value}, `SELECT value FROM meta WHERE key=?`, key)
	return value, err
}

func SetMeta(ctx context.Context, db Querier, key, value string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// Seconds is a time as its column keeps it, 0 for the zero time.
func Seconds(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// Unix reads a column of Unix seconds into t, in UTC; 0 is the zero time.
func Unix(t *time.Time) sql.Scanner { return unixTime{t} }

type unixTime struct{ t *time.Time }

func (u unixTime) Scan(value any) error {
	var seconds sql.NullInt64
	if err := seconds.Scan(value); err != nil {
		return err
	}
	*u.t = time.Time{}
	if seconds.Int64 > 0 {
		*u.t = time.Unix(seconds.Int64, 0).UTC()
	}
	return nil
}
