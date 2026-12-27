package usage

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// Earlier versions counted again what a file that goes on from another one
// repeats of it, and version 1.3.1 took back too much of that.

// opening is the first token count of a file, with what comes before it.
type opening struct {
	meta sessionMetaPayload
	// start is where the records after the metadata begin, and end where those up
	// to the token count do.
	start, end  int64
	compacted   bool             // whether a compaction comes before it
	state       store.FileCursor // the file's turn and counter at it
	total, last model.TokenUsage // as it reports them
}

// readOpening reads the opening of one of the session's files, up to an offset.
// found is false when there is no token count, or the file is another session's.
func readOpening(ctx context.Context, path string, to int64, session string) (open opening, found bool, err error) {
	records, err := OpenRecords(ctx, path, 0, to)
	if err != nil {
		return open, false, err
	}
	defer records.Close()
	for records.Next() {
		env, ok := records.envelope()
		if !ok {
			continue
		}
		if env.Type == "session_meta" && open.start == 0 {
			if json.Unmarshal(env.Payload, &open.meta) != nil || open.meta.thread() != session {
				return open, false, nil
			}
			open.start = records.Offset
		}
		open.compacted = open.compacted || env.Type == "compacted"
		if info, counts := followInfo(&open.state, env, session); counts {
			open.total, open.last, open.end = info.Total.usage(), info.Last.usage(), records.Offset
			return open, open.start > 0, nil
		}
	}
	return open, false, records.Err
}

// followInfo follows a file's turn and counter through a record, and returns
// what it reports when it is a token count that counts.
func followInfo(state *store.FileCursor, env envelope, session string) (info tokenInfo, counts bool) {
	if !follow(state, env, session) {
		return info, false
	}
	var p eventPayload
	_ = json.Unmarshal(env.Payload, &p) // follow has read it
	info, _, _ = countedInfo(p.Info)
	return info, true
}

// backfillHistory brings what earlier versions counted of the opening of a file
// that goes on from another one to the current rules, and of the file it goes on
// from. It is not done while a file of the session is found nowhere.
func (f *fileScan) backfillHistory(ctx context.Context) (done bool, err error) {
	key := fspath.Key(f.path)
	if _, open := f.historyOpen[key]; open {
		return false, nil
	}
	// Events are found by the turns that backfillModes gives them.
	if fixed, err := f.store.Backfilled(ctx, store.BackfillModes, f.path); err != nil || !fixed {
		return false, err
	}
	meta, found, err := f.ownSessionMeta(ctx)
	if err != nil || !found {
		return false, err
	}
	files, err := f.store.SessionFileCursors(ctx, f.cursor.SessionID)
	if err != nil {
		return false, err
	}
	files = slices.DeleteFunc(files, func(file store.SessionFileCursor) bool { return fspath.Same(file.Path, f.path) })
	first := !slices.ContainsFunc(files, f.after)
	if !meta.historyElsewhere() && (meta.ForkedFromID != "" || !first || len(files) == 0) {
		return true, nil
	}
	open, found, err := readOpening(ctx, f.path, f.cursor.Offset, f.cursor.SessionID)
	if err != nil || !found {
		return err == nil, err
	}
	if meta.historyElsewhere() {
		done, err = f.takeBackHistory(ctx, open)
	} else {
		done, err = f.giveBackOpening(ctx, open, files)
	}
	if err == nil && !done {
		f.historyOpen[key] = f.cursor.SessionID
	}
	return done, err
}

// after reports whether this file is named after another one of its session.
func (f *fileScan) after(file store.SessionFileCursor) bool {
	return rolloutName(file.Path) < rolloutName(f.path)
}

// takeBackHistory leaves of the opening of a file that goes on from another one
// what is its own: the request, or nothing when that was counted before.
func (f *fileScan) takeBackHistory(ctx context.Context, open opening) (done bool, err error) {
	var own model.TokenUsage
	done = true
	if open.meta.ForkedFromID != "" {
		base, err := f.historyBefore(ctx, open.meta.ForkedFromID, open.total, open.last)
		if err != nil {
			return false, err
		}
		own = open.state.Cumulative.Sub(base)
	} else if base, request := requestOf(open.state.Cumulative, open.last); request {
		other, err := f.countedElsewhere(ctx, open)
		if err != nil {
			return false, err
		}
		if !other.counted {
			own, done = open.state.Cumulative.Sub(base), !other.missing
		}
		if done && !other.counted && other.repeated && !other.detailed {
			if counted, err := f.openingCounted(ctx, open); err != nil {
				return false, err
			} else if !counted {
				return true, f.countOpening(ctx, open)
			}
		}
	}
	events, err := f.eventsOf(ctx, open.state)
	if err != nil {
		return false, err
	}
	if mine := slices.IndexFunc(events, f.isOwn); mine >= 0 && (events[mine].is(open.state.Cumulative) || events[mine].is(open.last)) {
		return done, f.store.SetEventUsage(ctx, events[mine].id, own)
	}
	return done, nil
}

