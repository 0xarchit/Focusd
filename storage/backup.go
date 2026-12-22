package storage

import (
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Backup lifecycle:
//   - A migration writes a verified pre-migration copy next to the database
//     (focusd.db.<id>.pre-v3). Once the migration commits, only the copy from
//     that run is kept: it is the recovery point for the current schema and
//     older attempts are superseded. A failed migration deletes nothing - its
//     copy may be the only recovery point - so pruning only runs on the
//     success path, and never without a newer verified copy.
//   - A history reset writes backups/focusd-<id>.db. That directory is capped
//     at resetBackupLimit files: one earlier rollback point survives a second
//     reset, while deleted history (window titles included) cannot pile up in
//     side files forever.
const resetBackupLimit = 2

// migrationBackupLimit keeps exactly the backup written by the migration that
// just committed.
const migrationBackupLimit = 1

// pruneMigrationBackups deletes every pre-migration backup except keep. keep
// must be the verified backup written by the migration that just committed; an
// empty keep is a no-op so nothing is ever deleted without a newer copy.
func pruneMigrationBackups(keep string) error {
	if keep == "" {
		return nil
	}
	dbPath, err := GetDBPath()
	if err != nil {
		return err
	}
	return pruneBackupFiles(dbPath+".*"+migrationBackupSuffix, keep, migrationBackupLimit)
}

// pruneResetBackups caps backups/ at resetBackupLimit, always keeping keep
// (the verified copy just written).
func pruneResetBackups(keep string) error {
	dir, err := getDataDir()
	if err != nil {
		return err
	}
	return pruneBackupFiles(filepath.Join(dir, "backups", "focusd-*.db"), keep, resetBackupLimit)
}

// pruneBackupFiles keeps the newest limit files matching pattern and removes
// the rest. keep is pinned to the front, so a coarse file timestamp can never
// make the copy that was just verified look older than a stale one.
func pruneBackupFiles(pattern, keep string, limit int) error {
	if limit < 1 {
		limit = 1
	}
	paths, err := listBackupsNewestFirst(pattern, keep)
	if err != nil {
		return err
	}
	if len(paths) <= limit {
		return nil
	}
	for _, path := range paths[limit:] {
		if err := removeBackup(path); err != nil {
			return err
		}
	}
	return nil
}

// listBackupsNewestFirst returns the existing files matching pattern, newest
// first. keep, when non-empty, is always placed first no matter its timestamp.
func listBackupsNewestFirst(pattern, keep string) ([]string, error) {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	type backup struct {
		path string
		mod  time.Time
	}
	backups := make([]backup, 0, len(matches))
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		if info.IsDir() {
			continue
		}
		backups = append(backups, backup{match, info.ModTime()})
	}
	if keep != "" {
		keep = filepath.Clean(keep)
	}
	sort.Slice(backups, func(i, j int) bool {
		iKeep := keep != "" && filepath.Clean(backups[i].path) == keep
		jKeep := keep != "" && filepath.Clean(backups[j].path) == keep
		if iKeep != jKeep {
			return iKeep
		}
		if !backups[i].mod.Equal(backups[j].mod) {
			return backups[i].mod.After(backups[j].mod)
		}
		return backups[i].path < backups[j].path
	})
	paths := make([]string, len(backups))
	for i, b := range backups {
		paths[i] = b.path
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
