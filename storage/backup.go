package storage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
)

// Backup lifecycle:
//   - A migration writes a verified pre-migration copy next to the database
//     (focusd.db.<id>.pre-v3). Keep every published copy, since backups with
//     the same schema may contain different tracking history.
//   - A history reset writes backups/focusd-<id>.db. Only snapshots referenced
//     by committed reset receipts count toward the resetBackupLimit. An
//     interrupted attempt cannot evict an earlier recovery point.
const resetBackupLimit = 2

// pruneResetBackups rotates the recovery points of committed history wipes.
func pruneResetBackups(keep string) error {
	dir, err := getDataDir()
	if err != nil {
		return err
	}
	dbPath, err := GetDBPath()
	if err != nil {
		return err
	}
	lock, err := lockBackupPrune(dbPath)
	if err != nil {
		return err
	}
	defer lock.Close()

	keep = filepath.Clean(keep)
	paths, err := listBackupFiles(filepath.Join(dir, "backups", "focusd-*.db"))
	if err != nil || !slices.Contains(paths, keep) {
		return err
	}
	rows, err := db.Query(`SELECT value FROM config WHERE key GLOB 'reset_result:*'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	committed := make(map[string]uint64, len(paths))
	for rows.Next() {
		var receipt string
		if err := rows.Scan(&receipt); err != nil {
			return err
		}
		var result ResetResult
		if err := json.Unmarshal([]byte(receipt), &result); err != nil {
			return err
		}
		if result.Generation != 0 && result.BackupPath != "" {
			committed[filepath.Clean(result.BackupPath)] = result.Generation
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if committed[keep] == 0 {
		return nil
	}

	// Committed generations reflect wipe order even after a clock correction.
	// Exclude interrupted attempts that never published a reset receipt.
	paths = slices.DeleteFunc(paths, func(path string) bool { return committed[path] == 0 })
	sort.SliceStable(paths, func(i, j int) bool { return committed[paths[i]] > committed[paths[j]] })
	if len(paths) <= resetBackupLimit {
		return nil
	}
	for _, path := range paths[resetBackupLimit:] {
		if err := removeBackup(path); err != nil {
			return err
		}
	}
	return nil
}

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
