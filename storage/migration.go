package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// schemaVersion is the current data layout. A fresh database is created at this
// version directly; an older one is migrated.
const schemaVersion = 4

const schemaVersionKey = "schema_version"

// migrationBackups keeps every pre-migration copy rather than overwriting one
// name, so a botched migration can still be recovered after a second attempt.
const migrationBackupSuffix = ".pre-v3"

// migrationRunner is the statement interface the migration uses. The migration
// runs on a *sql.Conn that holds an explicit write transaction; *sql.Tx and
// *sql.DB satisfy the same interface, which keeps the steps testable.
type migrationRunner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// checkpointColumns are the session columns added by the v4 layout.
var checkpointColumns = []struct{ name, definition string }{
	{"session_id", `TEXT NOT NULL DEFAULT ''`},
	{"slice_id", `TEXT NOT NULL DEFAULT ''`},
	{"site_name", `TEXT NOT NULL DEFAULT ''`},
	{"site_known", `INTEGER NOT NULL DEFAULT 0`},
	{"generation", `INTEGER NOT NULL DEFAULT 0`},
}

// currentSchemaVersion reads the stored version, treating an absent key as a
// legacy database.
func currentSchemaVersion() (int, error) {
	return schemaVersionOn(context.Background(), db)
}

func schemaVersionOn(ctx context.Context, q migrationRunner) (int, error) {
	var value string
	err := q.QueryRowContext(ctx, `SELECT value FROM config WHERE key = ?`, schemaVersionKey).Scan(&value)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	v, err := strconv.Atoi(value)
	if err != nil {
		return 0, nil
	}
	return v, nil
}

// tableShape is a table's columns as reported by PRAGMA table_info. exists is
// false for a missing table, which is how a fresh database looks before
// createSchema runs.
type tableShape struct {
	exists  bool
	columns map[string]bool
}

func (s tableShape) has(column string) bool {
	return s.columns[strings.ToLower(column)]
}

func inspectTable(ctx context.Context, q migrationRunner, table string) (tableShape, error) {
	shape := tableShape{columns: make(map[string]bool)}
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return shape, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid          int
			name         string
			columnType   string
			notNull      int
			defaultValue sql.NullString
			primaryKey   int
		)
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return shape, err
		}
		shape.exists = true
		shape.columns[strings.ToLower(name)] = true
	}
	return shape, rows.Err()
}

// migrationNeeds is what the legacy conversion still has to do. It is derived
// from the shape of every affected table, never from row counts or the stored
// version: an empty v2 database still needs its tables rebuilt, and a v1.0.x
// database has no browsing_daily at all because createSchema already created
// the current one before Migrate runs.
type migrationNeeds struct {
	v3Rebuild  bool
	checkpoint bool
}

func (n migrationNeeds) any() bool {
	return n.v3Rebuild || n.checkpoint
}

func inspectMigration(ctx context.Context, q migrationRunner) (migrationNeeds, error) {
	apps, err := inspectTable(ctx, q, "apps_daily")
	if err != nil {
		return migrationNeeds{}, err
	}
	browsing, err := inspectTable(ctx, q, "browsing_daily")
	if err != nil {
		return migrationNeeds{}, err
	}
	sessions, err := inspectTable(ctx, q, "sessions")
	if err != nil {
		return migrationNeeds{}, err
	}
	active, err := inspectTable(ctx, q, "active_session")
	if err != nil {
		return migrationNeeds{}, err
	}

	needs := migrationNeeds{
		v3Rebuild: (apps.exists && !apps.has("app_id")) ||
			(browsing.exists && browsing.has("domain_or_title") && !browsing.has("site_name")) ||
			(sessions.exists && (!sessions.has("exe_path") || !sessions.has("app_id"))) ||
			(active.exists && (!active.has("exe_path") || !active.has("app_id"))),
	}
	for _, column := range checkpointColumns {
		if sessions.exists && !sessions.has(column.name) {
			needs.checkpoint = true
		}
		if active.exists && !active.has(column.name) {
			needs.checkpoint = true
		}
	}
	return needs, nil
}

