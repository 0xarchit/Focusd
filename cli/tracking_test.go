package cli

import (
	"errors"
	"testing"

	"focusd/coreapi"
)

func TestStopDaemonDoesNotSendAnotherStopAfterUncertainOutcome(t *testing.T) {
	for _, err := range []error{
		errors.New("response lost"),
		&coreapi.RPCError{Response: coreapi.Response{State: "busy", Error: "reset running"}},
	} {
		t.Run(err.Error(), func(t *testing.T) {
			calls := 0
			_, result := stopDaemon("original", func(request coreapi.Request) (coreapi.Response, error) {
				calls++
				if request.Generation != "original" || request.Command != "stop" {
					t.Fatalf("unexpected stop request: %+v", request)
				}
				return coreapi.Response{}, err
			})
			if calls != 1 || !errors.Is(result, err) {
				t.Fatalf("stop calls = %d, result = %v; want one call and the original error", calls, result)
			}
		})
	}
}
