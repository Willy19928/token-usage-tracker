package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

type FileCursor struct {
	Accounting    AccountingState
	Path          string
	CodexHome     string
	Size          int64
	ModifiedNanos int64
	Offset        int64
	SessionID     string
	ForkedFromID  string
	ReplayOffset  int64
	Model         string
	TurnID        string
	ProjectPath   string
	Source        string
	AgentType     string
	Segment       int64
	PrefixHash    string
	// BoundaryHash identifies the bytes just before Offset, so that a file
	// cut short and written past its old size is not read from mid-line.
	BoundaryHash string
	// ServiceTier is the thread's service tier last applied in this file.
	ServiceTier string
	// ContextTurn is the turn whose turn_context set Model; SettingsModel is
	// the model last applied to the thread, for a turn not yet given one.
	ContextTurn   string
	SettingsModel string
	LastEventID   string
	Cumulative    model.TokenUsage
	// InheritedBaseline marks a session-wide cumulative value loaded for a
	// new/restored file rather than this file's own last snapshot. It is
	// persisted: a file is often read once before its first token_count and
	// again after, and the second read must still know the baseline is not its
	// own.
	InheritedBaseline bool
	Rewrite           RolloutRewrite
}

// AccountingState records the interpretation of total_token_usage separately
// from the context turn, which may change before the next token snapshot.
type AccountingState struct {
	Scope      string `json:"scope,omitempty"`
	LastTurnID string `json:"last_turn_id,omitempty"`
	// OneRequest is set while the counter holds just one request.
	OneRequest bool `json:"one_request,omitempty"`
	// Opened is the counter that LastTurnID began with, where that is known.
	Opened *model.TokenUsage `json:"opened,omitempty"`
}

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
	// Rewritten marks a file that opened with a later compaction window, and
	// Window is which one, unless an earlier version read it.
	Rewritten bool  `json:"rewritten,omitempty"`
	Window    int64 `json:"window,omitempty"`
	// Reanchored marks a file read on from another place, as the part read
	// before was changed since.
	Reanchored bool `json:"reanchored,omitempty"`
	// Trimmed is the thread usage before that compaction, waiting for the
	// first token count, and TrimmedID the compaction's response.
	Trimmed   *model.TokenUsage `json:"trimmed,omitempty"`
	TrimmedID string            `json:"trimmed_id,omitempty"`
	// Inherited is the thread counter of another thread whose compacted
	// context this file opened on: the thread's own counter starts from it.
	Inherited *model.TokenUsage `json:"inherited,omitempty"`
	// Opens is how the counter of a file that is a fork's or goes on from
	// another one began, empty until its first token count.
	Opens *CounterOpening `json:"opens,omitempty"`
}

// CounterOpening is a file's first token count, and how much of it was taken to
// be counted elsewhere before.
type CounterOpening struct {
	Total  model.TokenUsage `json:"total"`
	Last   model.TokenUsage `json:"last"`
	Before model.TokenUsage `json:"before"`
	// ForkedAt is when the thread was forked, for a fork that tells nothing of
	// what it goes on from: its counter began at its parent's at that time.
	ForkedAt time.Time `json:"forked_at,omitzero"`
}

