package storage

import (
	"context"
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

func backupDatabaseFile() (string, error) {
	path, err := GetDBPath()
	if err != nil {
		return "", err
	}
	lock, err := lockBackupPrune(path)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	return snapshotBeforeMigration(path)
}

func migrationBackups(dir string) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, "focusd", "focusd.db.*pre-v3"))
	return matches
}

func TestMigrateKeepsSameSchemaBackupWithDifferentHistory(t *testing.T) {
	dir := setupStorageEnv(t)
	createLegacySchema(t)
	seedLegacyRows(t)

	earlier, err := backupDatabaseFile()
	if err != nil {
		t.Fatal(err)
	}
	// A retry can start with the same schema and different history, such as
	// when the live database has been restored from another copy.
	if _, err := db.Exec(`DELETE FROM browsing_daily WHERE domain_or_title = 'GitHub'`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(); err != nil {
		t.Fatal(err)
	}
	if paths := migrationBackups(dir); len(paths) != 2 {
		t.Fatalf("expected both migration snapshots, got %v", paths)
	}
	if _, err := os.Stat(earlier); err != nil {
		t.Fatal(err)
	}
	backup, err := sql.Open("sqlite", readOnlyURI(earlier))
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var count int
	err = backup.QueryRow(`SELECT COUNT(*) FROM browsing_daily WHERE domain_or_title = 'GitHub'`).Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("the earlier copy lost unique history: count = %d, err = %v", count, err)
	}
}

func TestMigrateFromV3KeepsLegacyRollbackCopy(t *testing.T) {
	dir := setupStorageEnv(t)
	createLegacySchema(t)
	seedLegacyRows(t)
	legacy, err := backupDatabaseFile()
	if err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(filepath.Dir(legacy), "focusd.db.unreadable.pre-v3")
	writeBackupFixture(t, unreadable, time.Now())

	// The previous release could commit v3 and fail in a separate v4
	// transaction. Preserve its original rollback copy when retrying v4.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := runV3Migration(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := setSchemaVersion(3); err != nil {
		t.Fatal(err)
	}

	if err := Migrate(); err != nil {
		t.Fatal(err)
	}
	matches := migrationBackups(dir)
	if len(matches) != 3 {
		t.Fatalf("want legacy, pre-v4, and unreadable backups, got %v", matches)
	}
	if _, err := os.Stat(unreadable); err != nil {
		t.Fatalf("unreadable backup disappeared: %v", err)
	}
	backup, err := sql.Open("sqlite", readOnlyURI(legacy))
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var count int
	err = backup.QueryRow(`SELECT COUNT(*) FROM browsing_daily WHERE domain_or_title <> ''`).Scan(&count)
	if err != nil || count == 0 {
		t.Fatalf("legacy browsing history = %d, %v", count, err)
	}
	for _, path := range matches {
		if path == legacy || path == unreadable {
			continue
		}
		preV4, err := sql.Open("sqlite", readOnlyURI(path))
		if err != nil {
			t.Fatal(err)
		}
		defer preV4.Close()
		version, err := schemaVersionOn(context.Background(), preV4)
		if err != nil || version != 3 {
			t.Fatalf("pre-v4 backup version = %d, %v; want 3", version, err)
		}
		sessions, err := inspectTable(context.Background(), preV4, "sessions")
		if err != nil || !sessions.has("app_id") || sessions.has("session_id") {
			t.Fatalf("pre-v4 backup has unexpected sessions schema: %v, %v", sessions, err)
		}
	}
	if version, err := currentSchemaVersion(); err != nil || version != schemaVersion {
		t.Fatalf("live schema version = %d, %v; want %d", version, err, schemaVersion)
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

// A no-op migration leaves existing recovery copies available.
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

func TestRepeatedWipesKeepEveryRecoveryCopy(t *testing.T) {
	setupStorageEnv(t)
	start := time.Date(2026, time.June, 26, 12, 0, 0, 0, time.Local)
	var generation uint64
	for i := range 3 {
		sample := checkpointSession(fmt.Sprintf("history-%d", i), start)
		sample.Generation = generation
		if err := WriteCheckpoint([]*Session{sample}, nil); err != nil {
			t.Fatal(err)
		}
		result, err := ResetTrackingData(fmt.Sprintf("wipe-%d", i), true)
		if err != nil {
			t.Fatal(err)
		}
		generation = result.Generation
	}
	for i := range 3 {
		receipt, found, err := GetResetResult(fmt.Sprintf("wipe-%d", i))
		if err != nil || !found {
			t.Fatalf("receipt for wipe %d: found=%v, err=%v", i, found, err)
		}
		backup, err := sql.Open("sqlite", readOnlyURI(receipt.BackupPath))
		if err != nil {
			t.Fatal(err)
		}
		var id string
		err = backup.QueryRow(`SELECT session_id FROM sessions`).Scan(&id)
		backup.Close()
		if err != nil || id != fmt.Sprintf("history-%d", i) {
			t.Fatalf("history in backup for wipe %d = %q, %v", i, id, err)
		}
	}
}

func TestResetBackupsInBracketedProfileCleanAbandonedStaging(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "User[1]")
	t.Setenv("APPDATA", profile)
	Close()
	t.Cleanup(func() { _ = Close() })
	if err := Init(); err != nil {
		t.Fatal(err)
	}
	first, err := ResetTrackingData("first-reset", true)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(filepath.Dir(first.BackupPath), ".focusd-snapshot-123.tmp")
	writeBackupFixture(t, stage, time.Now())
	if count, err := RetainedBackupCount(); err != nil || count != 1 {
		t.Fatalf("backup count before reset = %d, %v", count, err)
	}
	latest, err := ResetTrackingData("final-reset", true)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := RetainedBackupCount(); err != nil || count != 2 {
		t.Fatalf("backup count after reset = %d, %v", count, err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Errorf("abandoned staging file was left behind: %v", err)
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
	for i := range 2 {
		result, err := ResetTrackingData(fmt.Sprintf("committed-%d", i), true)
		if err != nil {
			t.Fatal(err)
		}
		backups = append(backups, result.BackupPath)
	}
	sample := checkpointSession("retained-data", time.Now().Add(-time.Minute).Truncate(time.Second))
	sample.Generation = uint64(len(backups))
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
	if count, err := RetainedBackupCount(); err != nil || count != len(backups) {
		t.Fatalf("backup count after failed resets = %d, %v", count, err)
	}

}
