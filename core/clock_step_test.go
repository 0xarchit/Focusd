package core

import (
	"testing"
	"time"

	"focusd/storage"
)

// TestWallClockStepMatrix is the reproduction matrix for the "daemon RUNNING
// but nothing recorded" report. Windows steps the wall clock after resume while
// the monotonic reading keeps measuring real elapsed time, so an interval can
// have monotonic duration E but wall boundaries E+step.
//
// The matrix feeds the exact (wall, elapsed) pair the two clocks produce:
// fabricating such a mismatch on a real time.Time is impossible through the
// public API, because Add shifts the wall and monotonic readings together.
func TestWallClockStepMatrix(t *testing.T) {
	const elapsed = 10 * time.Minute
	// A start with a sub-second phase, like a real session start; the elapsed
	// time is supplied explicitly, as the monotonic clock measures it.
	start := time.Unix(1_800_000_000, 500_000_000)
	steps := []struct {
		name        string
		step        time.Duration
		wantSeconds int
	}{
		{"none", 0, 600},
		{"forward +1.4s", 1400 * time.Millisecond, 601},
		{"forward +2.3s", 2300 * time.Millisecond, 602},
		{"backward -2s", -2 * time.Second, 598},
		{"backward -20s", -20 * time.Second, 600},
		{"forward +20s", 20 * time.Second, 600},
		{"backward -121s", -121 * time.Second, 600},
		{"forward +6.6h", 6*time.Hour + 36*time.Minute, 600},
	}
	for _, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			setupTestDB(t)

			wallSeconds := start.Add(elapsed+tc.step).Unix() - start.Unix()
			monotonicSeconds := int64(elapsed / time.Second)

			// The old formula stored the monotonic duration next to the wall
			// boundaries; storage rejects a delta outside its one-second slack.
			delta := monotonicSeconds - wallSeconds
			accepted := delta >= -1 && delta <= 1

			// Small differences follow the stored boundaries. Larger steps
			// are rebased on actual elapsed time.
			billed := int(reconcileWallSeconds(wallSeconds, elapsed))
			if billed != tc.wantSeconds {
				t.Fatalf("billed duration = %d seconds; want %d", billed, tc.wantSeconds)
			}

			t.Logf("wall=%+ds elapsed=%ds | old: duration=%ds delta=%+d accepted=%t | fixed: billed=%ds error=%+ds",
				wallSeconds, monotonicSeconds, monotonicSeconds, delta, accepted, billed, int64(billed)-monotonicSeconds)

			session := &storage.Session{
				SessionID: "matrix", SliceID: "matrix:start",
				AppName: "Editor", ExeName: "editor.exe", AppID: "editor|abcd1234",
				StartTime: start, EndTime: start.Add(time.Duration(billed) * time.Second),
				DurationSecs: billed, Date: "2027-01-15", SiteKnown: true,
			}
			if err := storage.WriteCheckpoint([]*storage.Session{session}, nil); err != nil {
				t.Fatalf("billed slice was rejected by storage: %v", err)
			}

			// New activity must keep recording after the step.
			next := *session
			next.SessionID, next.SliceID = "matrix-next", "matrix-next:start"
			next.StartTime = session.EndTime
			next.EndTime = next.StartTime.Add(time.Minute)
			next.DurationSecs = 60
			if err := storage.WriteCheckpoint([]*storage.Session{&next}, nil); err != nil {
				t.Fatalf("activity after the step was not recorded: %v", err)
			}
			sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
			if err != nil || len(sessions) != 2 {
				t.Fatalf("stored sessions = %d, err = %v; want the step slice and the next one", len(sessions), err)
			}
		})
	}
}

