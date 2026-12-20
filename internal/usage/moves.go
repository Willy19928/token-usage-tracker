package usage

import (
	"context"
	"errors"
	"os"

	"tokenusage/internal/fspath"
	"tokenusage/internal/store"
)

// Codex moves old rollouts from sessions/ to archived_sessions/, compressed
// or not, and a moved rollout can still grow. The moved file is the same
// rollout when it has the same name in the same home, nothing is left at the
// old path, and it starts with the content already read there; reading then
// continues where the old path stopped.

// startsWithRead reports whether the rollout at path, now size bytes long,
// starts with the content a cursor read: its first min(read, 4096) bytes hash
// to prefix.
func startsWithRead(path string, size, read int64, prefix string) (bool, error) {
	if prefix == "" || size < read {
		return false, nil
	}
	hash, err := hashFilePrefix(path, minInt64(read, 4096))
	return hash == prefix, err
}

func rolloutGone(path string) bool {
	_, err := statRollout(path)
	return errors.Is(err, os.ErrNotExist)
}

// adoptMovedCursor gives path the cursor of the rollout that moved there,
// together with its per-file markers. It reports whether there was one.
func (s *Scanner) adoptMovedCursor(ctx context.Context, home, path string, info os.FileInfo) (store.FileCursor, bool, error) {
	name := rolloutName(path)
	paths, err := s.Store.CursorPathsEndingWith(ctx, name)
	if err != nil {
		return store.FileCursor{}, false, err
	}
	for _, old := range paths {
		if fspath.Same(old, path) || rolloutName(old) != name || !rolloutGone(old) {
			continue
		}
		cursor, ok, err := s.Store.GetCursor(ctx, old)
		if err != nil {
			return store.FileCursor{}, false, err
		}
		if !ok || !fspath.Same(cursor.CodexHome, home) {
			continue
		}
		same, err := startsWithRead(path, info.Size(), cursor.Size, cursor.PrefixHash)
		if err != nil {
			return store.FileCursor{}, false, err
		}
		if !same {
			continue
		}
		if err := s.Store.MoveCursor(ctx, old, path); err != nil {
			return store.FileCursor{}, false, err
		}
		// Its session's earlier points can be read again.
		delete(s.pointsUnreadable, cursor.SessionID)
		cursor.Path = path
		return cursor, true, nil
	}
	return store.FileCursor{Path: path}, false, nil
}

// movedRolloutPath finds the rollout of the home being scanned that a file
// read at a path now gone moved to. It returns "" when there is none.
func (s *Scanner) movedRolloutPath(file store.SessionFileCursor) (string, error) {
	if !fspath.Same(file.CodexHome, s.rolloutHome) {
		return "", nil
	}
	for _, candidate := range s.rollouts[rolloutName(file.Path)] {
		if fspath.Same(candidate, file.Path) {
			continue
		}
		info, err := statRollout(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		same, err := startsWithRead(candidate, info.Size(), file.Size, file.PrefixHash)
		if err != nil {
			return "", err
		}
		if same {
			return candidate, nil
		}
	}
	return "", nil
}
