package cli

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"focusd/coreapi"
	"focusd/system"
)

func fakeShutdown(t *testing.T) (shutdownControl, *[]string, *int, *int) {
	t.Helper()
	commands := []string{}
	clients, daemons := 1, 1
	clock := time.Unix(0, 0)
	control := shutdownControl{
		endpoint: func() (coreapi.Endpoint, error) {
			return coreapi.Endpoint{Generation: "daemon-1", PID: 42, ExePath: `C:\Focusd\focusd_daemon.exe`}, nil
		},
		call: func(request coreapi.Request) (coreapi.Response, error) {
			if request.Generation != "daemon-1" {
				t.Fatalf("unbound shutdown request: %#v", request)
			}
			commands = append(commands, request.Command)
			if request.Command == "shutdown-clients" {
				clients = 0
			}
			if request.Command == "stop" {
				daemons = 0
			}
			return coreapi.Response{Version: coreapi.ProtocolVersion, Generation: "daemon-1", OK: true, Data: []byte(`{"active_clients":0}`)}, nil
		},
		count: func(name, directory string) (int, error) {
			if directory != `C:\Focusd` {
				t.Fatalf("unexpected process scope %q", directory)
			}
			if name == system.DaemonProcessName {
				return daemons, nil
			}
			return clients, nil
		},
		now:  func() time.Time { return clock },
		wait: func(delay time.Duration) { clock = clock.Add(delay) },
		start: func(path string) (uint32, error) {
			t.Fatalf("unexpected restart of %s", path)
			return 0, nil
		},
	}
	return control, &commands, &clients, &daemons
}

func TestInstallerShutdownRestoresTerminalsBeforeDaemonStop(t *testing.T) {
	control, commands, _, daemons := fakeShutdown(t)
	var warning string
	control.stopWarn = func(message string) {
		if *daemons != 0 {
			t.Fatal("warning reported before daemon exit")
		}
		warning = message
	}
	call := control.call
	control.call = func(request coreapi.Request) (coreapi.Response, error) {
		response, err := call(request)
		if request.Command == "stop" {
			response.Data = json.RawMessage(`{"warning":"tracking intervals saved for recovery"}`)
		}
		return response, err
	}
	if err := control.prepare(`C:\Focusd`); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*commands, []string{"shutdown-clients", "status", "stop"}) {
		t.Fatalf("shutdown sequence %v", *commands)
	}
	if warning != "tracking intervals saved for recovery" {
		t.Fatalf("installer warning = %q", warning)
	}
}

func TestInstallerShutdownWaitsForActualTerminalProcessExit(t *testing.T) {
	control, commands, clients, _ := fakeShutdown(t)
	call := control.call
	control.call = func(request coreapi.Request) (coreapi.Response, error) {
		response, err := call(request)
		*clients = 1
		return response, err
	}
	if err := control.prepare(`C:\Focusd`); err == nil || !strings.Contains(err.Error(), "terminal has not exited") {
		t.Fatalf("lingering terminal error %v", err)
	}
	for _, command := range *commands {
		if command == "stop" {
			t.Fatal("daemon stopped before terminal restored")
		}
	}
}

func TestInstallerShutdownFailsClosedForLegacyAndUnrelatedDaemon(t *testing.T) {
	for _, scenario := range []string{"legacy", "different directory"} {
		t.Run(scenario, func(t *testing.T) {
			control, commands, _, _ := fakeShutdown(t)
			control.endpoint = func() (coreapi.Endpoint, error) {
				if scenario == "legacy" {
					return coreapi.Endpoint{}, os.ErrNotExist
				}
				return coreapi.Endpoint{Generation: "other", ExePath: `C:\Other\focusd_daemon.exe`}, nil
			}
			if err := control.prepare(`C:\Focusd`); err == nil || !strings.Contains(err.Error(), "manually") {
				t.Fatalf("unsafe owner error %v", err)
			}
			if len(*commands) > 0 {
				t.Fatalf("sent command to unverified daemon %v", *commands)
			}
		})
	}
}

