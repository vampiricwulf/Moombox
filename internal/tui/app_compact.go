package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The TUI draws one of three layouts, decided by the terminal size alone
// (owner rulings R-C4 to R-C7):
//
//   - normal, at or above minTermWidth x minTermHeight: the three panels and
//     every overlay.
//   - compact, below that and at or above compactMinWidth x compactMinHeight:
//     the task list filling the screen, one row a job, then a rule, a
//     one-line status bar and the feedback line. Navigation, batch selection,
//     the "/" filter and the chords that open no overlay work. An overlay
//     with a bare form is drawn bare, filling the screen; an action whose
//     overlay has none, or needs more room than there is, is refused on the
//     feedback line, which names the size it needs (overlay_bare.go).
//   - too small, below the compact floor: a notice, and only Ctrl+C works.
//
// An overlay open in a terminal smaller than it needs is kept with its state
// and covered by a notice naming that size; until the terminal grows back
// only Ctrl+C works, and Esc where the notice says what it does
// (overlay_held.go).
//
// The decision is layoutMode, derived from the size on every call and never
// stored: View, handleKey, handleMouse and the tick gating all ask it. What
// an overlay does below the normal layout is the one predicate in
// overlay_bare.go (overlayDrawFor, overlayOpensHere), derived the same way.
// A new overlay states its bare answer there: the bare field of its
// overlayRegistry entry, nil when it needs the normal layout.

// layoutMode is which of the three layouts the terminal size selects.
type layoutMode int

const (
	layoutNormal layoutMode = iota
	layoutCompact
	layoutTooSmall
)

// compactMinWidth and compactMinHeight are the compact layout's floor: the
// tag, a five-cell title and a figure across, and three list rows above the
// rule, the status bar and the feedback line.
const (
	compactMinWidth  = 30
	compactMinHeight = 6
)

// compactChromeRows is the rule, the status bar and the feedback line under
// the compact task list.
const compactChromeRows = 3

// layoutModeFor is THE size rule. A terminal that has not reported a size yet
// (0x0, before the first WindowSizeMsg) is the normal layout: View shows
// "Initializing..." for it and nothing is refused.
func layoutModeFor(width, height int) layoutMode {
	switch {
	case width == 0 || height == 0:
		return layoutNormal
	case width >= minTermWidth && height >= minTermHeight:
		return layoutNormal
	case width >= compactMinWidth && height >= compactMinHeight:
		return layoutCompact
	}
	return layoutTooSmall
}

// layoutMode is layoutModeFor of the terminal's current size.
func (a *App) layoutMode() layoutMode { return layoutModeFor(a.width, a.height) }

// screenHeld reports whether a notice has replaced the screen: the terminal
// is below the compact floor, or an overlay is open in a terminal smaller
// than it needs (overlayDrawFor). While it is held the mouse is ignored,
// nothing is typed into what is hidden, and the progress tick idles.
func (a *App) screenHeld() bool {
	if a.layoutMode() == layoutTooSmall {
		return true
	}
	o := a.activeOverlay()
	return o != nil && a.overlayDrawFor(o) == drawHeld
}

// keyReachesComponents reports whether a key press is fed to the embedded
// components (text inputs, viewports) before handleKey decides on it. Not
// while the screen is held, except the Esc a kept overlay still answers
// (heldEscFor).
func (a *App) keyReachesComponents(msg tea.KeyPressMsg) bool {
	if !a.screenHeld() {
		return true
	}
	if a.layoutMode() != layoutCompact || msg.String() != keyEsc {
		return false
	}
	o := a.activeOverlay()
	return o != nil && a.heldEscFor(o) != heldEscOff
}

// refuseOverlay answers an action that would open the overlay called name.
// Where that overlay opens (overlayOpensHere) it does nothing and reports
// false. Where the terminal is smaller than the overlay needs, it disarms
// the chord, writes the refusal naming that size on the feedback line and
// reports true, and the caller opens nothing.
func (a *App) refuseOverlay(name string) bool {
	ok, w, h := a.overlayOpensHere(name)
	if ok {
		return false
	}
	a.disarmChord()
	a.setFeedbackWithSeverity(compactRefusal(w, h), severityWarning)
	return true
}

// menuItem is the buildMenuItems entry for chord, nil when it has none.
func (a *App) menuItem(chord string) *ActionMenuItem {
	items := a.buildMenuItems()
	for i := range items {
		if items[i].Chord == chord {
			return &items[i]
		}
	}
	return nil
}

// refusedForSize reports whether chord is an action the current size
// refuses, and refuses it: one whose overlay (ActionMenuItem.Opens) needs a
// larger terminal than this one.
func (a *App) refusedForSize(chord string) bool {
	if a.layoutMode() == layoutNormal {
		return false
	}
	item := a.menuItem(chord)
	return item != nil && item.Opens != "" && a.refuseOverlay(item.Opens)
}

