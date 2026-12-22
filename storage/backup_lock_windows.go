//go:build windows

package storage

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// backupPruneLock serialises backup snapshot creation, listing and pruning
// across processes. Windows releases the byte-range lock when the process
// exits, so a crash cannot leave a stale lock behind.
type backupPruneLock struct {
	file       *os.File
	overlapped windows.Overlapped
}

// lockBackupPrune takes an exclusive lock on a file next to the database. The
// lock is held for a whole list-decide-delete sequence (or a snapshot write):
// without it, two concurrent migrations can each pin a different snapshot and
// delete the other's copy.
func lockBackupPrune(dbPath string) (*backupPruneLock, error) {
	file, err := os.OpenFile(dbPath+".backup.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	lock := &backupPruneLock{file: file}
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &lock.overlapped); err != nil {
		file.Close()
		return nil, fmt.Errorf("lock backup directory: %w", err)
	}
	return lock, nil
}

func (lock *backupPruneLock) Close() error {
	if lock == nil {
		return nil
	}
	return errors.Join(
		windows.UnlockFileEx(windows.Handle(lock.file.Fd()), 0, 1, 0, &lock.overlapped),
		lock.file.Close(),
	)
}
