package coreapi

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"focusd/system"
	"golang.org/x/sys/windows"
)

const endpointFile = "ipc.endpoint.json"

// endpointLockFile serializes discovery publication and removal between the
// daemon and every client process. It is never deleted: removing a file that
// another process has locked would break mutual exclusion.
const endpointLockFile = "ipc.endpoint.lock"

// Endpoint binds an ephemeral loopback listener to one profile owner.
type Endpoint struct {
	Version    int    `json:"version"`
	Address    string `json:"address"`
	Generation string `json:"generation"`
	PID        int    `json:"pid"`
	ExePath    string `json:"exe_path"`
}

func endpointPath() (string, error) {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return "", fmt.Errorf("APPDATA environment variable not set")
	}
	return filepath.Join(appData, "focusd", endpointFile), nil
}

// withEndpointLock runs action while holding the cross-process discovery lock.
// The lock is released by the kernel if the holder exits, so a crashed daemon
// or client cannot wedge discovery forever.
func withEndpointLock(action func() error) error {
	path, err := endpointPath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lockFile, err := os.OpenFile(filepath.Join(dir, endpointLockFile), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open daemon endpoint lock: %w", err)
	}
	defer lockFile.Close()
	var overlapped windows.Overlapped
	handle := windows.Handle(lockFile.Fd())
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped); err != nil {
		return fmt.Errorf("lock daemon endpoint: %w", err)
	}
	defer windows.UnlockFileEx(handle, 0, 1, 0, &overlapped)
	return action()
}

func validateEndpoint(endpoint Endpoint) error {
	if endpoint.Version != ProtocolVersion {
		return fmt.Errorf("unsupported daemon protocol version %d", endpoint.Version)
	}
	host, port, err := net.SplitHostPort(endpoint.Address)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("daemon endpoint must be a literal loopback address")
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return fmt.Errorf("invalid daemon endpoint port")
	}
	if endpoint.Generation == "" || len(endpoint.Generation) > 128 || strings.ContainsAny(endpoint.Generation, "\r\n\x00") || endpoint.PID < 1 {
		return fmt.Errorf("invalid daemon endpoint identity")
	}
	if !filepath.IsAbs(endpoint.ExePath) || strings.ContainsAny(endpoint.ExePath, "\r\n\x00") || !strings.EqualFold(filepath.Base(endpoint.ExePath), system.DaemonProcessName) {
		return fmt.Errorf("invalid daemon executable path")
	}
	return nil
}

// PublishEndpoint is called while the daemon holds the profile writer lock.
// The endpoint lock keeps a client's stale-endpoint cleanup from deleting a
// file published by a replacement daemon.
func PublishEndpoint(endpoint Endpoint) error {
	if err := validateEndpoint(endpoint); err != nil {
		return err
	}
	path, err := endpointPath()
	if err != nil {
		return err
	}
	return withEndpointLock(func() error {
		return system.WritePrivateFileAtomic(path, func(writer io.Writer) error { return json.NewEncoder(writer).Encode(endpoint) })
	})
}

// readEndpointOwner resolves the image identity of a process. It is a
// variable so tests can simulate peers without spawning a daemon.
var readEndpointOwner = presenceProcessIdentity

// verifyEndpointProcess confirms the published endpoint still belongs to the
// process that wrote it. Discovery is only removed on a clean daemon exit, so
// after a crash or forced kill the port can belong to any local process; the
// long-lived IPC token must never be sent there.
func verifyEndpointProcess(endpoint Endpoint) error {
	exePath, _, err := readEndpointOwner(endpoint.PID)
	if errors.Is(err, errProcessExited) {
		return fmt.Errorf("%w: process %d has exited", ErrDaemonStopped, endpoint.PID)
	}
	if err != nil {
		return fmt.Errorf("inspect daemon process %d: %w", endpoint.PID, err)
	}
	if exePath == "" {
		return fmt.Errorf("daemon process %d image is unavailable", endpoint.PID)
	}
	if !strings.EqualFold(filepath.Clean(exePath), filepath.Clean(endpoint.ExePath)) {
		return fmt.Errorf("%w: process %d has a different image", ErrDaemonStopped, endpoint.PID)
	}
	return nil
}

