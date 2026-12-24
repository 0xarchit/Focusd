package coreapi

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"focusd/storage"
	"focusd/system"

	"golang.org/x/sys/windows"
)

// ExportFormat identifies the supported usage file representation.
type ExportFormat string

const (
	ExportCSV  ExportFormat = "csv"
	ExportJSON ExportFormat = "json"
)

// ExportOptions exports all history when both dates are empty. Destination is
// an optional file path; the default is focusd_export.<format> in Downloads.
type ExportOptions struct {
	StartDate   string
	EndDate     string
	Format      ExportFormat
	Destination string
}

// ExportUsage writes usage atomically without exposing a partially written file.
func ExportUsage(options ExportOptions) (string, error) {
	path, err := exportPath(options)
	if err != nil {
		return "", err
	}
	stats, err := storage.GetAppStatsInRange(options.StartDate, options.EndDate)
	if err != nil {
		return "", fmt.Errorf("read export usage: %w", err)
	}
	stats = ApplyDisplayOverrides(stats)
	write := func(w io.Writer) error {
		return writeUsage(w, options.Format, stats)
	}
	err = writeLocalUsageExport(path, write)
	if options.Destination == "" && errors.Is(err, system.ErrPrivateFileDestination) {
		profile := os.Getenv("USERPROFILE")
		if filepath.IsAbs(profile) {
			fallback := filepath.Join(profile, "Downloads", filepath.Base(path))
			if !strings.EqualFold(path, fallback) {
				if fallbackErr := writeLocalUsageExport(fallback, write); fallbackErr == nil {
					return fallback, nil
				} else {
					err = errors.Join(err, fmt.Errorf("profile Downloads: %w", fallbackErr))
				}
			}
		}
	}
	if err != nil {
		return "", fmt.Errorf("write export: %w", err)
	}
	return path, nil
}

var exportDriveType = windows.GetDriveType

func writeLocalUsageExport(path string, write func(io.Writer) error) error {
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' {
		return fmt.Errorf("%w: usage export requires a local drive", system.ErrPrivateFileDestination)
	}
	root, err := windows.UTF16PtrFromString(volume + `\`)
	if err != nil {
		return fmt.Errorf("%w: %w", system.ErrPrivateFileDestination, err)
	}
	switch exportDriveType(root) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
		return system.WritePrivateFileAtomic(path, write)
	default:
		return fmt.Errorf("%w: usage export requires a local writable drive", system.ErrPrivateFileDestination)
	}
}

func exportPath(options ExportOptions) (string, error) {
	if options.Format != ExportCSV && options.Format != ExportJSON {
		return "", fmt.Errorf("unsupported export format %q", options.Format)
	}
	if (options.StartDate == "") != (options.EndDate == "") {
		return "", fmt.Errorf("provide both export range dates or neither")
	}
	if options.StartDate != "" {
		for _, value := range []string{options.StartDate, options.EndDate} {
			date, err := time.Parse("2006-01-02", value)
			if err != nil || date.Format("2006-01-02") != value {
				return "", fmt.Errorf("invalid export date %q; use YYYY-MM-DD", value)
			}
		}
		if options.StartDate > options.EndDate {
			return "", fmt.Errorf("export start date must not be after end date")
		}
	}
	path := options.Destination
	if path == "" {
		dir, err := downloadsDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(dir, "focusd_export."+string(options.Format))
	}
	if !strings.EqualFold(filepath.Ext(path), "."+string(options.Format)) {
		return "", fmt.Errorf("export extension must match %s format", options.Format)
	}
	return filepath.Abs(path)
}

// downloadsDir resolves the default export directory. It is a variable so the
// relocated-Downloads case can be unit tested without touching the real shell.
var downloadsDir = func() (string, error) {
	return resolveDownloadsDir(knownDownloadsPath, os.Getenv("USERPROFILE"))
}

// knownDownloadsPath asks the shell for the real Downloads known folder. Users
// can relocate it (for example to another drive), so joining
// %USERPROFILE%\Downloads is only a fallback.
func knownDownloadsPath() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_Downloads, 0)
}

func resolveDownloadsDir(known func() (string, error), profile string) (string, error) {
	if path, err := known(); err == nil && filepath.IsAbs(path) && !strings.HasPrefix(filepath.VolumeName(path), `\\`) {
		return path, nil
	}
	if profile == "" {
		return "", fmt.Errorf("USERPROFILE not set")
	}
	return filepath.Join(profile, "Downloads"), nil
}

func writeUsage(w io.Writer, format ExportFormat, stats []storage.AppDailyStat) error {
	if format == ExportJSON {
		if stats == nil {
			stats = []storage.AppDailyStat{}
		}
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(stats)
	}
	if format != ExportCSV {
		return fmt.Errorf("unsupported export format %q", format)
	}
	writer := csv.NewWriter(w)
	if err := writer.Write([]string{"Date", "App Name", "Executable", "Duration (seconds)", "Open Count"}); err != nil {
		return err
	}
	for _, app := range stats {
		if err := writer.Write([]string{
			csvLiteralText(app.Date),
			csvLiteralText(app.AppName),
			csvLiteralText(app.ExeName),
			strconv.Itoa(app.TotalDurationSecs),
			strconv.Itoa(app.OpenCount),
		}); err != nil {
			return err
		}
	}
	writer.Flush()
	return writer.Error()
}

func csvLiteralText(value string) string {
	for _, r := range value {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "'" + value
		}
		if unicode.IsSpace(r) {
			continue
		}
		if strings.ContainsRune("=+-@", r) {
			return "'" + value
		}
		break
	}
	return value
}
