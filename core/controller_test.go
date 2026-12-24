package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"focusd/coreapi"
	"focusd/storage"
	"focusd/system"
	"net"
	"strings"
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

func TestControllerTracksWhileClockCheckpointWriteFails(test *testing.T) {
	controller := testController(test)
	start := time.Now().Add(-2 * time.Minute).Truncate(time.Second)
	before := testClockSample(start, 600, "boot")
	sample := before
	controller.readClockSample = func() (system.ClockSample, error) { return sample, nil }
	controller.observe(true)
	oldStart := start.AddDate(0, 0, -400)
	old := &storage.Session{AppName: "Old", ExeName: "old.exe", StartTime: oldStart, EndTime: oldStart.Add(time.Minute), DurationSecs: 60, Date: dateStr(oldStart)}
	if err := storage.InsertSessionWithDaily(old, ""); err != nil {
		test.Fatal(err)
	}
	previewResponse := controller.handle(controllerCommand("retention-preview"))
	if !previewResponse.OK {
		test.Fatal(previewResponse.Error)
	}
	confirm := controllerCommand("retention-confirm")
	confirm.ConfirmToken = controller.retention.Token

	started := start.Add(5 * time.Second)
	active := &activeSession{SessionID: "current", SliceID: sliceID("current", started), AppName: "App", ExeName: "app.exe", Date: dateStr(started), StartTime: started, SiteKnown: true}
	controller.tracker.currentSession = active
	attempts := 0
	controller.guard.saveState = func(state storage.ClockState) error {
		attempts++
		return errors.New("clock checkpoint write failed")
	}
	sample = testClockSample(start.Add(30*time.Second), 630, "boot")
	controller.observe(false)
	if controller.guarded || controller.fault != "" || controller.tracker.currentSession != active || !controller.guard.hasPendingCheckpoint() {
		test.Fatal("a failed clock checkpoint must keep the active session and only defer cleanup")
	}
	controller.enforceRetention()
	if exists, err := storage.SessionExists(old); err != nil || !exists {
		test.Fatalf("automatic cleanup ran with an unsaved clock checkpoint: exists=%t, err=%v", exists, err)
	}
	for _, request := range []coreapi.Request{controllerCommand("retention-preview"), confirm} {
		if response := controller.handle(request); response.OK || !strings.Contains(response.Error, "saving the clock checkpoint") {
			test.Fatalf("%s should reject the uncheckpointed state: %+v", request.Command, response)
		}
	}

	sample = testClockSample(start.Add(31*time.Second), 631, "boot")
	if response := controller.handle(controllerCommand("flush")); !response.OK {
		test.Fatal(response.Error)
	}
	if saved, err := storage.GetActiveSession(); err != nil || saved == nil || saved.SessionID != active.SessionID {
		test.Fatalf("active session was not checkpointed: %+v, %v", saved, err)
	}
	state, err := storage.GetClockState()
	if err != nil || state.Accepted == nil || !state.Accepted.WallUTC.Equal(before.WallUTC) || attempts != 1 {
		test.Fatalf("unexpected persisted checkpoint or retry before the deadline: %+v, attempts=%d, err=%v", state.Accepted, attempts, err)
	}
	if accepted := controller.guard.State().Accepted; accepted == nil || !accepted.WallUTC.Equal(sample.WallUTC) {
		test.Fatalf("latest valid sample was not accepted: %+v", accepted)
	}
	controller.guard.saveState = nil
	sample = testClockSample(start.Add(time.Minute), 660, "boot")
	controller.observe(false)
	state, err = storage.GetClockState()
	if err != nil || state.Accepted == nil || !state.Accepted.WallUTC.Equal(sample.WallUTC) || controller.guard.hasPendingCheckpoint() {
		test.Fatalf("checkpoint did not recover: %+v, %v", state.Accepted, err)
	}
	controller.enforceRetention()
	if exists, err := storage.SessionExists(old); err != nil || exists {
		test.Fatalf("automatic cleanup did not resume: exists=%t, err=%v", exists, err)
	}
}

func TestControllerReportsSessionWriteFailureUntilRecovery(test *testing.T) {
	controller := testController(test)
	now := time.Now().Truncate(time.Second)
	controller.tracker.pendingSessions = []*storage.Session{
		{AppName: "App", ExeName: "app.exe", StartTime: now, EndTime: now.Add(time.Second), DurationSecs: 1, Date: dateStr(now)},
	}
	controller.tracker.writeCheckpoint = func([]*storage.Session, *storage.ActiveSessionRecord) error {
		return errors.New("session write failed")
	}
	controller.tracker.flushPendingSessions()
	response := controller.handle(controllerCommand("status"))
	var status daemonStatus
	if err := json.Unmarshal(response.Data, &status); err != nil || !response.OK || !strings.Contains(status.Error, "session write failed") || controller.guarded {
		test.Fatalf("tracking write failure missing from status: %+v, %+v, %v", response, status, err)
	}
	controller.tracker.writeCheckpoint = nil
	controller.tracker.flushPendingSessions()
	response = controller.handle(controllerCommand("status"))
	status = daemonStatus{}
	if err := json.Unmarshal(response.Data, &status); err != nil || !response.OK || status.Error != "" {
		test.Fatalf("tracking error did not clear after recovery: %+v, %+v, %v", response, status, err)
	}
}

