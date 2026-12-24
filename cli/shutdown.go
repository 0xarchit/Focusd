package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"focusd/coreapi"
	"focusd/system"
)

const (
	installerStartupTimeout  = 6 * time.Second
	installerShutdownTimeout = 10 * time.Second
)

var (
	errTrackingRestored        = errors.New("tracking was restored")
	errTrackingNeedsStart      = errors.New("run 'focusd start' to resume tracking")
	errRecoveryExitUnconfirmed = errors.New("Focusd daemon exit could not be confirmed. A restart was not attempted. If tracking stops, run 'focusd start'")
)

type shutdownControl struct {
	endpoint func() (coreapi.Endpoint, error)
	call     func(coreapi.Request) (coreapi.Response, error)
	probe    func(coreapi.Request, time.Duration) (coreapi.Response, error)
	count    func(string, string) (int, error)
	now      func() time.Time
	wait     func(time.Duration)
	start    func(string) (uint32, error)
	stopWarn func(string)
}

func runShutdownClients(args []string) {
	uninstall := len(args) == 5 && args[4] == "--uninstall"
	if (len(args) != 4 && !uninstall) || args[2] != "--install-dir" {
		fmt.Fprintln(os.Stderr, "Usage: focusd shutdown-clients --install-dir <absolute directory> [--uninstall]")
		os.Exit(1)
	}
	var stoppedWithWarning bool
	control := shutdownControl{
		stopWarn: func(warning string) {
			stoppedWithWarning = true
			fmt.Fprintln(os.Stderr, "Focusd accepted shutdown with a tracking warning:", warning)
		},
		endpoint: coreapi.ReadEndpoint,
		call:     coreapi.Call,
		probe:    coreapi.CallWithTimeout,
		count:    system.CountInstancesInDirChecked,
		now:      time.Now,
		wait:     time.Sleep,
		start:    system.StartUpdateDaemon,
	}
	if err := control.prepare(args[3]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errTrackingRestored) {
			os.Exit(5)
		}
		if errors.Is(err, errTrackingNeedsStart) || errors.Is(err, errRecoveryExitUnconfirmed) {
			os.Exit(3)
		}
		os.Exit(1)
	}
	if uninstall && strings.EqualFold(filepath.Clean(args[3]), system.GetInstallDir()) {
		if err := system.CleanInstalledUpdateCache(); err != nil {
			fmt.Fprintf(os.Stderr, "could not clear completed update downloads: %v\n", err)
		}
	}
	if stoppedWithWarning {
		os.Exit(4) // Accepted and exited with a tracking warning.
	}
}

// prepare waits for terminal restoration before stopping the authenticated
// daemon. A legacy installation must be closed manually; it is never killed.
func (control shutdownControl) prepare(directory string) error {
	if !filepath.IsAbs(directory) || strings.TrimSpace(directory) != directory || strings.ContainsAny(directory, "\r\n\x00") {
		return fmt.Errorf("installation directory must be an absolute path")
	}
	directory = filepath.Clean(directory)
	var endpoint coreapi.Endpoint
	startupDeadline := control.now().Add(installerStartupTimeout)
	for {
		clients, err := control.count("focusd.exe", directory)
		if err != nil {
			return fmt.Errorf("verify Focusd terminals: %w", err)
		}
		daemons, err := control.count(system.DaemonProcessName, directory)
		if err != nil {
			return fmt.Errorf("verify Focusd daemon: %w", err)
		}
		if clients == 0 && daemons == 0 {
			return nil
		}
		endpoint, err = control.endpoint()
		if err == nil {
			break
		}
		// A newly launched daemon can be visible before publishing its
		// endpoint. A legacy or inaccessible daemon still requires a manual stop.
		if daemons == 0 || !os.IsNotExist(err) || !control.now().Before(startupDeadline) {
			return fmt.Errorf("close Focusd terminals and stop the old daemon manually, then retry; authenticated shutdown unavailable: %w", err)
		}
		control.wait(100 * time.Millisecond)
	}
	if !strings.EqualFold(filepath.Clean(filepath.Dir(endpoint.ExePath)), directory) {
		return fmt.Errorf("the running profile daemon belongs to another directory; close Focusd in %s manually, then retry", directory)
	}
	if _, err := control.request(endpoint, "shutdown-clients"); err != nil {
		return fmt.Errorf("request Focusd terminal cleanup: %w", err)
	}
	deadline := control.now().Add(installerShutdownTimeout)
	for {
		response, err := control.request(endpoint, "status")
		if err != nil {
			return fmt.Errorf("verify terminal cleanup: %w", err)
		}
		var status struct {
			ActiveClients *int `json:"active_clients"`
		}
		if err := json.Unmarshal(response.Data, &status); err != nil || status.ActiveClients == nil || *status.ActiveClients < 0 {
			return fmt.Errorf("daemon did not provide valid terminal cleanup status")
		}
		clients, err := control.count("focusd.exe", directory)
		if err != nil {
			return fmt.Errorf("verify terminal process exit: %w", err)
		}
		if *status.ActiveClients == 0 && clients == 0 {
			break
		}
		if !control.now().Before(deadline) {
			return fmt.Errorf("a Focusd terminal has not exited; close it manually and retry")
		}
		control.wait(100 * time.Millisecond)
	}
	stop, stopErr := control.request(endpoint, "stop")
	var uncertain *coreapi.IPCOutcomeError
	if !coreapi.StopAccepted(stopErr) && !errors.As(stopErr, &uncertain) {
		return fmt.Errorf("stop Focusd daemon: %w", stopErr)
	}
	if coreapi.StopAccepted(stopErr) {
		warning := stop.StopWarning(stopErr)
		stopErr = control.waitForExit(directory, true, installerShutdownTimeout)
		if warning != "" && control.stopWarn != nil {
			control.stopWarn(warning)
		}
		if stopErr == nil {
			return nil
		}
	}
	// The installer will abort before modifying files. Wait for any pending
	// shutdown before restoring the old daemon.
	err := fmt.Errorf("installation cancelled during Focusd shutdown: %w", stopErr)
	if restoreErr := control.restoreTracking(endpoint.ExePath); restoreErr != nil {
		return errors.Join(err, restoreErr)
	}
	return errors.Join(err, errTrackingRestored)
}

