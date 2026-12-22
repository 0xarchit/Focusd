package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"focusd/coreapi"
	"focusd/storage"
)

// TestCheckPomodoroCompletionCompletesExpiredTimer pins that a lazy status
// read finishes an expired timer even though the daemon's ticker is not
// running.
func TestCheckPomodoroCompletionCompletesExpiredTimer(t *testing.T) {
	setupTestDB(t)

	state := &coreapi.PomodoroState{
		Active:    true,
		StartTime: time.Now().Add(-31 * time.Minute),
		Duration:  25,
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if err := storage.SetConfig("pomodoro_state", string(data)); err != nil {
		t.Fatalf("SetConfig failed: %v", err)
	}

	original := pomodoroNotify
	notified := 0
	pomodoroNotify = func(title, msg string) bool {
		notified++
		return true
	}
	t.Cleanup(func() { pomodoroNotify = original })

	CheckPomodoroCompletion()

	if notified != 1 {
		t.Errorf("notify called %d times; want 1", notified)
	}
	after, _ := coreapi.LoadPomodoroStateRaw()
	if after.Active || !after.Notified {
		t.Errorf("timer should be completed (active=%v notified=%v)", after.Active, after.Notified)
	}

	// Idempotent: a second read must not re-announce.
	CheckPomodoroCompletion()
	if notified != 1 {
		t.Errorf("notify called %d times after a second read; want 1", notified)
	}
}

// TestChangePomodoroFallsBackOfflineWhenDaemonUnreachable pins M2: a stale
// endpoint must not block the offline timer, which owns the profile lock.
func TestChangePomodoroFallsBackOfflineWhenDaemonUnreachable(t *testing.T) {
	setupTestDB(t)
	originalEndpoint, originalCall := pomodoroEndpoint, pomodoroCall
	t.Cleanup(func() { pomodoroEndpoint, pomodoroCall = originalEndpoint, originalCall })
	pomodoroEndpoint = func() (coreapi.Endpoint, error) { return coreapi.Endpoint{}, nil }
	pomodoroCall = func(coreapi.Request) (coreapi.Response, error) {
		return coreapi.Response{}, errors.New("dial tcp 127.0.0.1: connection refused")
	}

	if err := ChangePomodoro(true, 5); err != nil {
		t.Fatalf("offline fallback failed: %v", err)
	}
	state := coreapi.LoadPomodoroStateFresh()
	if !state.Active || state.Duration != 5 {
		t.Fatalf("offline timer not started: %+v", state)
	}
}

// TestChangePomodoroReturnsDaemonRejection pins that a daemon that answered
// with a rejection is not bypassed by writing the timer offline.
func TestChangePomodoroReturnsDaemonRejection(t *testing.T) {
	setupTestDB(t)
	originalEndpoint, originalCall := pomodoroEndpoint, pomodoroCall
	t.Cleanup(func() { pomodoroEndpoint, pomodoroCall = originalEndpoint, originalCall })
	pomodoroEndpoint = func() (coreapi.Endpoint, error) { return coreapi.Endpoint{}, nil }
	rejection := &coreapi.RPCError{Response: coreapi.Response{State: "failed", Error: "save tracked activity: disk full"}}
	pomodoroCall = func(coreapi.Request) (coreapi.Response, error) { return rejection.Response, rejection }

	err := ChangePomodoro(true, 5)
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("daemon rejection = %v; want its message", err)
	}
	if coreapi.LoadPomodoroStateFresh().Active {
		t.Fatal("a daemon rejection was bypassed by an offline write")
	}
}