func TestControllerReportsRejectedIntervalsAfterRestart(t *testing.T) {
	c := testController(t)
	now := time.Now().Truncate(time.Second)
	c.tracker.pendingSessions = []*storage.Session{
		{SessionID: "rejected", AppName: "App", ExeName: "app.exe", StartTime: now.Add(-time.Minute), EndTime: now, DurationSecs: 1, Date: dateStr(now)},
	}
	if response := c.handle(controllerCommand("flush")); !response.OK || response.Error != "" || !strings.Contains(string(response.Data), "excluded from totals: 1") {
		t.Fatalf("initial flush hid the rejected interval: %+v", response)
	}
	if err := storage.Close(); err != nil {
		t.Fatal(err)
	}
	if err := storage.Init(); err != nil {
		t.Fatal(err)
	}
	c.tracker = &Tracker{ipcToken: "test-token"}
	for _, command := range []string{"status", "flush", "stop"} {
		response := c.handle(controllerCommand(command))
		var status daemonStatus
		if err := json.Unmarshal(response.Data, &status); err != nil ||
			!response.OK || response.Error != "" || !strings.Contains(status.Warning, "excluded from totals: 1") {
			t.Fatalf("%s after restart = %+v, warning=%q, err=%v", command, response, status.Warning, err)
		}
	}
	if !c.pendingStop {
		t.Fatal("checkpoint warning prevented daemon shutdown")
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
	for _, failCheckpoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("checkpoint failure=%t", failCheckpoint), func(t *testing.T) {
			c := testController(t)
			if failCheckpoint {
				c.tracker.writeCheckpoint = func([]*storage.Session, *storage.ActiveSessionRecord) error {
					return errors.New("disk full")
				}
			}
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
			if warning := response.StopWarning(nil); strings.Contains(warning, "disk full") != failCheckpoint {
				t.Fatalf("stop socket warning = %q", warning)
			}
			<-done
		})
	}
}

// TestFlushDoesNotAcknowledgeFailedPersistence pins L38: the flush receipt must
// report the write error instead of claiming success.
func TestFlushDoesNotAcknowledgeFailedPersistence(t *testing.T) {
	c := testController(t)
	c.tracker.writeCheckpoint = func([]*storage.Session, *storage.ActiveSessionRecord) error {
		return errors.New("disk full")
	}

	response := c.handle(controllerCommand("flush"))

	if response.OK || response.State != "failed" || !strings.Contains(response.Error, "save tracked activity: disk full") {
		t.Fatalf("flush acknowledged a failed write: %+v", response)
	}
}

func TestFlushReportsSuccessfulCheckpointRetry(t *testing.T) {
	c := testController(t)
	start := time.Now().Truncate(time.Second)
	c.tracker.pendingSessions = []*storage.Session{{
		SessionID: "flush-retry", AppName: "Editor", ExeName: "editor.exe",
		StartTime: start, EndTime: start.Add(time.Minute), Date: dateStr(start), DurationSecs: 60,
	}}
	attempts := 0
	c.tracker.writeCheckpoint = func(sessions []*storage.Session, active *storage.ActiveSessionRecord) error {
		attempts++
		if attempts == 1 {
			return errors.New("first checkpoint failed")
		}
		return storage.WriteCheckpoint(sessions, active)
	}
	response := c.handle(controllerCommand("flush"))
	if !response.OK || response.Error != "" || attempts != 2 || c.tracker.sessionWriteErr != nil || len(c.tracker.pendingSessions) != 0 {
		t.Fatalf("flush did not report successful retry: response=%+v, attempts=%d, write error=%v", response, attempts, c.tracker.sessionWriteErr)
	}
	sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
	if err != nil || len(sessions) != 1 || sessions[0].SessionID != "flush-retry" {
		t.Fatalf("retried checkpoint did not save pending activity: %v, %v", sessions, err)
	}
}

// TestStopReportsFailedFlushButStillStops pins that stop is honest about an
// unsaved tail without leaving the daemon running.
func TestStopReportsFailedFlushButStillStops(t *testing.T) {
	c := testController(t)
	c.tracker.writeCheckpoint = func([]*storage.Session, *storage.ActiveSessionRecord) error {
		return errors.New("disk full")
	}

	response := c.handle(controllerCommand("stop"))

	if !response.OK || response.State != "failed" || !strings.Contains(response.StopWarning(nil), "save tracked activity: disk full") {
		t.Fatalf("stop did not acknowledge shutdown with a persistence warning: %+v", response)
	}
	if !c.pendingStop {
		t.Fatal("a failed flush left the daemon running; the user asked it to stop")
	}
}

