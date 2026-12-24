package core

import (
	"encoding/json"
	"errors"
	"io"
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
		return coreapi.Response{}, coreapi.ErrDaemonStopped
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

func TestChangePomodoroDoesNotReplayStopAfterLostReply(t *testing.T) {
	setupTestDB(t)
	originalEndpoint, originalCall := pomodoroEndpoint, pomodoroCall
	t.Cleanup(func() { pomodoroEndpoint, pomodoroCall = originalEndpoint, originalCall })
	pomodoroEndpoint = func() (coreapi.Endpoint, error) { return coreapi.Endpoint{Generation: "daemon-a"}, nil }
	if err := coreapi.StartPomodoro(25); err != nil {
		t.Fatal(err)
	}
	pomodoroCall = func(req coreapi.Request) (coreapi.Response, error) {
		if req.Command != "timer-stop" || req.Generation != "daemon-a" {
			t.Fatalf("unexpected timer request: %+v", req)
		}
		if err := coreapi.StopPomodoro(); err != nil {
			t.Fatal(err)
		}
		if err := coreapi.StartPomodoro(12); err != nil {
			t.Fatal(err)
		}
		return coreapi.Response{}, io.EOF
	}

	err := ChangePomodoro(false, 0)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("timer stop lost the transport error: %v", err)
	}
	state := coreapi.LoadPomodoroStateFresh()
	if !state.Active || state.Duration != 12 {
		t.Fatalf("offline fallback changed the replacement timer: %+v", state)
	}
}

func TestChangePomodoroDoesNotStopReplacementAfterStaleEndpoint(t *testing.T) {
	setupTestDB(t)
	originalEndpoint, originalCall := pomodoroEndpoint, pomodoroCall
	t.Cleanup(func() { pomodoroEndpoint, pomodoroCall = originalEndpoint, originalCall })
	pomodoroEndpoint = func() (coreapi.Endpoint, error) { return coreapi.Endpoint{}, nil }
	pomodoroCall = func(coreapi.Request) (coreapi.Response, error) {
		if err := coreapi.StartPomodoro(12); err != nil {
			t.Fatal(err)
		}
		return coreapi.Response{}, coreapi.ErrDaemonStopped
	}

	if err := ChangePomodoro(false, 0); !errors.Is(err, coreapi.ErrDaemonStopped) {
		t.Fatalf("stop result = %v; want daemon stopped", err)
	}
	state := coreapi.LoadPomodoroStateFresh()
	if !state.Active || state.Duration != 12 {
		t.Fatalf("a stale endpoint caused the replacement timer to stop: %+v", state)
	}
}

func TestChangePomodoroStopsOnlyOriginalTimerAfterStaleEndpoint(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "unchanged"
		if replace {
			name = "replaced"
		}
		t.Run(name, func(t *testing.T) {
			setupTestDB(t)
			originalEndpoint, originalCall := pomodoroEndpoint, pomodoroCall
			t.Cleanup(func() { pomodoroEndpoint, pomodoroCall = originalEndpoint, originalCall })
			if err := coreapi.StartPomodoro(25); err != nil {
				t.Fatal(err)
			}
			original := coreapi.LoadPomodoroStateFresh()
			if original.TimerID == "" {
				t.Fatal("new timer has no identity")
			}
			pomodoroEndpoint = func() (coreapi.Endpoint, error) {
				return coreapi.Endpoint{Generation: "stale"}, nil
			}
			pomodoroCall = func(req coreapi.Request) (coreapi.Response, error) {
				if req.Command != "timer-stop" || req.Generation != "stale" {
					t.Fatalf("unexpected request %+v", req)
				}
				if replace {
					if err := coreapi.StopPomodoro(); err != nil {
						t.Fatal(err)
					}
					if err := coreapi.StartPomodoro(25); err != nil {
						t.Fatal(err)
					}
					// Reproduce both starts landing on the same clock tick.
					replacement := coreapi.LoadPomodoroStateFresh()
					replacement.StartTime = original.StartTime
					replacement.InterruptTicks = original.InterruptTicks
					if err := coreapi.SavePomodoroState(replacement); err != nil {
						t.Fatal(err)
					}
				}
				return coreapi.Response{}, coreapi.ErrDaemonStopped
			}
			err := ChangePomodoro(false, 0)
			state := coreapi.LoadPomodoroStateFresh()
			if replace {
				if !errors.Is(err, coreapi.ErrDaemonStopped) || !state.Active || state.TimerID == original.TimerID {
					t.Fatalf("replacement timer = %+v, err = %v", state, err)
				}
			} else if err != nil || state.Active {
				t.Fatalf("offline timer = %+v, err = %v", state, err)
			}
		})
	}
}