// backupDatabaseFile copies focusd.db aside. The copy must succeed, otherwise
// the migration refuses to run: this is the user's only copy of their history.
func backupDatabaseFile() (string, error) {
	dbPath, err := GetDBPath()
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			// Nothing to back up on a fresh install.
			return "", nil
		}
		return "", err
	}

	id, err := backupID()
	if err != nil {
		return "", err
	}
	// Snapshot creation shares the prune lock, so a concurrent prune cannot
	// delete this copy while it is being written and verified.
	lock, err := lockBackupPrune(dbPath)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	return snapshotDatabase(dbPath + "." + id + migrationBackupSuffix)
}

func backupID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

// BackupTrackingDatabase returns a verified snapshot before a history reset.
func BackupTrackingDatabase() (string, error) {
	dir, err := getDataDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "backups")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	id, err := backupID()
	if err != nil {
		return "", err
	}
	dbPath, err := GetDBPath()
	if err != nil {
		return "", err
	}
	// Hold the prune lock while the snapshot is written and verified; it is
	// released before pruning, which takes the same lock itself.
	lock, err := lockBackupPrune(dbPath)
	if err != nil {
		return "", err
	}
	path, snapErr := snapshotDatabase(filepath.Join(dir, "focusd-"+id+".db"))
	lock.Close()
	if snapErr != nil {
		return "", snapErr
	}
	if err := pruneResetBackups(path); err != nil {
		log.Printf("WARN: could not prune older reset backups: %v", err)
	}
	return path, nil
}

// snapshotDatabase is called under the backup lock. Only a synchronized and
// validated snapshot is published under a name eligible for backup retention.
func snapshotDatabase(dest string) (string, error) {
	const stagePattern = ".focusd-snapshot-*.tmp"
	dir := filepath.Dir(dest)
	abandoned, err := listBackupsNewestFirst(filepath.Join(dir, stagePattern), "")
	if err != nil {
		return "", err
	}
	for _, path := range abandoned {
		if err := removeBackup(path); err != nil {
			log.Printf("WARN: could not remove abandoned database snapshot: %v", err)
		}
	}

	stageFile, err := os.CreateTemp(dir, stagePattern)
	if err != nil {
		return "", err
	}
	stage := stageFile.Name()
	defer removeBackup(stage)
	if err := stageFile.Close(); err != nil {
		return "", err
	}
	if _, err := db.Exec(`VACUUM INTO ?`, stage); err != nil {
		return "", fmt.Errorf("database snapshot: %w", err)
	}
	f, err := os.OpenFile(stage, os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	syncErr := f.Sync()
	if err := errors.Join(syncErr, f.Close()); err != nil {
		return "", err
	}
	backup, err := sql.Open("sqlite", readOnlyURI(stage))
	if err != nil {
		return "", err
	}
	var check string
	err = backup.QueryRow(`PRAGMA integrity_check`).Scan(&check)
	if err := errors.Join(err, backup.Close()); err != nil {
		return "", err
	}
	if check != "ok" {
		return "", fmt.Errorf("backup integrity check: %s", check)
	}
	if err := os.Rename(stage, dest); err != nil {
		return "", fmt.Errorf("publish database snapshot: %w", err)
	}
	return dest, nil
}

// readOnlyURI renders path as a file: URI that opens the database read-only.
// A Windows path needs forward slashes and a leading slash before the drive
// letter to be parsed as an absolute path.
func readOnlyURI(path string) string {
	slashPath := filepath.ToSlash(path)
	if len(slashPath) >= 2 && slashPath[1] == ':' {
		slashPath = "/" + slashPath
	}
	return (&url.URL{Scheme: "file", Path: slashPath, RawQuery: "mode=ro"}).String()
}

// backupNeedsMigration reports whether the database at path still needs any
// schema migration. It gates every cleanup decision: only a copy that predates
// the change is a recovery point, so a copy that already has the current
// schema may never displace an older one, and releasing a copy is only safe
// when this check proves it holds nothing the live database does not.
func backupNeedsMigration(path string) (bool, error) {
	backup, err := sql.Open("sqlite", readOnlyURI(path))
	if err != nil {
		return false, err
	}
	defer backup.Close()

	needs, err := inspectMigration(context.Background(), backup)
	if err != nil {
		return false, err
	}
	return needs.any(), nil
}

// copyFile copies srcPath to destPath, creating the destination exclusively so
// a partial copy can never be mistaken for a good backup.
func copyFile(srcPath, destPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		os.Remove(destPath)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(destPath)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(destPath)
		return err
	}
	return nil
}