// DaemonLiveness classifies what published discovery proves about the daemon.
type DaemonLiveness int

const (
	// DaemonUnknown means discovery exists but could not be verified either
	// way, so the daemon may be wedged.
	DaemonUnknown DaemonLiveness = iota
	// DaemonAlive means the published PID is running with the published image.
	DaemonAlive
	// DaemonStopped means the requested generation no longer owns discovery.
	DaemonStopped
)

// ProbeDaemon reports whether published discovery still belongs to a live
// daemon process. It deliberately checks process identity instead of sending a
// status request: the controller processes requests one at a time, so a status
// request queues behind exactly the slow database operation that caused the
// caller's timeout. Process identity answers immediately even then.
func ProbeDaemon(generation string) DaemonLiveness {
	endpoint, err := ReadEndpoint()
	if err != nil {
		if os.IsNotExist(err) {
			return DaemonStopped
		}
		return DaemonUnknown
	}
	if generation != "" && endpoint.Generation != generation {
		return DaemonStopped
	}
	if err := verifyEndpointProcess(endpoint); err != nil {
		return DaemonUnknown
	}
	return DaemonAlive
}

// ReadEndpoint validates discovery before any connection can leave loopback.
func ReadEndpoint() (Endpoint, error) {
	var endpoint Endpoint
	path, err := endpointPath()
	if err != nil {
		return endpoint, err
	}
	file, err := os.Open(path)
	if err != nil {
		return endpoint, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxIPCBytes+1))
	if err != nil {
		return endpoint, err
	}
	if len(data) > MaxIPCBytes {
		return endpoint, fmt.Errorf("daemon endpoint exceeds size limit")
	}
	if err := json.Unmarshal(data, &endpoint); err != nil {
		return endpoint, fmt.Errorf("invalid daemon endpoint: %w", err)
	}
	return endpoint, validateEndpoint(endpoint)
}

// beforeEndpointRemove runs under the endpoint lock after the generation check.
// Tests use it to simulate a replacement written by a process that does not
// take the lock.
var beforeEndpointRemove = func() {}

// RemoveEndpoint removes discovery only while it still describes generation.
// Publication and removal are serialized across processes, and the generation
// is re-read under the lock immediately before the delete, so a replacement
// daemon's endpoint is never removed.
func RemoveEndpoint(generation string) error {
	return withEndpointLock(func() error {
		path, err := endpointPath()
		if err != nil {
			return err
		}
		endpoint, err := ReadEndpoint()
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if endpoint.Generation != generation {
			return fmt.Errorf("daemon endpoint belongs to another generation")
		}
		beforeEndpointRemove()
		// A writer that ignores the lock can still replace the file between
		// the check and the delete; check the exact bytes again right before.
		current, err := ReadEndpoint()
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.Generation != generation {
			return fmt.Errorf("daemon endpoint belongs to another generation")
		}
		return os.Remove(path)
	})
}

// readListenerOwner resolves the process owning the listening socket behind a
// connected peer. It is a variable so tests can simulate listeners.
var readListenerOwner = listenerProcessOwner

// readConnectionOwner resolves the process owning the established connection
// that will carry the request. It is a variable so tests can simulate a
// listener whose accepted connection is owned by another process.
var readConnectionOwner = connectionProcessOwner

