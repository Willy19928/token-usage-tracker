package store

import (
	"cmp"
	"context"
	"database/sql"
	"strings"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/sqlitedb"
)

// UpsertSession records what is known of a session. What it leaves empty
// stays as recorded.
func (s *Store) UpsertSession(ctx context.Context, in model.SessionInfo) error {
	if in.SessionID == "" {
		return nil
	}
	_, err := s.writer().ExecContext(ctx, `INSERT INTO sessions(
		session_id,rollout_path,codex_home,title,project_path,model,source,thread_source,
		agent_type,cli_version,tokens_used,created_at,updated_at,archived)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET
			rollout_path=CASE WHEN excluded.rollout_path<>'' THEN excluded.rollout_path ELSE sessions.rollout_path END,
			codex_home=CASE WHEN excluded.codex_home<>'' THEN excluded.codex_home ELSE sessions.codex_home END,
			title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE sessions.title END,
			project_path=CASE WHEN excluded.project_path<>'' THEN excluded.project_path ELSE sessions.project_path END,
			model=CASE WHEN excluded.model<>'' THEN excluded.model ELSE sessions.model END,
			source=CASE WHEN excluded.source<>'' THEN excluded.source ELSE sessions.source END,
			thread_source=CASE WHEN excluded.thread_source<>'' THEN excluded.thread_source ELSE sessions.thread_source END,
			agent_type=CASE WHEN excluded.agent_type<>'' THEN excluded.agent_type ELSE sessions.agent_type END,
			cli_version=CASE WHEN excluded.cli_version<>'' THEN excluded.cli_version ELSE sessions.cli_version END,
			tokens_used=CASE WHEN excluded.tokens_used>0 THEN excluded.tokens_used ELSE sessions.tokens_used END,
			created_at=CASE WHEN excluded.created_at>0 THEN excluded.created_at ELSE sessions.created_at END,
			updated_at=CASE WHEN excluded.updated_at>sessions.updated_at THEN excluded.updated_at ELSE sessions.updated_at END,
			archived=CASE WHEN ?15 THEN excluded.archived ELSE sessions.archived END
		WHERE (excluded.rollout_path<>'' AND excluded.rollout_path<>sessions.rollout_path)
			OR (excluded.codex_home<>'' AND excluded.codex_home<>sessions.codex_home)
			OR (excluded.title<>'' AND excluded.title<>sessions.title)
			OR (excluded.project_path<>'' AND excluded.project_path<>sessions.project_path)
			OR (excluded.model<>'' AND excluded.model<>sessions.model)
			OR (excluded.source<>'' AND excluded.source<>sessions.source)
			OR (excluded.thread_source<>'' AND excluded.thread_source<>sessions.thread_source)
			OR (excluded.agent_type<>'' AND excluded.agent_type<>sessions.agent_type)
			OR (excluded.cli_version<>'' AND excluded.cli_version<>sessions.cli_version)
			OR (excluded.tokens_used>0 AND excluded.tokens_used<>sessions.tokens_used)
			OR (excluded.created_at>0 AND excluded.created_at<>sessions.created_at)
			OR excluded.updated_at>sessions.updated_at
			OR (?15 AND excluded.archived<>sessions.archived)`,
		in.SessionID, in.RolloutPath, in.CodexHome, in.Title, fspath.Project(in.ProjectPath), in.Model,
		in.Source, in.ThreadSource, defaultAgent(in.AgentType), in.CLIValue, in.TokensUsed,
		sqlitedb.Seconds(in.CreatedAt), sqlitedb.Seconds(in.UpdatedAt), boolInt(in.Archived), boolInt(in.ArchivedKnown))
	if err != nil {
		return err
	}
	return s.PutRelationship(ctx, in.SessionID, in.ParentSessionID, in.ForkedFromID)
}

