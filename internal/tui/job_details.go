package tui

import (
	"fmt"
	"image/color"
	"math"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/jobstate"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

const labelWidth = 14

// JobDetailsModel renders details for a selected job.
type JobDetailsModel struct {
	job             *database.Job
	viewport        viewport.Model
	progress        progress.Model
	width, height   int
	focused         bool
	rows            []detailRow
	hideDescription bool

	// asides is the selected job's set-aside summary, pushed in by the App
	// rather than probed here: buildRows runs on every job update and every
	// resize, and the answer comes off the disk. Cleared by SetJob on a job
	// switch so a stale summary is never rendered under a new job.
	asides AsideSummary
	// gapFill is the selected job's archive-VOD gap-fill (owner decision
	// PR-R5), pushed by the App from its JobGapFill callback; nil for none.
	gapFill *GapFillView
	// setAsideArchives is the archives a Reinitialize of the selected job set
	// aside (owner ruling R2-W1b), pushed by the App from its
	// JobSetAsideArchives callback.
	setAsideArchives []SetAsideArchiveEntry
	// holds is the backlog scheduler's hold snapshot (AdmissionHoldsMsg),
	// which a Queued job's "Queue" line reads.
	holds jobstate.AdmissionHolds

	// Marquee for scrolling the title value when it overflows.
	marquee Marquee

	// Progress overlay: updated at 100ms by progress store,
	// without rebuilding all rows.
	progressOverlay *ProgressData

	// lastProgress / lastProgressSec are the gate SetProgress checks: the
	// pointer the last rebuild ran on, and the wall-clock second it ran in.
	// The progress store allocates a FRESH *ProgressData on every database
	// write, so an unchanged pointer means nothing about this job has moved;
	// the only rows that can still change are wall-clock-derived, and they
	// only need the second to be current.
	//
	// The invariant the gate rests on: whenever lastProgress == p, the last
	// call that got past the gate set progressOverlay = p, and the only other
	// writer of progressOverlay is SetJob's job-switch reset — which clears
	// lastProgress with it.
	lastProgress    *ProgressData
	lastProgressSec int64

	// Version display
	version    string
	updateInfo *UpdateStatusMsg

	// contentSeq increments in updateViewportContent — the single funnel for
	// every row change (SetJob, SetProgress, RefreshMarqueeFrame,
	// RefreshRelativeTimes, SetSize, ToggleDescription all end there).
	contentSeq uint64
	// renderCache / cacheKey memoise View(); bubbletea renders after every
	// message and most carry no change to this panel.
	renderCache string
	cacheKey    jobDetailsKey
}

type rowKind int

const (
	rowField rowKind = iota
	rowHeader
	rowSeparator
	rowProgressBar
)

type detailRow struct {
	kind  rowKind
	label string
	value string
	color color.Color
	link  string // OSC 8 hyperlink URL; empty means no hyperlink
}

// NewJobDetailsModel creates a new job details model.
func NewJobDetailsModel() *JobDetailsModel {
	vp := viewport.New(viewport.WithWidth(0), viewport.WithHeight(1))
	// Use helpViewportKeyMap so arrow keys work but letter keys (j/k/d/u/f/b)
	// don't conflict with app chord bindings. Mouse scroll is handled
	// explicitly in app.go handleMouse.
	vp.KeyMap = helpViewportKeyMap()
	vp.FillHeight = true

	pb := progress.New(progress.WithoutPercentage())
	pb.Full = '█'
	pb.Empty = '░'
	pb.EmptyColor = ColorGray

	return &JobDetailsModel{viewport: vp, progress: pb}
}

// blockWrapWidth is the width the Error and Description blocks wrap to: the
// whole content width, the one renderRow is handed. Those lines carry no label
// and render from column 0, so wrapping them to the value column (what they
// used to do) left a blank labelWidth-wide strip down the right edge — at an
// 80-column terminal a 42-column Details panel set its error text in 28.
func (m *JobDetailsModel) blockWrapWidth() int {
	return max(m.width-2, 1)
}

// titleValueWidth computes the available width for the title value column.
func (m *JobDetailsModel) titleValueWidth() int {
	valueW := max(m.width-2-labelWidth, 10)
	return valueW
}

// SetJob updates the displayed job.
func (m *JobDetailsModel) SetJob(job *database.Job) {
	prevID := ""
	prevTitle := ""
	if m.job != nil {
		prevID = m.job.ID
		prevTitle = m.job.Title
	}
	m.job = job
	newID := ""
	if job != nil {
		newID = job.ID
	}
	if newID != prevID {
		// The summary belongs to the job the cursor just left. The App pushes
		// the new one straight after this call; until then the panel says
		// nothing rather than something false.
		m.asides = AsideSummary{}
		m.gapFill = nil
		m.setAsideArchives = nil
	}

	// Transient view state (progress overlay, scroll position, marquee
	// phase) resets only on a genuine job switch. SetJob is also called as
	// a same-job re-sync whenever ANY job changes other than by a progress
	// tick (hasDisplayChange) — with
	// several active downloads, unconditional resets would blank the
	// overlay and snap the scrolling title back to position 0 constantly.
	if prevID != newID {
		m.progressOverlay = nil
		m.lastProgress = nil // rearm the SetProgress gate with the overlay
	}
	m.buildRows()
	m.updateViewportContent()
	if prevID != newID {
		m.viewport.GotoTop()
	}
	if job != nil {
		if prevID != newID || prevTitle != job.Title {
			m.marquee.Reset(displayTitle(job), m.titleValueWidth())
		}
	} else {
		m.marquee.Reset("", 0)
	}
}

// HasProgress reports whether a progress overlay is currently displayed.
// Used by the progress tick to clear a stale overlay (SetProgress(nil))
// after the store entry was deleted on a terminal status — SetJob no longer
// resets the overlay on same-job refreshes.
func (m *JobDetailsModel) HasProgress() bool {
	return m.progressOverlay != nil
}

// SetProgress updates the progress overlay from the progress store.
// Rebuilds rows so that segment counts, Duration, Starts In, and chat messages
// are recomputed from live data every tick (matches TS re-render behavior).
//
// Identical pointer in the same second = identical rows, so the rebuild is
// skipped. This does not slow anything down: the tick still runs at 8ms and
// every store write still rebuilds on arrival (a new pointer) — the ticks that
// carry no new data, most of them now that the tick is finer than the engine's
// report gate, simply cost nothing.
func (m *JobDetailsModel) SetProgress(p *ProgressData) {
	sec := time.Now().Unix()
	if p == m.lastProgress && sec == m.lastProgressSec {
		return
	}
	m.lastProgress = p
	m.lastProgressSec = sec

	m.progressOverlay = p
	yOffset := m.viewport.YOffset()
	m.buildRows()
	m.updateViewportContent()
	m.viewport.SetYOffset(yOffset)
}

// RefreshMarqueeFrame re-renders the viewport content so the Title row picks
// up the marquee's current offset. The frame is read at renderRow time (not
// stored in m.rows), so no row rebuild is needed — only the content
// re-render. Called from the 150ms marquee tick: without it, the frame baked
// into the viewport string only refreshed on the next SetProgress /
// RefreshRelativeTimes rebuild (500ms–1s), so the scrolling title visibly
// jumped 3–7 positions at a time instead of stepping once per tick (the task
// list marquee never had this problem — its delegate renders live per frame).
// No-op when nothing scrolls; preserves scroll like SetProgress.
func (m *JobDetailsModel) RefreshMarqueeFrame() {
	if m.job == nil || !m.marquee.NeedsScroll() {
		return
	}
	yOffset := m.viewport.YOffset()
	m.updateViewportContent()
	m.viewport.SetYOffset(yOffset)
}

// RefreshRelativeTimes rebuilds the detail rows so wall-clock-derived text
// (the "5m ago" relative suffixes on Created/Updated/DL Started) stays
// current for jobs the progress tick never rebuilds — terminal statuses
// have their progressStore entry deleted, so SetProgress skips them and the
// suffixes would otherwise freeze at whatever the last rebuild computed.
// Called at 1Hz from the app tick; preserves scroll like SetProgress.
func (m *JobDetailsModel) RefreshRelativeTimes() {
	if m.job == nil {
		return
	}
	yOffset := m.viewport.YOffset()
	m.buildRows()
	m.updateViewportContent()
	m.viewport.SetYOffset(yOffset)
}

// SetSize updates the panel dimensions.
func (m *JobDetailsModel) SetSize(w, h int) {
	prevW := m.width
	m.width = w
	m.height = h
	contentH := max(h-3, 1)
	m.viewport.SetWidth(w - 2)
	m.viewport.SetHeight(contentH)
	// A width change (focus change, terminal resize, or the initial
	// WindowSizeMsg arriving after jobs are already loaded) invalidates the
	// rows themselves, not just their rendering: buildRows wraps the Error
	// and Description blocks to the panel's width, so the wrap is baked into
	// the row values. cycleFocus gives each panel a different share of the
	// terminal, so this runs on every Tab press — and a re-render alone left
	// the old wrap standing until the next rebuild, which the SetProgress
	// gate defers for up to a second (and for a terminal job, whose
	// progress-store entry is deleted, until the 1Hz RefreshRelativeTimes).
	// SetContentLines keeps the scroll offset, clamping it to the new
	// content, so no explicit YOffset dance is needed here.
	widthChanged := prevW != w && m.job != nil
	if widthChanged {
		m.buildRows()
	}
	m.updateViewportContent()
	// Recalculate marquee width when the panel width changes.
	if widthChanged {
		m.marquee.Reset(displayTitle(m.job), m.titleValueWidth())
	}
}

// SetFocused sets the focus state.
func (m *JobDetailsModel) SetFocused(f bool) {
	m.focused = f
}

// ToggleDescription toggles the description section visibility.
func (m *JobDetailsModel) ToggleDescription() {
	m.hideDescription = !m.hideDescription
	m.buildRows()
	m.updateViewportContent()
}

// ScrollUp scrolls the detail view up by one line.
func (m *JobDetailsModel) ScrollUp() {
	m.viewport.ScrollUp(1)
}

// ScrollDown scrolls the detail view down by one line.
func (m *JobDetailsModel) ScrollDown() {
	m.viewport.ScrollDown(1)
}

// UpdateViewport passes a Bubble Tea message to the viewport for built-in
// key/mouse handling and returns any resulting command.
func (m *JobDetailsModel) UpdateViewport(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)
	return cmd
}

