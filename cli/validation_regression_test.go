package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"focusd/coreapi"
	"focusd/storage"
	"focusd/system"
)

func TestCLIValidationHelper(t *testing.T) {
	switch os.Getenv("FOCUSD_CLI_VALIDATION_HELPER") {
	case "focus":
		runFocus([]string{"focusd", "focus", os.Getenv("FOCUSD_TEST_ARGUMENT")})
	case "retention":
		runRetentionSet(os.Getenv("FOCUSD_TEST_ARGUMENT"))
	case "retention-status":
		runRetentionStatus()
	default:
		return
	}
}

func runValidationCLI(t *testing.T, command, argument, appData string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCLIValidationHelper$")
	cmd.Env = append(os.Environ(), "APPDATA="+appData,
		"FOCUSD_CLI_VALIDATION_HELPER="+command, "FOCUSD_TEST_ARGUMENT="+argument)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func TestRunFocusRejectsInvalidDurationWithoutStartingTimer(t *testing.T) {
	for _, argument := range []string{"abc", "0", "-1"} {
		t.Run(argument, func(t *testing.T) {
			appData := t.TempDir()
			output, err := runValidationCLI(t, "focus", argument, appData)
			if err == nil {
				t.Errorf("invalid duration %q exited successfully: %s", argument, output)
			}
			t.Setenv("APPDATA", appData)
			storage.Close()
			t.Cleanup(func() { storage.Close() })
			if err := storage.Init(); err != nil {
				t.Fatal(err)
			}
			state, _ := coreapi.LoadPomodoroStateRaw()
			if state.Active {
				t.Errorf("invalid duration %q started a timer", argument)
			}
		})
	}
}

func TestRunFocusUsesConfiguredDefault(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	storage.Close()
	t.Cleanup(func() { storage.Close() })
	if err := system.SetPomodoroMinutes(37); err != nil {
		t.Fatal(err)
	}
	runFocus([]string{"focusd", "focus"})
	if err := storage.Init(); err != nil {
		t.Fatal(err)
	}
	state, _ := coreapi.LoadPomodoroStateRaw()
	if !state.Active || state.Duration != 37 {
		t.Fatalf("timer = active %v, duration %d; want active 37 minutes", state.Active, state.Duration)
	}
}

func TestRunFocusSupportsMaximumAndClampsAboveIt(t *testing.T) {
	for _, argument := range []string{"1440", "1441"} {
		t.Run(argument, func(t *testing.T) {
			t.Setenv("APPDATA", t.TempDir())
			storage.Close()
			t.Cleanup(func() { storage.Close() })
			runFocus([]string{"focusd", "focus", argument})
			if err := storage.Init(); err != nil {
				t.Fatal(err)
			}
			state, _ := coreapi.LoadPomodoroStateRaw()
			if !state.Active || state.Duration != coreapi.MaxPomodoroMinutes {
				t.Fatalf("duration %q became active %v, minutes %d", argument, state.Active, state.Duration)
			}
		})
	}
}

func TestRetentionInvalidInputReportsActualSupportedRange(t *testing.T) {
	output, err := runValidationCLI(t, "retention", "abc", t.TempDir())
	if err == nil {
		t.Fatal("non-numeric retention exited successfully")
	}
	want := fmt.Sprintf("between %d and %d", storage.MinRetentionDays, storage.MaxRetentionDays)
	if !strings.Contains(output, want) {
		t.Fatalf("output %q does not contain %q", output, want)
	}
}

// TestRetentionOutOfRangeIsRejected pins L11: the CLI must reject values the
// setter would silently clamp instead of reporting a different policy as
// success.
func TestRetentionOutOfRangeIsRejected(t *testing.T) {
	for _, argument := range []string{"0", "-1", strconv.Itoa(storage.MaxRetentionDays + 1), "3650"} {
		t.Run(argument, func(t *testing.T) {
			appData := t.TempDir()
			output, err := runValidationCLI(t, "retention", argument, appData)
			if err == nil {
				t.Fatalf("out-of-range retention %q exited successfully: %s", argument, output)
			}
			want := fmt.Sprintf("between %d and %d", storage.MinRetentionDays, storage.MaxRetentionDays)
			if !strings.Contains(output, want) {
				t.Errorf("output %q does not contain %q", output, want)
			}

			t.Setenv("APPDATA", appData)
			storage.Close()
			t.Cleanup(func() { storage.Close() })
			if err := storage.Init(); err != nil {
				t.Fatal(err)
			}
			if value, err := storage.GetConfig("retention_days"); err == nil {
				t.Errorf("rejected value %q was stored as %q", argument, value)
			}
		})
	}
}

// TestRetentionBoundsAreAccepted pins that the validation rejects only values
// outside the documented range.
func TestRetentionBoundsAreAccepted(t *testing.T) {
	for _, days := range []int{storage.MinRetentionDays, storage.MaxRetentionDays} {
		t.Run(strconv.Itoa(days), func(t *testing.T) {
			appData := t.TempDir()
			output, err := runValidationCLI(t, "retention", strconv.Itoa(days), appData)
			if err != nil {
				t.Fatalf("valid retention %d failed: %v\n%s", days, err, output)
			}

			t.Setenv("APPDATA", appData)
			storage.Close()
			t.Cleanup(func() { storage.Close() })
			if err := storage.Init(); err != nil {
				t.Fatal(err)
			}
			if got := storage.GetRetentionDays(); got != days {
				t.Errorf("stored retention = %d; want %d", got, days)
			}
		})
	}
}

// TestRetentionStatusReportsHold pins L19: the status command must not keep
// promising automatic deletion while a retention hold is in effect.
func TestRetentionStatusReportsHold(t *testing.T) {
	for _, tc := range []struct {
		name    string
		hold    bool
		want    string
		notWant string
	}{
		{"held", true, "paused", "automatically deleted"},
		{"clear", false, "automatically deleted", "paused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			appData := t.TempDir()
			t.Setenv("APPDATA", appData)
			storage.Close()
			t.Cleanup(func() { storage.Close() })
			if err := storage.Init(); err != nil {
				t.Fatal(err)
			}
			if tc.hold {
				if err := storage.SaveClockState(storage.ClockState{RetentionHold: true}); err != nil {
					t.Fatal(err)
				}
			}
			if err := storage.Close(); err != nil {
				t.Fatal(err)
			}

			output, err := runValidationCLI(t, "retention-status", "", appData)
			if err != nil {
				t.Fatalf("retention status failed: %v\n%s", err, output)
			}
			if !strings.Contains(output, tc.want) {
				t.Errorf("output %q does not contain %q", output, tc.want)
			}
			if strings.Contains(output, tc.notWant) {
				t.Errorf("output %q contains %q", output, tc.notWant)
			}
		})
	}
}

