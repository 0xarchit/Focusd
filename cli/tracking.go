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
	if count == 0 {
		if _, err := system.StartDaemon(); err != nil {
			return fmt.Errorf("failed to start background process: %w", err)
		}
	}
	control := shutdownControl{endpoint: coreapi.ReadEndpoint, probe: coreapi.CallWithTimeout, now: time.Now, wait: time.Sleep}
	pid, err := control.waitForReady(filepath.Join(dir, system.DaemonProcessName))
	if err != nil {
		return err
	}

	ui.PrintOK("focusd started in background")
	fmt.Printf("Process ID: %d\n", pid)
	fmt.Println()
	fmt.Println("Tracking is now active. You can close this terminal.")
	fmt.Println("Use 'focusd status' to check tracking status.")
	fmt.Println("Use 'focusd stop' to stop tracking.")
	return nil
}

// stopDaemon sends one generation-bound request. If its reply is lost, a
// fresh stop could be accepted after a reset that rejected the first request.
func stopDaemon(generation string, call func(coreapi.Request) (coreapi.Response, error)) (coreapi.Response, error) {
	if generation == "" {
		return coreapi.Response{}, fmt.Errorf("daemon generation is unavailable")
	}
	return call(coreapi.Request{Command: "stop", Generation: generation})
}

func runStop() {
	endpoint, err := coreapi.ReadEndpoint()
	if os.IsNotExist(err) {
		dir, dirErr := daemonDirectory()
		if dirErr == nil {
			count, countErr := system.CountInstancesInDirChecked(system.DaemonProcessName, dir)
			if countErr == nil && count == 0 {
				ui.PrintInfo("focusd is not running.")
				return
			}
		}
	}
	if err != nil {
		ui.PrintError(fmt.Sprintf("Could not identify Focusd daemon: %v", err))
		os.Exit(1)
	}

	response, stopErr := stopDaemon(endpoint.Generation, coreapi.Call)
	if stopErr == nil {
		if warning := response.StopWarning(nil); warning != "" {
			ui.PrintWarn("Focusd accepted shutdown with a tracking warning: " + warning)
			if response.State == "guarded" || response.State == "failed" {
				os.Exit(1)
			}
		}
		if response.State == "deferred" {
			ui.PrintInfo("Focusd will stop after the database operation finishes.")
		} else {
			ui.PrintOK("Focusd shutdown requested.")
		}
		return
	}
	var rpcError *coreapi.RPCError
	if errors.As(stopErr, &rpcError) {
		if coreapi.StopAccepted(stopErr) {
			ui.PrintError(fmt.Sprintf("Focusd is shutting down with a warning: %s", rpcError.Error()))
		} else {
			ui.PrintError(fmt.Sprintf("Focusd did not stop: %s", rpcError.Error()))
		}
	} else {
		ui.PrintError(fmt.Sprintf("Could not confirm Focusd shutdown: %v. Run 'focusd status' before retrying.", stopErr))
	}
	os.Exit(1)
}
