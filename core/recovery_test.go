package core

import (
	"testing"
	"time"

	"focusd/storage"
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
