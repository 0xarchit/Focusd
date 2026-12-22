package cli

import (
	"errors"
	"testing"
	"time"

	"focusd/coreapi"
)

func busyStop() (coreapi.Response, error) {
	response := coreapi.Response{State: "busy", Error: "tracking database operation is running"}
	return response, &coreapi.RPCError{Response: response}
}

func noProbe(t *testing.T) func() coreapi.DaemonLiveness {
	t.Helper()
	return func() coreapi.DaemonLiveness {
		t.Fatal("daemon state must not be probed after a daemon answer")
		return coreapi.DaemonUnknown
	}
}

// TestStopDaemonRetriesBusy pins M3/L37: a busy reply means a reset is running,
// so the stop is retried instead of killing the daemon mid-backup.
func TestStopDaemonRetriesBusy(t *testing.T) {
	clock := time.Unix(0, 0)
	calls := 0
	call := func(coreapi.Request) (coreapi.Response, error) {
		calls++
		if calls < 3 {
			return busyStop()
		}
		return coreapi.Response{OK: true}, nil
	}
	response, err := stopDaemon(call, noProbe(t), func() time.Time { return clock }, func(delay time.Duration) { clock = clock.Add(delay) })
	if err != nil || !response.OK || calls != 3 {
		t.Fatalf("response=%+v err=%v calls=%d; want success on the third attempt", response, err, calls)
	}
}

// TestStopDaemonBoundsBusyRetries pins that a permanently busy daemon is
// reported, not retried forever.
func TestStopDaemonBoundsBusyRetries(t *testing.T) {
	clock := time.Unix(0, 0)
	calls := 0
	call := func(coreapi.Request) (coreapi.Response, error) {
		calls++
		return busyStop()
	}
	_, err := stopDaemon(call, noProbe(t), func() time.Time { return clock }, func(delay time.Duration) { clock = clock.Add(delay) })
	var rpcError *coreapi.RPCError
	if !errors.As(err, &rpcError) || calls < 2 {
		t.Fatalf("err=%v calls=%d; want the busy rejection after bounded retries", err, calls)
	}
}

