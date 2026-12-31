package store

import (
	"context"

	"tokenusage/internal/sqlitedb"
)

// Backfill is something an upgrade reads again, once, from the part of every
// rollout an earlier version read. Its table holds the files it is done with.
type Backfill struct {
	table string
	// key and version are the setting that tells by which rules the files were
	// read; a new version reads them all again.
	key, version string
}

var (
	// BackfillRelationships records the parent and fork origin of a session.
	BackfillRelationships = Backfill{table: "relationship_backfills"}

	// BackfillProviders records the model provider of a session. Version 2: a
	// rebuild by earlier versions emptied the sessions but kept the marks of
	// files whose provider was read, and a fork's first read skipped its own
	// metadata, so forks rebuilt then lost their provider for good.
	BackfillProviders = Backfill{"provider_backfills", "provider_backfill_version", "2"}

	// BackfillPlans records the plan each turn's requests were served under.
	//   2: a subscription's review agent, whose rate limits name no plan beside
	//      the plan's windows, is no API request.
	//   3: a request record moves the file to its turn, and a token count with
	//      no usage names no plan.
	//   4: a turn's start moves the file to it too: a compaction's token count
	//      can follow before the turn's own context.
	//   5: a fork is read from its first turn on, and without the turns a
	//      rewrite adds.
	//   6: drops the plans a fork was given for its parent's turns.
	BackfillPlans = Backfill{"plan_backfills", "plan_backfill_version", "6"}

	// BackfillModes brings the service modes, turns, models and times of the
	// requests to the current rules, and the file's state at the offset.
	//   2: newer Codex writes the service tier only in thread settings.
	//   3: drops modes from token counts without usage, keeps the thread state,
	//      and removes another thread's counter copied into a thread's opening.
	//   4: keeps the mode of a turn that goes on from the session's earlier file,
	//      and the counter a thread opening on another's compacted context
	//      inherits, which versions before 1.1.19 marked as a rewrite.
	//   5: gives each request the tier in effect at its own record.
	//   6: the requests a turn made before a tier was applied within it have none.
	//   7: times that by the turn in a rollout Codex rewrote with one time on
	//      every record.
	//   8: covers the requests counted from the thread's counter, and follows a
	//      turn from its start.
	//   9: moves the requests a turn made before its turn_context to it and its
	//      model, times every rewritten rollout by its turns, and counts forks
	//      from their own first turn.
	//  10: ends a rewritten rollout's interrupted turns when they were, removes a
	//      snapshot a new turn repeated, and finds the first turn of a fork whose
	//      parent's turns do not tell their start.
	//  11: finds the requests counted from a file before it moved, those counted
	//      without a turn after a counter restarted, and a fork's first one when
	//      its token count leaves out categories.
	BackfillModes = Backfill{"mode_file_backfills", "mode_backfill_version", "11"}

	// BackfillHistories counts a conversation again whose files earlier versions
	// read in another order than they were written, or by other rules for what a
	// file repeats of the one it goes on from. Versions 1 to 3 corrected single
	// requests instead. A file whose conversation is yet to be counted again has
	// no mark, also when this version found that out (usage/recount.go).
	//   5: opens a file on another session's history whatever its own session
	//      counted, tells what a turn began with when its request records come
	//      first, and finds the forks that repeat a request in a later file.
	//   6: opens a fork that tells nothing of its parent's history on what that
	//      had counted when it was forked, finds a fork's start in a turn without
	//      one, and keeps what a fork used before a later Codex went on with it.
	BackfillHistories = Backfill{"history_backfills", "history_backfill_version", "6"}

	backfills = []Backfill{BackfillRelationships, BackfillProviders, BackfillPlans, BackfillModes, BackfillHistories}
)

// reset forgets which files were read when that was by other rules.
func (b Backfill) reset(ctx context.Context, db sqlitedb.Querier) error {
	saved, err := sqlitedb.Meta(ctx, db, b.key)
	if err != nil || saved == b.version {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM `+b.table); err != nil {
		return err
	}
	return sqlitedb.SetMeta(ctx, db, b.key, b.version)
}

// Backfilled reports whether a file is done with.
func (s *Store) Backfilled(ctx context.Context, b Backfill, path string) (bool, error) {
	return sqlitedb.Exists(ctx, s.reader(), `SELECT 1 FROM `+b.table+` WHERE path=?`, path)
}

// MarkBackfilled marks a file done with: read again, or read by the current
// rules from its start.
func (s *Store) MarkBackfilled(ctx context.Context, path string, done ...Backfill) error {
	for _, b := range done {
		if _, err := s.writer().ExecContext(ctx, `INSERT OR IGNORE INTO `+b.table+` VALUES(?)`, path); err != nil {
			return err
		}
	}
	return nil
}

// UnmarkBackfilled has a file read again.
func (s *Store) UnmarkBackfilled(ctx context.Context, path string, b Backfill) error {
	_, err := s.writer().ExecContext(ctx, `DELETE FROM `+b.table+` WHERE path=?`, path)
	return err
}
