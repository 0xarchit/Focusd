package tui

import (
	"testing"

	"focusd/coreapi"
)

// TestSettingsStopReturnsCommand pins that stopping the daemon from the TUI
// must hand back a command for the runtime to run, not perform the multi-second
// IPC round trip inline, which froze the UI. The command is deliberately not
// executed here - it would stop a real daemon if one is running.
func TestSettingsStopReturnsCommand(t *testing.T) {
	m := &Model{daemonActive: true}
	_, cmd := m.handleSettingsKey("space")
	if cmd == nil {
		t.Fatal("stopping the daemon should return a command")
	}
	if m.daemonActive != true {
		t.Error("the status should only change when the command reports back")
	}
}

func TestSettingsDeferredStopReportsPendingUntilStatusChanges(t *testing.T) {
	m := &Model{
		daemonActive:     true,
		daemonGeneration: "active-generation",
		operationPending: true,
		callIPC: func(request coreapi.Request) (coreapi.Response, error) {
			if request.Command != "stop" || request.Generation != "active-generation" {
				t.Fatalf("unexpected stop request: %+v", request)
			}
			return coreapi.Response{OK: true, State: "deferred"}, nil
		},
	}
	next, cmd := m.handleSettingsKey("space")
	msg := cmd()
	if followup := next.handleRPCResult(msg.(daemonRPCMsg)); followup == nil {
		t.Fatal("deferred stop should refresh daemon status")
	}
	if !next.daemonActive || !next.operationPending {
		t.Fatal("stop acceptance prematurely cleared daemon or reset state")
	}
	if len(next.toasts) != 1 || next.toasts[0].Kind != toastInfo ||
		next.toasts[0].Text != "Daemon will stop after the database operation finishes" {
		t.Fatalf("unexpected deferred stop feedback: %+v", next.toasts)
	}
}