// TestStopDaemonDoesNotRetryFinalRejections pins that failed/guarded receipts
// are reported immediately: retrying cannot make them succeed, and the daemon
// must never be killed for them.
func TestStopDaemonDoesNotRetryFinalRejections(t *testing.T) {
	for _, state := range []string{"failed", "guarded"} {
		t.Run(state, func(t *testing.T) {
			calls := 0
			call := func(coreapi.Request) (coreapi.Response, error) {
				calls++
				response := coreapi.Response{State: state, Error: "unsaved activity may be lost"}
				return response, &coreapi.RPCError{Response: response}
			}
			_, err := stopDaemon(call, noProbe(t), time.Now, func(time.Duration) { t.Fatal("a final rejection must not be retried") })
			var rpcError *coreapi.RPCError
			if !errors.As(err, &rpcError) || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}

// TestStopDaemonReportsTransportErrorWhenGone pins that an unreachable daemon
// with no live discovery stays a plain transport error, so the CLI reports
// "not running" instead of killing anything.
func TestStopDaemonReportsTransportErrorWhenGone(t *testing.T) {
	transport := errors.New("dial tcp 127.0.0.1: connection refused")
	_, err := stopDaemon(
		func(coreapi.Request) (coreapi.Response, error) { return coreapi.Response{}, transport },
		func() coreapi.DaemonLiveness { return coreapi.DaemonStopped },
		time.Now,
		func(time.Duration) { t.Fatal("a stopped daemon must not be retried") },
	)
	var rpcError *coreapi.RPCError
	if !errors.Is(err, transport) || errors.As(err, &rpcError) {
		t.Fatalf("err=%v; want the transport error untouched", err)
	}
}

// TestStopDaemonRetriesAfterClientTimeout pins P1: the client connection
// deadline expiring is an uncertain outcome. The daemon is still alive, so the
// stop is retried instead of being treated as grounds for a forced kill.
func TestStopDaemonRetriesAfterClientTimeout(t *testing.T) {
	clock := time.Unix(0, 0)
	timeout := errors.New("read IPC envelope: i/o timeout")
	calls := 0
	call := func(coreapi.Request) (coreapi.Response, error) {
		calls++
		if calls == 1 {
			return coreapi.Response{}, timeout
		}
		return coreapi.Response{OK: true}, nil
	}
	response, err := stopDaemon(call, func() coreapi.DaemonLiveness { return coreapi.DaemonAlive }, func() time.Time { return clock }, func(delay time.Duration) { clock = clock.Add(delay) })
	if err != nil || !response.OK || calls != 2 {
		t.Fatalf("response=%+v err=%v calls=%d; want the stop retried to success", response, err, calls)
	}
}

// TestStopDaemonNeverKillsWhileDaemonAlive pins the other half of P1: when the
// client keeps timing out but the daemon process stays alive, the outcome must
// not be the one that permits a forced kill.
func TestStopDaemonNeverKillsWhileDaemonAlive(t *testing.T) {
	clock := time.Unix(0, 0)
	timeout := errors.New("read IPC envelope: i/o timeout")
	_, err := stopDaemon(
		func(coreapi.Request) (coreapi.Response, error) { return coreapi.Response{}, timeout },
		func() coreapi.DaemonLiveness { return coreapi.DaemonAlive },
		func() time.Time { return clock },
		func(delay time.Duration) { clock = clock.Add(delay) },
	)
	if !errors.Is(err, errDaemonStillRunning) || errors.Is(err, errDaemonUnresponsive) {
		t.Fatalf("err=%v; want a still-running outcome that forbids a kill", err)
	}
	if !errors.Is(err, timeout) {
		t.Fatalf("err=%v; want the client timeout preserved", err)
	}
}

// TestStopDaemonKeepsEarlierLivenessEvidence pins P1: the first probe confirms
// the daemon alive, every later probe is inconclusive. Expiry of the retry
// window must still be the uncertain outcome, not the kill-eligible one.
func TestStopDaemonKeepsEarlierLivenessEvidence(t *testing.T) {
	clock := time.Unix(0, 0)
	timeout := errors.New("read IPC envelope: i/o timeout")
	probes := 0
	probe := func() coreapi.DaemonLiveness {
		probes++
		if probes == 1 {
			return coreapi.DaemonAlive
		}
		return coreapi.DaemonUnknown
	}
	_, err := stopDaemon(
		func(coreapi.Request) (coreapi.Response, error) { return coreapi.Response{}, timeout },
		probe,
		func() time.Time { return clock },
		func(delay time.Duration) { clock = clock.Add(delay) },
	)
	if !errors.Is(err, errDaemonStillRunning) || errors.Is(err, errDaemonUnresponsive) {
		t.Fatalf("err=%v; want a still-running outcome that forbids a kill", err)
	}
	if probes < 2 {
		t.Fatalf("probes=%d; want the retry window to exhaust with a final inconclusive probe", probes)
	}
	if !errors.Is(err, timeout) {
		t.Fatalf("err=%v; want the client timeout preserved", err)
	}
}

// TestStopDaemonReportsUnresponsiveOnlyWhenStateCheckFails pins that the
// bounded fallback remains: no stop answer and no state confirmation for the
// whole window is the one outcome that may justify a forced kill.
func TestStopDaemonReportsUnresponsiveOnlyWhenStateCheckFails(t *testing.T) {
	clock := time.Unix(0, 0)
	timeout := errors.New("read IPC envelope: i/o timeout")
	_, err := stopDaemon(
		func(coreapi.Request) (coreapi.Response, error) { return coreapi.Response{}, timeout },
		func() coreapi.DaemonLiveness { return coreapi.DaemonUnknown },
		func() time.Time { return clock },
		func(delay time.Duration) { clock = clock.Add(delay) },
	)
	if !errors.Is(err, errDaemonUnresponsive) {
		t.Fatalf("err=%v; want the unresponsive outcome after the bounded window", err)
	}
}