// GetCursor returns how far a rollout was read, and whether it was.
func (s *Store) GetCursor(ctx context.Context, path string) (FileCursor, bool, error) {
	var out FileCursor
	var cumulative, accounting, rewrite string
	found, err := sqlitedb.Row(ctx, s.writer(), []any{
		&out.Path, &out.CodexHome, &out.Size, &out.ModifiedNanos, &out.Offset,
		&out.SessionID, &out.ForkedFromID, &out.ReplayOffset, &out.Model, &out.TurnID, &out.ProjectPath, &out.Source,
		&out.AgentType, &out.Segment, &out.PrefixHash, &out.LastEventID, &cumulative, &accounting, &out.InheritedBaseline, &rewrite,
		&out.BoundaryHash, &out.ServiceTier, &out.ContextTurn, &out.SettingsModel},
		`SELECT path,codex_home,size,modified_nanos,offset,
		session_id,forked_from_id,replay_offset,model,turn_id,project_path,source,agent_type,segment,prefix_hash,last_event_id,cumulative_json,accounting_json,inherited_baseline,rewrite_json,boundary_hash,service_tier,
		context_turn,settings_model
		FROM file_cursors WHERE path=?`, path)
	if err != nil || !found {
		return FileCursor{Path: path}, false, err
	}
	_ = json.Unmarshal([]byte(cumulative), &out.Cumulative)
	_ = json.Unmarshal([]byte(accounting), &out.Accounting)
	_ = json.Unmarshal([]byte(rewrite), &out.Rewrite)
	// The anchor and the thread state were saved at one offset. An older
	// version moves the offset without them, so they no longer describe it.
	at, hash, _ := strings.Cut(out.BoundaryHash, ":")
	if offset, err := strconv.ParseInt(at, 10, 64); err != nil || offset != out.Offset {
		out.BoundaryHash, out.ServiceTier, out.ContextTurn, out.SettingsModel = "", "", "", ""
	} else {
		out.BoundaryHash = hash
	}
	return out, true, nil
}

func (s *Store) PutCursor(ctx context.Context, in FileCursor) error {
	anchor := strconv.FormatInt(in.Offset, 10) + ":" + in.BoundaryHash
	accounting, _ := json.Marshal(in.Accounting)
	rewrite, _ := json.Marshal(in.Rewrite)
	_, err := s.writer().ExecContext(ctx, `INSERT INTO file_cursors(
		path,codex_home,size,modified_nanos,offset,session_id,forked_from_id,replay_offset,model,turn_id,project_path,
		source,agent_type,segment,prefix_hash,last_event_id,cumulative_json,accounting_json,inherited_baseline,rewrite_json,
		boundary_hash,service_tier,context_turn,settings_model) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET codex_home=excluded.codex_home,size=excluded.size,
		modified_nanos=excluded.modified_nanos,offset=excluded.offset,session_id=excluded.session_id,
		forked_from_id=excluded.forked_from_id,replay_offset=excluded.replay_offset,
		model=excluded.model,turn_id=excluded.turn_id,project_path=excluded.project_path,
		source=excluded.source,agent_type=excluded.agent_type,segment=excluded.segment,
		prefix_hash=excluded.prefix_hash,
		last_event_id=excluded.last_event_id,
		cumulative_json=excluded.cumulative_json,accounting_json=excluded.accounting_json,
		inherited_baseline=excluded.inherited_baseline,rewrite_json=excluded.rewrite_json,
		boundary_hash=excluded.boundary_hash,service_tier=excluded.service_tier,
		context_turn=excluded.context_turn,settings_model=excluded.settings_model`,
		in.Path, in.CodexHome, in.Size, in.ModifiedNanos, in.Offset, in.SessionID,
		in.ForkedFromID, in.ReplayOffset,
		in.Model, in.TurnID, in.ProjectPath, in.Source, defaultAgent(in.AgentType),
		in.Segment, in.PrefixHash, in.LastEventID, usageJSON(in.Cumulative), string(accounting), boolInt(in.InheritedBaseline), string(rewrite),
		anchor, in.ServiceTier, in.ContextTurn, in.SettingsModel)
	return err
}

// MoveCursor addresses a rollout's cursor, per-file markers and the events
// read from it by the path the file moved to. What kept the old path from being
// read is no longer a problem.
func (s *Store) MoveCursor(ctx context.Context, from, to string) error {
	if _, err := s.writer().ExecContext(ctx, `UPDATE file_cursors SET path=? WHERE path=?`, to, from); err != nil {
		return err
	}
	if _, err := s.writer().ExecContext(ctx, `UPDATE usage_events SET origin_path=? WHERE origin_path=?`, to, from); err != nil {
		return err
	}
	if _, err := s.writer().ExecContext(ctx, `UPDATE sessions SET rollout_path=? WHERE rollout_path=?`, to, from); err != nil {
		return err
	}
	for _, backfill := range backfills {
		if _, err := s.writer().ExecContext(ctx, `UPDATE OR REPLACE `+backfill.table+` SET path=? WHERE path=?`, to, from); err != nil {
			return err
		}
	}
	return s.ClearResolvedFileWarnings(ctx, from)
}

