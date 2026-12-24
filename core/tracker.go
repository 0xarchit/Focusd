package core

import (
	"context"
	"errors"
	"fmt"
	"focusd/coreapi"
	"focusd/storage"
	"focusd/system"
	"log"
	"net"
	"sync"
	"time"
)

type activeSession struct {
	calendar    *sessionCalendar
	SessionID   string
	SliceID     string
	SiteName    string
	SiteKnown   bool
	Generation  uint64
	PrivacyMode string
	AppName     string
	ExeName     string
	ExePath     string
	AppID       string
	WindowTitle string
	StartTime   time.Time
	Date        string
}

// gapFactor is how much later than one poll interval a tick may arrive before
// it is treated as a sleep or hibernate rather than ordinary jitter.
const gapFactor = 3

// persistInterval is the shortest gap between two identical active-session
// writes.
const persistInterval = 30 * time.Second

type Tracker struct {
	writeCheckpoint func([]*storage.Session, *storage.ActiveSessionRecord) error
	// now is the wall-clock seam; nil means time.Now.
	now             func() time.Time
	ipcHandlers     sync.WaitGroup
	ipcDone         chan struct{}
	calendarFactory func() (*sessionCalendar, error)
	calendarErr     error
	sessionWriteErr error
	controller      *daemonController
	checkpointMu    sync.Mutex
	mu              sync.Mutex
	currentSession  *activeSession
	pollInterval    time.Duration
	pendingSessions []*storage.Session
	ctx             context.Context
	cancel          context.CancelFunc
	ipcToken        string
	lastPollAt      time.Time
	lastPersistAt   time.Time

	persistedAppName     string
	persistedExeName     string
	persistedWindowTitle string
	persistedStartTime   time.Time
	persistedDate        string

	// persistWrites counts completed active-session writes. Comparing counts
	// avoids depending on clock resolution, which on Windows is coarse enough
	// that two writes can share one tick.
	persistWrites int
}

func NewTracker() *Tracker {
	ctx, cancel := context.WithCancel(context.Background())
	pollSeconds := storage.GetTrackingIntervalSeconds()
	if pollSeconds < 1 {
		pollSeconds = 1
	}
	token, err := coreapi.EnsureIPCToken()
	if err != nil {
		// Without a token the daemon still runs, but it will refuse every
		// state-changing IPC command, so `focusd stop` cannot reach it.
		log.Printf("ERROR: IPC token unavailable, remote control disabled: %v", err)
	}
	return &Tracker{
		calendarFactory: captureWindowsCalendar,
		pollInterval:    time.Duration(pollSeconds) * time.Second,
		ctx:             ctx,
		cancel:          cancel,
		ipcToken:        token,
	}
}

func (t *Tracker) Start() error {
	return t.startControlled()
}

// clock reads the wall clock through the test seam.
func (t *Tracker) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *Tracker) Stop() {
	t.cancel()
}

// clearActiveSessionLogged removes the persisted active-session row, retrying
// briefly and logging when it still fails: an un-cleared row whose interval was
// already flushed to history would otherwise be re-inserted by recovery on the
// next start and bill the same time twice.
func clearActiveSessionLogged() {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = storage.ClearActiveSession(); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	log.Printf("ERROR: failed to clear active session: %v", err)
}

// recoveryBound is the latest wall-clock instant an orphaned interval may be
// billed to: the current clock, held back to the last sample the clock guard
// accepted so a stepped clock cannot bill time that never elapsed.
func (t *Tracker) recoveryBound() time.Time {
	bound := t.clock()
	if t.controller != nil && t.controller.guard != nil {
		if accepted := t.controller.guard.State().Accepted; accepted != nil && accepted.WallUTC.Before(bound) {
			bound = accepted.WallUTC
		}
	}
	return bound
}

func (t *Tracker) recoverOrphanedSession() error {
	return t.recoverOrphanedSessionAt(t.recoveryBound())
}