// giveBackOpening counts the whole opening of the session's first file again
// when version 1.3.1 took it for that of one that goes on from it, whose first
// token count is the same.
func (f *fileScan) giveBackOpening(ctx context.Context, open opening, files []store.SessionFileCursor) (done bool, err error) {
	if open.compacted {
		return true, nil // It can start from another thread's counter.
	}
	events, err := f.eventsOf(ctx, open.state)
	if err != nil {
		return false, err
	}
	mine := slices.IndexFunc(events, f.isOwn)
	if mine >= 0 {
		if cut := !open.last.IsZero() && !open.last.Equal(open.state.Cumulative) && events[mine].is(open.last); !cut {
			return true, nil
		}
	} else if counted, err := f.openingCounted(ctx, open); err != nil || counted {
		return err == nil, err
	}
	done = true
	for _, file := range files {
		next, found, err := readOpening(ctx, file.Path, file.Offset, f.cursor.SessionID)
		if missing, err := f.isMissing(err); err != nil {
			return false, err
		} else if missing {
			done = false
			continue
		}
		if !found || !next.meta.historyElsewhere() || next.meta.ForkedFromID != "" || !next.total.Equal(open.total) || !next.last.Equal(open.last) ||
			f.eventID(next.state) != f.eventID(open.state) {
			continue
		}
		if mine >= 0 {
			return true, f.store.SetEventUsage(ctx, events[mine].id, open.state.Cumulative)
		}
		return true, f.countOpening(ctx, open)
	}
	return done, nil
}

// countOpening counts a file's opening again, as if it was never read.
func (f *fileScan) countOpening(ctx context.Context, open opening) error {
	in, err := f.inspect(ctx)
	if err != nil {
		return err
	}
	if err := eachFilePoint(ctx, f.path, open.start, open.end, func(state, last model.TokenUsage) error {
		return f.store.ForgetSessionPoint(ctx, f.cursor.SessionID, state, last)
	}); err != nil {
		return err
	}
	return f.readAsFirst(ctx, in, open.start, open.end)
}

// elsewhere tells of a file's opening in the other files of its session.
type elsewhere struct {
	counted  bool // the request was counted from one of them
	repeated bool // an earlier one has it, as another event
	detailed bool // one has it in a turn whose usage its request records tell
	missing  bool // one is found nowhere
}

func (f *fileScan) countedElsewhere(ctx context.Context, open opening) (other elsewhere, err error) {
	if other.counted, err = f.store.EventExists(ctx, f.branchID(open)); err != nil || other.counted {
		return other, err
	}
	session := f.cursor.SessionID
	repeats, err := f.repeatsOf(ctx, open)
	if err != nil {
		return other, err
	}
	other.missing = repeats.missing
	for _, there := range repeats.of[open.request()] {
		if fspath.Same(there.file.Path, f.path) {
			continue
		}
		other.repeated = other.repeated || f.after(there.file) && f.eventID(there.state) != f.eventID(open.state)
		events, err := f.eventsOf(ctx, there.state)
		if err != nil {
			return other, err
		}
		if other.counted = slices.ContainsFunc(events, func(event countedEvent) bool { return !f.isOwn(event) }); other.counted {
			break
		}
		turn := there.state.TurnID
		if turn == open.state.TurnID {
			continue
		}
		if other.counted, err = f.store.ResponseUsageKnown(ctx, session, turn, open.last); err != nil || other.counted {
			return other, err
		}
		detailed, err := f.store.ResponseTurn(ctx, session, turn)
		if err != nil {
			return other, err
		}
		other.detailed = other.detailed || detailed
	}
	return other, nil
}

// request is what a token count reports. Files of a session that report the same
// tell of the same request.
type request struct{ total, last model.TokenUsage }

func (o opening) request() request { return request{o.total, o.last} }

// sessionRepeats is where the files of a session report what those of them that
// go on from another one open with. One scan reads them once for all of those.
type sessionRepeats struct {
	of      map[request][]repeat
	missing bool // whether one of the files is found nowhere
}

type repeat struct {
	file  store.SessionFileCursor
	state store.FileCursor // the turn and counter there
}

