package core

import (
	"errors"
	"focusd/coreapi"
	"focusd/storage"
	"focusd/system"
	"testing"
	"time"
)

func testClockSample(at time.Time, seconds uint64, boot string) system.ClockSample {
	return system.ClockSample{WallUTC: at, InterruptTicks: seconds * clockTicksPerSecond, UnbiasedTicks: seconds * clockTicksPerSecond, BootID: boot, ZoneKey: "Test"}
}

func TestClockStartupRebasesEvenWhenBootIdentityIsReused(t *testing.T) {
	setupTestDB(t)
	start := time.Date(2026, 12, 2, 11, 9, 9, 0, time.UTC)
	guard, err := NewClockGuard()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guard.Observe(testClockSample(start, 600, "same-id"), true); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewClockGuard()
	if err != nil {
		t.Fatal(err)
	}
	now := start.Add(16*time.Minute + 34*time.Second)
	event, err := reopened.Observe(testClockSample(now, 186, "same-id"), true)
	if err != nil || event.Discontinuity || storage.TimeGuarded() || storage.RetentionHeld() {
		t.Fatalf("normal restart = %+v, err=%v, state=%+v", event, err, reopened.State())
	}
	if got := reopened.State().Accepted; got == nil || !got.WallUTC.Equal(now) {
		t.Fatalf("missing fresh baseline: %+v", got)
	}
}

func TestClockJumpCutsIntervalAndHoldsCleanupWithoutPausing(t *testing.T) {
	for _, jump := range []time.Duration{-time.Hour, time.Hour} {
		t.Run(jump.String(), func(t *testing.T) {
			c := testController(t)
			start := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
			initial := testClockSample(start.Add(time.Minute), 600, "boot")
			c.readClockSample = func() (system.ClockSample, error) { return initial, nil }
			c.observe(true)
			c.tracker.currentSession = &activeSession{SessionID: "session", SliceID: "slice", AppName: "App", ExeName: "app.exe", StartTime: start, Date: "2026-12-02", calendar: locationCalendar(time.UTC), SiteKnown: true}
			next := testClockSample(initial.WallUTC.Add(jump), 601, "boot")
			c.readClockSample = func() (system.ClockSample, error) { return next, nil }
			c.observe(false)
			if c.guarded || storage.TimeGuarded() || !storage.RetentionHeld() || c.tracker.currentSession != nil {
				t.Fatalf("clock jump blocked tracking or kept the old interval: %+v", c.guard.State())
			}
			sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
			if err != nil || len(sessions) != 1 || sessions[0].DurationSecs != 60 {
				t.Fatalf("incorrect tracked time across jump: %+v, %v", sessions, err)
			}
			event, err := c.guard.Observe(testClockSample(next.WallUTC.Add(time.Second), 602, "boot"), false)
			if err != nil || event.Discontinuity {
				t.Fatalf("new baseline did not settle: %+v, %v", event, err)
			}
		})
	}
}

func TestLegacyClockWarningResumesFrozenTimerAndKeepsHistoryHold(t *testing.T) {
	setupTestDB(t)
	now := time.Date(2026, 12, 2, 11, 25, 43, 0, time.UTC)
	prior := checkpoint(testClockSample(now.Add(-time.Hour), 600, "boot"))
	incident := &storage.ClockIncident{ID: "old", Revision: 1, LastSafe: prior.WallUTC, Current: prior}
	if err := storage.SaveClockState(storage.ClockState{Incident: incident, Accepted: &prior, RetentionHold: true, Epoch: 2}); err != nil {
		t.Fatal(err)
	}
	old := now.AddDate(0, 0, -30)
	if err := storage.InsertSessionWithDaily(&storage.Session{AppName: "App", ExeName: "app.exe", StartTime: old, EndTime: old.Add(time.Minute), DurationSecs: 60, Date: old.Format("2006-01-02")}, ""); err != nil {
		t.Fatal(err)
	}
	if err := storage.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	remaining := int64(7 * time.Minute)
	if err := coreapi.SavePomodoroState(&coreapi.PomodoroState{Active: true, Frozen: true, RemainingNS: &remaining, Duration: 25, StartTime: prior.WallUTC}); err != nil {
		t.Fatal(err)
	}
	guard, err := NewClockGuard()
	if err != nil {
		t.Fatal(err)
	}
	saveErr := errors.New("checkpoint unavailable")
	guard.saveState = func(storage.ClockState) error { return saveErr }
	sample := testClockSample(now, 186, "boot")
	if _, err := guard.Observe(sample, true); err != nil || !guard.hasPendingCheckpoint() || !storage.TimeGuarded() {
		t.Fatalf("failed migration discarded legacy state: %v", err)
	}
	guard.saveState = nil
	next := testClockSample(now.Add(30*time.Second), 216, "boot")
	if _, err := guard.Observe(next, false); err != nil {
		t.Fatal(err)
	}
	if guard.hasPendingCheckpoint() || storage.TimeGuarded() || !storage.RetentionHeld() || guard.State().Epoch != 3 {
		t.Fatalf("unexpected migrated clock state: %+v", guard.State())
	}
	storage.EnforceRetention()
	sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
	if err != nil || len(sessions) != 1 || !storage.IsPaused() {
		t.Fatalf("migration changed history or manual pause: %+v, %v", sessions, err)
	}
	timer := coreapi.LoadPomodoroStateFresh()
	if !timer.Active || timer.Frozen || !timer.StartTime.Equal(now) || timer.RemainingNS == nil || *timer.RemainingNS != remaining {
		t.Fatalf("legacy timer was not resumed with its remaining duration: %+v", timer)
	}
}
