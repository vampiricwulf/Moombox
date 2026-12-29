package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"

	"github.com/vampiricwulf/Moombox/internal/config"
)

func newHeaderTestSettings() *SettingsModel {
	cfg := config.Defaults()
	m := NewSettingsModel()
	m.configStore = config.NewStore(cfg, "")
	m.cfg = cfg
	m.Open(cfg)
	return m
}

// TestSettingsHeaderKeepsActiveSectionVisible: the twelve section names need
// about 120 cells, and the header used to be one line cut at the box edge, so
// on an 80-column terminal Updates through Integrations were off screen even
// while active, and the "N/12" counter always was. Now every section, stepped
// to from the left and back from the right, is on screen when active, and the
// counter is drawn at the right edge.
//
// Mutant: render every tab from 0 again (start pinned to 0) — Updates and
// everything after it are missing at width 72.
func TestSettingsHeaderKeepsActiveSectionVisible(t *testing.T) {
	m := newHeaderTestSettings()
	for _, w := range []int{72, 100} {
		check := func(i int) {
			t.Helper()
			m.switchSection(i)
			header := stripANSI(m.renderHeader(w))
			if got := lipgloss.Width(header); got > w {
				t.Errorf("w=%d, %s active: header is %d cells wide:\n%s", w, sections[i].name, got, header)
			}
			if !strings.Contains(header, sections[i].name) {
				t.Errorf("w=%d: active section %q is not in the header:\n%s", w, sections[i].name, header)
			}
			counter := fmt.Sprintf("%d/%d", i+1, len(sections))
			if !strings.HasSuffix(header, counter) {
				t.Errorf("w=%d: header does not end with the counter %q:\n%s", w, counter, header)
			}
		}
		for i := range sections {
			check(i)
		}
		for i := range slices.Backward(sections) {
			check(i)
		}
	}
}

// TestSettingsHeaderShowsEveryTabWhenTheyFit: a terminal wide enough for the
// whole strip gets it, with no ‹ / › markers.
func TestSettingsHeaderShowsEveryTabWhenTheyFit(t *testing.T) {
	m := newHeaderTestSettings()
	m.switchSection(len(sections) - 1)
	header := stripANSI(m.renderHeader(200))
	for _, sec := range sections {
		if !strings.Contains(header, sec.name) {
			t.Errorf("section %q missing from a 200-cell header:\n%s", sec.name, header)
		}
	}
	if strings.ContainsAny(header, "\u2039\u203a") {
		t.Errorf("a header that fits shows a hidden-tab marker:\n%s", header)
	}
}

// TestSettingsHeaderWindowSlidesOneStep: moving one section past the window's
// edge gives up only the tabs whose room the new one needs, and does not go to a
// re-centred position — the tabs a user just passed stay where they were. Room
// that is left over goes to the next tab on the right. Every width from a single
// tab to the whole strip, as the names decide where a step passes the edge and
// where room is left.
//
// Mutants: ignore prevStart (start from the active tab every render) — stepping
// right from Network drops every tab left of the active one; leave the left
// side, or the right one, unfilled after a step past the edge.
func TestSettingsHeaderWindowSlidesOneStep(t *testing.T) {
	for avail := 20; avail <= settingsTabStripWidth(0, len(sections)); avail++ {
		start, end := settingsTabWindow(0, 0, avail)
		if start != 0 {
			t.Fatalf("%d cells: first window starts at %d, want 0", avail, start)
		}
		for active := 1; active < len(sections); active++ {
			prevStart, prevEnd := start, end
			start, end = settingsTabWindow(prevStart, active, avail)
			if active < start || active >= end {
				t.Fatalf("%d cells: active %d outside window [%d,%d)", avail, active, start, end)
			}
			if active < prevEnd && start != prevStart {
				t.Errorf("%d cells: active %d was already visible in [%d,%d) but the window moved to [%d,%d)",
					avail, active, prevStart, prevEnd, start, end)
			}
			if active == prevEnd && start > 0 && settingsTabStripWidth(start-1, active+1) <= avail {
				t.Errorf("%d cells: stepping past the edge to %d gave [%d,%d), which gives up a tab that still fits",
					avail, active, start, end)
			}
			if end < len(sections) && settingsTabStripWidth(start, end+1) <= avail {
				t.Errorf("%d cells: active %d gave [%d,%d), which leaves room for one more tab on the right",
					avail, active, start, end)
			}
		}
	}
}