// TestRetentionStatusReportsConfiguredDays pins that a valid stored window is
// shown as the active policy.
func TestRetentionStatusReportsConfiguredDays(t *testing.T) {
	appData := t.TempDir()
	t.Setenv("APPDATA", appData)
	storage.Close()
	t.Cleanup(func() { storage.Close() })
	if err := storage.Init(); err != nil {
		t.Fatal(err)
	}
	if err := storage.SetRetentionDays(30); err != nil {
		t.Fatal(err)
	}
	if err := storage.Close(); err != nil {
		t.Fatal(err)
	}

	output, err := runValidationCLI(t, "retention-status", "", appData)
	if err != nil {
		t.Fatalf("retention status failed: %v\n%s", err, output)
	}
	if !strings.Contains(output, "Data retention: 30 days") {
		t.Errorf("output %q does not report the configured window", output)
	}
	if !strings.Contains(output, "automatically deleted") {
		t.Errorf("output %q does not report automatic deletion", output)
	}
	if strings.Contains(output, "paused") {
		t.Errorf("output %q reports a pause without a hold", output)
	}
}

// TestRetentionStatusReportsCorruptSetting pins that a corrupt stored window
// is reported as invalid and paused, never as the seven-day default with
// automatic deletion claimed to be active.
func TestRetentionStatusReportsCorruptSetting(t *testing.T) {
	appData := t.TempDir()
	t.Setenv("APPDATA", appData)
	storage.Close()
	t.Cleanup(func() { storage.Close() })
	if err := storage.Init(); err != nil {
		t.Fatal(err)
	}
	if err := storage.SetConfig("retention_days", "banana"); err != nil {
		t.Fatal(err)
	}
	if err := storage.Close(); err != nil {
		t.Fatal(err)
	}

	output, err := runValidationCLI(t, "retention-status", "", appData)
	if err != nil {
		t.Fatalf("retention status failed: %v\n%s", err, output)
	}
	if !strings.Contains(output, "invalid") {
		t.Errorf("output %q does not report the setting as invalid", output)
	}
	if !strings.Contains(output, "paused") {
		t.Errorf("output %q does not report automatic deletion as paused", output)
	}
	if strings.Contains(output, "automatically deleted") {
		t.Errorf("output %q claims automatic deletion is active", output)
	}
	if strings.Contains(output, "Data retention: 7 days") {
		t.Errorf("output %q falls back to the default window", output)
	}
}

// TestRetentionStatusReportsBackupFiles pins the scope note: automatic
// deletion never touches migration or reset backups, so the status says how
// many still hold history.
func TestRetentionStatusReportsBackupFiles(t *testing.T) {
	appData := t.TempDir()
	t.Setenv("APPDATA", appData)
	storage.Close()
	t.Cleanup(func() { storage.Close() })
	if err := storage.Init(); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(appData, "focusd")
	if err := os.MkdirAll(filepath.Join(dataDir, "backups"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "focusd.db."+strings.Repeat("a", 32)+".pre-v3"), []byte("backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "backups", "focusd-"+strings.Repeat("b", 32)+".db"), []byte("backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := storage.Close(); err != nil {
		t.Fatal(err)
	}

	output, err := runValidationCLI(t, "retention-status", "", appData)
	if err != nil {
		t.Fatalf("retention status failed: %v\n%s", err, output)
	}
	if !strings.Contains(output, "Backup files retained outside the retention window: 2") {
		t.Errorf("output %q does not count the retained backups", output)
	}
}

func TestCompareVersionsSemVerIdentifiers(t *testing.T) {
	tests := []struct {
		name, a, b string
		want       int
	}{
		{"metadata with hyphen", "1.2.3+meta-build", "1.2.3", 0},
		{"prerelease metadata ignored", "1.2.3-rc.2+build.9", "1.2.3-rc.2+other", 0},
		{"numeric prerelease", "1.2.3-rc.10", "1.2.3-rc.2", 1},
		{"large numeric prerelease", "1.2.3-999999999999999999999999", "1.2.3-99999999999999999999999", 1},
		{"numeric before alphanumeric", "1.2.3-10", "1.2.3-alpha", -1},
		{"additional identifier", "1.2.3-alpha.1", "1.2.3-alpha", 1},
		{"alphanumeric retains lexical precedence", "1.2.3-rc10", "1.2.3-rc2", -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := compareVersions(tc.a, tc.b); got != tc.want {
				t.Errorf("compareVersions(%q, %q) = %d; want %d", tc.a, tc.b, got, tc.want)
			}
			if got := compareVersions(tc.b, tc.a); got != -tc.want {
				t.Errorf("reverse comparison = %d; want %d", got, -tc.want)
			}
		})
	}
}
