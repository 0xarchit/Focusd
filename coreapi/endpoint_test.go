package coreapi

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func testEndpoint(t *testing.T) Endpoint {
	t.Helper()
	return Endpoint{Version: ProtocolVersion, Address: "127.0.0.1:12345", Generation: "daemon-generation", PID: 123, ExePath: filepath.Join(t.TempDir(), "focusd_daemon.exe")}
}

// trustEndpointImage stubs the image lookup of the advertised daemon process
// for tests that use a synthetic endpoint instead of a real daemon process.
func trustEndpointImage(t *testing.T, endpoint Endpoint) {
	t.Helper()
	original := readEndpointOwner
	readEndpointOwner = func(pid int) (string, uint64, error) {
		if pid != endpoint.PID {
			return "", 0, fmt.Errorf("verified process %d; want %d", pid, endpoint.PID)
		}
		return endpoint.ExePath, 1, nil
	}
	t.Cleanup(func() { readEndpointOwner = original })
}

// trustEndpointProcess additionally stubs the connected-listener and
// established-connection lookups, so a synthetic endpoint is accepted end to
// end.
func trustEndpointProcess(t *testing.T, endpoint Endpoint) {
	t.Helper()
	trustEndpointImage(t, endpoint)
	originalListener := readListenerOwner
	readListenerOwner = func(remote *net.TCPAddr) (int, error) {
		if remote == nil {
			return 0, fmt.Errorf("missing peer address")
		}
		return endpoint.PID, nil
	}
	t.Cleanup(func() { readListenerOwner = originalListener })
	originalConnection := readConnectionOwner
	readConnectionOwner = func(local, remote *net.TCPAddr) (int, error) {
		if local == nil || remote == nil {
			return 0, fmt.Errorf("missing connection endpoints")
		}
		return endpoint.PID, nil
	}
	t.Cleanup(func() { readConnectionOwner = originalConnection })
}

func TestEndpointRejectsRemoteAndIncompleteDiscovery(t *testing.T) {
	for _, address := range []string{"192.0.2.1:12345", "localhost:12345", "127.0.0.1:0", "127.0.0.1:65536", "invalid", "[::1]:-1"} {
		endpoint := testEndpoint(t)
		endpoint.Address = address
		if err := validateEndpoint(endpoint); err == nil {
			t.Errorf("endpoint %q accepted", address)
		}
	}
	endpoint := testEndpoint(t)
	endpoint.Generation = ""
	if err := validateEndpoint(endpoint); err == nil {
		t.Fatal("missing daemon identity accepted")
	}
}

