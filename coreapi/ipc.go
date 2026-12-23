package coreapi

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const IPCAddress = "127.0.0.1:48321"

// ipcCallTimeout bounds dialing and each IPC envelope exchange. The daemon can
// spend longer than this persisting tracked data, so a timeout means the
// outcome is uncertain - not that the daemon is gone. Callers must check
// daemon state before treating it as unreachable. A variable so tests can
// exercise the deadline without waiting the production budget.
var ipcCallTimeout = 5 * time.Second

// ErrDaemonStopped reports that no live daemon owns the endpoint. Call returns
// it only before sending the request.
var ErrDaemonStopped = errors.New("focusd daemon is not running")

// IPCOutcomeError means that sending began but no matching reply confirmed
// the request outcome. The daemon may still have applied the request.
type IPCOutcomeError struct {
	Err error
}

func (e *IPCOutcomeError) Error() string { return e.Err.Error() }
func (e *IPCOutcomeError) Unwrap() error { return e.Err }

func SendIPCCmd(cmd string) bool {
	response, err := Call(Request{Command: cmd})
	return err == nil && response.OK
}

// Call authenticates to the current profile owner without a fixed-port fallback.
func Call(request Request) (Response, error) {
	return call(request, time.Time{})
}

// CallWithTimeout caps the combined dial and exchange by a single budget.
func CallWithTimeout(request Request, timeout time.Duration) (Response, error) {
	return call(request, time.Now().Add(timeout))
}

func call(request Request, deadline time.Time) (Response, error) {
	phaseDeadline := func() time.Time {
		phase := time.Now().Add(ipcCallTimeout)
		if !deadline.IsZero() && deadline.Before(phase) {
			return deadline
		}
		return phase
	}
	var response Response
	endpoint, err := ReadEndpoint()
	if err != nil {
		return response, err
	}
	if request.Generation != "" && request.Generation != endpoint.Generation {
		return response, fmt.Errorf("daemon generation changed")
	}
	if err := verifyEndpointProcess(endpoint); err != nil {
		if errors.Is(err, ErrDaemonStopped) {
			discardStaleEndpoint(endpoint)
		}
		return response, err
	}
	token, err := loadIPCToken()
	if err != nil {
		return response, err
	}
	if request.Version != 0 && request.Version != ProtocolVersion {
		return response, fmt.Errorf("unsupported IPC protocol version %d", request.Version)
	}
	request.Version, request.Token, request.Generation = ProtocolVersion, token, endpoint.Generation
	if request.RequestID == "" {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return response, err
		}
		request.RequestID = hex.EncodeToString(random[:])
	}
	if err := ValidateRequest(request); err != nil {
		return response, err
	}
	dial := net.Dialer{Deadline: phaseDeadline()}
	conn, err := dial.Dial("tcp", endpoint.Address)
	if err != nil {
		// A failed dial alone says nothing about process liveness.
		if stateErr := verifyEndpointProcess(endpoint); errors.Is(stateErr, ErrDaemonStopped) {
			discardStaleEndpoint(endpoint)
			return response, stateErr
		}
		return response, err
	}
	defer conn.Close()

	// The token is written only after the connected socket is bound to the
	// published daemon, never merely because the advertised PID was alive.
	if err := verifyConnectedPeer(conn, endpoint); err != nil {
		return response, fmt.Errorf("refusing to send the IPC token: %w", err)
	}
	if err := conn.SetDeadline(phaseDeadline()); err != nil {
		return response, err
	}

	if err := writeEnvelope(conn, request); err != nil {
		return response, &IPCOutcomeError{Err: err}
	}
	if err := readEnvelope(conn, &response); err != nil {
		return response, &IPCOutcomeError{Err: err}
	}
	if response.Version != ProtocolVersion || response.Generation != request.Generation || response.RequestID != request.RequestID {
		return response, &IPCOutcomeError{Err: errors.New("daemon response identity does not match request")}
	}
	if !response.OK {
		return response, &RPCError{Response: response}
	}
	return response, nil
}

// discardStaleEndpoint removes discovery only while it still describes the
// endpoint that just failed. A daemon that restarted in the meantime published
// a new generation and keeps its own file.
func discardStaleEndpoint(endpoint Endpoint) {
	_ = RemoveEndpoint(endpoint.Generation)
}

// IPCCommandNeedsToken reports whether a command mutates daemon state and must
// therefore be authenticated.
func IPCCommandNeedsToken(cmd string) bool {
	switch strings.TrimSpace(cmd) {
	case "stop", "flush":
		return true
	}
	return false
}

// encodeIPCCmd builds the wire payload for a command.
func encodeIPCCmd(cmd, token string) string {
	if !IPCCommandNeedsToken(cmd) {
		return cmd
	}
	return cmd + " " + token
}

// ParseIPCCommand splits a wire payload into its command and optional token.
func ParseIPCCommand(raw string) (cmd string, token string, err error) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return "", "", fmt.Errorf("empty command")
	}

	parts := strings.Fields(line)
	cmd = parts[0]
	if len(parts) > 1 {
		token = parts[1]
	}
	if len(parts) > 2 {
		return "", "", fmt.Errorf("unexpected trailing data")
	}

	switch cmd {
	case "stop", "flush":
		if token == "" {
			return "", "", fmt.Errorf("command %q requires a token", cmd)
		}
	default:
		if token != "" {
			return "", "", fmt.Errorf("command %q does not take a token", cmd)
		}
	}
	return cmd, token, nil
}

// TokensMatch compares two tokens without leaking length or content through
// timing.
func TokensMatch(got, want string) bool {
	if got == "" || want == "" {
		return false
	}
	if len(got) != len(want) {
		return false
	}
	var diff byte
	for i := 0; i < len(got); i++ {
		diff |= got[i] ^ want[i]
	}
	return diff == 0
}
