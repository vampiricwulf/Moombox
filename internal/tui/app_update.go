package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/database"
)

// maxOverlayReasonRunes caps an error string appended to an overlay's warning
// row. The FFmpeg overlay is already 20 rows at minTermHeight, so an uncapped
// reason (a save error naming a 300-character path) grew it to 25 and pushed
// the dismissal hint off the frame. 80 runes is roughly one wrapped line at
// minTermWidth; the untruncated text is in moombox.log.
const maxOverlayReasonRunes = 80

// Update implements tea.Model. It runs update and then hands Bubble Tea the
// commands update queued for the details panel's disk probe (setAsideCmds):
// updateSelectedJob is reached from twenty call sites that return no command.
func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case setAsideArchivesMsg:
		a.handleSetAsideArchives(msg)
	case setAsideReaskMsg:
		a.handleSetAsideReask(msg)
	case setAsideSelectMsg:
		a.handleSetAsideSelect(msg)
	case gapFillMsg:
		a.handleGapFill(msg)
	case gapFillReaskMsg:
		a.handleGapFillReask(msg)
	default:
		_, cmd = a.update(msg)
	}
	if len(a.setAsideCmds) > 0 {
		cmd = tea.Batch(append(a.setAsideCmds, cmd)...)
		a.setAsideCmds = nil
	}
	return a, cmd
}

