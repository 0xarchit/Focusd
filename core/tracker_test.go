package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"focusd/coreapi"
	"focusd/storage"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func setupTestDB(t *testing.T) string {
	tempDir, err := os.MkdirTemp("", "focusd_test_appdata_*")
	if err != nil {
		t.Fatalf("failed to create temp appdata: %v", err)
	}

	originalAppData := os.Getenv("APPDATA")
	os.Setenv("APPDATA", tempDir)

	// storage.Init returns early when a handle is already open, so a previous
	// test's database would be reused here and writes would go into a deleted
	// temp directory. Closing first guarantees each test gets its own file.
	storage.Close()

	t.Cleanup(func() {
		storage.Close()
		if originalAppData != "" {
			os.Setenv("APPDATA", originalAppData)
		} else {
			os.Unsetenv("APPDATA")
		}
		os.RemoveAll(tempDir)
	})

	if err := storage.Init(); err != nil {
		t.Fatalf("failed to init storage: %v", err)
	}

	return tempDir
}

// TestPollRetainsSessionOnBlankTitle covers the case where a child window with
// an empty caption takes focus. The session must continue rather than split.
func TestPollRetainsSessionOnBlankTitle(t *testing.T) {
	tracker := &Tracker{pollInterval: time.Second}

	tracker.currentSession = &activeSession{
		AppName:     "TestApp",
		ExeName:     "test.exe",
		WindowTitle: "Real Window",
		StartTime:   time.Now(),
		Date:        "2026-06-26",
	}
	originalStart := tracker.currentSession.StartTime

	tracker.applyPoll(&pollObservation{exeName: "test.exe", title: ""})

	if tracker.currentSession == nil {
		t.Fatal("session was closed by a blank title")
	}
	if tracker.currentSession.StartTime != originalStart {
		t.Error("session start time changed, which means the session was split")
	}
	if tracker.currentSession.WindowTitle != "Real Window" {
		t.Errorf("window title was overwritten with a blank: %q", tracker.currentSession.WindowTitle)
	}
	if len(tracker.pendingSessions) != 0 {
		t.Errorf("expected no flushed sessions, got %d", len(tracker.pendingSessions))
	}
}

// TestPollBlankTitleWithoutSessionStartsNothing covers the complementary case:
// a blank title with no session to retain has nothing worth recording.
func TestPollBlankTitleWithoutSessionStartsNothing(t *testing.T) {
	tracker := &Tracker{pollInterval: time.Second}

	tracker.applyPoll(&pollObservation{exeName: "test.exe", title: ""})

	if tracker.currentSession != nil {
		t.Error("expected no session to start from a blank title")
	}
	if len(tracker.pendingSessions) != 0 {
		t.Errorf("expected no sessions, got %d", len(tracker.pendingSessions))
	}
}

func TestCloseCurrentSession(t *testing.T) {
	tracker := &Tracker{
		pollInterval: time.Second,
	}

	tracker.closeCurrentSession()
	if len(tracker.pendingSessions) != 0 {
		t.Errorf("expected 0 pending sessions, got %d", len(tracker.pendingSessions))
	}

	tracker.currentSession = &activeSession{
		AppName:   "TestApp",
		ExeName:   "test.exe",
		StartTime: time.Now(),
		Date:      "2026-06-26",
	}
	tracker.closeCurrentSession()
	if len(tracker.pendingSessions) != 0 {
		t.Errorf("expected session shorter than 1s to be discarded, but got %d pending sessions", len(tracker.pendingSessions))
	}
	if tracker.currentSession != nil {
		t.Error("expected currentSession to be nil after close")
	}

	tracker.currentSession = &activeSession{
		AppName:   "TestApp",
		ExeName:   "test.exe",
		StartTime: time.Now().Add(-2 * time.Second),
		Date:      "2026-06-26",
	}
	tracker.closeCurrentSession()
	if len(tracker.pendingSessions) != 1 {
		t.Fatalf("expected 1 pending session, got %d", len(tracker.pendingSessions))
	}
	s := tracker.pendingSessions[0]
	if s.AppName != "TestApp" || s.DurationSecs < 2 {
		t.Errorf("invalid saved session: %+v", s)
	}
}