// updateViewportContent rebuilds the viewport's string content from m.rows.
func (m *JobDetailsModel) updateViewportContent() {
	m.contentSeq++
	contentW := max(m.width-2, 1)
	if m.job == nil {
		m.viewport.SetContent(DimStyle.Render("Select a job to view details"))
		return
	}
	var lines []string
	for _, r := range m.rows {
		lines = append(lines, m.renderRow(r, contentW))
	}
	m.viewport.SetContentLines(lines)
}

// AsideEntry is one restart's worth of set-aside recording as the TUI shows
// it. A deliberate re-declaration of internal/worker's Aside rather than an
// import: internal/tui imports no worker, web, routes or bgutils package, and
// cmd/moombox/tui_wiring.go is where the two shapes meet.
type AsideEntry struct {
	// Timestamp is RFC 3339, as the worker renders it.
	Timestamp string
	// Size is every byte of the restart, both halves of a DASH pair included.
	Size int64
	// HasResumeSidecar reports whether the recording's .resume.json survived.
	HasResumeSidecar bool
}

// MuxGapEntry is one staged recording a mux could not carry whole, as the
// TUI shows it: internal/worker's MuxGap re-declared, as AsideEntry is.
type MuxGapEntry struct {
	// Path is the staged recording.
	Path string
	// Reason is its record's account: the stretches left out of which file,
	// or why nothing could check the copy.
	Reason string
}

// UnusedRecordingEntry is a kept recording the archive was not made from, as
// the TUI shows it: internal/worker's UnusedRecording re-declared, as
// AsideEntry is.
type UnusedRecordingEntry struct {
	Name string
	Path string
	Size int64
}

// AsideSummary is one job's staging directory as the details panel reads it.
type AsideSummary struct {
	Asides          []AsideEntry
	KeptChatSidecar bool
	// MuxGaps is what keeps a Finished job's staging for a mux gap
	// (worker.ScanMuxGaps) — the only account of it once the job's in-memory
	// log is gone.
	MuxGaps []MuxGapEntry
	// UnusedRoot is the recording a Finished job's staging root still holds
	// that the archive was not made from (worker.ScanUnusedRoot, owner ruling
	// R-E1); nil when there is none.
	UnusedRoot *UnusedRecordingEntry
}

// sameAs reports whether two summaries would render identically, so SetAsides
// can skip a rebuild. The App calls SetAsides from updateSelectedJob, which
// also runs on every JobsUpdateMsg.
func (s AsideSummary) sameAs(other AsideSummary) bool {
	if s.KeptChatSidecar != other.KeptChatSidecar || len(s.Asides) != len(other.Asides) || len(s.MuxGaps) != len(other.MuxGaps) {
		return false
	}
	if (s.UnusedRoot == nil) != (other.UnusedRoot == nil) || (s.UnusedRoot != nil && *s.UnusedRoot != *other.UnusedRoot) {
		return false
	}
	for i := range s.Asides {
		if s.Asides[i] != other.Asides[i] {
			return false
		}
	}
	for i := range s.MuxGaps {
		if s.MuxGaps[i] != other.MuxGaps[i] {
			return false
		}
	}
	return true
}

// GapFillView is a job's archive-VOD gap-fill as the details panel reads it:
// internal/worker's GapFillState re-declared, as AsideEntry is, so the TUI
// does not import the worker. State is "fetching", "pending", "filled" or "kept".
type GapFillView struct {
	State  string `json:"state"`
	Spans  int    `json:"spans"`
	Done   int    `json:"done,omitempty"`  // fetched so far, while fetching
	Until  string `json:"until,omitempty"` // RFC 3339, while pending
	Reason string `json:"reason,omitempty"`
}