// SettleSessionOrigins gives every session what its rollouts tell of it, which
// earlier versions let Codex's state database replace, and returns that by
// session. Each part is told by the rollout written last that names it, one
// that nothing was counted of yet only where no other does.
func (s *Store) SettleSessionOrigins(ctx context.Context) (map[string]model.SessionInfo, error) {
	out := map[string]model.SessionInfo{}
	err := s.write(ctx, func(db sqlitedb.Querier) error {
		if err := sqlitedb.Each(ctx, db, func(rows *sql.Rows) error {
			var o model.SessionInfo
			if err := rows.Scan(&o.SessionID, &o.Source, &o.ProjectPath, &o.Model, &o.AgentType); err != nil {
				return err
			}
			told := out[o.SessionID]
			if told.Source != "" || o.Source == "" {
				// The agent is told from the source.
				o.Source, o.AgentType = told.Source, told.AgentType
			}
			o.ProjectPath = cmp.Or(told.ProjectPath, fspath.Project(o.ProjectPath))
			o.Model = cmp.Or(told.Model, o.Model)
			out[o.SessionID] = o
			return nil
		}, `SELECT session_id,source,project_path,model,agent_type FROM file_cursors WHERE session_id<>''
			ORDER BY offset>0 DESC,modified_nanos DESC,path DESC`); err != nil {
			return err
		}
		recorded, err := sqlitedb.Collect(ctx, db, func(rows *sql.Rows, o *model.SessionInfo) error {
			return rows.Scan(&o.SessionID, &o.Source, &o.ProjectPath, &o.Model, &o.AgentType)
		}, `SELECT session_id,source,project_path,model,agent_type FROM sessions`)
		if err != nil {
			return err
		}
		for _, was := range recorded {
			told := out[was.SessionID]
			settled := model.SessionInfo{SessionID: was.SessionID, Source: cmp.Or(told.Source, was.Source),
				ProjectPath: cmp.Or(told.ProjectPath, was.ProjectPath), Model: cmp.Or(told.Model, was.Model),
				AgentType: cmp.Or(told.AgentType, was.AgentType)}
			if settled == was {
				continue
			}
			if _, err := db.ExecContext(ctx, `UPDATE sessions SET source=?,project_path=?,model=?,agent_type=? WHERE session_id=?`,
				settled.Source, settled.ProjectPath, settled.Model, settled.AgentType, was.SessionID); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// Session returns a recorded session, sql.ErrNoRows when there is none.
func (s *Store) Session(ctx context.Context, id string) (model.SessionInfo, error) {
	var out model.SessionInfo
	err := s.writer().QueryRowContext(ctx, `SELECT session_id,rollout_path,codex_home,title,
		project_path,model,source,thread_source,agent_type,cli_version,tokens_used,
		created_at,updated_at,archived FROM sessions WHERE session_id=?`, id).Scan(
		&out.SessionID, &out.RolloutPath, &out.CodexHome, &out.Title, &out.ProjectPath,
		&out.Model, &out.Source, &out.ThreadSource, &out.AgentType, &out.CLIValue,
		&out.TokensUsed, sqlitedb.Unix(&out.CreatedAt), sqlitedb.Unix(&out.UpdatedAt), &out.Archived)
	return out, err
}

// PutRelationship records the sessions one was spawned by or forked from.
func (s *Store) PutRelationship(ctx context.Context, id, parent, fork string) error {
	if id == "" || (parent == "" && fork == "") {
		return nil
	}
	_, err := s.writer().ExecContext(ctx, `UPDATE sessions SET
		parent_session_id=CASE WHEN ?<>'' THEN ? ELSE parent_session_id END,
		forked_from_id=CASE WHEN ?<>'' THEN ? ELSE forked_from_id END
		WHERE session_id=? AND ((?<>'' AND parent_session_id<>?) OR (?<>'' AND forked_from_id<>?))`, parent, parent, fork, fork, id, parent, parent, fork, fork)
	return err
}

// ForkedFrom is the session one was forked from, "" when it was not.
func (s *Store) ForkedFrom(ctx context.Context, id string) (origin string, err error) {
	_, err = sqlitedb.Row(ctx, s.reader(), []any{&origin}, `SELECT forked_from_id FROM sessions WHERE session_id=?`, id)
	return origin, err
}

// Forks lists the sessions forked from one.
func (s *Store) Forks(ctx context.Context, id string) ([]string, error) {
	return sqlitedb.Column[string](ctx, s.reader(), `SELECT session_id FROM sessions WHERE forked_from_id=? ORDER BY session_id`, id)
}

// SessionRelationships returns the title and the lineage of every session.
func (s *Store) SessionRelationships(ctx context.Context) (map[string]model.SessionInfo, error) {
	out := map[string]model.SessionInfo{}
	err := sqlitedb.Each(ctx, s.reader(), func(rows *sql.Rows) error {
		var item model.SessionInfo
		err := rows.Scan(&item.SessionID, &item.Title, &item.ParentSessionID, &item.ForkedFromID)
		out[item.SessionID] = item
		return err
	}, `SELECT session_id,title,parent_session_id,forked_from_id FROM sessions`)
	return out, err
}

// PutModelProvider records the model provider a session's metadata names.
func (s *Store) PutModelProvider(ctx context.Context, id, provider string) error {
	provider = strings.TrimSpace(provider)
	if id == "" || provider == "" {
		return nil
	}
	_, err := s.writer().ExecContext(ctx, `UPDATE sessions SET model_provider=? WHERE session_id=? AND model_provider<>?`, provider, id, provider)
	return err
}
