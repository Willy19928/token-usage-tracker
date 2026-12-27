package usage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"tokenusage/internal/store"
)

// A rollout only grows. What was read of it is told by a hash of its start and
// one of what ends where reading stopped; anything else that changed there is
// either proven to leave the counted usage as it was, or for the user to
// decide on.

const (
	// prefixProbe is how many bytes identify a file's start.
	prefixProbe = 4096
	// boundaryProbe is how many bytes before a cursor's offset identify it.
	boundaryProbe = 1024
)

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readUpTo fills data from a file at offset and returns the part that is there.
func readUpTo(path string, offset int64, data []byte) ([]byte, error) {
	file, err := openRolloutAt(path, offset)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	n, err := io.ReadFull(file, data)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return data[:n], nil
}

// hashFilePrefix identifies the start of a file, of which size bytes count.
func hashFilePrefix(path string, size int64) (string, error) {
	if size <= 0 {
		return "", nil
	}
	data, err := readUpTo(path, 0, make([]byte, min(size, prefixProbe)))
	if err != nil {
		return "", err
	}
	return hashBytes(data), nil
}

// readBoundary returns the bytes that end at offset and the one after them;
// before is nil when the file ends earlier.
func readBoundary(path string, offset int64) (before, after []byte, err error) {
	n := min(offset, boundaryProbe)
	data, err := readUpTo(path, offset-n, make([]byte, n+1))
	if err != nil || int64(len(data)) < n {
		return nil, nil, err
	}
	return data[:n], data[n:], nil
}

// HashBoundary identifies the bytes that end at offset, so a reader resuming
// there can tell whether what it read is still in place.
func HashBoundary(path string, offset int64) (string, error) {
	if offset <= 0 {
		return "", nil
	}
	before, _, err := readBoundary(path, offset)
	if err != nil || before == nil {
		return "", err
	}
	return hashBytes(before), nil
}

// boundaryIntact reports whether a file still holds what was read before the
// cursor's offset, so that reading on from there starts a line. A cursor saved
// before the anchor existed is checked by the line boundary alone.
func boundaryIntact(path string, cursor store.FileCursor) (bool, error) {
	if cursor.BoundaryHash == "" {
		return endsLine(path, cursor.Offset)
	}
	hash, err := HashBoundary(path, cursor.Offset)
	return hash == cursor.BoundaryHash, err
}

// endsLine reports whether a line of the file ends at offset.
func endsLine(path string, offset int64) (bool, error) {
	if offset <= 0 {
		return true, nil
	}
	before, after, err := readBoundary(path, offset)
	if err != nil || before == nil {
		return false, err
	}
	switch before[len(before)-1] {
	case '\n':
		return true, nil
	case '}':
		// A final line may end without a newline; what follows must then
		// begin the next line.
		return len(after) == 0 || after[0] == '\n' || after[0] == '\r' || after[0] == '{', nil
	}
	return false, nil
}

// anchor identifies the file as it is now by the cursor's hashes.
func (f *fileScan) anchor() (err error) {
	if f.cursor.PrefixHash, err = hashFilePrefix(f.path, f.info.Size()); err != nil {
		return err
	}
	f.cursor.BoundaryHash, err = HashBoundary(f.path, f.cursor.Offset)
	return err
}

// checkRead tells whether the part of the file read before is still there. It
// reports done when nothing follows it.
func (f *fileScan) checkRead(ctx context.Context) (done bool, err error) {
	cursor, size := &f.cursor, f.info.Size()
	// A compressed copy carries its own modification time but the same
	// content, so only size and the prefix hash identify it.
	sameTime := IsCompressedRollout(f.info) || cursor.ModifiedNanos == f.info.ModTime().UnixNano()
	switch {
	case cursor.Offset >= size && cursor.Size == size && sameTime:
		return true, f.saveUnchanged(ctx)
	case cursor.Offset > size || cursor.Size > size:
		return false, f.accept(ctx, "rollout_truncated", fmt.Sprintf("檔案從 %d 縮短到 %d", cursor.Size, size), f.reanchor)
	case cursor.Size == size && cursor.ModifiedNanos != 0 && !sameTime && !f.unread:
		// Backup, sync and security tools sometimes rewrite only the
		// timestamp. Accept that when the content still yields the exact
		// counters already recorded; anything else stays a rebuild decision.
		// An unread file has counted nothing yet and is inspected again
		// from the start, so a new time alone needs no decision.
		if err := f.accept(ctx, "rollout_rewritten", "檔案大小未變但修改時間變化", f.countersUnchanged, f.reanchor); err != nil || cursor.Offset < size {
			return false, err
		}
		if _, err := f.backfillModes(ctx); err != nil {
			return false, err
		}
		return true, f.saveCursor(ctx)
	}
	prefix, err := hashFilePrefix(f.path, cursor.Size)
	if err != nil {
		return false, err
	}
	if cursor.PrefixHash != "" && prefix != cursor.PrefixHash {
		return false, f.accept(ctx, "rollout_rewritten", "檔案已在原有掃描範圍內重寫", f.countersUnchanged, f.reanchor)
	}
	// A file cut short and then written past its old size passes the size
	// and prefix checks, yet its old offset can fall inside a new line.
	if cursor.Offset > 0 {
		intact, err := boundaryIntact(f.path, *cursor)
		if err != nil {
			return false, err
		}
		if !intact {
			return false, f.accept(ctx, "rollout_rewritten",
				fmt.Sprintf("已掃描位置 %d 之前的內容已變更（可能是檔案截斷後又寫入）", cursor.Offset), f.reanchor)
		}
	}
	return false, nil
}

