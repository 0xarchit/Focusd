package core

import (
	"errors"
	"testing"
	"time"

	"focusd/storage"
	"focusd/system"
)

func saveOrphan(t *testing.T, start, lastSeen time.Time) {
	t.Helper()
	if err := storage.SaveActiveSession(&storage.ActiveSessionRecord{
		AppName: "Code", ExeName: "code", ExePath: `C:\code.exe`, AppID: "code|aaaa1111",
		WindowTitle: "main.go", StartTime: start, LastSeen: lastSeen, Date: start.Format("2006-01-02"),
	}); err != nil {
		t.Fatalf("SaveActiveSession: %v", err)
	}
}

// TestRecoverOrphanedSessionBoundsHeartbeat pins M8: a heartbeat written before
// a backward clock step must not bill the interval up to its future timestamp.
func TestRecoverOrphanedSessionBoundsHeartbeat(t *testing.T) {
	setupTestDB(t)

	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.Local)
	start := now.Add(-10 * time.Minute)
	// last_seen is six hours ahead of the clock as the daemon now sees it.
	saveOrphan(t, start, now.Add(6*time.Hour))

	tracker := &Tracker{now: func() time.Time { return now }}
	if err := tracker.recoverOrphanedSession(); err != nil {
		t.Fatalf("recoverOrphanedSession: %v", err)
	}

	sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
	if err != nil {
		t.Fatalf("GetSessionsPaginated: %v", err)
	}
	if len(sessions) != 1 || sessions[0].DurationSecs != 600 {
		t.Fatalf("recovered = %+v; want one 600s interval ending at now, not at the future heartbeat", sessions)
	}
}

// TestRecoverOrphanedSessionSkipsFutureStart pins the other half of M8: a start
// after the current clock (backward step) has no billable time at all.
func TestRecoverOrphanedSessionSkipsFutureStart(t *testing.T) {
	setupTestDB(t)

	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.Local)
	saveOrphan(t, now.Add(5*time.Minute), now.Add(15*time.Minute))

	tracker := &Tracker{now: func() time.Time { return now }}
	if err := tracker.recoverOrphanedSession(); err != nil {
		t.Fatalf("recoverOrphanedSession: %v", err)
	}

	if active, err := storage.GetActiveSession(); err != nil || active != nil {
		t.Fatalf("future interval remained active: %+v, %v", active, err)
	}
	now = now.Add(20 * time.Minute)
	if err := tracker.recoverOrphanedSession(); err != nil {
		t.Fatalf("recover after the clock advances: %v", err)
	}
	if count, err := storage.RejectedIntervalCount(); err != nil || count != 1 {
		t.Fatalf("archived intervals = %d, %v; want one", count, err)
	}
	sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
	if err != nil {
		t.Fatalf("GetSessionsPaginated: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("recovered %d intervals from a future start; want none", len(sessions))
	}
}

// TestRecoverOrphanedSessionUsesGuardSample pins that recovery trusts the last
// clock guard sample over both the heartbeat and the raw wall clock.
func TestRecoverOrphanedSessionUsesGuardSample(t *testing.T) {
	c := testController(t)

	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.Local)
	accepted := now.Add(-time.Minute)
	c.guard.state.Accepted = &storage.ClockCheckpoint{WallUTC: accepted}
	c.tracker.now = func() time.Time { return now }

	start := accepted.Add(-10 * time.Minute)
	saveOrphan(t, start, now.Add(6*time.Hour))

	if err := c.tracker.recoverOrphanedSession(); err != nil {
		t.Fatalf("recoverOrphanedSession: %v", err)
	}
	sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
	if err != nil {
		t.Fatalf("GetSessionsPaginated: %v", err)
	}
	if len(sessions) != 1 || sessions[0].DurationSecs != 600 {
		t.Fatalf("recovered = %+v; want one 600s interval ending at the guard sample", sessions)
	}
}

func TestStartupRecoversTrustedHeartbeatAfterClockMovesBackward(t *testing.T) {
	for _, retry := range []bool{false, true} {
		name := "initial startup"
		if retry {
			name = "retry after calendar failure"
		}
		t.Run(name, func(t *testing.T) {
			c := testController(t)
			start := time.Date(2026, 10, 18, 10, 0, 0, 0, time.Local)
			accepted := start.Add(30 * time.Minute)
			now := start.Add(-20 * time.Minute)
			// The heartbeat extends beyond the last trusted clock sample.
			// Recover to the sample without counting the extra five minutes.
			saveOrphan(t, start, accepted.Add(5*time.Minute))
			if err := storage.SaveClockState(storage.ClockState{
				Version: 1, Accepted: &storage.ClockCheckpoint{WallUTC: accepted.UTC()},
			}); err != nil {
				t.Fatal(err)
			}
			guard, err := NewClockGuard()
			if err != nil {
				t.Fatal(err)
			}
			c.guard = guard
			c.needsRecovery = true
			c.tracker.now = func() time.Time { return now }
			c.readClockSample = func() (system.ClockSample, error) {
				return system.ClockSample{WallUTC: now.UTC()}, nil
			}
			if retry {
				c.tracker.calendarFactory = func() (*sessionCalendar, error) {
					return nil, errors.New("calendar unavailable")
				}
			}

			c.observe(true)
			if retry {
				state, err := storage.GetClockState()
				if err != nil || state.Accepted == nil || !state.Accepted.WallUTC.Equal(accepted) {
					t.Fatalf("failed recovery replaced its trusted bound: %+v, %v", state.Accepted, err)
				}
				c.tracker.calendarFactory = nil
				c.observe(false)
			}

			sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
			if err != nil || len(sessions) != 1 || sessions[0].DurationSecs != 1800 || !sessions[0].EndTime.Equal(accepted) {
				t.Fatalf("recovered = %+v, err = %v; want 1800s ending at %s", sessions, err, accepted)
			}
			if c.guarded || c.needsRecovery {
				t.Fatalf("startup did not resume tracking: guarded=%v, recovery=%v", c.guarded, c.needsRecovery)
			}
			state := c.guard.State()
			if state.Accepted == nil || !state.Accepted.WallUTC.Equal(now) || !state.RetentionHold {
				t.Fatalf("new clock baseline or retention hold missing: %+v", state)
			}
		})
	}
}