// copyFileIfExists is copyFile for sidecar files (the WAL): a missing source is
// fine, anything else is an error.
func copyFileIfExists(srcPath, destPath string) error {
	if _, err := os.Stat(srcPath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return copyFile(srcPath, destPath)
}

// beginImmediate starts a write transaction, retrying while another process
// holds the lock. busy_timeout bounds a single wait; the retry budget covers a
// slow migration in the other process.
func beginImmediate(ctx context.Context, conn *sql.Conn) error {
	return withBusyRetry(func() error {
		_, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`)
		return err
	})
}

// Migrate brings the schema up to the current version. It is called during
// startup, before any tracking work begins.
//
// The migration runs inside one BEGIN IMMEDIATE transaction: the write lock is
// taken before the schema is inspected, so two processes starting together
// serialise - the second one waits, then sees the finished schema and does
// nothing instead of rebuilding the tables a second time.
func Migrate() error {
	ctx := context.Background()

	// This check only decides whether a backup is needed. The decision that
	// matters is taken again under the lock below.
	needs, err := inspectMigration(ctx, db)
	if err != nil {
		return fmt.Errorf("inspect schema shape: %w", err)
	}

	var backupPath string
	if needs.any() {
		backupPath, err = backupDatabaseFile()
		if err != nil {
			return fmt.Errorf("refusing to migrate without a database backup: %w", err)
		}
		if backupPath != "" {
			log.Printf("INFO: database backed up to %s before migration", backupPath)
		}
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := beginImmediate(ctx, conn); err != nil {
		return fmt.Errorf("lock database for migration: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	version, err := schemaVersionOn(ctx, conn)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}

	needs, err = inspectMigration(ctx, conn)
	if err != nil {
		return fmt.Errorf("inspect schema shape: %w", err)
	}

	changed := false
	if needs.v3Rebuild {
		if err := runV3Migration(ctx, conn); err != nil {
			return fmt.Errorf("migration to v3 failed, backup kept at %s: %w", backupPath, err)
		}
		version = 3
		changed = true
	}

	checkpointChanged, err := migrateCheckpointSchema(ctx, conn, version)
	if err != nil {
		return err
	}
	changed = changed || checkpointChanged

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	committed = true

	if changed {
		log.Printf("INFO: migrated database to schema v%d (backup: %s)", schemaVersion, backupPath)
	}

	// Only a run that actually changed the schema may promote its snapshot to
	// be the single recovery point; older attempts are superseded. A run that
	// found the work already done must never prune: its snapshot may already
	// have the new schema, and the copy it would delete is the only
	// pre-migration recovery point. A failure above returns before this point
	// and keeps every backup.
	if backupPath != "" {
		if changed {
			if err := promoteMigrationBackup(backupPath); err != nil {
				log.Printf("WARN: could not prune older migration backups: %v", err)
			}
		} else if err := releaseNoOpSnapshot(backupPath); err != nil {
			log.Printf("WARN: could not release the unused migration snapshot: %v", err)
		}
	}
	return nil
}

// migrateCheckpointSchema adds the v4 session columns. changed reports whether
// this call really altered the schema: the caller only treats the run's backup
// as a recovery point when this run is the one that changed something. The
// version stamp and the index alone are not schema changes.
func migrateCheckpointSchema(ctx context.Context, q migrationRunner, version int) (changed bool, err error) {
	for _, table := range []string{"sessions", "active_session"} {
		shape, inspectErr := inspectTable(ctx, q, table)
		if inspectErr != nil {
			return false, inspectErr
		}
		if !shape.exists {
			continue
		}
		for _, column := range checkpointColumns {
			if shape.has(column.name) {
				continue
			}
			if _, execErr := q.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+column.name+` `+column.definition); execErr != nil {
				return false, execErr
			}
			changed = true
		}
	}
	if _, err := q.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_session_slice ON sessions(slice_id) WHERE slice_id <> ''`); err != nil {
		return false, err
	}
	if version <= schemaVersion {
		if _, err := q.ExecContext(ctx, `INSERT INTO config(key, value, updated_at) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, schemaVersionKey, strconv.Itoa(schemaVersion), time.Now().Unix()); err != nil {
			return false, err
		}
	}
	return changed, nil
}

func setSchemaVersion(v int) error {
	return SetConfig(schemaVersionKey, strconv.Itoa(v))
}

// runV3Migration performs the conversion. SQLite cannot alter a UNIQUE
// constraint, so the affected tables are rebuilt; every step inspects its own
// table first, because a v1.0.x database may already have a current
// browsing_daily (created by createSchema) and a v3 database may already have
// the app identity columns.
func runV3Migration(ctx context.Context, q migrationRunner) error {
	steps := []struct {
		name string
		run  func(context.Context, migrationRunner) error
	}{
		{"apps_daily", migrateAppsDaily},
		{"browsing_daily", migrateBrowsingDaily},
		{"sessions", migrateSessions},
		{"active_session", migrateActiveSession},
	}

	for _, step := range steps {
		if err := step.run(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", step.name, err)
		}
	}
	return nil
}

// legacyAppIDExpr reproduces legacyAppIDFor exactly. A divergence here puts the
// same app under two keys and double-counts transition-day totals.
//
// rtrim(x, '.exe') is not usable: it strips any trailing characters from that
// set, so "firefox.exe" would become "firefo".
const legacyAppIDExpr = `CASE WHEN lower(%s) LIKE '%%.exe' ` +
	`THEN substr(lower(%s), 1, length(lower(%s)) - 4) ELSE lower(%s) END || '|legacy'`

// migrateAppsDaily rebuilds the table keyed by app identity. GROUP BY is
// required twice over: the old UNIQUE(date, exe_name) was case sensitive, so
// case-variant rows would otherwise abort the insert; and "chrome" plus
// "chrome.exe" collapse to one app id, so grouping them apart would collide on
// UNIQUE(date, app_id) and roll the whole migration back.
func migrateAppsDaily(ctx context.Context, q migrationRunner) error {
	shape, err := inspectTable(ctx, q, "apps_daily")
	if err != nil {
		return err
	}
	if !shape.exists || shape.has("app_id") {
		return nil
	}

	if _, err := q.ExecContext(ctx, `
		CREATE TABLE apps_daily_v3 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			date TEXT NOT NULL,
			app_name TEXT NOT NULL,
			exe_name TEXT NOT NULL,
			exe_path TEXT,
			app_id TEXT,
			total_duration_secs INTEGER DEFAULT 0,
			open_count INTEGER DEFAULT 0,
			UNIQUE(date, app_id)
		)
	`); err != nil {
		return err
	}

	appIDExpr := fmt.Sprintf(legacyAppIDExpr, "exe_name", "exe_name", "exe_name", "exe_name")
	if _, err := q.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO apps_daily_v3 (date, app_name, exe_name, app_id, total_duration_secs, open_count)
		SELECT date,
		       MIN(app_name),
		       MIN(exe_name),
		       %s,
		       SUM(total_duration_secs),
		       SUM(open_count)
		FROM apps_daily
		GROUP BY date, %s
	`, appIDExpr, appIDExpr)); err != nil {
		return err
	}

	if _, err := q.ExecContext(ctx, `DROP TABLE apps_daily`); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `ALTER TABLE apps_daily_v3 RENAME TO apps_daily`); err != nil {
		return err
	}
	// The old explicit date index duplicated the one the UNIQUE constraint
	// already creates.
	_, err = q.ExecContext(ctx, `DROP INDEX IF EXISTS idx_apps_daily_date`)
	return err
}