func (control shutdownControl) waitForExit(directory string, includeTerminals bool, timeout time.Duration) error {
	deadline := control.now().Add(timeout)
	for {
		daemons, err := control.count(system.DaemonProcessName, directory)
		if err != nil {
			return fmt.Errorf("verify daemon process exit: %w", err)
		}
		clients := 0
		if includeTerminals {
			clients, err = control.count("focusd.exe", directory)
			if err != nil {
				return fmt.Errorf("verify terminal process exit: %w", err)
			}
		}
		if daemons == 0 && clients == 0 {
			return nil
		}
		if !control.now().Before(deadline) {
			return fmt.Errorf("Focusd processes have not exited after %s", timeout)
		}
		control.wait(100 * time.Millisecond)
	}
}

func (control shutdownControl) restoreTracking(exePath string) error {
	recovery := control
	recovery.count = control.countForRecovery
	if err := recovery.waitForExit(filepath.Dir(exePath), false, time.Minute); err != nil {
		return fmt.Errorf("%w (%w)", errRecoveryExitUnconfirmed, err)
	}
	_, err := control.start(exePath)
	if err != nil {
		return fmt.Errorf("could not restart Focusd: %w. %w", err, errTrackingNeedsStart)
	}
	if _, err := control.waitForReady(exePath); err != nil {
		return fmt.Errorf("restarted Focusd did not become ready: %w. %w", err, errTrackingNeedsStart)
	}
	return nil
}

func (control shutdownControl) countForRecovery(name, directory string) (int, error) {
	count, err := control.count(name, directory)
	if err == nil || count > 0 {
		return count, nil
	}
	// An unresolved same-name process can belong to another profile. Use the
	// profile writer lock during recovery to tell whether this profile is free.
	// The replacement daemon must acquire the same lock before opening SQLite.
	lock, lockErr := system.AcquireProfileLock()
	if errors.Is(lockErr, system.ErrProfileInUse) {
		return 1, nil
	}
	if lockErr != nil {
		return 0, errors.Join(err, lockErr)
	}
	return 0, lock.Close()
}

func (control shutdownControl) waitForReady(exePath string) (int, error) {
	deadline := control.now().Add(10 * time.Second)
	var lastErr error = os.ErrDeadlineExceeded
	for control.now().Before(deadline) {
		if pid, err := control.probeReady(exePath, deadline); err == nil {
			return pid, nil
		} else {
			lastErr = err
		}
		if remaining := deadline.Sub(control.now()); remaining > 0 {
			control.wait(min(remaining, 100*time.Millisecond))
		}
	}
	return 0, fmt.Errorf("no matching daemon reported authenticated readiness: %w", lastErr)
}

func (control shutdownControl) probeReady(exePath string, deadline time.Time) (int, error) {
	endpoint, err := control.endpoint()
	if err != nil {
		return 0, err
	}
	if endpoint.PID <= 0 ||
		!strings.EqualFold(filepath.Clean(endpoint.ExePath), filepath.Clean(exePath)) {
		return 0, fmt.Errorf("published endpoint does not identify a matching daemon")
	}
	remaining := deadline.Sub(control.now())
	if remaining <= 0 {
		return 0, os.ErrDeadlineExceeded
	}
	response, err := control.probe(coreapi.Request{Command: "status", Generation: endpoint.Generation}, remaining)
	if err != nil {
		return 0, err
	}
	if control.now().After(deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	var status struct {
		PID     int    `json:"pid"`
		ExePath string `json:"exe_path"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(response.Data, &status); err != nil {
		return 0, err
	}
	if !response.OK || response.Generation != endpoint.Generation || status.PID != endpoint.PID ||
		!strings.EqualFold(filepath.Clean(status.ExePath), filepath.Clean(endpoint.ExePath)) {
		return 0, fmt.Errorf("status response does not match the published daemon")
	}
	if status.Error != "" {
		return 0, errors.New(status.Error)
	}
	return endpoint.PID, nil
}

func (control shutdownControl) request(endpoint coreapi.Endpoint, command string) (coreapi.Response, error) {
	response, err := control.call(coreapi.Request{Command: command, Generation: endpoint.Generation})
	warning := command == "stop" && err != nil && coreapi.StopAccepted(err)
	if err != nil && !warning {
		return response, err
	}
	if (!response.OK && !warning) || response.Version != coreapi.ProtocolVersion || response.Generation != endpoint.Generation {
		return response, fmt.Errorf("daemon shutdown response identity does not match")
	}
	return response, err
}
