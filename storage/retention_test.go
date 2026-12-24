package storage

import (
	"strconv"
	"testing"
	"time"
)

func TestResolveRetentionDays(t *testing.T) {
	setupStorageEnv(t)

	// Unset row: the default, and no error.
	days, err := resolveRetentionDays()
	if err != nil {
		t.Fatalf("unset row returned error: %v", err)
	}
	if days != DefaultRetentionDays {
		t.Errorf("unset row = %d; want default %d", days, DefaultRetentionDays)
	}

	// A configured value wins.
	if err := SetRetentionDays(90); err != nil {
		t.Fatalf("SetRetentionDays failed: %v", err)
	}
	if days, err = resolveRetentionDays(); err != nil || days != 90 {
		t.Errorf("configured row = %d, %v; want 90, nil", days, err)
	}

	// A corrupted value is an error, not the default: enforcement must skip
	// rather than prune the history down to 7 days.
	if err := SetConfig(configKeyRetentionDays, "banana"); err != nil {
		t.Fatalf("SetConfig failed: %v", err)
	}
	if days, err = resolveRetentionDays(); err == nil {
		t.Errorf("garbage row = %d, nil; want an error", days)
	}

	// Out-of-range values are just as unsafe.
	for _, value := range []string{"0", "-3", strconv.Itoa(MaxRetentionDays + 1)} {
		if err := SetConfig(configKeyRetentionDays, value); err != nil {
			t.Fatalf("SetConfig failed: %v", err)
		}
		if days, err = resolveRetentionDays(); err == nil {
			t.Errorf("out-of-range row %q = %d, nil; want an error", value, days)
		}
	}
}

// TestConfiguredRetentionDays pins that the status accessor reports the
// stored value and surfaces corruption instead of quietly using the default.
func TestConfiguredRetentionDays(t *testing.T) {
	setupStorageEnv(t)

	days, err := ConfiguredRetentionDays()
	if err != nil || days != DefaultRetentionDays {
		t.Fatalf("unset = %d, %v; want default %d, nil", days, err, DefaultRetentionDays)
	}
	if err := SetRetentionDays(30); err != nil {
		t.Fatalf("SetRetentionDays failed: %v", err)
	}
	if days, err = ConfiguredRetentionDays(); err != nil || days != 30 {
		t.Errorf("configured = %d, %v; want 30, nil", days, err)
	}
	if err := SetConfig(configKeyRetentionDays, "banana"); err != nil {
		t.Fatalf("SetConfig failed: %v", err)
	}
	if days, err = ConfiguredRetentionDays(); err == nil {
		t.Errorf("corrupt value = %d, nil; want an error", days)
	}
}

// TestEnforceRetentionSkipsOnCorruptValue pins L18: a corrupted value must be
// treated like a read failure, never like the 7-day default.
func TestEnforceRetentionSkipsOnCorruptValue(t *testing.T) {
	for _, value := range []string{"banana", "0", strconv.Itoa(MaxRetentionDays + 1)} {
		t.Run(value, func(t *testing.T) {
			setupStorageEnv(t)

			if _, err := db.Exec(`
				INSERT INTO apps_daily (date, app_name, exe_name, app_id, total_duration_secs, open_count)
				VALUES ('2000-01-01', 'Old', 'old.exe', 'old|legacy', 60, 1)
			`); err != nil {
				t.Fatalf("seed failed: %v", err)
			}
			if err := SetConfig(configKeyRetentionDays, value); err != nil {
				t.Fatalf("SetConfig failed: %v", err)
			}

			EnforceRetention()

			var count int
			if err := db.QueryRow(`SELECT COUNT(*) FROM apps_daily WHERE date = '2000-01-01'`).Scan(&count); err != nil {
				t.Fatalf("count failed: %v", err)
			}
			if count != 1 {
				t.Errorf("old row was pruned for retention_days = %q", value)
			}
		})
	}
}

