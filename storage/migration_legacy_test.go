package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// seedLegacyDatabaseFile installs a real historical schema at the path Init
// opens and returns a connection for seeding rows. Nothing here calls Init:
// the upgrade has to run through the actual startup path (createSchema over an
// old database, then Migrate), which is exactly where a v1.0.x database used
// to break.
func seedLegacyDatabaseFile(t *testing.T, fixture string) *sql.DB {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	Close()

	if err := os.MkdirAll(filepath.Join(dir, "focusd"), 0700); err != nil {
		t.Fatalf("failed to create data directory: %v", err)
	}
	dbPath, err := GetDBPath()
	if err != nil {
		t.Fatalf("GetDBPath failed: %v", err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("failed to open legacy database: %v", err)
	}
	raw.SetMaxOpenConns(1)
	// v1.0.x already ran in WAL mode (initDB executed PRAGMA journal_mode=WAL),
	// so the fixture must too - otherwise the test races a journal-mode
	// conversion that a real user database never needs.
	for _, pragma := range []string{`PRAGMA journal_mode=WAL`, `PRAGMA busy_timeout=5000`} {
		if _, err := raw.Exec(pragma); err != nil {
			t.Fatalf("failed to set %s on the legacy database: %v", pragma, err)
		}
	}
	t.Cleanup(func() {
		Close()
		raw.Close()
	})

	schema, err := os.ReadFile(filepath.Join("testdata", fixture))
	if err != nil {
		t.Fatalf("failed to read fixture %s: %v", fixture, err)
	}
	if _, err := raw.Exec(string(schema)); err != nil {
		t.Fatalf("failed to create legacy schema from %s: %v", fixture, err)
	}
	return raw
}

// upgradeLegacyDatabase closes the seeding connection and runs the real
// startup path against the legacy file.
func upgradeLegacyDatabase(t *testing.T, raw *sql.DB) {
	t.Helper()
	if err := raw.Close(); err != nil {
		t.Fatalf("failed to close seeding connection: %v", err)
	}
	if err := Init(); err != nil {
		t.Fatalf("Init failed on a legacy database: %v", err)
	}
}

// requireMigratedSchema pins that the database is at the current version and
// every table has the current columns, with no legacy column left over.
func requireMigratedSchema(t *testing.T) {
	t.Helper()

	version, err := currentSchemaVersion()
	if err != nil {
		t.Fatalf("currentSchemaVersion failed: %v", err)
	}
	if version != schemaVersion {
		t.Errorf("schema version = %d; want %d", version, schemaVersion)
	}

	want := map[string][]string{
		"apps_daily":     {"app_id", "exe_path"},
		"browsing_daily": {"site_name", "app_id"},
		"sessions":       {"app_id", "exe_path", "session_id", "slice_id", "site_name", "site_known", "generation"},
		"active_session": {"app_id", "exe_path", "session_id", "slice_id", "site_name", "site_known", "generation"},
	}
	ctx := context.Background()
	for table, columns := range want {
		shape, err := inspectTable(ctx, db, table)
		if err != nil {
			t.Fatalf("inspect %s failed: %v", table, err)
		}
		if !shape.exists {
			t.Errorf("table %s is missing after the upgrade", table)
			continue
		}
		for _, column := range columns {
			if !shape.has(column) {
				t.Errorf("table %s is missing column %s after the upgrade", table, column)
			}
		}
		if shape.has("domain_or_title") {
			t.Errorf("table %s still has the legacy domain_or_title column", table)
		}
	}
}

func seedV100Rows(t *testing.T, raw *sql.DB) {
	t.Helper()
	stmts := []string{
		`INSERT INTO config (key, value, updated_at) VALUES ('retention_days', '14', 0)`,
		`INSERT INTO apps_daily (date, app_name, exe_name, total_duration_secs, open_count) VALUES ('2025-03-01', 'Firefox', 'firefox.exe', 3600, 5)`,
		`INSERT INTO apps_daily (date, app_name, exe_name, total_duration_secs, open_count) VALUES ('2025-03-01', 'Chrome', 'chrome.exe', 1800, 2)`,
		`INSERT INTO apps_daily (date, app_name, exe_name, total_duration_secs, open_count) VALUES ('2025-03-02', 'Notepad', 'notepad.exe', 300, 1)`,
		`INSERT INTO sessions (app_name, exe_name, window_title, start_time, end_time, duration_secs, date) VALUES ('Firefox', 'firefox.exe', 'GitHub - Firefox', 1000, 1600, 600, '2025-03-01')`,
		`INSERT INTO sessions (app_name, exe_name, window_title, start_time, end_time, duration_secs, date) VALUES ('Chrome', 'chrome.exe', 'YouTube', 2000, 2300, 300, '2025-03-01')`,
		`INSERT INTO sessions (app_name, exe_name, window_title, start_time, end_time, duration_secs, date) VALUES ('Notepad', 'notepad.exe', NULL, 3000, NULL, NULL, '2025-03-02')`,
		`INSERT INTO active_session (id, app_name, exe_name, window_title, start_time, last_seen, date) VALUES (1, 'Chrome', 'chrome.exe', 'Tab', 4000, 4100, '2025-03-01')`,
	}
	for _, stmt := range stmts {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("seed failed for %q: %v", stmt, err)
		}
	}
}