func TestStartupAfterForwardClockChangeUsesObservedHeartbeat(t *testing.T) {
	for _, tc := range []struct {
		name string
		step time.Duration
	}{
		{name: "healthy heartbeat newer than persisted clock"},
		{name: "forward step before heartbeat write", step: 5 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testController(t)
			start := time.Date(2026, 10, 18, 10, 0, 0, 0, time.Local)
			persisted := start.Add(10 * time.Minute)
			accepted := persisted.Add(10 * time.Second)
			if _, err := c.guard.Observe(testClockSample(persisted.UTC(), 600, "boot-a"), true); err != nil {
				t.Fatal(err)
			}
			c.readClockSample = func() (system.ClockSample, error) {
				return testClockSample(accepted.UTC(), 610, "boot-a"), nil
			}
			c.observe(false)
			c.tracker.currentSession = &activeSession{
				SessionID: "tracked", AppName: "Editor", ExeName: "editor.exe",
				StartTime: start, Date: dateStr(start), SiteKnown: true,
			}
			c.tracker.now = func() time.Time { return accepted.Add(tc.step) }
			if err := c.tracker.forcePersistActiveSession(); err != nil {
				t.Fatal(err)
			}
			heartbeat, err := storage.GetActiveSession()
			if err != nil || heartbeat == nil || !heartbeat.LastSeen.Equal(accepted) {
				t.Errorf("saved heartbeat = %+v, err=%v; want %s", heartbeat, err, accepted)
			}
			state, err := storage.GetClockState()
			if err != nil || state.Accepted == nil || !state.Accepted.WallUTC.Equal(persisted) {
				t.Fatalf("expected the disk clock checkpoint to lag the heartbeat: %+v, %v", state, err)
			}

			guard, err := NewClockGuard()
			if err != nil {
				t.Fatal(err)
			}
			c.guard = guard
			c.needsRecovery = true
			restart := accepted.Add(6 * time.Hour)
			c.tracker = &Tracker{controller: c, now: func() time.Time { return restart }}
			c.readClockSample = func() (system.ClockSample, error) {
				return testClockSample(restart.UTC(), 20, "boot-b"), nil
			}
			c.observe(true)
			sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
			if err != nil || len(sessions) != 1 || !sessions[0].EndTime.Equal(accepted) || sessions[0].DurationSecs != 610 {
				t.Fatalf("recovered = %+v, err=%v; want 610s ending at %s", sessions, err, accepted)
			}
		})
	}
}

func TestStartupAfterBackwardStepBeforeSessionCreationBoundsHeartbeat(t *testing.T) {
	c := testController(t)
	now := time.Now()
	start := now.Add(time.Date(2026, 10, 18, 12, 0, 0, 0, time.Local).Sub(now))
	// Observe ran before the wall clock stepped backward and the session began.
	accepted := start.Add(20 * time.Second).UTC()
	c.readClockSample = func() (system.ClockSample, error) {
		return testClockSample(accepted, 600, "boot-a"), nil
	}
	c.observe(true)
	c.tracker.now = func() time.Time { return start.Add(2 * time.Second) }
	c.tracker.startSession(activeSession{AppName: "Editor", ExeName: "editor.exe", SiteKnown: true}, start)
	if err := c.tracker.forcePersistActiveSession(); err != nil {
		t.Fatal(err)
	}
	wantEnd := start.Add(2 * time.Second)
	heartbeat, err := storage.GetActiveSession()
	if err != nil || heartbeat == nil || !heartbeat.LastSeen.Equal(wantEnd) {
		t.Errorf("saved heartbeat = %+v, err = %v; want %s", heartbeat, err, wantEnd)
	}

	// Restart after the wall clock has passed both timestamps. Recovery must
	// trust the elapsed-time heartbeat written before the crash.
	guard, err := NewClockGuard()
	if err != nil {
		t.Fatal(err)
	}
	restart := accepted.Add(time.Minute)
	c.guard = guard
	c.needsRecovery = true
	c.tracker = &Tracker{controller: c, now: func() time.Time { return restart }}
	c.readClockSample = func() (system.ClockSample, error) {
		return testClockSample(restart, 20, "boot-b"), nil
	}
	c.observe(true)
	sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
	if err != nil || len(sessions) != 1 || sessions[0].DurationSecs != 2 || !sessions[0].EndTime.Equal(wantEnd) {
		t.Fatalf("recovered = %+v, err = %v; want 2s ending at %s", sessions, err, wantEnd)
	}
}