// TestWallClockGapClosesAtPreviousPoll pins the sleep/hibernate accounting: the
// session must end at the last poll before the gap, not at wake-up, or the
// whole sleep interval is billed to the foreground app.
func TestWallClockGapClosesAtPreviousPoll(t *testing.T) {
	tracker := &Tracker{pollInterval: time.Second}

	start := time.Now().Add(-time.Hour)
	lastPoll := start.Add(30 * time.Second)
	tracker.currentSession = &activeSession{
		AppName:     "TestApp",
		ExeName:     "test.exe",
		AppID:       "test|abcd1234",
		WindowTitle: "Window",
		StartTime:   start,
		Date:        dateStr(start),
	}
	tracker.lastPollAt = lastPoll

	tracker.detectWallClockGap()

	if tracker.currentSession != nil {
		t.Fatal("a wall clock gap should close the session")
	}
	if len(tracker.pendingSessions) != 1 {
		t.Fatalf("expected 1 flushed session, got %d", len(tracker.pendingSessions))
	}
	s := tracker.pendingSessions[0]
	if s.DurationSecs != 30 {
		t.Errorf("billed duration = %d; want 30 (the sleep gap must not count)", s.DurationSecs)
	}
	if !s.EndTime.Equal(lastPoll) {
		t.Errorf("session end = %v; want the last poll at %v", s.EndTime, lastPoll)
	}
}

// TestIdlePollExcludesIdleTime pins the idle cutoff: an idle poll closes the
// session at the moment the user stopped interacting, so the away stretch is
// never billed.
func TestIdlePollExcludesIdleTime(t *testing.T) {
	setupTestDB(t)

	original := readIdleSeconds
	readIdleSeconds = func() (int, error) { return 300, nil }
	t.Cleanup(func() { readIdleSeconds = original })

	now := time.Date(2026, time.June, 26, 12, 0, 0, 0, time.Local)
	tracker := &Tracker{pollInterval: time.Second, now: func() time.Time { return now }}
	start := now.Add(-time.Hour)
	tracker.currentSession = &activeSession{
		AppName:     "TestApp",
		ExeName:     "test.exe",
		AppID:       "test|abcd1234",
		WindowTitle: "Window",
		StartTime:   start,
		Date:        dateStr(start),
	}

	tracker.poll()

	if tracker.currentSession != nil {
		t.Fatal("an idle poll should close the session")
	}
	if len(tracker.pendingSessions) != 1 {
		t.Fatalf("expected 1 flushed session, got %d", len(tracker.pendingSessions))
	}
	s := tracker.pendingSessions[0]
	if s.DurationSecs != 3300 {
		t.Errorf("billed duration = %d; want 3300 (idle tail excluded)", s.DurationSecs)
	}
}

// TestCloseCurrentSessionAtNeverGoesNegative keeps the clamp pinned: an end
// that predates the session start must drop the session, not bill negative
// time or resurrect a zero-length one.
func TestCloseCurrentSessionAtNeverGoesNegative(t *testing.T) {
	tracker := &Tracker{pollInterval: time.Second}
	start := time.Now().Add(-time.Minute)
	tracker.currentSession = &activeSession{
		AppName:     "TestApp",
		ExeName:     "test.exe",
		AppID:       "test|abcd1234",
		WindowTitle: "Window",
		StartTime:   start,
		Date:        dateStr(start),
	}

	tracker.closeCurrentSessionAt(start.Add(-time.Hour))

	if tracker.currentSession != nil {
		t.Fatal("the session should be closed")
	}
	if len(tracker.pendingSessions) != 0 {
		t.Errorf("a clamped zero-length session should be dropped, got %d", len(tracker.pendingSessions))
	}
}