// SetAdmissionHolds stores the scheduler's hold snapshot and, when the job
// shown is Queued or parked in COOKIES?, rebuilds its rows so its Queue or
// Cookies line follows it.
func (m *JobDetailsModel) SetAdmissionHolds(h jobstate.AdmissionHolds) {
	m.holds = h
	if m.job != nil && (m.job.Status == database.StatusQueued || m.job.Status == database.StatusCookies) {
		m.buildRows()
		m.updateViewportContent()
	}
}

// SetGapFill gives the panel the selected job's gap-fill state. A no-op when
// nothing changed.
func (m *JobDetailsModel) SetGapFill(g *GapFillView) {
	if (g == nil && m.gapFill == nil) || (g != nil && m.gapFill != nil && *g == *m.gapFill) {
		return
	}
	m.gapFill = g
	m.buildRows()
	m.updateViewportContent()
}

// SetAsideArchiveEntry is one archive a Reinitialize of the job set aside, as
// the details panel reads it (worker.SetAsideArchive).
type SetAsideArchiveEntry struct {
	Name string
	// Path is where the file is, shown under its line: after a Reinitialize
	// the row names no file, and a kept one can sit in the directory of the
	// row's earlier output file rather than the one the job now resolves to.
	Path string
	Size int64
}

// SetSetAsideArchives gives the panel the archives a Reinitialize of the
// selected job set aside (owner ruling R2-W1b). A no-op when nothing changed.
func (m *JobDetailsModel) SetSetAsideArchives(list []SetAsideArchiveEntry) {
	if slices.Equal(list, m.setAsideArchives) {
		return
	}
	m.setAsideArchives = list
	m.buildRows()
	m.updateViewportContent()
}

// setAsideArchiveLine is the one line both details views show for an archive
// a Reinitialize set aside. The dashboard's copy is setAsideArchiveText in
// web/public/modules/utils.js.
func setAsideArchiveLine(name string, size int64) string {
	return fmt.Sprintf("%s (%s, kept, never replaced)", name, formatFileSize(size))
}

// liveEdgeLine is the details line for a live YouTube capture that recorded
// from the live edge (owner decision PR-R2), the dashboard's liveEdgeText
// (web/public/modules/utils.js): the stored reason and, once the finalize
// wrote it, where in the broadcast the recording joined. "" for a capture
// with no reason, and for one whose archive records from 0 after all.
func liveEdgeLine(j *database.Job) string {
	if j == nil || j.LiveEdgeReason == "" {
		return ""
	}
	if j.JoinOffsetSeconds == nil {
		return "Recorded from the live edge: " + j.LiveEdgeReason
	}
	if *j.JoinOffsetSeconds <= 0 {
		return ""
	}
	return "Recorded from the live edge: " + j.LiveEdgeReason + ", joined " + chapterClock(*j.JoinOffsetSeconds) + " in"
}

// gapFillLine is the details line for a job's gap-fill (owner decision
// PR-R5), the dashboard's gapFillText (web/tests/fixtures/
// gap-fill-line-parity.json checks the two): how many stretches are fetched
// while the capture records, then pending with its spans and deadline (local
// time) and why it still waits, then filled or kept and why.
func gapFillLine(g *GapFillView, now time.Time) string {
	if g == nil {
		return ""
	}
	n := fmt.Sprintf("%d spans", g.Spans)
	if g.Spans == 1 {
		n = "1 span"
	}
	switch g.State {
	case "fetching":
		if g.Spans == 0 {
			return ""
		}
		return fmt.Sprintf("Gap-fill: %d of %s fetched", g.Done, n)
	case "pending":
		line := "Gap-fill pending: " + n
		if _, err := time.Parse(time.RFC3339, g.Until); err == nil {
			line += ", until " + formatDateStrRelative(g.Until, now)
		}
		if g.Reason != "" {
			line += " (" + g.Reason + ")"
		}
		return line
	case "filled":
		if g.Reason != "" {
			return "Gap-fill: filled " + n + " — " + g.Reason
		}
		return "Gap-fill: filled " + n
	case "kept":
		if g.Reason != "" {
			return "Gap-fill: kept as recorded: " + g.Reason
		}
		return "Gap-fill: kept as recorded"
	}
	return ""
}

// SetAsides gives the panel the selected job's set-aside summary. A no-op when
// nothing changed.
func (m *JobDetailsModel) SetAsides(s AsideSummary) {
	if s.sameAs(m.asides) {
		return
	}
	m.asides = s
	m.buildRows()
	m.updateViewportContent()
}