func (a *App) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		// A prefix hint still on the feedback line was written for the old
		// size: it lists the overlay chords a smaller layout refuses, or
		// only the keys where the labels now fit.
		hintShown := false
		if a.chord.prefix != "" && a.chord.action == "" {
			old, _ := a.chordHint(a.chord.prefix)
			hintShown = a.feedback.msg == old
		}
		a.width = msg.Width
		a.height = msg.Height
		a.recalcLayout()
		// Below the compact floor nothing is drawn but the notice, so a
		// chord armed above it must not stay armed: its confirm key would
		// act with no prompt on screen (owner ruling R-C6).
		if a.layoutMode() == layoutTooSmall {
			a.cancelChord()
		} else if hintShown {
			// Rewritten in place: the line's hold and the chord's own
			// three seconds are not restarted.
			until := a.feedback.until
			a.setPrefixHint(a.chord.prefix)
			a.feedback.until = until
		}
		// A narrower title column can push a previously-fitting title into
		// overflow — (re)start the marquee if so. A terminal grown back out
		// of a notice puts live progress on screen again: back to the fast
		// progress class now, not on the next idle tick.
		return a, tea.Batch(a.ensureMarqueeTicking(), a.ensureProgressTicking())

	case tea.PasteMsg:
		// A paste is typing: none of it reaches what a notice hides.
		if a.screenHeld() {
			return a, nil
		}
		return a, a.routeComponentMsg(msg)

	case tea.BackgroundColorMsg:
		a.isDark = msg.IsDark()
		a.setupWiz.isDark = a.isDark
		a.ffmpegCheck.isDark = a.isDark
		if a.releaseNotesPopup != nil {
			a.releaseNotesPopup.isDark = a.isDark
		}
		return a, nil

	case tea.ColorProfileMsg:
		// Deliberately ignored: Bubble Tea's renderer holds the profile and
		// downsamples every colour it writes (cursed_renderer.setColorProfile),
		// so a copy here would be a field nothing could act on. The case stays
		// so the message is consumed rather than falling through to the
		// component router below.
		return a, nil

	case tickMsg:
		// Chord timeout
		if a.chord.expired(time.Now()) {
			a.disarmChord()
		}
		// Feedback message timeout
		if !a.feedback.until.IsZero() && time.Now().After(a.feedback.until) {
			a.clearFeedback()
		}
		// A Resume or Reinitialize still running keeps its line up.
		a.keepJobVerbShown()
		// (Terminal title is event-driven — updated by the job-lifecycle
		// handlers on status change, not polled here every second.)
		// Keep the details panel's wall-clock text ("5m ago" suffixes) live
		// for jobs the progress loop isn't rebuilding: (a) the loop is
		// parked (all jobs terminal — no SetProgress rebuilds at all), or
		// (b) the loop runs for other jobs but the selected one transitioned
		// terminal (store entry deleted → the progress tick's gate skips
		// it). Jobs the running loop covers are excluded to avoid double
		// rebuilds — SetProgress already recomputes these rows at 2-120Hz.
		if sel := a.taskList.SelectedJob(); sel != nil {
			if !a.progressTicking ||
				(a.progressStore.Get(sel.ID) == nil && !a.details.HasProgress()) {
				a.details.RefreshRelativeTimes()
			}
		}
		// Archive-boundary sweep (TUI analog of the web UI's 60s sweep): a
		// Finished job can age across hide_finished_age_days while the
		// dashboard sits idle with no rebuild-triggering event; without
		// this it lingers in the active rows until the next unrelated one.
		// The same sweep re-reads hide_finished_age_days: a change made
		// from the dashboard reaches the TUI through no event at all, so
		// without this the two UIs disagree about which Finished jobs are
		// archived until the settings overlay is next opened and closed
		// (CORE-11). One store read a minute, and a rebuild only when the
		// threshold actually moved.
		if now := time.Now(); now.Sub(a.lastArchiveSweep) >= time.Minute {
			a.lastArchiveSweep = now
			a.syncHideFinishedAge()
			if a.taskList.ResweepArchive() {
				a.updateSelectedJob() // a swept row can take the cursor with it
			}
		}
		// Backstop for the demand-driven marquee and progress loops: if a
		// selection/width/status change slipped past its immediate restart
		// hook, this bounds the start latency to <=1s.
		return a, tea.Batch(a.tick(), a.ensureMarqueeTicking(), a.ensureProgressTicking())

	case progressTickMsg:
		// A superseded schedule's tick (a cadence upshift replaced it) —
		// drop without re-arming; the current-generation chain is running.
		if msg.gen != a.progressGen {
			return a, nil
		}
		// Refresh progress overlay for the selected job. Active downloads get
		// 8ms ticks; all other jobs still get 500ms ticks which is enough for
		// chat count updates on Upcoming jobs with early chat running.
		if sel := a.taskList.SelectedJob(); sel != nil {
			p := a.progressStore.Get(sel.ID)
			if p != nil || a.details.HasProgress() {
				// A nil p while an overlay is showing means the store entry
				// was deleted (terminal status) — push the nil through so
				// the stale overlay clears; SetJob no longer resets it on
				// same-job refreshes.
				a.details.SetProgress(p)
			}
		}
		// Update trim progress overlay if active
		if a.trimInProgress && a.trimDlg.IsVisible() {
			a.trimProgressMu.Lock()
			pct := a.trimProgressPct
			a.trimProgressMu.Unlock()
			elapsed := time.Since(a.trimStartedAt)
			a.trimDlg.SetProgress(pct, elapsed)
		}
		// Self-stopping: once every job is terminal and no trim runs, the
		// overlay is static — drop the loop instead of waking every 500ms.
		// Restarts via ensureProgressTicking on the next status→live
		// transition, new job, or trim start.
		if !a.hasLiveContent() {
			a.progressTicking = false
			return a, nil
		}
		return a, a.progressTick()

	case logFlushMsg:
		// Trailing flush of the leading-edge throttle (A2 - match TS concat
		// batch), then disarm — the timer is one-shot. A new log arrival
		// re-triggers via the LogBatchMsg handler, so idle periods run zero
		// flush ticks.
		a.flushLogBuffer()
		a.logFlushScheduled = false
		return a, nil

	case marqueeTickMsg:
		// Self-stopping: drop the loop (stop rebuilding the screen 6.6×/sec)
		// once there's nothing to animate — either no title overflows (e.g.
		// selection moved to a short title) or a full-screen overlay now hides
		// the task list. Either way it restarts via ensureMarqueeTicking when
		// the condition clears. Checked before Tick() so a covered marquee
		// doesn't advance its offset while hidden.
		if a.hasActiveOverlay() || a.layoutMode() != layoutNormal ||
			(!a.taskList.marquee.NeedsScroll() && !a.details.marquee.NeedsScroll()) {
			a.marqueeTicking = false
			return a, nil
		}
		if a.taskList.marquee.Tick() {
			// The offset is part of taskListKey, so the cache already
			// follows it; invalidate explicitly so the dependency is stated
			// at the mutation site rather than inferred from the key.
			a.taskList.invalidate()
		}
		// The details panel bakes its title frame into the viewport content
		// (renderRow runs from updateViewportContent, not per render frame) —
		// re-render it when the offset moved so the scrolling title advances
		// one step per tick instead of jumping several positions on the next
		// slower rebuild (500ms–1s via SetProgress / RefreshRelativeTimes).
		// Skipped during the ~2s end pauses, whose frames are identical.
		if a.details.marquee.Tick() {
			a.details.RefreshMarqueeFrame()
		}
		return a, a.marqueeTick()

	case channelClosedMsg:
		switch msg.Name {
		case "jobUpdate":
			a.jobUpdateCh = nil
		case "jobAdded":
			a.jobAddedCh = nil
		case "jobDeleted":
			a.jobDeletedCh = nil
		case "jobTrimsChanged":
			a.jobTrimsChangedCh = nil
		case "jobsUpdate":
			a.jobsUpdateCh = nil
		case "log":
			a.logCh = nil
		case "checkTimers":
			a.checkTimersCh = nil
		case "cookieStatus":
			a.cookieStatusCh = nil
		case "diskStatus":
			a.diskStatusCh = nil
		case "backfillStatus":
			a.backfillStatusCh = nil
		case "updateStatus":
			a.updateStatusCh = nil
		}
		return a, a.listenForUpdates()

	case JobUpdateMsg:
		a.handleJobUpdate(msg.Change)
		// A status change may have moved a job into a live state (e.g.
		// Upcoming→Downloading) — (re)start the progress loop if needed.
		// A title/display change can also make the SELECTED title newly
		// overflow — (re)start the marquee too (the pause is tick-counted,
		// so waiting for the 1s backstop would delay first motion additively).
		return a, tea.Batch(a.listenForUpdates(), a.ensureProgressTicking(), a.ensureMarqueeTicking())

	case JobAddedMsg:
		a.handleJobAdded(msg.Added)
		// A newly added job may be live/upcoming; the re-sort can also land
		// a long title under the cursor.
		return a, tea.Batch(a.listenForUpdates(), a.ensureProgressTicking(), a.ensureMarqueeTicking())

	case JobDeletedMsg:
		a.handleJobDeleted(msg.Deleted)
		// Takeover-selection may have landed on a long-titled neighbor.
		return a, tea.Batch(a.listenForUpdates(), a.ensureMarqueeTicking())

	case TrimsChangedMsg:
		a.handleTrimsChanged(msg.Job)
		return a, tea.Batch(a.listenForUpdates(), a.ensureMarqueeTicking())

	case JobsUpdateMsg:
		// A list that states a floor below the one already applied was read
		// before that one (two catch-up reads can overlap and arrive out of
		// order). Applying it would put older rows back, and the events that
		// would have corrected them are at or below the applied floor and are
		// dropped as stale. The list already applied holds every write this
		// one does, so it is dropped whole. A list with no floor still applies.
		if msg.Floor != 0 && msg.Floor < a.snapshotFloor {
			return a, tea.Batch(a.listenForUpdates(), a.ensureProgressTicking(), a.ensureMarqueeTicking())
		}
		// If jobs already exist, the user has used the app before — dismiss the newcomer hint.
		if len(msg.Jobs) > 0 {
			a.seenChordHint = true
		}
		// Structural change: clear and rebuild progress store + status map (match TS onJobsChange)
		a.progressStore.Clear()
		a.statusMap = make(map[string]database.JobStatus)
		a.raiseJobVersionFloor(msg)
		for _, j := range msg.Jobs {
			a.statusMap[j.ID] = j.Status
			// Terminal rows get no entry: handleJobUpdate would delete one on
			// the next write anyway, and a selected Finished job with a live
			// entry pins the details panel to the fast-tick rebuild path.
			if isProgressTerminal(j.Status) {
				continue
			}
			a.progressStore.Set(j.ID, &ProgressData{
				Progress:          j.Progress,
				Percent:           j.Percent,
				Speed:             j.Speed,
				ETA:               j.ETA,
				LastVideoSeq:      j.LastVideoSeq,
				LastAudioSeq:      j.LastAudioSeq,
				TotalVideoSeq:     j.TotalVideoSeq,
				TotalAudioSeq:     j.TotalAudioSeq,
				TotalChatMessages: j.TotalChatMessages,
				ChatStatus:        j.ChatStatus,
			})
		}
		a.taskList.SetJobs(msg.Jobs)
		a.statusBar.SetJobs(msg.Jobs)
		a.actionMenu.SetJobs(msg.Jobs)
		a.updateSelectedJob()
		// Refresh trim dialog's trim list if open (trims may have been added/deleted)
		if a.trimDlg.IsVisible() {
			for _, j := range msg.Jobs {
				if j.ID == a.trimDlg.JobID() {
					a.refreshTrimList(j)
					break
				}
			}
		}
		// A bulk delete (a departed channel's prune) arrives only as this
		// snapshot, never as a JobDeletedMsg.
		if a.jobLog.IsVisible() && !slices.ContainsFunc(msg.Jobs, func(j *database.Job) bool { return j.ID == a.jobLog.JobID() }) {
			a.closeJobLogOfDeletedJob(a.jobLog.JobID())
		}
		a.updateTerminalTitle()
		// Initial snapshot / full refresh — start the progress loop if any
		// job is live (this is the primary startup path; Init no longer
		// launches the loop) and the marquee if the snapshot landed a long
		// title under the cursor.
		return a, tea.Batch(a.listenForUpdates(), a.ensureProgressTicking(), a.ensureMarqueeTicking())

	case LogBatchMsg:
		// Batched log messages — single Update/View cycle for all pending logs
		a.logBuffer = append(a.logBuffer, msg.Lines...)
		if len(a.logBuffer) > 1000 {
			// slices.Clone avoids aliasing the old backing array; without it
			// the re-slice retains the full original capacity, leaking memory
			// over the 24/7 runtime target.
			a.logBuffer = slices.Clone(a.logBuffer[len(a.logBuffer)-1000:])
		}
		// Leading-edge flush: the first batch after a quiet window renders
		// NOW (real-time principle — no fixed 250ms wait on the first line);
		// batches landing inside an open window coalesce into one armed
		// trailing flush at the window boundary.
		if !a.logFlushScheduled && time.Since(a.lastLogFlush) >= logFlushInterval {
			a.flushLogBuffer()
			return a, a.listenForUpdates()
		}
		return a, tea.Batch(a.listenForUpdates(), a.scheduleLogFlush())

	case CheckTimersMsg:
		// Unconditional: a zero Next is "no check scheduled" and blanks the
		// timer, as the Web's "--" does.
		switch msg.Monitor {
		case MonitorFeed:
			a.taskList.NextFeedCheck = msg.Next
		case MonitorDecapi:
			a.taskList.NextDecapiCheck = msg.Next
		case MonitorTwitch:
			a.taskList.NextTwitchCheck = msg.Next
		}
		return a, a.listenForUpdates()

	case CookieStatusMsg:
		a.SetCookieStatus(msg.YT, msg.TW, msg.YTActive, msg.TWActive)
		a.SetSessionHealth(msg.YTSession, msg.TWSession)
		return a, a.listenForUpdates()

	case DiskStatusMsg:
		a.statusBar.SetDiskStatus(msg.Free, msg.UsedPct, msg.Warn)
		return a, a.listenForUpdates()

	case BackfillStatusMsg:
		a.statusBar.SetBackfillStatus(msg.Channel, a.channelDisplayName(msg.Channel), msg.Tab, msg.Pages, msg.State)
		return a, a.listenForUpdates()

	case ConnectivityMsg:
		a.statusBar.offline = !msg.Online
		return a, nil

	case AdmissionHoldsMsg:
		a.SetAdmissionHolds(msg.Holds)
		return a, nil

	case LatencyBackfillLineMsg:
		a.settings.latencyBackfillLine = msg.Line
		return a, nil

	case ChannelFailingMsg:
		a.settings.SetFailingChannels(msg.Failing)
		return a, nil

	case SidecarStatusMsg:
		a.statusBar.sidecarDown = !msg.Healthy
		return a, nil

	case UpdateStatusMsg:
		if msg.Version == "" {
			// A dismiss elsewhere (the Web dashboard's
			// POST /api/update/dismiss) cleared the pending update. TagName
			// carries WHICH release was skipped: clear only when it is the one
			// this TUI is showing (or when nothing is shown). A dismiss that
			// raced a newly-found release names the older tag, and blanking the
			// badge for the new one would hide an update nobody skipped.
			if a.updateAvailable == nil || a.updateAvailable.TagName == msg.TagName {
				a.updateAvailable = nil
				a.details.updateInfo = nil
			}
			a.followPendingRelease(pendingGoneElsewhere)
			return a, a.listenForUpdates()
		}
		a.updateAvailable = &msg
		a.details.updateInfo = &msg
		a.followPendingRelease(pendingGoneElsewhere)
		return a, a.listenForUpdates()

	case updateCheckResultMsg:
		if msg.Err != "" {
			a.setFeedback("Update check failed: " + msg.Err)
		} else if msg.Info != nil {
			a.updateAvailable = msg.Info
			a.details.updateInfo = msg.Info
			a.setFeedback(fmt.Sprintf("Update available: %s — R N for notes, R U to install", msg.Info.TagName))
		} else {
			// Nothing newer than the running version, and the server holds no
			// release (OnCheckUpdate answers with one it still holds): a
			// release this TUI still offers was pulled, and its download no
			// longer exists. Unless the badge changed during the round trip —
			// a release found after the answer, which the server holds. It
			// was cleared unconditionally, and R U then said "No update
			// available" while the server and every dashboard offered it.
			if a.updateAvailable == msg.Seen {
				a.updateAvailable = nil
				a.details.updateInfo = nil
			}
			if a.updateAvailable != nil {
				a.setFeedback(fmt.Sprintf("Update available: %s — R N for notes, R U to install", a.updateAvailable.TagName))
			} else {
				a.setFeedback("Already up to date")
			}
		}
		// After the check's own line: notes on screen for the release it
		// replaced or found pulled are the more specific news.
		a.followPendingRelease(pendingGonePulled)
		return a, nil

	case updateApplyResultMsg:
		if msg.Refused {
			// The updater declined: an apply is already running (the
			// dashboard's, an earlier R U) or one is placed and waiting for
			// the restart. The update is happening, so the line is its own
			// sentence, stated as a warning and not a failure — the
			// dashboard's neutral toast (owner ruling R-H3).
			a.setFeedbackWithSeverity(msg.Err, severityWarning)
			return a, nil
		}
		if msg.Err != "" {
			a.setFeedback("Update failed: " + msg.Err)
			return a, nil
		}
		// Placed: the restart's grace window is running. The release is no
		// longer something to install — the updater refuses a second apply
		// while the restart is pending — so R U and the badge go with it.
		a.updateAvailable = nil
		a.details.updateInfo = nil
		// U closed the notes before the apply, but R N can have opened them
		// again on the same release while it ran. Ahead of this arm's own
		// line, which is the one to leave on the main screen.
		a.followPendingRelease(pendingGoneApplied)
		a.setFeedback("Update applied — restarting")
		return a, nil

	case dismissUpdateResultMsg:
		// The answer belongs to the notes session its S was pressed in
		// (K27). S, Esc, then R N again before the skip answers: the
		// answer used to close the notes just reopened. Only that session's
		// skipping and close are gated; the release's own state — the
		// badge, the glyph, the feedback line — always follows the answer.
		o := a.releaseNotesPopup
		own := o != nil && o.isOpen() && o.epoch == msg.Epoch
		if own {
			o.skipping = ""
		}
		if msg.Err != nil {
			// A skip refused because the release went elsewhere re-synced the
			// pending release (resyncTUIUpdate) while the notes ignored it.
			a.followPendingRelease(pendingGoneElsewhere)
			// Stated: nothing in this wording reaches the scan's red
			// substrings, and a refused skip rendered in the success green.
			a.setFeedbackWithSeverity("Could not skip "+msg.Tag+": "+msg.Err.Error(), severityError)
			return a, nil
		}
		if a.updateAvailable != nil && a.updateAvailable.TagName == msg.Tag {
			a.updateAvailable = nil
			// And the details header's glyph, which renders from
			// details.updateInfo (job_details.go). Clearing only
			// updateAvailable left the operator's own S skip with the glyph
			// still lit, while the Web dismiss above cleared both (review F2).
			a.details.updateInfo = nil
		}
		if own {
			o.close()
		} else {
			// Notes reopened since on the release just skipped stop
			// offering U and S, as for a skip from elsewhere.
			a.followPendingRelease(pendingGoneSkipped)
		}
		a.setFeedback("Skipped " + msg.Tag + " — you'll be notified about the next release")
		return a, nil

	case signatureVerifyResultMsg:
		switch {
		case msg.Err != "":
			a.setFeedback("Signature verification failed: " + msg.Err)
		case msg.Manifest:
			a.setFeedbackWithSeverity("Signature and release manifest verified — binary is authentic", severitySuccess)
		default:
			// The .sig alone says the key signed these bytes, not that they
			// are this release's: say which check ran, and in yellow, since
			// the stronger one could not.
			a.setFeedbackWithSeverity("Signature verified; its release publishes no signed manifest, so only the signature was checked", severityWarning)
		}
		return a, nil

	case releaseNotesFetchedMsg:
		// Only the viewer session this fetch was for (K27: the epoch R N
		// stamped on it). R N, Esc, R N again: the first fetch's late error
		// used to replace the notes the second had loaded. And if R N
		// re-opened the overlay on a pending update meanwhile, the late
		// answer put the running version's notes and tag under a footer
		// still offering U and S — a pending session, or notes withdrawn
		// from beside one, is never a viewer session, so the epoch alone
		// refuses both.
		if o := a.releaseNotesPopup; o != nil && o.isOpen() && o.epoch == msg.Epoch {
			// A failed fetch carries no tag (OnFetchReleaseNotes returns
			// "", "", err), and reopening with it blanked the title to
			// "Release Notes — ". Keep the tag R N opened the overlay with.
			tag := msg.Tag
			if tag == "" {
				tag = o.tag
			}
			if msg.Err != "" {
				o.open(tag, "Failed to fetch release notes: "+msg.Err, a.width, a.height)
			} else {
				o.open(tag, msg.Notes, a.width, a.height)
			}
		}
		return a, nil

	case backfillRescanQueuedMsg:
		a.setFeedback("Feed history re-scan queued")
		return a, nil

	case cookieRecheckResultMsg:
		// Three arms where there were two. "Not authenticated" is a
		// CONCLUSION, and this line asserted it for every check that failed to
		// reach the site — the exact claim Arc 1 stopped the internal
		// machinery from making, still being made to the operator's face.
		//
		// The wording itself lives in cookies.RecheckReport, not here: the Web
		// dashboard's refresh button is the same gesture and had drifted to a
		// different answer entirely. This side decides only WHICH platforms
		// were checked; the sentence is shared.
		a.setWrappedFeedback(a.cookieRecheckFeedback(msg))
		return a, nil

	case cookieForceRefreshResultMsg:
		// Six arms where there were four, because three independent facts come
		// back and each can disagree with the others:
		//
		//   Ran      did this pass do any work at all?
		//   Overall  what did it conclude about the credentials, if anything?
		//   Renewed  did THIS pass produce the credentials it verified?
		//
		// A browser that never ran leaves a working cookies.txt behind — the
		// background session refresh keeps it alive — so the verdict alone
		// reported "successful" for a refresh that did nothing, one line after
		// the log said it could not confirm it had, and while the Last refresh
		// time refused to move. That is the Renewed arm.
		//
		// The Ran arm is the mirror image, and the one that was live: the
		// single refresh slot is held by the 30-minute tick and by interactive
		// setup, so pressing this key while either is in flight returns a pass
		// that never looked at anything — and that reported "no cookies
		// acquired" for cookies the same screen showed as authenticated.
		//
		// Both un-concluded arms stop short of asserting failure, deliberately.
		// A browser that finished after we looked and one that never started
		// are indistinguishable from here, and an un-run verification says
		// nothing whatever about the credentials. Only Overall == RefreshFailed
		// earns the word "failed"; the wording of the other two follows
		// cookieRefreshReportFor in cmd/moombox/services.go, which draws the
		// same three-way line for the worker's log.
		// R F's bottom rung, resolved before the switch so the arm below can
		// both test it and return it without building the command twice. nil
		// whenever this is not a no-profile failure, or the recheck is not
		// wired — either way the ordinary error arm takes over.
		var noProfileFallback tea.Cmd
		if cookies.IsNoBrowserProfile(msg.Err) {
			noProfileFallback = a.recheckCookiesCmd()
		}
		// The SUBJECT of every arm below, from what the pass ACTUALLY did —
		// msg.Result.Mechanism — with the configured mode as the fallback for a
		// pass that declined before choosing. See cookieRefreshMechanismLabel.
		// Computed once rather than per arm: the rung-3 arm below does not use
		// it, and one config-store read on that path is cheaper than five call
		// sites that can drift.
		mechanismLabel := cookieRefreshMechanismLabel(msg.Result.Mechanism, a.cookieAcquisitionMode())
		switch {
		case noProfileFallback != nil:
			// THE BOTTOM RUNG OF R F, and it must not be a message on its own.
			//
			// R F asks for the strongest refresh available: the headless
			// browser when cookies.auto_enabled permits one and a browser is
			// there, otherwise an immediate import from the browser profile.
			// With no profile at all both of those are gone — and the operator
			// still has the in-process Go refresh, which is what R C runs and
			// what every install has. Reporting "failed" here would be a dead
			// end in front of a working remedy.
			//
			// The command returned is R C's own (recheckCookiesCmd), so the
			// fallback IS the recheck rather than a second implementation of
			// it, and its result arrives at cookieRecheckResultMsg below and
			// renders through the shared cookies.RecheckReport. The sentence
			// therefore leads a real refresh, and the feedback it sets is
			// replaced by that refresh's own report a moment later.
			//
			// The wording names the CHORD, and the dashboard's twin of this
			// message (app.js, autoCookieRefresh) says "a normal cookie
			// refresh" instead. That divergence is deliberate: each surface
			// names its own affordance for the in-process refresh, and a
			// dashboard user has no R C to press. Do not unify them, and do
			// not paraphrase either — both are pinned exactly, and their
			// difference asserted, by TestRungThreeSentencesDivergeByDesign.
			a.setFeedback("No browser profile found, running R C instead...")
			return a, noProfileFallback
		case errors.Is(msg.Err, cookies.ErrProfileInUse):
			// A SKIP, not a failure: a browser the profile's SingletonLock
			// names may still be running on it, so the pass declined and
			// launched nothing. It went through the arm below as
			// "<mechanism> failed: …", red on the scan's "failed", while the
			// dashboard toasts this sentence as it stands and draws it as its
			// Last cookie error in the warning colour. Verbatim, then, and
			// yellow, stated because the sentence carries no marker the scan
			// reads. Wrapped: it ends in the lock to delete.
			a.setWrappedFeedback(msg.Err.Error(), severityWarning)
		case msg.Err != nil:
			// Wrapped: the error is a sentence written elsewhere, whose tail
			// one row cut at the width may never reach. Unstated, as before —
			// the scan's "failed" sits in the lead and is never cut.
			a.setWrappedFeedback(mechanismLabel+" failed: "+msg.Err.Error(), severityUnstated)
		case !msg.Result.Ran:
			// Causes from the shared constant, not restated: this line, the
			// worker's log note and the Web toast are three renderings of one
			// exhaustive list, and they had already drifted apart once.
			a.setFeedback(mechanismLabel + " declined to run (" + cookies.RefreshDeclinedCauses +
				") — nothing was learned about these cookies")
		case msg.Result.Overall() == cookies.RefreshFailed:
			a.setFeedback(mechanismLabel + " ran and auth verification failed")
		case msg.Result.Overall() == cookies.RefreshUnknown:
			a.setFeedback(mechanismLabel + " ran but could not establish whether these cookies work")
		case !msg.Result.Renewed:
			// NOT re-subjected, and not an oversight: renewed is
			// `importedFromProfile || browserActed`, so an import that reaches
			// a verdict always renewed and this arm is unreachable for one.
			// TestRefreshResultCarriesTheMechanismThatRan pins that upstream.
			a.setFeedbackWithSeverity("Cookies still work, but this pass could not confirm the browser refreshed them", severityWarning)
		default:
			if msg.Renewal == "" {
				a.setFeedback(mechanismLabel + " successful")
			} else {
				// What the pass renewed, by group, and when the next daily
				// visit is due (owner ruling KA-5). Wrapped, so a narrow or
				// compact terminal shows it whole; green stated, because
				// the tail is prose the colour scan must not rank.
				a.setWrappedFeedback(mechanismLabel+" successful | "+msg.Renewal, severitySuccess)
			}
		}
		return a, nil

	case addVideoResultMsg:
		// A refused add leaves its own dialog open, with the URL, the format
		// picks and the time range as they were, and the reason as the
		// dialog's error: the feedback line is under the dialog, and closing
		// threw the input away. With that dialog gone (Esc during the
		// request) the reason goes to the feedback line, in red.
		if msg.Err && a.addVideo.FailSubmit(msg.VideoID, msg.Feedback) {
			return a, nil
		}
		if msg.Feedback != "" {
			if msg.Err {
				a.setFeedbackWithSeverity(msg.Feedback, severityError)
			} else if msg.Warn {
				a.setFeedbackWithSeverity(msg.Feedback, severityWarning)
			} else {
				a.setFeedback(msg.Feedback)
			}
		}
		// Only the dialog that sent this closes on it: one Esc'd during the
		// request and reopened for the next video must not vanish under the
		// operator's typing.
		if !a.addVideo.Submitting(msg.VideoID) {
			return a, nil
		}
		a.addVideo.Close()
		// Async close uncovers the task list — resume a paused marquee now
		// rather than waiting for the 1s backstop.
		return a, a.ensureMarqueeTicking()

	case fetchFormatsResultMsg:
		// A fetch the dialog has stopped waiting for (Esc, a different ID,
		// closed) is dropped: its table and title would otherwise show
		// beside another video's ID, and its itag be sent for that video.
		if !a.addVideo.AwaitingFormats(msg.VideoID) {
			return a, nil
		}
		if msg.Err != "" {
			a.addVideo.SetFetchError(msg.Err)
			// Auto-advance to confirmation after 2s on error (matching TS)
			id := msg.VideoID
			return a, tea.Tick(2*time.Second, func(time.Time) tea.Msg {
				return fetchFormatsAutoAdvanceMsg{VideoID: id}
			})
		}
		a.addVideo.SetFormats(msg.Formats)
		return a, nil

	case fetchFormatsAutoAdvanceMsg:
		a.addVideo.AutoAdvanceToConfirm(msg.VideoID) // skip to confirmation with auto settings
		return a, nil

	case importResultMsg:
		if msg.Err != "" {
			a.importDlg.SetError(msg.Err)
			return a, nil
		}
		a.importDlg.Close()
		if msg.Note != "" {
			// The server's sentence about a taken name ends in the names
			// themselves, so it is read whole rather than cut to a row; a
			// rename or a left-out chat or entry is a warning, a re-adoption a
			// success.
			sev := severitySuccess
			if msg.Warn {
				sev = severityWarning
			}
			a.setWrappedFeedback("Imported: "+displayText(msg.Title)+" — "+displayText(msg.Note), sev)
		} else {
			a.setFeedback("Imported: " + displayText(msg.Title))
		}
		// Async close uncovers the task list — resume a paused marquee now.
		return a, a.ensureMarqueeTicking()

	case cookieImportResultMsg:
		// IsImporting, not IsVisible: the overlay that gets this result must be
		// the one that STARTED it. Esc during a slow import and then E I again
		// leaves a visible dialog that is a fresh path prompt, and the first
		// import's outcome landing on it would describe a different file.
		//
		// The answer still gets delivered, on the feedback line — the import is
		// not cancellable, so Esc closed the place the answer was going to be
		// written and nothing else. Same words as the overlay's rows, from the
		// same helper; outcomes and verdicts only, never cookie content.
		if !a.cookieImportDlg.IsImporting() {
			a.setFeedback(importResultSummary(msg.Result, msg.Err))
			return a, nil
		}
		a.cookieImportDlg.SetResult(msg.Result, msg.Err)
		return a, nil

	case chapterPreviewTickMsg:
		// Only the newest edit's debounce asks: an older one finds its seq
		// overtaken and does nothing.
		if a.chapterDlg.IsVisible() && msg.Seq == a.chapterDlg.seq {
			return a, a.previewChaptersCmd(msg.Seq)
		}
		return a, nil

	case chapterPreviewResultMsg:
		a.chapterDlg.SetPreview(msg.Seq, msg.View, msg.Err)
		return a, nil

	case chapterSaveResultMsg:
		return a.handleChapterSaveResult(msg)

	case stopTrimResultMsg:
		// Taken: the trim's own result follows, Stopped. Refused (it is
		// being saved, or has already ended): S works again, and why is
		// shown where the operator is looking.
		// No trim running any more: it ended as the stop was sent, and its
		// own result has already been reported ("Trim created" or its
		// failure), which a refusal must not cover.
		if msg.Err == "" || !a.trimInProgress {
			return a, nil
		}
		// The dialog's stop is taken back whether or not the dialog is on
		// screen: one hidden with Esc before this answer came is brought
		// back by A T, and must come back with S live and the reason shown.
		forDialog := a.trimDlg.JobID() == msg.JobID && a.trimDlg.Stopping()
		if forDialog {
			a.trimDlg.StopRefused(msg.Err)
		}
		if !forDialog || !a.trimDlg.IsVisible() {
			a.setFeedbackWithSeverity("Trim stop failed: "+msg.Err, severityError)
		}
		return a, nil

	case createTrimResultMsg:
		a.trimInProgress = false
		if msg.Stopped {
			if a.trimDlg.IsVisible() {
				a.trimDlg.Close()
			}
			if msg.Err != "" {
				a.setFeedback("Trim stopped: " + msg.Err)
			} else {
				a.setFeedback("Trim stopped")
			}
			return a, a.ensureMarqueeTicking()
		}
		if a.trimDlg.IsVisible() {
			// Dialog still open — show result or error inline
			if msg.Err != "" {
				a.trimDlg.FailCreate(msg.Err)
			} else {
				a.trimDlg.Close()
				a.setFeedback(fmt.Sprintf("Trim created: %s", msg.Filename))
			}
		} else {
			// Dialog was dismissed (background) — show feedback
			if msg.Err != "" {
				a.setFeedback(fmt.Sprintf("Trim failed: %s", msg.Err))
			} else {
				a.setFeedback(fmt.Sprintf("Trim created: %s", msg.Filename))
			}
		}
		// Success path closed the trim dialog asynchronously — resume a
		// paused marquee now rather than waiting for the 1s backstop.
		return a, a.ensureMarqueeTicking()

	case deleteTrimResultMsg:
		// The dialog that asked may be gone — closed, or reopened on another
		// job, whose list this trim is not in and whose dialog must not show
		// this job's error. Then the answer goes to the feedback line.
		if !a.trimDlg.IsVisible() || a.trimDlg.JobID() != msg.JobID {
			if msg.Err != "" {
				a.setFeedbackWithSeverity("Trim delete failed: "+msg.Err, severityError)
			} else {
				a.setFeedback(fmt.Sprintf("Trim deleted: %s", msg.Filename))
			}
			return a, nil
		}
		a.trimDlg.SetLoading(false)
		if msg.Err != "" {
			a.trimDlg.SetError(msg.Err)
			return a, nil
		}
		// Remove the deleted trim from the dialog's list
		a.trimDlg.RemoveTrim(msg.TrimID)
		a.setFeedback(fmt.Sprintf("Trim deleted: %s", msg.Filename))
		return a, nil

	case jobVerbResultMsg:
		a.finishJobVerb(msg)
		return a, nil

	case deleteJobsResultMsg:
		// Row removal + selection refresh already happened via the
		// JobDeleted lifecycle events; this just reports completion.
		if msg.Title != "" {
			a.setFeedback("Deleted: " + msg.Title)
		} else {
			a.setFeedback("Deleted " + jobCount(msg.Count))
		}
		return a, nil

	case setWatchedResultMsg:
		// Row updates arrive via the normal DB subscriber path:
		// UpdateJobFields fires OnJobUpdate, BatchSetWatched fires
		// OnJobsChange. This just reports completion.
		if msg.Err != nil {
			a.setFeedback("Watched update failed: " + msg.Err.Error())
			return a, nil
		}
		verb := "Marked"
		if !msg.Watched {
			verb = "Unmarked"
		}
		a.setFeedback(verb + " " + jobCount(msg.Count) + " watched")
		return a, nil

	case fetchOrphansResultMsg:
		// A files-fetch failure is non-fatal: still show any loaded history,
		// with the error surfaced inline (see SetFilesError).
		if msg.Err != "" {
			return a, a.filesDlg.SetFilesError(msg.Err)
		}
		cmd := a.filesDlg.SetFiles(msg.Files)
		return a, cmd

	case deleteOrphanResultMsg:
		if msg.Err != "" {
			a.filesDlg.SetActionError(msg.Err)
		} else {
			a.filesDlg.RemoveFile(msg.Path)
			a.filesDlg.feedbackMsg = "Deleted"
		}
		return a, nil

	case fetchOrphanedHistoryResultMsg:
		// A history-fetch failure is non-fatal: still show the orphaned files,
		// with the error surfaced inline (see SetHistoryError).
		if msg.Err != "" {
			return a, a.filesDlg.SetHistoryError(msg.Err)
		}
		return a, a.filesDlg.SetHistory(msg.Entries)

	case deleteHistoryEntryResultMsg:
		if msg.Err != "" {
			a.filesDlg.SetActionError(msg.Err)
		} else {
			a.filesDlg.RemoveHistory(msg.VideoID)
			a.filesDlg.feedbackMsg = "Deleted"
		}
		return a, nil

	case bulkOrphanResultMsg:
		// Unlike the single-item arms above, a sweep doesn't know which
		// entries survived beyond the named failures, so it re-fetches both
		// sources (the same commands "R" uses) rather than guessing which
		// ones to remove from the local slices.
		a.filesDlg.SetBulkResult(msg.Deleted, msg.Failures)
		return a, tea.Batch(a.fetchOrphansCmd(), a.fetchOrphanedHistoryCmd())

	case fetchClientTokensResultMsg:
		if msg.Err != "" {
			a.clientTokensDlg.SetError(msg.Err)
			return a, nil
		}
		cmd := a.clientTokensDlg.SetTokens(msg.Tokens)
		return a, cmd

	case ytdlpStatusMsg:
		// Visible-only, like every other overlay result: a status that lands
		// after Esc has nowhere to go, and the chord re-reads on open.
		if !a.ytdlpDlg.IsVisible() {
			return a, nil
		}
		if msg.Err != nil {
			a.ytdlpDlg.SetError(msg.Err.Error())
			return a, nil
		}
		a.ytdlpDlg.SetStatus(msg.Info)
		return a, nil

	case ytdlpInstallResultMsg:
		if !a.ytdlpDlg.IsVisible() {
			return a, nil
		}
		if msg.Err != nil {
			a.ytdlpDlg.SetError("Install failed: " + msg.Err.Error())
			return a, nil
		}
		// Re-read rather than assume: the install's own verdict is a nil
		// error, and what the operator needs to see is the file it wrote.
		return a, a.ytdlpStatusCmd()

	case statsSnapshotMsg:
		if !a.statsDlg.IsVisible() || msg.Epoch != a.statsEpoch {
			return a, nil // closed or re-opened since this fetch started
		}
		if msg.Err != nil {
			a.statsDlg.SetError("Statistics unavailable: " + msg.Err.Error())
		} else {
			a.statsDlg.SetSnapshot(msg.Snap)
		}
		return a, nil
	case statsRefreshTickMsg:
		// One chain per open, re-armed here only — the Web's setInterval. A
		// tick from a previous open (stale epoch) or after close is dropped,
		// so r presses and reopens never multiply chains.
		if !a.statsDlg.IsVisible() || msg.Epoch != a.statsEpoch || a.OnGetStats == nil {
			return a, nil
		}
		return a, tea.Batch(a.fetchStatsCmd(msg.Epoch), statsRefreshTick(msg.Epoch))

	case jobLogLinesMsg:
		if !a.jobLog.IsVisible() || msg.Epoch != a.jobLogEpoch {
			return a, nil // closed or re-opened on another job since this read started
		}
		a.jobLog.SetLines(msg.Lines)
		return a, nil
	case jobLogRefreshTickMsg:
		// The statsRefreshTickMsg discipline: one chain per open, re-armed
		// here only, dropped once its open is over. It keeps reading after
		// the job turns terminal — an A S recovery runs on a job that is not
		// active and reports through this very log.
		if !a.jobLog.IsVisible() || msg.Epoch != a.jobLogEpoch || a.OnGetJobLogs == nil {
			return a, nil
		}
		return a, tea.Batch(a.fetchJobLogCmd(msg.Epoch, a.jobLog.JobID()), jobLogRefreshTick(msg.Epoch))

	case deleteClientTokenResultMsg:
		if msg.Err != "" {
			a.clientTokensDlg.SetError(msg.Err)
		} else {
			a.clientTokensDlg.RemoveToken(msg.ID)
			a.clientTokensDlg.feedbackMsg = "Revoked"
		}
		return a, nil

	case ffmpegPrepareResultMsg:
		if msg.Err != "" {
			a.ffmpegCheck.SetInstallResult(fmt.Sprintf("Install failed: %s", msg.Err), true)
		} else if msg.NeedsElevation {
			// Show script review mode
			a.ffmpegCheck.ShowReview(msg.Script, msg.Token)
		} else {
			// Ran directly (already elevated) — verify
			a.ffmpegCheck.beginVerify()
			return a, a.ffmpegCheckCmd("")
		}
		return a, nil

	case ffmpegConfirmResultMsg:
		if msg.Err != "" {
			a.ffmpegCheck.SetInstallResult(fmt.Sprintf("Install failed: %s", msg.Err), true)
		} else {
			// Elevated install succeeded — verify FFmpeg is available
			a.ffmpegCheck.beginVerify()
			return a, a.ffmpegCheckCmd("")
		}
		return a, nil

	case ffmpegMenuActionMsg:
		// Menu action resolved from huh form completion on a non-key cycle —
		// dispatch exactly like the equivalent HandleKey action string.
		switch {
		case msg.Action == "skip":
			a.ffmpegCheck.Close()
		case msg.Action == "quit":
			return a, tea.Quit
		case strings.HasPrefix(msg.Action, "prepare:"):
			method := strings.TrimPrefix(msg.Action, "prepare:")
			return a, tea.Batch(a.ffmpegPrepareCmd(method), spinnerTickCmd(a.ffmpegCheck.spinner))
		}
		// "skip" closed the overlay asynchronously — resume a paused marquee.
		return a, a.ensureMarqueeTicking()

	case ffmpegCheckResultMsg:
		if msg.Valid {
			switch a.ffmpegCheck.mode {
			case ffmpegCustom:
				a.ffmpegCheck.SetCustomResult("Valid: "+msg.Version, true)
			case ffmpegManual:
				a.ffmpegCheck.SetManualResult("Valid: "+msg.Version, true)
			default:
				a.ffmpegCheck.SetInstallResult("FFmpeg installed: "+msg.Version, false)
			}
			// Persist custom/manual FFmpeg path to config. Do the disk write
			// OUTSIDE the configStore lock so TUI renders and apiClient
			// construction aren't stalled behind disk IO. Matches
			// settings_security.go:121-131. Audit reports/tui.md Finding 2.
			if (a.ffmpegCheck.mode == ffmpegCustom || a.ffmpegCheck.mode == ffmpegManual) && msg.Path != "" && a.cfg != nil {
				var saveCb func(*config.MoomboxConfig) error
				var cfgSnapshot *config.MoomboxConfig
				mu := a.configStore.RWMutex()
				mu.Lock()
				a.cfg.Paths.FfmpegPath = msg.Path
				if a.OnSaveConfig != nil {
					saveCb = a.OnSaveConfig
					cfgSnapshot = a.cfg
				}
				mu.Unlock()
				if saveCb != nil {
					// The path stays live on a failed write — the user just
					// validated this ffmpeg and needs it for the rest of the
					// session — but they are told it did not persist, rather
					// than finding it gone after a restart (CORE-4).
					//
					// It has to be told on the OVERLAY: this handler leaves
					// the overlay up ("Press any key to continue" below), and
					// App.View renders the overlay INSTEAD of the dashboard,
					// so the dashboard's feedback line would never be seen —
					// and it self-clears after 3s besides. Folded into
					// msg.Warning before the assignment below, which is the
					// row the overlay already prints, and which would
					// otherwise overwrite anything set here.
					if err := saveCb(cfgSnapshot); err != nil {
						// Capped: the overlay is already 20 rows at the
						// minimum terminal size (60x20), and an uncapped
						// reason — a 300-character path, say — pushed it to
						// 26 and dropped the dismissal hint below the frame.
						// The full text is in moombox.log; OnSaveConfig logs
						// it before returning.
						reason := err.Error()
						if r := []rune(reason); len(r) > maxOverlayReasonRunes {
							reason = string(r[:maxOverlayReasonRunes]) + "…"
						}
						msg.Warning = strings.TrimSpace(msg.Warning +
							"\nFFmpeg path not saved (it will not survive a restart): " + reason)
					}
				}
				// Both outcomes. The path is live for this session either way,
				// so the muxing consumers that captured it at construction
				// (the download orchestrator, the trim service) must get it
				// either way: OnSaveConfig's own hot-reload block is skipped
				// on a save error, deliberately, because the settings panel
				// rolls its config back after that callback returns. On the
				// success path this re-applies the identical value.
				if a.OnFfmpegPathChange != nil {
					a.OnFfmpegPathChange(msg.Path)
				}
			}
			a.ffmpegCheck.warning = msg.Warning
			a.ffmpegCheck.successDismiss = true
		} else {
			switch a.ffmpegCheck.mode {
			case ffmpegCustom:
				a.ffmpegCheck.SetCustomResult("Invalid: ffmpeg not found at this path", false)
			case ffmpegManual:
				a.ffmpegCheck.SetManualResult("Invalid: ffmpeg not found at this path", false)
			default:
				a.ffmpegCheck.SetInstallResult("FFmpeg installed but not found on PATH. Restart may be needed.", true)
			}
		}
		return a, nil

	case channelResolvedMsg:
		// Both channel editors resolve through resolveChannelCmd; each
		// discards an answer it is not waiting for.
		a.settings.HandleChannelResolved(msg.Input, msg.ID, msg.Name, msg.Platform, msg.Err)
		a.setupWiz.HandleChannelResolved(msg.Input, msg.ID, msg.Name, msg.Platform, msg.Err)
		return a, nil

	case channelRemovalSummaryMsg:
		a.settings.HandleChannelRemovalSummary(msg.ID, msg.Info, msg.Err)
		return a, nil

	case channelJobsPrunedMsg:
		a.setFeedbackWithSeverity(channelJobsPrunedFeedback(msg))
		return a, nil

	case testNotificationResultMsg:
		// Route into the settings overlay's status line — the overlay
		// covers the main feedback line while it's open.
		if a.settings.IsVisible() {
			a.settings.SetNotifTestResult(msg.Err)
		} else if msg.Err != "" {
			a.setFeedback("Test notification failed: " + msg.Err)
		} else {
			a.setFeedback("Test notification delivered")
		}
		return a, nil

	case setupSaveResultMsg:
		if msg.Err != "" {
			a.setupWiz.saving = false
			a.setupWiz.pendingConfig = nil
			a.setupWiz.errorMsg = fmt.Sprintf("Failed to save: %v", msg.Err)
			return a, nil
		}
		// Save succeeded — mark setup complete for onboarding nudge, then trigger restart
		a.taskList.JustCompletedSetup = true
		a.setupWiz.Close()
		if a.setupWiz.OnRestart != nil {
			onRestart := a.setupWiz.OnRestart
			return a, safeCmd(func() tea.Msg {
				onRestart()
				return tea.QuitMsg{}
			})
		}
		return a, nil

	case setupCookieFinishMsg:
		// Update both platform flags — extraction may detect cookies for either
		// platform regardless of which was targeted (matches Web UI behavior).
		if msg.Result.YouTubeAccepted {
			a.setupWiz.cookieYTDone = true
		}
		if msg.Result.TwitchAccepted {
			a.setupWiz.cookieTWDone = true
		}
		a.setupWiz.resetCookieFlow()
		// Four arms where there were three, because acceptance and verification
		// are different facts and the wizard was rendering only the first.
		//
		// FinishSetup accepts a sign-in the user just completed even when the
		// site could not answer — a 429 or a DNS blip is not evidence against a
		// login that happened thirty seconds ago. That is the right call, but
		// reporting it as "configured" states a verification that never
		// happened. Its mirror image is the extraction whose cookies cannot
		// form an authenticated request at all: not accepted, and NOT "no login
		// detected" either, because a login plainly was detected — it just did
		// not yield credentials that can sign a request.
		//
		// Wording follows the R F chord's three-way split above: only a
		// conclusive verdict says "failed", and everything that did not find
		// out stops at "could not establish".
		// Each arm writes the PAIR, so the wizard can never show a verdict and
		// its opposite at once.
		switch {
		case msg.Err != "":
			a.setupWiz.errorMsg, a.setupWiz.successMsg = msg.Err, ""
		case !msg.Result.YouTubeAccepted && !msg.Result.TwitchAccepted:
			a.setupWiz.errorMsg, a.setupWiz.successMsg = setupCookieRejectedMessage(msg.Platform, msg.Result), ""
		default:
			var parts []string
			if msg.Result.YouTubeAccepted {
				parts = append(parts, setupCookieAcceptedMessage("YouTube", msg.Result.YouTube))
			}
			if msg.Result.TwitchAccepted {
				parts = append(parts, setupCookieAcceptedMessage("Twitch", msg.Result.Twitch))
			}
			verdict := strings.Join(parts, "; ")
			// BOTH surfaces, and that is the decision rather than an oversight.
			// The wizard's own line is what the operator reads while the
			// overlay stands — app_layout.go draws nothing else — and the 3 s
			// feedback line is what they read if they close it immediately.
			// Holding the message until the overlay closes would need a
			// pending-feedback field and a close hook to drain it: a mechanism
			// built to contain a mechanism, for a line that costs nothing to
			// set twice.
			a.setupWiz.errorMsg, a.setupWiz.successMsg = "", verdict
			a.setFeedback(verdict)
		}
		return a, nil

	case clipboardResultMsg:
		// The OS helper came back. Only a REPORTED copy upgrades the
		// wording; a helper that declined or failed leaves the OSC 52 hedge
		// the press already set, which is still the whole truth.
		//
		// Guarded on the hedge still being the line on screen: the helper is
		// bounded at three seconds, and the operator may have pressed
		// something else in the meantime — a late upgrade must not overwrite
		// a newer message (and must not resurrect a line that has already
		// expired).
		if msg.Copied && a.feedback.msg == clipboardFeedback(msg.URL, true) {
			a.setFeedback(clipboardFeedback(msg.URL, false))
		}
		return a, nil

	case panicRecoveryMsg:
		// Clear setup wizard async state if a panic occurred during save or cookie extraction
		if a.setupWiz.IsVisible() && (a.setupWiz.saving || a.setupWiz.cookieFinishing) {
			a.setupWiz.saving = false
			a.setupWiz.pendingConfig = nil
			a.setupWiz.resetCookieFlow()
			a.setupWiz.errorMsg = msg.Text
		} else {
			// A recovered panic is an error whatever its text says; unstated,
			// "unexpected error: ..." matched nothing and drew in success green.
			a.setFeedbackWithSeverity(msg.Text, severityError)
		}
		return a, nil

	case tea.KeyPressMsg:
		var cmds []tea.Cmd
		// Not while a notice has replaced the screen: a key must not type
		// into, or scroll, what is hidden (keyReachesComponents).
		if a.keyReachesComponents(msg) {
			if cmd := a.routeComponentMsg(msg); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		_, cmd := a.handleKey(msg)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		// Navigation may have selected a job with an overflowing title.
		if cmd := a.ensureMarqueeTicking(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		// A key that closed an overlay puts the panels back on screen: go
		// back to the fast progress class now, not on the next idle tick.
		if cmd := a.ensureProgressTicking(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		return a, tea.Batch(cmds...)

	case tea.MouseMsg:
		model, cmd := a.handleMouse(msg)
		// A click can move the selection onto a long title.
		if mCmd := a.ensureMarqueeTicking(); mCmd != nil {
			cmd = tea.Batch(cmd, mCmd)
		}
		// A click can close an overlay too (the Settings buttons, the action
		// menu): same upshift as the key case above.
		if pCmd := a.ensureProgressTicking(); pCmd != nil {
			cmd = tea.Batch(cmd, pCmd)
		}
		return model, cmd

	default:
		// Route spinner ticks and other component messages to active dialogs
		if cmd := a.routeComponentMsg(msg); cmd != nil {
			return a, cmd
		}
	}

	return a, nil
}

// cookieRecheckFeedback words one R C result.
//
// TWO PARTS, and the split is what keeps the shared sentence shared. The lead
// is cookies.RecheckReport verbatim — the Web dashboard renders the identical
// string for the identical gesture, and both copies are pinned against that
// function — so nothing here may reword it. The reason, when there is one, is
// APPENDED after it: a suffix cannot change the sentence a mutation test
// compares, and a healthy check produces no suffix at all, so the pinned
// string is what an operator with working cookies still sees.
//
// A reason is rendered for any ACTIVE platform that has one, whatever the
// verdict. Until Arc 10 the gate was RefreshUnknown as well, and that was
// already swallowing one: verdictFromCheck maps ErrAuthCheckNotAttempted to
// RefreshFailed while the error string still rides along, so a jar that is
// configured and can never be signed rendered as a bare "not authenticated"
// with its cause dropped. NoteTwitchAuthLoss adds the second, and its four
// sentences are the only thing separating a missing login cookie from a
// refused one. An OK verdict still carries nothing: see the gate itself for
// why that is a property of the producer rather than a promise from the
// caller.
//
// LastError is a THIRD part, and it is ungated by any verdict on purpose. It
// belongs to the auto-cookie service, not to the check this line reports, and
// it can be non-empty while both verdicts are OK — a browser refresh that
// failed leaves working credentials behind whenever the in-process session
// refresh is still renewing them. That combination is exactly the one an
// operator has no other way to find out about from this key, so it is rendered
// whenever it is set and never inferred from anything else on this message. It
// goes LAST so the row cap eats it before it eats the verdicts.
//
// THE LINE WRAPS, it is not cut to one row. A held profile's LastError names
// the lock to delete by its full path, and that path starts about 175 columns
// in: cut to the width, as this line was until then (fitFeedback), it lost the
// path at 80, 120, 160 and 200 columns alike, so the one fact the sentence was
// written to carry never reached a TUI screen. The caller sets it with
// setWrappedFeedback, and View lays it out with wrapFeedback — up to half the
// terminal's rows (feedbackRowCap), the last one cut with an ellipsis.
//
// AND THE SEVERITY IS STILL RETURNED RATHER THAN LEFT TO THE COLORIZER. It was
// first stated because the old clamp ran here and feedbackColor ran on what
// survived it: at 40 columns the LastError clause — the whole reason the line
// is not green — was truncated away and the line rendered in the SUCCESS
// colour while announcing a recorded failure. Nothing cuts the line before the
// colorizer now, but its scan still ranks by branch order over prose written
// elsewhere (see feedbackSeverity), and every fact the colour depends on is in
// hand here and nowhere after, so the answer is computed here and carried.
func (a *App) cookieRecheckFeedback(msg cookieRecheckResultMsg) (string, feedbackSeverity) {
	var checked []cookies.RecheckedPlatform
	var reasons []string
	// stated starts at the bottom and only ever rises. Each contributing fact
	// raises it independently, so a new one cannot quietly cancel an older —
	// which is the property the substring scan could not offer at all.
	stated := severitySuccess
	consider := func(label string, verdict cookies.RefreshVerdict, reason string) {
		checked = append(checked, cookies.RecheckedPlatform{Label: label, Verdict: verdict})
		switch verdict {
		case cookies.RefreshFailed:
			// Conclusive: the site was reached and refused. The actionable end
			// — re-export the credentials — and the same ruling the fallback
			// scan's "not authenticated" entry encodes for factless callers.
			stated = max(stated, severityError)
		case cookies.RefreshUnknown:
			// "Could not establish" asks for nothing and must not alarm.
			stated = max(stated, severityWarning)
		}
		// Gated on the STRING, not on the verdict, since Arc 10.
		//
		// It was gated on RefreshUnknown on the belief that a conclusive
		// verdict never carries a reason. That was never quite true and is
		// now plainly false — TWO producers write RefreshFailed WITH one:
		//
		//   - The unsignable-jar sentinel. verdictFromCheck maps
		//     ErrAuthCheckNotAttempted to RefreshFailed (deliberately: a jar
		//     that is configured and can never be signed is a permanent,
		//     actionable failure, not uncertainty), while doRefresh still
		//     records the error as the reason. The old gate dropped it, so
		//     "no SAPISIDHASH could be generated" rendered as a bare "not
		//     authenticated" — the one shape in the tree where re-exporting
		//     cookies is exactly the remedy and nothing said so.
		//   - NoteTwitchAuthLoss, since Arc 10, whose five fixed sentences are
		//     the only thing telling the operator WHICH chat-downgrade route
		//     broke. Under the old gate they pressed R C and read "Twitch not
		//     authenticated" with no way to tell a missing login cookie from a
		//     refused one.
		//
		// RefreshOK still carries nothing, and by construction rather than by
		// trust: verdictFromCheck returns OK only when the error is nil, and
		// the reason string IS that error. Testing the string rather than the
		// verdict is what makes that a property of the data instead of a
		// promise from the caller.
		if reason != "" {
			reasons = append(reasons, label+": "+reason)
		}
	}
	if a.statusBar.ytActive {
		consider("YouTube", msg.YouTube, msg.YouTubeReason)
	}
	if a.statusBar.twActive {
		consider("Twitch", msg.Twitch, msg.TwitchReason)
	}
	if len(checked) == 0 {
		// "Cookies: no platforms configured" — an advisory, not a success.
		// Without this arm the empty case would report severitySuccess and
		// render green, where the scan's "no platforms" entry renders yellow.
		stated = max(stated, severityWarning)
	}
	line := cookies.RecheckReport(checked...)
	if len(reasons) > 0 {
		line += " (" + strings.Join(reasons, "; ") + ")"
	}
	if msg.LastError != "" {
		line += " | Last cookie error: " + msg.LastError
		// AT LEAST warning, whatever the verdicts said. A recorded failure is
		// something to act on even beside two healthy platforms, and this is
		// the fact the row cap cuts first. Never more than warning: what was
		// recorded is a fact about a PREVIOUS pass, and the conclusive verdict
		// of THIS one is the only thing that earns red.
		stated = max(stated, severityWarning)
	}
	if health := a.statusBar.sessionHealthLine(); health != "" {
		// The flickering state in words, with the time of the next automatic
		// attempt: the bar's "YT~" has no room for either below its two
		// widest tiers. It asks for nothing, so the severity does not move.
		line += " | " + health
	}
	if msg.Renewal != "" {
		// Last of all, so the row cap takes it before anything above. It
		// states facts and asks for nothing: the severity does not move.
		line += " | " + msg.Renewal
	}
	return line, stated
}

func (a *App) setFeedback(msg string) {
	a.setFeedbackWithSeverity(msg, severityUnstated)
}

// Why the release R N's notes are open on stopped being pending, for
// followPendingRelease: what each arm that clears or replaces
// a.updateAvailable knows of it.
const (
	pendingGoneElsewhere = "skipped, applied or withdrawn elsewhere"
	pendingGonePulled    = "a check found it withdrawn"
	pendingGoneApplied   = "applied, restarting"
	pendingGoneSkipped   = "skipped"
)

// followPendingRelease runs wherever a.updateAvailable is cleared or
// replaced. Notes open beside a pending update (R N) whose release is no
// longer the pending one kept their footer offering U and S, and both did
// nothing: the keys' tag gate (handleKey) refuses them for a release other
// than the one pending. The footer now drops them and the overlay says why
// (withdraw) — gone is the reason when nothing is pending; a newer release
// pending in its place is named — and so does the feedback line, for the
// main screen once the notes close. Not while the overlay's own S on that
// release is out: the skip announces the clear before it answers, and its
// answer closes the notes with its own line.
func (a *App) followPendingRelease(gone string) {
	o := a.releaseNotesPopup
	if o == nil || !o.isOpen() || !o.pending || o.skipping == o.tag {
		return
	}
	if a.updateAvailable != nil && a.updateAvailable.TagName == o.tag {
		return
	}
	notice, line := "No longer pending — "+gone, o.tag+" is no longer pending — "+gone
	if a.updateAvailable != nil {
		next := a.updateAvailable.TagName
		notice = "No longer pending — " + next + " is; close and R N for its notes"
		line = o.tag + " is no longer pending — " + next + " is; R N for its notes"
	}
	o.withdraw(notice)
	a.setFeedback(line)
}

// feedbackRowHold is how long one row of the feedback line stays up: the 3 s
// every line has always had. A wrapped line gets it once per row it takes.
const feedbackRowHold = 3 * time.Second

// setFeedbackWithSeverity is setFeedback for a composer that KNOWS how alarming
// its line is, rather than leaving feedbackColor to infer it from the finished
// prose. See feedbackSeverity for why the inference is not good enough on the
// one line that carries it.
func (a *App) setFeedbackWithSeverity(msg string, stated feedbackSeverity) {
	a.feedback = appFeedback{msg: msg, sev: stated, until: time.Now().Add(feedbackRowHold)}
}

// setWrappedFeedback is setFeedbackWithSeverity for a line that must be read
// whole: View wraps it onto as many rows as it needs (wrapFeedback) rather
// than cutting it to one, and it stays up feedbackRowHold per row, so a block
// naming a path to delete is up long enough to be read and copied, where the
// 3 s a one-row line gets is not.
//
// For a line carrying a sentence written elsewhere whose tail is the part to
// act on: R C's line, whose LastError names a held profile's lock, R F's
// held-profile arm, which is that sentence, and R F's error arm, which carries
// whatever other sentence the pass failed with — and A Z's outcome line, the
// import's note naming the files it re-adopted or renamed. Every other line
// keeps the one ellipsized row — their prose is bounded, and tests pin it cut.
//
// It takes the pair in the order cookieRecheckFeedback returns it, so the call
// site reads `a.setWrappedFeedback(a.cookieRecheckFeedback(msg))` and the
// message and the fact about it cannot be assembled apart.
//
// The rows are counted at the size the terminal has now. Below the first
// WindowSizeMsg there is no size, and the line is held as one row.
func (a *App) setWrappedFeedback(msg string, stated feedbackSeverity) {
	rows := len(wrapFeedback(msg, a.width, feedbackRowCap(a.height)))
	a.feedback = appFeedback{
		msg: msg, sev: stated, wrap: true,
		until: time.Now().Add(time.Duration(rows) * feedbackRowHold),
	}
}

func (a *App) setFeedbackWithDuration(msg string, d time.Duration) {
	// severityUnstated by construction rather than by an explicit reset: every
	// one of these is a chord message whose severity the scan reads correctly,
	// and the whole value is replaced, so the previous line's stated fact
	// cannot survive into this one.
	a.feedback = appFeedback{msg: msg, until: time.Now().Add(d)}
}

// clearFeedback takes the transient line down now.
//
// The whole value, including the severity: a line that is not on screen has no
// severity, and leaving one behind was the "harmless by convention" half of
// the invariant the struct exists to make structural. Rendering is unchanged —
// viewMain reads msg alone, and the tick's expiry branch is simply not reached
// once until is zero.
func (a *App) clearFeedback() {
	a.feedback = appFeedback{}
}

// hasDisplayChange reports whether a change may move anything the task-list
// row or the detail panel shows, so that the held row is replaced and both
// are rebuilt: every change but a progress tick (database.IsProgressOnlyChange,
// the predicate the dashboard's job_update / job_progress split reads).
//
// It was an allow-list of twelve columns, the field-by-field compare that
// JobChange.Changes replaced (audit reports/tui.md F20), and a column the TUI
// shows that the list left out kept the held row stale until the next full
// snapshot. A single-job A W writes watched and resume_position: the row
// kept Watched=false, so the dim dot never appeared, and the next A W
// computed !job.Watched from it and marked the job watched again — one job
// could never be unmarked. A quality split's twitch_quality and a VOD's
// resolution, each written alone, went stale the same way.
//
// The tick is the one change kept off this path: it lands ~60 times a second
// per download and flows through progressStore, and its Job is the slim row
// the database reads back without gaps, trims and parts (database.JobChange)
// — the held row, replaced with it, would lose them.
func hasDisplayChange(changes []string) bool {
	return !database.IsProgressOnlyChange(changes)
}

// tallyColumns is the set of database column names the STATUS BAR's stored
// tally derives from: tallyJobs reads Job.Status for the active counter, and
// parkedCookieJobs reads Job.Status and Job.Platform for the B1 parked badge.
//
// The gate below stays nested inside the hasDisplayChange branch, which every
// change but a progress tick reaches, and neither column is a progress one.
//
// Why a named set rather than the two keys spelled out at the call site, which
// is what this replaces: the gate is coupled to what tallyJobs and
// parkedCookieJobs actually read, and nothing checked that coupling. A new
// field in barJobCounts would have left the bar frozen for whatever column
// feeds it, silently. TestTallyColumnsMatchWhatTheTallyReads now pins the set
// in both directions against the derivation itself.
//
// platform earns its place even though nothing emits it: parkedCookieJobs
// reads it, so it is a real input, and dropping it because no writer exists
// today is the exact mutant that test names.
var tallyColumns = map[string]struct{}{
	"status":   {},
	"platform": {},
}

// hasTallyChange reports whether any column in changes is one the status
// bar's stored tally derives from. The twin of hasDisplayChange, and the gate
// on the one SetJobs call in handleJobUpdate.
func hasTallyChange(changes []string) bool {
	for _, col := range changes {
		if _, ok := tallyColumns[col]; ok {
			return true
		}
	}
	return false
}

// isProgressTerminal reports the statuses that must NOT hold a progress-store
// entry: the download is over (or parked), so there is no live progress to
// render and the fast tick has nothing to rebuild for the job. One predicate,
// three readers — the full-list snapshot, the JobAdded path, and the update
// path — because the entry leaked whenever any one of them disagreed.
//
// Not Job.IsTerminal(): COOKIES? is a park rather than a completed lifecycle,
// and the entry has always been dropped for it too.
func isProgressTerminal(s database.JobStatus) bool {
	return isCompletedStatus(s) || s == database.StatusError || s == database.StatusCookies
}

// appliedJobVersions is the newest database.Job.Version applied for one job,
// held apart for its two stores. row is the write whose Job the task list
// holds; progress is the write whose progress columns the progress store
// holds, a tick's or a whole row's, so it is never below row.
//
// They are apart because a tick is applied to the progress store alone. One
// number for both let a tick that overtook a write — the write's event
// reaching the TUI after the next tick's, though the tick's row already held
// it — mark the write stale: the tick does not replace the held row, the
// write was dropped, and a quality split's twitch_quality or a rename stayed
// off the row until a resync.
type appliedJobVersions struct {
	row      uint64
	progress uint64
}

// staleJobUpdate reports whether job is an older write than one already
// applied to the store it would update: for a progress tick, the progress
// store, and for any other write, the held row. A newer tick says nothing
// about the title, quality or anything else a tick does not write, so it
// never makes a write stale. A row with no version (0: read rather than
// written) makes no claim and is never stale.
//
// A write at or below the snapshot floor is stale for both stores, and for a
// job the snapshot did not hold as well (it was deleted before the snapshot
// was read): see raiseJobVersionFloor.
func (a *App) staleJobUpdate(job *database.Job, tick bool) bool {
	if job.Version == 0 {
		return false
	}
	if job.Version <= a.snapshotFloor {
		return true
	}
	applied := a.jobVersions[job.ID]
	if tick {
		return job.Version <= applied.progress
	}
	return job.Version <= applied.row
}

// raiseJobVersionFloor records what a full snapshot covers. msg.Floor is a
// write version the snapshot is at least as new as (JobsUpdateMsg), so every
// job in it has that version applied to both of its stores, and every event
// still queued from before the snapshot was read is dropped by staleJobUpdate
// instead of being put back over it. Without this, the events a stalled TUI
// had not yet read were applied after the catch-up snapshot: a tick queued
// before a dropped Finished write counted the job active again for good, and
// a queued Muxing write put the row itself back.
//
// Entries of jobs the snapshot does not hold are dropped: those jobs are
// gone. A Floor of 0 claims nothing and changes nothing.
func (a *App) raiseJobVersionFloor(msg JobsUpdateMsg) {
	if msg.Floor == 0 {
		return
	}
	if msg.Floor > a.snapshotFloor {
		a.snapshotFloor = msg.Floor
	}
	versions := make(map[string]appliedJobVersions, len(msg.Jobs))
	for _, j := range msg.Jobs {
		applied := a.jobVersions[j.ID]
		applied.row = max(applied.row, msg.Floor)
		applied.progress = max(applied.progress, msg.Floor)
		versions[j.ID] = applied
	}
	a.jobVersions = versions
}

// noteJobVersion records job's version as applied: to the progress store
// always, as every Job carries the progress columns, and to the row unless
// it is a tick's. It reports whether the progress columns were the newest
// yet, so an older write that still replaces the row leaves the progress
// store with the newer tick's values.
func (a *App) noteJobVersion(job *database.Job, tick bool) (progressFresh bool) {
	if job.Version == 0 {
		return true
	}
	applied := a.jobVersions[job.ID]
	if !tick && job.Version > applied.row {
		applied.row = job.Version
	}
	progressFresh = job.Version > applied.progress
	if progressFresh {
		applied.progress = job.Version
	}
	a.jobVersions[job.ID] = applied
	return progressFresh
}

func (a *App) handleJobUpdate(ev *database.JobChange) {
	job := ev.Job
	tick := !hasDisplayChange(ev.Changes)
	if a.staleJobUpdate(job, tick) {
		return
	}
	progressFresh := a.noteJobVersion(job, tick)

	// Progress store: terminal rows are DELETED rather than written, on every
	// update and not only on the transition. The old code Set unconditionally
	// and deleted only when the status changed, so any later write to an
	// already-terminal row (A W's watched toggle, a filename fixup) resurrected
	// the entry that the transition had just dropped.
	//
	// Left alone by a write older than a tick already applied: the tick's
	// progress columns are the newer ones, and the write still replaces the
	// row below.
	if progressFresh {
		if isProgressTerminal(job.Status) {
			a.progressStore.Delete(job.ID)
		} else {
			a.progressStore.Set(job.ID, &ProgressData{
				Progress:          job.Progress,
				Percent:           job.Percent,
				Speed:             job.Speed,
				ETA:               job.ETA,
				LastVideoSeq:      job.LastVideoSeq,
				LastAudioSeq:      job.LastAudioSeq,
				TotalVideoSeq:     job.TotalVideoSeq,
				TotalAudioSeq:     job.TotalAudioSeq,
				TotalChatMessages: job.TotalChatMessages,
				ChatStatus:        job.ChatStatus,
			})
		}
	}

	// Replace the held row and rebuild the task-list row + detail panel for
	// every change but a progress tick. Ticks (~60/sec per download) flow
	// through progressStore, need no list rebuild, and carry a row without
	// its child rows (hasDisplayChange).
	if !tick {
		a.taskList.UpdateJob(job)
		// Re-tally the status bar. UpdateJob replaces the element in the
		// slice the bar's jobs ALIAS (TaskListModel.Jobs returns the live
		// storage), and StatusBarModel no longer walks that slice per frame —
		// it reads a tally SetJobs stores. Without this the Active: counter
		// and the B1 parked-COOKIES? badge freeze at whatever the last
		// snapshot / add / delete left behind, indefinitely on a quiet
		// install.
		//
		// Gated on tallyColumns — exactly the columns tallyJobs and
		// parkedCookieJobs derive from — so a real transition costs one walk
		// and a progress tick costs none: it never reaches this branch at
		// all, and the gate keeps every other column that does (title,
		// filename, watched, …) off the tally too. The
		// set is a named home rather than two keys typed out here so the
		// coupling to the derivation is checkable; status is the key that
		// fires in practice.
		//
		// handleTrimsChanged is the other UpdateJob caller and deliberately
		// has no such call: a trim write touches neither column.
		if hasTallyChange(ev.Changes) {
			a.statusBar.SetJobs(a.taskList.Jobs())
		}
		// Refresh details from whatever is selected now — the update may
		// have moved the job out of the visible (filtered) set, landing
		// the selection on a different row.
		a.updateSelectedJob()
	}

	// Only run status-transition logic when status actually changed
	prevStatus, exists := a.statusMap[job.ID]
	if !exists || prevStatus != job.Status {
		a.statusMap[job.ID] = job.Status

		// Update terminal title on status change
		a.updateTerminalTitle()
	}
}

// handleJobAdded applies a JobAdded lifecycle event from the database.
// AddJob fires this in place of the legacy OnJobsChange full-list
// dispatch, so the TUI just appends to its existing state instead of
// clearing + rebuilding from a fresh snapshot.
//
// Initialises the per-job state mirrors that the existing JobsUpdateMsg
// handler would have set during a full rebuild (statusMap entry,
// progressStore entry seeded from the job's current fields), then
// appends the row through TaskListModel.AddJob (a no-op if the row
// is already present from a prior SetJobs initial-list snapshot).
// DECISIONS #21 consumer migration.
func (a *App) handleJobAdded(ev *database.JobAdded) {
	if ev == nil || ev.Job == nil {
		return
	}
	job := ev.Job
	// An add from before a full snapshot was read is in that snapshot, or
	// its job was deleted before it: either way the snapshot has the last
	// word, and applying the add would put the job's first status back in
	// the status map and the progress store (see raiseJobVersionFloor).
	if job.Version != 0 && job.Version <= a.snapshotFloor {
		return
	}
	// Otherwise never dropped, however old: the row has to exist. An update
	// that overtook it found no row to apply to, so nothing newer is lost.
	a.noteJobVersion(job, false)

	// Existing app already has data → user has used the app before; the
	// new-job arrival is enough to dismiss the newcomer hint (matches
	// the JobsUpdateMsg handler's behaviour for non-empty lists).
	a.seenChordHint = true

	a.statusMap[job.ID] = job.Status
	// Same rule as the snapshot loop: an imported Finished row gets no entry.
	if !isProgressTerminal(job.Status) {
		a.progressStore.Set(job.ID, &ProgressData{
			Progress:          job.Progress,
			Percent:           job.Percent,
			Speed:             job.Speed,
			ETA:               job.ETA,
			LastVideoSeq:      job.LastVideoSeq,
			LastAudioSeq:      job.LastAudioSeq,
			TotalVideoSeq:     job.TotalVideoSeq,
			TotalAudioSeq:     job.TotalAudioSeq,
			TotalChatMessages: job.TotalChatMessages,
			ChatStatus:        job.ChatStatus,
		})
	}
	a.taskList.AddJob(job)
	a.statusBar.SetJobs(a.taskList.Jobs())
	a.actionMenu.SetJobs(a.taskList.Jobs())
	// The insert re-sorts the list — refresh the detail panel from the
	// (possibly relocated) selection like the other lifecycle handlers.
	a.updateSelectedJob()

	// Update terminal title — adding a new job may change the
	// active-stream count shown in the title.
	a.updateTerminalTitle()
}

// handleJobDeleted applies a JobDeleted lifecycle event from the
// database. DeleteJob no longer fires OnJobsChange post-DECISIONS-#21
// migration, so the TUI removes the row surgically here instead of
// rebuilding the whole task list from a fresh snapshot.
//
// Drops the per-job entries from progressStore + statusMap, removes
// the row from taskList, and refreshes the detail panel if the
// deleted job was selected (the SelectedJob() call returns the next
// row that takeover-selection landed on after the removal — or nil
// if the list is now empty).
func (a *App) handleJobDeleted(ev *database.JobDeleted) {
	if ev == nil || ev.JobID == "" {
		return
	}
	a.progressStore.Delete(ev.JobID)
	delete(a.statusMap, ev.JobID)
	delete(a.jobVersions, ev.JobID)
	a.taskList.RemoveJob(ev.JobID)
	a.statusBar.SetJobs(a.taskList.Jobs())
	a.actionMenu.SetJobs(a.taskList.Jobs())
	// Refresh detail panel: SelectedJob may have moved to a different
	// row (or be nil if the list is empty). updateSelectedJob handles
	// both cases.
	a.updateSelectedJob()
	a.updateTerminalTitle()
	a.closeJobLogOfDeletedJob(ev.JobID)
}

// closeJobLogOfDeletedJob closes the O L overlay when the job it shows is
// gone, as the dashboard closes its job dialog on job_deleted. The job's log
// buffer goes with its row (ClearJobLogs, which the bulk channel prune runs
// for each row it deletes), so the next read would blank the page the
// operator was reading with nothing on screen to say why. Retiring the epoch
// drops the session's refresh chain and any read still in flight.
func (a *App) closeJobLogOfDeletedJob(jobID string) {
	if !a.jobLog.IsVisible() || a.jobLog.JobID() != jobID {
		return
	}
	a.jobLog.Close()
	a.jobLogEpoch++
	a.setFeedbackWithSeverity("Job log closed: the job was deleted", severityWarning)
}

// handleTrimsChanged applies a TrimsChanged lifecycle event from the
// database. The forwarder in tui_wiring already re-fetched the job so
// its Trims field is current; we just slot the refreshed pointer into
// the task list (UpdateJob is idempotent on no-display-change rows
// but updates the cached *Job so future selections render the new
// trim list) and refresh the detail panel if the job is selected.
//
// AddTrim/DeleteTrim no longer fire OnJobsChange post-DECISIONS-#21
// migration; this handler is the only path that surfaces trim
// mutations to the TUI.
func (a *App) handleTrimsChanged(job *database.Job) {
	if job == nil {
		return
	}
	// This is the SECOND UpdateJob bypass of statusBar.SetJobs, and unlike
	// handleJobUpdate's it needs no gate: UpdateJob replaces the element in
	// the slice the status bar's jobs alias, but a trim write touches neither
	// Status nor Platform — the only two columns tallyJobs derives from — so
	// the stored tally is still correct. See handleJobUpdate's gate for the
	// case that is not.
	a.taskList.UpdateJob(job)
	if sel := a.taskList.SelectedJob(); sel != nil && sel.ID == job.ID {
		a.details.SetJob(job)
	}
	// Refresh the trim dialog's list when it's open for this job (mirrors
	// the JobsUpdateMsg handler) — otherwise an open dialog shows stale
	// trims after an add/delete lands through this path.
	if a.trimDlg.IsVisible() && a.trimDlg.JobID() == job.ID {
		a.refreshTrimList(job)
	}
}

func (a *App) updateSelectedJob() {
	job := a.taskList.SelectedJob()
	a.details.SetJob(job)
	// After SetJob: it clears the previous job's summary on a switch, and
	// SetAsides is a no-op when nothing changed.
	a.details.SetAsides(a.asidesFor(job))
	a.details.SetGapFill(a.gapFillFor(job))
	a.details.SetSetAsideArchives(a.setAsideArchivesFor(job))
}

// setAsideArchivesFor is the archives set aside for job, for the details
// panel: the last answer for this job, and never a disk read. The probe
// (JobSetAsideArchives: a row read and one or two directory reads of the
// output tree, which can be a slow or unreachable volume) runs in a command.
// A job the cursor comes to is asked about once the cursor has rested on it
// for setAsideSelectDelay, so holding an arrow key down a long list starts
// one probe, not one per row. A status change of the selected job is asked
// about at once, and once more setAsideReaskDelay later; nothing asks
// periodically. An active job is asked too: the files are in the output
// tree, not its staging, and the new recording is when the operator looks
// for them.
//
// The same job in a new status keeps showing its last answer until the new
// one arrives; another job shows none.
func (a *App) setAsideArchivesFor(job *database.Job) []SetAsideArchiveEntry {
	if job == nil || a.JobSetAsideArchives == nil {
		if a.setAsideJobID != "" {
			a.setAsideJobID, a.setAsideStatus, a.setAsideCache = "", "", nil
			a.setAsideGen++
		}
		return nil
	}
	if a.setAsideJobID == job.ID && a.setAsideStatus == job.Status {
		return a.setAsideCache
	}
	statusChange := a.setAsideJobID == job.ID
	a.setAsideJobID, a.setAsideStatus = job.ID, job.Status
	a.setAsideGen++
	gen := a.setAsideGen
	if !statusChange {
		a.setAsideCache = nil
		a.setAsideCmds = append(a.setAsideCmds, tea.Tick(setAsideSelectDelay, func(time.Time) tea.Msg {
			return setAsideSelectMsg{Gen: gen}
		}))
		return nil
	}
	a.setAsideCmds = append(a.setAsideCmds, a.setAsideProbeCmd(job.ID, gen),
		tea.Tick(setAsideReaskDelay, func(time.Time) tea.Msg {
			return setAsideReaskMsg{Gen: gen}
		}))
	return a.setAsideCache
}

// setAsideSelectDelay is how long the cursor rests on a job before its
// set-aside archives are asked for. A variable so a test need not wait for
// it; production never assigns it.
var setAsideSelectDelay = 120 * time.Millisecond

// setAsideReaskDelay is how long after a status change of the selected job
// its set-aside archives are asked for once more. A Reinitialize writes the
// new status, which is what the panel hears, before it renames the archive
// aside: the ask the status change starts can read the directory in between.
// A variable so a test need not wait for it; production never assigns it.
var setAsideReaskDelay = 2 * time.Second

// setAsideProbeCmd asks JobSetAsideArchives for jobID off the update
// goroutine. The callback and the IDs are captured here; the closure touches
// no App field.
func (a *App) setAsideProbeCmd(jobID string, gen int) tea.Cmd {
	fn := a.JobSetAsideArchives
	return safeCmd(func() tea.Msg {
		return setAsideArchivesMsg{JobID: jobID, Gen: gen, List: fn(jobID)}
	})
}

// handleSetAsideArchives shows a probe's answer, unless the selection or the
// status has moved on since it was asked (State machines rule 6): every such
// move takes a new generation, so the generation alone decides.
func (a *App) handleSetAsideArchives(msg setAsideArchivesMsg) {
	if msg.Gen != a.setAsideGen {
		return
	}
	a.setAsideCache = msg.List
	if sel := a.taskList.SelectedJob(); sel != nil && sel.ID == msg.JobID {
		a.details.SetSetAsideArchives(msg.List)
	}
}

// handleSetAsideReask starts the one delayed ask after a status change. It
// takes a new generation, so the first ask's answer, should it still be on
// its way from a slow volume, cannot land over this one's.
func (a *App) handleSetAsideReask(msg setAsideReaskMsg) {
	if msg.Gen != a.setAsideGen || a.JobSetAsideArchives == nil {
		return
	}
	a.setAsideGen++
	a.setAsideCmds = append(a.setAsideCmds, a.setAsideProbeCmd(a.setAsideJobID, a.setAsideGen))
}

// handleSetAsideSelect starts the ask for the job the cursor came to, when
// the cursor is still on it and its status has not changed since: either
// took a new generation, and a status change has asked already.
func (a *App) handleSetAsideSelect(msg setAsideSelectMsg) {
	if msg.Gen != a.setAsideGen || a.JobSetAsideArchives == nil {
		return
	}
	a.setAsideCmds = append(a.setAsideCmds, a.setAsideProbeCmd(a.setAsideJobID, a.setAsideGen))
}

// gapFillAskInterval is the most often JobGapFill is asked about one job and
// status: updateSelectedJob runs on every progress update, and the answer for
// a running capture reads staging. The dashboard's twin is GAP_FILL_REASK_MS
// (web/public/modules/job-details.js). A variable so a test need not wait ten
// seconds; production never assigns it.
var gapFillAskInterval = 10 * time.Second

// gapFillFor is job's gap-fill for the details panel: the last answer, and
// never a disk read. JobGapFill is asked in a command, only for a Downloading
// or Finished live Twitch job, the only kinds that have one: at once when the
// job or its status changes, then at most once per gapFillAskInterval. A
// refresh held back by that limit leaves one settle tick, so the state a
// quiet job ends in is read too.
func (a *App) gapFillFor(job *database.Job) *GapFillView {
	if job == nil || a.JobGapFill == nil || job.Platform != "twitch" || job.IsVod ||
		(job.Status != database.StatusFinished && job.Status != database.StatusDownloading) {
		if a.gapFillJobID != "" {
			a.gapFillJobID, a.gapFillStatus, a.gapFillCache = "", "", nil
			a.gapFillGen++
			a.gapFillTick = false
		}
		return nil
	}
	if a.gapFillJobID != job.ID || a.gapFillStatus != job.Status {
		a.gapFillJobID, a.gapFillStatus, a.gapFillCache = job.ID, job.Status, nil
		a.gapFillGen++
		a.gapFillTick = false
		a.askGapFill()
		return nil
	}
	if wait := gapFillAskInterval - time.Since(a.gapFillAskedAt); wait <= 0 {
		a.askGapFill()
	} else if !a.gapFillTick {
		a.gapFillTick = true
		gen := a.gapFillGen
		a.setAsideCmds = append(a.setAsideCmds, tea.Tick(wait, func(time.Time) tea.Msg {
			return gapFillReaskMsg{Gen: gen}
		}))
	}
	return a.gapFillCache
}

// askGapFill queues JobGapFill for the job gapFillFor settled on, and notes
// when. The callback and the IDs are captured here; the command touches no
// App field.
func (a *App) askGapFill() {
	a.gapFillAskedAt = time.Now()
	fn, jobID, gen := a.JobGapFill, a.gapFillJobID, a.gapFillGen
	a.setAsideCmds = append(a.setAsideCmds, safeCmd(func() tea.Msg {
		return gapFillMsg{JobID: jobID, Gen: gen, View: fn(jobID)}
	}))
}

// handleGapFill shows an answer, unless the selection or the status has moved
// on since it was asked (State machines rule 6): the generation decides.
func (a *App) handleGapFill(msg gapFillMsg) {
	if msg.Gen != a.gapFillGen {
		return
	}
	a.gapFillCache = msg.View
	if sel := a.taskList.SelectedJob(); sel != nil && sel.ID == msg.JobID {
		a.details.SetGapFill(msg.View)
	}
}

// handleGapFillReask asks once more when the held-back refresh's tick comes,
// unless the limit has been met by an ask since or the panel moved on.
func (a *App) handleGapFillReask(msg gapFillReaskMsg) {
	a.gapFillTick = false
	if msg.Gen != a.gapFillGen || a.JobGapFill == nil || a.gapFillJobID == "" ||
		time.Since(a.gapFillAskedAt) < gapFillAskInterval {
		return
	}
	a.askGapFill()
}

// routeComponentMsg forwards tea.Msg to the active dialog's embedded components
// (textinput, viewport). Called before handleKey so that text editing and
// viewport scrolling are processed before structural navigation.
func (a *App) routeComponentMsg(msg tea.Msg) tea.Cmd {
	// The overlay on top owns the message (the registry order: overlays.go).
	// One with no components still blocks the fallthrough, so keys pressed
	// over it never scroll the hidden logs/details viewport underneath.
	if o := a.activeOverlay(); o != nil {
		if o.components == nil {
			return nil
		}
		return o.components(a, msg)
	}
	// Panel viewports (when no dialog visible)
	switch a.focusedPanel {
	case PanelTasks:
		if a.taskList.IsSearching() {
			// Live typing re-filters and moves the cursor to the first match.
			cmd := a.taskList.UpdateSearchInput(msg)
			a.updateSelectedJob()
			return cmd
		}
	case PanelLogs:
		if a.logs.IsSearching() {
			return a.logs.UpdateSearchInput(msg)
		}
		return a.logs.UpdateViewport(msg)
	case PanelDetails:
		return a.details.UpdateViewport(msg)
	}
	return nil
}

// channelDisplayName resolves a configured channel's display name for the
// status bar's backfill indicator, falling back to the raw channel ID for
// channels without a name (or no longer in the config).
func (a *App) channelDisplayName(chID string) string {
	name := chID
	if a.configStore != nil {
		a.configStore.Read(func(c *config.MoomboxConfig) {
			for i := range c.Channels {
				if c.Channels[i].ID == chID {
					if c.Channels[i].Name != "" {
						name = c.Channels[i].Name
					}
					return
				}
			}
		})
	}
	return name
}

// setupCookieAcceptedMessage words a platform the setup ACCEPTED.
//
// Accepted is not verified. The acceptance predicate takes a sign-in the user
// just completed even when the check could not reach the site, so "configured"
// is only true of the conclusive half; the other half has to say what it
// actually knows, which is nothing.
//
// RefreshFailed is unreachable here by construction — the predicate requires
// verifyOK or an attempted verifyUnknown — and is spelled out anyway so a
// future change to that predicate surfaces as wrong copy rather than as a
// conclusive failure quietly rendered in the "could not establish" arm.
func setupCookieAcceptedMessage(platform string, v cookies.RefreshVerdict) string {
	switch v {
	case cookies.RefreshOK:
		return platform + " cookies configured"
	case cookies.RefreshFailed:
		return platform + " cookies saved, but auth verification failed"
	default:
		return platform + " cookies saved, but Moombox could not establish whether they work — " +
			"nothing has been concluded about them"
	}
}

// setupCookieRejectedMessage words a finish that accepted NEITHER platform.
//
// It speaks for the platform the wizard was setting up, because that is the
// one the user just signed in to; the sibling is routinely "failed" for the
// uninteresting reason that it was never part of this setup.
//
// The unknown arm is the one that was missing. Reaching it means credentials
// were extracted and the check never left the process — the jar could not
// produce a cookie header or a SAPISIDHASH — so "no login detected" is the
// wrong advice: a login WAS detected, and it did not yield anything that can
// sign a request. An empty profile reports RefreshFailed for both platforms
// and still gets the original line.
func setupCookieRejectedMessage(platform string, result cookies.SetupResult) string {
	verdict := result.YouTube
	if platform == "twitch" {
		verdict = result.Twitch
	}
	if verdict == cookies.RefreshUnknown {
		return "Cookies were saved, but Moombox could not establish whether they authenticate — " +
			"they cannot form a signed-in request. Try signing in again."
	}
	return "No login detected — try signing in again"
}