func (t *Tracker) recoverOrphanedSessionAt(bound time.Time) error {
	recovered, err := storage.RecoverActiveSession(bound)
	if err != nil {
		return fmt.Errorf("failed to recover active session from storage: %w", err)
	}
	if recovered == nil {
		return nil
	}

	if !recovered.SiteKnown {
		classified := ClassifyObservation(recovered.ExeName, recovered.ExePath, recovered.WindowTitle)
		if recovered.WindowTitle == privateWindowLabel(recovered.ExeName) {
			classified.StoredTitle = "[redacted]"
			classified.SiteName = ""
		}
		recovered.WindowTitle, recovered.SiteName, recovered.SiteKnown = classified.StoredTitle, classified.SiteName, true
	}
	var sessions []*storage.Session
	segments := splitRecoveredAtMidnight(recovered)
	if t.calendarFactory != nil {
		calendar, err := t.calendarFactory()
		if err != nil {
			t.calendarErr = err
			return err
		}
		segments, err = splitSessionWithCalendar(&activeSession{SessionID: recovered.SessionID, SliceID: recovered.SliceID, SiteName: recovered.SiteName, SiteKnown: recovered.SiteKnown, Generation: recovered.Generation, AppName: recovered.AppName, ExeName: recovered.ExeName, ExePath: recovered.ExePath, AppID: recovered.AppID, WindowTitle: recovered.WindowTitle, StartTime: recovered.StartTime, Date: recovered.Date}, recovered.EndTime, calendar)
		if err != nil {
			t.calendarErr = err
			return err
		}
	}
	for _, segment := range segments {
		alreadyStored, err := storage.SessionExists(segment)
		if err != nil {
			return fmt.Errorf("failed to check for a stored copy of the session: %w", err)
		}
		if alreadyStored {
			// The interval reached history before the active row survived a
			// failed shutdown clear; inserting again would bill the time twice.
			log.Printf("WARN: recovered session is already in history; skipping insert")
			continue
		}
		sessions = append(sessions, segment)
	}
	return storage.WriteCheckpoint(sessions, nil)
}

// splitRecoveredAtMidnight splits an orphaned interval at local-midnight
// boundaries, so a session that was still active when the machine crashed
// across midnight is billed to the days it actually covers.
func splitRecoveredAtMidnight(s *storage.Session) []*storage.Session {
	if s.EndTime.IsZero() || !s.EndTime.After(s.StartTime) {
		return []*storage.Session{s}
	}

	var out []*storage.Session
	start := s.StartTime
	date := s.Date
	for {
		nextMidnight := time.Date(start.Year(), start.Month(), start.Day()+1, 0, 0, 0, 0, time.Local)
		if !s.EndTime.After(nextMidnight) {
			segment := *s
			segment.StartTime = start
			segment.SliceID = sliceID(s.SessionID, start)
			segment.Date = date
			segment.DurationSecs = int(s.EndTime.Unix() - start.Unix())
			out = append(out, &segment)
			return out
		}

		segment := *s
		segment.StartTime = start
		segment.SliceID = sliceID(s.SessionID, start)
		segment.EndTime = nextMidnight
		segment.Date = date
		segment.DurationSecs = int(nextMidnight.Unix() - start.Unix())
		out = append(out, &segment)

		start = nextMidnight
		date = nextMidnight.Format("2006-01-02")
	}
}

// needsPersist reports whether the in-memory session differs from what was last
// written. Caller holds t.mu.
func (t *Tracker) needsPersist() bool {
	if t.currentSession == nil {
		return false
	}
	return t.currentSession.AppName != t.persistedAppName ||
		t.currentSession.ExeName != t.persistedExeName ||
		t.currentSession.WindowTitle != t.persistedWindowTitle ||
		!t.currentSession.StartTime.Equal(t.persistedStartTime) ||
		t.currentSession.Date != t.persistedDate
}

// persistActiveSession writes the active session unless nothing changed and the
// throttle window has not elapsed. lastSeen still advances on the slow tick, so
// orphan recovery does not bill a crash as active time.
func (t *Tracker) persistActiveSession() error {
	return t.writeActiveSession(false)
}

func (t *Tracker) forcePersistActiveSession() error {
	return t.writeActiveSession(true)
}

// indexOfInterval finds the pending interval a rejected slice came from.
func indexOfInterval(sessions []*storage.Session, target *storage.Session) int {
	for i, session := range sessions {
		if session == nil {
			continue
		}
		if session.SliceID != "" && session.SliceID == target.SliceID {
			return i
		}
		if session.SessionID == target.SessionID && session.StartTime.Equal(target.StartTime) {
			return i
		}
	}
	return -1
}