func TestInstallerShutdownAllowsAbsentProcessesWithoutEndpoint(t *testing.T) {
	control, commands, clients, daemons := fakeShutdown(t)
	*clients, *daemons = 0, 0
	control.endpoint = func() (coreapi.Endpoint, error) {
		t.Fatal("unnecessary endpoint lookup with no installed processes")
		return coreapi.Endpoint{}, os.ErrNotExist
	}
	if err := control.prepare(`C:\Focusd`); err != nil || len(*commands) != 0 {
		t.Fatalf("empty installation shutdown %v, %v", err, *commands)
	}
}

func TestInstallerShutdownWaitsForStartingDaemon(t *testing.T) {
	control, commands, _, _ := fakeShutdown(t)
	endpoint := control.endpoint
	attempts := 0
	control.endpoint = func() (coreapi.Endpoint, error) {
		attempts++
		if attempts == 1 {
			return coreapi.Endpoint{}, os.ErrNotExist
		}
		return endpoint()
	}
	if err := control.prepare(`C:\Focusd`); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || !reflect.DeepEqual(*commands, []string{"shutdown-clients", "status", "stop"}) {
		t.Fatalf("endpoint reads = %d, shutdown sequence = %v", attempts, *commands)
	}
}

func TestInstallerShutdownRejectsUnknownStateAndChangedGeneration(t *testing.T) {
	for _, scenario := range []string{"process enumeration", "unknown clients", "changed generation", "RPC failure"} {
		t.Run(scenario, func(t *testing.T) {
			control, commands, _, _ := fakeShutdown(t)
			switch scenario {
			case "process enumeration":
				control.count = func(string, string) (int, error) { return 0, errors.New("snapshot failed") }
			default:
				call := control.call
				control.call = func(request coreapi.Request) (coreapi.Response, error) {
					response, err := call(request)
					if request.Command == "status" {
						switch scenario {
						case "unknown clients":
							response.Data = []byte(`{}`)
						case "changed generation":
							response.Generation = "daemon-2"
						case "RPC failure":
							err = errors.New("connection unavailable")
						}
					}
					return response, err
				}
			}
			if err := control.prepare(`C:\Focusd`); err == nil {
				t.Fatal("unknown shutdown state accepted")
			}
			for _, command := range *commands {
				if command == "stop" {
					t.Fatal("stopped daemon despite failed client verification")
				}
			}
		})
	}
}

func TestInstallerShutdownDaemonExitTimeout(t *testing.T) {
	control, _, _, daemons := fakeShutdown(t)
	call := control.call
	control.call = func(request coreapi.Request) (coreapi.Response, error) {
		response, err := call(request)
		*daemons = 1
		return response, err
	}
	if err := control.prepare(`C:\Focusd`); !errors.Is(err, errRecoveryExitUnconfirmed) || errors.Is(err, errTrackingNeedsStart) {
		t.Fatalf("daemon timeout should report the unconfirmed exit: %v", err)
	}
}

func TestInstallerShutdownKeepsWarningWhenExitCheckFails(t *testing.T) {
	for _, state := range []string{"failed", "guarded"} {
		t.Run(state, func(t *testing.T) {
			control, _, _, daemons := fakeShutdown(t)
			call, count := control.call, control.count
			control.call = func(request coreapi.Request) (coreapi.Response, error) {
				response, err := call(request)
				if request.Command == "stop" {
					response.State = state
					response.Error = "activity could not be saved"
					if state == "guarded" {
						// Older daemons acknowledged the stop with an RPC error.
						response.OK = false
						err = &coreapi.RPCError{Response: response}
					}
				}
				return response, err
			}
			checkErr := errors.New("process snapshot failed")
			control.count = func(name, directory string) (int, error) {
				if *daemons == 0 && name == "focusd.exe" {
					return 0, checkErr
				}
				return count(name, directory)
			}
			control.start = func(string) (uint32, error) { return 42, nil }
			control.probe = func(coreapi.Request, time.Duration) (coreapi.Response, error) {
				endpoint, _ := control.endpoint()
				data, _ := json.Marshal(endpoint)
				return coreapi.Response{OK: true, Generation: endpoint.Generation, Data: data}, nil
			}
			var warnings []string
			control.stopWarn = func(warning string) { warnings = append(warnings, warning) }
			err := control.prepare(`C:\Focusd`)
			if !errors.Is(err, checkErr) || !errors.Is(err, errTrackingRestored) {
				t.Fatalf("expected cancellation and restoration, got %v", err)
			}
			if len(warnings) != 1 || warnings[0] != "activity could not be saved" {
				t.Fatalf("shutdown warnings = %q", warnings)
			}
		})
	}
}

