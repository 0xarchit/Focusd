package tui

import (
	"strconv"
	"strings"
	"testing"
)

// contentHeight renders the tab bar, so it must survive widths below the
// two-cell border minimum (before the first WindowSizeMsg, or on a
// zero-width resize) instead of panicking in strings.Repeat.
func TestContentHeightAtTinyWidths(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	m := NewModel()
	m.splash = false
	m.height = 24
	for _, width := range []int{0, 1, 2, 3, 5, 79} {
		m.width = width
		if got := m.contentHeight(); got < 1 {
			t.Errorf("width %d: contentHeight = %d; want at least 1", width, got)
		}
		_ = m.renderTabs(0)
	}
}

// At the supported 80x24 minimum the stacked stats layout does not fit in the
// body. The focus-driven layout must make every panel reachable and keep each
// panel's hit region inside the drawn frame.
func TestCompactStatsShowsFocusedPanel(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	days := []dailyUsage{
		{Date: "2026-12-20", Label: "Sat", Duration: 60},
		{Date: "2026-12-21", Label: "Sun", Duration: 120},
		{Date: "2026-12-22", Label: "Mon", Duration: 90, Today: true},
	}
	labels := map[int]string{
		0: "TIME RANGE",
		1: "APPLICATION BREAKDOWN",
		2: "BROWSER USAGE",
		3: "DAILY HISTORY",
	}
	for panel, label := range labels {
		m := Model{width: 80, height: 24, activeTab: tabStats, panelFocus: panel, hoveredPanel: -1}
		m.stats = tuiData{
			Days:     days,
			Apps:     []appUsage{{Name: "Editor", Duration: 90}},
			Browsers: []appUsage{{Name: "GitHub", Duration: 30}},
		}
		view := m.View()
		if !strings.Contains(view, label) {
			t.Errorf("focus %d: %q panel is not reachable at 80x24", panel, label)
		}
		region := regionByID(&m, "panel-"+strconv.Itoa(panel))
		bodyEnd := m.contentTop + m.contentHeight()
		if region == nil || region.Y1 >= region.Y2 || region.Y2 > bodyEnd {
			t.Errorf("focus %d: invalid panel region %+v (body ends at row %d)", panel, region, bodyEnd)
		}
	}
}
