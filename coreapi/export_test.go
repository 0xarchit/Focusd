package coreapi

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"focusd/storage"
	"focusd/system"

	"golang.org/x/sys/windows"
)

func TestCSVLiteralTextNeutralizesFormulaPrefixes(t *testing.T) {
	for _, value := range []string{"=SUM(1,2)", "+1", "-1", "@SUM(A1)", "\tformula", "\rformula", "\nformula", "  =1", "\u2003@value", "\ufeff=1", "\u200b@value"} {
		if got := csvLiteralText(value); got != "'"+value {
			t.Errorf("csvLiteralText(%q) = %q; want literal prefix", value, got)
		}
	}
	for _, value := range []string{"", "Firefox", "Café", "'=already literal", "normal = sentence", "123"} {
		if got := csvLiteralText(value); got != value {
			t.Errorf("csvLiteralText(%q) changed safe text to %q", value, got)
		}
	}
}

func TestWriteUsageCSVKeepsNumericFieldsAndQuotesText(t *testing.T) {
	stats := []storage.AppDailyStat{{Date: "2026-11-03", AppName: "=formula,\n記事本", ExeName: " @app", TotalDurationSecs: 123, OpenCount: 2}}
	var output bytes.Buffer
	if err := writeUsage(&output, ExportCSV, stats); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&output).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || len(rows[1]) != 5 {
		t.Fatalf("unexpected CSV shape: %v", rows)
	}
	if rows[1][1] != "'=formula,\n記事本" || rows[1][2] != "' @app" || rows[1][3] != "123" || rows[1][4] != "2" {
		t.Fatalf("CSV values = %q", rows[1])
	}
}

func TestWriteUsageJSONPreservesLiteralValues(t *testing.T) {
	stats := []storage.AppDailyStat{{Date: "2026-11-03", AppName: "=literal", AppID: "app|hash", TotalDurationSecs: 123}}
	var output bytes.Buffer
	if err := writeUsage(&output, ExportJSON, stats); err != nil {
		t.Fatal(err)
	}
	var decoded []storage.AppDailyStat
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 1 || decoded[0].AppName != "=literal" || decoded[0].AppID != "app|hash" || decoded[0].TotalDurationSecs != 123 {
		t.Fatalf("JSON values = %#v", decoded)
	}
}

type failedExportWriter struct{}

func (failedExportWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWriteUsagePropagatesOutputFailure(t *testing.T) {
	for _, format := range []ExportFormat{ExportCSV, ExportJSON} {
		if err := writeUsage(failedExportWriter{}, format, nil); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("%s output error = %v", format, err)
		}
	}
}

func TestExportOptionsRejectInvalidRangeAndFormatBeforeStorage(t *testing.T) {
	for _, options := range []ExportOptions{
		{Format: "xml"},
		{Format: ExportCSV, StartDate: "2026-11-03"},
		{Format: ExportJSON, StartDate: "2026-11-04", EndDate: "2026-11-03"},
		{Format: ExportCSV, StartDate: "2026-02-30", EndDate: "2026-11-03"},
	} {
		if _, err := ExportUsage(options); err == nil {
			t.Errorf("ExportUsage(%+v) unexpectedly succeeded", options)
		}
	}
	if _, err := ExportUsage(ExportOptions{Format: ExportCSV, Destination: "report.json"}); err == nil || !strings.Contains(err.Error(), "extension") {
		t.Fatalf("format mismatch error = %v", err)
	}
}