// TestSettingsHeaderClickFollowsTheWindow: clicks map through the window the
// header drew, and the ‹ / › markers open the hidden neighbour.
//
// Mutant: hit-test from section 0 as before — a click on the first visible
// tab of a slid window opens Network.
func TestSettingsHeaderClickFollowsTheWindow(t *testing.T) {
	m := newHeaderTestSettings()
	const w = 72
	m.switchSection(len(sections) - 2) // Channels
	header := stripANSI(m.renderHeader(w))
	if m.headerTabStart == 0 {
		t.Fatalf("premise lost: the window did not slide at width %d:\n%s", w, header)
	}

	// Every visible tab, clicked on its first cell.
	for i := m.headerTabStart; i < m.headerTabEnd; i++ {
		x := strings.Index(header, sections[i].name)
		if x < 0 {
			t.Fatalf("tab %q not drawn:\n%s", sections[i].name, header)
		}
		x = lipgloss.Width(header[:x])
		m.handleMouseTabClick(x)
		if m.sectionIndex != i {
			t.Errorf("click at x=%d opened %q, want %q", x, sections[m.sectionIndex].name, sections[i].name)
		}
		m.switchSection(len(sections) - 2)
		m.renderHeader(w)
	}

	// The ‹ marker opens the section just left of the window.
	hidden := m.headerTabStart - 1
	m.handleMouseTabClick(settingsHeaderPrefixW)
	if m.sectionIndex != hidden {
		t.Errorf("click on ‹ opened %q, want %q", sections[m.sectionIndex].name, sections[hidden].name)
	}
}

// TestFitSettingsHintDropsGenericEntriesFirst: a footer hint too long for
// the box wrapped inside it, splitting "D: Delete" across two lines. It now
// drops the generic Section/Navigate entries first, then whole trailing
// entries, and never cuts one.
//
// Mutant: drop trailing entries only — the 61-cell Channels case loses
// "D: Delete" instead of "Shift+←/→: Section".
func TestFitSettingsHintDropsGenericEntriesFirst(t *testing.T) {
	const channels = "Shift+←/→: Section  ↑/↓: Navigate  A: Add  Enter: Edit  D: Delete"
	cases := []struct {
		room int
		want string
	}{
		{100, channels},
		{61, "↑/↓: Navigate  A: Add  Enter: Edit  D: Delete"},
		{41, "A: Add  Enter: Edit  D: Delete"},
		{20, "A: Add  Enter: Edit"},
		{3, "A: Add"},
	}
	for _, c := range cases {
		if got := fitSettingsHint(channels, c.room); got != c.want {
			t.Errorf("room %d: got %q, want %q", c.room, got, c.want)
		}
	}
}

// TestSettingsFooterIsOneLineAtEightyColumns renders the Channels section
// at 80 columns and checks the whole hint sits on the "Esc: Close" line.
func TestSettingsFooterIsOneLineAtEightyColumns(t *testing.T) {
	m := newHeaderTestSettings()
	m.width, m.height = 80, 30
	m.switchSection(sectionIndexByName(t, "Channels"))
	view := stripANSI(m.View())
	for line := range strings.SplitSeq(view, "\n") {
		if strings.Contains(line, "Esc: Close") {
			if !strings.Contains(line, "D: Delete") {
				t.Errorf("the footer lost or wrapped \"D: Delete\":\n%s", view)
			}
			return
		}
	}
	t.Fatalf("no footer line in:\n%s", view)
}

// TestFieldHintNamesTheButtonsKey: Shift+↓ is the one key that reaches
// [ Save & Return ] from a field, and no hint or help line named it, so the
// only discoverable way to save was Esc and its prompt. It is the first entry
// dropped when the footer is narrow.
func TestFieldHintNamesTheButtonsKey(t *testing.T) {
	m := newHeaderTestSettings()
	m.switchSection(sectionIndexByName(t, "Logs"))
	hint := m.renderHintText()
	if !strings.Contains(hint, "Shift+↓: Buttons") {
		t.Errorf("field hint %q does not name Shift+↓", hint)
	}
	if fitted := fitSettingsHint(hint, lipgloss.Width(hint)-5); strings.Contains(fitted, "Buttons") {
		t.Errorf("a narrow footer kept the Buttons hint over the field's own keys: %q", fitted)
	}
}