// proof reports whether a file whose read part changed still agrees with what
// was counted of it.
type proof func(context.Context) (bool, error)

// accept anchors the cursor in a file whose read part changed when one of the
// proofs holds, and asks for a rebuild for any other. A file refused once is
// not read again as it is.
func (f *fileScan) accept(ctx context.Context, kind, detail string, proofs ...proof) error {
	refused := &RebuildRequiredError{Kind: kind, Path: f.path, Detail: detail}
	if f.refused {
		return refused
	}
	for _, holds := range proofs {
		if same, err := holds(ctx); err != nil {
			return err
		} else if same {
			return f.anchor()
		}
	}
	return refused
}

// saveUnchanged keeps the cursor of a file that nothing was added to.
func (f *fileScan) saveUnchanged(ctx context.Context) error {
	changed, err := f.backfillModes(ctx)
	if err != nil {
		return err
	}
	// An offset an older version left has no anchor yet; set one while
	// the line boundary there still holds.
	if f.cursor.BoundaryHash == "" && f.cursor.Offset > 0 {
		intact, err := endsLine(f.path, f.cursor.Offset)
		if err != nil {
			return err
		}
		if intact {
			if f.cursor.BoundaryHash, err = HashBoundary(f.path, f.cursor.Offset); err != nil {
				return err
			}
			changed = true
		}
	}
	if changed {
		if err := f.store.PutCursor(ctx, f.cursor); err != nil {
			return err
		}
	}
	return f.store.ClearResolvedFileWarnings(ctx, f.path)
}

// ownStart is where a file's own records begin, past the parent's history a fork
// replays, and the state its counting opens with there.
func (f *fileScan) ownStart(ctx context.Context) (in *rolloutInspection, state store.FileCursor, err error) {
	if in, err = f.inspect(ctx); err != nil {
		return nil, state, err
	}
	state.Rewrite.MetaAt = in.MetaAt
	if in.ReplayOffset > 0 {
		state.Cumulative = in.Baseline
		state.ServiceTier, state.SettingsModel = in.settingsBefore(in.ReplayOffset)
	}
	return in, state, nil
}

// countersUnchanged reports whether the part of a file already scanned still
// yields the recorded counters although its bytes changed. Codex rewrites
// metadata in place, for example the model provider in every rollout's first
// line when the provider is switched; such a rewrite keeps the session, keeps
// the recorded offset on a line boundary and leaves every token_count as it
// was, and every request record as the ledger recorded it. Event identities
// derive from those counters and records, so a match means the ledger already
// reflects the file. Anything else stays a rebuild decision.
func (f *fileScan) countersUnchanged(ctx context.Context) (bool, error) {
	cursor := f.cursor
	in, state, err := f.ownStart(ctx)
	if err != nil || cursor.SessionID != "" && in.OwnerID != "" && in.OwnerID != cursor.SessionID {
		return false, err
	}
	records, err := OpenRecords(ctx, f.path, in.ReplayOffset, cursor.Offset)
	if err != nil {
		return false, err
	}
	defer records.Close()
	for records.Next() {
		env, ok := records.envelope()
		if records.TooLarge {
			// A record too large to read cannot be compared.
			return false, nil
		}
		if !ok {
			continue
		}
		follow(&state, env, cursor.SessionID)
		if same, err := f.responseUnchanged(ctx, env.request()); err != nil || !same {
			return false, err
		}
	}
	if records.Err != nil {
		return false, records.Err
	}
	last := state.Cumulative
	// The recorded offset must still end a line of the rewritten file.
	if records.Offset != cursor.Offset {
		return false, nil
	}
	if ends, err := endsLine(f.path, cursor.Offset); err != nil || !ends {
		return false, err
	}
	if cursor.InheritedBaseline {
		// The counter came from the session's other files. This file's own
		// counters, if any, were read as replays at or below it.
		return last.Total <= cursor.Cumulative.Total, nil
	}
	return last.Equal(cursor.Cumulative), nil
}

