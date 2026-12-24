package tui

import (
	"strings"
	"testing"
)

// The wipe confirmation message used to be one unwrapped line inside a fixed
// 44-wide panel, so most of it was silently truncated.
func TestWipeModalWrapsMessage(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	m := Model{
		width: 100, height: 40,
		modal: modal{
			Active:   true,
			Title:    "WIPE DATA",
			Required: "DELETE",
			Message:  "Type DELETE to back up and clear usage and timer. The backup retains history; settings are preserved.",
		},
	}
	view := stripANSI(m.View())
	for _, want := range []string{"backup retains history;", "settings are preserved."} {
		if !strings.Contains(view, want) {
			t.Errorf("wipe dialog is missing %q; the message was truncated", want)
		}
	}
}

// The input accepts 32 runes but the field only shows 16 cells, so it must
// scroll to keep the characters just typed visible.
func TestWipeModalInputScrollsToNewestRunes(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	input := "0123456789abcdefghijklmnopqrstuv" // 32 runes
	m := Model{
		width: 100, height: 40,
		modal: modal{Active: true, Title: "WIPE DATA", Required: "DELETE", Input: input},
	}
	view := stripANSI(m.View())
	if want := input[len(input)-16:]; !strings.Contains(view, want) {
		t.Errorf("input window does not show the newest runes %q", want)
	}
	if strings.Contains(view, input[:16]) {
		t.Errorf("input window still shows the oldest runes %q", input[:16])
	}
}

func TestTailCellsKeepsNewestWithinWidth(t *testing.T) {
	cases := []struct {
		s     string
		limit int
		want  string
	}{
		{"abcdef", 3, "def"},
		{"abc", 3, "abc"},
		{"abc", 0, ""},
		{"日本語", 3, "語"},
		{"👍🏽abcdefghijklmnop", 16, "abcdefghijklmnop"},
	}
	for _, c := range cases {
		if got := tailCells(c.s, c.limit); got != c.want {
			t.Errorf("tailCells(%q, %d) = %q; want %q", c.s, c.limit, got, c.want)
		}
	}
}
