package storage

import (
	"os"
	"path/filepath"
)

// listBackupFiles applies the pattern to filenames inside a literal directory.
func listBackupFiles(pattern string) ([]string, error) {
	dir, namePattern := filepath.Split(pattern)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		matches, err := filepath.Match(namePattern, entry.Name())
		if err != nil {
			return nil, err
		}
		if matches && entry.Type().IsRegular() {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

// removeBackup deletes a backup and any SQLite sidecar left next to it.
func removeBackup(path string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// RetainedBackupCount reports how many migration and reset backups exist under
// the data directory. Automatic retention only prunes the live database, so
// these files can still hold history older than the retention window.
func RetainedBackupCount() (int, error) {
	dbPath, err := GetDBPath()
	if err != nil {
		return 0, err
	}
	dir, err := getDataDir()
	if err != nil {
		return 0, err
	}
	migration, err := listBackupFiles(dbPath + ".*" + migrationBackupSuffix)
	if err != nil {
		return 0, err
	}
	reset, err := listBackupFiles(filepath.Join(dir, "backups", "focusd-*.db"))
	if err != nil {
		return 0, err
	}
	return len(migration) + len(reset), nil
}