// TestFlushAndStopReportGuardedClock distinguishes a refused flush from an
// acknowledged stop when the clock is unverified.
func TestFlushAndStopReportGuardedClock(t *testing.T) {
	c := testController(t)
	c.readClockSample = func() (system.ClockSample, error) { return system.ClockSample{}, fmt.Errorf("sample unavailable") }

	for _, command := range []string{"flush", "stop"} {
		response := c.handle(controllerCommand(command))
		if response.OK != (command == "stop") || response.State != "guarded" || response.Error == "" {
			t.Fatalf("%s with an unverified clock = %+v", command, response)
		}
	}
}

// TestFlushStillSucceedsWhenPersistenceWorks keeps the happy path pinned.
func TestFlushStillSucceedsWhenPersistenceWorks(t *testing.T) {
	c := testController(t)
	if response := c.handle(controllerCommand("flush")); !response.OK || response.Error != "" {
		t.Fatalf("flush = %+v; want success", response)
	}
}

func TestStopDuringResetPreservesFailureReceipt(t *testing.T) {
	c := testController(t)
	c.busy = true
	c.operations["reset-operation"] = coreapi.Response{OK: true, State: "running"}
	go func() { queued := <-c.requests; c.processRequest(queued) }()

	response := c.tracker.SubmitRequest(controllerCommand("stop"))
	if response.OK || response.State != "busy" || c.pendingStop {
		t.Fatalf("stop during reset = %+v pending=%v; want the daemon to remain running", response, c.pendingStop)
	}
	select {
	case <-c.tracker.ctx.Done():
		t.Fatal("a rejected stop cancelled the controller")
	default:
	}
	c.finishReset(resetCompletion{operation: "reset-operation", err: errors.New("reset write failed")})
	request := controllerCommand("operation-status")
	request.OperationID = "reset-operation"
	if response := c.handle(request); response.State != "failed" || response.Error != "reset write failed" {
		t.Fatalf("reset failure receipt = %+v", response)
	}
}

func TestResetRequiresSavedActivity(t *testing.T) {
	for _, failure := range []string{"calendar", "checkpoint"} {
		t.Run(failure, func(t *testing.T) {
			c := testController(t)
			c.completed = make(chan resetCompletion, 1)
			start := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
			now := start.Add(time.Minute)
			c.tracker.now = func() time.Time { return now }
			c.readClockSample = func() (system.ClockSample, error) {
				return testClockSample(now.UTC(), 600, "boot"), nil
			}
			c.observe(true)
			session := activeSessionBetween(start)
			session.SessionID, session.SliceID = "tracked", sliceID("tracked", start)
			session.SiteKnown = true
			c.tracker.currentSession = session
			if err := c.tracker.forcePersistActiveSession(); err != nil {
				t.Fatal(err)
			}
			cause := errors.New("cannot save before reset")
			if failure == "calendar" {
				session.calendar = &sessionCalendar{dayBounds: func(time.Time) (time.Time, time.Time, error) {
					return time.Time{}, time.Time{}, cause
				}}
			} else {
				c.tracker.writeCheckpoint = func([]*storage.Session, *storage.ActiveSessionRecord) error { return cause }
			}
			req := controllerCommand("reset")
			preview := c.handle(req)
			var confirmation struct {
				Token string `json:"confirm_token"`
			}
			if !preview.OK || json.Unmarshal(preview.Data, &confirmation) != nil || confirmation.Token == "" {
				t.Fatalf("reset preview = %+v", preview)
			}
			req.Confirm, req.ConfirmToken = true, confirmation.Token
			response := c.handle(req)
			if c.busy {
				c.finishReset(<-c.completed)
				t.Fatal("reset started despite unsaved activity")
			}
			if response.OK || response.State != "failed" || !strings.Contains(response.Error, cause.Error()) || len(c.operations) != 0 {
				t.Fatalf("reset response = %+v, operations = %v", response, c.operations)
			}
			if generation, err := storage.GetDataGeneration(); err != nil || generation != 0 {
				t.Fatalf("generation changed to %d, err = %v", generation, err)
			}

			// A calendar failure recovers the last heartbeat. A failed
			// checkpoint retries the pending interval on the next flush.
			if failure == "calendar" {
				c.observe(false)
			} else if len(c.tracker.pendingSessions) != 1 {
				t.Fatal("failed reset lost pending activity")
			}
			c.tracker.writeCheckpoint = nil
			if retry := c.handle(controllerCommand("flush")); !retry.OK {
				t.Fatalf("retry failed: %+v", retry)
			}
			if saved, err := storage.GetSessionsPaginated(10, 0, "", ""); err != nil || len(saved) != 1 || saved[0].DurationSecs != 60 {
				t.Fatalf("retry stored %+v, err = %v", saved, err)
			}
		})
	}
}
