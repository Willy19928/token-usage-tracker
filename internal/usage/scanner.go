package usage

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// Scanner counts the usage that Codex's rollouts report into the ledger.
type Scanner struct {
	Store *store.Store
	Now   func() time.Time
	mu    sync.Mutex
	busy  atomic.Bool
	// pointsUnreadable are the sessions with a read file found nowhere.
	pointsUnreadable map[string]bool
	// historyOpen are the files whose history can only be settled once another
	// one of their session, given here, is found again.
	historyOpen map[string]string
	// repeats is what this scan found the sessions' files to repeat.
	repeats map[string]*sessionRepeats
	// refused are the files that need a rebuild, as they were when read.
	refused map[string]fileVersion
	// pending are the files that did not show yet where their own records
	// begin, as they were when read.
	pending map[string]fileVersion
}

type ScanResult struct {
	Homes          int      `json:"homes"`
	Files          int64    `json:"files"`
	Records        int64    `json:"records"`
	EventsInserted int64    `json:"events_inserted"`
	Corrections    int64    `json:"classification_corrections"`
	Duplicates     int64    `json:"duplicates"`
	Warnings       int64    `json:"warnings"`
	StateDatabases []string `json:"state_databases,omitempty"`
	ElapsedMillis  int64    `json:"elapsed_ms"`
}

func (r *ScanResult) add(file fileScanResult) {
	r.Records += file.Records
	r.EventsInserted += file.EventsInserted
	r.Corrections += file.Corrections
	r.Duplicates += file.Duplicates
	r.Warnings += file.Warnings
}

func (s *Scanner) Busy() bool { return s.busy.Load() }

// Scan reads what was added to the rollouts of the homes, or with rebuild all
// of them again. A file that cannot be counted is left as it is and noted; the
// scan returns the first such error, one that asks for a rebuild before others.
func (s *Scanner) Scan(ctx context.Context, homes []string, rebuild bool) (ScanResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.busy.Store(true)
	defer s.busy.Store(false)
	started := time.Now()
	if s.Store == nil {
		return ScanResult{}, errors.New("scanner store is nil")
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	if rebuild {
		if err := s.Store.ResetHistorical(ctx); err != nil {
			return ScanResult{}, err
		}
		// Everything is read again from the start.
		s.pointsUnreadable, s.historyOpen, s.refused, s.pending = nil, nil, nil, nil
	}
	s.repeats = map[string]*sessionRepeats{}
	defer func() { s.repeats = nil }()
	pass := scanPass{Scanner: s, result: ScanResult{Homes: len(homes)}, homeOf: map[string]string{}, waiting: map[string]bool{}}
	var err error
	for _, home := range homes {
		if err = pass.scanHome(ctx, home); err != nil {
			break
		}
	}
	if err == nil {
		err = pass.scanPutOff(ctx)
	}
	for _, home := range pass.read {
		s.scanDiagnosticModes(ctx, home)
	}
	if err == nil {
		err = pass.failed
	}
	pass.result.ElapsedMillis = time.Since(started).Milliseconds()
	return pass.result, err
}

// scanPass is one scan over the homes.
type scanPass struct {
	*Scanner
	result ScanResult
	homeOf map[string]string // the home each session was first seen in
	failed error             // the first file that could not be counted
	read   []string          // the homes read so far
	// putOff are the files to read after others, in any home, and waiting the
	// sessions they are of.
	putOff  []putOffRollout
	waiting map[string]bool
}

type putOffRollout struct {
	foundRollout
	putOffError
}

func (p *scanPass) warn(ctx context.Context, kind, path, detail string) {
	p.result.Warnings++
	_ = p.Store.AddWarning(ctx, kind, path, detail)
}

func (p *scanPass) scanHome(ctx context.Context, named string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := canonicalPath(named)
	if err != nil {
		p.warn(ctx, "home_path", named, err.Error())
		return nil
	}
	discovery := DiscoverHome(ctx, path)
	if discovery.StateDB != "" {
		p.result.StateDatabases = append(p.result.StateDatabases, discovery.StateDB)
	}
	if discovery.Warning != "" {
		p.result.Warnings++
	}
	sessions, err := p.saveSessions(ctx, path, discovery.Sessions)
	if err != nil {
		return err
	}
	home := scannedHome{path, rolloutsByName(discovery.Paths)}
	var files int64
	for _, rollout := range discovery.Paths {
		if !strings.EqualFold(filepath.Ext(rollout), ".jsonl") {
			continue
		}
		info, err := StatRollout(rollout)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			p.warn(ctx, "rollout_stat", rollout, err.Error())
		}
		if err != nil || info.IsDir() {
			continue
		}
		files++
		if err := p.scanRollout(ctx, foundRollout{home, rollout, sessions[fspath.Key(rollout)]}, true); err != nil {
			return err
		}
	}
	p.result.Files += files
	if err := p.Store.UpdateScanState(ctx, path, discovery.StateDB, files, discovery.WarningKind, discovery.Warning); err != nil {
		return err
	}
	p.read = append(p.read, path)
	return nil
}

