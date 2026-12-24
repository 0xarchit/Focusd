//go:build !windows

package storage

// backupPruneLock is a no-op outside Windows, the only platform Focusd ships
// on; the cross-process backup race it guards against is a Windows deployment
// concern.
type backupPruneLock struct{}

func lockBackupPrune(string) (*backupPruneLock, error) { return &backupPruneLock{}, nil }

func (lock *backupPruneLock) Close() error { return nil }
