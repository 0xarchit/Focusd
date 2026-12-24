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

func TestClockCorrectionKeepsElapsedActivityAndPresence(t *testing.T) {
	for _, step := range []time.Duration{20 * time.Second, -20 * time.Second} {
		t.Run(step.String(), func(t *testing.T) {
			c := testController(t)
			now := time.Now()
			start := now.Add(time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local).Sub(now))
			sample := testClockSample(start.Add(19*time.Second).UTC(), 619, "boot")
			c.readClockSample = func() (system.ClockSample, error) { return sample, nil }
			c.tracker.now = func() time.Time { return sample.WallUTC.Local() }
			c.observe(true)
			c.reminders.setPresent(start, true)
			s := activeSessionBetween(start)
			s.SessionID, s.SliceID = "original", sliceID("original", start)
			s.calendar, s.SiteKnown = locationCalendar(time.Local), true
			c.tracker.currentSession = s

			// Only one second elapsed. The backward case lands exactly on
			// the original start, so a reused slice ID would lose activity.
			corrected := start.Add(20*time.Second + step)
			sample = testClockSample(corrected.UTC(), 620, "boot")
			sample.ObservedAt = corrected
			c.observe(false)
			if active := c.tracker.currentSession; active == nil || active.StartTime != corrected || active.StartTime == active.StartTime.Round(0) {
				t.Fatalf("replacement session lost its monotonic start: %+v", active)
			}
			state := c.guard.State()
			if c.guarded || state.Epoch != 0 || state.RetentionHold || storage.RetentionHeld() || !c.reminders.presentSince.Equal(start) {
				t.Fatalf("correction interrupted tracking, reminders or cleanup: %+v", state)
			}
			if active, err := storage.GetActiveSession(); err != nil || active == nil || !active.StartTime.Equal(corrected) || active.AppID != s.AppID {
				t.Fatalf("corrected activity = %+v, err = %v", active, err)
			}

			sample = testClockSample(corrected.Add(10*time.Second).UTC(), 630, "boot")
			for _, command := range []string{"flush", "stop"} {
				if res := c.handle(controllerCommand(command)); !res.OK || res.Error != "" {
					t.Fatalf("%s after correction = %+v", command, res)
				}
				stats, err := storage.GetAppStatsInRange(s.Date, s.Date)
				if err != nil || len(stats) != 1 || stats[0].TotalDurationSecs != 30 {
					t.Fatalf("%s stats = %+v, err = %v, want exactly 30s", command, stats, err)
				}
			}
			if count, err := storage.RejectedIntervalCount(); err != nil || count != 0 {
				t.Fatalf("rejected intervals = %d, err = %v", count, err)
			}
		})
	}
}

func TestClockCorrectionDuringSleepClosesAtLastObservation(t *testing.T) {
	c := testController(t)
	start := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
	sample := testClockSample(start.Add(time.Minute).UTC(), 600, "boot")
	c.readClockSample = func() (system.ClockSample, error) { return sample, nil }
	c.observe(true)
	c.tracker.currentSession = activeSessionBetween(start)
	c.reminders.setPresent(start, true)

	sample = testClockSample(sample.WallUTC.Add(80*time.Second), 660, "boot")
	sample.UnbiasedTicks = 600 * clockTicksPerSecond
	c.observe(false)
	if c.tracker.currentSession != nil || !c.reminders.presentSince.IsZero() {
		t.Fatal("sleep kept the foreground session or reminder running")
	}
	saved, err := storage.GetSessionsPaginated(10, 0, "", "")
	if err != nil || len(saved) != 1 || saved[0].DurationSecs != 60 {
		t.Fatalf("activity across sleep = %+v, err = %v", saved, err)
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
