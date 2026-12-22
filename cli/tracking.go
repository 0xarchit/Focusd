package cli

import (
	"errors"
	"fmt"
	"focusd/coreapi"
	"focusd/system"
	"focusd/ui"
	"os"
	"path/filepath"
	"time"
)

func runStart() {
	if err := startDaemonProcess(); err != nil {
		ui.PrintError(err.Error())
		os.Exit(1)
	}
}

func daemonDirectory() (string, error) {
	exePath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve current executable: %w", err)
	}
	return filepath.Dir(exePath), nil
}

func startDaemonProcess() error {
	if response, err := coreapi.Call(coreapi.Request{Command: "status"}); err == nil && response.OK {
		ui.PrintInfo("focusd is already running.")
		return nil
	}
	dir, err := daemonDirectory()
	if err != nil {
		return err
	}
	count, err := system.CountInstancesInDirChecked(system.DaemonProcessName, dir)
	if err != nil {
		return fmt.Errorf("could not determine daemon state: %w", err)
	}
	if count >= 1 {
		return fmt.Errorf("focusd process exists but authenticated control is unavailable; check its startup status")
	}

	pid, err := system.StartDaemon()
	if err != nil {
		return fmt.Errorf("failed to start background process: %w", err)
	}
	ready := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		response, callErr := coreapi.Call(coreapi.Request{Command: "status"})
		if callErr == nil && response.OK {
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		return fmt.Errorf("background process %d did not publish an authenticated ready endpoint", pid)
	}

	ui.PrintOK("focusd started in background")
	fmt.Printf("Process ID: %d\n", pid)
	fmt.Println()
	fmt.Println("Tracking is now active. You can close this terminal.")
	fmt.Println("Use 'focusd status' to check tracking status.")
	fmt.Println("Use 'focusd stop' to stop tracking.")
	return nil
}

const (
	stopRetryWindow   = 30 * time.Second
	stopRetryInterval = 250 * time.Millisecond
)

// errDaemonUnresponsive reports that stop got no answer and daemon state could
// not be confirmed for the whole retry window. Only this outcome may justify a
// forced kill.
var errDaemonUnresponsive = errors.New("focusd daemon is not responding")

// errDaemonStillRunning reports that stop got no answer while the daemon
// process stayed alive. It may still be processing the request, so it must not
// be killed.
var errDaemonStillRunning = errors.New("focusd daemon is still running")

// stopDaemon asks the daemon to stop. A busy reply means a reset owns the
// database; the daemon will accept the stop when it finishes, so retry for a
// bounded period instead of killing it mid-backup. Any other daemon rejection
// (failed or guarded) is final.
//
// A transport error - including the client's connection deadline - proves
// nothing about the daemon: the request may be queued behind a slow database
// operation, or the reply may have been lost after it was applied. The daemon
// state decides instead. While it is alive or still processing, retry stop
// within the same bounded window. A forced kill is allowed only when no probe
// ever confirmed the daemon alive and the state check kept failing for the
// whole window (errDaemonUnresponsive): one confirmed sighting is enough to
// make the outcome uncertain (errDaemonStillRunning), even if a later probe is
// inconclusive.
func stopDaemon(call func(coreapi.Request) (coreapi.Response, error), probe func() coreapi.DaemonLiveness, now func() time.Time, wait func(time.Duration)) (coreapi.Response, error) {
	// sawAlive preserves liveness evidence across the retry window. Without
	// it, an alive-then-unknown probe sequence would be classified from the
	// last probe alone and could authorize killing a daemon that was seen
	// running moments earlier.
	sawAlive := false
	deadline := now().Add(stopRetryWindow)
	for {
		response, err := call(coreapi.Request{Command: "stop"})
		if err == nil {
			return response, nil
		}
		var rpcError *coreapi.RPCError
		if errors.As(err, &rpcError) {
			if rpcError.Response.State != "busy" || !now().Before(deadline) {
				return rpcError.Response, err
			}
			wait(stopRetryInterval)
			continue
		}
		switch probe() {
		case coreapi.DaemonStopped:
			return response, err
		case coreapi.DaemonAlive:
			sawAlive = true
		}
		if !now().Before(deadline) {
			if sawAlive {
				return response, fmt.Errorf("%w: %w", errDaemonStillRunning, err)
			}
			return response, fmt.Errorf("%w: %w", errDaemonUnresponsive, err)
		}
		wait(stopRetryInterval)
	}
}

func runStop() {
	response, stopErr := stopDaemon(coreapi.Call, coreapi.ProbeDaemon, time.Now, time.Sleep)
	if stopErr == nil {
		if response.State == "deferred" {
			ui.PrintInfo("focusd is finishing a database operation; it will stop when that completes.")
		} else {
			ui.PrintOK("focusd stopped gracefully")
		}
		return
	}
	var rpcError *coreapi.RPCError
	if errors.As(stopErr, &rpcError) {
		switch rpcError.Response.State {
		case "failed", "guarded":
			ui.PrintError(fmt.Sprintf("Focusd is shutting down with a warning: %s", rpcError.Error()))
		default:
			ui.PrintError(fmt.Sprintf("focusd did not stop: %s", rpcError.Error()))
		}
		os.Exit(1)
	}
	if errors.Is(stopErr, errDaemonStillRunning) {
		ui.PrintError("focusd did not stop: the daemon is still running and may still be finishing the request; it was not killed.")
		os.Exit(1)
	}
	dir, err := daemonDirectory()
	if err != nil {
		ui.PrintError(err.Error())
		os.Exit(1)
	}
	count, err := system.CountInstancesInDirChecked(system.DaemonProcessName, dir)
	if err != nil {
		ui.PrintError(fmt.Sprintf("Could not determine daemon state: %v", err))
		os.Exit(1)
	}
	if count < 1 {
		ui.PrintInfo("focusd is not running.")
		return
	}
	if !errors.Is(stopErr, errDaemonUnresponsive) {
		// A daemon process exists but the stop was not confirmed. Killing it
		// could abort a database operation whose reply was merely lost.
		ui.PrintError(fmt.Sprintf("Could not reach focusd: %v; it was not killed.", stopErr))
		os.Exit(1)
	}

	if err := system.KillInstancesInDir(system.DaemonProcessName, dir); err != nil {
		ui.PrintError(fmt.Sprintf("Could not stop focusd completely: %v", err))
		os.Exit(1)
	} else {
		ui.PrintOK("focusd stopped (forced)")
	}
}
