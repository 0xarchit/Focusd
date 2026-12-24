package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"focusd/coreapi"
	"focusd/system"
)

type updateTransport func(*http.Request) (*http.Response, error)

func (transport updateTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

type fakeUpdateStage struct {
	events    *[]string
	launchErr error
}

func (stage *fakeUpdateStage) Launch() error {
	*stage.events = append(*stage.events, "launch")
	return stage.launchErr
}

func (stage *fakeUpdateStage) Close() error {
	*stage.events = append(*stage.events, "close")
	return nil
}

func stubUpdateDownload(t *testing.T) {
	t.Helper()
	t.Setenv("APPDATA", t.TempDir())
	originalMeta, originalDownload := metaClient, downloadClient
	t.Cleanup(func() { metaClient, downloadClient = originalMeta, originalDownload })
	metaClient = &http.Client{Transport: updateTransport(func(*http.Request) (*http.Response, error) {
		body := strings.Repeat("a", 64) + "  focusd_setup.exe\n"
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	downloadClient = &http.Client{Transport: updateTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("installer"))}, nil
	})}
}

func TestUpdateVerifiesBeforeStoppingAnyProcess(t *testing.T) {
	stubUpdateDownload(t)
	originalStage, originalPrepare := stageInstaller, prepareForUpdate
	t.Cleanup(func() { stageInstaller, prepareForUpdate = originalStage, originalPrepare })
	var events []string
	stageInstaller = func(reader io.Reader, expected string, limit int64) (updateStage, error) {
		if expected != strings.Repeat("a", 64) || limit != maxInstallerBytes {
			t.Fatal("download verification contract changed")
		}
		events = append(events, "verify")
		return &fakeUpdateStage{events: &events}, nil
	}
	prepareForUpdate = func() (func() error, error) {
		events = append(events, "prepare")
		return nil, nil
	}
	if err := performUpdate("3.0.0"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"verify", "prepare", "launch", "close"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("events=%v, want=%v", events, want)
	}
}

func TestUpdateVerificationFailureDoesNotStopOrLaunch(t *testing.T) {
	stubUpdateDownload(t)
	originalStage, originalPrepare := stageInstaller, prepareForUpdate
	t.Cleanup(func() { stageInstaller, prepareForUpdate = originalStage, originalPrepare })
	failure := errors.New("checksum failed")
	stageInstaller = func(io.Reader, string, int64) (updateStage, error) { return nil, failure }
	prepareForUpdate = func() (func() error, error) {
		t.Fatal("verification failure must not prepare processes")
		return nil, nil
	}
	if err := performUpdate("3.0.0"); !errors.Is(err, failure) {
		t.Fatalf("error=%v", err)
	}
}