func TestFlushPendingSessions(t *testing.T) {
	setupTestDB(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tracker := &Tracker{
		pollInterval: time.Second,
		ctx:          ctx,
		cancel:       cancel,
	}

	s1 := &storage.Session{
		AppName:      "App1",
		ExeName:      "app1.exe",
		WindowTitle:  "Title1",
		StartTime:    time.Now().Add(-10 * time.Second),
		EndTime:      time.Now(),
		DurationSecs: 10,
		Date:         storage.Today(),
	}

	tracker.pendingSessions = append(tracker.pendingSessions, s1)
	tracker.flushPendingSessions()

	if len(tracker.pendingSessions) != 0 {
		t.Errorf("pending sessions should be cleared, got %d", len(tracker.pendingSessions))
	}

	sessions, err := storage.GetSessionsPaginated(10, 0, storage.Today(), storage.Today())
	if err != nil {
		t.Fatalf("failed to retrieve sessions: %v", err)
	}

	if len(sessions) != 1 {
		t.Fatalf("expected 1 session in DB, got %d", len(sessions))
	}
	if sessions[0].AppName != "App1" {
		t.Errorf("expected AppName to be 'App1', got %q", sessions[0].AppName)
	}
}

func TestRetentionDays(t *testing.T) {
	setupTestDB(t)

	if got := storage.GetRetentionDays(); got != storage.DefaultRetentionDays {
		t.Errorf("expected default retention days to be %d, got %d", storage.DefaultRetentionDays, got)
	}

	customDays := 15
	if err := storage.SetRetentionDays(customDays); err != nil {
		t.Fatalf("failed to set retention days: %v", err)
	}

	if got := storage.GetRetentionDays(); got != customDays {
		t.Errorf("expected custom retention days to be %d, got %d", customDays, got)
	}
}

// TestFlushForReadKeepsLiveSession pins that the IPC flush behind `focusd
// status`, `focusd stats`, and the TUI refresh only persists state: closing
// the session there fragmented it, bumped open counts, and cleared
// active_session until the next poll.
func TestFlushForReadKeepsLiveSession(t *testing.T) {
	setupTestDB(t)

	tracker := &Tracker{pollInterval: time.Second}
	tracker.currentSession = &activeSession{
		AppName:     "TestApp",
		ExeName:     "test.exe",
		AppID:       "test|abcd1234",
		WindowTitle: "Window",
		StartTime:   time.Now().Add(-time.Minute),
		Date:        storage.Today(),
	}

	tracker.flushForRead()

	if tracker.currentSession == nil {
		t.Fatal("flush for a read closed the live session")
	}

	active, err := storage.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession failed: %v", err)
	}
	if active == nil {
		t.Fatal("active_session row missing after a read flush")
	}
	if active.ExeName != "test.exe" {
		t.Errorf("active_session exe = %q; want test.exe", active.ExeName)
	}
}

// TestPersistedActiveSessionKeepsIdentity pins that the active_session row
// carries the session's real app identity: without it the row falls back to
// the legacy key, and the tracker's own GetAppUsageTodaySeconds lookup never
// matches the live session against its install.
func TestPersistedActiveSessionKeepsIdentity(t *testing.T) {
	setupTestDB(t)

	tracker := &Tracker{pollInterval: time.Second}
	tracker.currentSession = &activeSession{
		AppName:     "Chrome",
		ExeName:     "chrome.exe",
		ExePath:     `C:\Program Files\Google\Chrome\Application\chrome.exe`,
		AppID:       "chrome|abcd1234",
		WindowTitle: "Tab",
		StartTime:   time.Now().Add(-30 * time.Second),
		Date:        storage.Today(),
	}

	tracker.forcePersistActiveSession()

	active, err := storage.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession failed: %v", err)
	}
	if active == nil {
		t.Fatal("active_session row missing")
	}
	if active.AppID != "chrome|abcd1234" {
		t.Errorf("active_session app_id = %q; want chrome|abcd1234", active.AppID)
	}
	if active.ExePath != `C:\Program Files\Google\Chrome\Application\chrome.exe` {
		t.Errorf("active_session exe_path = %q; want the full path", active.ExePath)
	}

	// Enforcement asks for the live session under its real key; the row must
	// answer it.
	if usage := storage.GetAppUsageTodaySeconds("chrome|abcd1234"); usage <= 0 {
		t.Errorf("live session not counted for its own install (usage = %d)", usage)
	}
}

