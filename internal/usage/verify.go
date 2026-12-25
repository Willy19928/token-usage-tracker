package usage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"tokenusage/internal/model"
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
	sameTime := isCompressedRollout(f.info) || cursor.ModifiedNanos == f.info.ModTime().UnixNano()
	switch {
	case cursor.Offset >= size && cursor.Size == size && sameTime:
		return true, f.saveUnchanged(ctx)
	case cursor.Offset > size || cursor.Size > size:
		return false, &RebuildRequiredError{Kind: "rollout_truncated", Path: f.path,
			Detail: fmt.Sprintf("檔案從 %d 縮短到 %d", cursor.Size, size)}
	case cursor.Size == size && cursor.ModifiedNanos != 0 && !sameTime && !f.unread:
		// Backup, sync and security tools sometimes rewrite only the
		// timestamp. Accept that when the content still yields the exact
		// counters already recorded; anything else stays a rebuild decision.
		// An unread file has counted nothing yet and is inspected again
		// from the start, so a new time alone needs no decision.
		if cursor.PrefixHash == "" {
			return false, f.rewritten("檔案大小未變但修改時間變化")
		}
		if err := f.acceptRewrite(ctx, "檔案大小未變但修改時間變化"); err != nil || cursor.Offset < size {
			return false, err
		}
		return true, f.saveCursor(ctx)
	}
	prefix, err := hashFilePrefix(f.path, cursor.Size)
	if err != nil {
		return false, err
	}
	if cursor.PrefixHash != "" && prefix != cursor.PrefixHash {
		return false, f.acceptRewrite(ctx, "檔案已在原有掃描範圍內重寫")
	}
	// A file cut short and then written past its old size passes the size
	// and prefix checks, yet its old offset can fall inside a new line.
	if cursor.Offset > 0 {
		intact, err := boundaryIntact(f.path, *cursor)
		if err != nil {
			return false, err
		}
		if !intact {
			return false, f.rewritten(fmt.Sprintf("已掃描位置 %d 之前的內容已變更（可能是檔案截斷後又寫入）", cursor.Offset))
		}
	}
	return false, nil
}

func (f *fileScan) rewritten(detail string) error {
	return &RebuildRequiredError{Kind: "rollout_rewritten", Path: f.path, Detail: detail}
}

// acceptRewrite anchors the cursor in a file whose read part changed but still
// yields what was counted, and asks for a rebuild for any other.
func (f *fileScan) acceptRewrite(ctx context.Context, detail string) error {
	same, err := f.countersUnchanged(ctx)
	if err != nil {
		return err
	}
	if !same {
		return f.rewritten(detail)
	}
	return f.anchor()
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
	records, err := OpenRecords(ctx, f.path, 0, cursor.Offset)
	if err != nil {
		return false, err
	}
	defer records.Close()
	var last model.TokenUsage
	for records.Next() {
		if records.TooLarge {
			// A record too large to read cannot be compared.
			return false, nil
		}
		env, ok := records.envelope()
		if !ok {
			continue
		}
		var request *responseUsageRecord
		switch env.Type {
		case "session_meta":
			var meta sessionMetaPayload
			if records.Start == 0 && cursor.SessionID != "" && json.Unmarshal(env.Payload, &meta) == nil &&
				meta.thread() != "" && meta.thread() != cursor.SessionID {
				return false, nil
			}
		case "token_usage_record":
			var record responseUsageRecord
			if json.Unmarshal(env.Payload, &record) == nil {
				request = &record
			}
		case "compacted":
			// A compaction carries the request record it was written with.
			var payload compactedPayload
			if json.Unmarshal(env.Payload, &payload) == nil {
				request = payload.Record
			}
		case "event_msg":
			var event eventPayload
			var info tokenInfo
			if json.Unmarshal(env.Payload, &event) == nil && event.Type == "token_count" &&
				!isNull(event.Info) && json.Unmarshal(event.Info, &info) == nil &&
				info.Total.Total != nil && !info.Total.usage().IsZero() {
				last = info.Total.withMissingSubsets(last)
			}
		}
		if request != nil {
			if same, err := f.responseUnchanged(ctx, request); err != nil || !same {
				return false, err
			}
		}
	}
	if records.Err != nil {
		return false, records.Err
	}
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

// responseUnchanged reports whether a request record of the file's owner
// still names what the ledger recorded for that request. A record the scan
// refused left nothing recorded to compare.
func (f *fileScan) responseUnchanged(ctx context.Context, record *responseUsageRecord) (bool, error) {
	if record.ThreadID == "" || record.ThreadID != f.cursor.SessionID || record.ResponseID == "" {
		return true, nil
	}
	recorded, same, err := f.store.ResponseMatches(ctx, record.ThreadID, record.TurnID, record.ResponseID,
		record.Usage.usage(), record.TurnUsage.usage())
	return !recorded || same, err
}