// CursorPathsEndingWith lists the paths of cursors whose path ends with
// suffix, compared without ASCII case. Callers check the exact file name.
func (s *Store) CursorPathsEndingWith(ctx context.Context, suffix string) ([]string, error) {
	return sqlitedb.Column[string](ctx, s.writer(), `SELECT path FROM file_cursors WHERE path LIKE ? ESCAPE '~' ORDER BY offset DESC, path`, "%"+likeEscaper.Replace(suffix))
}

// SessionFileCursor is how far one file of a session has been read.
type SessionFileCursor struct {
	Path      string
	CodexHome string
	Offset    int64
	// ReplayOffset is where a fork's own records begin; what is before was
	// never counted.
	ReplayOffset int64
	Size         int64
	PrefixHash   string
}

// SessionFileCursors lists the files already read for a session.
func (s *Store) SessionFileCursors(ctx context.Context, sessionID string) ([]SessionFileCursor, error) {
	return sqlitedb.Collect(ctx, s.reader(), func(rows *sql.Rows, c *SessionFileCursor) error {
		return rows.Scan(&c.Path, &c.CodexHome, &c.Offset, &c.ReplayOffset, &c.Size, &c.PrefixHash)
	}, `SELECT path,codex_home,offset,replay_offset,size,prefix_hash FROM file_cursors WHERE session_id=? AND offset>0 ORDER BY path`, sessionID)
}

func (s *Store) GetSessionProgress(ctx context.Context, sessionID string) (model.TokenUsage, int64, bool, error) {
	if sessionID == "" {
		return model.TokenUsage{}, 0, false, nil
	}
	var raw string
	var segment int64
	found, err := sqlitedb.Row(ctx, s.writer(), []any{&raw, &segment}, `SELECT cumulative_json,segment
		FROM session_cursors WHERE session_id=?`, sessionID)
	if err != nil || !found {
		return model.TokenUsage{}, 0, false, err
	}
	var usage model.TokenUsage
	if err := json.Unmarshal([]byte(raw), &usage); err != nil {
		return model.TokenUsage{}, 0, false, err
	}
	return usage, segment, true, nil
}

func (s *Store) PutSessionProgress(ctx context.Context, sessionID string, segment int64, usage model.TokenUsage, accounting ...AccountingState) error {
	if sessionID == "" || usage.IsZero() {
		return nil
	}
	_, err := s.writer().ExecContext(ctx, `INSERT INTO session_cursors(
		session_id,segment,cumulative_json,updated_at) VALUES(?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET segment=excluded.segment,
		cumulative_json=excluded.cumulative_json,updated_at=excluded.updated_at`,
		sessionID, segment, usageJSON(usage), time.Now().Unix())
	if err != nil {
		return err
	}
	if len(accounting) > 0 {
		data, _ := json.Marshal(accounting[0])
		_, err = s.writer().ExecContext(ctx, `UPDATE session_cursors SET accounting_json=? WHERE session_id=?`, string(data), sessionID)
	}
	return err
}

func (s *Store) SessionAccounting(ctx context.Context, sessionID string) (AccountingState, error) {
	var raw string
	found, err := sqlitedb.Row(ctx, s.reader(), []any{&raw}, `SELECT accounting_json FROM session_cursors WHERE session_id=?`, sessionID)
	if err != nil || !found {
		return AccountingState{}, err
	}
	var state AccountingState
	err = json.Unmarshal([]byte(raw), &state)
	return state, err
}