// noticeView is a notice that replaces the screen, cut to the terminal: no
// line wider than it, no more lines than it has rows.
func (a *App) noticeView(lines ...string) tea.View {
	lines = lines[:min(len(lines), a.height)]
	for i := range lines {
		lines[i] = truncateWidth(lines[i], a.width, "")
	}
	return a.viewWithMode(strings.Join(lines, "\n"))
}

// tooSmallView is the notice below the compact floor. Two short lines, not
// one: in the narrow terminals it is shown in, the half that says what to do
// must not be cut off the right edge.
func (a *App) tooSmallView() tea.View {
	return a.noticeView(
		fmt.Sprintf("Terminal too small: %d×%d", a.width, a.height),
		fmt.Sprintf("Moombox needs at least %d×%d", compactMinWidth, compactMinHeight),
	)
}

// heldOverlayView covers an overlay kept open in a terminal smaller than its
// current state needs, and names that size. Its Esc line is heldEscFor, the
// rule the handleKey size guard delivers Esc by.
func (a *App) heldOverlayView(o *overlayEntry) tea.View {
	return a.noticeView(
		heldOverlayNotice(a.overlayNeed(o)),
		"",
		"Open: "+o.title,
		heldEscLine(a.heldEscFor(o)),
		"Ctrl+C quits.",
	)
}

// compactFrame memoises the compact screen as frameComposer does the panel
// frame: the status line under its inputs, and the whole frame under its.
type compactFrame struct {
	barKey compactBarKey
	bar    string

	valid   bool
	key     compactFrameKey
	content string
}

// compactBarKey is everything the compact status line is built from.
type compactBarKey struct {
	width    int
	summary  string
	selected int
	query    string
	status   statusBarKey
	update   bool
	restart  bool
	security bool
}

// compactFrameKey is everything the compact frame is built from. The task
// string is the task list's own memoised frame, so comparing it is a pointer
// check.
type compactFrameKey struct {
	task, bar     string
	width, height int
	fbMsg         string
	fbSev         feedbackSeverity
}

// compactStatusLine is the compact layout's one-line status bar: the job
// counts of the Tasks header on the left, with the batch selection and the
// active filter, and the warnings on the right: offline, the YouTube helper's,
// a disk warning, the cookie alerts, a pending update, a pending restart and
// the passwordless-access warning. The warnings are kept whole; the left
// half is what fits beside them (compactStatusLeft).
func (a *App) compactStatusLine() string {
	key := compactBarKey{
		width:    a.width,
		summary:  a.taskList.statusSummary,
		selected: a.taskList.SelectedCount(),
		query:    a.taskList.queryText,
		status:   a.statusBar.statusBarKey(),
		update:   a.updateAvailable != nil,
		restart:  a.restartPending,
		security: a.securityBannerText() != "",
	}
	if a.compact.bar != "" && a.compact.barKey == key {
		return a.compact.bar
	}

	var right []string
	if alerts := strings.TrimSpace(a.statusBar.alerts()); alerts != "" {
		right = append(right, alerts)
	}
	if key.security {
		right = append(right, statusBarRedStyle.Render("NO PW"))
	}
	if key.restart {
		right = append(right, statusBarYelStyle.Render("RESTART"))
	}
	if key.update {
		right = append(right, statusBarGrnStyle.Render("UPD"))
	}

	r := truncateWidth(strings.Join(right, " "), max(a.width-2, 0), "…")
	rw := ansi.StringWidth(r)
	room := a.width - 1 // the leading space
	if rw > 0 {
		room -= rw + 2 // a gap, and the trailing space
	}
	l := compactStatusLeft(key.selected, key.query, key.summary, max(room, 0))

	var sb strings.Builder
	sb.WriteByte(' ')
	sb.WriteString(l)
	used := 1 + ansi.StringWidth(l)
	if rw > 0 {
		writeSpaces(&sb, a.width-used-rw-1)
		sb.WriteString(r)
		sb.WriteByte(' ')
	} else {
		writeSpaces(&sb, a.width-used)
	}
	bar := statusBarBgStyle.MaxWidth(a.width).Render(sb.String())
	a.compact.barKey, a.compact.bar = key, bar
	return bar
}

// compactStatusLeft is the left half of the compact status line in room
// cells, built in order of what the operator acts on and never cut through
// a segment: the batch selection count first (the batch chords act on it),
// then the active filter (a long query is the one thing shortened), then as
// many of the per-status counts as fit, whole, with an ellipsis when some
// did not.
func compactStatusLeft(selected int, query, summary string, room int) string {
	var sb strings.Builder
	used := 0
	add := func(seg string) bool {
		w := ansi.StringWidth(seg)
		gap := 0
		if used > 0 {
			gap = 1
		}
		if w == 0 || used+gap+w > room {
			return false
		}
		if gap == 1 {
			sb.WriteByte(' ')
		}
		sb.WriteString(seg)
		used += gap + w
		return true
	}
	if selected > 0 {
		add(statusBarYelStyle.Render(fmt.Sprintf("%d sel", selected)))
	}
	if query != "" {
		gap := min(used, 1)
		// "/" and at least two cells of the query, or nothing.
		if avail := room - used - gap; avail >= 3 {
			add(DimStyle.Render(truncateWidth("/"+query, avail, "…")))
		}
	}
	if summary == "" {
		add(DimStyle.Render("No jobs"))
		return sb.String()
	}
	counts := strings.Split(summary, " ")
	for i, seg := range counts {
		// Keep a cell for the ellipsis unless this is the last count.
		need := ansi.StringWidth(seg) + min(used, 1)
		if i < len(counts)-1 {
			need += 2
		}
		if used+need > room {
			add(DimStyle.Render("…"))
			break
		}
		add(seg)
	}
	return sb.String()
}