func TestExportUsageSelectsRangeAndAppliesDisplayOverride(t *testing.T) {
	setupPomodoroEnv(t)
	for _, date := range []string{"2026-10-10", "2026-10-11"} {
		start, err := time.Parse("2006-01-02", date)
		if err != nil {
			t.Fatal(err)
		}
		if err := storage.InsertSessionWithDaily(&storage.Session{
			AppName: "Original", ExeName: "test.exe", AppID: "test|export",
			StartTime: start, EndTime: start.Add(time.Minute),
			DurationSecs: 60, Date: date,
		}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := system.SetDisplayOverride("test|export", "My App"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "nested", "range.json")
	result, err := ExportUsage(ExportOptions{
		StartDate: "2026-10-11", EndDate: "2026-10-11",
		Format: ExportJSON, Destination: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result != path {
		t.Fatalf("returned path = %q; want %q", result, path)
	}
	content, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	var stats []storage.AppDailyStat
	if err := json.Unmarshal(content, &stats); err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 || stats[0].Date != "2026-10-11" || stats[0].AppName != "My App" || stats[0].AppID != "test|export" || stats[0].TotalDurationSecs != 60 {
		t.Fatalf("selected export rows = %#v", stats)
	}
}

// The default destination must follow the real Downloads known folder, which
// users can relocate, not just %USERPROFILE%\Downloads.
func TestExportPathUsesResolvedDownloadsFolder(t *testing.T) {
	original := downloadsDir
	t.Cleanup(func() { downloadsDir = original })
	relocated := t.TempDir()
	downloadsDir = func() (string, error) { return relocated, nil }

	path, err := exportPath(ExportOptions{Format: ExportCSV})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(relocated, "focusd_export.csv"); path != want {
		t.Fatalf("exportPath = %q; want %q", path, want)
	}
}

func TestExportPathPropagatesDownloadsResolutionError(t *testing.T) {
	original := downloadsDir
	t.Cleanup(func() { downloadsDir = original })
	downloadsDir = func() (string, error) { return "", errors.New("shell unavailable") }

	if _, err := exportPath(ExportOptions{Format: ExportJSON}); err == nil || !strings.Contains(err.Error(), "shell unavailable") {
		t.Fatalf("exportPath error = %v; want the resolver error", err)
	}
}

func TestResolveDownloadsDirPrefersKnownFolder(t *testing.T) {
	known := `D:\Relocated\Downloads`
	got, err := resolveDownloadsDir(func() (string, error) { return known, nil }, `C:\Users\test`)
	if err != nil || got != known {
		t.Fatalf("resolveDownloadsDir = %q, %v; want %q", got, err, known)
	}
}

func TestResolveDownloadsDirFallsBackToProfile(t *testing.T) {
	profile := `C:\Users\test`
	want := filepath.Join(profile, "Downloads")
	for _, resolver := range []func() (string, error){
		func() (string, error) { return "", errors.New("no known folder") },
		func() (string, error) { return `\\server\share\Downloads`, nil },
	} {
		got, err := resolveDownloadsDir(resolver, profile)
		if err != nil || got != want {
			t.Fatalf("resolveDownloadsDir = %q, %v; want %q", got, err, want)
		}
	}
	if _, err := resolveDownloadsDir(func() (string, error) { return "", errors.New("no known folder") }, ""); err == nil {
		t.Fatal("an empty USERPROFILE was accepted when the known folder failed")
	}
}

func TestExportUsageFallsBackFromRelocatedDownloadsJunction(t *testing.T) {
	setupPomodoroEnv(t)
	profile := t.TempDir()
	t.Setenv("USERPROFILE", profile)
	target := t.TempDir()
	junction := filepath.Join(t.TempDir(), "relocated")
	t.Setenv("FOCUSD_TEST_JUNCTION", junction)
	t.Setenv("FOCUSD_TEST_JUNCTION_TARGET", target)
	command := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"New-Item -ItemType Junction -Path $env:FOCUSD_TEST_JUNCTION -Target $env:FOCUSD_TEST_JUNCTION_TARGET | Out-Null")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("create test junction: %v, %s", err, output)
	}
	t.Cleanup(func() { _ = os.Remove(junction) })
	original := downloadsDir
	t.Cleanup(func() { downloadsDir = original })
	downloadsDir = func() (string, error) { return filepath.Join(junction, "Downloads"), nil }

	for _, options := range []ExportOptions{
		{Format: ExportCSV},
		{Format: ExportJSON, StartDate: "2026-10-10", EndDate: "2026-10-11"},
	} {
		got, err := ExportUsage(options)
		want := filepath.Join(profile, "Downloads", "focusd_export."+string(options.Format))
		if err != nil || got != want {
			t.Fatalf("export = %q, %v; want %q", got, err, want)
		}
	}
	explicit := filepath.Join(junction, "report.csv")
	if got, err := ExportUsage(ExportOptions{Format: ExportCSV, Destination: explicit}); got != "" || !errors.Is(err, system.ErrPrivateFileDestination) {
		t.Fatalf("explicit path should be rejected without fallback: %q, %v", got, err)
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) != 0 {
		t.Fatalf("export wrote through the junction: %v, %v", entries, err)
	}
}

func TestExportUsageFallsBackWhenRelocatedReportIsLocked(t *testing.T) {
	setupPomodoroEnv(t)
	profile, relocated := t.TempDir(), t.TempDir()
	t.Setenv("USERPROFILE", profile)
	originalDownloads := downloadsDir
	t.Cleanup(func() { downloadsDir = originalDownloads })
	downloadsDir = func() (string, error) { return relocated, nil }

	report := filepath.Join(relocated, "focusd_export.csv")
	if err := os.WriteFile(report, []byte("previous report"), 0600); err != nil {
		t.Fatal(err)
	}
	ptr, err := windows.UTF16PtrFromString(report)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)

	got, err := ExportUsage(ExportOptions{Format: ExportCSV})
	want := filepath.Join(profile, "Downloads", filepath.Base(report))
	if err != nil || got != want {
		t.Fatalf("export = %q, %v; want %q", got, err, want)
	}
	if content, err := os.ReadFile(want); err != nil || !bytes.HasPrefix(content, []byte("Date,App Name,")) {
		t.Fatalf("fallback report contents = %q, %v", content, err)
	}
	if content, err := os.ReadFile(report); err != nil || string(content) != "previous report" {
		t.Fatalf("locked report contents = %q, %v", content, err)
	}
	if _, err := ExportUsage(ExportOptions{Format: ExportCSV, Destination: report}); !errors.Is(err, system.ErrPrivateFileDestination) {
		t.Fatalf("explicit locked report error = %v", err)
	}
}

func TestExportUsageFallsBackFromMappedDownloadsDrive(t *testing.T) {
	setupPomodoroEnv(t)
	profile := t.TempDir()
	t.Setenv("USERPROFILE", profile)
	mappedDrive := "Z:"
	if strings.EqualFold(filepath.VolumeName(profile), mappedDrive) {
		mappedDrive = "Y:"
	}
	mappedDownloads := filepath.Join(mappedDrive+`\`, "Focusd Test Downloads")
	originalDownloads, originalDriveType := downloadsDir, exportDriveType
	t.Cleanup(func() { downloadsDir, exportDriveType = originalDownloads, originalDriveType })
	downloadsDir = func() (string, error) { return mappedDownloads, nil }
	var mappedChecks int
	exportDriveType = func(root *uint16) uint32 {
		if strings.EqualFold(windows.UTF16PtrToString(root), mappedDrive+`\`) {
			mappedChecks++
			return windows.DRIVE_REMOTE
		}
		return originalDriveType(root)
	}

	got, err := ExportUsage(ExportOptions{Format: ExportJSON})
	want := filepath.Join(profile, "Downloads", "focusd_export.json")
	if err != nil || got != want || mappedChecks != 1 {
		t.Fatalf("export = %q, %v; want %q after one mapped drive check, got %d", got, err, want, mappedChecks)
	}
	explicit := filepath.Join(mappedDownloads, "report.json")
	if _, err := ExportUsage(ExportOptions{Format: ExportJSON, Destination: explicit}); !errors.Is(err, system.ErrPrivateFileDestination) {
		t.Fatalf("explicit mapped report error = %v", err)
	}
}