// verifyConnectedPeer confirms that the socket just connected to belongs to
// the daemon the endpoint advertises, before the long-lived token is written.
// The PID and image check before dialing is independent of the connected
// socket: a crashed daemon's port can be reused by any local process while the
// advertised PID is still briefly resolvable.
//
// The listener row alone is not enough: it names the process that bound the
// port, not the process that accepted this connection. A squatter can accept
// on the daemon's listener through an inherited or duplicated socket handle,
// and the port can be rebound between connect and the table query. The
// established connection row - local endpoint equal to the peer, remote
// endpoint equal to us - names the process that actually owns the socket the
// token would be written to, so that row is the gate.
//
// Residual races: the connection row can be recycled between connect and the
// query, and a socket handle inherited or duplicated after accept can make the
// row's owner differ from the code that ultimately reads the token. Both fail
// closed here (missing row or owner mismatch refuses the token), except that a
// recycled PID matching both the published PID and image would still be
// trusted - the same limit as any PID-based identity on Windows.
func verifyConnectedPeer(conn net.Conn, endpoint Endpoint) error {
	local, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("local connection address is unavailable")
	}
	remote, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("connected peer address is unavailable")
	}
	pid, err := readListenerOwner(remote)
	if err != nil {
		return fmt.Errorf("verify listener %s: %w", remote, err)
	}
	if pid != endpoint.PID {
		return fmt.Errorf("listener %s is owned by process %d, not daemon process %d", remote, pid, endpoint.PID)
	}
	pid, err = readConnectionOwner(local, remote)
	if err != nil {
		return fmt.Errorf("verify connection %s -> %s: %w", local, remote, err)
	}
	if pid != endpoint.PID {
		return fmt.Errorf("connection %s -> %s is owned by process %d, not daemon process %d", local, remote, pid, endpoint.PID)
	}
	exePath, _, err := readEndpointOwner(pid)
	if err != nil {
		return fmt.Errorf("daemon process %d is not running: %w", pid, err)
	}
	if exePath == "" || !strings.EqualFold(filepath.Clean(exePath), filepath.Clean(endpoint.ExePath)) {
		return fmt.Errorf("connection %s -> %s is owned by an unexpected executable", local, remote)
	}
	return nil
}

// MIB_TCPROW_OWNER_PID from iphlpapi.h: the owner of one TCP socket.
type mibTCPRowOwnerPID struct {
	State      uint32
	LocalAddr  uint32
	LocalPort  uint32
	RemoteAddr uint32
	RemotePort uint32
	OwningPID  uint32
}

const (
	tcpTableOwnerPIDListener    = 3 // TCP_TABLE_OWNER_PID_LISTENER
	tcpTableOwnerPIDConnections = 4 // TCP_TABLE_OWNER_PID_CONNECTIONS
)

var (
	iphlpapi                = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTCPTable = iphlpapi.NewProc("GetExtendedTcpTable")
)

// queryTCPOwnerTable returns the Windows API status, which is separate from
// the thread's last-error value.
var queryTCPOwnerTable = func(buffer []byte, size *uint32, tableClass uint32) syscall.Errno {
	var ptr *byte
	if len(buffer) != 0 {
		ptr = &buffer[0]
	}
	status, _, _ := procGetExtendedTCPTable.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(size)), 0, uintptr(windows.AF_INET), uintptr(tableClass), 0)
	return syscall.Errno(status)
}

// tcpOwnerRows returns the IPv4 TCP table rows of one class with their owning
// PIDs. The table can grow while the caller allocates a larger buffer.
func tcpOwnerRows(tableClass uint32) ([]mibTCPRowOwnerPID, error) {
	const maxAttempts = 4
	var size uint32
	var buffer []byte
	for range maxAttempts {
		switch status := queryTCPOwnerTable(buffer, &size, tableClass); status {
		case 0:
			const headerSize = 4
			rowSize := int(unsafe.Sizeof(mibTCPRowOwnerPID{}))
			if size < headerSize || int(size) > len(buffer) {
				return nil, fmt.Errorf("invalid TCP table %d size", tableClass)
			}
			count := binary.LittleEndian.Uint32(buffer)
			if count > uint32((int(size)-headerSize)/rowSize) {
				return nil, fmt.Errorf("invalid TCP table %d row count", tableClass)
			}
			if count == 0 {
				return nil, nil
			}
			rows := unsafe.Slice((*mibTCPRowOwnerPID)(unsafe.Pointer(&buffer[headerSize])), count)
			return append([]mibTCPRowOwnerPID(nil), rows...), nil
		case windows.ERROR_INSUFFICIENT_BUFFER:
			if size < 4 || int(size) <= len(buffer) {
				return nil, fmt.Errorf("invalid TCP table %d required size", tableClass)
			}
			buffer = make([]byte, size)
		default:
			return nil, fmt.Errorf("read TCP table %d: %w", tableClass, status)
		}
	}
	return nil, fmt.Errorf("read TCP table %d after %d attempts: %w", tableClass, maxAttempts, windows.ERROR_INSUFFICIENT_BUFFER)
}