// TestEnforceRetentionSkipsWhileHeld pins L19: a retention hold pauses
// automatic deletion and is reported instead of silently ignored.
func TestEnforceRetentionSkipsWhileHeld(t *testing.T) {
	setupStorageEnv(t)

	if reason := RetentionHoldReason(); reason != "" {
		t.Fatalf("hold reported without a hold: %q", reason)
	}
	if err := SaveClockState(ClockState{RetentionHold: true}); err != nil {
		t.Fatalf("SaveClockState failed: %v", err)
	}
	if reason := RetentionHoldReason(); reason == "" {
		t.Fatal("retention hold is not reported")
	}
	if _, err := db.Exec(`
		INSERT INTO apps_daily (date, app_name, exe_name, app_id, total_duration_secs, open_count)
		VALUES ('2000-01-01', 'Old', 'old.exe', 'old|legacy', 60, 1)
	`); err != nil {
		t.Fatalf("seed failed: %v", err)
	}

	EnforceRetention()

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM apps_daily WHERE date = '2000-01-01'`).Scan(&count); err != nil {
		t.Fatalf("count failed: %v", err)
	}
	if count != 1 {
		t.Errorf("old row was pruned while retention was held")
	}
}

// TestEnforceRetentionSkipsOnReadFailure pins that a failed read is not
// treated as the default window: one SQLITE_BUSY would otherwise silently
// prune a 365-day history down to 7 days.
func TestEnforceRetentionSkipsOnReadFailure(t *testing.T) {
	setupStorageEnv(t)

	if _, err := db.Exec(`
		INSERT INTO apps_daily (date, app_name, exe_name, app_id, total_duration_secs, open_count)
		VALUES ('2000-01-01', 'Old', 'old.exe', 'old|legacy', 60, 1)
	`); err != nil {
		t.Fatalf("seed failed: %v", err)
	}

	db.Close() // reads now fail; EnforceRetention must not prune with the default

	EnforceRetention()

	// Reopen the same file and check the row survived.
	if err := Init(); err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM apps_daily WHERE date = '2000-01-01'`).Scan(&count); err != nil {
		t.Fatalf("count failed: %v", err)
	}
	if count != 1 {
		t.Errorf("old row was pruned despite the read failure (count = %d; want 1)", count)
	}
}

// TestEnforceRetentionKeepsExactlyNDays pins the off-by-one: "7 days" means
// seven date rows - today plus the six days before it, not today plus seven.
func TestEnforceRetentionKeepsExactlyNDays(t *testing.T) {
	setupStorageEnv(t)

	if err := SetRetentionDays(7); err != nil {
		t.Fatalf("SetRetentionDays failed: %v", err)
	}

	now := time.Now()
	for i := 0; i <= 8; i++ {
		date := now.AddDate(0, 0, -i).Format("2006-01-02")
		if _, err := db.Exec(`
			INSERT INTO apps_daily (date, app_name, exe_name, app_id, total_duration_secs, open_count)
			VALUES (?, 'App', 'app.exe', 'app|key', 60, 1)
		`, date); err != nil {
			t.Fatalf("seed failed: %v", err)
		}
	}

	EnforceRetention()

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM apps_daily`).Scan(&count); err != nil {
		t.Fatalf("count failed: %v", err)
	}
	if count != 7 {
		t.Errorf("kept %d date rows; want exactly 7", count)
	}

	var kept int
	if err := db.QueryRow(`SELECT COUNT(*) FROM apps_daily WHERE date = ?`, now.AddDate(0, 0, -6).Format("2006-01-02")).Scan(&kept); err != nil {
		t.Fatalf("check failed: %v", err)
	}
	if kept != 1 {
		t.Error("the row six days back should be kept")
	}

	var pruned int
	if err := db.QueryRow(`SELECT COUNT(*) FROM apps_daily WHERE date = ?`, now.AddDate(0, 0, -7).Format("2006-01-02")).Scan(&pruned); err != nil {
		t.Fatalf("check failed: %v", err)
	}
	if pruned != 0 {
		t.Error("the row seven days back should be pruned")
	}
}
