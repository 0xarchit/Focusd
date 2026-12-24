package cli

import (
	"fmt"
	"focusd/storage"
	"focusd/ui"
	"os"
	"strconv"
)

func runRetentionStatus() {
	if err := storage.Init(); err != nil {
		ui.PrintError(fmt.Sprintf("Failed to initialize: %v", err))
		os.Exit(1)
	}
	defer storage.Close()

	days, err := storage.ConfiguredRetentionDays()
	if err != nil {
		ui.PrintError(fmt.Sprintf("Data retention setting is invalid: %v", err))
		ui.PrintWarn("Automatic deletion is paused until the setting is fixed.")
	} else {
		ui.PrintInfo(fmt.Sprintf("Data retention: %d days", days))
		if reason := storage.RetentionHoldReason(); reason != "" {
			ui.PrintWarn(fmt.Sprintf("Automatic deletion is paused: %s.", reason))
			fmt.Println("Review the pending cleanup in the TUI to resume automatic deletion.")
		} else {
			fmt.Printf("Data older than %d days is automatically deleted.\n", days)
		}
	}
	fmt.Println("Note: automatic deletion covers only the live database; migration (.pre-v3) and reset backups under %APPDATA%\\focusd can still contain older history.")
	if count, err := storage.RetainedBackupCount(); err == nil {
		fmt.Printf("Backup files retained outside the retention window: %d.\n", count)
	}
	fmt.Printf("Allowed range: %d-%d days. Default: %d days.\n",
		storage.MinRetentionDays, storage.MaxRetentionDays, storage.DefaultRetentionDays)
}

func runRetentionSet(daysStr string) {
	if err := storage.Init(); err != nil {
		ui.PrintError(fmt.Sprintf("Failed to initialize: %v", err))
		os.Exit(1)
	}
	defer storage.Close()

	days, err := strconv.Atoi(daysStr)
	if err != nil || days < storage.MinRetentionDays || days > storage.MaxRetentionDays {
		ui.PrintError(fmt.Sprintf("Invalid number of days. Please provide a number between %d and %d.",
			storage.MinRetentionDays, storage.MaxRetentionDays))
		os.Exit(1)
	}

	if err := storage.SetRetentionDays(days); err != nil {
		ui.PrintError(fmt.Sprintf("Failed to save retention days: %v", err))
		os.Exit(1)
	}
	ui.PrintOK(fmt.Sprintf("Retention set to %d days.", storage.GetRetentionDays()))
}

func runRetentionReset() {
	if err := storage.Init(); err != nil {
		ui.PrintError(fmt.Sprintf("Failed to initialize: %v", err))
		os.Exit(1)
	}
	defer storage.Close()

	if err := storage.SetRetentionDays(storage.DefaultRetentionDays); err != nil {
		ui.PrintError(fmt.Sprintf("Failed to reset retention: %v", err))
		os.Exit(1)
	}

	ui.PrintOK(fmt.Sprintf("Retention reset to %d days (default).", storage.DefaultRetentionDays))
}