// writeActiveSession snapshots the session under t.mu and performs the SQLite
// write outside it: a busy or slow disk must not stall the poll loop or the
// IPC handlers queued on the mutex.
//
// A validation error is permanent for the interval that caused it, so that
// interval is saved separately for recovery and the rest of the checkpoint
// retried. Intervals stay pending until one of the writes succeeds.
func (t *Tracker) writeActiveSession(force bool) error {
	t.checkpointMu.Lock()
	defer t.checkpointMu.Unlock()
	t.mu.Lock()
	if t.calendarErr != nil {
		err := t.calendarErr
		t.mu.Unlock()
		return err
	}

	now := t.clock()
	changed := t.needsPersist()
	if !force && len(t.pendingSessions) == 0 && t.currentSession != nil && !changed && now.Sub(t.lastPersistAt) < persistInterval {
		t.mu.Unlock()
		return nil
	}
	var record *storage.ActiveSessionRecord
	if t.currentSession != nil {
		start := t.currentSession.StartTime
		// The wall clock can step between Observe and session creation.
		// Bound the heartbeat by both elapsed activity and the accepted sample.
		lastSeen := start.Round(0).Add(max(now.Sub(start), 0))
		if t.controller != nil && t.controller.guard != nil {
			if accepted := t.controller.guard.State().Accepted; accepted != nil && accepted.WallUTC.Before(lastSeen) {
				lastSeen = accepted.WallUTC
			}
		}
		if lastSeen.Before(start) {
			lastSeen = start.Round(0)
		}
		record = &storage.ActiveSessionRecord{
			SessionID:   t.currentSession.SessionID,
			SliceID:     t.currentSession.SliceID,
			SiteName:    t.currentSession.SiteName,
			SiteKnown:   t.currentSession.SiteKnown,
			Generation:  t.currentSession.Generation,
			AppName:     t.currentSession.AppName,
			ExeName:     t.currentSession.ExeName,
			ExePath:     t.currentSession.ExePath,
			AppID:       t.currentSession.AppID,
			WindowTitle: t.currentSession.WindowTitle,
			StartTime:   t.currentSession.StartTime,
			LastSeen:    lastSeen,
			Date:        t.currentSession.Date,
		}
	}
	pending := t.pendingSessions[:0]
	for _, session := range t.pendingSessions {
		if session != nil {
			pending = append(pending, session)
		}
	}
	t.pendingSessions = pending
	originals := append([]*storage.Session(nil), pending...)
	remaining := append([]*storage.Session(nil), originals...)
	sessions := make([]*storage.Session, len(originals))
	for i, session := range originals {
		clone := *session
		sessions[i] = &clone
	}
	active := t.currentSession
	write := t.writeCheckpoint
	t.mu.Unlock()
	for _, session := range sessions {
		if !session.SiteKnown {
			classified := ClassifyObservation(session.ExeName, session.ExePath, session.WindowTitle)
			session.WindowTitle, session.SiteName, session.SiteKnown = classified.StoredTitle, classified.SiteName, true
		}
	}
	if write == nil {
		write = storage.WriteCheckpoint
	}
	quarantined := make(map[*storage.Session]bool)
	var err, archiveErr error
	for {
		err = write(sessions, record)
		if err == nil {
			break
		}
		var invalid *storage.InvalidSessionError
		if !errors.As(err, &invalid) {
			break
		}
		index := indexOfInterval(sessions, &invalid.Slice)
		if index < 0 {
			// The rejection cannot be attributed to a pending interval; keep it
			// pending rather than dropping data we do not understand.
			break
		}
		if saveErr := storage.SaveRejectedInterval(invalid); saveErr != nil {
			// Leave this interval pending and give the healthy rows a chance
			// to commit even if the recovery write was unavailable.
			archiveErr = fmt.Errorf("preserve rejected tracking interval: %w", saveErr)
		} else {
			log.Printf("WARN: stored rejected tracking interval for recovery: %v", err)
			quarantined[remaining[index]] = true
		}
		sessions = append(sessions[:index], sessions[index+1:]...)
		remaining = append(remaining[:index], remaining[index+1:]...)
	}

	if err != nil {
		err = errors.Join(err, archiveErr)
		t.mu.Lock()
		t.sessionWriteErr = err
		t.pendingSessions = dropSessions(t.pendingSessions, quarantined)
		t.mu.Unlock()
		log.Printf("ERROR: failed to save active session: %v", err)
		return err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.sessionWriteErr = archiveErr
	finished := make(map[*storage.Session]bool, len(remaining)+len(quarantined))
	for _, session := range remaining {
		finished[session] = true
	}
	for session := range quarantined {
		finished[session] = true
	}
	// Direct helper callers may append while SQLite is busy. Remove only the
	// intervals this checkpoint committed or quarantined; preserve newer
	// pending intervals and identities.
	t.pendingSessions = dropSessions(t.pendingSessions, finished)
	// Only mark as persisted when the same session is still active; a newer
	// session started mid-write sets its own bookkeeping on its first persist.
	if record != nil && t.currentSession == active && t.currentSession != nil &&
		t.currentSession.SessionID == record.SessionID && t.currentSession.SliceID == record.SliceID &&
		t.currentSession.Generation == record.Generation &&
		t.currentSession.StartTime.Equal(record.StartTime) &&
		t.currentSession.AppName == record.AppName {
		t.persistedAppName = record.AppName
		t.persistedExeName = record.ExeName
		t.persistedWindowTitle = record.WindowTitle
		t.persistedStartTime = record.StartTime
		t.persistedDate = record.Date
	}
	t.lastPersistAt = now
	t.persistWrites++
	return archiveErr
}

// dropSessions removes the marked pointers from a pending queue in place.
func dropSessions(pending []*storage.Session, marked map[*storage.Session]bool) []*storage.Session {
	if len(marked) == 0 {
		return pending
	}
	kept := pending[:0]
	for _, session := range pending {
		if !marked[session] {
			kept = append(kept, session)
		}
	}
	return kept
}

// readIdleSeconds is a seam over the Win32 idle clock so session accounting
// can be tested without real keyboard state.
var readIdleSeconds = system.GetIdleSeconds

// idleFor reports whether the user has been away long enough that time should
// stop accruing, and for how long they have been idle.
func (t *Tracker) idleFor() (bool, time.Duration) {
	if system.GetTrackWhileIdle() {
		return false, 0
	}

	threshold := system.GetIdleThresholdMinutes()
	if threshold <= 0 {
		return false, 0
	}

	idleSeconds, err := readIdleSeconds()
	if err != nil {
		// If the input state cannot be read, keep tracking rather than
		// silently dropping time.
		return false, 0
	}
	if idleSeconds < threshold*60 {
		return false, 0
	}
	return true, time.Duration(idleSeconds) * time.Second
}

// detectWallClockGap closes the running session when the wall clock jumped much
// further than one poll interval, which means the machine slept or hibernated.
func (t *Tracker) detectWallClockGap() {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.clock()
	if t.lastPollAt.IsZero() {
		t.lastPollAt = now
		return
	}

	prev := t.lastPollAt
	gap := now.Sub(prev)
	t.lastPollAt = now

	if t.currentSession == nil {
		return
	}
	if gap > gapFactor*t.pollInterval {
		// End the session at the last poll, not at now: the sleep interval
		// itself is not time the user spent in the app.
		log.Printf("WARN: wall clock gap of %s detected, closing session", gap)
		t.closeCurrentSessionAt(prev)
	}
}

// pollObservation is one reading of the foreground window, decoupled from the
// Win32 calls so session decisions can be tested directly.
type pollObservation struct {
	exeName string
	exePath string
	appID   string
	title   string
}

func (t *Tracker) poll() {
	if t.controller == nil {
		t.detectWallClockGap()
	}
	if t.controller != nil {
		state, err := system.ReadSessionState()
		if err != nil || !state.Active() {
			t.controller.reminders.setPresent(time.Now(), false)
			t.mu.Lock()
			t.closeCurrentSession()
			t.mu.Unlock()
			return
		}
		t.controller.reminders.setPresent(time.Now(), true)
	}

	// Idle time must not accrue: close the session at the moment the user
	// stopped interacting, so the away stretch is never billed. Returning to
	// any window then starts a fresh session.
	if idle, idleFor := t.idleFor(); idle {
		if t.controller != nil {
			t.controller.reminders.setPresent(time.Now(), false)
		}
		t.mu.Lock()
		t.closeCurrentSessionAt(t.clock().Add(-idleFor))
		t.mu.Unlock()
		return
	}

	info, err := system.GetForegroundWindowInfo()
	if err != nil || info == nil || info.ExeName == "" {
		t.mu.Lock()
		if t.currentSession != nil {
			t.closeCurrentSession()
		}
		t.mu.Unlock()
		return
	}

	if system.IsWhitelisted(info.ExeName) {
		t.mu.Lock()
		if t.currentSession != nil {
			t.closeCurrentSession()
		}
		t.mu.Unlock()
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.applyPoll(&pollObservation{
		exeName: info.ExeName,
		exePath: info.ExePath,
		appID:   info.AppID,
		title:   info.Title,
	})
}

// applyPoll updates session state from one observation. Caller holds t.mu.
func (t *Tracker) applyPoll(obs *pollObservation) {
	// Compute the stored form once: the comparison below must see the same
	// text that gets persisted, or a private or redacted title looks changed
	// on every poll and splits the session.
	mode := system.GetPrivacyMode()
	classified := classifyWindow(obs.exeName, obs.exePath, obs.title, mode)
	stored := classified.StoredTitle

	if t.currentSession != nil {
		policyChanged := t.currentSession.PrivacyMode != "" && t.currentSession.PrivacyMode != mode
		// Identity, not the exe base name, decides whether this is the same
		// app. Firefox and Firefox Nightly share a base name.
		isSameApp := t.currentSession.AppID == obs.appID &&
			(t.currentSession.ExeName == obs.exeName || obs.appID == "")

		// A blank caption means a child window of the app we are already
		// tracking took focus. Closing here would split one session into many
		// and inflate open counts for no user-visible change.
		if isSameApp && obs.title == "" && !policyChanged {
			return
		}
		if isSameApp && obs.title == "" && policyChanged {
			classified = classifyWindow(obs.exeName, obs.exePath, t.currentSession.WindowTitle, mode)
			stored = classified.StoredTitle
		}

		isBrowser := classified.Browser

		// Browsers compare on the cleaned title: a raw title ticks with notification
		// counts and tab-group noise, which would split the session repeatedly.
		isSameTitle := t.currentSession.WindowTitle == stored
		if isBrowser && isSameApp {
			if !t.currentSession.SiteKnown {
				previous := classifyWindow(t.currentSession.ExeName, t.currentSession.ExePath, t.currentSession.WindowTitle, mode)
				t.currentSession.SiteName, t.currentSession.SiteKnown = previous.SiteName, true
			}
			isSameTitle = t.currentSession.SiteName == classified.SiteName && cleanWindowTitle(t.currentSession.WindowTitle, obs.exeName) ==
				cleanWindowTitle(stored, obs.exeName)
		}

		if isSameApp && !policyChanged && (!isBrowser || isSameTitle) {
			return
		}
		t.closeCurrentSession()
		if t.calendarErr != nil {
			return
		}
	}

	if stored == "" {
		// No previous session to attach to and nothing to record a title for.
		return
	}

	identity := system.ResolveIdentity(obs.exeName, obs.exePath)
	displayName := system.ResolveDisplayName(identity.AppID, identity.ExeName, identity.DisplayName)

	generation, err := storage.GetDataGeneration()
	if err != nil {
		log.Printf("ERROR: data generation unavailable: %v", err)
		return
	}
	t.startSession(activeSession{
		PrivacyMode: mode,
		SiteName:    classified.SiteName, SiteKnown: true, Generation: generation,
		AppName:     displayName,
		ExeName:     obs.exeName,
		ExePath:     obs.exePath,
		AppID:       obs.appID,
		WindowTitle: stored,
	}, t.clock())
}

// startSession starts a distinct interval from an already classified
// foreground observation. Caller holds t.mu.
func (t *Tracker) startSession(s activeSession, started time.Time) {
	id, err := randomClockID()
	if err != nil {
		log.Printf("ERROR: session identity unavailable: %v", err)
		return
	}
	s.SessionID, s.SliceID = id, sliceID(id, started)
	s.StartTime, s.Date = started, dateStr(started)
	if s.calendar == nil && t.calendarFactory != nil {
		s.calendar, err = t.calendarFactory()
	}
	if err == nil && s.calendar != nil {
		s.Date, err = s.calendar.date(started)
	}
	if err != nil {
		t.calendarErr = err
		return
	}
	t.currentSession = &s
}

// privateWindowLabel is the placeholder stored for a private browsing session.
func privateWindowLabel(exeName string) string {
	base := baseExeName(exeName)
	if base == "" {
		return "Private Browsing"
	}
	return "Private Browsing (" + base + ")"
}

func (t *Tracker) closeCurrentSession() {
	t.closeCurrentSessionAt(t.clock())
}

// closeCurrentSessionAt ends the running session at end rather than at the wall
// clock, so callers can exclude time that was not real use: an idle stretch or
// a sleep gap. Caller holds t.mu.
func (t *Tracker) closeCurrentSessionAt(end time.Time) {
	if t.currentSession == nil {
		return
	}
	if end.Before(t.currentSession.StartTime) {
		// Never bill negative time; an idle clock that predates the session
		// start must not drop the session entirely.
		end = t.currentSession.StartTime
	}
	// Stored boundaries are wall clock, and a wall step must not leave the
	// interval longer or shorter than the time that actually elapsed.
	end = boundedEnd(t.currentSession.StartTime, end)
	var slices []*storage.Session
	if t.currentSession.calendar != nil {
		var err error
		slices, err = splitSessionWithCalendar(t.currentSession, end, t.currentSession.calendar)
		if err != nil {
			t.calendarErr = err
			return
		}
	} else {
		slices = splitSessionAtMidnight(t.currentSession, end)
	}
	t.pendingSessions = append(t.pendingSessions, slices...)
	t.currentSession = nil
}

// reconcileWallSeconds decides how many seconds to bill for an interval whose
// stored boundaries are wall clock but whose elapsed time may have come from
// the monotonic clock. Windows steps the wall clock (typically just after
// resume), and the two then disagree. Keep the stored boundaries for small
// differences. A larger step between clock observations needs the same
// elapsed-time bound as one seen by the clock guard.
func reconcileWallSeconds(wallSeconds int64, elapsed time.Duration) int64 {
	seconds := int64(elapsed / time.Second)
	tolerance := int64(sessionClockTolerance / time.Second)
	if wallSeconds-seconds > tolerance || seconds-wallSeconds > tolerance {
		return seconds
	}
	return wallSeconds
}

// boundedEnd returns end as a wall-clock time, rebased on the monotonic
// elapsed time when the wall clock moved implausibly far. Callers must bill
// against the returned value, not the raw end.
func boundedEnd(start, end time.Time) time.Time {
	elapsed := end.Sub(start)
	if elapsed < 0 {
		elapsed = 0
	}
	wallSeconds := end.Unix() - start.Unix()
	if reconcileWallSeconds(wallSeconds, elapsed) != wallSeconds {
		return start.Round(0).Add(elapsed)
	}
	return end.Round(0)
}

// sliceSeconds returns the whole seconds to bill for an interval whose end has
// already been bounded, and false when it is shorter than a second. The value
// is the wall-clock difference the stored boundaries will have, so storage
// validation can never reject it.
func sliceSeconds(start, end time.Time) (int, bool) {
	if end.Sub(start) < time.Second {
		return 0, false
	}
	return int(end.Unix() - start.Unix()), true
}

// splitSessionAtMidnight breaks a session into one slice per calendar day.
// Every boundary is walked, not just the most recent, because a session can span
// several days after a crash or a resume from sleep.
func splitSessionAtMidnight(s *activeSession, now time.Time) []*storage.Session {
	if s == nil {
		return nil
	}
	now = boundedEnd(s.StartTime, now)
	if !now.After(s.StartTime) {
		return nil
	}

	var out []*storage.Session
	cursor := s.StartTime

	for {
		midnight := startOfDayAfter(cursor)
		if !midnight.Before(now) {
			break
		}
		if duration, ok := sliceSeconds(cursor, midnight); ok {
			out = append(out, &storage.Session{
				SessionID: s.SessionID, SliceID: sliceID(s.SessionID, cursor), SiteName: s.SiteName, SiteKnown: s.SiteKnown, Generation: s.Generation,
				AppName:      s.AppName,
				ExeName:      s.ExeName,
				ExePath:      s.ExePath,
				AppID:        s.AppID,
				WindowTitle:  s.WindowTitle,
				StartTime:    cursor,
				EndTime:      midnight,
				DurationSecs: duration,
				Date:         dateStr(cursor),
			})
		}
		cursor = midnight
	}

	if duration, ok := sliceSeconds(cursor, now); ok {
		out = append(out, &storage.Session{
			SessionID: s.SessionID, SliceID: sliceID(s.SessionID, cursor), SiteName: s.SiteName, SiteKnown: s.SiteKnown, Generation: s.Generation,
			AppName:      s.AppName,
			ExeName:      s.ExeName,
			ExePath:      s.ExePath,
			AppID:        s.AppID,
			WindowTitle:  s.WindowTitle,
			StartTime:    cursor,
			EndTime:      now,
			DurationSecs: duration,
			Date:         dateStr(cursor),
		})
	}

	return out
}

// startOfDayAfter returns the first local midnight strictly after t.
func startOfDayAfter(t time.Time) time.Time {
	midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	if !midnight.After(t) {
		midnight = midnight.AddDate(0, 0, 1)
	}
	return midnight
}

func dateStr(t time.Time) string {
	return t.Format("2006-01-02")
}

// rotateActiveSessionAtMidnight is the single writer for rebasing a session
// across local midnight.
func (t *Tracker) rotateActiveSessionAtMidnight() {
	if t.currentSession == nil {
		return
	}

	start := t.currentSession.StartTime
	now := boundedEnd(start, t.clock())
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	date := dateStr(midnight)
	if t.currentSession.calendar != nil {
		var err error
		midnight, _, err = t.currentSession.calendar.dayBounds(now)
		if err == nil {
			date, err = t.currentSession.calendar.date(midnight)
		}
		if err != nil {
			t.calendarErr = err
			return
		}
	}
	if !t.currentSession.StartTime.Before(midnight) {
		return
	}

	// Write the elapsed slice for the previous day before rebasing, so the two
	// halves are recorded exactly once.
	var slices []*storage.Session
	if t.currentSession.calendar != nil {
		var err error
		slices, err = splitSessionWithCalendar(t.currentSession, midnight, t.currentSession.calendar)
		if err != nil {
			t.calendarErr = err
			return
		}
	} else {
		slices = splitSessionAtMidnight(t.currentSession, midnight)
	}
	t.pendingSessions = append(t.pendingSessions, slices...)

	// Shift the live baseline to midnight while retaining its monotonic reading.
	t.currentSession.StartTime = start.Add(midnight.Sub(start.Round(0)))
	t.currentSession.SliceID = sliceID(t.currentSession.SessionID, midnight)
	t.currentSession.Date = date

}

func (t *Tracker) flushCurrentSession() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeCurrentSession()
	if t.calendarErr != nil {
		return t.calendarErr
	}
	return nil
}

func (t *Tracker) flushPendingSessions() error {
	return t.writeActiveSession(true)
}

func sliceID(sessionID string, start time.Time) string {
	if sessionID == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d", sessionID, start.Unix())
}

// flushForRead persists what a read needs without closing the live session.
// The IPC flush command backs `focusd status`, `focusd stats`, and the TUI
// refresh, which only want current data on disk; closing the session here
// fragmented it, bumped open counts, and dropped the active_session row until
// the next poll. Closing a session is stop's job.
func (t *Tracker) flushForRead() error {
	if err := t.flushPendingSessions(); err != nil {
		return t.flushPendingSessions()
	}
	return nil
}

func (t *Tracker) startIPCOnPort(listener net.Listener) {
	if t.ipcDone != nil {
		defer close(t.ipcDone)
	}
	defer listener.Close()
	slots := make(chan struct{}, 8)
	go func() { <-t.ctx.Done(); listener.Close() }()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if t.ctx.Err() != nil {
				return
			}
			continue
		}
		select {
		case slots <- struct{}{}:
			t.ipcHandlers.Add(1)
			go func() { defer t.ipcHandlers.Done(); defer func() { <-slots }(); t.handleIPCConnection(conn) }()
		default:
			conn.Close()
		}
	}
}

const maxIPCLineBytes = coreapi.MaxIPCBytes

// ipcConnectionTimeout bounds each IPC read and write separately. The
// controller runs requests inline and can spend longer than this persisting
// tracking data, so one absolute connection deadline would drop the reply
// after the command had already been applied.
var ipcConnectionTimeout = 3 * time.Second

func (t *Tracker) handleIPCConnection(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(ipcConnectionTimeout))
	request, err := coreapi.ReadRequest(conn)
	if err != nil {
		return
	}
	if !coreapi.TokensMatch(request.Token, t.ipcToken) || t.controller == nil || request.Generation != t.controller.generation {
		return
	}
	response := t.SubmitRequest(request)
	_ = conn.SetWriteDeadline(time.Now().Add(ipcConnectionTimeout))
	_ = coreapi.WriteResponse(conn, response)
}
