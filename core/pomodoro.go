package core

import (
	"errors"
	"fmt"
	"focusd/coreapi"
	"focusd/system"
)

// pomodoroNotify is the toast channel for timer completion; tests swap it.
var pomodoroNotify = func(title, msg string) bool {
	return showNotification(notifyContext, title, msg)
}

// CheckPomodoroCompletion finishes an expired pomodoro and notifies through
// the toast channel. The daemon calls it on every tick. The CLI (status read)
// and the TUI (periodic refresh) call it only while the daemon is stopped, so
// a timer still completes without waiting forever and the alert goes out once.
func CheckPomodoroCompletion() {
	profileLock, err := system.AcquireProfileLock()
	if err != nil {
		return
	}
	defer profileLock.Close()
	guard, err := NewClockGuard()
	if err != nil {
		return
	}
	sample, err := system.ReadClockSample()
	if err != nil {
		return
	}
	if _, err := guard.Observe(sample, true); err != nil {
		return
	}
	coreapi.CheckPomodoroAndNotify(pomodoroNotify)
}

// Timer IPC is a variable so tests can simulate a stale endpoint and a daemon
// rejection without a live daemon.
var (
	pomodoroEndpoint = coreapi.ReadEndpoint
	pomodoroCall     = coreapi.Call
)

// ChangePomodoro routes active-daemon writes through its clock controller and
// owns the profile while changing a timer with the daemon stopped.
func ChangePomodoro(start bool, minutes int) error {
	command := "timer-stop"
	var original string
	if start {
		command = "timer-start"
	} else {
		// A missing or unreadable snapshot rules out a stale-endpoint
		// fallback, but the running daemon can still handle the request.
		original, _ = coreapi.ReadStoredPomodoro()
	}
	var stoppedErr error
	if endpoint, err := pomodoroEndpoint(); err == nil {
		response, err := pomodoroCall(coreapi.Request{Command: command, DurationMinutes: minutes, Generation: endpoint.Generation})
		if err == nil {
			if !response.OK {
				return fmt.Errorf("%s", response.Error)
			}
			return nil
		}
		var rpcError *coreapi.RPCError
		if errors.As(err, &rpcError) {
			// The daemon answered and refused the change; keep its message
			// instead of writing the timer behind its back.
			return err
		}
		// Call only reports ErrDaemonStopped before sending. A lost reply
		// may follow a committed change, so replay could modify another timer.
		var uncertain *coreapi.IPCOutcomeError
		if errors.As(err, &uncertain) || !errors.Is(err, coreapi.ErrDaemonStopped) {
			return fmt.Errorf("timer change outcome is unknown: %w", err)
		}
		if !start && original == "" {
			return err
		}
		stoppedErr = err
	}
	profileLock, err := system.AcquireProfileLock()
	if err != nil {
		return fmt.Errorf("timer writer is busy: %w", err)
	}
	defer profileLock.Close()
	if !start && stoppedErr != nil {
		stopped, err := coreapi.StopPomodoroIfUnchanged(original)
		if err != nil {
			return err
		}
		if !stopped {
			return fmt.Errorf("%w: timer changed during shutdown, check the current timer", stoppedErr)
		}
		return nil
	}
	guard, err := NewClockGuard()
	if err != nil {
		return err
	}
	if !start {
		return coreapi.StopPomodoro()
	}
	sample, err := system.ReadClockSample()
	if err != nil {
		return err
	}
	if _, err := guard.Observe(sample, true); err != nil {
		return err
	}
	return coreapi.StartPomodoro(minutes)
}
