package storage

import (
	"fmt"
	"log"
)

// RetentionHoldReason explains why automatic retention is paused, or returns
// "" when pruning may proceed. The hold is set after a clock discontinuity and
// stays until the user reviews the proposed cleanup; it is deliberately not
// cleared automatically.
func RetentionHoldReason() string {
	state, err := GetClockState()
	if err != nil {
		return "clock state unreadable: " + err.Error()
	}
	if state.Incident != nil {
		return fmt.Sprintf("clock incident %q is awaiting review", state.Incident.ID)
	}
	if state.RetentionHold {
		return "history is held after a clock change"
	}
	return ""
}

func EnforceRetention() {
	if reason := RetentionHoldReason(); reason != "" {
		log.Printf("INFO: retention skipped: %s", reason)
		return
	}
	days, err := resolveRetentionDays()
	if err != nil {
		// Never fall back to the default here: one transient read failure
		// (for example SQLITE_BUSY) would silently prune the history down to
		// the default window.
		log.Printf("WARN: retention skipped, configured window unreadable: %v", err)
		return
	}
	// The window counts date rows: "7 days" keeps today plus the six days
	// before it, so the cutoff day itself is retained.
	cutoff, err := retentionCutoff(days)
	if err != nil {
		log.Printf("WARN: retention skipped, current calendar unavailable: %v", err)
		return
	}

	tx, err := db.Begin()
	if err != nil {
		log.Printf("WARN: EnforceRetention begin tx: %v", err)
		return
	}
	defer tx.Rollback()
	state, _, err := readRetentionClock(tx)
	if err != nil {
		log.Printf("WARN: retention skipped, clock state unreadable: %v", err)
		return
	}
	if state.Incident != nil {
		log.Printf("INFO: retention skipped: clock incident %q is awaiting review", state.Incident.ID)
		return
	}
	if state.RetentionHold {
		log.Printf("INFO: retention skipped: history is held after a clock change; review cleanup to resume")
		return
	}

	queries := []string{
		"DELETE FROM sessions WHERE date < ?",
		"DELETE FROM apps_daily WHERE date < ?",
		"DELETE FROM browsing_daily WHERE date < ?",
	}
	for _, q := range queries {
		if _, err := tx.Exec(q, cutoff); err != nil {
			log.Printf("WARN: EnforceRetention exec: %v", err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("WARN: EnforceRetention commit: %v", err)
		return
	}

	if _, err := db.Exec("PRAGMA incremental_vacuum"); err != nil {
		log.Printf("WARN: incremental_vacuum failed: %v", err)
	}
}

func ClearAllTrackingData() error {
	id, err := backupID()
	if err != nil {
		return err
	}
	_, err = ResetTrackingData(id, false)
	return err
}