func TestUpdatePrefersVerifiableInstallerZIP(t *testing.T) {
	stubUpdateDownload(t)
	originalStage, originalZIP, originalPrepare := stageInstaller, stageInstallerZIP, prepareForUpdate
	t.Cleanup(func() {
		stageInstaller, stageInstallerZIP, prepareForUpdate = originalStage, originalZIP, originalPrepare
	})
	checksum := strings.Repeat("b", 64)
	metaClient.Transport = updateTransport(func(*http.Request) (*http.Response, error) {
		body := strings.Repeat("a", 64) + "  " + installerAssetName + "\n" + checksum + "  " + installerZIPAssetName + "\n"
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	downloadClient.Transport = updateTransport(func(request *http.Request) (*http.Response, error) {
		if path.Base(request.URL.Path) != installerZIPAssetName {
			t.Fatalf("unexpected installer URL %s", request.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("archive"))}, nil
	})
	stageInstaller = func(io.Reader, string, int64) (updateStage, error) {
		t.Fatal("standalone installer selected in place of ZIP")
		return nil, nil
	}
	var events []string
	stageInstallerZIP = func(reader io.Reader, expected string, limit int64) (updateStage, error) {
		data, err := io.ReadAll(reader)
		if err != nil || string(data) != "archive" || expected != checksum || limit != maxInstallerBytes {
			t.Fatalf("wrong archive verification inputs: %q, %q, %d, %v", data, expected, limit, err)
		}
		events = append(events, "verify ZIP")
		return &fakeUpdateStage{events: &events}, nil
	}
	prepareForUpdate = func() (func() error, error) {
		events = append(events, "prepare")
		return nil, nil
	}
	if err := performUpdate("3.1.1"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"verify ZIP", "prepare", "launch", "close"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("events=%v, want=%v", events, want)
	}
}

func TestUpdateLaunchFailureRestartsVerifiedDaemon(t *testing.T) {
	stubUpdateDownload(t)
	originalStage, originalPrepare := stageInstaller, prepareForUpdate
	t.Cleanup(func() { stageInstaller, prepareForUpdate = originalStage, originalPrepare })
	var events []string
	failure := errors.New("launch failed")
	stageInstaller = func(io.Reader, string, int64) (updateStage, error) {
		return &fakeUpdateStage{events: &events, launchErr: failure}, nil
	}
	prepareForUpdate = func() (func() error, error) {
		return func() error { events = append(events, "restart"); return nil }, nil
	}
	if err := performUpdate("3.0.0"); !errors.Is(err, failure) {
		t.Fatalf("error=%v", err)
	}
	if want := []string{"launch", "restart", "close"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("events=%v, want=%v", events, want)
	}
}

func TestUpdateRecordsStoppedTrackingBeforeInstallerHandoff(t *testing.T) {
	stubUpdateDownload(t)
	originalStage, originalPrepare := stageInstaller, prepareForUpdate
	t.Cleanup(func() { stageInstaller, prepareForUpdate = originalStage, originalPrepare })
	var events []string
	stageInstaller = func(io.Reader, string, int64) (updateStage, error) {
		return &fakeUpdateStage{events: &events}, nil
	}
	prepareForUpdate = func() (func() error, error) {
		return func() error {
			t.Fatal("restart should stay with the installer after launch")
			return nil
		}, nil
	}
	if err := performUpdate("3.1.1"); err != nil {
		t.Fatal(err)
	}
	if !system.HasUpdateTrackingNotice() {
		t.Fatal("status cannot report a silent installer abort after handoff")
	}
}

func TestUpdatePreparationRequiresConfirmedTerminalExit(t *testing.T) {
	originalRPC, originalEndpoint, originalCount := updateRPC, updateEndpoint, updateCount
	t.Cleanup(func() { updateRPC, updateEndpoint, updateCount = originalRPC, originalEndpoint, originalCount })
	updateEndpoint = func() (coreapi.Endpoint, error) {
		return coreapi.Endpoint{Generation: "generation", ExePath: `C:\Focusd\focusd_daemon.exe`}, nil
	}
	var commands []string
	updateRPC = func(request coreapi.Request) (coreapi.Response, error) {
		if request.Generation != "generation" {
			t.Fatal("all update control must bind to original daemon generation")
		}
		commands = append(commands, request.Command)
		data := json.RawMessage(`{"active_clients":0}`)
		if request.Command == "stop" {
			data = json.RawMessage(`{"warning":"tracking intervals saved for recovery"}`)
		}
		return coreapi.Response{OK: true, Data: data}, nil
	}
	updateCount = func(string, string) (int, error) { return 0, nil }
	if _, err := prepareUpdateProcesses(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"shutdown-clients", "status", "stop"}; !reflect.DeepEqual(commands, want) {
		t.Fatalf("commands=%v, want=%v", commands, want)
	}
}

func TestUpdatePreparationDoesNotStopWhenClientStatusIsUnknown(t *testing.T) {
	originalRPC, originalEndpoint := updateRPC, updateEndpoint
	t.Cleanup(func() { updateRPC, updateEndpoint = originalRPC, originalEndpoint })
	updateEndpoint = func() (coreapi.Endpoint, error) { return coreapi.Endpoint{Generation: "generation"}, nil }
	updateRPC = func(request coreapi.Request) (coreapi.Response, error) {
		if request.Command == "stop" {
			t.Fatal("unknown terminal state must not stop daemon")
		}
		return coreapi.Response{OK: true, Data: json.RawMessage(`{}`)}, nil
	}
	if _, err := prepareUpdateProcesses(); err == nil {
		t.Fatal("missing active-client status was accepted")
	}
}

func TestUpdateWithoutEndpointDoesNotTreatCountFailureAsStopped(t *testing.T) {
	originalEndpoint, originalCount := updateEndpoint, updateCount
	t.Cleanup(func() { updateEndpoint, updateCount = originalEndpoint, originalCount })
	updateEndpoint = func() (coreapi.Endpoint, error) { return coreapi.Endpoint{}, os.ErrNotExist }
	updateCount = func(string, string) (int, error) { return 0, errors.New("cannot enumerate") }
	if _, err := prepareUpdateProcesses(); err == nil {
		t.Fatal("count failure was treated as no daemon")
	}
}

func TestUpdateWithStaleEndpointDoesNotAbort(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replacement bool
		count       int
	}{
		{name: "daemon gone"},
		{name: "replacement discovery", replacement: true},
		{name: "previous directory still running", count: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalEndpoint, originalCount, originalRPC := updateEndpoint, updateCount, updateRPC
			t.Cleanup(func() { updateEndpoint, updateCount, updateRPC = originalEndpoint, originalCount, originalRPC })
			previousDir := t.TempDir()
			endpoint := coreapi.Endpoint{Generation: "stale", ExePath: filepath.Join(previousDir, "focusd_daemon.exe")}
			reads := 0
			updateEndpoint = func() (coreapi.Endpoint, error) {
				reads++
				if reads == 1 {
					return endpoint, nil
				}
				if tc.replacement {
					endpoint.Generation = "replacement"
					return endpoint, nil
				}
				return coreapi.Endpoint{}, os.ErrNotExist
			}
			updateRPC = func(req coreapi.Request) (coreapi.Response, error) {
				if req.Command != "shutdown-clients" || req.Generation != "stale" {
					t.Fatalf("unexpected update request: %+v", req)
				}
				return coreapi.Response{}, coreapi.ErrDaemonStopped
			}
			updateCount = func(_, dir string) (int, error) {
				if dir == previousDir {
					return tc.count, nil
				}
				return 0, nil
			}
			cleanup, err := prepareUpdateProcesses()
			if cleanup != nil || (err != nil) != (tc.replacement || tc.count > 0) {
				t.Errorf("cleanup set = %t, err = %v", cleanup != nil, err)
			}
		})
	}
}

