package tui

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/mattn/go-runewidth"
	"os"
	"strings"

	"focusd/coreapi"
	"focusd/storage"
	"focusd/system"
	tea "github.com/charmbracelet/bubbletea"
)

type daemonStatus struct {
	ActiveClients int    `json:"active_clients"`
	ManualPaused  bool   `json:"manual_paused"`
	Shutdown      bool   `json:"shutdown"`
	Error         string `json:"error"`
	Warning       string `json:"warning"`
}
type daemonStatusMsg struct {
	response coreapi.Response
	status   daemonStatus
	err      error
}
type daemonRPCMsg struct {
	request  coreapi.Request
	response coreapi.Response
	err      error
}
type daemonStartMsg struct{ err error }

func newClientID() string {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(id[:])
}
func (m Model) ipcCaller() func(coreapi.Request) (coreapi.Response, error) {
	if m.callIPC != nil {
		return m.callIPC
	}
	return coreapi.Call
}
func (m Model) daemonStatusCmd() tea.Cmd {
	call := m.ipcCaller()
	return func() tea.Msg {
		request := coreapi.Request{Command: "status", ClientID: m.clientID}
		if sample, err := system.ReadClockSample(); err == nil && sample.BootID != "" && m.clientID != "" {
			_ = coreapi.PublishTUIPresence(m.clientID, sample)
			request.Command = "tui-register"
			if m.leaseRegistered {
				request.Command = "tui-renew"
			}
			request.PID, request.BootID, request.InterruptTicks, request.LeaseSeconds = os.Getpid(), sample.BootID, sample.InterruptTicks, 10
		}
		response, err := call(request)
		if err != nil && request.Command == "tui-renew" {
			request.Command = "tui-register"
			response, err = call(request)
		}
		message := daemonStatusMsg{response: response, err: err}
		if err == nil {
			message.err = json.Unmarshal(response.Data, &message.status)
		}
		return message
	}
}
func (m Model) rpcCmd(request coreapi.Request) tea.Cmd {
	if request.RequestID == "" {
		request.RequestID = newClientID()
	}
	request.ClientID = m.clientID
	call := m.ipcCaller()
	return func() tea.Msg {
		response, err := call(request)
		return daemonRPCMsg{request, response, err}
	}
}
func offlineResetCmd(request coreapi.Request) tea.Cmd {
	return func() tea.Msg {
		response := coreapi.Response{RequestID: request.RequestID}
		lock, err := system.AcquireProfileLock()
		if err == nil {
			defer lock.Close()
			var result storage.ResetResult
			result, err = storage.ResetTrackingData(request.RequestID, false)
			if err == nil {
				response.OK = true
				response.State = "completed"
				response.Data, _ = json.Marshal(result)
			}
		}
		return daemonRPCMsg{request, response, err}
	}
}
func (m *Model) handleRPCResult(msg daemonRPCMsg) tea.Cmd {
	if msg.request.Command == "stop" {
		warning := msg.response.StopWarning(msg.err)
		switch {
		case !coreapi.StopAccepted(msg.err):
			m.addToast("Daemon shutdown was not confirmed: "+msg.err.Error(), toastError)
		case msg.err != nil || msg.response.State == "guarded" || msg.response.State == "failed":
			m.addToast("Daemon is shutting down with a warning: "+warning, toastError)
		case warning != "":
			m.addToast("Daemon shutdown requested. "+warning, toastInfo)
		case msg.response.State == "deferred":
			m.addToast("Daemon will stop after the database operation finishes", toastInfo)
		default:
			m.addToast("Daemon shutdown requested", toastInfo)
		}
		return m.daemonStatusCmd()
	}
	m.operationPending = false
	response := msg.response
	if response.State == "failed" {
		m.operationID = ""
		m.addToast("Reset failed: "+response.Error, toastError)
		return nil
	}
	if msg.err != nil {
		if msg.request.Command == "reset" {
			m.resetRequest = msg.request
			if response.Error != "" {
				m.resetRequest = coreapi.Request{}
			}
			m.addToast("Action was not confirmed: "+msg.err.Error(), toastError)
		} else if msg.request.Command == "operation-status" && response.Error != "" {
			m.operationID = ""
			m.addToast("Operation status rejected: "+msg.err.Error(), toastError)
		} else if msg.request.Command != "operation-status" {
			m.addToast(msg.err.Error(), toastError)
		}
		return m.daemonStatusCmd()
	}
	switch response.State {
	case "confirmation-required":
		var confirmation struct {
			Token string `json:"confirm_token"`
		}
		if json.Unmarshal(response.Data, &confirmation) != nil || confirmation.Token == "" {
			m.addToast("Missing reset confirmation", toastError)
			return nil
		}
		m.resetRequest = msg.request
		m.resetRequest.ConfirmToken = confirmation.Token
		m.modal = modal{Active: true, Title: "WIPE DATA", Required: "DELETE", Message: "Type DELETE to back up and clear usage and timer. The backup retains history; settings are preserved."}
		return nil
	case "running":
		m.operationID = response.OperationID
		return nil
	case "completed":
		m.operationID = ""
		m.resetRequest = coreapi.Request{}
		m.dashboard = tuiData{}
		m.stats = tuiData{}
		m.sortedAppsCache = nil
		m.dashSelected, m.statsSelected, m.browserSelected, m.statsUsageOffset, m.statsBrowserOffset = 0, 0, 0, 0, 0
		var result storage.ResetResult
		_ = json.Unmarshal(response.Data, &result)
		message := "Tracking data reset; settings preserved"
		if result.BackupPath != "" {
			message += ". Backup: " + result.BackupPath
		}
		m.addToast(message, toastSuccess)
		if result.Warning != "" {
			m.addToast(result.Warning, toastWarning)
		}
		return tea.Batch(m.daemonStatusCmd(), m.beginDashboardLoad(), m.beginStatsLoad())
	}
	if msg.request.Command == "retention-preview" {
		if err := json.Unmarshal(response.Data, &m.retentionPreview); err != nil {
			m.addToast(err.Error(), toastError)
			return nil
		}
		m.modal = modal{Active: true, Title: "REVIEW CLEANUP", Message: fmt.Sprintf("Delete %d rows before %s (%s to %s)? Enter confirms; Esc keeps cleanup held.", m.retentionPreview.Rows, m.retentionPreview.Cutoff, m.retentionPreview.Oldest, m.retentionPreview.Newest)}
		return nil
	}
	if msg.request.Command == "retention-confirm" {
		m.addToast("Cleanup completed; retention resumed", toastSuccess)
	}
	return m.daemonStatusCmd()
}
func wrapModalText(text string, width int) string {
	width = max(1, width)
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && runewidth.StringWidth(line)+1+runewidth.StringWidth(word) > width {
			lines = append(lines, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
