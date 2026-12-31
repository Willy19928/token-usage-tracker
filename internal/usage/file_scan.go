package usage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

type fileScanResult struct {
	Records        int64
	EventsInserted int64
	Corrections    int64
	Duplicates     int64
	Warnings       int64
}

func (r *fileScanResult) add(o fileScanResult) {
	r.Records += o.Records
	r.EventsInserted += o.EventsInserted
	r.Corrections += o.Corrections
	r.Duplicates += o.Duplicates
	r.Warnings += o.Warnings
}

// fileScan reads what was added to one rollout, within one transaction.
type fileScan struct {
	store *store.Store
	now   func() time.Time
	home  scannedHome
	path  string
	info  fs.FileInfo
	// meta is what the home's state database tells of the file's session.
	meta   model.SessionInfo
	cursor store.FileCursor
	result fileScanResult

	// exists is set when the file was read before, and unread when nothing of
	// it was: such a cursor has not yet settled whether its file is a fork.
	// Older versions saved it as a non-fork before the owner's session_meta
	// was complete, so the file is inspected again like a new one.
	exists, unread bool
	// refused is set when the file, as it is now, was found not to hold what
	// was counted of it.
	refused bool
	// pending is set while the file, as it is now, does not show where its own
	// records begin.
	pending   bool
	inspected *rolloutInspection
	// putsOff is set when the file is put off if it needs other files read
	// before, and waiting are the sessions with a file put off.
	putsOff bool
	waiting map[string]bool
	// recount asks for the file's conversation to be counted again, and
	// recounting is set while it is. forks are those to be counted again too.
	recount, recounting bool
	forks               []string
	// had is what the ledger had of the conversation before it is counted
	// again, and earliest when the first of the events added now was.
	had      map[string]int64
	earliest time.Time
	// keeps is set when what was counted stays although the file's rules or
	// the file itself changed since.
	keeps    bool
	placed   bool // whether it was checked that no later file was read
	order    rolloutOrder
	reported model.TokenUsage // the counter the file reported last

	turnBaselines    map[string]bool     // turns whose recorded usage the cursor is past
	began            map[string]int64    // the starts told by the turns read now
	pointsReady      map[string]bool     // sessions whose earlier points are recorded
	pointsUnreadable map[string][]string // sessions with read files found nowhere in this process, and where those were
	lastPlan         store.TurnPlan      // the turn plan recorded last, to skip repeats
	lastTurnMode     turnTier            // the turn and tier recorded last, to skip repeats
}

type turnTier struct{ turn, tier string }

// scannedHome is a Codex home with its rollouts by file name.
type scannedHome struct {
	path     string
	rollouts map[string][]string
}

// foundRollout is a rollout to read, with what its home's state database tells of
// its session.
type foundRollout struct {
	home scannedHome
	path string
	meta model.SessionInfo
}

// putOffError is a file of session that is to be read once those of the session
// it goes on from are, which can be its own.
type putOffError struct{ session, after string }

func (e *putOffError) Error() string {
	return fmt.Sprintf("session %s is read after %s", e.session, e.after)
}

func (p *scanPass) newFileScan(rollout foundRollout) *fileScan {
	return &fileScan{now: p.Now, home: rollout.home, path: rollout.path, meta: rollout.meta, order: p.order, turnBaselines: map[string]bool{},
		began: map[string]int64{}, pointsReady: map[string]bool{}, pointsUnreadable: map[string][]string{}}
}