func (m *JobDetailsModel) buildRows() {
	m.rows = nil
	j := m.job
	if j == nil {
		return
	}

	isTwitch := j.Platform == "twitch"
	isFinished := j.Status == database.StatusFinished
	status := string(j.Status)

	// === Basic Info (no header, matching TS) ===
	m.addField("Title", displayTitle(j))
	ch := displayText(j.ChannelName)
	if ch == "" {
		ch = "Unknown"
	}
	m.addField("Channel", ch)
	// Video ID: conditional label for Twitch (J12), fallback to ID (J14)
	vidIDLabel := "Video ID"
	if isTwitch {
		vidIDLabel = "Stream ID"
	}
	vidID := j.VideoID
	if vidID == "" {
		vidID = j.ID
	}
	m.addField(vidIDLabel, vidID)
	// URL only shown if present — and never an import placeholder's, which
	// names a video that does not exist (the dashboard hides it too).
	if j.URL != "" && !isImportPlaceholderID(j.VideoID) {
		m.addFieldLink("Stream URL", j.URL, j.URL) // the dashboard dialog's label
	}
	m.addFieldColor("Status", StatusLabel(status), StatusColor(status))
	// VOD/Live type indicator (matching Web UI)
	if j.IsVod {
		m.addField("Type", "VOD")
	} else {
		m.addField("Type", "Live")
	}
	// A late start and the gap-fill (owner decisions PR-R2, PR-R5), as the
	// dashboard's details dialog shows them.
	if line := liveEdgeLine(j); line != "" {
		m.addFieldColor("Start", line, ColorWarning)
	}
	if line := gapFillLine(m.gapFill, time.Now()); line != "" {
		m.addField("Gap-fill", line)
	}
	// The latency mode and the chat offset it suggests (owner ruling RV-19);
	// the TUI has no player, so this line is the whole of it here.
	if line := jobstate.LatencyLine(j); line != "" {
		m.addField("Latency", line)
	}
	if isTwitch {
		m.addFieldColor("Platform", "Twitch", ColorTwitch)
		if j.TwitchCategory != "" {
			m.addField("Category", j.TwitchCategory)
		}
		if j.TwitchQuality != "" {
			m.addField("Quality", j.TwitchQuality)
		}
	}

	// === Advanced Options (J2/J3) - separate section, not merged into Media ===
	hasAdvanced := false
	if !isTwitch {
		hasVideoItag := j.SelectedVideoItag != nil
		hasAudioItag := j.SelectedAudioItag != nil
		hasTimeRange := j.StartTime != nil || j.EndTime != nil
		hasAdvanced = hasVideoItag || hasAudioItag || hasTimeRange

		if hasAdvanced {
			m.rows = append(m.rows, detailRow{kind: rowSeparator})
			m.rows = append(m.rows, detailRow{kind: rowHeader, label: "Advanced Options"})

			if hasVideoItag {
				var label string
				if *j.SelectedVideoItag == -1 {
					label = "None (audio only)"
				} else {
					label = fmt.Sprintf("itag %d", *j.SelectedVideoItag)
				}
				m.addFieldColor("Video Format", label, ColorCookies) // magenta
			}
			if hasAudioItag {
				var label string
				if *j.SelectedAudioItag == -1 {
					label = "None (video only)"
				} else {
					label = fmt.Sprintf("itag %d", *j.SelectedAudioItag)
				}
				m.addFieldColor("Audio Format", label, ColorCookies)
			}
			if hasTimeRange {
				startStr := "0:00"
				if j.StartTime != nil {
					startStr = formatTimeSeconds(*j.StartTime)
				}
				endStr := "end"
				if j.EndTime != nil {
					endStr = formatTimeSeconds(*j.EndTime)
				}
				m.addFieldColor("Time Range", startStr+" - "+endStr, ColorCookies)
			}
		}
	}

	// === Parts section — multi-part outputs from quality/gap splits ===
	// Mirrors the Web UI's Parts rows: part number comes from SegmentIndex
	// (matching the " - partN" filenames), not the loop index — short-skipped
	// spans can leave holes in the numbering.
	if len(j.Segments) > 0 {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: fmt.Sprintf("Parts (%d)", len(j.Segments))})
		for _, seg := range j.Segments {
			val := seg.Quality
			if seg.DurationSeconds > 0 {
				val += " - " + utils.FormatDurationHuman(time.Duration(seg.DurationSeconds)*time.Second)
			}
			if seg.FileSize != nil && *seg.FileSize > 0 {
				val += " - " + formatFileSize(*seg.FileSize)
			}
			if seg.VideoWidth != nil && seg.VideoHeight != nil && *seg.VideoWidth > 0 && *seg.VideoHeight > 0 {
				val += fmt.Sprintf(" - %dx%d", *seg.VideoWidth, *seg.VideoHeight)
			}
			if seg.ChatFile != "" {
				val += " - chat"
			}
			m.rows = append(m.rows, detailRow{kind: rowField, label: fmt.Sprintf("Part %d", seg.SegmentIndex+1), value: val, color: ColorFinished})
		}
	}

	// === Trims section (J5/J16) ===
	if len(j.Trims) > 0 {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: fmt.Sprintf("Trims (%d)", len(j.Trims))})
		for _, tr := range j.Trims {
			// Time format: MM:SS (J5)
			label := formatTimeSeconds(tr.StartTime) + " - " + formatTimeSeconds(tr.EndTime)
			// Value: raw seconds (match TS Math.floor(trim.duration) + "s")
			val := fmt.Sprintf("%ds", int(tr.Duration))
			if tr.FileSize != nil && *tr.FileSize > 0 {
				val += ", " + formatFileSize(*tr.FileSize)
			} else {
				val += ", ?" // match TS: shows "?" for unknown file size
			}
			m.rows = append(m.rows, detailRow{kind: rowField, label: label, value: val, color: ColorFinished}) // cyan (J16)
		}
	}

	// === Progress section — shown for active states only, not for Error/Cancelled ===
	isActiveState := !isFinished && !j.IsTerminal()
	if isActiveState {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: "Progress"})

		// Get progress data from overlay (real-time) with fallback to job
		progress := j.Progress
		percent := j.Percent
		speed := j.Speed
		eta := j.ETA
		if p := m.progressOverlay; p != nil {
			if p.Progress != "" {
				progress = p.Progress
			}
			if p.Percent > 0 {
				percent = p.Percent
			}
			if p.Speed != "" {
				speed = p.Speed
			}
			if p.ETA != "" {
				eta = p.ETA
			}
		}

		// An Upcoming VOD with no wait up has no stream to wait for: it
		// reads "Awaiting processing", as the dashboard's row and dialog do
		// (jobstate.AwaitingProcessing, owner ruling R-D1).
		if j.Status == database.StatusUpcoming && !jobstate.IsWaitLine(progress) && jobstate.AwaitingProcessing(j) {
			progress = jobstate.AwaitingProcessingText
		}
		if progress != "" {
			m.addField("Progress", progress)
		}
		// A Queued row says why the scheduler is not admitting it — offline,
		// the disk gate, the YouTube rate limit, its retry backoff — or that
		// it waits its turn (owner ruling R-D3), in the dashboard's words
		// (utils.js queuedHoldText).
		if j.Status == database.StatusQueued {
			m.addField("Queue", m.holds.For(j, time.Now()).Text())
		}
		// A job parked on its credentials says how many automatic cookie
		// retries it has used, and when none is left (owner ruling R2-C1), in
		// the dashboard's words (utils.js cookieRetryText).
		if text := m.holds.CookieRetryFor(j, time.Now()).Text(); text != "" {
			m.addField("Cookies", text)
		}
		if percent > 0 {
			m.rows = append(m.rows, detailRow{
				kind:  rowProgressBar,
				value: status, // status string used for gradient mapping
				color: StatusColor(status),
			})
		}
		if speed != "" {
			m.addField("Speed", speed)
		}
		if eta != "" {
			m.addField("ETA", eta)
		}

		// Segment rows during active download (J8) - use progressOverlay for real-time counts
		m.addSegmentRowsWithOverlay(j)

		// Chat status with color coding (J7) - always shown (not gated by hasProgress)
		// Combined line: "status (X messages)" matching Web UI
		chatStatus, totalChatMsgs := m.effectiveChat(j)
		if chatStatus != "" {
			m.addFieldColor("Chat", chatRowValue(chatStatus, totalChatMsgs), m.chatStatusColor(chatStatus))
		}
	}

	// === Media section ===
	hasVideo := j.VideoWidth != nil && *j.VideoWidth > 0
	hasHeight := j.VideoHeight != nil && *j.VideoHeight > 0
	hasSegs := (j.LastVideoSeq != nil && *j.LastVideoSeq > 0) || (j.LastAudioSeq != nil && *j.LastAudioSeq > 0)
	hasChat := j.TotalChatMessages != nil && *j.TotalChatMessages > 0
	hasFileSize := j.FileSize != nil && *j.FileSize > 0
	hasFps := j.VideoFps != nil && *j.VideoFps > 0
	hasGaps := len(j.Gaps) > 0
	// A capture that did not complete, on a job that is no longer running. The
	// Progress section above owns the Chat row while a job is active, and it is
	// gated on isActiveState — so before this the TUI said NOTHING about a chat
	// that stopped short, while the Web details badge said "incomplete". Only
	// that one verdict reaches here: every other terminal job keeps exactly the
	// rows it had.
	terminalChatStatus, terminalChatCount := m.effectiveChat(j)
	chatIncomplete := !isActiveState && terminalChatStatus == database.ChatIncomplete
	// A Finished archive with no audio stream although the stream advertised
	// sound (the finalize's missing-audio guard, jobs.missing_audio).
	missingAudio := isFinished && j.MissingAudio
	hasMediaContent := (hasVideo && hasHeight) || hasFps || hasFileSize || (isFinished && (hasSegs || hasChat || hasGaps)) || chatIncomplete || missingAudio
	if hasMediaContent {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: "Media"})

		if hasVideo && hasHeight {
			m.addField("Resolution", fmt.Sprintf("%dx%d", *j.VideoWidth, *j.VideoHeight))
		}
		if j.VideoFps != nil && *j.VideoFps > 0 {
			m.addField("FPS", fmt.Sprintf("%d", *j.VideoFps))
		}
		if hasFileSize {
			m.addField("File Size", formatFileSize(*j.FileSize))
		}

		// Segment counters (only for finished jobs - active show in Progress)
		if isFinished {
			m.addSegmentRows(j)
		}

		if chatIncomplete {
			m.addFieldColor("Chat", chatRowValue(terminalChatStatus, terminalChatCount), ColorWarning)
		}
		if missingAudio {
			m.addFieldColor("Audio", MissingAudioText, ColorWarning)
		}
	}

	// === Parse timestamps once for reuse in Timestamps and Duration sections ===
	now := time.Now()
	var parsedStreamStart, parsedCreatedAt, parsedUpdatedAt time.Time
	if j.StreamStartTime != "" {
		parsedStreamStart, _ = time.Parse(time.RFC3339, j.StreamStartTime)
	}
	if j.CreatedAt != "" {
		parsedCreatedAt, _ = time.Parse(time.RFC3339, j.CreatedAt)
	}
	if j.UpdatedAt != "" {
		parsedUpdatedAt, _ = time.Parse(time.RFC3339, j.UpdatedAt)
	}

	// === Timestamps (J11 - human-readable with relative suffix, J13 - Scheduled label) — BEFORE Duration to match TS ===
	m.rows = append(m.rows, detailRow{kind: rowSeparator})
	m.rows = append(m.rows, detailRow{kind: rowHeader, label: "Timestamps"})
	if j.CreatedAt != "" {
		m.addField("Created", formatDateStrRelative(j.CreatedAt, now))
	}
	if j.DownloadStartedAt != "" {
		m.addField("DL Started", formatDateStrRelative(j.DownloadStartedAt, now))
	}
	if j.UpdatedAt != "" {
		m.addField("Updated", formatDateStrRelative(j.UpdatedAt, now))
	}
	if j.StreamStartTime != "" {
		// Show "Scheduled" if upcoming and future (J13)
		label := "Stream Start"
		if j.Status == database.StatusUpcoming && !parsedStreamStart.IsZero() && parsedStreamStart.After(now) {
			label = "Scheduled"
		}
		m.addField(label, formatDateStrRelative(j.StreamStartTime, now))
	}
	if j.StreamEndTime != "" {
		m.addField("Stream End", formatDateStrRelative(j.StreamEndTime, now))
	}
	if j.LengthSeconds != nil && *j.LengthSeconds > 0 {
		m.addField("Video Length", formatDuration(time.Duration(*j.LengthSeconds)*time.Second))
	}

	// === Duration section (J1 - AFTER Timestamps, matching TS) ===
	switch {
	case j.Status == database.StatusLive || j.Status == database.StatusDownloading || j.Status == database.StatusMuxing:
		// Active: show elapsed duration. StatusQueued is deliberately absent —
		// a job waiting for an archive slot has no elapsed recording time.
		startMs := parsedStreamStart
		if startMs.IsZero() {
			startMs = parsedCreatedAt
		}
		if !startMs.IsZero() {
			elapsed := now.Sub(startMs)
			m.addFieldColor("Duration", formatDuration(elapsed), ColorGreen)
		}
	case isFinished:
		// Finished: show "Job Time" only if no lengthSeconds
		if j.LengthSeconds == nil || *j.LengthSeconds <= 0 {
			if !parsedCreatedAt.IsZero() && !parsedUpdatedAt.IsZero() {
				m.addField("Job Time", formatDuration(parsedUpdatedAt.Sub(parsedCreatedAt)))
			}
		}
	case j.Status == database.StatusUpcoming && !parsedStreamStart.IsZero():
		// Upcoming: countdown (J13)
		if parsedStreamStart.After(now) {
			m.addFieldColor("Starts In", formatDuration(parsedStreamStart.Sub(now)), ColorUpcoming)
		}
	}

	// === Error (J6 - word wrapping) ===
	if j.Error != "" {
		// A membership park is not a broken video and not a dead session: the
		// cookies are alive, the account simply lacks the membership, and this
		// job deliberately will not resume on its own until a DIFFERENT account
		// is supplied. Heading it "Error" in red buried that distinction — the
		// text below already names the remedy, so let the heading agree with it.
		header, color := "Error", ColorError
		if j.Status == database.StatusCookies && j.ParkReason == database.ParkReasonMembership {
			header, color = "Not a Member", ColorCookies
		}
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: header})
		for _, line := range wrapText(j.Error, m.blockWrapWidth()) {
			m.rows = append(m.rows, detailRow{kind: rowField, value: line, color: color})
		}
	}

	// === Automatic action pending (owner ruling R-D2) ===
	// An Error row the Twitch monitor will act on by itself — a mux once the
	// broadcast is confirmed over, a retry when it is live again — says so,
	// so the operator does not race it with Reinitialize (whose A I I confirm
	// names what it would cancel) or wait on nothing. The dashboard's job
	// row and details show the same sentence (utils.js pendingAutoActionText).
	if a := jobstate.PendingAutoAction(j); a != jobstate.AutoActionNone {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: "Automatic"})
		for _, line := range wrapText(a.Text(), m.blockWrapWidth()) {
			m.rows = append(m.rows, detailRow{kind: rowField, value: line, color: ColorCyan})
		}
	}

	// === Filename (J15 - truncate, gate on Filename to match TS; labelled as
	// the dashboard dialog labels it) ===
	if j.Filename != "" {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		// Build file:/// hyperlink from the full path (OutputFile) or OutputDirectory+Filename.
		fileLink := ""
		if fullPath := j.OutputFile; fullPath != "" {
			fileLink = (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(fullPath)}).String()
		} else if j.OutputDirectory != "" {
			fullPath = filepath.Join(j.OutputDirectory, j.Filename)
			fileLink = (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(fullPath)}).String()
		}
		m.addFieldLink("Filename", j.Filename, fileLink)
	}

	// === Set-aside Recordings ===
	// Footage the engine preserved when it could not resume a recording
	// mid-stream (engine.StagedRestartSuffix). It overlaps the archive from
	// sequence 0, so it is never merged in — recovery muxes each restart into
	// its own file beside the archive (the A S chord, POST
	// /api/jobs/{id}/recover-asides). Only rendered when there is something to
	// recover: a kept chat capture on its own is not.
	if n := len(m.asides.Asides); n > 0 {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: fmt.Sprintf("Set-aside Recordings (%d)", n)})
		now := time.Now()
		for i, a := range m.asides.Asides {
			when := "unknown time"
			if a.Timestamp != "" {
				when = formatDateStrRelative(a.Timestamp, now)
			}
			sidecar := "no resume sidecar"
			if a.HasResumeSidecar {
				sidecar = "resume sidecar"
			}
			m.addField(fmt.Sprintf("Recording %d", i+1),
				fmt.Sprintf("%s - %s - %s", when, formatFileSize(a.Size), sidecar))
		}
		chat := "none"
		if m.asides.KeptChatSidecar {
			chat = "kept in staging"
		}
		m.addField("Chat Capture", chat)
	}

	// === Set-aside Archives ===
	// The files set aside for this job: the single-file archive a
	// Reinitialize renamed aside, and a file a finalize found at the name
	// it writes (worker.ScanSetAsideArchives, owner ruling R2-W1b). Moombox never
	// replaces or deletes them and Files does not offer them while the job
	// exists, so this is where the operator learns their names. Nothing to
	// recover: each is a whole file. The path is beneath each line, dimmed and
	// broken by width alone, as the Kept Recording block shows its path (the
	// dashboard carries it as the line's tooltip).
	if n := len(m.setAsideArchives); n > 0 {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: fmt.Sprintf("Set-aside Archives (%d)", n)})
		for _, a := range m.setAsideArchives {
			for _, line := range breakWidth(setAsideArchiveLine(a.Name, a.Size), m.blockWrapWidth()) {
				m.rows = append(m.rows, detailRow{kind: rowField, value: line})
			}
			if a.Path != "" {
				for _, line := range breakWidth(a.Path, m.blockWrapWidth()) {
					m.rows = append(m.rows, detailRow{kind: rowField, value: line, color: ColorGray})
				}
			}
		}
	}

	// === Kept for a Mux Gap ===
	// A staged recording a mux could not carry whole — a damaged fragment's
	// unreadable bytes left out of a repaired copy, or a copy nothing could
	// check against the recording's own fragments — keeps the staging dir,
	// with no age rule (worker.ScanMuxGaps). The job's log said why, and is
	// gone after a restart; this is what says so then. The reason is long —
	// byte and time ranges, the file it was muxed into — so it is wrapped
	// under its recording's name rather than truncated beside it.
	if n := len(m.asides.MuxGaps); n > 0 {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: fmt.Sprintf("Kept for a Mux Gap (%d)", n)})
		for i, g := range m.asides.MuxGaps {
			m.addField(fmt.Sprintf("Recording %d", i+1), filepath.Base(g.Path))
			for _, line := range wrapText(g.Reason, m.blockWrapWidth()) {
				m.rows = append(m.rows, detailRow{kind: rowField, value: line})
			}
		}
	}

	// === Kept Recording ===
	// A recording the staging root still holds that the archive was not made
	// from (worker.ScanUnusedRoot, owner ruling R-E1): the from-the-start
	// download beside a job that finalized as parts, or a second recording
	// beside the one a single-file finalize muxed. It keeps the staging dir
	// with no age rule and can be the longer copy. The same line the
	// dashboard's dialog shows, with the path beneath it: dimmed as the
	// dashboard dims it, and broken by width alone (breakWidth), because a
	// path wrapped at its spaces no longer reads as the path on disk.
	if u := m.asides.UnusedRoot; u != nil {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: "Kept Recording"})
		for _, line := range wrapText(unusedRecordingLine(u.Name, u.Size), m.blockWrapWidth()) {
			m.rows = append(m.rows, detailRow{kind: rowField, value: line})
		}
		for _, line := range breakWidth(u.Path, m.blockWrapWidth()) {
			m.rows = append(m.rows, detailRow{kind: rowField, value: line, color: ColorGray})
		}
	}

	// === Description ===
	if j.Description != "" && !m.hideDescription {
		m.rows = append(m.rows, detailRow{kind: rowSeparator})
		m.rows = append(m.rows, detailRow{kind: rowHeader, label: "Description"})
		for _, line := range wrapText(j.Description, m.blockWrapWidth()) {
			m.rows = append(m.rows, detailRow{kind: rowField, value: line})
		}
	}
}

