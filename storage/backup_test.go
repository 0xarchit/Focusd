package storage

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeBackupFixture(t *testing.T, path string, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("stale backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func migrationBackups(dir string) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, "focusd", "focusd.db.*pre-v3"))
	return matches
}

// TestMigrateSuccessPrunesOlderBackups pins the success path: once a migration
// commits, only its verified backup survives; the copies from earlier
// attempts are deleted.
func TestMigrateSuccessPrunesOlderBackups(t *testing.T) {
	dir := setupStorageEnv(t)
	createLegacySchema(t)
	seedLegacyRows(t)

	now := time.Now()
	var stale []string
	for i := 0; i < 3; i++ {
		path := filepath.Join(dir, "focusd", fmt.Sprintf("focusd.db.%032x.pre-v3", i+1))
		writeBackupFixture(t, path, now.Add(-time.Duration(i+1)*time.Hour))
		stale = append(stale, path)
	}

	if err := Migrate(); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	matches := migrationBackups(dir)
	if len(matches) != 1 {
		t.Fatalf("migration backups after success = %v; want exactly one", matches)
	}
	for _, old := range stale {
		if _, err := os.Stat(old); !os.IsNotExist(err) {
			t.Errorf("stale backup %s survived a successful migration", old)
		}
	}
	content, err := os.ReadFile(matches[0])
	if err != nil || !bytes.HasPrefix(content, []byte("SQLite format 3\x00")) {
		t.Fatalf("kept backup is not a database: %v", err)
	}
	check, err := sql.Open("sqlite", matches[0])
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var result string
	if err := check.QueryRow(`PRAGMA integrity_check`).Scan(&result); err != nil || result != "ok" {
		t.Errorf("kept backup integrity = %q, %v; want ok", result, err)
	}
}

// TestMigrateFailurePreservesBackups pins the failure path: a migration that
// aborts must keep every backup, including its own, because one of them may be
// the only recovery copy.
func TestMigrateFailurePreservesBackups(t *testing.T) {
	dir := setupStorageEnv(t)
	createLegacySchema(t)
	seedLegacyRows(t)
	stale := filepath.Join(dir, "focusd", "focusd.db."+strings.Repeat("a", 32)+".pre-v3")
	writeBackupFixture(t, stale, time.Now().Add(-time.Hour))
	// The rebuild creates apps_daily_v3; a view with that name makes it fail
	// after the backup has been written.
	if _, err := db.Exec(`CREATE VIEW apps_daily_v3 AS SELECT 1 AS x`); err != nil {
		t.Fatal(err)
	}

	err := Migrate()
	if err == nil {
		t.Fatal("migration unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "backup kept at") {
		t.Errorf("failure %q does not tell the user where the backup is", err)
	}

	matches := migrationBackups(dir)
	if len(matches) != 2 {
		t.Fatalf("backups after a failed migration = %v; want the pre-existing copy and the new one", matches)
	}
	if _, statErr := os.Stat(stale); statErr != nil {
		t.Errorf("pre-existing backup was removed by a failed migration: %v", statErr)
	}
	for _, match := range matches {
		if info, statErr := os.Stat(match); statErr != nil || info.Size() == 0 {
			t.Errorf("backup %s is missing or empty", match)
		}
	}
}

// TestMigrationBackupPromotionRequiresPreChangeCopy pins both guards around
// migration backup cleanup: a snapshot that already has the current schema is
// never allowed to promote itself and delete an older legacy copy, and a no-op
// process releases its own snapshot only when that snapshot is provably
// current - never a pre-migration copy.
func TestMigrationBackupPromotionRequiresPreChangeCopy(t *testing.T) {
	dir := setupStorageEnv(t)

	legacy := filepath.Join(dir, "focusd", "focusd.db."+strings.Repeat("c", 32)+".pre-v3")
	raw, err := sql.Open("sqlite", legacy)
	if err != nil {
		t.Fatalf("failed to create the legacy copy: %v", err)
	}
	if _, err := raw.Exec(`
		CREATE TABLE apps_daily (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			date TEXT NOT NULL,
			app_name TEXT NOT NULL,
			exe_name TEXT NOT NULL,
			total_duration_secs INTEGER DEFAULT 0,
			open_count INTEGER DEFAULT 0,
			UNIQUE(date, exe_name)
		)
	`); err != nil {
		raw.Close()
		t.Fatalf("failed to shape the legacy copy: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("failed to close the legacy copy: %v", err)
	}

	current, err := backupDatabaseFile()
	if err != nil {
		t.Fatalf("failed to snapshot the current database: %v", err)
	}
	if current == "" {
		t.Fatal("no snapshot of the current database was produced")
	}

	if err := promoteMigrationBackup(current); err != nil {
		t.Fatalf("promoteMigrationBackup failed: %v", err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Errorf("a current-schema snapshot pruned the legacy recovery copy: %v", err)
	}

	if err := releaseNoOpSnapshot(legacy); err != nil {
		t.Fatalf("releaseNoOpSnapshot failed on a pre-change copy: %v", err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Errorf("a pre-change snapshot was released: %v", err)
	}

	if err := releaseNoOpSnapshot(current); err != nil {
		t.Fatalf("releaseNoOpSnapshot failed: %v", err)
	}
	if _, err := os.Stat(current); !os.IsNotExist(err) {
		t.Errorf("the current-schema snapshot was not released: %v", err)
	}
}

// TestMigrateWithoutNewBackupKeepsExistingCopy pins that pruning never runs
// without a newer verified copy: a no-op migration leaves the only backup
// alone.
func TestMigrateWithoutNewBackupKeepsExistingCopy(t *testing.T) {
	dir := setupStorageEnv(t)
	only := filepath.Join(dir, "focusd", "focusd.db."+strings.Repeat("b", 32)+".pre-v3")
	writeBackupFixture(t, only, time.Now().Add(-time.Hour))

	if err := Migrate(); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}
	if _, err := os.Stat(only); err != nil {
		t.Fatalf("the only backup was deleted without a newer verified copy: %v", err)
	}
}

// TestResetBackupsAreCapped pins that backups/ is bounded: repeated history
// resets keep at most resetBackupLimit files and never the one just written.
func TestResetBackupsAreCapped(t *testing.T) {
	setupStorageEnv(t)

	var paths []string
	for i := 0; i < resetBackupLimit+3; i++ {
		result, err := ResetTrackingData(fmt.Sprintf("reset-%d", i), true)
		if err != nil {
			t.Fatalf("backup %d failed: %v", i, err)
		}
		paths = append(paths, result.BackupPath)
	}

	matches, err := filepath.Glob(filepath.Join(os.Getenv("APPDATA"), "focusd", "backups", "focusd-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != resetBackupLimit {
		t.Errorf("reset backups = %d (%v); want %d", len(matches), matches, resetBackupLimit)
	}
	if _, err := os.Stat(paths[len(paths)-1]); err != nil {
		t.Errorf("the newest reset backup was pruned: %v", err)
	}
}

// TestRetainedBackupCount pins that the status count sees both kinds of backup
// that automatic retention never touches.
func TestRetainedBackupCount(t *testing.T) {
	dir := setupStorageEnv(t)
	now := time.Now()
	writeBackupFixture(t, filepath.Join(dir, "focusd", "focusd.db."+strings.Repeat("a", 32)+".pre-v3"), now)
	writeBackupFixture(t, filepath.Join(dir, "focusd", "backups", "focusd-"+strings.Repeat("b", 32)+".db"), now)

	count, err := RetainedBackupCount()
	if err != nil {
		t.Fatalf("RetainedBackupCount failed: %v", err)
	}
	if count != 2 {
		t.Errorf("RetainedBackupCount = %d; want 2", count)
	}
}

// TestBackupPruneAlwaysKeepsVerifiedCopy pins that the copy just verified wins
// over timestamp ordering: even with the oldest mtime it is kept, together
// with the newest other copy.
func TestBackupPruneAlwaysKeepsVerifiedCopy(t *testing.T) {
	dir := setupStorageEnv(t)
	backupDir := filepath.Join(dir, "focusd", "backups")
	now := time.Now()
	keep := filepath.Join(backupDir, "focusd-keep.db")
	old := filepath.Join(backupDir, "focusd-old.db")
	newest := filepath.Join(backupDir, "focusd-newest.db")
	writeBackupFixture(t, keep, now.Add(-3*time.Hour))
	writeBackupFixture(t, old, now.Add(-2*time.Hour))
	writeBackupFixture(t, newest, now.Add(-time.Hour))

	if err := pruneBackupFiles(filepath.Join(backupDir, "focusd-*.db"), keep, resetBackupLimit); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("verified copy was pruned: %v", err)
	}
	if _, err := os.Stat(newest); err != nil {
		t.Errorf("newest other copy was pruned: %v", err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("oldest copy survived the cap: %v", err)
	}
}

func TestResetBackupsPruneInBracketedProfileAndIgnoreStagedSnapshot(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "User[1]")
	t.Setenv("APPDATA", profile)
	Close()
	t.Cleanup(func() { _ = Close() })
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	var oldest string
	for i := 0; i < resetBackupLimit; i++ {
		result, err := ResetTrackingData(fmt.Sprintf("reset-%d", i), true)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			oldest = result.BackupPath
			past := time.Now().Add(-time.Hour)
			if err := os.Chtimes(oldest, past, past); err != nil {
				t.Fatal(err)
			}
		}
	}
	stage := filepath.Join(filepath.Dir(oldest), ".focusd-snapshot-123.tmp")
	writeBackupFixture(t, stage, time.Now())
	if count, err := RetainedBackupCount(); err != nil || count != resetBackupLimit {
		t.Fatalf("backup count before prune = %d, %v", count, err)
	}
	latest, err := ResetTrackingData("final-reset", true)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := RetainedBackupCount(); err != nil || count != resetBackupLimit {
		t.Fatalf("backup count after prune = %d, %v", count, err)
	}
	for _, removed := range []string{oldest, stage} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed: %v", removed, err)
		}
	}
	backup, err := sql.Open("sqlite", readOnlyURI(latest.BackupPath))
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var integrity string
	if err := backup.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("published backup integrity = %q, %v", integrity, err)
	}
}

