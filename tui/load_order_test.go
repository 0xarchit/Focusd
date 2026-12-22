package tui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// feedModel sends one message through Update and writes the result back.
func feedModel(t *testing.T, m *Model, msg tea.Msg) {
	t.Helper()
	next, _ := m.Update(msg)
	updated, ok := next.(*Model)
	if !ok {
		t.Fatalf("Update returned %T; want *Model", next)
	}
	*m = *updated
}

// Bubble Tea runs load commands concurrently, so a slow older dashboard
// result can arrive after a newer one. It must not overwrite the newer data.
func TestStaleDashboardResultIsIgnored(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	m := Model{}
	m.beginDashboardLoad() // request 1
	m.beginDashboardLoad() // request 2

	feedModel(t, &m, dashboardLoadedMsg{RequestID: 2, Data: tuiData{Total: 200}})
	feedModel(t, &m, dashboardLoadedMsg{RequestID: 1, Data: tuiData{Total: 100}})

	if m.dashboard.Total != 200 {
		t.Fatalf("dashboard total = %d; a stale result overwrote the newer one", m.dashboard.Total)
	}
}

// The same race on the stats stream used to relabel an old 30-day result as
// the newly selected 7-day range.
func TestStaleStatsResultIsIgnored(t *testing.T) {
	m := Model{}
	m.statsRange = 2   // 30 days
	m.beginStatsLoad() // request 1
	m.statsRange = 1   // 7 days
	m.beginStatsLoad() // request 2

	feedModel(t, &m, statsLoadedMsg{RequestID: 2, Data: tuiData{Total: 200}})
	feedModel(t, &m, statsLoadedMsg{RequestID: 1, Data: tuiData{Total: 100}})

	if m.stats.Total != 200 {
		t.Fatalf("stats total = %d; the 30-day result landed after the 7-day one", m.stats.Total)
	}
}

// The refresh spinner must stay up while a newer request is still in flight,
// even after an older result for the same stream arrives.
func TestRefreshingWaitsForNewestRequest(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	m := Model{}
	m.beginDashboardLoad()
	m.beginDashboardLoad()

	feedModel(t, &m, dashboardLoadedMsg{RequestID: 1})
	if !m.refreshing {
		t.Fatal("spinner cleared while a newer dashboard request was still in flight")
	}

	feedModel(t, &m, dashboardLoadedMsg{RequestID: 2})
	if m.refreshing {
		t.Fatal("spinner stayed up after the newest dashboard request completed")
	}
}

// Dashboard and stats refreshes are independent streams; one completing must
// not clear the spinner for the other.
func TestRefreshingTracksStreamsIndependently(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	m := Model{}
	m.beginDashboardLoad()
	m.beginStatsLoad()

	feedModel(t, &m, dashboardLoadedMsg{RequestID: 1})
	if !m.refreshing {
		t.Fatal("spinner cleared while the stats request was still in flight")
	}

	feedModel(t, &m, statsLoadedMsg{RequestID: 1})
	if m.refreshing {
		t.Fatal("spinner stayed up after both streams completed")
	}
}

// Init seeds both request counters so even a refresh issued before the first
// result arrives outranks the initial load.
func TestInitSeedsRequestIdentity(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	m := Model{}
	_ = m.Init()
	if m.dashboardRequest != 1 || m.statsRequest != 1 {
		t.Fatalf("Init requests = dashboard %d, stats %d; want 1, 1", m.dashboardRequest, m.statsRequest)
	}
}