// addSegmentRowsWithOverlay adds segment rows using progressOverlay for real-time counts.
// Used during active download in Progress section (J8).
func (m *JobDetailsModel) addSegmentRowsWithOverlay(j *database.Job) {
	p := m.progressOverlay

	// Use overlay values with fallback to job (match TS pd?.field ?? job.field)
	lastVideoSeq := j.LastVideoSeq
	lastAudioSeq := j.LastAudioSeq
	totalVideoSeq := j.TotalVideoSeq
	totalAudioSeq := j.TotalAudioSeq
	if p != nil {
		if p.LastVideoSeq != nil {
			lastVideoSeq = p.LastVideoSeq
		}
		if p.LastAudioSeq != nil {
			lastAudioSeq = p.LastAudioSeq
		}
		if p.TotalVideoSeq != nil {
			totalVideoSeq = p.TotalVideoSeq
		}
		if p.TotalAudioSeq != nil {
			totalAudioSeq = p.TotalAudioSeq
		}
	}

	m.addSegmentRowsCommon(j, lastVideoSeq, lastAudioSeq, totalVideoSeq, totalAudioSeq, false)
}

// addSegmentRows adds segment counter rows from job data only (for finished jobs in Media section).
func (m *JobDetailsModel) addSegmentRows(j *database.Job) {
	m.addSegmentRowsCommon(j, j.LastVideoSeq, j.LastAudioSeq, j.TotalVideoSeq, j.TotalAudioSeq, true)
}

