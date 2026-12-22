package storage

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// helperEnv returns the process environment with the given NAME=value overrides
// applied. Windows environment names are case-insensitive, so duplicates are
// filtered rather than appended.
func helperEnv(overrides ...string) []string {
	names := make(map[string]bool, len(overrides))
	for _, kv := range overrides {
		name, _, _ := strings.Cut(kv, "=")
		names[strings.ToUpper(name)] = true
	}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if names[strings.ToUpper(name)] {
			continue
		}
		env = append(env, kv)
	}
	return append(env, overrides...)
}

// TestHelperProcessInitStorage is not a real test: the concurrency test
// re-executes this binary with FOCUSD_HELPER_INIT=1 so two independent
// processes call Init on the same legacy database at the same time.
func TestHelperProcessInitStorage(t *testing.T) {
	if os.Getenv("FOCUSD_HELPER_INIT") != "1" {
		t.Skip("helper process for TestConcurrentInitOnLegacyDatabase")
	}
	ready := os.Getenv("FOCUSD_HELPER_READY")
	barrier := os.Getenv("FOCUSD_HELPER_BARRIER")
	if ready == "" || barrier == "" {
		t.Fatal("helper environment is incomplete")
	}

	if err := os.WriteFile(ready, []byte("ready"), 0600); err != nil {
		t.Fatalf("failed to write ready file: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(barrier); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("barrier was never released")
		}
		time.Sleep(2 * time.Millisecond)
	}

	if err := Init(); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	if err := Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

// seedBulkLegacyRows fills the legacy tables with enough data that the
// migration takes long enough for a second process to observe the old shape
// while the first one is still converting it.
func seedBulkLegacyRows(t *testing.T, raw *sql.DB, dates, appsPerDate int) {
	t.Helper()
	tx, err := raw.Begin()
	if err != nil {
		t.Fatalf("failed to begin bulk seed: %v", err)
	}
	defer tx.Rollback()

	for d := 0; d < dates; d++ {
		date := fmt.Sprintf("2025-%02d-%02d", 1+d/28, 1+d%28)
		for a := 0; a < appsPerDate; a++ {
			app := fmt.Sprintf("App %02d", a)
			exe := fmt.Sprintf("app%02d.exe", a)
			if _, err := tx.Exec(
				`INSERT INTO apps_daily (date, app_name, exe_name, total_duration_secs, open_count) VALUES (?, ?, ?, ?, 1)`,
				date, app, exe, 60+a,
			); err != nil {
				t.Fatalf("apps_daily seed failed: %v", err)
			}
			if _, err := tx.Exec(
				`INSERT INTO sessions (app_name, exe_name, window_title, start_time, end_time, duration_secs, date) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				app, exe, app+" window", int64(d*1000+a), int64(d*1000+a+60), 60, date,
			); err != nil {
				t.Fatalf("sessions seed failed: %v", err)
			}
			if a%2 == 0 {
				if _, err := tx.Exec(
					`INSERT INTO browsing_daily (date, domain_or_title, total_duration_secs, open_count) VALUES (?, ?, ?, 1)`,
					date, fmt.Sprintf("site%03d.example", a), 30,
				); err != nil {
					t.Fatalf("browsing_daily seed failed: %v", err)
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("bulk seed commit failed: %v", err)
	}
}

func waitForFiles(t *testing.T, deadline time.Duration, paths ...string) {
	t.Helper()
	end := time.Now().Add(deadline)
	for {
		missing := false
		for _, path := range paths {
			if _, err := os.Stat(path); err != nil {
				missing = true
				break
			}
		}
		if !missing {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %v", paths)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestConcurrentInitOnLegacyDatabase is the L13 regression: two processes
// initialising the same legacy database must both succeed, and the rebuild must
// run exactly once. Without serialisation the loser re-runs the v3 rebuild on
// the already migrated tables and aborts on the legacy column.
func TestConcurrentInitOnLegacyDatabase(t *testing.T) {
	const dates, appsPerDate, helpers = 200, 20, 2

	raw := seedLegacyDatabaseFile(t, "legacy_v1_1_0.sql")
	seedBulkLegacyRows(t, raw, dates, appsPerDate)
	if err := raw.Close(); err != nil {
		t.Fatalf("failed to close seeding connection: %v", err)
	}

	dir := os.Getenv("APPDATA")
	barrier := filepath.Join(dir, "start")

	outputs := make([]*bytes.Buffer, helpers)
	cmds := make([]*exec.Cmd, helpers)
	defer func() {
		for _, cmd := range cmds {
			if cmd != nil && cmd.Process != nil {
				cmd.Process.Kill()
			}
		}
	}()

	for i := 0; i < helpers; i++ {
		ready := filepath.Join(dir, fmt.Sprintf("ready-%d", i))
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcessInitStorage$", "-test.count=1")
		cmd.Env = helperEnv(
			"FOCUSD_HELPER_INIT=1",
			"FOCUSD_HELPER_BARRIER="+barrier,
			"FOCUSD_HELPER_READY="+ready,
		)
		outputs[i] = &bytes.Buffer{}
		cmd.Stdout = outputs[i]
		cmd.Stderr = outputs[i]
		if err := cmd.Start(); err != nil {
			t.Fatalf("failed to start helper %d: %v", i, err)
		}
		cmds[i] = cmd
	}

	waitForFiles(t, 30*time.Second, filepath.Join(dir, "ready-0"), filepath.Join(dir, "ready-1"))
	if err := os.WriteFile(barrier, []byte("start"), 0600); err != nil {
		t.Fatalf("failed to release the barrier: %v", err)
	}

	migrations := 0
	for i, cmd := range cmds {
		err := cmd.Wait()
		cmds[i] = nil
		out := outputs[i].String()
		if err != nil {
			t.Errorf("helper %d failed: %v\noutput:\n%s", i, err, out)
		}
		migrations += strings.Count(out, "migrated database to schema")
	}
	if migrations != 1 {
		t.Errorf("the v3 rebuild ran %d times; want exactly once", migrations)
	}
	if t.Failed() {
		return
	}

	check, err := sql.Open("sqlite", filepath.Join(dir, "focusd", "focusd.db"))
	if err != nil {
		t.Fatalf("failed to reopen the migrated database: %v", err)
	}
	defer check.Close()

	var version string
	if err := check.QueryRow(`SELECT value FROM config WHERE key = 'schema_version'`).Scan(&version); err != nil {
		t.Fatalf("schema version query failed: %v", err)
	}
	if version != fmt.Sprint(schemaVersion) {
		t.Errorf("schema_version = %q; want %d", version, schemaVersion)
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{`SELECT COUNT(*) FROM apps_daily`, dates * appsPerDate},
		{`SELECT COUNT(*) FROM sessions`, dates * appsPerDate},
		{`SELECT COUNT(*) FROM browsing_daily`, dates * (appsPerDate / 2)},
	} {
		var count int
		if err := check.QueryRow(tc.query).Scan(&count); err != nil {
			t.Fatalf("%s failed: %v", tc.query, err)
		}
		if count != tc.want {
			t.Errorf("%s = %d; want %d", tc.query, count, tc.want)
		}
	}

	// Both processes may publish a snapshot. Every copy must be readable,
	// and at least one must have the legacy layout for rollback.
	backups, err := filepath.Glob(filepath.Join(dir, "focusd", "focusd.db.*.pre-v3"))
	if err != nil {
		t.Fatalf("failed to list migration backups: %v", err)
	}
	if len(backups) == 0 || len(backups) > 2 {
		t.Fatalf("expected one or two migration snapshots, got %v", backups)
	}
	hasLegacyBackup := false
	for _, path := range backups {
		backup, err := sql.Open("sqlite", readOnlyURI(path))
		if err != nil {
			t.Fatal(err)
		}
		var integrity string
		integrityErr := backup.QueryRow(`PRAGMA integrity_check`).Scan(&integrity)
		needs, shapeErr := inspectMigration(context.Background(), backup)
		backup.Close()
		if integrityErr != nil || integrity != "ok" {
			t.Fatalf("integrity of %s = %q, %v", path, integrity, integrityErr)
		}
		if shapeErr != nil {
			t.Fatalf("inspect %s: %v", path, shapeErr)
		}
		hasLegacyBackup = hasLegacyBackup || needs.v3Rebuild
	}
	if !hasLegacyBackup {
		t.Fatalf("no migration backup has the legacy schema: %v", backups)
	}
}