// compactFeedbackRows lays the feedback line out for the compact layout. A
// line that fits is its one row. A longer one is wrapped at spaces, whether
// or not its writer asked for wrapping, and its rows climb from the bottom
// row over the status line, the rule and then the list, at most half the
// terminal (feedbackRowCap): a chord hint is the only list of the working
// keys there is in this layout, and a confirm names what it will delete
// (owner rulings PR-M1, R-D2), so neither may lose its tail to a cut. At the
// 30x6 floor that is three rows, and the three list rows stay.
//
// A line of " | " segments that each fit a row (a chord hint) is broken
// between segments, so no key is parted from its label.
func compactFeedbackRows(msg string, width, height int) []string {
	rows := compactFeedbackWrap(msg, width)
	if maxRows := feedbackRowCap(height); len(rows) > maxRows {
		rest := strings.Join(rows[maxRows-1:], " ")
		rows = append(rows[:maxRows-1], truncateWidth(rest, width, "…"))
	}
	return rows
}

// compactFeedbackFits reports whether compactFeedbackRows shows all of msg.
func compactFeedbackFits(msg string, width, height int) bool {
	return len(compactFeedbackWrap(msg, width)) <= feedbackRowCap(height)
}

// compactFeedbackWrap is compactFeedbackRows before the row cap.
func compactFeedbackWrap(msg string, width int) []string {
	if ansi.StringWidth(msg) <= width {
		return []string{msg}
	}
	const sep = " | "
	if segs := strings.Split(msg, sep); len(segs) > 1 {
		var rows []string
		line := ""
		for _, seg := range segs {
			switch {
			case ansi.StringWidth(seg) > width:
				rows, line = nil, ""
			case line == "":
				line = seg
				continue
			case ansi.StringWidth(line)+len(sep)+ansi.StringWidth(seg) <= width:
				line += sep + seg
				continue
			default:
				rows = append(rows, line)
				line = seg
				continue
			}
			break // a segment wider than a row: wrap at spaces instead
		}
		if line != "" {
			return append(rows, line)
		}
	}
	// wrapFeedback leaves room for the normal layout's indent; there is
	// none here.
	return wrapFeedback(msg, width+feedbackIndent, len(msg)+1)
}

// compactView draws the compact layout: the task list, a rule, the status
// line and the feedback line, which takes more rows while its message needs
// them. Exactly a.height rows of at most a.width cells.
func (a *App) compactView() tea.View {
	key := compactFrameKey{
		task:   a.taskList.View(),
		bar:    a.compactStatusLine(),
		width:  a.width,
		height: a.height,
		fbMsg:  a.feedback.msg,
		fbSev:  a.feedback.sev,
	}
	if a.compact.valid && a.compact.key == key {
		return a.viewWithMode(a.compact.content)
	}

	lines := append(strings.Split(key.task, "\n"),
		DimStyle.Render(strings.Repeat("─", a.width)),
		key.bar,
		fitBlock("", a.width, 1))
	if key.fbMsg != "" {
		style := lipgloss.NewStyle().Foreground(feedbackColor(key.fbMsg, key.fbSev))
		rows := compactFeedbackRows(key.fbMsg, a.width, a.height)
		rows = rows[:min(len(rows), len(lines))]
		top := len(lines) - len(rows)
		for i, row := range rows {
			lines[top+i] = fitBlock(style.Render(row), a.width, 1)
		}
	}
	content := strings.Join(lines, "\n")

	a.compact.valid, a.compact.key, a.compact.content = true, key, content
	return a.viewWithMode(content)
}

// handleCompactMouse is the mouse in the compact layout: the wheel moves
// through the list and a click on a row selects it, as in the Tasks panel.
// Nothing else is clickable.
func (a *App) handleCompactMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if dir := wheelDir(msg); dir != 0 {
		for range 3 {
			if dir < 0 {
				a.taskList.MoveUp()
			} else {
				a.taskList.MoveDown()
			}
		}
		a.updateSelectedJob()
		return a, nil
	}
	if isLeftClick(msg) {
		m := msg.Mouse()
		if a.taskRegion.Contains(m.X, m.Y) && a.taskList.SelectAtOffset(m.Y-a.taskRegion.Y) {
			if a.taskList.SelectedIsDivider() {
				a.taskList.ToggleArchive()
			} else {
				a.updateSelectedJob()
			}
		}
	}
	return a, nil
}