// TestRecoverOrphanedSessionSkipsFlushedInterval pins that when the active row
// survived a shutdown whose flush already reached history, recovery must not
// re-insert the interval, which billed the same time twice.
func TestRecoverOrphanedSessionSkipsFlushedInterval(t *testing.T) {
	setupTestDB(t)

	// A fixed midday window stays inside one local day, so these assertions do
	// not depend on the wall-clock time the suite runs at.
	start := time.Date(2026, 10, 18, 12, 0, 0, 0, time.Local)
	if err := storage.InsertSessionWithDaily(&storage.Session{
		AppName:      "Code",
		ExeName:      "code",
		ExePath:      `C:\code.exe`,
		AppID:        "code|aaaa1111",
		WindowTitle:  "main.go",
		StartTime:    start,
		EndTime:      start.Add(5 * time.Minute),
		DurationSecs: 300,
		Date:         storage.Today(),
	}, ""); err != nil {
		t.Fatalf("flush failed: %v", err)
	}
	if err := storage.SaveActiveSession(&storage.ActiveSessionRecord{
		AppName:   "Code",
		ExeName:   "code",
		ExePath:   `C:\code.exe`,
		AppID:     "code|aaaa1111",
		StartTime: start,
		LastSeen:  start.Add(5 * time.Minute),
		Date:      storage.Today(),
	}); err != nil {
		t.Fatalf("SaveActiveSession failed: %v", err)
	}

	before, err := storage.GetSessionsPaginated(100, 0, "", "")
	if err != nil {
		t.Fatalf("GetSessionsPaginated failed: %v", err)
	}

	tracker := &Tracker{}
	if err := tracker.recoverOrphanedSession(); err != nil {
		t.Fatalf("recoverOrphanedSession failed: %v", err)
	}

	after, err := storage.GetSessionsPaginated(100, 0, "", "")
	if err != nil {
		t.Fatalf("GetSessionsPaginated failed: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("recovery inserted a duplicate interval: %d session rows before, %d after", len(before), len(after))
	}

	active, err := storage.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession failed: %v", err)
	}
	if active != nil {
		t.Error("the stale active row should be cleared after recovery")
	}
}

// TestRecoverOrphanedSessionInsertsMissingInterval keeps the happy path pinned:
// when the interval never reached history, recovery inserts it exactly once.
func TestRecoverOrphanedSessionInsertsMissingInterval(t *testing.T) {
	setupTestDB(t)

	// A fixed midday window stays inside one local day, so these assertions do
	// not depend on the wall-clock time the suite runs at.
	start := time.Date(2026, 10, 18, 12, 0, 0, 0, time.Local)
	if err := storage.SaveActiveSession(&storage.ActiveSessionRecord{
		AppName:   "Code",
		ExeName:   "code",
		ExePath:   `C:\code.exe`,
		AppID:     "code|aaaa1111",
		StartTime: start,
		LastSeen:  start.Add(5 * time.Minute),
		Date:      storage.Today(),
	}); err != nil {
		t.Fatalf("SaveActiveSession failed: %v", err)
	}

	tracker := &Tracker{}
	if err := tracker.recoverOrphanedSession(); err != nil {
		t.Fatalf("recoverOrphanedSession failed: %v", err)
	}

	sessions, err := storage.GetSessionsPaginated(100, 0, "", "")
	if err != nil {
		t.Fatalf("GetSessionsPaginated failed: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("recovered %d sessions; want exactly 1", len(sessions))
	}
	if sessions[0].DurationSecs != 300 {
		t.Errorf("recovered duration = %d; want 300", sessions[0].DurationSecs)
	}

	active, err := storage.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession failed: %v", err)
	}
	if active != nil {
		t.Error("the active row should be cleared after recovery")
	}
}