// scanFile reads what was added to a rollout. With putsOff it can return a
// putOffError instead, for one that goes on from another file or belongs to a
// session with a file put off.
func (p *scanPass) scanFile(ctx context.Context, rollout foundRollout, putsOff bool) error {
	path := rollout.path
	f := p.newFileScan(rollout)
	if putsOff {
		f.putsOff, f.waiting = true, p.waiting
	}
	maps.Copy(f.pointsUnreadable, p.pointsUnreadable)
	key := fspath.Key(path)
	err := p.Store.Ingest(ctx, func(tx *store.Store) (err error) {
		f.store = tx
		if f.info, err = StatRollout(path); err != nil {
			return err
		}
		f.refused, f.pending = p.refused[key] == versionOf(f.info), p.pending[key] == versionOf(f.info)
		if err := f.scan(ctx); err != nil || f.result.Records == 0 || f.cursor.SessionID == "" {
			return err
		}
		return f.askForks(ctx, f.cursor.SessionID, map[string]bool{})
	})
	_, asked := isRebuildRequired(err)
	note(&p.refused, key, f.info, asked)
	note(&p.Scanner.pending, key, f.info, err == nil && f.pending)
	if err != nil {
		return err
	}
	// Kept only once the transaction that looked for the files commits.
	p.pointsUnreadable = f.pointsUnreadable
	if session := f.cursor.SessionID; session != "" {
		p.recounts[session] = p.recounts[session] || f.recount
	}
	p.askedFor(f.forks)
	p.results[key] = f.result
	return nil
}

// fileVersion tells one state of a file from the next.
type fileVersion struct{ size, modified int64 }

// note keeps a file as it is now in files when that holds of it, and drops it
// otherwise.
func note(files *map[string]fileVersion, key string, info fs.FileInfo, holds bool) {
	if !holds {
		delete(*files, key)
		return
	}
	if *files == nil {
		*files = map[string]fileVersion{}
	}
	(*files)[key] = versionOf(info)
}

func versionOf(info fs.FileInfo) fileVersion {
	return fileVersion{info.Size(), info.ModTime().UnixNano()}
}

func (f *fileScan) scan(ctx context.Context) (err error) {
	if f.cursor, f.exists, err = f.store.GetCursor(ctx, f.path); err != nil {
		return err
	}
	if !f.exists {
		if err := f.adoptMovedCursor(ctx); err != nil {
			return err
		}
	}
	f.unread = f.exists && f.cursor.Offset == 0 && f.cursor.ReplayOffset == 0
	opens := !f.exists || f.unread
	if opens && f.pending {
		return nil
	}
	if f.exists {
		done := false
		// Nothing was counted of an unread file that a change could belie.
		if !f.unread {
			if done, err = f.checkRead(ctx); err != nil {
				return err
			}
		}
		if err := f.backfill(ctx); err != nil || done {
			return err
		}
	}
	if opens {
		if f.pending, err = f.open(ctx); err != nil || f.pending {
			return err
		}
	}
	if f.exists {
		if _, err := f.backfillModes(ctx); err != nil {
			return err
		}
	}
	if err := f.waits(); err != nil {
		return err
	}
	if opens {
		if err := f.checkPlace(ctx, time.Time{}); err != nil {
			return err
		}
	}
	if !f.cursor.InheritedBaseline {
		f.reported = f.cursor.Cumulative
	}
	if err := f.inheritSessionProgress(ctx); err != nil {
		return err
	}
	if f.cursor.Offset, err = f.readRecords(ctx, f.cursor.Offset, -1); err != nil {
		return err
	}
	if err := f.saveCursor(ctx); err != nil {
		return err
	}
	if opens {
		if err := f.store.MarkBackfilled(ctx, f.path, store.BackfillModes); err != nil {
			return err
		}
	}
	if f.recount {
		if err := f.store.UnmarkBackfilled(ctx, f.path, store.BackfillHistories); err != nil {
			return err
		}
	}
	if f.cursor.SessionID == "" {
		return nil
	}
	session := f.meta
	session.SessionID = f.cursor.SessionID
	session.RolloutPath = f.path
	session.CodexHome = f.home.path
	session.ProjectPath = firstNonEmpty(f.cursor.ProjectPath, f.meta.ProjectPath)
	session.Model = firstNonEmpty(f.cursor.Model, f.meta.Model)
	session.Source = firstNonEmpty(f.cursor.Source, f.meta.Source)
	session.AgentType = firstNonEmpty(f.cursor.AgentType, f.meta.AgentType, "main")
	return f.store.UpsertSession(ctx, session)
}

