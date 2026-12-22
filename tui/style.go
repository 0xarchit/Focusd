package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
)

var (
	cBg      = lipgloss.Color("#0D0D0D")
	cCyan    = lipgloss.Color("#00D7FF")
	cViolet  = lipgloss.Color("#7C3AED")
	cGreen   = lipgloss.Color("#22C55E")
	cAmber   = lipgloss.Color("#F59E0B")
	cRed     = lipgloss.Color("#EF4444")
	cMuted   = lipgloss.Color("#6B7280")
	cWhite   = lipgloss.Color("#F8FAFC")
	cRow     = lipgloss.Color("#1E293B")
	cDanger  = lipgloss.Color("#2D1B1B")
	cOverlay = lipgloss.Color("#3F3F3F")

	appStyle = lipgloss.NewStyle().
			Background(cBg).
			Foreground(cWhite)

	logoStyle = lipgloss.NewStyle().
			Foreground(cCyan).
			Bold(true)

	mutedStyle = lipgloss.NewStyle().
			Foreground(cMuted)

	boldStyle = lipgloss.NewStyle().
			Foreground(cWhite).
			Bold(true)

	cyanStyle = lipgloss.NewStyle().
			Foreground(cCyan)

	greenStyle = lipgloss.NewStyle().
			Foreground(cGreen)

	amberStyle = lipgloss.NewStyle().
			Foreground(cAmber)

	redStyle = lipgloss.NewStyle().
			Foreground(cRed)

	violetStyle = lipgloss.NewStyle().
			Foreground(cViolet)

	selectedRowStyle = lipgloss.NewStyle().
				Background(cRow).
				Foreground(cWhite)

	dangerRowStyle = lipgloss.NewStyle().
			Background(cDanger).
			Foreground(cRed)

	buttonStyle = lipgloss.NewStyle().
			Foreground(cMuted)

	activeButtonStyle = lipgloss.NewStyle().
				Foreground(cCyan).
				Bold(true)

	hoverRowStyle = lipgloss.NewStyle().
			Background(lipgloss.Color("#1B2230")).
			Foreground(cWhite)

	titleStyle = lipgloss.NewStyle().
			Foreground(cWhite).
			Bold(true)
)

func borderColorWithHover(focused bool, hovered bool) lipgloss.Color {
	if focused {
		return cCyan
	}
	if hovered {
		return lipgloss.Color("#008FAD")
	}
	return cMuted
}

func panelWithHover(title string, right string, width int, body string, focused bool, hovered bool) string {
	if width < 8 {
		width = 8
	}
	inner := width - 2
	right = strings.TrimSpace(right)
	if lipgloss.Width(right) > inner/3 {
		right = truncate(right, inner/3)
	}
	rightWidth := lipgloss.Width(right)
	titleLimit := max(1, inner-rightWidth-4)
	titleText := " " + truncate(title, max(1, titleLimit-2)) + " "
	topFill := inner - 1 - lipgloss.Width(titleText) - rightWidth
	if topFill < 1 {
		topFill = 1
	}
	edge := lipgloss.NewStyle().Foreground(borderColorWithHover(focused, hovered))
	top := edge.Render("╭─") + titleStyle.Render(titleText) + edge.Render(strings.Repeat("─", topFill))
	if right != "" {
		top += mutedStyle.Render(right)
	}
	top += edge.Render("╮")
	lines := normalizeLines(body, inner)
	for i := range lines {
		lines[i] = edge.Render("│") + lines[i] + edge.Render("│")
	}
	bottom := edge.Render("╰" + strings.Repeat("─", inner) + "╯")
	return lipgloss.JoinVertical(lipgloss.Left, append(append([]string{top}, lines...), bottom)...)
}

func normalizeLines(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	raw := strings.Split(s, "\n")
	if len(raw) == 0 {
		raw = []string{""}
	}
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if lipgloss.Width(line) > width {
			line = truncate(line, width)
		}
		out = append(out, line+strings.Repeat(" ", max(0, width-lipgloss.Width(line))))
	}
	return out
}

func fitLine(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(s) > width {
		return truncate(s, width)
	}
	return s + strings.Repeat(" ", width-lipgloss.Width(s))
}

func clipLines(s string, maxLines, width int) string {
	if maxLines <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	for i := range lines {
		if lipgloss.Width(lines[i]) > width {
			lines[i] = truncate(lines[i], width)
		}
	}
	return strings.Join(lines, "\n")
}

func scrollStart(selected, visible, total int) int {
	if visible <= 0 || total <= visible {
		return 0
	}
	if selected < 0 {
		selected = 0
	}
	if selected >= total {
		selected = total - 1
	}
	start := selected - visible + 1
	if start < 0 {
		start = 0
	}
	if start+visible > total {
		start = total - visible
	}
	return start
}

func clampScrollOffset(offset, visible, total int) int {
	if total <= 0 || visible <= 0 {
		return 0
	}
	maxOffset := max(0, total-visible)
	if offset < 0 {
		return 0
	}
	if offset > maxOffset {
		return maxOffset
	}
	return offset
}

func padLeft(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(s) > width {
		return truncate(s, width)
	}
	return strings.Repeat(" ", width-lipgloss.Width(s)) + s
}

func padRight(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(s) > width {
		return truncate(s, width)
	}
	return s + strings.Repeat(" ", width-lipgloss.Width(s))
}

func center(s string, width int) string {
	if lipgloss.Width(s) >= width {
		return truncate(s, width)
	}
	left := (width - lipgloss.Width(s)) / 2
	return strings.Repeat(" ", left) + s + strings.Repeat(" ", width-lipgloss.Width(s)-left)
}

// truncate returns the longest prefix of s that fits in limit cells, adding an
// ellipsis when content had to be dropped. The ellipsis is part of the budget:
// callers pad to exact widths afterwards, so the result must never exceed limit.
func truncate(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	out, truncated := takeCells(s, limit)
	if !truncated {
		return out
	}
	out, _ = takeCells(s, limit-1)
	return out + "…" + "\x1b[0m"
}

// takeCells consumes runes while their display width fits in limit, passing
// ANSI escape sequences through untouched. It reports whether s was cut short.
func takeCells(s string, limit int) (string, bool) {
	var sb strings.Builder
	printed := 0
	inEsc := false
	for _, r := range s {
		if r == '\x1b' {
			inEsc = true
			sb.WriteRune(r)
			continue
		}
		if inEsc {
			sb.WriteRune(r)
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				inEsc = false
			}
			continue
		}
		w := runewidth.RuneWidth(r)
		if printed+w > limit {
			return sb.String(), true
		}
		sb.WriteRune(r)
		printed += w
	}
	return sb.String(), false
}

// tailCells returns the trailing part of s that fits in limit display cells.
// Input fields use it so a value longer than the field scrolls and the newest
// characters stay visible while typing.
func tailCells(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	out := []rune(s)
	width := runewidth.StringWidth(s)
	for width > limit && len(out) > 0 {
		width -= runewidth.RuneWidth(out[0])
		out = out[1:]
	}
	return string(out)
}
