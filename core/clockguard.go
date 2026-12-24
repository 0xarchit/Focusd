package core

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"focusd/coreapi"
	"focusd/storage"
	"focusd/system"
)

const ClockChangeTolerance = 120 * time.Second
const ClockUnknownBootGap = 30 * 24 * time.Hour

// Allow a few seconds of clock jitter in a session. Retention uses the
// larger ClockChangeTolerance, including drift since the original anchor.
const sessionClockTolerance = 3 * time.Second
const clockTick = 100 * time.Nanosecond
const clockTicksPerSecond = uint64(time.Second / clockTick)
const clockCheckpointTicks = 30 * clockTicksPerSecond

type ClockEvent struct {
	Discontinuity bool
	Adjusted      bool
	Slept         bool
	ZoneChanged   bool
	LastSafe      time.Time
}
type ClockGuard struct {
	mu                    sync.Mutex
	state                 storage.ClockState
	last                  *storage.ClockCheckpoint
	malformed             bool
	checkpointPending     bool
	lastCheckpointAttempt uint64
	saveState             func(storage.ClockState) error
}

func NewClockGuard() (*ClockGuard, error) {
	state, err := storage.GetClockState()
	if errors.Is(err, storage.ErrMalformedClockState) {
		return &ClockGuard{state: storage.ClockState{Version: 1}, malformed: true}, nil
	}
	if err != nil {
		return nil, err
	}
	return &ClockGuard{state: state}, nil
}
func checkpoint(sample system.ClockSample) storage.ClockCheckpoint {
	return storage.ClockCheckpoint{WallUTC: sample.WallUTC.UTC(), InterruptTicks: sample.InterruptTicks,
		UnbiasedTicks: sample.UnbiasedTicks, BootID: sample.BootID, ZoneKey: sample.ZoneKey, OffsetSeconds: sample.OffsetSeconds}
}
func cloneClockState(state storage.ClockState) storage.ClockState {
	if state.Accepted != nil {
		copy := *state.Accepted
		state.Accepted = &copy
	}
	if state.Anchor != nil {
		copy := *state.Anchor
		state.Anchor = &copy
	}
	if state.Incident != nil {
		copy := *state.Incident
		state.Incident = &copy
	}
	return state
}
func (g *ClockGuard) State() storage.ClockState {
	g.mu.Lock()
	defer g.mu.Unlock()
	return cloneClockState(g.state)
}

func (g *ClockGuard) hasPendingCheckpoint() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.checkpointPending
}

func sameBoot(a, b storage.ClockCheckpoint) bool { return a.BootID != "" && a.BootID == b.BootID }
func elapsedSeconds(a, b uint64) (float64, bool) {
	if b < a {
		return 0, false
	}
	return float64(b-a) / float64(clockTicksPerSecond), true
}
func wallSeconds(a, b time.Time) float64 {
	return float64(b.Unix()-a.Unix()) + float64(b.Nanosecond()-a.Nanosecond())/1e9
}
func clockDriftSeconds(a, b storage.ClockCheckpoint) float64 {
	elapsed, ok := elapsedSeconds(a.InterruptTicks, b.InterruptTicks)
	if !ok {
		return math.Inf(1)
	}
	return math.Abs(wallSeconds(a.WallUTC, b.WallUTC) - elapsed)
}
func randomClockID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}
func (g *ClockGuard) save() error {
	write := g.saveState
	if write == nil {
		write = storage.SaveClockState
	}
	err := write(cloneClockState(g.state))
	g.checkpointPending = err != nil
	return err
}

func (g *ClockGuard) Observe(sample system.ClockSample, startup bool) (ClockEvent, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	current := checkpoint(sample)
	if current.WallUTC.IsZero() {
		return ClockEvent{}, fmt.Errorf("empty system clock sample")
	}

	state := cloneClockState(g.state)
	event := ClockEvent{}
	newBaseline := startup || g.last == nil
	if !newBaseline {
		previous := *g.last
		event.LastSafe = previous.WallUTC
		event.ZoneChanged = previous.ZoneKey != current.ZoneKey
		if elapsed, ok := elapsedSeconds(previous.InterruptTicks, current.InterruptTicks); ok {
			if active, ok := elapsedSeconds(previous.UnbiasedTicks, current.UnbiasedTicks); ok {
				event.Slept = elapsed-active > 2
			}
		}
		drift := clockDriftSeconds(previous, current)
		event.Discontinuity = drift > ClockChangeTolerance.Seconds()
		if state.Anchor != nil && sameBoot(*state.Anchor, current) && clockDriftSeconds(*state.Anchor, current) > ClockChangeTolerance.Seconds() {
			event.Discontinuity = true
		}
		if !event.Discontinuity && !event.Slept && !event.ZoneChanged && drift > sessionClockTolerance.Seconds() {
			// Project the last sample forward by actual elapsed time on the
			// old clock. The next interval starts on the corrected clock.
			event.Adjusted = true
			event.LastSafe = previous.WallUTC.Add(time.Duration(current.InterruptTicks-previous.InterruptTicks) * clockTick)
		}
	}

	// An offline gap cannot measure elapsed time. Hold destructive cleanup
	// after a suspicious date change, while tracking uses the new baseline.
	hold := event.Discontinuity || current.WallUTC.Year() < 2020 || current.WallUTC.Year() > 2100
	if newBaseline && state.Accepted != nil {
		delta := wallSeconds(state.Accepted.WallUTC, current.WallUTC)
		hold = hold || delta < -ClockChangeTolerance.Seconds() || delta > ClockUnknownBootGap.Seconds()
	}
	legacyWarning := state.Incident != nil || g.malformed
	if newBaseline || legacyWarning {
		// Resume before clearing the checkpoint. Both steps can be retried
		// after a failed write or a daemon restart.
		if err := coreapi.ResumeFrozenPomodoroAt(current.WallUTC); err != nil {
			return event, err
		}
		state.Incident = nil
		state.AcceptedExplicit = false
	}
	if event.Discontinuity || legacyWarning || hold && !state.RetentionHold {
		state.Epoch++
	}
	state.RetentionHold = state.RetentionHold || hold || legacyWarning
	state.Accepted = &current
	if newBaseline || event.Discontinuity || state.Anchor == nil {
		anchor := current
		state.Anchor = &anchor
	}
	policyChanged := newBaseline || event.Discontinuity || legacyWarning || state.Epoch != g.state.Epoch
	checkpointDue := current.InterruptTicks < g.lastCheckpointAttempt ||
		current.InterruptTicks-g.lastCheckpointAttempt >= clockCheckpointTicks
	g.state = state
	g.malformed = false
	g.last = &current
	if checkpointDue || (policyChanged && !g.checkpointPending) {
		g.lastCheckpointAttempt = current.InterruptTicks
		if err := g.save(); err != nil {
			log.Printf("WARN: save clock checkpoint: %v", err)
		}
	}
	return event, nil
}

// Persist checkpoints the latest accepted observation on clean daemon shutdown.
func (g *ClockGuard) Persist() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.malformed {
		return nil
	}
	return g.save()
}