// addSegmentRowsCommon renders segment counters and gap info. If showChat is true,
// also shows chat message count (used for finished jobs in Media section).
func (m *JobDetailsModel) addSegmentRowsCommon(j *database.Job, lastVideoSeq, lastAudioSeq, totalVideoSeq, totalAudioSeq *int, showChat bool) {
	isTwitch := j.Platform == "twitch"

	// Combined inline segment display: "V: x/y | A: x/y" (matching Web UI)
	if lastVideoSeq != nil {
		vStr := fmt.Sprintf("%d", *lastVideoSeq)
		if totalVideoSeq != nil && *totalVideoSeq > 0 {
			vStr += fmt.Sprintf("/%d", *totalVideoSeq)
		}
		if isTwitch {
			m.addField("Segments", vStr)
		} else {
			aStr := ""
			if lastAudioSeq != nil {
				aStr = fmt.Sprintf("%d", *lastAudioSeq)
				if totalAudioSeq != nil && *totalAudioSeq > 0 {
					aStr += fmt.Sprintf("/%d", *totalAudioSeq)
				}
			}
			if aStr != "" {
				m.addField("Segments", fmt.Sprintf("V: %s | A: %s", vStr, aStr))
			} else {
				m.addField("Segments", fmt.Sprintf("V: %s", vStr))
			}
		}
	}

	// Chat message count (in Media section for finished jobs)
	if showChat && j.TotalChatMessages != nil && *j.TotalChatMessages > 0 {
		m.addField("Chat Msgs", fmt.Sprintf("%d", *j.TotalChatMessages))
	}

	// Gaps with detail breakdown (J4)
	if len(j.Gaps) > 0 {
		videoGaps := 0
		audioGaps := 0
		for _, g := range j.Gaps {
			switch g.Stream {
			case "video":
				videoGaps++
			case "audio":
				audioGaps++
			}
		}
		var detail string
		var parts []string
		if videoGaps > 0 {
			parts = append(parts, fmt.Sprintf("video: %d", videoGaps))
		}
		if audioGaps > 0 {
			parts = append(parts, fmt.Sprintf("audio: %d", audioGaps))
		}
		if len(parts) > 0 {
			detail = " (" + strings.Join(parts, ", ") + ")"
		}
		m.addFieldColor("Gaps", fmt.Sprintf("%d segments%s", len(j.Gaps), detail), ColorWarning)
	}
}