func seedV110BrowsingRows(t *testing.T, raw *sql.DB) {
	t.Helper()
	stmts := []string{
		`INSERT INTO browsing_daily (date, domain_or_title, total_duration_secs, open_count) VALUES ('2025-03-01', 'github.com', 900, 3)`,
		`INSERT INTO browsing_daily (date, domain_or_title, total_duration_secs, open_count) VALUES ('2025-03-01', 'youtube.com', 1200, 4)`,
		`INSERT INTO browsing_daily (date, domain_or_title, total_duration_secs, open_count) VALUES ('2025-03-02', 'github.com', 600, 2)`,
	}
	for _, stmt := range stmts {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("seed failed for %q: %v", stmt, err)
		}
	}
}

type migratedSession struct {
	AppName     string
	ExeName     string
	WindowTitle string
	Start       int64
	End         int64
	Duration    int64
	Date        string
	AppID       string
}

func readMigratedSessions(t *testing.T) []migratedSession {
	t.Helper()
	rows, err := db.Query(`
		SELECT app_name, exe_name, COALESCE(window_title, ''), start_time,
		       COALESCE(end_time, -1), COALESCE(duration_secs, -1), date, COALESCE(app_id, '')
		FROM sessions ORDER BY id
	`)
	if err != nil {
		t.Fatalf("sessions query failed: %v", err)
	}
	defer rows.Close()

	var sessions []migratedSession
	for rows.Next() {
		var s migratedSession
		if err := rows.Scan(&s.AppName, &s.ExeName, &s.WindowTitle, &s.Start, &s.End, &s.Duration, &s.Date, &s.AppID); err != nil {
			t.Fatalf("sessions scan failed: %v", err)
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("sessions rows failed: %v", err)
	}
	return sessions
}

// requireV100History pins that the seeded sessions survive the upgrade
// row-for-row (window titles, timestamps, durations, dates) and only gain the
// legacy app identity.
func requireV100History(t *testing.T) {
	t.Helper()

	want := []migratedSession{
		{"Firefox", "firefox.exe", "GitHub - Firefox", 1000, 1600, 600, "2025-03-01", "firefox|legacy"},
		{"Chrome", "chrome.exe", "YouTube", 2000, 2300, 300, "2025-03-01", "chrome|legacy"},
		{"Notepad", "notepad.exe", "", 3000, -1, -1, "2025-03-02", "notepad|legacy"},
	}
	if got := readMigratedSessions(t); !reflect.DeepEqual(got, want) {
		t.Errorf("sessions after upgrade = %+v; want %+v", got, want)
	}

	type appRow struct {
		Date, AppName, ExeName, AppID string
		Secs, Opens                   int64
	}
	wantApps := []appRow{
		{"2025-03-01", "Chrome", "chrome.exe", "chrome|legacy", 1800, 2},
		{"2025-03-01", "Firefox", "firefox.exe", "firefox|legacy", 3600, 5},
		{"2025-03-02", "Notepad", "notepad.exe", "notepad|legacy", 300, 1},
	}
	rows, err := db.Query(`
		SELECT date, app_name, exe_name, COALESCE(app_id, ''), total_duration_secs, open_count
		FROM apps_daily ORDER BY date, app_id
	`)
	if err != nil {
		t.Fatalf("apps_daily query failed: %v", err)
	}
	var gotApps []appRow
	for rows.Next() {
		var a appRow
		if err := rows.Scan(&a.Date, &a.AppName, &a.ExeName, &a.AppID, &a.Secs, &a.Opens); err != nil {
			rows.Close()
			t.Fatalf("apps_daily scan failed: %v", err)
		}
		gotApps = append(gotApps, a)
	}
	rows.Close()
	if !reflect.DeepEqual(gotApps, wantApps) {
		t.Errorf("apps_daily after upgrade = %+v; want %+v", gotApps, wantApps)
	}

	var activeID string
	var activeCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM active_session`).Scan(&activeCount); err != nil {
		t.Fatalf("active_session count failed: %v", err)
	}
	if activeCount != 1 {
		t.Errorf("active_session rows = %d; want 1", activeCount)
	}
	if err := db.QueryRow(`SELECT COALESCE(app_id, '') FROM active_session WHERE id = 1`).Scan(&activeID); err != nil {
		t.Fatalf("active_session query failed: %v", err)
	}
	if activeID != "chrome|legacy" {
		t.Errorf("active_session app_id = %q; want chrome|legacy", activeID)
	}

	retention, err := GetConfig("retention_days")
	if err != nil {
		t.Fatalf("retention_days read failed: %v", err)
	}
	if retention != "14" {
		t.Errorf("retention_days = %q; want 14", retention)
	}
}

// TestInitUpgradesV100EmptyDatabase is the H1 regression: a v1.0.x install
// never had browsing_daily, so createSchema creates the current-shaped table
// before Migrate. The migration must decide per table instead of selecting the
// legacy domain_or_title column from it.
func TestInitUpgradesV100EmptyDatabase(t *testing.T) {
	raw := seedLegacyDatabaseFile(t, "legacy_v1_0_0.sql")
	upgradeLegacyDatabase(t, raw)

	requireMigratedSchema(t)

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM browsing_daily`).Scan(&count); err != nil {
		t.Fatalf("browsing_daily query failed: %v", err)
	}
	if count != 0 {
		t.Errorf("browsing_daily rows = %d; want 0 for a v1.0.x database", count)
	}

	// A second startup must be a no-op, not another migration.
	if err := Init(); err != nil {
		t.Fatalf("second Init failed: %v", err)
	}
	requireMigratedSchema(t)
}

