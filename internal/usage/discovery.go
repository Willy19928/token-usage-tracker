package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/store"
)

// HomeDiscovery is what a Codex home holds: its rollouts, and the sessions its
// state database knows. Fallback is set when the folders alone told.
type HomeDiscovery struct {
	StateDB     string
	Sessions    []model.SessionInfo
	Paths       []string
	Fallback    bool
	WarningKind string
	Warning     string
}

// DiscoverHome lists the rollouts of a home. Codex's state index can lag behind
// new or archived rollouts, so the folders are searched too; what only they
// have is neither a schema failure nor an accounting gap.
func DiscoverHome(ctx context.Context, home string) HomeDiscovery {
	if canonical, err := canonicalPath(home); err == nil {
		home = canonical
	}
	found := WalkRollouts(home)
	out := HomeDiscovery{StateDB: store.FindLatestStateDB(home), Paths: found, Fallback: true}
	if out.StateDB == "" {
		return out
	}
	sessions, err := store.ReadStateThreads(ctx, out.StateDB, home)
	if err != nil {
		out.WarningKind, out.Warning = "state_schema", err.Error()
		return out
	}
	out.Sessions, out.Paths, out.Fallback = sessions, nil, false
	seen := map[string]bool{}
	add := func(path string) {
		if key := fspath.Key(path); !seen[key] {
			seen[key] = true
			out.Paths = append(out.Paths, path)
		}
	}
	byName, missing := rolloutsByName(found), 0
	for i := range sessions {
		if sessions[i].RolloutPath == "" {
			continue
		}
		path, err := resolveStateRollout(ctx, home, sessions[i], byName)
		if err != nil {
			// It may be one that is there but cannot be read for now, which
			// the scan of the file itself tells.
			continue
		}
		if path == "" {
			missing++
			continue
		}
		sessions[i].RolloutPath = path
		add(path)
	}
	for _, path := range found {
		add(path)
	}
	sortRollouts(out.Paths)
	if missing > 0 {
		out.WarningKind = "state_rollout_missing"
		out.Warning = fmt.Sprintf("狀態資料庫中 %d 筆紀錄的 JSONL 仍不可用；已檢查 sessions 與 archived_sessions 並嘗試比對搬遷路徑。現有統計已保留，請核對 Codex Home 或從備份恢復原始檔案；重建無法恢復已刪除的 JSONL。", missing)
	}
	return out
}

func rolloutsByName(paths []string) map[string][]string {
	byName := map[string][]string{}
	for _, path := range paths {
		name := rolloutName(path)
		byName[name] = append(byName[name], path)
	}
	return byName
}

// rolloutName accepts state paths from another OS after a home is copied.
func rolloutName(path string) string {
	parts := strings.Split(strings.ReplaceAll(path, `\`, "/"), "/")
	return strings.ToLower(parts[len(parts)-1])
}

// resolveStateRollout finds the rollout of a session the state database names,
// or "" when there is none. The error is of one that may be it and cannot be
// read.
func resolveStateRollout(ctx context.Context, home string, session model.SessionInfo, byName map[string][]string) (string, error) {
	path := fspath.StripExtended(session.RolloutPath)
	if !filepath.IsAbs(path) {
		path = filepath.Join(home, path)
	}
	var unread error
	if abs, err := canonicalPath(path); err == nil {
		info, err := StatRollout(abs)
		if err == nil && !info.IsDir() {
			return abs, nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			unread = err
		}
	}
	// A matching filename alone must never attach another session's metadata.
	// Only a unique candidate whose first session_meta owns this ID is safe.
	if session.SessionID == "" {
		return "", unread
	}
	var matched string
	for _, candidate := range byName[rolloutName(session.RolloutPath)] {
		opening, err := ReadRolloutOpening(ctx, candidate)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				unread = err
			}
			continue
		}
		if opening.Owner != session.SessionID {
			continue
		}
		if matched != "" && !fspath.Same(matched, candidate) {
			return "", nil
		}
		matched = candidate
	}
	return matched, unread
}

// RolloutOpening is what the session_meta that opens a rollout says of it.
type RolloutOpening struct {
	// Owner is the thread whose rollout it is.
	Owner string
	// At is the line's outer timestamp. Codex repeats it on every record of a
	// rollout it rewrote.
	At time.Time
	// Fork is set when the rollout replays the history of the thread it was
	// forked from before its own records.
	Fork bool
}

// ReadRolloutOpening reads how a rollout opens. What that does not say, as when
// it is not a complete session_meta, is left empty; one further on can be a
// copied parent's.
func ReadRolloutOpening(ctx context.Context, path string) (opening RolloutOpening, err error) {
	records, err := OpenRecords(ctx, path, 0, maxRelevantRecord)
	if err != nil {
		return opening, err
	}
	defer records.Close()
	if !records.Next() {
		return opening, records.Err
	}
	var meta sessionMetaPayload
	if env, ok := records.envelope(); ok && env.Type == "session_meta" && json.Unmarshal(env.Payload, &meta) == nil {
		opening.Owner, opening.Fork = meta.thread(), meta.ForkedFromID != ""
		opening.At, _ = parseTimestamp(env.Timestamp)
	}
	return opening, nil
}

// WalkRollouts lists the rollouts of a Codex home. A compressed one is named by
// its .jsonl path (rollout_file.go).
func WalkRollouts(home string) []string {
	var out []string
	for _, folder := range []string{"sessions", "archived_sessions"} {
		_ = fspath.Walk(filepath.Join(home, folder), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil
			}
			if logical, ok := logicalRolloutPath(path); ok {
				if canonical, err := canonicalPath(logical); err == nil {
					out = append(out, canonical)
				}
			}
			return nil
		})
	}
	sortRollouts(out)
	// Two copies can go by one name.
	return slices.Compact(out)
}

// sortRollouts orders rollout files by the creation time in their names
// (rollout-YYYY-MM-DDThh-mm-ss-<id>.jsonl), whatever folder they are in, so a
// conversation is read before the files that continue it, even when Codex has
// moved one of them to archived_sessions. The full path breaks ties.
func sortRollouts(paths []string) {
	sort.SliceStable(paths, func(i, j int) bool {
		left, right := rolloutName(paths[i]), rolloutName(paths[j])
		if left != right {
			return left < right
		}
		return paths[i] < paths[j]
	})
}

func canonicalPath(path string) (string, error) {
	clean := filepath.Clean(fspath.StripExtended(strings.TrimSpace(path)))
	if clean == "." && strings.TrimSpace(path) == "" {
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}