func TestInstallerShutdownRejectsRelativeDirectory(t *testing.T) {
	control, _, _, _ := fakeShutdown(t)
	if err := control.prepare(`Focusd`); err == nil {
		t.Fatal("relative installation directory accepted")
	}
}

func TestInstallerAbortRestoresDaemonAfterStop(t *testing.T) {
	for _, tc := range []struct {
		state   string
		exitsAt time.Duration
	}{
		{state: "deferred", exitsAt: 12 * time.Second},
		{state: "guarded", exitsAt: time.Second},
		{state: "failed", exitsAt: time.Second},
		{state: "reply timeout", exitsAt: 2 * time.Second},
	} {
		t.Run(tc.state, func(t *testing.T) {
			control, _, _, _ := fakeShutdown(t)
			call, count := control.call, control.count
			var stopRequested, restarted bool
			var warning string
			control.stopWarn = func(message string) { warning = message }
			started := control.now()
			control.probe = func(_ coreapi.Request, _ time.Duration) (coreapi.Response, error) {
				endpoint, _ := control.endpoint()
				data, _ := json.Marshal(map[string]any{"pid": 42, "exe_path": endpoint.ExePath})
				return coreapi.Response{OK: true, Generation: endpoint.Generation, Data: data}, nil
			}
			control.call = func(request coreapi.Request) (coreapi.Response, error) {
				response, err := call(request)
				if request.Command != "stop" {
					return response, err
				}
				stopRequested = true
				response.State = tc.state
				if tc.state == "reply timeout" {
					return coreapi.Response{}, &coreapi.IPCOutcomeError{Err: os.ErrDeadlineExceeded}
				}
				if tc.state == "deferred" {
					return response, nil
				}
				response.OK = false
				response.Error = "persistence was incomplete"
				return response, &coreapi.RPCError{Response: response}
			}
			control.count = func(name, dir string) (int, error) {
				if name == system.DaemonProcessName && stopRequested && control.now().Sub(started) < tc.exitsAt {
					return 1, nil
				}
				return count(name, dir)
			}
			endpoint, err := control.endpoint()
			if err != nil {
				t.Fatal(err)
			}
			control.start = func(path string) (uint32, error) {
				if path != endpoint.ExePath || control.now().Sub(started) < tc.exitsAt {
					t.Fatalf("unsafe restart of %s at %s", path, control.now().Sub(started))
				}
				restarted = true
				return 42, nil
			}
			err = control.prepare(`C:\Focusd`)
			canContinue := tc.state == "guarded" || tc.state == "failed"
			if canContinue {
				if err != nil || restarted || warning != "persistence was incomplete" || control.now().Sub(started) < tc.exitsAt {
					t.Fatalf("installer did not wait for accepted shutdown: err=%v, restarted=%v", err, restarted)
				}
			} else if !errors.Is(err, errTrackingRestored) || errors.Is(err, errTrackingNeedsStart) || !restarted {
				t.Fatalf("installer preparation result = %v, restarted = %v", err, restarted)
			}
		})
	}
}

