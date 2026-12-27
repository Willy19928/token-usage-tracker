package usage

import (
	"context"
	"errors"
	"io/fs"
	"maps"

	"tokenusage/internal/fspath"
	"tokenusage/internal/store"
)

// Codex moves old rollouts from sessions/ to archived_sessions/, compressed
// or not, and a moved rollout can still grow. The moved file is the same
// rollout when it has the same name in the same home, nothing is left at the
// old path, and it starts with the content already read there; reading then
// continues where the old path stopped.

// startsWithRead reports whether a rollout, now size bytes long, starts with
// the content a cursor read when it had read bytes, whose start hashed to
// prefix.
func startsWithRead(path string, size, read int64, prefix string) (bool, error) {
	if prefix == "" || size < read {
		return false, nil
	}
	hash, err := hashFilePrefix(path, read)
	return hash == prefix, err
}

func rolloutGone(path string) bool {
	_, err := StatRollout(path)
	return errors.Is(err, fs.ErrNotExist)
}

// adoptMovedCursor gives the file the cursor of the rollout that moved there,
// if there is one, together with its per-file markers.
func (f *fileScan) adoptMovedCursor(ctx context.Context) error {
	name := rolloutName(f.path)
	paths, err := f.store.CursorPathsEndingWith(ctx, name)
	if err != nil {
		return err
	}
	for _, old := range paths {
		if fspath.Same(old, f.path) || rolloutName(old) != name || !rolloutGone(old) {
			continue
		}
		cursor, ok, err := f.store.GetCursor(ctx, old)
		if err != nil {
			return err
		}
		if !ok || !fspath.Same(cursor.CodexHome, f.home.path) {
			continue
		}
		if same, err := startsWithRead(f.path, f.info.Size(), cursor.Size, cursor.PrefixHash); err != nil {
			return err
		} else if !same {
			continue
		}
		if err := f.store.MoveCursor(ctx, old, f.path); err != nil {
			return err
		}
		// Its session's earlier points can be read again.
		delete(f.pointsUnreadable, cursor.SessionID)
		delete(f.repeats, cursor.SessionID)
		maps.DeleteFunc(f.historyOpen, func(_, session string) bool { return session == cursor.SessionID })
		cursor.Path = f.path
		f.cursor, f.exists = cursor, true
		return nil
	}
	return nil
}

// movedTo finds the rollout of the home that a file read at a path now gone
// moved to. It returns "" when there is none.
func (h scannedHome) movedTo(file store.SessionFileCursor) (string, error) {
	if !fspath.Same(file.CodexHome, h.path) {
		return "", nil
	}
	for _, candidate := range h.rollouts[rolloutName(file.Path)] {
		if fspath.Same(candidate, file.Path) {
			continue
		}
		info, err := StatRollout(candidate)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if same, err := startsWithRead(candidate, info.Size(), file.Size, file.PrefixHash); err != nil {
			return "", err
		} else if same {
			return candidate, nil
		}
	}
	return "", nil
}
