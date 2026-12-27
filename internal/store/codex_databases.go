package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

// ReadStateThreads reads only metadata from a Codex state database. It probes
// columns first, so older/newer internal schemas fall back without a crash.
func ReadStateThreads(ctx context.Context, path, codexHome string) ([]model.SessionInfo, error) {
	db, err := sqlitedb.OpenReadOnly(path, 1, 3*time.Second)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	columns, err := sqlitedb.Columns(ctx, db, "threads")
	if err != nil {
		return nil, err
	}
	if !columns["id"] || !columns["rollout_path"] {
		return nil, fmt.Errorf("threads schema 缺少 id/rollout_path")
	}
	parents, err := spawnParents(ctx, db)
	if err != nil {
		return nil, err
	}
	names := threadNames(codexHome)
	field := func(name, kind, fallback string) string {
		if !columns[name] {
			return fallback
		}
		return "COALESCE(CAST(" + name + " AS " + kind + ")," + fallback + ")"
	}
	var fields []string
	for _, name := range []string{"id", "rollout_path", "cwd", "name", "title", "model", "source", "thread_source", "agent_role", "cli_version"} {
		fields = append(fields, field(name, "TEXT", "''"))
	}
	for _, name := range []string{"tokens_used", "created_at", "updated_at", "archived"} {
		fields = append(fields, field(name, "INTEGER", "0"))
	}
	return sqlitedb.Collect(ctx, db, func(rows *sql.Rows, item *model.SessionInfo) error {
		var name, source, agentRole string
		var created, updated, archived int64
		if err := rows.Scan(&item.SessionID, &item.RolloutPath, &item.ProjectPath,
			&name, &item.Title, &item.Model, &source, &item.ThreadSource, &agentRole, &item.CLIValue,
			&item.TokensUsed, &created, &updated, &archived); err != nil {
			return err
		}
		item.CodexHome = codexHome
		item.Title = cmp.Or(strings.TrimSpace(name), names[item.SessionID], item.Title)
		item.RolloutPath, item.ProjectPath = logicalRollout(item.RolloutPath), fspath.Project(item.ProjectPath)
		item.ParentSessionID = cmp.Or(model.SpawnParent(json.RawMessage(source)), parents[item.SessionID])
		item.Source = strings.TrimSpace(source)
		if strings.HasPrefix(item.Source, "{") {
			item.Source = cmp.Or(model.SourceKind(item.Source), "structured")
		}
		item.AgentType = model.ClassifyAgent(item.Source, item.ThreadSource, agentRole)
		item.CreatedAt = flexibleEpoch(created)
		item.UpdatedAt = flexibleEpoch(updated)
		item.Archived, item.ArchivedKnown = archived != 0, columns["archived"]
		return nil
	}, "SELECT "+strings.Join(fields, ",")+" FROM threads")
}

// threadNames are the names people gave the conversations of a Codex home, as
// the list it adds to at every change tells them: the last one of each counts.
func threadNames(home string) map[string]string {
	data, err := os.ReadFile(filepath.Join(home, "session_index.jsonl"))
	if err != nil {
		return nil
	}
	names := map[string]string{}
	for line := range bytes.Lines(bytes.TrimPrefix(data, []byte("\ufeff"))) {
		var thread struct {
			ID   string `json:"id"`
			Name string `json:"thread_name"`
		}
		if json.Unmarshal(line, &thread) == nil {
			names[thread.ID] = strings.TrimSpace(thread.Name)
		}
	}
	return names
}

// logicalRollout is the path a rollout is known by. Codex can name the
// compressed copy that replaced it, which goes by the name of the original.
func logicalRollout(path string) string {
	path = fspath.StripExtended(path)
	if plain, _ := fspath.CutCompressed(path); strings.HasSuffix(strings.ToLower(plain), ".jsonl") {
		return plain
	}
	return path
}

// spawnParents names the parent of every thread that was spawned by one only.
func spawnParents(ctx context.Context, db *sql.DB) (map[string]string, error) {
	columns, err := sqlitedb.Columns(ctx, db, "thread_spawn_edges")
	if err != nil || !columns["child_thread_id"] || !columns["parent_thread_id"] {
		return nil, err
	}
	parents := map[string]string{}
	err = sqlitedb.Each(ctx, db, func(rows *sql.Rows) error {
		var child, parent string
		err := rows.Scan(&child, &parent)
		parents[child] = parent
		return err
	}, `SELECT child_thread_id,MIN(parent_thread_id) FROM thread_spawn_edges
		WHERE child_thread_id<>'' AND parent_thread_id<>'' GROUP BY child_thread_id HAVING COUNT(DISTINCT parent_thread_id)=1`)
	return parents, err
}

// FindLatestStateDB returns the state database a Codex home last wrote to, ""
// when it has none.
func FindLatestStateDB(home string) string {
	if found := CodexDatabases(home, "state_"); len(found) > 0 {
		return found[0]
	}
	return ""
}

// CodexDatabases lists the databases of a Codex home whose name starts with
// prefix, the one written last first. Codex keeps them in the home or in its
// folder sqlite, where an older copy can be left.
func CodexDatabases(home, prefix string) []string {
	written := map[string]time.Time{}
	for _, dir := range []string{home, filepath.Join(home, "sqlite")} {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			if !strings.HasPrefix(entry.Name(), prefix) || !strings.HasSuffix(entry.Name(), ".sqlite") || !fspath.IsFile(path, entry) {
				continue
			}
			info, err := os.Stat(path)
			if err != nil {
				continue
			}
			written[path] = info.ModTime()
			// What was written last may still be in the write-ahead log only.
			if log, err := os.Stat(path + "-wal"); err == nil && log.Size() > 0 && log.ModTime().After(info.ModTime()) {
				written[path] = log.ModTime()
			}
		}
	}
	return slices.SortedFunc(maps.Keys(written), func(a, b string) int {
		return cmp.Or(written[b].Compare(written[a]), cmp.Compare(b, a))
	})
}

// flexibleEpoch reads a time given in seconds, or in milli-, micro- or
// nanoseconds.
func flexibleEpoch(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	switch {
	case value > 1e18:
		return time.Unix(0, value).UTC()
	case value > 1e15:
		return time.Unix(0, value*1e3).UTC()
	case value > 1e12:
		return time.UnixMilli(value).UTC()
	default:
		return time.Unix(value, 0).UTC()
	}
}

// DiagnosticProgress is how far a diagnostic log was read.
type DiagnosticProgress struct {
	Path                     string
	LastID, LastTS, TargetID int64
	State                    string
}

// DiagnosticCursor returns how far a log was read, from its start when it was
// not.
func (s *Store) DiagnosticCursor(ctx context.Context, path string) (DiagnosticProgress, error) {
	p := DiagnosticProgress{Path: path, State: "pending"}
	_, err := sqlitedb.Row(ctx, s.reader(), []any{&p.LastID, &p.LastTS, &p.TargetID, &p.State},
		`SELECT last_id,last_ts,target_id,state FROM diagnostic_cursors WHERE path=?`, path)
	return p, err
}

func (s *Store) PutDiagnosticCursor(ctx context.Context, p DiagnosticProgress) error {
	_, err := s.writer().ExecContext(ctx, `INSERT INTO diagnostic_cursors VALUES(?,?,?,?,?) ON CONFLICT(path)
		DO UPDATE SET last_id=excluded.last_id,last_ts=excluded.last_ts,target_id=excluded.target_id,state=excluded.state`, p.Path, p.LastID, p.LastTS, p.TargetID, p.State)
	return err
}