func TestUpdateAbortedAfterStopRestoresTrackingAfterDaemonExit(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stop            coreapi.Response
		stopErr         error
		exitsAt         time.Duration
		wantRestart     bool
		wantUnconfirmed bool
		wantLaunch      bool
	}{
		{name: "deferred stop outlives update timeout", stop: coreapi.Response{OK: true, State: "deferred"}, exitsAt: 4 * time.Second, wantRestart: true},
		{name: "old daemon outlives recovery wait", stop: coreapi.Response{OK: true, State: "deferred"}, exitsAt: 2 * time.Minute, wantUnconfirmed: true},
		{name: "persistence failed while stopping", stop: coreapi.Response{State: "failed", Error: "checkpoint failed"}, exitsAt: time.Second, wantLaunch: true},
		{name: "guarded stop", stop: coreapi.Response{State: "guarded", Error: "clock unavailable"}, exitsAt: time.Second, wantLaunch: true},
		{name: "lost stop reply before original exits", stopErr: &coreapi.IPCOutcomeError{Err: os.ErrDeadlineExceeded}, exitsAt: 8 * time.Second, wantRestart: true},
		{name: "stop delivery unknown and daemon stays up", stopErr: &coreapi.IPCOutcomeError{Err: io.EOF}, exitsAt: 2 * time.Minute, wantUnconfirmed: true},
		{name: "stop never sent", stopErr: coreapi.ErrDaemonStopped},
		{name: "stop refused", stop: coreapi.Response{State: "busy", Error: "reset running"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubUpdateDownload(t)
			originalEndpoint, originalRPC, originalCount, originalProbe := updateEndpoint, updateRPC, updateCount, updateProbe
			originalNow, originalWait, originalStart := updateNow, updateWait, updateStartDaemon
			originalStage := stageInstaller
			t.Cleanup(func() {
				updateEndpoint, updateRPC, updateCount, updateProbe = originalEndpoint, originalRPC, originalCount, originalProbe
				updateNow, updateWait, updateStartDaemon = originalNow, originalWait, originalStart
				stageInstaller = originalStage
			})

			dir := t.TempDir()
			exe := filepath.Join(dir, "focusd_daemon.exe")
			restarted := false
			updateEndpoint = func() (coreapi.Endpoint, error) {
				if restarted {
					return coreapi.Endpoint{Generation: "replacement", ExePath: exe, PID: 42}, nil
				}
				return coreapi.Endpoint{Generation: "generation", ExePath: exe, PID: 41}, nil
			}
			updateProbe = func(request coreapi.Request, _ time.Duration) (coreapi.Response, error) {
				if !restarted || request.Command != "status" || request.Generation != "replacement" {
					t.Fatalf("unexpected recovery probe: %+v", request)
				}
				data, _ := json.Marshal(map[string]any{"pid": 42, "exe_path": exe})
				return coreapi.Response{OK: true, Generation: request.Generation, Data: data}, nil
			}
			updateRPC = func(request coreapi.Request) (coreapi.Response, error) {
				switch request.Command {
				case "shutdown-clients", "status":
					return coreapi.Response{OK: true, Data: json.RawMessage("{\"active_clients\":0}")}, nil
				case "stop":
					if tc.stopErr != nil {
						return tc.stop, tc.stopErr
					}
					if !tc.stop.OK {
						return tc.stop, &coreapi.RPCError{Response: tc.stop}
					}
					return tc.stop, nil
				default:
					t.Fatalf("unexpected RPC: %s", request.Command)
					return coreapi.Response{}, nil
				}
			}
			elapsed := time.Duration(0)
			updateNow = func() time.Time { return time.Unix(0, 0).Add(elapsed) }
			updateWait = func(d time.Duration) { elapsed += d }
			updateCount = func(_ string, gotDir string) (int, error) {
				if gotDir != dir || !(tc.wantRestart || tc.wantUnconfirmed || tc.wantLaunch) {
					t.Fatalf("unexpected restart directory check: %s", gotDir)
				}
				if elapsed < tc.exitsAt {
					return 1, nil
				}
				return 0, nil
			}
			var events []string
			stageInstaller = func(io.Reader, string, int64) (updateStage, error) {
				return &fakeUpdateStage{events: &events}, nil
			}
			updateStartDaemon = func(path string) (uint32, error) {
				if path != exe || elapsed < tc.exitsAt {
					t.Fatalf("started %q at %s; expected %q after %s", path, elapsed, exe, tc.exitsAt)
				}
				events = append(events, "restart")
				restarted = true
				return 42, nil
			}
			err := performUpdate("3.1.1")
			if (err == nil) != tc.wantLaunch || errors.Is(err, errRecoveryExitUnconfirmed) != tc.wantUnconfirmed || errors.Is(err, errTrackingNeedsStart) {
				t.Fatalf("update error = %v; expected unconfirmed exit = %v", err, tc.wantUnconfirmed)
			}
			if tc.wantUnconfirmed && (elapsed < time.Minute || strings.Contains(err.Error(), "daemon restart failed")) {
				t.Fatalf("update did not wait or misreported the outcome: elapsed=%v, err=%v", elapsed, err)
			}
			want := []string{"close"}
			if tc.wantRestart {
				want = []string{"restart", "close"}
			}
			if tc.wantLaunch {
				want = []string{"launch", "close"}
			}
			if !reflect.DeepEqual(events, want) {
				t.Fatalf("events = %v; want %v", events, want)
			}
		})
	}
}