// reanchor moves the cursor to where a rollout whose earlier part was cut away
// holds what was counted last, so that what follows there is read on from it.
// The records left must open with the same thread's metadata and name every
// request as the ledger does, up to the token count of the cursor's turn that
// leaves exactly its counter or, in a file that has none, the thread's request
// recorded last. What was cut away stays counted.
func (f *fileScan) reanchor(ctx context.Context) (bool, error) {
	cursor := f.cursor
	if cursor.SessionID == "" || cursor.InheritedBaseline {
		// The counter is not known to be this file's own.
		return false, nil
	}
	counted, final := cursor.Accounting.LastTurnID, ""
	if counted == "" {
		var err error
		if final, err = f.store.LastResponse(ctx, cursor.SessionID); err != nil {
			return false, err
		}
	}
	in, state, err := f.ownStart(ctx)
	if err != nil || in.OwnerID != cursor.SessionID {
		return false, err
	}
	records, err := OpenRecords(ctx, f.path, in.ReplayOffset, -1)
	if err != nil {
		return false, err
	}
	defer records.Close()
	for records.Next() {
		env, ok := records.envelope()
		if records.TooLarge {
			return false, nil
		}
		if !ok {
			continue
		}
		counts := follow(&state, env, cursor.SessionID)
		request := env.request()
		if same, err := f.responseUnchanged(ctx, request); err != nil || !same {
			return false, err
		}
		if counts || request != nil && request.ThreadID == cursor.SessionID {
			settleTimes(&state, env.Timestamp)
		}
		if state.Rewrite.Flat {
			// Its records no longer tell their own times.
			return false, nil
		}
		if final != "" && request != nil && request.ThreadID == cursor.SessionID && request.ResponseID == final ||
			counts && state.Cumulative.Equal(cursor.Cumulative) && state.Accounting.LastTurnID == counted {
			f.cursor.Offset, f.cursor.ForkedFromID, f.cursor.ReplayOffset = records.Offset, in.ForkedFromID, in.persistedReplayOffset()
			f.cursor.TurnID, f.cursor.ContextTurn = state.TurnID, state.ContextTurn
			f.cursor.Model = firstNonEmpty(state.Model, cursor.Model)
			f.cursor.ServiceTier, f.cursor.SettingsModel = state.ServiceTier, state.SettingsModel
			// The rest of what is known of a rewrite is of the part cut away.
			f.cursor.Rewrite.MetaAt, f.cursor.Rewrite.Reanchored = state.Rewrite.MetaAt, true
			return true, nil
		}
	}
	return false, records.Err
}

// follow moves the state of a file through a record as the live scan does: its
// turn, models, tier and counter. It reports a token count that counts.
func follow(state *store.FileCursor, env envelope, thread string) (counts bool) {
	switch env.Type {
	case "turn_context":
		var p turnContextPayload
		if json.Unmarshal(env.Payload, &p) == nil {
			enterContext(state, p)
		}
	case "compacted":
		var p compactedPayload
		if json.Unmarshal(env.Payload, &p) == nil {
			state.Model = firstNonEmpty(state.Model, p.previousModel())
		}
	case "token_usage_record":
		// A request record moves the file to the turn it names.
		if r := env.request(); r != nil && r.ThreadID == thread {
			enterTurn(state, r.TurnID)
		}
	case "event_msg":
		var p eventPayload
		if json.Unmarshal(env.Payload, &p) != nil {
			return false
		}
		switch p.Type {
		case "task_started":
			enterTurn(state, p.TurnID)
		case "thread_settings_applied":
			if p.appliesTo(thread) {
				applySettings(state, p.ThreadSettings)
			}
		case "token_count":
			info, counts, err := countedInfo(p.Info)
			if err != nil || !counts {
				return false
			}
			enterTurn(state, p.TurnID)
			followCount(state, info)
			return true
		}
	}
	return false
}

// followCount moves the counter of a file's state to a token count.
func followCount(state *store.FileCursor, info tokenInfo) {
	if resentSnapshot(state, info) {
		return
	}
	state.Accounting.OneRequest = info.oneRequest()
	selectCounterScope(state, info)
	state.Cumulative = info.Total.withMissingSubsets(state.Cumulative)
}

// responseUnchanged reports whether a request record of the file's owner
// still names what the ledger recorded for that request. A record the scan
// refused left nothing recorded to compare.
func (f *fileScan) responseUnchanged(ctx context.Context, record *responseUsageRecord) (bool, error) {
	if record == nil || record.ThreadID == "" || record.ThreadID != f.cursor.SessionID || record.ResponseID == "" {
		return true, nil
	}
	recorded, same, err := f.store.ResponseMatches(ctx, record.ThreadID, record.TurnID, record.ResponseID,
		record.Usage.usage(), record.TurnUsage.usage())
	return !recorded || same, err
}
