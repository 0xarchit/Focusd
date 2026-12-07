package tui

import (
	"errors"
	"focusd/coreapi"
	tea "github.com/charmbracelet/bubbletea"
	"strings"
	"testing"
	"time"
)

func TestOperationFailureStopsPolling(t *testing.T) {
	m := Model{operationID: "operation", operationPending: true}
	m.handleRPCResult(daemonRPCMsg{request: coreapi.Request{Command: "operation-status"}, response: coreapi.Response{State: "failed", Error: "backup failed"}, err: errors.New("backup failed")})
	if m.operationID != "" || m.operationPending {
		t.Fatal("failed operation remains pending")
	}
}

func TestDaemonStatusPreservesResetConfirmation(t *testing.T) {
	m := &Model{resetRequest: coreapi.Request{Command: "reset", RequestID: "reset-id", ConfirmToken: "token"}, modal: modal{Active: true, Title: "WIPE DATA"}}
	m.Update(daemonStatusMsg{response: coreapi.Response{OK: true}})
	if !m.modal.Active || m.resetRequest.RequestID != "reset-id" || m.resetRequest.ConfirmToken != "token" {
		t.Fatal("status update discarded the manual reset confirmation")
	}
}

func TestDaemonStatusShowsTrackingHealth(test *testing.T) {
	model := &Model{width: 80}
	cases := []struct {
		name       string
		data       string
		requestErr error
		label      string
		reachable  bool
	}{
		{name: "healthy", data: "{}", label: "RUNNING", reachable: true},
		{name: "failure", data: "{\"error\":\"save tracked activity: disk full\"}", label: "TRACKING UNAVAILABLE: save tracked activity: disk full", reachable: true},
		{name: "paused", data: "{\"manual_paused\":true}", label: "TRACKING PAUSED", reachable: true},
		{name: "recovered", data: "{}", label: "RUNNING", reachable: true},
		{name: "offline", requestErr: errors.New("daemon unreachable"), label: "STOPPED"},
	}
	for _, scenario := range cases {
		test.Run(scenario.name, func(test *testing.T) {
			model.callIPC = func(coreapi.Request) (coreapi.Response, error) {
				return coreapi.Response{OK: scenario.requestErr == nil, Data: []byte(scenario.data)}, scenario.requestErr
			}
			model.Update(model.daemonStatusCmd()())
			header := model.renderHeader()
			if !strings.Contains(header, scenario.label) || model.daemonActive != scenario.reachable {
				test.Fatalf("unexpected reachability or header: %t, %q", model.daemonActive, header)
			}
			if !strings.HasPrefix(scenario.label, "TRACKING") && strings.Contains(header, "TRACKING") {
				test.Fatalf("header contains a stale tracking state: %q", header)
			}
		})
	}
}

func TestExportUsesSelectedRangeAndSettingsExportsAllHistory(t *testing.T) {
	m := Model{statsRange: 3, statsCustomFrom: "2024-01-01", statsCustomTo: "2024-12-31", settingsExportSelected: 1}
	var captured coreapi.ExportOptions
	m.exportUsage = func(options coreapi.ExportOptions) (string, error) { captured = options; return "test.json", nil }
	m, cmd := m.handleStatsKey("e")
	if cmd != nil || !m.modal.Active {
		t.Fatal("Stats export skipped format choice")
	}
	m, cmd = m.handleExportKey(tea.KeyMsg{Type: tea.KeyEnter})
	cmd()
	if captured.StartDate != "2024-01-01" || captured.EndDate != "2024-12-31" || captured.Format != coreapi.ExportJSON {
		t.Fatalf("wrong export options: %+v", captured)
	}
	m.exportCmd(true)()
	if captured.StartDate != "" || captured.EndDate != "" {
		t.Fatal("Settings export was range limited")
	}
	_, _, days := statsRangeDates(3, "2024-01-01", "2024-12-31", time.Now())
	if days != 366 {
		t.Fatalf("leap-year range clipped to %d days", days)
	}
}
func TestCompactDashboardShowsFocusedLowerPanel(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	for index, label := range map[int]string{3: "WEEKLY TREND", 4: "QUICK ACTIONS"} {
		m := Model{width: 80, height: 24, panelFocus: index, hoveredPanel: -1}
		view := m.View()
		if !strings.Contains(view, label) {
			t.Fatalf("focused %s panel hidden at 80x24", label)
		}
		region := regionByID(&m, "panel-"+string(rune('0'+index)))
		if region == nil || region.Y1 >= region.Y2 || region.Y2 > m.height-2 {
			t.Fatalf("invalid focused panel region: %+v", region)
		}
	}
}
func TestSettingsRowsScrollAndUpdateExitsBeforeLaunch(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	m := Model{activeTab: tabSettings, width: 80, height: 24, hoveredPanel: -1}
	for i := 0; i < 30; i++ {
		m, _ = m.handleSettingsKey("down")
	}
	if m.settingsSelected != len(settingsRows)-1 || !strings.Contains(m.View(), "Review held cleanup") {
		t.Fatal("last setting is unreachable")
	}
	m.settingsSelected = 8
	m, cmd := m.handleSettingsKey("enter")
	if !m.updateRequested || cmd == nil {
		t.Fatal("update did not schedule TUI exit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("update executed before terminal restoration")
	}
}

func TestDuplicateUsageLabelsPreserveInstallIdentityAndTieOrder(t *testing.T) {
	m := Model{stats: tuiData{Apps: []appUsage{{Name: "Editor", AppID: "editor.exe|bbb", Duration: 60}, {Name: "Editor", AppID: "editor.exe|aaa", Duration: 60}}}}
	apps := m.sortedStatsApps()
	if apps[0].AppID != "editor.exe|aaa" {
		t.Fatal("equal app labels have unstable identity order")
	}
	if usageLabel(apps[0], apps) == usageLabel(apps[1], apps) {
		t.Fatal("separate installs render with identical labels")
	}
}

func TestFocusTimerMutationRunsAsCommand(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	called := false
	m := Model{focusDuration: 25, changeTimer: func(start bool, minutes int) error {
		called = true
		if !start || minutes != 25 {
			t.Fatal("wrong timer intent")
		}
		return nil
	}}
	_, cmd := m.handleFocusKey("s")
	if called || cmd == nil {
		t.Fatal("timer mutation ran inside key handler")
	}
	message := cmd().(timerDoneMsg)
	if !called || message.err != nil || !message.start {
		t.Fatal("timer command did not report completion")
	}
}
