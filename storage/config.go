package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	configKeyRetentionDays    = "retention_days"
	configKeyPaused           = "tracking_paused"
	configKeyTrackingInterval = "tracking_interval_seconds"

	DefaultRetentionDays = 7
	MaxRetentionDays     = 365
	MinRetentionDays     = 1

	DefaultTrackingIntervalSeconds = 5
	MinTrackingIntervalSeconds     = 1
	MaxTrackingIntervalSeconds     = 60
)

func GetConfig(key string) (string, error) {
	if db == nil {
		return "", fmt.Errorf("database not initialized")
	}
	var value string
	err := db.QueryRow("SELECT value FROM config WHERE key = ?", key).Scan(&value)
	if err != nil {
		return "", err
	}
	return value, nil
}

func SetConfig(key, value string) error {
	if db == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := db.Exec(`
		INSERT INTO config (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, key, value, time.Now().Unix())
	return err
}

func CompareAndSwapConfig(key, oldValue, newValue string) (bool, error) {
	if db == nil {
		return false, fmt.Errorf("database not initialized")
	}

	// If the row doesn't exist yet, try to insert it if oldValue is empty
	if oldValue == "" {
		res, err := db.Exec(`
			INSERT INTO config (key, value, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO NOTHING
		`, key, newValue, time.Now().Unix())
		if err != nil {
			return false, err
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		if rows > 0 {
			return true, nil
		}
		// If insert did nothing, row exists. Fall through to update check
	}

	res, err := db.Exec(`
		UPDATE config SET value = ?, updated_at = ? WHERE key = ? AND value = ?
	`, newValue, time.Now().Unix(), key, oldValue)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// GetRetentionDays returns the configured retention window for display. A
// failed read falls back to the default; enforcement must use
// resolveRetentionDays instead, so a transient failure never prunes history
// down to the default window.
func GetRetentionDays() int {
	days, err := resolveRetentionDays()
	if err != nil {
		return DefaultRetentionDays
	}
	return days
}

// ConfiguredRetentionDays reports the retention window that is actually
// stored, and an error when the stored value is invalid. Unlike
// GetRetentionDays it never substitutes the default: a status display must not
// claim the default is in effect while enforcement refuses to prune.
func ConfiguredRetentionDays() (int, error) {
	return resolveRetentionDays()
}

// resolveRetentionDays reads the retention window and distinguishes "not set"
// from "unreadable". A missing row means the default. A stored value that does
// not parse or is out of range is an error, not the default: falling back to
// the default would let EnforceRetention irreversibly prune the history down to
// 7 days. The setter clamps, so values written through the app are always valid.
func resolveRetentionDays() (int, error) {
	value, err := GetConfig(configKeyRetentionDays)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultRetentionDays, nil
	}
	if err != nil {
		return 0, err
	}
	days, perr := strconv.Atoi(strings.TrimSpace(value))
	if perr != nil {
		return 0, fmt.Errorf("invalid %s value %q: %w", configKeyRetentionDays, value, perr)
	}
	if days < MinRetentionDays || days > MaxRetentionDays {
		return 0, fmt.Errorf("invalid %s value %d: must be between %d and %d",
			configKeyRetentionDays, days, MinRetentionDays, MaxRetentionDays)
	}
	return days, nil
}

func SetRetentionDays(days int) error {
	if days < MinRetentionDays {
		days = MinRetentionDays
	}
	if days > MaxRetentionDays {
		days = MaxRetentionDays
	}
	return SetConfig(configKeyRetentionDays, strconv.Itoa(days))
}

func IsPaused() bool {
	value, err := GetConfig(configKeyPaused)
	return err == nil && value == "true"
}

func SetPaused(paused bool) error {
	return SetConfig(configKeyPaused, strconv.FormatBool(paused))
}

func GetTrackingIntervalSeconds() int {
	value, err := GetConfig(configKeyTrackingInterval)
	if err != nil {
		return DefaultTrackingIntervalSeconds
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds < MinTrackingIntervalSeconds || seconds > MaxTrackingIntervalSeconds {
		return DefaultTrackingIntervalSeconds
	}
	return seconds
}