// TestRecoverOrphanedSessionSplitsAtMidnight pins the day attribution of a
// crash across midnight: the recovered interval is split at local midnight
// instead of billing the whole span - and its date - to the start day.
func TestRecoverOrphanedSessionSplitsAtMidnight(t *testing.T) {
	setupTestDB(t)

	start := time.Date(2026, 10, 17, 23, 0, 0, 0, time.Local)
	lastSeen := time.Date(2026, 10, 18, 0, 30, 0, 0, time.Local)
	if err := storage.SaveActiveSession(&storage.ActiveSessionRecord{
		AppName:   "Code",
		ExeName:   "code",
		ExePath:   `C:\code.exe`,
		AppID:     "code|aaaa1111",
		StartTime: start,
		LastSeen:  lastSeen,
		Date:      "2026-10-17",
	}); err != nil {
		t.Fatalf("SaveActiveSession failed: %v", err)
	}

	tracker := &Tracker{}
	if err := tracker.recoverOrphanedSession(); err != nil {
		t.Fatalf("recoverOrphanedSession failed: %v", err)
	}

	sessions, err := storage.GetSessionsPaginated(100, 0, "", "")
	if err != nil {
		t.Fatalf("GetSessionsPaginated failed: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("recovered %d sessions; want the interval split into 2", len(sessions))
	}

	// Newest first: the post-midnight segment, then the pre-midnight one.
	if sessions[0].Date != "2026-10-18" || sessions[0].DurationSecs != 1800 {
		t.Errorf("post-midnight segment = %s/%ds; want 2026-10-18/1800", sessions[0].Date, sessions[0].DurationSecs)
	}
	if sessions[1].Date != "2026-10-17" || sessions[1].DurationSecs != 3600 {
		t.Errorf("pre-midnight segment = %s/%ds; want 2026-10-17/3600", sessions[1].Date, sessions[1].DurationSecs)
	}
}

// TestHandleIPCConnectionBoundsUnauthenticatedRead pins that the request line
// is read before the token is checked, so without a read bound any local
// process could stream bytes without a newline and exhaust memory.
func TestHandleIPCConnectionBoundsUnauthenticatedRead(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()

	tracker := &Tracker{ipcToken: "secret"}
	done := make(chan struct{})
	go func() {
		tracker.handleIPCConnection(server)
		close(done)
	}()

	payload := bytes.Repeat([]byte("a"), maxIPCLineBytes*4)
	written := make(chan int, 1)
	go func() {
		n, _ := client.Write(payload)
		written <- n
	}()

	select {
	case n := <-written:
		if n > maxIPCLineBytes+1 {
			t.Errorf("a peer pushed %d bytes past the %d-byte read bound", n, maxIPCLineBytes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the oversized write never unblocked; the read is unbounded")
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not finish after the read bound was reached")
	}
}

// TestHandleIPCConnectionAcceptsSmallRequest keeps the happy path pinned: a
// normal-sized authenticated command still gets its "ok" reply.
func TestHandleIPCConnectionAcceptsSmallRequest(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()

	c := testController(t)
	tracker := c.tracker
	go func() { queued := <-c.requests; queued.reply <- c.handle(queued.request) }()
	done := make(chan struct{})
	go func() {
		tracker.handleIPCConnection(server)
		close(done)
	}()

	request := controllerCommand("flush")
	data, _ := json.Marshal(request)
	if _, err := client.Write(append(data, '\n')); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	response, err := bufio.NewReader(client).ReadString('\n')
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	var parsed coreapi.Response
	if err := json.Unmarshal([]byte(strings.TrimSpace(response)), &parsed); err != nil || !parsed.OK || parsed.RequestID != request.RequestID {
		t.Errorf("invalid reply: %s", response)
	}
	<-done
}

// TestHandleIPCConnectionRepliesAfterSlowController pins M7: the read deadline
// must not cover the controller's work, or a reply is lost after the command
// was already applied.
func TestHandleIPCConnectionRepliesAfterSlowController(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()

	c := testController(t)
	original := ipcConnectionTimeout
	ipcConnectionTimeout = 100 * time.Millisecond
	t.Cleanup(func() { ipcConnectionTimeout = original })

	go func() {
		queued := <-c.requests
		// Longer than the read deadline, like a controller doing SQLite work.
		time.Sleep(3 * ipcConnectionTimeout)
		queued.reply <- c.handle(queued.request)
	}()
	done := make(chan struct{})
	go func() {
		c.tracker.handleIPCConnection(server)
		close(done)
	}()

	request := controllerCommand("status")
	data, _ := json.Marshal(request)
	if _, err := client.Write(append(data, '\n')); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	response, err := bufio.NewReader(client).ReadString('\n')
	if err != nil {
		t.Fatalf("reply lost after a slow controller: %v", err)
	}
	var parsed coreapi.Response
	if err := json.Unmarshal([]byte(strings.TrimSpace(response)), &parsed); err != nil || !parsed.OK || parsed.RequestID != request.RequestID {
		t.Errorf("invalid reply: %s", response)
	}
	<-done
}