// waits puts the file off when another one of its session is.
func (f *fileScan) waits() error {
	if f.waiting[f.cursor.SessionID] {
		return &putOffError{f.cursor.SessionID, f.cursor.SessionID}
	}
	return nil
}

// inspect tells how the rollout opens.
func (f *fileScan) inspect(ctx context.Context) (*rolloutInspection, error) {
	if f.inspected == nil {
		inspected, err := inspectRollout(ctx, f.path)
		if err != nil {
			return nil, err
		}
		f.inspected = inspected
	}
	return f.inspected, nil
}

// open sets the cursor of a file nothing was read of to where its own records
// begin. It reports pending while the file does not show that yet.
func (f *fileScan) open(ctx context.Context) (pending bool, err error) {
	in, own, err := f.ownStart(ctx)
	if err != nil {
		return false, err
	}
	if !f.exists {
		if in.HeaderPending {
			// Save nothing: the file is new again on the next scan.
			return true, nil
		}
		f.cursor = store.FileCursor{
			Path:        f.path,
			SessionID:   f.meta.SessionID,
			Model:       f.meta.Model,
			ProjectPath: f.meta.ProjectPath,
			Source:      firstNonEmpty(f.meta.Source, f.meta.ThreadSource),
			AgentType:   f.meta.AgentType,
		}
	}
	// A file read from the start records its turn plans as it goes, and its
	// owner's metadata, read below for a fork, from its first line.
	if err := f.store.MarkBackfilled(ctx, f.path, store.BackfillPlans, store.BackfillRelationships, store.BackfillProviders, store.BackfillHistories); err != nil {
		return false, err
	}
	cursor := &f.cursor
	if in.OwnerID != "" {
		source := rawText(in.Owner.Source)
		cursor.SessionID = in.OwnerID
		cursor.ForkedFromID = in.ForkedFromID
		cursor.ProjectPath = firstNonEmpty(in.Owner.Cwd, cursor.ProjectPath)
		cursor.Source = firstNonEmpty(in.Owner.Originator, source, in.Owner.ThreadSource, cursor.Source)
		cursor.AgentType = model.ClassifyAgent(cursor.Source, source, in.Owner.ThreadSource)
	}
	switch {
	case in.ReplayOffset > 0:
		cursor.Offset = in.ReplayOffset
		cursor.ReplayOffset = in.persistedReplayOffset()
		cursor.Cumulative, cursor.Rewrite.MetaAt = own.Cumulative, own.Rewrite.MetaAt
		cursor.Rewrite.Opens = &store.CounterOpening{}
		// Its first request can still be one copied from its parent.
		cursor.InheritedBaseline = in.Implicit
		cursor.ServiceTier, cursor.SettingsModel = own.ServiceTier, own.SettingsModel
		// Reading starts past the fork's own session_meta, which alone
		// names the session's fork origin and model provider.
		return false, f.recordOwner(ctx, in.Owner)
	case in.ForkedFromID != "" || in.HeaderPending:
		// A fork is written in stages. Do not expose its copied parent
		// prefix as child usage while the parent boundary, or the first
		// line that says whether it is a fork, is incomplete.
		return true, f.saveCursor(ctx)
	}
	return false, nil
}

// saveCursor keeps how far the file was read, and with it what tells the file
// as it is now. A file read rightly has nothing to warn of any more.
func (f *fileScan) saveCursor(ctx context.Context) error {
	f.cursor.Path, f.cursor.CodexHome = f.path, f.home.path
	f.cursor.Size, f.cursor.ModifiedNanos = f.info.Size(), f.info.ModTime().UnixNano()
	if err := f.anchor(); err != nil {
		return err
	}
	if err := f.store.PutCursor(ctx, f.cursor); err != nil {
		return err
	}
	return f.store.ClearResolvedFileWarnings(ctx, f.path)
}