// tcpListenerRows returns the IPv4 listening sockets with their owning PIDs.
func tcpListenerRows() ([]mibTCPRowOwnerPID, error) {
	return tcpOwnerRows(tcpTableOwnerPIDListener)
}

// tcpConnectionRows returns the IPv4 connection endpoints with their owning
// PIDs. An established loopback connection appears twice: once owned by the
// client and once by the server.
func tcpConnectionRows() ([]mibTCPRowOwnerPID, error) {
	return tcpOwnerRows(tcpTableOwnerPIDConnections)
}

// listenerProcessOwner finds the PID owning the listening socket for one
// connected peer. The endpoint is a literal loopback address, so the listener
// must be bound to exactly that address and port; a wildcard or different
// binding is not the daemon that published it.
func listenerProcessOwner(remote *net.TCPAddr) (int, error) {
	if remote == nil {
		return 0, fmt.Errorf("missing connected peer address")
	}
	ip := remote.IP.To4()
	if ip == nil {
		return 0, fmt.Errorf("connected peer %s is not IPv4", remote)
	}
	rows, err := tcpListenerRows()
	if err != nil {
		return 0, err
	}
	wantAddr := binary.LittleEndian.Uint32(ip)
	wantPort := uint16(remote.Port)
	owner := -1
	for _, row := range rows {
		if row.LocalAddr != wantAddr || reverseBytes16(uint16(row.LocalPort)) != wantPort {
			continue
		}
		if owner != -1 && int(row.OwningPID) != owner {
			return 0, fmt.Errorf("listener %s has multiple owners", remote)
		}
		owner = int(row.OwningPID)
	}
	if owner < 0 {
		return 0, fmt.Errorf("no listener owns %s", remote)
	}
	return owner, nil
}

// connectionProcessOwner finds the PID owning the established socket whose
// local endpoint is remote and whose remote endpoint is local: that is the
// server side of the connection, the process that accepted it. Matching both
// endpoints distinguishes it from the client's own row for the same
// connection. The caller's local and remote addresses are literal IPv4
// loopback addresses, so only the IPv4 table is consulted.
func connectionProcessOwner(local, remote *net.TCPAddr) (int, error) {
	if local == nil || remote == nil {
		return 0, fmt.Errorf("missing connection endpoints")
	}
	localIP := local.IP.To4()
	remoteIP := remote.IP.To4()
	if localIP == nil || remoteIP == nil {
		return 0, fmt.Errorf("connection %s -> %s is not IPv4", local, remote)
	}
	rows, err := tcpConnectionRows()
	if err != nil {
		return 0, err
	}
	wantLocalAddr := binary.LittleEndian.Uint32(remoteIP)
	wantLocalPort := uint16(remote.Port)
	wantRemoteAddr := binary.LittleEndian.Uint32(localIP)
	wantRemotePort := uint16(local.Port)
	owner := -1
	for _, row := range rows {
		if row.LocalAddr != wantLocalAddr || reverseBytes16(uint16(row.LocalPort)) != wantLocalPort {
			continue
		}
		if row.RemoteAddr != wantRemoteAddr || reverseBytes16(uint16(row.RemotePort)) != wantRemotePort {
			continue
		}
		if owner != -1 && int(row.OwningPID) != owner {
			return 0, fmt.Errorf("connection %s -> %s has multiple owners", local, remote)
		}
		owner = int(row.OwningPID)
	}
	if owner < 0 {
		return 0, fmt.Errorf("no connection row owns %s -> %s", local, remote)
	}
	return owner, nil
}

// reverseBytes16 converts a network-order port stored in a DWORD.
func reverseBytes16(port uint16) uint16 {
	return port<<8 | port>>8
}
