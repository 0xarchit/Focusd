package storage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Backup lifecycle:
//   - A migration writes a verified pre-migration copy next to the database
//     (focusd.db.<id>.pre-v3). Only a run that actually changed the schema may
//     keep its copy as the single recovery point and delete older attempts;
//     before deleting anything that copy must still be shown to predate the
//     migration. A run that found the work already done deletes nothing - it
//     releases its own snapshot only when that snapshot is provably current -
//     and a failed migration deletes nothing either, because its copy may be
//     the only recovery point.
//   - A history reset writes backups/focusd-<id>.db. Only snapshots referenced
//     by committed reset receipts count toward the resetBackupLimit. An
//     interrupted attempt cannot evict an earlier recovery point.
const resetBackupLimit = 2

// migrationBackupLimit keeps exactly the backup written by the migration that
// just committed.
const migrationBackupLimit = 1

// promoteMigrationBackup makes keep the single pre-migration recovery point
// after this process changed the schema. Nothing is deleted unless keep is
// itself shown to be a pre-change copy: a snapshot taken after another process
// finished the migration already has the new schema, and pruning the older
// copies while pinning it would destroy the only recovery point. When the
// shape cannot be read, the backups are kept as well - a recovery copy is
// worth more than a tidy directory.
func promoteMigrationBackup(keep string) error {
	if keep == "" {
		return nil
	}
	preChange, err := backupNeedsMigration(keep)
	if err != nil {
		return err
	}
	if !preChange {
		return nil
	}
	return pruneMigrationBackups(keep)
}

// releaseNoOpSnapshot removes the snapshot this process took even though it
// found nothing to migrate once it held the lock - another process had already
// done the work. The file is deleted only when it is provably current: it then
// holds no history the live database does not, so it is not a recovery point.
// A snapshot that still looks pre-migration is always kept, because a process
// that made no change has no authority to prune one.
func releaseNoOpSnapshot(path string) error {
	if path == "" {
		return nil
	}
	dbPath, err := GetDBPath()
	if err != nil {
		return err
	}
	// Hold the prune lock while the snapshot is read and removed. A
	// concurrent prune would otherwise try to delete it while it is open -
	// Windows refuses that - and the shape decision must not race a file
	// that can disappear underneath it.
	lock, err := lockBackupPrune(dbPath)
	if err != nil {
		return err
	}
	defer lock.Close()

	preChange, err := backupNeedsMigration(path)
	if err != nil || preChange {
		return nil
	}
	return removeBackup(path)
}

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

	paths, err := listBackupsNewestFirst(filepath.Join(dir, "backups", "focusd-*.db"), keep)
	if err != nil || !containsBackup(paths, keep) {
		return err
	}
	rows, err := db.Query(`SELECT value FROM config WHERE key GLOB 'reset_result:*'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	committed := make(map[string]bool, len(paths))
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
			committed[filepath.Clean(result.BackupPath)] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !committed[filepath.Clean(keep)] {
		return nil
	}
	retained := 0
	for _, path := range paths {
		if !committed[filepath.Clean(path)] {
			continue
		}
		retained++
		if retained > resetBackupLimit {
			if err := removeBackup(path); err != nil {
				return err
			}
		}
	}
	return nil
}

// pruneBackupFiles keeps the newest limit files matching pattern and removes
// the rest. keep is pinned to the front, so a coarse file timestamp can never
// make the copy that was just verified look older than a stale one.
//
// The whole list-decide-delete sequence runs under a cross-process lock.
// Concurrent migrations each hold a snapshot and would otherwise be able to
// list the same directory and delete the other's copy while pinning their
// own. Under the lock the directory is listed again, so the decision is made
// from what is actually on disk.
func pruneBackupFiles(pattern, keep string, limit int) error {
	if limit < 1 {
		limit = 1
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

	paths, err := listBackupsNewestFirst(pattern, keep)
	if err != nil {
		return err
	}
	// Never delete the only file, and never the first entry: keep when it
	// still exists (it was just verified), otherwise the newest copy.
	if len(paths) <= limit {
		return nil
	}
	if keep != "" && !containsBackup(paths, keep) {
		// Another process already pruned the copy this run verified, keeping
		// its own. Do not delete a recovery point based on a decision that was
		// made before that happened.
		return nil
	}
	for _, path := range paths[limit:] {
		if err := removeBackup(path); err != nil {
			return err
		}
	}
	return nil
}

func containsBackup(paths []string, want string) bool {
	want = filepath.Clean(want)
	for _, path := range paths {
		if filepath.Clean(path) == want {
			return true
		}
	}
	return false
}

// listBackupsNewestFirst returns the existing files matching pattern, newest
// first. keep, when non-empty, is always placed first no matter its timestamp.
func listBackupsNewestFirst(pattern, keep string) ([]string, error) {
	dir, namePattern := filepath.Split(pattern)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type backup struct {
		path string
		mod  time.Time
	}
	backups := make([]backup, 0, len(entries))
	for _, entry := range entries {
		matches, err := filepath.Match(namePattern, entry.Name())
		if err != nil {
			return nil, err
		}
		if !matches || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		backups = append(backups, backup{filepath.Join(dir, entry.Name()), info.ModTime()})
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
	migration, err := listBackupsNewestFirst(dbPath+".*"+migrationBackupSuffix, "")
	if err != nil {
		return 0, err
	}
	reset, err := listBackupsNewestFirst(filepath.Join(dir, "backups", "focusd-*.db"), "")
	if err != nil {
		return 0, err
	}
	return len(migration) + len(reset), nil
}