// scanRollout reads a rollout, or with putsOff leaves one for later that is to be
// read after another. Only an end of ctx is an error.
func (p *scanPass) scanRollout(ctx context.Context, rollout foundRollout, putsOff bool) error {
	var waiting map[string]bool
	if putsOff {
		waiting = p.waiting
	}
	result, err := p.scanFile(ctx, rollout, putsOff, waiting)
	p.result.add(result)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var later *putOffError
	if errors.As(err, &later) {
		p.putOff = append(p.putOff, putOffRollout{rollout, *later})
		p.waiting[later.session] = true
	} else if err != nil {
		p.fail(ctx, rollout.path, err)
	}
	return nil
}

// scanPutOff reads the files put off, each after those of the session it goes on
// from and after the ones of its own that were written before it.
func (p *scanPass) scanPutOff(ctx context.Context) error {
	slices.SortStableFunc(p.putOff, func(a, b putOffRollout) int {
		return cmp.Compare(rolloutName(a.path), rolloutName(b.path))
	})
	left := map[string]int{} // the files left of a session
	for _, rollout := range p.putOff {
		left[rollout.session]++
	}
	for len(p.putOff) > 0 {
		passed := map[string]bool{}
		next := slices.IndexFunc(p.putOff, func(rollout putOffRollout) bool {
			ready := !passed[rollout.session] && (rollout.after == rollout.session || left[rollout.after] == 0)
			passed[rollout.session] = true
			return ready
		})
		// Those that go on from each other are read as they come.
		next = max(next, 0)
		rollout := p.putOff[next]
		p.putOff = slices.Delete(p.putOff, next, next+1)
		left[rollout.session]--
		if err := p.scanRollout(ctx, rollout.foundRollout, false); err != nil {
			return err
		}
	}
	return nil
}

// saveSessions keeps what a home's state database tells of its sessions, and
// returns it by rollout. What a session's own rollout told of its source,
// project, model and agent outranks that.
func (p *scanPass) saveSessions(ctx context.Context, home string, sessions []model.SessionInfo) (map[string]model.SessionInfo, error) {
	byRollout := make(map[string]model.SessionInfo, len(sessions))
	told, err := p.Store.SettleSessionOrigins(ctx)
	if err != nil {
		return nil, err
	}
	for _, session := range sessions {
		if own, ok := told[session.SessionID]; ok {
			session.Source = firstNonEmpty(own.Source, session.Source)
			session.ProjectPath = firstNonEmpty(own.ProjectPath, session.ProjectPath)
			session.Model = firstNonEmpty(own.Model, session.Model)
			session.AgentType = firstNonEmpty(own.AgentType, session.AgentType)
		}
		if other, seen := p.homeOf[session.SessionID]; seen && !fspath.Same(other, home) {
			p.warn(ctx, sharedHistory, session.SessionID, sharedHistoryDetail(other, home))
		} else if session.SessionID != "" {
			p.homeOf[session.SessionID] = home
		}
		if session.RolloutPath != "" {
			if path, err := canonicalPath(session.RolloutPath); err == nil {
				session.RolloutPath = path
				byRollout[fspath.Key(path)] = session
			}
		}
		if err := p.Store.UpsertSession(ctx, session); err != nil {
			return nil, err
		}
	}
	return byRollout, nil
}

// fail notes a file that could not be counted. It rolled back alone; the files
// after it are still counted.
func (p *scanPass) fail(ctx context.Context, path string, err error) {
	if errors.Is(err, fs.ErrNotExist) && rolloutGone(path) {
		// Codex moved it meanwhile; the next scan reads it where it went.
		return
	}
	if changed, ok := isRebuildRequired(err); ok {
		p.warn(ctx, changed.Kind, changed.Path, changed.Error())
		if _, asked := isRebuildRequired(p.failed); !asked {
			p.failed = err
		}
		return
	}
	p.warn(ctx, "rollout_scan", path, err.Error())
	if p.failed == nil {
		p.failed = err
	}
}