// effectiveChat returns the chat status and message count the details panel
// shows: the live progress overlay's values where it has them, else the job
// row's. One reader for the active Progress row and the terminal verdict row
// alike, so the two can never disagree about which source won.
func (m *JobDetailsModel) effectiveChat(j *database.Job) (database.ChatStatus, *int) {
	status := j.ChatStatus
	count := j.TotalChatMessages
	if p := m.progressOverlay; p != nil {
		if p.ChatStatus != database.ChatNone {
			status = p.ChatStatus
		}
		if p.TotalChatMessages != nil {
			count = p.TotalChatMessages
		}
	}
	return status, count
}

// chatRowValue renders the Chat row's text — the status, then the count beside
// it, matching the Web details badge and the "(N messages)" text after it.
func chatRowValue(status database.ChatStatus, count *int) string {
	if count != nil && *count > 0 {
		return fmt.Sprintf("%s (%d messages)", status, *count)
	}
	return string(status)
}

// chatStatusColor returns appropriate color for chat status (J7): one arm per
// database.ChatStatus value, the same set the dashboard's utils.js
// CHAT_STATUS_VARIANTS (chatStatusVariant) colours. "incomplete" is Warning rather than error — the capture stopped, the archive
// that did land is intact — and is its own arm: the substring match this
// replaced had to test it before "complete", which it contains. Pending,
// unavailable and anything unrecognised are gray, as before.
func (m *JobDetailsModel) chatStatusColor(status database.ChatStatus) color.Color {
	switch status {
	case database.ChatIncomplete:
		return ColorWarning
	case database.ChatDownloading:
		return ColorGreen
	case database.ChatFinished:
		return ColorFinished // cyan
	}
	return ColorGray
}

func (m *JobDetailsModel) addField(label, value string) {
	m.rows = append(m.rows, detailRow{kind: rowField, label: label, value: value})
}

func (m *JobDetailsModel) addFieldColor(label, value string, c color.Color) {
	m.rows = append(m.rows, detailRow{kind: rowField, label: label, value: value, color: c})
}

func (m *JobDetailsModel) addFieldLink(label, value, link string) {
	m.rows = append(m.rows, detailRow{kind: rowField, label: label, value: value, link: link})
}

// jobDetailsKey is every input JobDetailsModel.View() reads.
//
// sec is insurance, not a live dependency: unlike the task list's header,
// this panel renders no wall-clock text of its own — the relative suffixes
// ("5m ago") are baked into the viewport lines by buildRows, so contentSeq
// already carries them. Spec §5 puts the second in every panel's key, and it
// is what makes a frame here free to change once a second whatever a future
// renderer starts reading the clock for. The cost is one full render per
// second on an otherwise idle panel.
//
// status is defensive in the same way: every production path that changes a
// job's status replaces the *database.Job pointer and rebuilds the rows, so
// job and contentSeq cover it — the field is here to catch a future in-place
// mutation, and TestJobDetailsCacheFollowsAnInPlaceStatusChange pins it.
type jobDetailsKey struct {
	contentSeq uint64
	sec        int64
	width      int
	height     int
	focused    bool
	hideDesc   bool
	job        *database.Job
	status     database.JobStatus
	version    string
	update     *UpdateStatusMsg
	yOffset    int
	totalLines int
	vpHeight   int
}

func (m *JobDetailsModel) jobDetailsKey() jobDetailsKey {
	var status database.JobStatus
	if m.job != nil {
		status = m.job.Status
	}
	return jobDetailsKey{
		contentSeq: m.contentSeq,
		sec:        time.Now().Unix(),
		width:      m.width,
		height:     m.height,
		focused:    m.focused,
		hideDesc:   m.hideDescription,
		job:        m.job,
		status:     status,
		version:    m.version,
		update:     m.updateInfo,
		yOffset:    m.viewport.YOffset(),
		totalLines: m.viewport.TotalLineCount(),
		vpHeight:   m.viewport.Height(),
	}
}

// View renders the job details panel.
func (m *JobDetailsModel) View() string {
	if k := m.jobDetailsKey(); m.renderCache != "" && k == m.cacheKey {
		return m.renderCache
	}
	contentW := max(m.width-2, 1)

	// Title and border color: status-colored when focused + job selected (match TS)
	titleColor := ColorCyan
	borderColor := ColorGray
	if m.focused {
		borderColor = ColorCyan
		if m.job != nil {
			sc := StatusColor(string(m.job.Status))
			titleColor = sc
			borderColor = sc
		}
	}

	titleStyle := lipgloss.NewStyle().Bold(true).Foreground(titleColor)
	var header string
	if m.job != nil {
		header = titleStyle.Render("Details")
		if m.hideDescription {
			header += " " + DimStyle.Render("[filtered]")
		}
		// Scroll percentage indicator (match TS [XX%])
		// Only append if it fits within contentW to prevent header wrapping
		if m.viewport.TotalLineCount() > m.viewport.Height() {
			pct := int(math.Round(m.viewport.ScrollPercent() * 100))
			suffix := " " + DimStyle.Render(fmt.Sprintf("[%d%%]", pct))
			if lipgloss.Width(header)+lipgloss.Width(suffix) <= contentW {
				header += suffix
			}
		}
	} else {
		header = titleStyle.Render("Details") + DimStyle.Render(" (no job selected)")
	}

	// Version indicator (right-aligned in header)
	if m.version != "" {
		versionText := "v" + m.version
		if m.updateInfo != nil {
			updateStyle := lipgloss.NewStyle().Foreground(ColorGreen).Bold(true)
			versionText = updateStyle.Render("v" + m.version + " ⬆ Update!")
		} else {
			versionText = DimStyle.Render(versionText)
		}
		headerW := lipgloss.Width(header)
		versionW := lipgloss.Width(versionText)
		gap := contentW - headerW - versionW
		if gap > 0 {
			header += strings.Repeat(" ", gap) + versionText
		}
	}

	content := header + "\n" + m.viewport.View()

	style := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(borderColor)

	out := style.Width(m.width).Height(m.height).Render(content)
	m.renderCache = out
	m.cacheKey = m.jobDetailsKey()
	return out
}