// migrateBrowsingDaily rebuilds the site table keyed by app and site. The v2
// table never recorded an executable, so migrated rows get a generic browser
// key rather than being attributed to an install.
//
// Only a table with the legacy domain_or_title column is rebuilt. A v1.0.x
// database had no browsing table at all: createSchema creates the current one
// before Migrate runs, and selecting domain_or_title from it used to abort
// every upgrade.
func migrateBrowsingDaily(ctx context.Context, q migrationRunner) error {
	shape, err := inspectTable(ctx, q, "browsing_daily")
	if err != nil {
		return err
	}
	if !shape.exists || !shape.has("domain_or_title") {
		return nil
	}

	if _, err := q.ExecContext(ctx, `
		CREATE TABLE browsing_daily_v3 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			date TEXT NOT NULL,
			app_id TEXT,
			site_name TEXT NOT NULL,
			total_duration_secs INTEGER DEFAULT 0,
			open_count INTEGER DEFAULT 0,
			UNIQUE(date, app_id, site_name)
		)
	`); err != nil {
		return err
	}

	if _, err := q.ExecContext(ctx, `
		INSERT INTO browsing_daily_v3 (date, app_id, site_name, total_duration_secs, open_count)
		SELECT date, 'browser|legacy', domain_or_title, SUM(total_duration_secs), SUM(open_count)
		FROM browsing_daily
		GROUP BY date, domain_or_title
	`); err != nil {
		return err
	}

	if _, err := q.ExecContext(ctx, `DROP TABLE browsing_daily`); err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `ALTER TABLE browsing_daily_v3 RENAME TO browsing_daily`)
	return err
}

