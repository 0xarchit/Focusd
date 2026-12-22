package storage

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
)

// Backup lifecycle:
//   - A migration writes a verified pre-migration copy next to the database
//     (focusd.db.<id>.pre-v3). Only a run that actually changed the schema may
//     replace earlier snapshots of the same rollback schema. Snapshots for
//     different or unreadable schemas remain available. A run that found the
//     work already done releases only its own provably current snapshot. A
//     failed migration keeps its copy because it may be the only recovery point.
//   - A history reset writes backups/focusd-<id>.db. Only snapshots referenced
//     by committed reset receipts count toward the resetBackupLimit. An
//     interrupted attempt cannot evict an earlier recovery point.
const resetBackupLimit = 2

// promoteMigrationBackup keeps the verified pre-change snapshot and replaces
// only snapshots compatible with its rollback target.
func promoteMigrationBackup(keep string) error {
	if keep == "" {
		return nil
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
	paths, err := listBackupFiles(dbPath + ".*" + migrationBackupSuffix)
	if err != nil || !slices.Contains(paths, keep) {
		return err
	}
	preChange, err := backupNeedsMigration(keep)
	if err != nil || !preChange {
		return err
	}
	target, err := readRollbackSchema(keep)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if path == keep {
			continue
		}
		other, err := readRollbackSchema(path)
		if err != nil || other.version != target.version || !slices.Equal(other.objects, target.objects) {
			continue
		}
		if err := removeBackup(path); err != nil {
			return err
		}
	}
	return nil
}

type rollbackSchema struct {
	version sql.NullString
	objects []struct{ kind, name, definition string }
}

// Exact schema definitions are a conservative compatibility check. In
// particular, a snapshot taken between the v3 identity rebuild and the v4
// checkpoint migration cannot substitute for the original legacy tables.
func readRollbackSchema(path string) (rollbackSchema, error) {
	var schema rollbackSchema
	backup, err := sql.Open("sqlite", readOnlyURI(path))
	if err != nil {
		return schema, err
	}
	defer backup.Close()

	err = backup.QueryRow(`SELECT value FROM config WHERE key = ?`, schemaVersionKey).Scan(&schema.version)
	if err != nil && err != sql.ErrNoRows {
		return schema, err
	}
	rows, err := backup.Query(`SELECT type, name, sql FROM sqlite_schema
		WHERE name NOT GLOB 'sqlite_*' AND sql IS NOT NULL ORDER BY type, name`)
	if err != nil {
		return schema, err
	}
	defer rows.Close()
	for rows.Next() {
		var object struct{ kind, name, definition string }
		if err := rows.Scan(&object.kind, &object.name, &object.definition); err != nil {
			return schema, err
		}
		schema.objects = append(schema.objects, object)
	}
	return schema, rows.Err()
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
