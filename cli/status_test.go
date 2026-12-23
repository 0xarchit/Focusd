package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPausedTrackingStatusReportsPersistenceFailure(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "status.txt"))
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdout
	t.Cleanup(func() { os.Stdout = previous })
	os.Stdout = file
	const warning = "save tracked activity: disk full"
	printTrackingState(true, true, nil, warning)
	os.Stdout = previous
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), "Tracking: PAUSED") || strings.Count(string(output), warning) != 1 {
		t.Fatalf("paused status output = %q", output)
	}
}