func TestRestoreTrackingRequiresHealthyDaemonInExpectedLocation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pid    int
		health string
		path   string
		ready  bool
		err    error
	}{
		{name: "no authenticated status", err: os.ErrNotExist},
		{name: "concurrent daemon in expected location", pid: 73, ready: true},
		{name: "daemon at another location", pid: 73, path: `C:\Other\focusd_daemon.exe`},
		{name: "started daemon reports a tracking error", pid: 42, health: "database unavailable"},
		{name: "started daemon is ready", pid: 42, ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			control, _, _, daemons := fakeShutdown(t)
			*daemons = 0
			endpoint, _ := control.endpoint()
			control.endpoint = func() (coreapi.Endpoint, error) {
				published := endpoint
				if tc.pid > 0 {
					published.PID = tc.pid
				}
				return published, nil
			}
			control.start = func(string) (uint32, error) { return 42, nil }
			probes := 0
			control.probe = func(request coreapi.Request, timeout time.Duration) (coreapi.Response, error) {
				if timeout <= 0 || timeout > 10*time.Second {
					t.Fatalf("invalid probe timeout: %v", timeout)
				}
				probes++
				if request.Command != "status" || request.Generation != endpoint.Generation {
					t.Fatalf("unexpected readiness RPC: %+v", request)
				}
				if probes == 1 {
					return coreapi.Response{}, os.ErrNotExist
				}
				path := tc.path
				if path == "" {
					path = endpoint.ExePath
				}
				data, _ := json.Marshal(map[string]any{"pid": tc.pid, "exe_path": path, "error": tc.health})
				return coreapi.Response{OK: tc.err == nil, Generation: endpoint.Generation, Data: data}, tc.err
			}
			err := control.restoreTracking(endpoint.ExePath)
			wantReady := tc.ready
			if wantReady && err != nil {
				t.Fatal(err)
			}
			if !wantReady && !errors.Is(err, errTrackingNeedsStart) {
				t.Fatalf("readiness failed without manual recovery instructions: %v", err)
			}
			if probes < 2 {
				t.Fatal("recovery did not retry when the endpoint initially was unavailable")
			}
		})
	}
}

func TestRestoreTrackingUsesProfileLockWhenProcessLookupFails(t *testing.T) {
	for _, release := range []bool{true, false} {
		name := "owner exits"
		if !release {
			name = "owner remains"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("APPDATA", t.TempDir())
			lock, err := system.AcquireProfileLock()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lock.Close() })

			control, _, _, _ := fakeShutdown(t)
			lookupErr := errors.New("same-name process image lookup failed")
			control.count = func(string, string) (int, error) { return 0, lookupErr }
			wait := control.wait
			released, started := false, false
			control.wait = func(delay time.Duration) {
				wait(delay)
				if release && !released {
					if err := lock.Close(); err != nil {
						t.Fatal(err)
					}
					released = true
				}
			}
			endpoint, _ := control.endpoint()
			control.start = func(path string) (uint32, error) {
				if !released || path != endpoint.ExePath {
					t.Fatalf("started %q before the profile was free", path)
				}
				started = true
				return uint32(endpoint.PID), nil
			}
			control.probe = func(coreapi.Request, time.Duration) (coreapi.Response, error) {
				data, _ := json.Marshal(endpoint)
				return coreapi.Response{OK: true, Generation: endpoint.Generation, Data: data}, nil
			}

			startTime := control.now()
			err = control.restoreTracking(endpoint.ExePath)
			if release {
				if err != nil || !started {
					t.Fatalf("tracking was not restored after the profile became free: %v", err)
				}
			} else if started || !errors.Is(err, errRecoveryExitUnconfirmed) || control.now().Sub(startTime) < time.Minute {
				t.Fatalf("expected a bounded wait without restarting, got %v", err)
			}
		})
	}
}

func TestRecoveryReadinessUsesRemainingBudget(t *testing.T) {
	control, _, _, _ := fakeShutdown(t)
	start := control.now()
	var budgets []time.Duration
	control.probe = func(_ coreapi.Request, budget time.Duration) (coreapi.Response, error) {
		budgets = append(budgets, budget)
		control.wait(min(budget, 9*time.Second+750*time.Millisecond))
		return coreapi.Response{}, os.ErrDeadlineExceeded
	}
	if _, err := control.waitForReady(`C:\Focusd\focusd_daemon.exe`); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("readiness should time out: %v", err)
	}
	if elapsed := control.now().Sub(start); elapsed != 10*time.Second || !reflect.DeepEqual(budgets, []time.Duration{10 * time.Second, 150 * time.Millisecond}) {
		t.Fatalf("elapsed=%s, probe budgets=%v", elapsed, budgets)
	}
}