func TestEndpointPublishAndRemoveAreGenerationScoped(t *testing.T) {
	setupTempAppData(t)
	endpoint := testEndpoint(t)
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	got, err := ReadEndpoint()
	if err != nil || got != endpoint {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if err := RemoveEndpoint("older-generation"); err == nil {
		t.Fatal("old daemon removed a newer endpoint")
	}
	if _, err := ReadEndpoint(); err != nil {
		t.Fatalf("endpoint disappeared: %v", err)
	}
	if err := RemoveEndpoint(endpoint.Generation); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadEndpoint(); !os.IsNotExist(err) {
		t.Fatalf("endpoint remains: %v", err)
	}
}

func TestReadEndpointCapsDiscoverySize(t *testing.T) {
	setupTempAppData(t)
	path, err := endpointPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat(" ", MaxIPCBytes+1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadEndpoint(); err == nil {
		t.Fatal("oversized endpoint accepted")
	}
}

func TestCallUsesPublishedEndpointAndCorrelatesResponse(t *testing.T) {
	setupTempAppData(t)
	token, err := EnsureIPCToken()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := testEndpoint(t)
	endpoint.Address = listener.Addr().String()
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	trustEndpointProcess(t, endpoint)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		request, err := ReadRequest(conn)
		if err != nil {
			done <- err
			return
		}
		if request.Token != token || request.Generation != endpoint.Generation || request.Command != "status" || request.RequestID != "request-1" {
			done <- errors.New("request identity mismatch")
			return
		}
		done <- WriteResponse(conn, Response{OK: true, Generation: endpoint.Generation, RequestID: request.RequestID, State: "awaiting_choice"})
	}()
	response, err := Call(Request{Command: "status", RequestID: "request-1"})
	if err != nil || response.State != "awaiting_choice" {
		t.Fatalf("response=%+v err=%v", response, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCallRejectsWrongGenerationAndServerReply(t *testing.T) {
	setupTempAppData(t)
	if _, err := EnsureIPCToken(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := testEndpoint(t)
	endpoint.Address = listener.Addr().String()
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	trustEndpointProcess(t, endpoint)
	if _, err := Call(Request{Command: "stop", Generation: "old"}); err == nil {
		t.Fatal("stale generation submitted")
	}
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		request, err := ReadRequest(conn)
		if err != nil {
			done <- err
			return
		}
		done <- WriteResponse(conn, Response{OK: true, Generation: "other", RequestID: request.RequestID})
	}()
	if _, err := Call(Request{Command: "status"}); err == nil {
		t.Fatal("uncorrelated response accepted")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestReadRequestRejectsOversizeAndUnknownFields(t *testing.T) {
	request := Request{Version: ProtocolVersion, Command: "status", Token: "token", Generation: "generation", RequestID: "request"}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRequest(strings.NewReader(string(data) + "\n")); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{strings.Repeat("x", MaxIPCBytes) + "\n", string(data[:len(data)-1]) + `,"extra":1}` + "\n", string(data) + ` {}` + "\n", string(data)} {
		if _, err := ReadRequest(bufio.NewReader(strings.NewReader(raw))); err == nil {
			t.Errorf("invalid envelope accepted: %.80q", raw)
		}
	}
}

func TestCallPreservesRejectedOperationResponse(t *testing.T) {
	setupTempAppData(t)
	if _, err := EnsureIPCToken(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := testEndpoint(t)
	endpoint.Address = listener.Addr().String()
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	trustEndpointProcess(t, endpoint)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		request, err := ReadRequest(conn)
		if err != nil {
			done <- err
			return
		}
		done <- WriteResponse(conn, Response{Generation: endpoint.Generation, RequestID: request.RequestID, State: "conflict", Error: "incident changed", OperationID: "operation-1"})
	}()
	response, err := Call(Request{Command: "clock-resolve", IncidentID: "incident-1", Revision: 1})
	var rpcError *RPCError
	if !errors.As(err, &rpcError) || response.State != "conflict" || rpcError.Response.OperationID != "operation-1" {
		t.Fatalf("response=%+v err=%v", response, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCallWithNoEndpointNeverAttemptsLegacyFixedPort(t *testing.T) {
	setupTempAppData(t)
	if _, err := EnsureIPCToken(); err != nil {
		t.Fatal(err)
	}
	if _, err := Call(Request{Command: "stop"}); !os.IsNotExist(err) {
		t.Fatalf("err=%v; want missing discovery without a connection attempt", err)
	}
	if SendIPCCmd("stop") {
		t.Fatal("missing endpoint was reported as a successful legacy stop")
	}
}

// TestVerifyEndpointProcessMatchesOnlyThePublishedImage pins the peer check:
// the PID must be alive and its image must equal the published path
// case-insensitively.
func TestVerifyEndpointProcessMatchesOnlyThePublishedImage(t *testing.T) {
	endpoint := testEndpoint(t)
	original := readEndpointOwner
	t.Cleanup(func() { readEndpointOwner = original })

	readEndpointOwner = func(pid int) (string, uint64, error) {
		if pid != endpoint.PID {
			t.Fatalf("verified process %d; want %d", pid, endpoint.PID)
		}
		return strings.ToUpper(endpoint.ExePath), 1, nil
	}
	if err := verifyEndpointProcess(endpoint); err != nil {
		t.Fatalf("case-insensitive image match rejected: %v", err)
	}

	readEndpointOwner = func(int) (string, uint64, error) {
		return filepath.Join(t.TempDir(), "focusd_daemon.exe"), 1, nil
	}
	if err := verifyEndpointProcess(endpoint); err == nil {
		t.Fatal("a process at the same PID but another image was trusted")
	}

	readEndpointOwner = func(int) (string, uint64, error) { return "", 0, errProcessExited }
	if err := verifyEndpointProcess(endpoint); err == nil {
		t.Fatal("a dead process was trusted")
	}
}

// TestCallNeverSendsTokenToUnverifiedEndpoint pins M2: when the advertised PID
// is gone, Call must not dial the address (a port squatter would receive the
// long-lived token) and must discard the stale discovery.
func TestCallNeverSendsTokenToUnverifiedEndpoint(t *testing.T) {
	setupTempAppData(t)
	if _, err := EnsureIPCToken(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := testEndpoint(t)
	endpoint.Address = listener.Addr().String()
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	original := readEndpointOwner
	t.Cleanup(func() { readEndpointOwner = original })
	readEndpointOwner = func(int) (string, uint64, error) { return "", 0, errProcessExited }

	if _, err := Call(Request{Command: "status"}); !errors.Is(err, ErrDaemonStopped) {
		t.Fatalf("err=%v; want a stopped-daemon error", err)
	}
	if _, err := ReadEndpoint(); !os.IsNotExist(err) {
		t.Fatalf("stale endpoint kept: %v", err)
	}
	if tcp, ok := listener.(*net.TCPListener); ok {
		_ = tcp.SetDeadline(time.Now().Add(250 * time.Millisecond))
	} else {
		t.Fatal("expected a TCP listener")
	}
	if conn, err := listener.Accept(); err == nil {
		conn.Close()
		t.Fatal("the IPC token was offered to an unverified listener")
	}
}

// A refused connection while the published process is alive must preserve
// discovery so the next command can reach the daemon.
func TestCallDialFailurePreservesLiveEndpoint(t *testing.T) {
	setupTempAppData(t)
	if _, err := EnsureIPCToken(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	endpoint := testEndpoint(t)
	endpoint.Address = address
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	trustEndpointProcess(t, endpoint)

	if _, err := Call(Request{Command: "status"}); err == nil || errors.Is(err, ErrDaemonStopped) {
		t.Fatalf("err=%v; want a transport error without a stopped result", err)
	}
	if got, err := ReadEndpoint(); err != nil || got != endpoint {
		t.Fatalf("live endpoint changed: %+v, %v", got, err)
	}
}

// TestCallKeepsEndpointPublishedByANewerGeneration pins the generation check
// on stale-endpoint cleanup: a daemon that restarted during the failed call
// must keep its own discovery and token.
func TestCallKeepsEndpointPublishedByANewerGeneration(t *testing.T) {
	setupTempAppData(t)
	if _, err := EnsureIPCToken(); err != nil {
		t.Fatal(err)
	}
	endpoint := testEndpoint(t)
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	newer := endpoint
	newer.Generation = "newer-generation"
	original := readEndpointOwner
	t.Cleanup(func() { readEndpointOwner = original })
	readEndpointOwner = func(int) (string, uint64, error) {
		if err := PublishEndpoint(newer); err != nil {
			return "", 0, err
		}
		return "", 0, errProcessExited
	}

	if _, err := Call(Request{Command: "status"}); !errors.Is(err, ErrDaemonStopped) {
		t.Fatalf("err=%v; want a stopped-daemon error", err)
	}
	got, err := ReadEndpoint()
	if err != nil || got.Generation != newer.Generation {
		t.Fatalf("newer generation lost: %+v, %v", got, err)
	}
}

// TestCallNeverSendsTokenToSquattingListener pins the connected-peer check: the
// advertised PID is alive with the advertised image, but the socket actually
// connected to belongs to another process. The token must not be written.
// Unlike the PID check before dialing, this uses the real TCP owner table.
func TestCallNeverSendsTokenToSquattingListener(t *testing.T) {
	setupTempAppData(t)
	if _, err := EnsureIPCToken(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := testEndpoint(t)
	endpoint.Address = listener.Addr().String()
	// The squatter is this test process; the endpoint advertises another PID.
	endpoint.PID = os.Getpid() + 1
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	trustEndpointImage(t, endpoint)

	received := make(chan []byte, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			received <- nil
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		data, _ := io.ReadAll(conn)
		received <- data
	}()

	if _, err := Call(Request{Command: "stop"}); err == nil {
		t.Fatal("token was sent to a listener owned by another process")
	}
	if data := <-received; len(data) != 0 {
		t.Fatalf("squatting listener received %q", data)
	}
}

// TestCallNeverSendsTokenWhenConnectionOwnerDiffers pins P2: the listener row
// can still name the daemon while the accepted connection that would carry the
// token belongs to another process (an inherited/duplicated handle or a port
// rebind). The established-connection row is the gate, so the token must not be
// written even though the listener check passes.
func TestCallNeverSendsTokenWhenConnectionOwnerDiffers(t *testing.T) {
	setupTempAppData(t)
	if _, err := EnsureIPCToken(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := testEndpoint(t)
	endpoint.Address = listener.Addr().String()
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	trustEndpointImage(t, endpoint)
	originalListener := readListenerOwner
	readListenerOwner = func(*net.TCPAddr) (int, error) { return endpoint.PID, nil }
	t.Cleanup(func() { readListenerOwner = originalListener })
	originalConnection := readConnectionOwner
	readConnectionOwner = func(local, remote *net.TCPAddr) (int, error) {
		if local == nil || remote == nil {
			t.Fatalf("connection endpoints missing: local=%v remote=%v", local, remote)
		}
		return endpoint.PID + 1, nil
	}
	t.Cleanup(func() { readConnectionOwner = originalConnection })

	received := make(chan []byte, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			received <- nil
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		data, _ := io.ReadAll(conn)
		received <- data
	}()

	if _, err := Call(Request{Command: "stop"}); err == nil {
		t.Fatal("token was sent although the accepted connection belongs to another process")
	}
	if data := <-received; len(data) != 0 {
		t.Fatalf("squatting connection received %q", data)
	}
}

// TestCallTimeoutIsRetryableAgainstSlowServer pins the client half of P1: the
// production Call deadline against a server that is still processing yields a
// recognizable timeout, while a retry against the same daemon succeeds.
func TestCallTimeoutIsRetryableAgainstSlowServer(t *testing.T) {
	setupTempAppData(t)
	if _, err := EnsureIPCToken(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := testEndpoint(t)
	endpoint.Address = listener.Addr().String()
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	trustEndpointProcess(t, endpoint)

	original := ipcCallTimeout
	callTimeout := 100 * time.Millisecond
	ipcCallTimeout = callTimeout
	t.Cleanup(func() { ipcCallTimeout = original })

	var mu sync.Mutex
	slow := true
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				request, err := ReadRequest(conn)
				if err != nil {
					return
				}
				mu.Lock()
				delay := slow
				slow = false
				mu.Unlock()
				if delay {
					// Longer than the client deadline, like a slow database operation.
					time.Sleep(3 * callTimeout)
				}
				_ = WriteResponse(conn, Response{OK: true, Generation: endpoint.Generation, RequestID: request.RequestID})
			}(conn)
		}
	}()

	if _, err := Call(Request{Command: "status"}); err == nil {
		t.Fatal("slow server did not hit the client deadline")
	} else {
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("err=%v; want a recognizable timeout", err)
		}
	}
	response, err := Call(Request{Command: "status"})
	if err != nil || !response.OK {
		t.Fatalf("retry after timeout: response=%+v err=%v", response, err)
	}
}

// TestRemoveEndpointKeepsReplacement pins the removal race: a replacement
// endpoint written between the generation check and the delete must survive.
// The hook runs under the endpoint lock, simulating a writer that ignores it.
func TestRemoveEndpointKeepsReplacement(t *testing.T) {
	setupTempAppData(t)
	endpoint := testEndpoint(t)
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	replacement := endpoint
	replacement.Generation = "replacement-generation"

	original := beforeEndpointRemove
	beforeEndpointRemove = func() {
		path, err := endpointPath()
		if err != nil {
			t.Fatalf("endpoint path: %v", err)
		}
		data, err := json.Marshal(replacement)
		if err != nil {
			t.Fatalf("marshal replacement: %v", err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatalf("write replacement: %v", err)
		}
	}
	t.Cleanup(func() { beforeEndpointRemove = original })

	if err := RemoveEndpoint(endpoint.Generation); err == nil {
		t.Fatal("removal deleted an endpoint whose generation changed")
	}
	got, err := ReadEndpoint()
	if err != nil || got.Generation != replacement.Generation {
		t.Fatalf("replacement endpoint lost: %+v, %v", got, err)
	}
}

// TestProbeDaemonClassifiesDiscovery pins the state check used before a forced
// stop: live verified process, unverifiable discovery, and absent discovery
// are distinct outcomes.
func TestProbeDaemonClassifiesDiscovery(t *testing.T) {
	setupTempAppData(t)
	if got := ProbeDaemon(""); got != DaemonStopped {
		t.Fatalf("no discovery: got %v; want DaemonStopped", got)
	}
	endpoint := testEndpoint(t)
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	original := readEndpointOwner
	t.Cleanup(func() { readEndpointOwner = original })
	readEndpointOwner = func(int) (string, uint64, error) { return endpoint.ExePath, 1, nil }
	if got := ProbeDaemon(""); got != DaemonAlive {
		t.Fatalf("verified process: got %v; want DaemonAlive", got)
	}
	readEndpointOwner = func(int) (string, uint64, error) { return "", 0, errProcessExited }
	if got := ProbeDaemon(""); got != DaemonUnknown {
		t.Fatalf("unverifiable discovery: got %v; want DaemonUnknown", got)
	}
	if err := RemoveEndpoint(endpoint.Generation); err != nil {
		t.Fatal(err)
	}
	if got := ProbeDaemon(""); got != DaemonStopped {
		t.Fatalf("after removal: got %v; want DaemonStopped", got)
	}
}

// TestListenerProcessOwnerReadsTheRealTCPTable pins the socket-owner lookup on
// a real listener: this test process owns it, and the port is decoded from the
// network byte order Windows stores in the table.
func TestListenerProcessOwnerReadsTheRealTCPTable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("expected a TCP address")
	}
	pid, err := listenerProcessOwner(addr)
	if err != nil {
		t.Fatal(err)
	}
	if pid != os.Getpid() {
		t.Fatalf("listener owner = %d; want this process %d", pid, os.Getpid())
	}
}

// TestConnectionProcessOwnerReadsTheRealTCPTable pins the established-
// connection lookup on a real loopback connection: the server-side row is
// found by matching both endpoints, and its address/port fields are decoded
// with the right byte order.
func TestConnectionProcessOwnerReadsTheRealTCPTable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- conn
	}()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var server net.Conn
	select {
	case server = <-accepted:
	case err := <-acceptErr:
		t.Fatalf("accept: %v", err)
	}
	defer server.Close()
	local, ok := client.LocalAddr().(*net.TCPAddr)
	if !ok {
		t.Fatal("expected a TCP local address")
	}
	remote, ok := client.RemoteAddr().(*net.TCPAddr)
	if !ok {
		t.Fatal("expected a TCP remote address")
	}
	pid, err := connectionProcessOwner(local, remote)
	if err != nil {
		t.Fatal(err)
	}
	if pid != os.Getpid() {
		t.Fatalf("connection owner = %d; want this process %d", pid, os.Getpid())
	}
	if _, err := connectionProcessOwner(local, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}); err == nil {
		t.Fatal("a connection row was invented for an unused peer")
	}
}

// TestEndpointLockSerializesPublication pins that publication waits for an
// endpoint lock held elsewhere (another process in production), which is what
// keeps removal from deleting a replacement.
func TestEndpointLockSerializesPublication(t *testing.T) {
	setupTempAppData(t)
	endpoint := testEndpoint(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan struct{})
	go func() {
		defer close(holderDone)
		if err := withEndpointLock(func() error {
			close(entered)
			<-release
			return nil
		}); err != nil {
			t.Errorf("lock holder: %v", err)
		}
	}()
	<-entered

	published := make(chan error, 1)
	go func() { published <- PublishEndpoint(endpoint) }()
	select {
	case err := <-published:
		t.Fatalf("publication ignored the endpoint lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-holderDone
	if err := <-published; err != nil {
		t.Fatal(err)
	}
}

func TestTCPOwnerRowsRetriesWhenTableGrows(t *testing.T) {
	original := queryTCPOwnerTable
	t.Cleanup(func() { queryTCPOwnerTable = original })
	calls := 0
	queryTCPOwnerTable = func(buffer []byte, size *uint32, _ uint32) syscall.Errno {
		calls++
		switch calls {
		case 1:
			*size = 4
			return windows.ERROR_INSUFFICIENT_BUFFER
		case 2:
			*size = 28
			return windows.ERROR_INSUFFICIENT_BUFFER
		case 3:
			if len(buffer) != 28 {
				t.Fatalf("resized buffer length = %d; want 28", len(buffer))
			}
			buffer[0], buffer[24] = 1, 42
			return 0
		default:
			t.Fatal("unexpected extra TCP table fetch")
			return 0
		}
	}
	rows, err := tcpOwnerRows(tcpTableOwnerPIDConnections)
	if err != nil || len(rows) != 1 || rows[0].OwningPID != 42 {
		t.Fatalf("TCP table rows = %+v, %v", rows, err)
	}
}

func TestCallCannotVerifyDaemonPreservesDiscovery(t *testing.T) {
	setupTempAppData(t)
	endpoint := testEndpoint(t)
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	original := readEndpointOwner
	t.Cleanup(func() { readEndpointOwner = original })
	readEndpointOwner = func(int) (string, uint64, error) {
		return "", 0, windows.ERROR_ACCESS_DENIED
	}

	if _, err := Call(Request{Command: "status"}); !errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, ErrDaemonStopped) {
		t.Fatalf("unverifiable daemon error = %v", err)
	}
	if got, err := ReadEndpoint(); err != nil || got != endpoint {
		t.Fatalf("discovery changed: %+v, %v", got, err)
	}
}

func TestProbeDaemonDoesNotFollowReplacementGeneration(t *testing.T) {
	setupTempAppData(t)
	endpoint := testEndpoint(t)
	if err := PublishEndpoint(endpoint); err != nil {
		t.Fatal(err)
	}
	if got := ProbeDaemon("previous-generation"); got != DaemonStopped {
		t.Fatalf("replacement generation reported as original daemon: %v", got)
	}
}
