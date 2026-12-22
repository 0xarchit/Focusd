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
	response, err := stopDaemon(call, func() time.Time { return clock }, func(delay time.Duration) { clock = clock.Add(delay) })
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
	_, err := stopDaemon(call, func() time.Time { return clock }, func(delay time.Duration) { clock = clock.Add(delay) })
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
			_, err := stopDaemon(call, time.Now, func(time.Duration) { t.Fatal("a final rejection must not be retried") })
			var rpcError *coreapi.RPCError
			if !errors.As(err, &rpcError) || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}

// TestStopDaemonReportsTransportError pins that an unreachable daemon stays a
// plain error, which is what keeps the CLI's kill fallback scoped to it.
func TestStopDaemonReportsTransportError(t *testing.T) {
	transport := errors.New("dial tcp 127.0.0.1: connection refused")
	_, err := stopDaemon(
		func(coreapi.Request) (coreapi.Response, error) { return coreapi.Response{}, transport },
		time.Now,
		func(time.Duration) { t.Fatal("a transport error must not be retried") },
	)
	var rpcError *coreapi.RPCError
	if !errors.Is(err, transport) || errors.As(err, &rpcError) {
		t.Fatalf("err=%v; want the transport error untouched", err)
	}
}