// readRecords counts the records between two offsets of the file, or up to its
// end when to is negative, and returns the offset up to which lines are
// complete. A later append makes a partial last line whole; it is read then.
func (f *fileScan) readRecords(ctx context.Context, from, to int64) (int64, error) {
	records, err := OpenRecords(ctx, f.path, from, to)
	if err != nil {
		return from, err
	}
	defer records.Close()
	for records.Next() {
		if records.TooLarge {
			if err := f.warn(ctx, "record_too_large",
				"相關 JSONL 記錄超過 %d 位元組，已跳過且未載入完整內容（offset=%d）", maxRelevantRecord, records.Start); err != nil {
				return from, err
			}
			continue
		}
		before := f.cursor
		if err := f.processRecord(ctx, records.Line, records.Start); err != nil {
			if !isRecordError(err) {
				return from, err
			}
			delete(f.turnBaselines, f.cursor.TurnID)
			f.cursor = before
			if err := f.warn(ctx, "jsonl_record", "offset=%d: %v", records.Start, err); err != nil {
				return from, err
			}
		}
	}
	f.result.Records += records.lines
	return records.Offset, records.Err
}

// warn notes a problem with the file and counts it.
func (f *fileScan) warn(ctx context.Context, kind, format string, args ...any) error {
	f.result.Warnings++
	return f.store.AddWarning(ctx, kind, f.path, fmt.Sprintf(format, args...))
}

// recordOwner records the session that owns a file from its session_meta:
// the session, its spawn parent or fork origin, and its model provider.
func (f *fileScan) recordOwner(ctx context.Context, payload sessionMetaPayload) error {
	cursor, meta := &f.cursor, f.meta
	if existing, err := f.store.Session(ctx, cursor.SessionID); err == nil &&
		existing.CodexHome != "" && !fspath.Same(existing.CodexHome, f.home.path) {
		if err := f.store.AddWarning(ctx, sharedHistory, cursor.SessionID, sharedHistoryDetail(existing.CodexHome, f.home.path)); err != nil {
			return err
		}
		f.result.Warnings++
	}
	if err := f.store.UpsertSession(ctx, model.SessionInfo{
		ParentSessionID: model.SpawnParent(payload.Source), ForkedFromID: payload.ForkedFromID,
		SessionID:     cursor.SessionID,
		RolloutPath:   f.path,
		CodexHome:     f.home.path,
		Title:         meta.Title,
		ProjectPath:   cursor.ProjectPath,
		Model:         firstNonEmpty(cursor.Model, meta.Model),
		Source:        cursor.Source,
		ThreadSource:  firstNonEmpty(payload.ThreadSource, meta.ThreadSource),
		AgentType:     cursor.AgentType,
		CLIValue:      firstNonEmpty(payload.CLIValue, meta.CLIValue),
		TokensUsed:    meta.TokensUsed,
		CreatedAt:     meta.CreatedAt,
		UpdatedAt:     meta.UpdatedAt,
		Archived:      meta.Archived,
		ArchivedKnown: meta.ArchivedKnown,
	}); err != nil {
		return err
	}
	return f.store.PutModelProvider(ctx, cursor.SessionID, payload.ModelProvider)
}

const sharedHistory = "shared_codex_home_history"

func sharedHistoryDetail(one, other string) string {
	return fmt.Sprintf("同一 session 同時出現在 %s 和 %s；安裝前歷史無法可靠按電腦拆分，已按 session 去重", one, other)
}

// RebuildRequiredError means continuing safely requires deleting and deriving
// the historical ledger again. Detection itself never performs that deletion.
type RebuildRequiredError struct {
	Kind   string
	Path   string
	Detail string
}

func (e *RebuildRequiredError) Error() string {
	return e.Detail + "；現有統計已保留，需要使用者確認後才能重建"
}

func isRebuildRequired(err error) (*RebuildRequiredError, bool) {
	var required *RebuildRequiredError
	found := errors.As(err, &required)
	return required, found
}
