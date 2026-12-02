package core

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"focusd/coreapi"
	"focusd/storage"
	"focusd/system"
	"net"
	"testing"
	"time"
)

func testController(t *testing.T) *daemonController {
	t.Helper()
	setupTestDB(t)
	guard, err := NewClockGuard()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tracker := &Tracker{ctx: ctx, cancel: cancel, ipcToken: "test-token"}
	c := &daemonController{tracker: tracker, guard: guard, generation: "test-generation", requests: make(chan controllerRequest, controllerQueueSize), clients: make(map[string]clientLease), confirmations: make(map[string]resetConfirmation), operations: make(map[string]coreapi.Response)}
	tracker.controller = c
	return c
}
func controllerCommand(command string) coreapi.Request {
	return coreapi.Request{Version: coreapi.ProtocolVersion, Command: command, Token: "test-token", Generation: "test-generation", RequestID: "request-1"}
}
func TestControllerRejectsStaleDecisionAndResetConfirmation(t *testing.T) {
	c := testController(t)
	request := controllerCommand("clock-resolve")
	request.IncidentID = "missing"
	request.Revision = 1
	request.Action = "continue"
	if response := c.handle(request); response.OK {
		t.Fatal("stale clock choice accepted")
	}
	request = controllerCommand("reset")
	response := c.handle(request)
	if !response.OK || response.State != "confirmation-required" {
		t.Fatalf("reset confirmation missing: %+v", response)
	}
	request.Confirm = true
	request.ConfirmToken = "wrong"
	if response = c.handle(request); response.OK || c.busy {
		t.Fatal("incorrect confirmation started reset")
	}
}
func TestControllerLeaseExpiryAndShutdown(t *testing.T) {
	c := testController(t)
	request := controllerCommand("tui-register")
	request.ClientID = "client-1"
	request.PID = 123
	request.BootID = "boot-1"
	request.LeaseSeconds = 10
	if response := c.handle(request); !response.OK {
		t.Fatal(response.Error)
	}
	if response := c.handle(controllerCommand("shutdown-clients")); !response.OK {
		t.Fatal(response.Error)
	}
	request.Command = "tui-renew"
	response := c.handle(request)
	var status daemonStatus
	_ = json.Unmarshal(response.Data, &status)
	if !status.Shutdown || status.ActiveClients != 1 {
		t.Fatalf("shutdown ownership missing: %s", response.Data)
	}
	lease := c.clients[request.ClientID]
	lease.expires = time.Now().Add(-time.Second)
	c.clients[request.ClientID] = lease
	if response = c.handle(request); response.OK {
		t.Fatal("expired client renewed without registration")
	}
}
func TestControllerQueueIsBounded(t *testing.T) {
	c := testController(t)
	for i := 0; i < controllerQueueSize; i++ {
		c.requests <- controllerRequest{}
	}
	response := c.tracker.SubmitRequest(controllerCommand("status"))
	if response.OK || response.Error != "daemon request queue is full" {
		t.Fatalf("unbounded queue response: %+v", response)
	}
}

func TestControllerRecoversFromTransientClockFailure(t *testing.T) {
	c := testController(t)
	c.readClockSample = func() (system.ClockSample, error) { return system.ClockSample{}, fmt.Errorf("sample unavailable") }
	c.observe(false)
	if !c.guarded || storage.TimeGuarded() {
		t.Fatal("sampling failure must fail the current tick without saving a warning")
	}
	c.readClockSample = system.ReadClockSample
	c.observe(false)
	if c.guarded || c.fault != "" {
		t.Fatal("next healthy sample did not resume tracking")
	}
}

func TestControllerTimerWritesRespectGuardAndBusyOperation(t *testing.T) {
	c := testController(t)
	c.readClockSample = func() (system.ClockSample, error) { return system.ClockSample{}, fmt.Errorf("invalid clock") }
	request := controllerCommand("timer-start")
	request.DurationMinutes = 25
	if response := c.handle(request); response.OK {
		t.Fatal("guarded timer started")
	}
	c.busy = true
	request = controllerCommand("timer-stop")
	if response := c.handle(request); response.OK || response.State != "busy" {
		t.Fatal("timer mutation bypassed reset worker")
	}
	c.busy = false
	if response := c.handle(request); !response.OK {
		t.Fatal("guarded timer stop rejected")
	}
}

func TestControllerCommittedResetReceiptIsAvailableDuringClockFault(t *testing.T) {
	c := testController(t)
	result := storage.ResetResult{Generation: 1, BackupPath: "verified-backup"}
	encoded, _ := json.Marshal(result)
	if err := storage.SetConfig("reset_result:old-request", string(encoded)); err != nil {
		t.Fatal(err)
	}
	c.enterGuard(ClockEvent{}, fmt.Errorf("new clock warning"))
	request := controllerCommand("clock-resolve")
	request.RequestID = "old-request"
	request.Action = "reset"
	request.Confirm = true
	request.IncidentID = "old-incident"
	request.Revision = 1
	response := c.handle(request)
	if !response.OK || response.State != "completed" || c.busy {
		t.Fatalf("committed retry was not reconciled: %+v", response)
	}
	if c.fault == "" {
		t.Fatal("receipt lookup cleared a sampling fault")
	}
	request = controllerCommand("operation-status")
	request.OperationID = "old-request"
	if response = c.handle(request); !response.OK || response.State != "completed" {
		t.Fatalf("restart receipt missing: %+v", response)
	}
}

func TestControllerNormalStopPreservesTimer(t *testing.T) {
	c := testController(t)
	state := &coreapi.PomodoroState{Active: true, StartTime: time.Now(), Duration: 25}
	if err := coreapi.SavePomodoroState(state); err != nil {
		t.Fatal(err)
	}
	response := c.handle(controllerCommand("stop"))
	if !response.OK {
		t.Fatal(response.Error)
	}
	if !coreapi.LoadPomodoroStateFresh().Active {
		t.Fatal("normal daemon stop cancelled timer")
	}
}

func TestSubmittedStopRepliesBeforeCancellation(t *testing.T) {
	c := testController(t)
	request := controllerCommand("stop")
	go func() { queued := <-c.requests; c.processRequest(queued) }()
	response := c.tracker.SubmitRequest(request)
	if !response.OK || response.Error != "" || response.RequestID != request.RequestID {
		t.Fatalf("stop acknowledgement lost: %+v", response)
	}
	select {
	case <-c.tracker.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("acknowledged stop did not stop controller")
	}
}

func TestAuthenticatedStopWritesSocketAcknowledgement(t *testing.T) {
	c := testController(t)
	server, client := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() { c.tracker.handleIPCConnection(server); close(done) }()
	go func() { queued := <-c.requests; c.processRequest(queued) }()
	request := controllerCommand("stop")
	encoded, _ := json.Marshal(request)
	if _, err := client.Write(append(encoded, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(client).ReadBytes('\n')
	if err != nil {
		t.Fatalf("stop socket closed before ACK: %v", err)
	}
	var response coreapi.Response
	if err = json.Unmarshal(line, &response); err != nil || !response.OK || response.RequestID != request.RequestID {
		t.Fatalf("stop socket acknowledgement invalid: %s", line)
	}
	<-done
}