// TestInvalidSliceIsQuarantined pins the poison-pill fix: one interval that
// validation can never accept must not block the rest of the checkpoint, the
// active row, or every later write.
func TestInvalidSliceIsQuarantined(t *testing.T) {
	setupTestDB(t)

	now := time.Now().Truncate(time.Second)
	tracker := &Tracker{pollInterval: time.Second}
	tracker.currentSession = &activeSession{
		SessionID: "live", SliceID: sliceID("live", now.Add(-time.Minute)),
		AppName: "Live", ExeName: "live.exe", AppID: "live|abcd1234", SiteKnown: true,
		StartTime: now.Add(-time.Minute), Date: dateStr(now),
	}
	// Duration 5s over a one-hour span: permanently rejected.
	invalid := &storage.Session{
		SessionID: "bad", SliceID: sliceID("bad", now.Add(-time.Hour)),
		AppName: "Bad", ExeName: "bad.exe", AppID: "bad|abcd1234", SiteKnown: true,
		StartTime: now.Add(-time.Hour), EndTime: now, DurationSecs: 5, Date: dateStr(now),
	}
	valid := &storage.Session{
		SessionID: "good", SliceID: sliceID("good", now.Add(-2*time.Minute)),
		AppName: "Good", ExeName: "good.exe", AppID: "good|abcd1234", SiteKnown: true,
		StartTime: now.Add(-2 * time.Minute), EndTime: now.Add(-time.Minute), DurationSecs: 60, Date: dateStr(now),
	}
	tracker.pendingSessions = []*storage.Session{invalid, valid}

	if err := tracker.flushPendingSessions(); err != nil {
		t.Fatalf("checkpoint containing one rejected slice: %v", err)
	}
	if tracker.sessionWriteErr != nil {
		t.Errorf("a quarantined slice left the tracker in an error state: %v", tracker.sessionWriteErr)
	}
	if len(tracker.pendingSessions) != 0 {
		t.Errorf("pending after quarantine = %d; want none", len(tracker.pendingSessions))
	}

	sessions, err := storage.GetSessionsPaginated(10, 0, "", "")
	if err != nil {
		t.Fatalf("GetSessionsPaginated: %v", err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "good" {
		t.Fatalf("stored sessions = %+v; want only the valid slice", sessions)
	}
	active, err := storage.GetActiveSession()
	if err != nil || active == nil || active.SessionID != "live" {
		t.Fatalf("active checkpoint after quarantine = %+v, err = %v; want the live session", active, err)
	}

	// New activity keeps recording.
	next := &storage.Session{
		SessionID: "later", SliceID: sliceID("later", now),
		AppName: "Later", ExeName: "later.exe", AppID: "later|abcd1234", SiteKnown: true,
		StartTime: now, EndTime: now.Add(time.Minute), DurationSecs: 60, Date: dateStr(now),
	}
	tracker.pendingSessions = append(tracker.pendingSessions, next)
	if err := tracker.flushPendingSessions(); err != nil {
		t.Fatalf("later activity was blocked: %v", err)
	}
	sessions, err = storage.GetSessionsPaginated(10, 0, "", "")
	if err != nil || len(sessions) != 2 {
		t.Fatalf("stored sessions after later activity = %d, err = %v; want 2", len(sessions), err)
	}
}

// TestTransientCheckpointFailureStillRetries pins that classification did not
// weaken the existing retry path: a busy database keeps every interval pending.
func TestTransientCheckpointFailureStillRetries(t *testing.T) {
	tracker := &Tracker{pollInterval: time.Second}
	session := &storage.Session{AppName: "App", ExeName: "app.exe", StartTime: time.Now(), EndTime: time.Now().Add(time.Minute), DurationSecs: 60}
	tracker.pendingSessions = []*storage.Session{session}
	tracker.writeCheckpoint = func([]*storage.Session, *storage.ActiveSessionRecord) error {
		return errDatabaseBusy{}
	}
	if err := tracker.flushPendingSessions(); err == nil {
		t.Fatal("a transient write failure must be reported")
	}
	if len(tracker.pendingSessions) != 1 || tracker.pendingSessions[0] != session {
		t.Fatal("a transient write failure lost pending work")
	}
	if tracker.sessionWriteErr == nil {
		t.Fatal("a transient write failure must stay visible in the daemon status")
	}
}

type errDatabaseBusy struct{}

func (errDatabaseBusy) Error() string { return "database is locked (5) (SQLITE_BUSY)" }

// TestNormalCloseAcrossMidnightIsStored pins the ordinary path end to end: an
// active session closed through the calendar splitter produces slices whose
// durations match their stored boundaries.
func TestNormalCloseAcrossMidnightIsStored(t *testing.T) {
	setupTestDB(t)

	start := time.Date(2026, 10, 18, 23, 59, 30, 0, time.Local)
	now := start.Add(2 * time.Minute)
	tracker := &Tracker{pollInterval: time.Second, now: func() time.Time { return now }}
	tracker.currentSession = &activeSession{
		AppName: "Editor", ExeName: "editor.exe", AppID: "editor|abcd1234", SiteKnown: true,
		StartTime: start, Date: "2026-10-18", calendar: locationCalendar(time.Local),
	}

	if err := tracker.flushCurrentSession(); err != nil {
		t.Fatalf("flushCurrentSession: %v", err)
	}
	if len(tracker.pendingSessions) != 2 {
		t.Fatalf("slices = %d; want the interval split at midnight", len(tracker.pendingSessions))
	}
	if got := tracker.pendingSessions[0].DurationSecs; got != 30 {
		t.Errorf("pre-midnight slice = %ds; want 30", got)
	}
	if got := tracker.pendingSessions[1].DurationSecs; got != 90 {
		t.Errorf("post-midnight slice = %ds; want 90", got)
	}
	if err := tracker.flushPendingSessions(); err != nil {
		t.Fatalf("normal close was rejected by storage: %v", err)
	}
}

// TestCloseAfterBackwardStepNeverBillsFuture pins the clamp: when the wall
// clock is behind the session start, the close produces nothing instead of a
// negative interval.
func TestCloseAfterBackwardStepNeverBillsFuture(t *testing.T) {
	tracker := &Tracker{pollInterval: time.Second}
	start := time.Now()
	tracker.currentSession = activeSessionBetween(start)
	tracker.now = func() time.Time { return start.Add(-2 * time.Second) }

	tracker.closeCurrentSession()

	if tracker.currentSession != nil {
		t.Fatal("the session should be closed")
	}
	if len(tracker.pendingSessions) != 0 {
		t.Fatalf("pending = %d; a clock behind the start must not bill time", len(tracker.pendingSessions))
	}
}

// TestFlushForReadReturnsWriteError pins that the read-flush helper no longer
// hides a failed checkpoint from its caller.
func TestFlushForReadReturnsWriteError(t *testing.T) {
	tracker := &Tracker{pollInterval: time.Second}
	tracker.writeCheckpoint = func([]*storage.Session, *storage.ActiveSessionRecord) error {
		return errDatabaseBusy{}
	}
	if err := tracker.flushForRead(); err == nil {
		t.Fatal("flushForRead hid a failed write")
	}
}
