package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"tokenusage/internal/fspath"
)

// Transaction runs in a separate process, after the user approved this version.
// Stop must wait for the application to exit before any database files are copied.
type Transaction struct {
	Directory, Candidate, Executable, Digest string
	DataFiles                                []string
	Stop, Start, Healthy                     func() error
	Copy                                     func(string, string) error
}

// held is how long an update waits for a file it cannot do without: a program
// can be held for longer than a moment while it is looked through.
var held = time.Minute

// WhileHeld is fspath.WhileHeld for the files of an update.
func WhileHeld(action func() error) error { return fspath.WhileHeldFor(held, action) }

// CopyFile is fspath.CopyFile for the files of an update.
func CopyFile(source, destination string, mode os.FileMode) error {
	return fspath.CopyFile(source, destination, mode, held)
}

// Digest is the SHA256 of a file.
func Digest(path string) (string, error) {
	var f *os.File
	if err := WhileHeld(func() (err error) {
		f, err = os.Open(path)
		return err
	}); err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func Verify(path, digest string) error {
	actual, err := Digest(path)
	if err != nil {
		return fmt.Errorf("讀取更新檔: %w", err)
	}
	if actual != digest {
		return fmt.Errorf("更新檔的 SHA256 校驗不符")
	}
	return nil
}

// Backup keeps files as they were while the program that writes them was
// stopped. The zero Backup keeps none.
type Backup struct {
	directory string
	files     []string
	present   []bool
	copy      func(string, string) error
}

// TakeBackup copies files, those of them that exist, into directory. What it
// returns with an error is not whole.
func TakeBackup(directory string, files []string, copy func(string, string) error) (Backup, error) {
	b := Backup{directory: directory, files: files, present: make([]bool, len(files)), copy: copy}
	for i, path := range files {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return b, err
		}
		if err := copy(path, b.path(i)); err != nil {
			return b, err
		}
		b.present[i] = true
	}
	return b, nil
}

// remove deletes a backup that has nothing to put back.
func (b Backup) remove() {
	for i := range b.files {
		_ = WhileHeld(func() error { return os.Remove(b.path(i)) })
	}
}

func (b Backup) path(i int) string { return filepath.Join(b.directory, fmt.Sprintf("backup-%d", i)) }

// Restore removes the files that did not exist, and puts the others back, each
// in one step: one that cannot be is left as it is. The program must be stopped
// again: a database and its WAL belong together.
func (b Backup) Restore() error {
	for i, path := range b.files {
		if b.present[i] {
			continue
		}
		if err := WhileHeld(func() error { return os.Remove(path) }); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for i, path := range b.files {
		if b.present[i] {
			if err := b.copy(b.path(i), path); err != nil {
				return err
			}
		}
	}
	return nil
}

// goOn has the old version serve again after an update that replaced nothing, as
// of err. It does so before what there is of the backup goes, which can take a
// while.
func (t Transaction) goOn(data Backup, backupExe string, err error) (string, error) {
	startErr := t.Start()
	_ = WhileHeld(func() error { return os.Remove(backupExe) })
	data.remove()
	if startErr != nil {
		return "failed", fmt.Errorf("%v；重新啟動舊版失敗: %w", err, startErr)
	}
	return "failed", err
}

// previousProgram is the name of the replaced program in the folder of an
// update. It is there once the backup is whole.
const previousProgram = "previous-program"

func (t Transaction) Run() (string, error) {
	if err := Verify(t.Candidate, t.Digest); err != nil {
		return "failed", err
	}
	if err := t.Stop(); err != nil {
		return "failed", fmt.Errorf("停止服務: %w", err)
	}
	backupExe := filepath.Join(t.Directory, previousProgram)
	data, err := TakeBackup(t.Directory, t.DataFiles, t.Copy)
	if err != nil {
		err = fmt.Errorf("備份資料: %w", err)
	} else if err = t.Copy(t.Executable, backupExe); err != nil {
		err = fmt.Errorf("備份目前的程式: %w", err)
	}
	if err != nil {
		return t.goOn(data, backupExe, err)
	}
	if err = t.Copy(t.Candidate, t.Executable); err != nil {
		err = fmt.Errorf("替換程式: %w", err)
		// The new version never ran, so the data is as it was, and most likely the
		// program is too.
		if digest, digestErr := Digest(backupExe); digestErr != nil || Verify(t.Executable, digest) != nil {
			if restoreErr := t.Copy(backupExe, t.Executable); restoreErr != nil {
				return "failed", errors.Join(fmt.Errorf("%v；還原執行檔失敗: %w", err, restoreErr), t.Start())
			}
		}
		return t.goOn(data, backupExe, err)
	}
	if err = t.Start(); err != nil {
		err = fmt.Errorf("啟動新版: %w", err)
	} else {
		err = t.Healthy()
	}
	if err == nil {
		return "updated", nil
	}
	// The new version may have migrated the databases, so they go back with it.
	if stopErr := t.Stop(); stopErr != nil {
		return "failed", fmt.Errorf("%v；無法停止更新失敗的新版: %w", err, stopErr)
	}
	if restoreErr := t.Copy(backupExe, t.Executable); restoreErr != nil {
		return "failed", fmt.Errorf("%v；還原執行檔失敗: %w", err, restoreErr)
	}
	if restoreErr := data.Restore(); restoreErr != nil {
		return "failed", fmt.Errorf("%v；還原資料失敗: %w", err, restoreErr)
	}
	if startErr := t.Start(); startErr != nil {
		return "failed", fmt.Errorf("%v；重新啟動舊版失敗: %w", err, startErr)
	}
	return "rolled_back", err
}