// migrateSessions adds the app identity columns and backfills them. Each
// column is added only when missing: createSchema may already have created a
// current sessions table on a database whose other tables are old.
func migrateSessions(ctx context.Context, q migrationRunner) error {
	shape, err := inspectTable(ctx, q, "sessions")
	if err != nil {
		return err
	}
	if !shape.exists {
		return nil
	}

	if !shape.has("exe_path") {
		if _, err := q.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN exe_path TEXT`); err != nil {
			return err
		}
	}
	if shape.has("app_id") {
		return nil
	}
	if _, err := q.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN app_id TEXT`); err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `
		UPDATE sessions SET app_id = CASE WHEN lower(exe_name) LIKE '%.exe'
		                                   THEN substr(lower(exe_name), 1, length(lower(exe_name)) - 4)
		                                   ELSE lower(exe_name) END || '|legacy'
		WHERE app_id IS NULL
	`)
	return err
}

func migrateActiveSession(ctx context.Context, q migrationRunner) error {
	shape, err := inspectTable(ctx, q, "active_session")
	if err != nil {
		return err
	}
	if !shape.exists {
		return nil
	}

	if !shape.has("exe_path") {
		if _, err := q.ExecContext(ctx, `ALTER TABLE active_session ADD COLUMN exe_path TEXT`); err != nil {
			return err
		}
	}
	if shape.has("app_id") {
		return nil
	}
	if _, err := q.ExecContext(ctx, `ALTER TABLE active_session ADD COLUMN app_id TEXT`); err != nil {
		return err
	}

	if _, err := q.ExecContext(ctx, `
		UPDATE active_session SET app_id = CASE WHEN lower(exe_name) LIKE '%.exe'
		                                         THEN substr(lower(exe_name), 1, length(lower(exe_name)) - 4)
		                                         ELSE lower(exe_name) END || '|legacy'
		WHERE app_id IS NULL AND exe_name IS NOT NULL AND exe_name != ''
	`); err != nil {
		return err
	}

	_, err = q.ExecContext(ctx, `DELETE FROM active_session WHERE app_id IS NULL`)
	return err
}