func TestInitUpgradesV100PopulatedDatabase(t *testing.T) {
	raw := seedLegacyDatabaseFile(t, "legacy_v1_0_0.sql")
	seedV100Rows(t, raw)
	upgradeLegacyDatabase(t, raw)

	requireMigratedSchema(t)
	requireV100History(t)
}

// TestInitUpgradesV110LegacyBrowsingShape covers the newer legacy layout: the
// old browsing_daily keyed by domain_or_title must be rebuilt and its history
// kept, while the app/session tables migrate as usual.
func TestInitUpgradesV110PopulatedDatabase(t *testing.T) {
	raw := seedLegacyDatabaseFile(t, "legacy_v1_1_0.sql")
	seedV100Rows(t, raw)
	seedV110BrowsingRows(t, raw)
	upgradeLegacyDatabase(t, raw)

	requireMigratedSchema(t)
	requireV100History(t)

	type siteRow struct {
		Date, SiteName, AppID string
		Secs, Opens           int64
	}
	want := []siteRow{
		{"2025-03-01", "github.com", "browser|legacy", 900, 3},
		{"2025-03-01", "youtube.com", "browser|legacy", 1200, 4},
		{"2025-03-02", "github.com", "browser|legacy", 600, 2},
	}
	rows, err := db.Query(`
		SELECT date, site_name, COALESCE(app_id, ''), total_duration_secs, open_count
		FROM browsing_daily ORDER BY date, site_name
	`)
	if err != nil {
		t.Fatalf("browsing_daily query failed: %v", err)
	}
	var got []siteRow
	for rows.Next() {
		var s siteRow
		if err := rows.Scan(&s.Date, &s.SiteName, &s.AppID, &s.Secs, &s.Opens); err != nil {
			rows.Close()
			t.Fatalf("browsing_daily scan failed: %v", err)
		}
		got = append(got, s)
	}
	rows.Close()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("browsing_daily after upgrade = %+v; want %+v", got, want)
	}
}