func (f *fileScan) repeatsOf(ctx context.Context, open opening) (*sessionRepeats, error) {
	session := f.cursor.SessionID
	if known, ok := f.repeats[session]; ok {
		if _, ok := known.of[open.request()]; ok {
			return known, nil
		}
	}
	files, err := f.store.SessionFileCursors(ctx, session)
	if err != nil {
		return nil, err
	}
	found := &sessionRepeats{of: map[request][]repeat{open.request(): nil}}
	for _, file := range files {
		next, opens, err := readOpening(ctx, file.Path, file.Offset, session)
		if missing, err := f.isMissing(err); err != nil {
			return nil, err
		} else if missing {
			found.missing = true
		} else if opens && next.meta.historyElsewhere() && next.meta.ForkedFromID == "" {
			found.of[next.request()] = nil
		}
	}
	for _, file := range files {
		if _, err := f.isMissing(found.read(ctx, file, session)); err != nil {
			return nil, err
		}
	}
	f.repeats[session] = found
	return found, nil
}

func (r *sessionRepeats) read(ctx context.Context, file store.SessionFileCursor, session string) error {
	records, err := OpenRecords(ctx, file.Path, max(file.ReplayOffset, 0), file.Offset)
	if err != nil {
		return err
	}
	defer records.Close()
	var state store.FileCursor
	for records.Next() {
		env, ok := records.envelope()
		if !ok {
			continue
		}
		if info, counts := followInfo(&state, env, session); counts {
			key := request{info.Total.usage(), info.Last.usage()}
			if there, wanted := r.of[key]; wanted {
				r.of[key] = append(there, repeat{file, state})
			}
		}
	}
	return records.Err
}

// isMissing reports whether err says that a file is not where it was read. In
// the first round of a scan this one is put off then: the file can be found
// where it moved to by the end of it.
func (f *fileScan) isMissing(err error) (bool, error) {
	if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if f.putsOff {
		return false, &putOffError{f.cursor.SessionID, f.cursor.SessionID}
	}
	return true, nil
}

// countedEvent is an event a token count was booked as, and where from.
type countedEvent struct {
	id, path string
	usage    model.TokenUsage
}

// is reports whether the event holds exactly usage.
func (e countedEvent) is(usage model.TokenUsage) bool { return e.usage.Equal(usage.Compatible()) }

// isOwn reports whether an event was counted from this file, wherever it was
// then: versions before 1.1.22 kept the path a file had moved from.
func (f *fileScan) isOwn(event countedEvent) bool {
	return rolloutName(event.path) == rolloutName(f.path)
}

// countedAs returns the event with an ID.
func (f *fileScan) countedAs(ctx context.Context, id string) (event countedEvent, found bool, err error) {
	event.id = id
	event.path, event.usage, found, err = f.store.EventCounted(ctx, id)
	return event, found, err
}

// eventID is the ID that a token count of the session's gives its event.
func (f *fileScan) eventID(state store.FileCursor) string {
	return scopedEventID(f.cursor.SessionID, &state, state.Cumulative)
}

// branchID is the ID of the event when the request was sent from an earlier state.
func (f *fileScan) branchID(open opening) string {
	return stableJSONLEventID(f.cursor.SessionID+"\x00branch", 0, open.total)
}

// eventsOf returns the events of a token count. Without a turn it can have been
// counted in any segment of the session.
func (f *fileScan) eventsOf(ctx context.Context, state store.FileCursor) (events []countedEvent, err error) {
	last := int64(0)
	if state.TurnID == "" {
		if _, last, _, err = f.store.GetSessionProgress(ctx, f.cursor.SessionID); err != nil {
			return nil, err
		}
		last = max(last, f.cursor.Segment)
	}
	for state.Segment = 0; state.Segment <= last; state.Segment++ {
		if event, found, err := f.countedAs(ctx, f.eventID(state)); err != nil {
			return nil, err
		} else if found {
			events = append(events, event)
		}
	}
	return events, nil
}

// openingCounted reports whether a file's opening has an event of any kind, or a
// turn whose request records tell its usage.
func (f *fileScan) openingCounted(ctx context.Context, open opening) (bool, error) {
	if events, err := f.eventsOf(ctx, open.state); err != nil || len(events) > 0 {
		return true, err
	}
	if branch, err := f.store.EventExists(ctx, f.branchID(open)); err != nil || branch {
		return true, err
	}
	return f.store.ResponseTurn(ctx, f.cursor.SessionID, open.state.TurnID)
}