func TestFailedResetsKeepEarlierCommittedBackups(t *testing.T) {
	setupStorageEnv(t)
	var backups []string
	for i := range resetBackupLimit {
		result, err := ResetTrackingData(fmt.Sprintf("committed-%d", i), true)
		if err != nil {
			t.Fatal(err)
		}
		backups = append(backups, result.BackupPath)
	}
	sample := checkpointSession("retained-data", time.Now().Add(-time.Minute).Truncate(time.Second))
	sample.Generation = resetBackupLimit
	if err := WriteCheckpoint([]*Session{sample}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER fail_wipe BEFORE DELETE ON sessions
		BEGIN SELECT RAISE(ABORT, 'wipe failure'); END`); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := ResetTrackingData(fmt.Sprintf("failed-%d", i), true); err == nil {
			t.Fatal("wipe unexpectedly committed")
		}
	}
	for _, path := range backups {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("earlier recovery file %s was lost: %v", path, err)
		}
	}
	if count, err := RetainedBackupCount(); err != nil || count != resetBackupLimit {
		t.Fatalf("backup count after failed resets = %d, %v", count, err)
	}

	// A verified snapshot can also be left behind by an interruption before
	// the wipe commits. It must not displace the earlier committed recovery copy.
	if _, err := db.Exec(`DROP TRIGGER fail_wipe`); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(backups[0], old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := BackupTrackingDatabase(); err != nil {
		t.Fatal(err)
	}
	if _, err := ResetTrackingData("next-committed", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(backups[1]); err != nil {
		t.Fatalf("uncommitted snapshot displaced a committed backup: %v", err)
	}
	if _, err := os.Stat(backups[0]); !os.IsNotExist(err) {
		t.Fatalf("oldest committed copy should be rotated: %v", err)
	}
}