func (m *JobDetailsModel) renderRow(r detailRow, maxW int) string {
	switch r.kind {
	case rowHeader:
		return HeaderStyle.Render(r.label)

	case rowSeparator:
		// Cap separator at 40 chars (match TS Math.min(contentWidth, 40))
		sepW := min(maxW, 40)
		return SeparatorStyle.Render(strings.Repeat("─", sepW))

	case rowProgressBar:
		// Use progress overlay percent if available (J9: 1 decimal)
		percent := m.job.Percent
		if m.progressOverlay != nil && m.progressOverlay.Percent > 0 {
			percent = m.progressOverlay.Percent
		}
		pctLabel := fmt.Sprintf(" %.1f%%", percent)
		barW := min(maxW-labelWidth-ansi.StringWidth(pctLabel), 30)
		if barW < 5 {
			// Narrow fallback: plain text percentage
			label := padRight("", labelWidth)
			return label + lipgloss.NewStyle().Foreground(r.color).Render(strings.TrimSpace(pctLabel))
		}
		m.progress.SetWidth(barW)
		// Gradient: blend from the previous phase's color into the current status color
		colorA, colorB := progressGradient(r.value)
		progress.WithColors(colorA, colorB)(&m.progress)
		label := padRight("", labelWidth)
		return label + m.progress.ViewAs(percent/100) + lipgloss.NewStyle().Foreground(r.color).Render(pctLabel)

	case rowField:
		if r.label == "" {
			// Description/error line (no label)
			if r.color != nil {
				return lipgloss.NewStyle().Foreground(r.color).Render(r.value)
			}
			return r.value
		}
		// Label without colon (match TS padEnd(14) with no colon)
		label := lipgloss.NewStyle().Foreground(ColorGray).Render(
			padRight(r.label, labelWidth),
		)
		// Truncate value to fit available width
		valueW := max(maxW-labelWidth, 10)
		val := r.value
		if r.label == "Title" && m.marquee.NeedsScroll() {
			val = m.marquee.View()
		} else {
			val = truncateString(val, valueW)
		}
		valStyle := lipgloss.NewStyle()
		if r.color != nil {
			valStyle = valStyle.Foreground(r.color)
		}
		if r.link != "" {
			valStyle = valStyle.Hyperlink(r.link)
		}
		if r.color != nil || r.link != "" {
			val = valStyle.Render(val)
		}
		return label + val
	}
	return ""
}

// progressGradient returns gradient start/end colors for a progress bar based on job status.
// The bar blends from the previous phase color into the current status color.
func progressGradient(status string) (color.Color, color.Color) {
	switch status {
	case "Downloading", "Live":
		return ColorUpcoming, ColorDownloading
	case "Muxing":
		return ColorDownloading, ColorMuxing
	default:
		c := StatusColor(status)
		return c, c
	}
}

func padRight(s string, w int) string {
	sw := ansi.StringWidth(s)
	if sw >= w {
		return s
	}
	return s + strings.Repeat(" ", w-sw)
}

// formatDuration formats a duration with spaces like TypeScript (J10).
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSeconds := int(math.Floor(d.Seconds()))
	hours := totalSeconds / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60

	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	if minutes > 0 {
		return fmt.Sprintf("%dm %ds", minutes, seconds)
	}
	return fmt.Sprintf("%ds", seconds)
}

// formatTimeSeconds formats seconds as M:SS or H:MM:SS for trim/time ranges (J5).
func formatTimeSeconds(seconds float64) string {
	total := int(math.Floor(seconds))
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// formatDateStrRelative formats a date with a relative suffix, e.g. "2025-01-02 15:04:05 (2h ago)".
func formatDateStrRelative(dateStr string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, dateStr)
	if err != nil {
		return dateStr
	}
	abs := t.Local().Format("2006-01-02 15:04:05")
	d := now.Sub(t)
	if d < 0 {
		d = -d
		return abs + " (in " + formatRelativeDuration(d) + ")"
	}
	if d < time.Second {
		return abs + " (just now)"
	}
	return abs + " (" + formatRelativeDuration(d) + " ago)"
}

func formatRelativeDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		h := int(d.Hours())
		m := int(d.Minutes()) % 60
		if m > 0 {
			return fmt.Sprintf("%dh %dm", h, m)
		}
		return fmt.Sprintf("%dh", h)
	default:
		days := int(d.Hours()) / 24
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
}

var formatFileSize = utils.FormatFileSize

// breakWidth cuts s into lines no wider than maxW, in whole graphemes and at
// nothing else: every character of s, spaces included, is in exactly one
// line, so the lines joined with nothing between them are s again. For a
// file path, where wrapText's break at a space (and its collapse of a run of
// them) would show a path that is not the one on disk.
func breakWidth(s string, maxW int) []string {
	if maxW <= 0 || s == "" {
		return []string{s}
	}
	var lines []string
	for ansi.StringWidth(s) > maxW {
		prefix := truncateWidth(s, maxW, "")
		if prefix == "" {
			// The first grapheme is wider than maxW on its own.
			prefix = truncateWidth(s, 2, "")
		}
		if prefix == "" || !strings.HasPrefix(s, prefix) {
			// Not a clean prefix (never for plain text): emit the rest as
			// one line rather than loop.
			prefix = s
		}
		lines = append(lines, prefix)
		s = s[len(prefix):]
	}
	if s != "" {
		lines = append(lines, s)
	}
	return lines
}

func wrapText(text string, maxW int) []string {
	if maxW <= 0 {
		return []string{text}
	}
	var lines []string
	for paragraph := range strings.SplitSeq(text, "\n") {
		if paragraph == "" {
			lines = append(lines, "")
			continue
		}
		words := strings.Fields(paragraph)
		var line string
		for _, word := range words {
			// Split very long words that exceed maxW (match TS char-level
			// break), in whole graphemes measured the way the renderer
			// measures them.
			for ansi.StringWidth(word) > maxW {
				prefix := truncateWidth(word, maxW, "")
				if prefix == "" {
					// The first grapheme is wider than maxW on its own (a
					// wide one at maxW 1): take it whole rather than loop.
					prefix = truncateWidth(word, 2, "")
				}
				if prefix == "" || !strings.HasPrefix(word, prefix) {
					// Not a clean prefix of the word (never for plain text):
					// emit the rest as one line rather than loop.
					prefix = word
				}
				if line != "" {
					lines = append(lines, line)
					line = ""
				}
				lines = append(lines, prefix)
				word = word[len(prefix):]
			}
			if word == "" {
				continue
			}
			if line == "" {
				line = word
			} else if ansi.StringWidth(line+" "+word) <= maxW {
				line += " " + word
			} else {
				lines = append(lines, line)
				line = word
			}
		}
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// unusedRecordingLine is the one line both details views show for a kept
// recording the archive was not made from (owner ruling R-E1). The
// dashboard's copy is unusedRecordingText in web/public/modules/utils.js.
func unusedRecordingLine(name string, size int64) string {
	return fmt.Sprintf("Kept recording not in the archive: %s (%s)", name, formatFileSize(size))
}

// MissingAudioText is the details line of a Finished job whose archive has
// no audio stream although the stream advertised sound (jobs.missing_audio);
// the dashboard's badge says the same.
const MissingAudioText = "none in the archive, though the stream advertised sound"
