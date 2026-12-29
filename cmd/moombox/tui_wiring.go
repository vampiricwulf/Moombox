package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils/sidecar"
	"github.com/vampiricwulf/Moombox/internal/childproc"
	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/jobstate"
	"github.com/vampiricwulf/Moombox/internal/logger"
	"github.com/vampiricwulf/Moombox/internal/stats"
	"github.com/vampiricwulf/Moombox/internal/tui"
	"github.com/vampiricwulf/Moombox/internal/updater"
	"github.com/vampiricwulf/Moombox/internal/web"
	"github.com/vampiricwulf/Moombox/internal/web/routes"
	"github.com/vampiricwulf/Moombox/internal/worker"
	"github.com/vampiricwulf/Moombox/internal/ythelper"
)

// trimFailureText is what the TUI shows for a Trim Video that failed — on the
// trim dialog's error line, or on the feedback row when the dialog was
// dismissed — split the way the Web trim route splits it: a refusal the
// operator can act on (the job's state, the range, a trim already running)
// as written, and anything else as one fixed line, its detail left to the
// log line OnCreateTrim writes beside it. Written whole, an FFmpeg failure
// carried the stderr tail its error keeps — up to 500 bytes over several
// lines — and the dialog grew past a 24-row terminal, pushing the frame's top
// rows off the screen.
func trimFailureText(err error) string {
	if refused, ok := errors.AsType[*worker.TrimRefusedError](err); ok {
		return refused.Reason
	}
	return "Could not create the trim; the log has the reason"
}

// trimStoppedText reports whether err is a trim stopped rather than broken —
// the operator's stop (S, or the dashboard's Stop) or its job deleted while
// it encoded — and, for the second, why, for the TUI's "Trim stopped: …".
// Neither is a failure: the service sends no trim_error for them.
func trimStoppedText(err error) (stopped bool, why string) {
	switch {
	case errors.Is(err, worker.ErrTrimStopped):
		return true, ""
	case errors.Is(err, worker.ErrTrimJobDeleted):
		return true, "the job was deleted"
	}
	return false, ""
}

// trimStopError is TrimService.StopTrim's error as the TUI shows it: a
// refusal as written (the dashboard's 409 shows the same), a trim no longer
// running as "it has already ended".
func trimStopError(err error) error {
	if err == nil {
		return nil
	}
	if refused, ok := errors.AsType[*worker.TrimRefusedError](err); ok {
		return errors.New(refused.Reason)
	}
	if errors.Is(err, worker.ErrTrimNotFound) {
		return errors.New("the trim has already ended")
	}
	return err
}

// cookieBadgeFor projects one platform's AuthStatus triple onto the status-bar
// tier. Shared by both platforms rather than written twice: the two arms had
// already diverged — YouTube could reach CookiesOnly and Twitch could not,
// because AuthStatus had no HasTwitchCookies to read.
//
// The order is the contract:
//
//   - authenticated wins outright. It is the only state that lets us do
//     authenticated work, and it implies RefreshOK.
//   - an UNREADABLE cookie file reports FILE UNREADABLE, ahead of everything
//     but `authenticated`. It explains every symptom below it, and the two
//     states it used to render as — NONE for a jar that loaded nothing, or
//     UNKNOWN for one holding stale rows — both send the operator to the wrong
//     remedy. `authenticated` still wins: a jar that is doing authenticated
//     work is not a credential problem, whatever a later reload failed to do.
//   - no cookies at all reports NONE, whatever the verdict says. A platform
//     that was never configured is not a platform whose cookies failed, and
//     the check returns a conclusive "not authenticated" for it.
//   - RefreshFailed with cookies present is COOKIES ONLY — the red, always-
//     visible alert. Credentials exist and the site rejected them.
//   - everything else is UNKNOWN: cookies exist and this check learned nothing
//     about them. That is the state that used to fall into CookiesOnly and
//     render a transient network fault as a dead session.
//
// `hasCookies` is the LOOSE predicate on both sides (HasAnyYouTubeAuthCookie /
// HasAnyTwitchAuthCookie), so a half-cleared jar reads as configured rather
// than as never-set-up — see AuthStatus and twitchAuthCookieNames.
func cookieBadgeFor(authenticated, hasCookies, fileUnreadable bool, verdict cookies.RefreshVerdict) tui.CookieStatus {
	switch {
	case authenticated:
		return tui.CookieStatusOK
	case fileUnreadable:
		return tui.CookieStatusFileUnreadable
	case !hasCookies:
		return tui.CookieStatusNone
	case verdict == cookies.RefreshFailed:
		return tui.CookieStatusCookiesOnly
	default:
		return tui.CookieStatusUnknown
	}
}

// cookieBadgesFor is both platforms' status-bar badges for one auth status
// and the auto-cookie relogin flags (keyed by lowercase platform name).
//
// An UNCHECKED status comes first (owner ruling R-H2): the first cookie auth
// check of the process has not answered, every other field is a zero value
// that says nothing, and both badges read Checking. Not None (no cookies),
// and not Relogin either, whatever the flags say: nothing has been concluded
// yet. The dashboard's twin is cookieCheckPending in utils.js.
//
// Otherwise each platform's check is projected by cookieBadgeFor and a relogin
// flag is laid over it. One cookies.txt holds both platforms' rows, so the
// unreadable-file sentinel is platform-independent and both badges read it.
func cookieBadgesFor(auth cookies.AuthStatus, relogin map[string]bool) (yt, tw tui.CookieStatus) {
	if auth.Unchecked() {
		return tui.CookieStatusChecking, tui.CookieStatusChecking
	}
	unreadable := auth.CookieFileError != ""
	yt = cookieBadgeFor(auth.YouTubeAuthenticated, auth.HasYouTubeCookies, unreadable, auth.YouTubeVerification)
	tw = cookieBadgeFor(auth.TwitchAuthenticated, auth.HasTwitchCookies, unreadable, auth.TwitchVerification)
	if relogin["youtube"] {
		yt = tui.CookieStatusRelogin
	}
	if relogin["twitch"] {
		tw = tui.CookieStatusRelogin
	}
	return yt, tw
}

// newTUIResync builds the replay for a dropped TUI job update. The forwarders
// in runTUI send non-blocking on their 100-slot channels and count the drop;
// nothing ever replayed it, so a dropped Downloading->Finished left a stale
// row for the rest of the session while user-interfaces.md claimed a resync
// existed (CORE-6).
//
// The returned func costs one failed compare-and-swap when nothing was
// dropped. When a drop IS pending it takes the flag, fetches a full snapshot
// and pushes it down the full-list channel the TUI already handles; if either
// the fetch or the push fails the flag is re-armed so the next caller tries
// again — clearing it there would turn one dropped update into a permanent
// divergence. Taking the flag first, and calling this only from a forwarder's
// SUCCESSFUL send, is what makes it ONE refresh per streak of drops rather
// than one per dropped message: it is a catch-up, not a poll, and it leaves
// the ~60 Hz forwarding path exactly as it was.
//
// The snapshot carries a version floor (tuiJobSnapshot), which is what lets
// the TUI ignore the older events still queued ahead of it.
func newTUIResync(needed *atomic.Bool, seen *atomic.Uint64, jobsCh chan tui.JobsUpdateMsg, getAll func() ([]*database.Job, error)) func() {
	return func() {
		if !needed.CompareAndSwap(true, false) {
			return
		}
		snap, err := tuiJobSnapshot(seen, getAll)
		if err != nil {
			needed.Store(true)
			return
		}
		select {
		case jobsCh <- snap:
		default:
			needed.Store(true)
		}
	}
}

// noteSeenJobVersion raises seen to v, the Version of a job event a TUI
// forwarder is about to queue or drop. The forwarders call it BEFORE the
// send, so at any moment every event in a TUI channel has a version at or
// below seen. One load on the ~60 Hz path, and one compare-and-swap when the
// version is a new high.
func noteSeenJobVersion(seen *atomic.Uint64, v uint64) {
	for {
		cur := seen.Load()
		if v <= cur || seen.CompareAndSwap(cur, v) {
			return
		}
	}
}

// tuiJobSnapshot reads the full job list for the TUI with its version floor:
// the highest version the forwarders had seen BEFORE the list was read. The
// order is the whole point. A forwarder sees a write only after it is
// committed, so the list read afterwards holds every write at or below the
// floor; and every event already queued for the TUI is at or below the floor
// too, so the TUI drops it as stale once it has applied the snapshot
// (tui.JobsUpdateMsg). Read the other way round, a write landing between the
// two reads would be at or below the floor and missing from the list, and its
// event would be thrown away.
//
// Before this the backlog a stalled TUI had not read yet was applied AFTER
// the catch-up snapshot, and a job that finished during the stall was counted
// active again, or its row went back to Muxing. The database is not involved:
// rows read by GetAllJobs still carry Version 0.
func tuiJobSnapshot(seen *atomic.Uint64, getAll func() ([]*database.Job, error)) (tui.JobsUpdateMsg, error) {
	floor := seen.Load()
	jobs, err := getAll()
	if err != nil {
		return tui.JobsUpdateMsg{}, err
	}
	return tui.JobsUpdateMsg{Jobs: jobs, Floor: floor}, nil
}

// forwardOrDrop hands one DB event to a TUI channel without ever blocking the
// caller — the four job forwarders in runTUI run INLINE on the ~60 Hz
// UpdateJobFields writer goroutine — and carries the CORE-6 replay
// bookkeeping all four of them need identically.
//
// On a SUCCESSFUL send it runs resync, so a drop recorded by an earlier event
// is replayed as one full snapshot by the first event that gets through. On a
// drop it counts the message and arms the flag, warning once per STREAK: the
// compare-and-swap is that gate, and moving the Warn out of it would put one
// line per dropped message into the 200-slot log channel exactly when the TUI
// is already too far behind to drain it.
//
// One generic function rather than the four hand-copied seven-line blocks it
// replaces (the channels carry four different element types): the measured
// pin in tui_resync_test.go then drives THIS body instead of a copy of it,
// which is what lets it catch a warning moved out of the CAS or a coalescing
// check added ahead of the select.
func forwardOrDrop[T any](
	ch chan T,
	ev T,
	jobID string,
	resync func(),
	dropped *atomic.Int64,
	needed *atomic.Bool,
	log interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	},
) {
	select {
	case ch <- ev:
		resync()
	default:
		dropped.Add(1)
		if needed.CompareAndSwap(false, true) {
			log.Warn("TUI job update dropped — a full refresh is queued",
				slog.String("job", jobID))
		}
	}
}

// runTUI starts the BubbleTea TUI, wires every callback (job actions,
// trim service, orphan scanner, client-token management, setup wizard,
// FFmpeg check, cookie controls, update check, etc.), runs the TUI
// event loop, and cleans up afterwards (unsubscribes, drop-count reports,
// stdout restore). Blocks until the TUI is quit via the user or via a
// triggerRestart cancellation.
func (s *runState) runTUI() {
	app := tui.NewApp()
	quit := app.QuitTUI
	s.quitTUI.Store(&quit) // allow API restart to exit TUI

	// Pass config reference, config Store, and version for settings panel.
	// SetConfigStore also captures the cfg pointer used for direct-field
	// writes in the settings model — see App.SetConfigStore.
	app.SetConfig(s.cfg)
	app.SetConfigStore(s.configStore)
	app.SetVersion(version)
	app.SetInternalToken(s.webServer.InternalToken())
	app.SetWebPort(s.currentWebPort)
	app.SetWebHTTPS(s.httpsEnabled)
	app.IsFirstRun = !s.configLoaded()

	// Wire TUI callbacks
	app.OnAddVideo = func(url string) {
		// Job creation is handled via HTTP POST in addVideoCmd; this is just for logging
		s.log.Info("Add video from TUI", slog.String("url", url))
	}
	app.OnCancelJob = s.cancelJobFromTUI
	app.OnDeleteJob = func(jobID string) {
		job, err := s.db.GetJob(jobID)
		if err != nil || job == nil {
			// Already gone; nothing to do.
			return
		}
		if worker.IsActiveJobStatus(job.Status) {
			s.dlWorker.CancelJob(jobID)
			if !s.dlWorker.WaitForJobExit(jobID, 5*time.Second) {
				s.log.Warn("TUI delete: job did not exit within timeout; removing anyway", "jobID", jobID)
			}
		}
		if err := s.db.DeleteJobLeavingHistory(job); err != nil {
			s.log.Error("Failed to delete job", slog.String("error", err.Error()))
		}
	}
	app.OnSetWatched = func(ids []string, watched bool) error {
		if len(ids) == 1 {
			// Single job: the per-job update path (OnJobUpdate), mirroring
			// the web's POST/DELETE /api/jobs/{id}/watched exactly — both
			// routes clear resume_position, whichever way watched flips.
			watchedVal := 0
			if watched {
				watchedVal = 1
			}
			if s.db.UpdateJobFields(ids[0], map[string]any{
				"watched":         watchedVal,
				"resume_position": nil,
			}) == nil {
				return fmt.Errorf("job %s not found", ids[0])
			}
			return nil
		}
		return s.db.BatchSetWatched(ids, watched)
	}
	// The same verb already on its way (ErrAlreadyPending) is a quiet
	// success, as REST answers it (owner ruling R-A3).
	app.OnResumeJob = func(jobID string) error {
		return quietIfAlreadyPending(s.dlWorker.ResumeJob(jobID))
	}
	app.OnReinitializeJob = func(jobID string) error {
		return quietIfAlreadyPending(s.dlWorker.ReinitializeJob(jobID))
	}
	app.ReinitializeSummary = func(jobIDs []string) string {
		var base string
		s.configStore.Read(func(c *config.MoomboxConfig) {
			base = c.Paths.EffectiveStagingDir()
		})
		var total worker.ReinitializePreview
		for _, id := range jobIDs {
			job, err := s.db.GetJob(id)
			if err != nil || job == nil {
				continue
			}
			total.Add(worker.PreviewReinitialize(s.db, base, job))
		}
		return total.Summary()
	}
	app.OnMuxJob = func(jobID string) error {
		return muxRefusal(s.dlWorker.MuxJob(jobID))
	}
	app.HasStagingFiles = func(jobID string) bool {
		var base string
		s.configStore.Read(func(c *config.MoomboxConfig) {
			base = c.Paths.EffectiveStagingDir()
		})
		return worker.HasStagingFiles(base, jobID)
	}
	app.HasSegmentFiles = func(jobID string) bool {
		var base string
		s.configStore.Read(func(c *config.MoomboxConfig) {
			base = c.Paths.EffectiveStagingDir()
		})
		return worker.HasSegmentFiles(base, jobID)
	}
	app.HasUnmuxedParts = func(jobID string) bool {
		var base string
		s.configStore.Read(func(c *config.MoomboxConfig) {
			base = c.Paths.EffectiveStagingDir()
		})
		return worker.HasUnmuxedParts(s.db, base, jobID)
	}
	app.JobGapFill = func(jobID string) *tui.GapFillView {
		job, err := s.db.GetJob(jobID)
		if err != nil || job == nil {
			return nil
		}
		var base string
		s.configStore.Read(func(c *config.MoomboxConfig) {
			base = c.Paths.EffectiveStagingDir()
		})
		g := worker.TwitchGapFillStateOf(s.db, job, base)
		if g == nil {
			return nil
		}
		return &tui.GapFillView{State: g.State, Spans: g.Spans, Done: g.Done, Until: g.Until, Reason: g.Reason}
	}
	app.JobSetAsideArchives = func(jobID string) []tui.SetAsideArchiveEntry {
		job, err := s.db.GetJob(jobID)
		if err != nil || job == nil {
			return nil
		}
		var outputDir, template string
		s.configStore.Read(func(c *config.MoomboxConfig) {
			outputDir = c.Paths.OutputDirectory
			template = c.Downloader.OutputTemplate
		})
		var out []tui.SetAsideArchiveEntry
		for _, a := range worker.ScanSetAsideArchives(job, outputDir, template) {
			out = append(out, tui.SetAsideArchiveEntry{Name: a.Name, Path: a.Path, Size: a.Size})
		}
		return out
	}
	app.JobAsides = func(jobID string) tui.AsideSummary {
		report, err := s.dlWorker.Asides(jobID)
		if err != nil {
			// The row is gone or unreadable; the panel says nothing rather
			// than something false.
			return tui.AsideSummary{}
		}
		out := tui.AsideSummary{KeptChatSidecar: report.KeptChatSidecar}
		for _, a := range report.Groups {
			out.Asides = append(out.Asides, tui.AsideEntry{
				Timestamp:        a.Timestamp,
				Size:             a.Size,
				HasResumeSidecar: a.HasResumeSidecar,
			})
		}
		var base string
		s.configStore.Read(func(c *config.MoomboxConfig) {
			base = c.Paths.EffectiveStagingDir()
		})
		for _, g := range worker.ScanMuxGaps(base, jobID) {
			out.MuxGaps = append(out.MuxGaps, tui.MuxGapEntry{Path: g.Path, Reason: g.Reason})
		}
		if job, err := s.db.GetJob(jobID); err == nil && job != nil {
			if u := worker.ScanUnusedRoot(s.db, base, job); u != nil {
				out.UnusedRoot = &tui.UnusedRecordingEntry{Name: u.Name, Path: u.Path, Size: u.Size}
			}
		}
		return out
	}
	// The chapter import (A C, A U): the routes' ChapterService in
	// process, the one the Web player's dialog reaches over HTTP.
	if svc := s.chapterSvc; svc != nil {
		app.OnPreviewChapters = func(jobID, text, offset string) (tui.ChapterImportView, error) {
			v, err := svc.Preview(context.Background(), jobID, text, offset)
			return tuiChapterView(v), err
		}
		app.OnSaveChapters = func(jobID, text, offset string) (tui.ChapterImportView, error) {
			v, err := svc.Save(context.Background(), jobID, text, offset)
			return tuiChapterView(v), err
		}
		app.OnRestoreChapters = func(jobID string) (tui.ChapterImportView, error) {
			v, err := svc.Restore(context.Background(), jobID)
			return tuiChapterView(v), err
		}
		app.HasOriginalChapters = svc.HasOriginal
	}
	app.OnRecoverAsides = func(jobID string) error {
		// Returns one of worker's typed refusals synchronously, or nil once
		// the recovery is running; the TUI renders whichever it gets on its
		// feedback line, exactly as it does for MuxJob.
		return s.dlWorker.RecoverAsides(jobID)
	}
	app.OnOpenFolder = func(jobID string) {
		job, err := s.db.GetJob(jobID)
		if err != nil || job == nil {
			return
		}

		var dir string
		if job.OutputFile != "" {
			dir = filepath.Dir(job.OutputFile)
		} else {
			// Fall back to staging directory for active jobs
			var stagingBase string
			s.configStore.Read(func(c *config.MoomboxConfig) {
				stagingBase = c.Paths.EffectiveStagingDir()
			})
			dir = filepath.Join(stagingBase, job.ID)
			if _, err := os.Stat(dir); err != nil {
				return // staging dir doesn't exist yet
			}
		}

		// Open folder in file manager. The dashboard's open-folder route and
		// this chord are the same action, so they share one switch
		// (web.OpenPathCommand) and one detach rule (web.StartDetached:
		// Windows releases the process handle, Unix reaps the child with Wait
		// — this path used to do neither).
		cmd := web.OpenPathCommand(dir)
		if err := web.StartDetached(cmd); err != nil {
			s.log.Debug("Failed to open folder in file manager", slog.String("error", err.Error()))
		}
	}
	app.OnCreateTrim = func(jobID string, startSec, endSec float64, onStarted func(string), onProgress func(float64)) (string, string, bool) {
		job, err := s.db.GetJob(jobID)
		if err != nil || job == nil {
			s.log.Error("Failed to get job for trim", slog.String("jobID", jobID))
			return "", "Failed to get job", false
		}
		// context.Background(): the dialog's "Continue in background" must
		// not stop the trim, and the trim service bounds every trim by its
		// own lifetime anyway (TrimService.Stop, at shutdown). A trim that
		// broke has already sent trim_error from the service; the dialog's own
		// line below is the TUI's feedback beside it.
		// The trim dialog's S stops the trim by the id handed to onStarted
		// (OnStopTrim below).
		record, err := s.trimSvc.CreateTrimStarted(context.Background(), job, startSec, endSec,
			func(task worker.TrimTask) { onStarted(task.ID) }, onProgress)
		if stopped, why := trimStoppedText(err); stopped {
			s.log.Info("Trim stopped", slog.String("jobID", jobID), slog.String("reason", err.Error()))
			return "", why, true
		}
		if err != nil {
			s.log.Error("Failed to create trim", slog.String("jobID", jobID), slog.String("error", err.Error()))
			return "", trimFailureText(err), false
		}
		return record.Filename, "", false
	}
	app.OnStopTrim = func(jobID, trimID string) error {
		return trimStopError(s.trimSvc.StopTrim(jobID, trimID))
	}
	app.OnDeleteTrim = func(jobID, trimID string) error {
		if err := s.trimSvc.DeleteTrim(jobID, trimID); err != nil {
			s.log.Error("Failed to delete trim", slog.String("error", err.Error()))
			return err
		}
		return nil
	}
	app.OnListOrphans = func() ([]tui.OrphanedFileEntry, error) {
		// Snapshot, not s.cfg: the scan reads path fields while walking the
		// filesystem, racing configStore.Update on the live struct.
		entries, err := worker.ScanOrphanedFiles(s.db, s.configStore.Snapshot())
		if err != nil {
			return nil, err
		}
		result := make([]tui.OrphanedFileEntry, len(entries))
		for i, e := range entries {
			result[i] = tui.OrphanedFileEntry{
				Path:      e.Path,
				RelPath:   e.RelPath,
				Type:      e.Type,
				Size:      e.Size,
				Modified:  e.Modified,
				JobID:     e.JobID,
				JobTitle:  e.JobTitle,
				JobStatus: e.JobStatus,
				Asides:    e.Asides,
			}
		}
		return result, nil
	}
	app.OnDeleteOrphan = func(path string) error {
		return worker.DeleteOrphanedFile(path, s.db, s.configStore.Snapshot())
	}
	app.OnListOrphanedHistory = func() ([]tui.OrphanedHistoryEntry, error) {
		entries, err := s.db.ListOrphanedHistory()
		if err != nil {
			return nil, err
		}
		result := make([]tui.OrphanedHistoryEntry, len(entries))
		for i, e := range entries {
			result[i] = tui.OrphanedHistoryEntry{VideoID: e.VideoID, AddedAt: e.AddedAt}
		}
		return result, nil
	}
	app.OnDeleteHistoryEntry = func(videoID string) error {
		_, err := s.db.DeleteHistoryEntries([]string{videoID})
		return err
	}
	app.OnListClientTokens = func() ([]*database.ClientToken, error) {
		return s.db.ListClientTokens()
	}
	app.OnDeleteClientToken = func(id string) error {
		if err := s.db.DeleteClientToken(id); err != nil {
			return err
		}
		// As DELETE /api/client-tokens/{id}: the device's session and its
		// open socket go with the token.
		s.endRemoteSessions()
		return nil
	}
	app.OnGetStats = func() (stats.Snapshot, error) {
		js, err := s.db.GetJobStats()
		if err != nil {
			return stats.Snapshot{}, err
		}
		// The same derivation and the same disk reading /api/stats serves.
		snap := stats.Build(js, routes.SharedDiskStatus.Load().Stats())
		snap.Uptime = time.Since(s.startTime)
		return snap, nil
	}
	// O L: the per-job log buffer the dashboard's job dialog reads through
	// GET /api/jobs/{id}/logs — the database's, never a second copy.
	app.OnGetJobLogs = s.db.GetJobLogs
	s.wireTUIChannelRemoval(app)
	app.OnSaveConfig = func(updatedCfg *config.MoomboxConfig) error {
		// Serialize on the store lock like every other saver (web routes,
		// Store.Update-driven background saves, and the setup-wizard callback
		// below). config.Save writes through a shared temp file and encodes the
		// live cfg struct; without the lock a concurrent background save (e.g.
		// cookie refresh) interleaves into the same temp file and renames a
		// byte-spliced config.toml over the real one.
		mu := s.configStore.RWMutex()
		mu.Lock()
		saveErr := config.Save(updatedCfg, s.configPath)
		mu.Unlock()
		if saveErr != nil {
			s.log.Error("Failed to save config from TUI", slog.String("error", saveErr.Error()))
			// Return before the hot-reload block: applying runtime settings
			// from a config that is not on disk would make the process and
			// the file diverge in the OTHER direction (CORE-4). The caller
			// reports the error and rolls the live struct back.
			return saveErr
		}
		s.log.Info("Config saved from TUI settings")
		// Invalidate the browser-detection caches on every TUI settings
		// save, unconditionally — not gated on browser_path/browser_type
		// actually changing. The settings model mutates the SAME
		// *config.MoomboxConfig the store holds live (Open stores the
		// store's own pointer; applyValues writes straight into it) before
		// this callback ever runs, so by the time updatedCfg reaches here
		// there is no pre-mutation snapshot left to diff against from
		// this side of the package boundary. Invalidating on every save
		// costs one extra detection scan on a rare, human-triggered
		// event; a missed invalidation would instead leave a stale
		// browser list for up to browserDetectCacheTTL, silently. See
		// the validate-browser-path handler in routes/cookies.go for the
		// other, precisely-targeted invalidation site.
		cookies.InvalidateBrowserDetection()
		// A TUI settings save must reach the dashboards too — the Web PUT
		// has always broadcast this, the TUI never did, so a threshold
		// changed in the terminal left every open dashboard filtering on
		// the old one (CORE-11). The same method both sides call, so the
		// two directions cannot drift. Called unconditionally like its
		// neighbours above, for the same reason: there is no pre-mutation
		// snapshot on this side to diff against. The method itself carries
		// the change gate the Web route applies before calling, so a save
		// that did not move the threshold still costs nothing.
		s.broadcastHideFinishedAge()
		// The active cookie platforms decide which badges and Re-login
		// warnings an open dashboard draws, and it reads them only from
		// /api/status: nudge every tab to read it again, as a dashboard save
		// does through OnActivePlatformsChange. Unconditional, for the same
		// reason as the calls above; it costs each open tab one status read
		// on a rare, human save.
		s.nudgeDashboardStatus()
		// Everything below reads a Snapshot, NOT updatedCfg: that's the live
		// *MoomboxConfig pointer, and reading it unlocked would race a
		// concurrent web PUT /api/config whole-struct store.
		snap := s.configStore.Snapshot()
		// Hot-reload runtime settings (match TS: refreshLogLevel + setMaxDownloadSlots)
		s.applyConfiguredLogLevel(snap.Logs.LogLevel)
		if snap.Downloader.NumParallelDownloads > 0 {
			s.dlWorker.SetParallelDownloads(snap.Downloader.NumParallelDownloads)
		}
		// Notification targets hot-reload (mirrors the web route's
		// OnNotificationsChange). Unconditional — the rebuild is a few URL
		// parses, cheaper than diffing the section.
		s.notifyMgr.Reload(snap)
		// The four read-once settings the web PUT re-applies via
		// ConfigRoutesCallbacks; applied unconditionally here for the same
		// reason the cache invalidation above is (no pre-mutation snapshot).
		s.applyGoSoftLimit(snap.Memory.GoSoftLimitMB)
		s.applyTrustForwardedProto(snap.Network.TrustForwardedProto)
		s.applyFfmpegPath(snap.Paths.FfmpegPath)
		s.applyReorderBudget(snap.Downloader)
		s.applyKeepAwake(snap.Downloader.KeepAwake)
		s.applyLatencyBackfill()
		s.warnSegmentWorkers(snap.Downloader.SegmentWorkers)
		// Kick monitors so they re-evaluate channels (may have been added/removed)
		s.kickMonitors()
		// The disk thresholds and the output and staging directories, read by the disk
		// loop only every third tick otherwise.
		s.requestDiskRecheck()
		return nil
	}
	// The FFmpeg overlay's own path applier. OnSaveConfig returns above
	// before the hot-reload block when the write is refused (the settings
	// panel rolls its config back after that return), but the overlay keeps
	// a validated path live for the session — so it re-applies the path
	// itself, whichever way the save went. Pinned by
	// tui_wiring_ffmpeg_callsite_test.go.
	app.OnFfmpegPathChange = s.applyFfmpegPath
	app.OnRestart = func() { s.triggerRestart("TUI settings") }
	app.OnForceCheck = func() {
		if s.kickMonitors != nil {
			s.kickMonitors()
		}
	}
	app.OnBackfillRescan = func() {
		if s.backfillRescan != nil {
			s.backfillRescan()
		}
	}
	if s.upd != nil {
		app.OnCheckUpdate = s.checkUpdateFromTUI
		app.OnApplyUpdate = s.applyUpdateFromTUI
		app.OnVerifySignature = func() (bool, error) {
			return s.upd.VerifyCurrentSignature(context.Background())
		}
		app.OnFetchReleaseNotes = func(version string) (string, string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			info, err := s.upd.FetchReleaseNotes(ctx, version)
			if err != nil {
				return "", "", err
			}
			return info.TagName, info.ReleaseNotes, nil
		}
		app.OnDismissUpdate = s.dismissUpdateFromTUI
	}
	app.OnRecheckCookies = func() (cookies.RefreshVerdict, cookies.RefreshVerdict, string, string) {
		s.log.Info("Cookie recheck requested from TUI")
		return recheckCookiesForTUI(s.cookieRefresh, firstCheckRecheckWait)
	}
	// The other half of R C's answer, and it comes off a DIFFERENT SERVICE.
	// AutoCookieStatus.LastError records what the last browser refresh or
	// interactive setup concluded that the operator has to act on; the verdicts
	// above come from the in-process RefreshService's own check. The two can
	// disagree in the direction that matters — cookies.txt still authenticating
	// because the 30-minute session refresh keeps it alive, while the mechanism
	// that RENEWS it has been failing for days — and until now the TUI had no
	// surface for the second fact at all. The field's write policy
	// (internal/cookies/autocookies.go) is what makes it safe to show
	// permanently: one SET funnel, three earned clears, and cleanup() forbidden
	// from clearing.
	//
	// GetStatus, not a narrower accessor, and this is the caller the Task 4 note
	// carves out: the panel that renders the full status keeps GetStatus. Its
	// browser/registry detection scan is behind a 60 s cache and this runs once
	// per R C keypress, not per auth-change dispatch.
	app.OnAutoCookieLastError = func() string {
		if s.autoCookieSvc == nil {
			return ""
		}
		if le := s.autoCookieSvc.GetStatus().LastError; le != nil {
			return *le
		}
		return ""
	}
	// The renewal facts R C and a successful R F end with: one line from the
	// same status, worded by cookies.RenewalLine as the dashboard words it.
	app.OnCookieRenewalLine = func() string {
		if s.autoCookieSvc == nil {
			return ""
		}
		return cookies.RenewalLine(s.autoCookieSvc.GetStatus(), time.Now())
	}
	// WIRED UNCONDITIONALLY. Do not put a cookies.auto_enabled gate back here,
	// in either shape — not around the assignment, and not as a live read
	// inside the closure.
	//
	// The assignment used to sit behind `if s.cfg.Cookies.AutoEnabled`, read
	// once at process start, and that did far more than skip a refresh. A nil
	// OnForceRefreshCookies does not make the chord inert, it DELETES it:
	// dispatchAction, buildMenuItems and the help overlay all test the field
	// (internal/tui/app_actions.go). So on an install with the flag off, an
	// operator told their cookies were dead had no key to press and no entry
	// naming one — the same hiding the previous arc removed from the Web
	// re-login indicator, on the same flag, one surface over.
	//
	// A live read that refused would only move that hiding behind a different
	// mechanism, and it would be wrong on its own terms. R F is "refresh these
	// cookies by the strongest means available", and with the headless browser
	// switched off the strongest available means is an immediate import from
	// the browser profile — which is exactly what an operator who has just
	// hand-updated that profile is asking for. The flag reaches the pass one
	// level down, where it drops the browser rather than the work; see
	// AutoCookieService.BrowserLaunchAllowed.
	//
	// R C is the other manual trigger — the in-process Go refresh — and is
	// never gated by anything. The two are not substitutes and neither may
	// stand in for the other.
	app.OnForceRefreshCookies = func() (cookies.RefreshResult, error) {
		s.log.Info("Browser cookie refresh requested from TUI")
		refreshCtx, refreshCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer refreshCancel()
		// The whole result, not a flattened bool. R F is a key the operator
		// presses to ask whether the browser refresh works, and three of
		// the four answers it can get are distinct: the cookies on disk
		// still authenticate (Overall), this pass produced them (Renewed),
		// and this pass did any work at all (Ran). Flattening lost the
		// last two — reporting success for a refresh that did nothing, and
		// reporting a verification failure for a pass that never looked.
		result, err := s.autoCookieSvc.RefreshCookiesDetailed(refreshCtx)

		// Same shape as the auto-cookie recovery path in monitor_callbacks.go:
		// the browser pass has just rewritten cookies.txt, and a refresh already
		// in flight read the OLD file, so a skipped re-check leaves the status
		// bar behind until the next tick. R F's own feedback is built from
		// `result`, not from GetStatus, so what the operator is told about the
		// refresh itself is unaffected — the helper's line explains only the
		// badge.
		//
		// Deferred, so the Ran gate is evaluated independently of the error
		// return below: three of the eight refreshAborted() exits happen after
		// cookies.txt was rewritten, and returning on err first skipped exactly
		// the passes whose write nobody had compared.
		defer func() {
			if result.Ran {
				// The operator's own refresh: the recovery back-off starts over
				// (owner ruling KA-4). Never done for an automatic pass.
				s.cookieRefresh.ClearRecoveryEscalation()
				recheckAfterCookieWrite(context.Background(), s.checkNowFn(), s.log, "browser refresh")
				s.resumeAfterVerifiedCookies(result.YouTube, result.Twitch, "the browser refresh") // owner ruling R2-C2
			}
		}()

		return result, err
	}

	// E I — import a Netscape cookies.txt the operator exported elsewhere.
	//
	// The browser-free half of E L, and on a headless host the only
	// re-authentication route there is: StartSetup needs a browser it can put
	// on a screen, and this needs a file. It is the same gesture the Web
	// dashboard's import panel makes (POST /api/cookies/import), through the
	// same AutoCookieService.ImportCookies — verified per platform, and rolled
	// back for a platform the paste killed.
	//
	// GATED ON THE SERVICE EXISTING, not on a config flag. A nil callback does
	// not make the chord inert, it DELETES it — see the note on
	// OnForceRefreshCookies above — and that is exactly right here: with no
	// auto-cookie service there is nothing to import into, and offering a path
	// prompt that can only fail is worse than offering nothing. In production
	// the service is always present (initServices §15 constructs it before the
	// TUI is wired), so the chord is always there.
	//
	// THE FILE IS READ HERE, not in the TUI. internal/tui is handed a path and
	// handed back a cookies.ImportResult; no cookie byte reaches a model, a
	// tea.Msg, the screen or a log line. The path is the only thing logged,
	// deliberately — an operator who mistyped it needs to see which file was
	// opened.
	if s.autoCookieSvc != nil {
		app.OnImportCookieFile = func(path string) (cookies.ImportResult, error) {
			s.log.Info("Cookie file import requested from TUI", slog.String("path", path))
			data, err := readCookieFileCapped(path)
			if err != nil {
				return cookies.ImportResult{}, err
			}
			// 60 s, the wizard-finish budget rather than the route's. The Web
			// import inherits its request's deadline, which has no counterpart
			// here; what the two share is the work — a merge, a write and a
			// live auth check per platform — and that is what
			// FinishSetupDetailed is priced for one call over.
			importCtx, importCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer importCancel()
			result, err := s.autoCookieSvc.ImportCookies(importCtx, string(data))

			// ImportCookies is the fifth WRITER of cookies.txt, so it ends in a
			// re-check like every other gesture that can (Arc 10 R4). Without
			// it the status-bar cookie badge keeps reporting the credentials
			// this import just replaced, until the 30-minute ticker.
			//
			// Gated on Wrote and DEFERRED, the same shape as the setup-wizard
			// finish and for the same reason: the jar reload after a successful
			// write can fail, and that exit hands back an error over a
			// cookies.txt that has already been replaced — the one case where
			// the re-check is worth most, because refresh's own jar.Reload
			// repairs the stale in-memory jar the error left behind. The defer
			// is what keeps that true if an early error return is ever added
			// above it; see TestEveryCookieWriteRecheckIsDeferred.
			//
			// context.Background rather than importCtx: defers run LIFO, so
			// this one completes before importCancel fires, but the 60 s budget
			// is the IMPORT's and the re-check is not the import's work to
			// spend it on — the same call the other five sites make.
			//
			// The re-check runs before this returns, so the overlay's spinner
			// covers it (≤30 s worst case: two 15 s auth probes); the web route
			// flushes its response first and re-checks after. Kept blocking
			// here on purpose: the AST test pins every cookies.txt write to end
			// in a deferred re-check, and a goroutine would satisfy the test
			// while deleting the property it protects.
			defer func() {
				if result.Wrote {
					s.cookieRefresh.ClearRecoveryEscalation() // an operator gesture (KA-4)
					recheckAfterCookieWrite(context.Background(), s.checkNowFn(), s.log, "a cookie file import")
					s.resumeAfterVerifiedCookies(result.YouTube, result.Twitch, "a cookie file import") // owner ruling R2-C2
				}
			}()

			return result, err
		}
	}

	// E Y — the yt-dlp plugin overlay. Both closures read the SAME port getter
	// and HTTPS flag wireRoutes hands routes.YtdlpRoutes, so the terminal and
	// the dashboard cannot disagree about which port the plugin should point
	// at or whether the one on disk matches.
	app.OnYtdlpPluginStatus = func() (routes.YtdlpPluginInfo, error) {
		return routes.YtdlpPluginStatus(s.currentWebPort(), s.httpsEnabled())
	}
	app.OnInstallYtdlpPlugin = func() error {
		return routes.InstallYtdlpPlugin(s.currentWebPort(), s.httpsEnabled())
	}

	app.OnHashPassword = func(password string) string {
		hash, err := s.authSvc.HashPassword(password)
		if err != nil {
			s.log.Error("Failed to hash password", slog.String("error", err.Error()))
			return ""
		}
		return hash
	}
	app.OnVerifyPassword = func(password, hash string) bool {
		return s.authSvc.VerifyPassword(password, hash)
	}
	// Settings, Security set or removed the password. As POST
	// /api/auth/set-password and remove-password: every client token is
	// deleted, every session ended and every authenticated socket closed,
	// so each remote browser logs in again with the new password. It used
	// to leave all three as they were. Off the UI goroutine: the delete
	// waits on the database lock.
	app.OnPasswordChanged = func() {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					s.log.Error("ending remote sessions after a password change panicked", "panic", r)
				}
			}()
			s.passwordChanged()
		}()
	}

	// Wire setup wizard callbacks (OnComplete saves config, OnInstallYtdlp writes plugin)
	app.SetSetupCallbacks(
		// The Web wizard's save too: once, under the store lock, and the
		// live config marked loaded — a Web complete that lands after it is
		// refused, and one that landed before refuses this.
		s.configStore.CompleteFirstRun,
		func(port int, httpsEnabled bool) {
			if err := routes.InstallYtdlpPlugin(port, httpsEnabled); err != nil {
				s.log.Error("Failed to install yt-dlp plugin from setup", slog.String("error", err.Error()))
			} else {
				s.log.Info("yt-dlp plugin installed from setup wizard", slog.Int("port", port))
			}
		},
		func(platform string) error {
			if err := s.autoCookieSvc.StartSetup(platform); err != nil {
				s.log.Error("Failed to start auto-cookie setup", slog.String("platform", platform), slog.String("error", err.Error()))
				return err
			}
			return nil
		},
		// The whole result, not a bool pair. A sign-in the site could not be
		// reached to confirm is ACCEPTED but not verified, and the pair reports
		// it identically to a verified one — so the wizard said "configured"
		// about cookies nothing had checked. See cookies.SetupResult.
		//
		// The 60 s cap is load-bearing beyond this call: the server-side setup
		// grace window is priced against it. Do not raise it to buy a slow
		// finish more time.
		func() (cookies.SetupResult, error) {
			finishCtx, finishCancel := context.WithTimeout(s.ctx, 60*time.Second)
			defer finishCancel()
			result, err := s.autoCookieSvc.FinishSetupDetailed(finishCtx)

			// A completed wizard has just written cookies.txt from the browser
			// the operator signed in to — the most deliberate credential change
			// there is, and until Arc 10 the one that told the running process
			// nothing.
			//
			// Gated on Wrote, the setup path's counterpart to
			// RefreshResult.Ran, and deferred so that gate is evaluated
			// independently of the error return: the jar reload after a
			// successful write can fail, and that exit hands back an error over
			// a cookies.txt that has already been replaced.
			//
			// context.Background rather than finishCtx, and NOT because finishCtx
			// is gone: defers run LIFO, so this one runs to completion before
			// finishCancel above fires, and finishCtx is alive throughout it.
			// The reason is that its 60 s budget is the WIZARD's — priced
			// against the server-side setup grace window, as the comment on the
			// timeout says — and the re-check is not the wizard's work to spend
			// it on. Same as the other five sites: none of them wants a
			// fingerprint comparison cancelled by its caller's teardown, and
			// the re-check has to outlive nothing.
			defer func() {
				if result.Wrote {
					s.cookieRefresh.ClearRecoveryEscalation() // an operator gesture (KA-4)
					recheckAfterCookieWrite(context.Background(), s.checkNowFn(), s.log, "the setup wizard")
					s.resumeAfterVerifiedCookies(result.YouTube, result.Twitch, "the setup wizard") // owner ruling R2-C2
				}
			}()

			if err != nil {
				s.log.Error("Failed to finish auto-cookie setup", slog.String("error", err.Error()))
				return result, err
			}
			return result, nil
		},
		func() {
			s.autoCookieSvc.CancelSetup()
		},
		func() { s.triggerRestart("TUI setup wizard") },
	)

	// Wire setup wizard password hashing
	app.SetupWizHashPassword(func(password string) (string, error) {
		return s.authSvc.HashPassword(password)
	})

	// The cookies a browser login in the wizard wrote, carried into the
	// cookie file it saves — the Web wizard's CarryCookies, the same call.
	app.SetupWizCarryCookies(s.carrySetupCookies)

	// Wire setup wizard FFmpeg status check
	app.SetupWizFFmpegCheck(func() (bool, string) {
		valid, ver, _ := routes.CheckFFmpegCached(s.ffmpegPathOrDefault())
		return valid, ver
	})

	// Wire FFmpeg check callbacks for TUI
	app.OnCheckFFmpeg = func(path string) (bool, string, string) {
		if path == "" {
			path = "ffmpeg"
		}
		return routes.CheckFFmpegCached(path)
	}
	app.OnPrepareInstall = routes.PrepareInstall
	app.OnConfirmInstall = routes.ConfirmInstall
	app.OnRejectInstall = routes.RejectInstall
	app.OnCheckPrereqs = func() (bool, bool) {
		chocoAvail := false
		wingetAvail := false
		if _, err := exec.LookPath("choco"); err == nil {
			chocoAvail = true
		}
		if _, err := exec.LookPath("winget"); err == nil {
			wingetAvail = true
		}
		return chocoAvail, wingetAvail
	}

	// Check FFmpeg on startup (after config is loaded). Both reads go through
	// the store: ConfigLoaded is not a load-time constant — config.Save sets
	// it — so an unlocked read here races a web handler's save (CORE-24).
	if s.configLoaded() {
		ffmpegPath := s.ffmpegPathOrDefault()
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer checkCancel()
		if err := childproc.CommandContext(checkCtx, ffmpegPath, "-version").Run(); err != nil {
			app.ShowFFmpegCheck()
		}
	}

	// Create async update channels for TUI
	jobUpdateCh := make(chan *database.JobChange, 100)
	jobAddedCh := make(chan *database.JobAdded, 100)
	jobDeletedCh := make(chan *database.JobDeleted, 100)
	jobTrimsChangedCh := make(chan *database.Job, 50)
	jobsUpdateCh := make(chan tui.JobsUpdateMsg, 10)
	logCh := make(chan string, 200)
	checkTimersCh := make(chan tui.CheckTimersMsg, 10)
	cookieStatusCh := make(chan tui.CookieStatusMsg, 5)

	app.SetUpdateChannels(jobUpdateCh, jobAddedCh, jobDeletedCh, jobTrimsChangedCh, jobsUpdateCh, logCh, checkTimersCh, cookieStatusCh, s.tuiDiskStatusCh, s.tuiBackfillCh, s.tuiUpdateStatusCh)

	// Dropped-message counters — track silent drops on TUI channels
	var tuiDroppedJobs, tuiDroppedLogs atomic.Int64
	// tuiResyncNeeded arms the full-snapshot replay after a dropped job
	// event (CORE-6). See newTUIResync.
	var tuiResyncNeeded atomic.Bool
	// tuiSeenJobVersion is the highest job write version a forwarder has
	// queued or dropped: the floor a full snapshot is sent with. See
	// tuiJobSnapshot.
	var tuiSeenJobVersion atomic.Uint64
	resyncTUIJobs := newTUIResync(&tuiResyncNeeded, &tuiSeenJobVersion, jobsUpdateCh, s.db.GetAllJobs)

	// Push initial disk status to TUI
	if ds := routes.SharedDiskStatus.Load(); ds != nil {
		select {
		case s.tuiDiskStatusCh <- tui.DiskStatusMsg{Free: ds.Free, UsedPct: ds.UsedPct, Warn: ds.WarnLevel}:
		default:
		}
	}

	// Backfill progress reaches the TUI through the mailbox, which has held
	// every channel's latest state since the backfill worker's first
	// emission: a scan started before the TUI came up — mid-flight attach is
	// the common case during a long scan (§11) — and a failure still waiting
	// for its retry are visible immediately, with no separate seed of the
	// snapshot (the mailbox already carries it). Headless runs never start
	// the forwarder; the mailbox then holds one entry per channel.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("[Main] Panic in TUI backfill forwarder", "panic", fmt.Sprint(r))
			}
		}()
		s.backfillMailbox.run(s.ctx, s.tuiBackfillCh)
	}()

	// Forward DB events to TUI channels. OnJobChange (not OnJobUpdate)
	// gives us the changed-columns list, which the TUI uses to gate
	// expensive list/detail rebuilds (see hasDisplayChange in
	// app_update.go). DECISIONS #21 / audit tui.md F20.
	//
	// The four that can drop share one body, forwardOrDrop, which runs
	// resyncTUIJobs() from its SUCCESSFUL-send branch: a drop recorded by an
	// earlier event is replayed as a full snapshot by the first event that
	// gets through, which is what makes a dropped terminal transition
	// recoverable instead of a stale row for the session (CORE-6). On the way
	// IN it would instead fire once per DROPPED event — a full GetAllJobs on
	// this, the ~60 Hz UpdateJobFields writer goroutine, for every message
	// the stalled TUI could not take, feeding the very backlog it is
	// recovering from. While the channel stays full the 1 s backstop below is
	// the replay path.
	unsubTUIJobUpdate := s.db.OnJobChange(func(ev *database.JobChange) {
		noteSeenJobVersion(&tuiSeenJobVersion, ev.Job.Version)
		forwardOrDrop(jobUpdateCh, ev, ev.Job.ID, resyncTUIJobs, &tuiDroppedJobs, &tuiResyncNeeded, s.log)
	})
	// OnJobAdded subscriber: AddJob no longer fires OnJobsChange (the
	// writer-side dispatch was dropped); the TUI now learns of new jobs
	// through this dedicated lifecycle event and the handler appends to
	// the task list instead of clearing + rebuilding from a fresh
	// snapshot. DECISIONS #21 consumer migration.
	unsubTUIJobAdded := s.db.OnJobAdded(func(ev *database.JobAdded) {
		noteSeenJobVersion(&tuiSeenJobVersion, ev.Job.Version)
		forwardOrDrop(jobAddedCh, ev, ev.Job.ID, resyncTUIJobs, &tuiDroppedJobs, &tuiResyncNeeded, s.log)
	})
	// OnJobDeleted subscriber: DeleteJob no longer fires OnJobsChange
	// (writer-side dispatch dropped). The TUI's surgical-removal path
	// (handleJobDeleted) drops just the affected ID from local state
	// instead of clearing+rebuilding from a full-list snapshot.
	// DECISIONS #21.
	unsubTUIJobDeleted := s.db.OnJobDeleted(func(ev *database.JobDeleted) {
		forwardOrDrop(jobDeletedCh, ev, ev.JobID, resyncTUIJobs, &tuiDroppedJobs, &tuiResyncNeeded, s.log)
	})
	// OnTrimsChanged subscriber: AddTrim/DeleteTrim no longer fire
	// OnJobsChange (writer-side dispatch dropped). Re-fetch the
	// affected job here (so its Trims field is current) and forward
	// the refreshed pointer to the TUI handler. DECISIONS #21.
	unsubTUITrimsChanged := s.db.OnTrimsChanged(func(ev *database.TrimsChanged) {
		job, err := s.db.GetJob(ev.JobID)
		if err != nil || job == nil {
			return
		}
		forwardOrDrop(jobTrimsChangedCh, job, job.ID, resyncTUIJobs, &tuiDroppedJobs, &tuiResyncNeeded, s.log)
	})
	// This one already carries a full list, so its own drop is harmless (a
	// snapshot is queued when a snapshot cannot be queued) and its default
	// stays empty. It never CLEARS the replay: the list it delivers is a
	// time-of-write snapshot taken inside the bulk write, so an
	// UpdateJobFields that lands after that snapshot and is then dropped by a
	// full jobUpdateCh is NOT in it. Clearing the flag there discarded that
	// replay, and the dropped transition was never recovered (CORE-6).
	//
	// For the same reason it states no version floor: a write that landed
	// after the bulk write's snapshot may already have been seen by a
	// forwarder, and a floor that covered it would have the TUI drop that
	// write's event though the list does not hold it.
	//
	// And it ARMS the replay after the send. A list with no floor is applied
	// whatever the TUI has applied before it, and this one is delivered some
	// time after it was read: a catch-up snapshot read later can reach the
	// TUI first, and the older list then puts older rows back, while the
	// events that would correct them are at or below that snapshot's floor
	// and are dropped as stale. So a floored snapshot always follows a bulk
	// list (on the next successful send, or the 1 s backstop) and has the
	// last word. One extra GetAllJobs per bulk write, and the two bulk
	// writes are rare operator actions.
	unsubTUIJobsChange := s.db.OnJobsChange(func(jobs []*database.Job) {
		select {
		case jobsUpdateCh <- tui.JobsUpdateMsg{Jobs: jobs}:
		default:
		}
		tuiResyncNeeded.Store(true)
	})

	// 1 s backstop for the resync: the forwarders above cover the common
	// case (drops happen under event pressure, so more events follow), but a
	// drop whose job then goes quiet would otherwise never be replayed, and
	// neither would one whose channel stays full. One failed compare-and-swap
	// per second when nothing is pending — this is a discovery bound on a
	// pending catch-up, not a poll of the database.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("[Main] Panic in TUI resync backstop", "panic", fmt.Sprint(r))
			}
		}()
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-t.C:
				resyncTUIJobs()
			}
		}
	}()

	// Forward log lines to TUI. Subscribed BEFORE the backfill is read, so no
	// line falls between the two — and a line logged in between is in both,
	// which forwardTUILogs skips by its number.
	tuiLogSub := s.log.SubscribeLines()
	backfill, backfillSeq := s.log.RecentLines()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("[Main] Panic in TUI log forwarder", "panic", fmt.Sprint(r))
			}
		}()
		forwardTUILogs(s.ctx, tuiLogSub, backfillSeq, logCh, &tuiDroppedLogs)
	}()

	// Backfill TUI with logs emitted before subscription
	app.BackfillLogs(backfill)

	// Forward monitor schedule events to TUI via the atomic pointers installed
	// by monitor_callbacks.wireMonitorCallbacks. Store() is race-free against
	// the monitor goroutines' Load()s.
	// tui.MonitorNextCheckTime decodes the ms value: -1 = "checking now" (the
	// header's "…"), 0 = no channels (a blank timer, the Web's "--"), else
	// the scheduled instant. A zero Next clears the TUI's timer.
	feedFwd := newTUIScheduleForwarder(checkTimersCh, tui.MonitorFeed)
	decapiFwd := newTUIScheduleForwarder(checkTimersCh, tui.MonitorDecapi)
	twitchFwd := newTUIScheduleForwarder(checkTimersCh, tui.MonitorTwitch)
	feedFn, decapiFn, twitchFn := feedFwd.send, decapiFwd.send, twitchFwd.send
	s.feedTUISchedule.Store(&feedFn)
	s.decapiTUISchedule.Store(&decapiFn)
	s.twitchTUISchedule.Store(&twitchFn)

	// Seed the initial timer values — monitors fire OnSchedule during Start()
	// before the TUI wrappers above are installed, so the TUI misses those.
	// A seed never lands after a schedule the wrapper already forwarded
	// (tuiScheduleForwarder), so a stale "…" cannot outlive the countdown.
	feedFwd.seed(s.feedMon.GetNextCheckAt)
	decapiFwd.seed(s.decapiMon.GetNextCheckAt)
	twitchFwd.seed(s.twitchMon.GetNextCheckAt)

	// Wire cookie status to TUI (newTUICookieStatusSender has the rules).
	cookieSend := newTUICookieStatusSender(
		s.cookieRefresh.GetStatus,
		// ReloginStatus, not GetStatus: this reads nothing but the relogin
		// map, and GetStatus's browser/registry detection scan would run on
		// every auth-change dispatch, including the TUI's, which fires with
		// no cookie dialog open at all.
		func() map[string]bool { return s.autoCookieSvc.ReloginStatus() },
		func() (ytActive, twActive bool) {
			s.configStore.Read(func(c *config.MoomboxConfig) {
				ytActive, twActive = config.GetActivePlatforms(c)
			})
			return ytActive, twActive
		},
		cookieStatusCh,
	)
	// Store TUI-side callback in the atomic slot; the dispatcher wired to
	// cookieRefresh.OnAuthChange (set in initServices, before
	// startCookieSequence) loads it lock-free on each auth change. The first
	// check may still be running on the cookie startup goroutine: its answer
	// arrives through this slot, and one that landed before the Store is
	// picked up by the initial send below, which reads the status after it.
	tuiAuthFn := func(auth cookies.AuthStatus) {
		cookieSend(auth)
	}
	s.authChangeTUI.Store(&tuiAuthFn)
	// The initial cookie status, twice: queued like every later one, and
	// seeded into the model, because the queue is drained only after the
	// first frame is drawn and that frame would show no cookie badge at all.
	// The seed cannot go stale: it is applied before Run, and whatever a
	// check sends from here on is applied after it.
	initial := cookieSend(s.cookieRefresh.GetStatus())
	app.SetCookieStatus(initial.YT, initial.TW, initial.YTActive, initial.TWActive)
	app.SetSessionHealth(initial.YTSession, initial.TWSession)

	// Send initial job list. The forwarders are already subscribed, so it
	// carries the floor like a resync does: an event queued before this read
	// must not be applied over it.
	if snap, err := tuiJobSnapshot(&tuiSeenJobVersion, s.db.GetAllJobs); err == nil {
		select {
		case jobsUpdateCh <- snap:
		default:
		}
	}

	// The backlog scheduler's holds (owner ruling R-D3): every change through
	// runAdmissionHoldsPush, seeded here with the holds that already stand.
	holdsFn := func(h jobstate.AdmissionHolds) { app.Send(tui.AdmissionHoldsMsg{Holds: h}) }
	s.admissionHoldsTUI.Store(&holdsFn)
	defer s.admissionHoldsTUI.Store(nil)
	app.SetAdmissionHolds(s.dlWorker.AdmissionHolds()) // Send is a no-op before Run
	// A change between this seed and Run went through that no-op Send; the
	// TUI's Init asks the push for the snapshot again once Send delivers.
	app.OnAdmissionHoldsResync = s.resyncAdmissionHoldsTUI

	// The failing-channel flag (owner ruling R-H1): each change through
	// channelMonitorsPush. No seed is needed: Settings, the only place that
	// draws the flag, derives the set again each time it opens.
	failingFn := func(f tui.FailingChannels) { app.Send(tui.ChannelFailingMsg{Failing: f}) }
	s.channelMonitorsPush.tui.Store(&failingFn)
	defer s.channelMonitorsPush.tui.Store(nil)

	// The latency backfill's Settings line (owner ruling RV-20): read when
	// Settings opens, and each change after through runLatencyBackfillPush.
	app.OnLatencyBackfillLine = s.latencyBackfillLine
	latencyFn := func(line string) { app.Send(tui.LatencyBackfillLineMsg{Line: line}) }
	s.latencyBackfillTUI.Store(&latencyFn)
	defer s.latencyBackfillTUI.Store(nil)
	app.OnFailingChannels = s.channelMonitorsPush.failing

	// Wire connectivity state to TUI (uses program.Send, not a channel)
	unsubConnTUI := s.connMon.OnStateChange(func(online bool) {
		app.Send(tui.ConnectivityMsg{Online: online})
	})
	// Then seed the state that already exists, as the helper warning below
	// does. A boot with no network went offline inside initServices
	// (connMon.Start probes synchronously), before any subscriber existed;
	// OnStateChange replays nothing and the monitor fires nothing more until
	// the network returns, so without the seed the bar showed no OFFLINE for
	// the whole outage while the dashboard's initial_state showed its banner.
	// Read after subscribing, so a transition before the read is in the seed.
	app.SetOffline(!s.connMon.IsOnline())

	// Wire BotGuard sidecar liveness to the TUI (program.Send, like
	// connectivity above).
	//
	// The snapshot that ALREADY exists is seeded into the model first, and not
	// through the subscription's immediate callback: app.Send is a no-op until
	// tui.Run stores the program a few lines below, and initServices has
	// published this health long before now (on a failed first start, and
	// again from the supervisor a moment later). Without the seed the dominant
	// failure — a sidecar that cannot start at all — would draw nothing at
	// all, because the only later publish is the Healthy:true of a restart
	// that never comes. A process with the sidecar disabled published nothing,
	// CurrentHealth reports !ok, and the bar stays quiet, which is right.
	if h, ok := sidecar.CurrentHealth(); ok {
		app.SetHelperWarning(helperWarningOf(h))
	}
	// Then the subscription for every later transition. Its immediate callback
	// re-sends the snapshot just seeded; that Send is dropped, which is
	// harmless — it carries the same value.
	unsubSidecarTUI := sidecar.SubscribeHealth(func(h sidecar.Health) {
		app.Send(tui.HelperWarningMsg{Warning: helperWarningOf(h)})
	})

	// Suppress stdout logging while TUI runs — BubbleTea owns the alternate
	// screen, and raw log writes corrupt the display. The TUI log panel
	// receives logs via Subscribe() instead.
	s.log.SuppressStdout()

	// Run TUI (blocks until quit — from the keyboard, or because a stop
	// signal ended s.ctx: bubbletea has no handler for a hangup, so a closed
	// terminal used to leave this waiting for a key that could not come).
	if err := tui.Run(s.ctx, app); err != nil {
		s.log.Error("TUI error", slog.String("error", err.Error()))
	}

	s.restoreStdoutAfterTUI()

	// Cleanup TUI channels — cancel first so workers stop sending, then
	// unsubscribe. Don't close channels: non-blocking sends mean no
	// goroutine will block, and GC handles cleanup.
	s.cancel() // TUI quit triggers shutdown
	s.log.UnsubscribeLines(tuiLogSub)
	unsubTUIJobUpdate()
	unsubTUIJobAdded()
	unsubTUIJobDeleted()
	unsubTUITrimsChanged()
	unsubTUIJobsChange()
	unsubConnTUI()
	unsubSidecarTUI()

	// Report dropped messages (helps diagnose missed TUI updates). A dropped
	// job event is no longer a silently stale row — each streak of drops was
	// replayed by a full refresh (newTUIResync) — so this count is a
	// pressure signal, not a correctness one.
	if n := tuiDroppedJobs.Load(); n > 0 {
		s.log.Warn("TUI dropped job update messages (each streak replayed by a full refresh)",
			slog.Int64("count", n))
	}
	if n := tuiDroppedLogs.Load(); n > 0 {
		s.log.Warn("TUI dropped log messages", slog.Int64("count", n))
	}
}

// helperWarningOf is the terminal's warning for the sidecar's health: a sidecar
// that is down shows as failing tokens.
func helperWarningOf(h sidecar.Health) ythelper.Warning {
	if !h.Healthy {
		return ythelper.WarnTokens
	}
	return ythelper.WarnNone
}

// applyConfiguredLogLevel puts the running logger on a saved logs.log_level —
// but only when that CONFIGURED level changed since it was last applied. A
// -log-level override is a one-off diagnostic the logger alone carries; an
// explicit level choice ends it, a save of some other setting must not. Both
// save paths call this: the web PUT on its own change gate, the TUI save on
// every save (it has no pre-mutation snapshot to diff against).
func (s *runState) applyConfiguredLogLevel(level string) {
	if level == "" {
		return
	}
	s.configuredLogLevelMu.Lock()
	changed := !strings.EqualFold(level, s.configuredLogLevel)
	s.configuredLogLevel = level
	s.configuredLogLevelMu.Unlock()
	if changed {
		s.log.SetLevel(level)
	}
}

// requestDiskRecheck asks the periodic loop in run() for a disk reading now,
// for a save that changed the disk thresholds or the output directory.
// Coalescing and non-blocking: a request already pending covers this one,
// and a nil channel (a runState built by a test) makes it a no-op.
func (s *runState) requestDiskRecheck() {
	select {
	case s.diskRecheck <- struct{}{}:
	default:
	}
}

// firstCheckRecheckWait bounds R C's wait for the first cookie check of the
// process: a little over the check itself, which is two 15 s round trips.
const firstCheckRecheckWait = 35 * time.Second

// recheckCookiesForTUI is R C: run a cookie check now and answer with both
// platforms' verdicts and error strings.
//
// CheckNow's bool changes no wording of the feedback line. It is read for
// one thing only, the wait in the second paragraph below.
//
// R C asks "what is the state of my cookies", and GetStatus answers that
// whether or not THIS keypress is the pass that produced the answer: a pass
// colliding with the 30-minute ticker returns the in-flight pass's verdicts,
// at worst one snapshot old, and every one of them is still a true statement
// about the credentials. The alternative would be to tell the operator "a
// refresh was already running", and there is no vocabulary for that here:
// cookies.RecheckReport renders per-platform VERDICTS and nothing else, and
// cookies.RefreshDeclinedCauses is the browser refresher's exhaustive,
// three-consumer-pinned set, not this one's. Adding a cause is a separate
// change; see CheckNow's own doc.
//
// The one case where the pass in flight is waited for: the first check of
// the process. The TUI is up while it runs, so R C can land in it, and the
// status then holds no verdict at all, only "unchecked"; reporting that
// would read as "unknown" for cookies nothing has looked at yet. The wait is
// bounded by `wait`, and the TUI calls this off its UI goroutine.
//
// The verdicts, not the booleans. Both booleans are false for a check that
// could not reach the site, and the feedback line built on them reported
// "not authenticated", a conclusion the check never drew.
//
// And the two error strings beside them, which is what the verdict on its
// own cannot say: RefreshUnknown means "this check learned nothing" and
// every cause produces the same three words. The same status object is
// projected onto the wire by CookieStatusPayload, which carries them too, so
// both surfaces answer R C's question with the same two facts.
//
// Passed through untouched, and safely: every producer of these strings is
// status-and-cause only and none interpolates a response body (the rule is
// stated in full at CookieStatusPayload). The TUI clamps the rendered line
// to the panel width (fitFeedback), so length is the renderer's problem.
func recheckCookiesForTUI(rs interface {
	CheckNow(context.Context) bool
	GetStatus() cookies.AuthStatus
	AwaitPass(context.Context) bool
}, wait time.Duration) (yt, tw cookies.RefreshVerdict, ytErr, twErr string) {
	ran := rs.CheckNow(context.Background())
	if !ran && rs.GetStatus().Unchecked() {
		waitCtx, cancelWait := context.WithTimeout(context.Background(), wait)
		rs.AwaitPass(waitCtx)
		cancelWait()
	}
	status := rs.GetStatus()
	return status.YouTubeVerification, status.TwitchVerification,
		status.YouTubeError, status.TwitchError
}

// newTUICookieStatusSender builds the one sender of cookie status to the
// TUI's status bar. The returned func queues the badges for auth on ch,
// without blocking, and returns the message it built.
//
// The TUI is up before the first cookie check answers (owner ruling amending
// R-H2), so three callers can overlap around that answer: runTUI's initial
// send, resendTUICookieStatus, and the check's own OnAuthChange. Each reads a
// status and then sends it, and an unchecked status read just before the
// check ended could be sent just after the checked one and leave the badges
// on "checking…" until the next transition. The latch serialises the sends,
// and an unchecked status that comes after a checked one went out is
// replaced by a fresh read from getStatus (checkedLatch), so a re-send asked
// for another reason (the active platforms) still goes out.
//
// relogin is the auto-cookie relogin map, keyed by lowercase platform name
// (audit cookies.md #44). It is applied unconditionally, and NOT gated on
// cookies.auto_enabled: the flag means a human has to sign in again, which a
// manual-cookie install must do by hand. The Web dashboard used to gate its
// copy of this and now does not; see updateStatusBar in web/public/app.js.
func newTUICookieStatusSender(
	getStatus func() cookies.AuthStatus,
	relogin func() map[string]bool,
	active func() (yt, tw bool),
	ch chan<- tui.CookieStatusMsg,
) func(cookies.AuthStatus) tui.CookieStatusMsg {
	var latch checkedLatch
	return func(auth cookies.AuthStatus) tui.CookieStatusMsg {
		defer latch.enter()()
		if !latch.admit(auth) {
			// Stale: send what the service holds now instead.
			auth = getStatus()
		}
		var msg tui.CookieStatusMsg
		msg.YT, msg.TW = cookieBadgesFor(auth, relogin())
		// The facts the session health is derived from. The bar derives the
		// health itself at every draw (cookies.SessionHealthOf, the one
		// predicate; the dashboard mirrors it), so it follows the clock.
		msg.YTSession, msg.TWSession = tui.SessionFactsOf(auth, "youtube"), tui.SessionFactsOf(auth, "twitch")
		msg.YTActive, msg.TWActive = active()
		select {
		case ch <- msg:
		default:
		}
		return msg
	}
}

// checkedLatch orders the cookie statuses sent to the TUI. AuthStatus.Checked
// only ever goes from false to true, so an unchecked status that arrives
// after a checked one is stale by definition, and admit refuses it. enter holds the
// lock for one whole send, so two senders cannot interleave either.
type checkedLatch struct {
	mu      sync.Mutex
	checked bool
}

// enter takes the latch for one send and returns the release.
func (l *checkedLatch) enter() func() {
	l.mu.Lock()
	return l.mu.Unlock
}

// admit reports whether auth may be sent; call it between enter and its
// release.
func (l *checkedLatch) admit(auth cookies.AuthStatus) bool {
	if auth.Unchecked() {
		return !l.checked
	}
	l.checked = true
	return true
}

// resendTUICookieStatus re-sends the TUI's cookie status line, whose
// platform indicators come from config.GetActivePlatforms — called from
// activePlatformsChanged (OnActivePlatformsChange) so a dashboard save
// reaches the status bar instead
// of waiting for the next auth transition. A no-op without a TUI (the slot
// is stored only by runTUI).
func (s *runState) resendTUICookieStatus() {
	if fn := s.authChangeTUI.Load(); fn != nil && s.cookieRefresh != nil {
		(*fn)(s.cookieRefresh.GetStatus())
	}
}

// httpsEnabled and ffmpegPathOrDefault read through the config store.
// Closures that outlive wiring must never touch s.cfg's fields directly:
// PUT /api/config assigns *cfg = cfgCopy under the store's lock, so an
// unlocked field read races a whole-struct replacement (CORE-24).
//
// httpsEnabled answers for the LISTENER once it is bound — its scheme is fixed
// at boot, like currentWebPort's port — and falls back to the setting before
// that. Everything local that must reach this server (the TUI's API client,
// O W, the yt-dlp plugin status and install) asks here.
func (s *runState) httpsEnabled() bool {
	if s.webServer != nil && s.webServer.ActualPort() > 0 {
		return s.webServer.TLSActive()
	}
	enabled := false
	s.configStore.Read(func(c *config.MoomboxConfig) { enabled = c.Network.HTTPSEnabled })
	return enabled
}

// carrySetupCookies is both setup wizards' CarryCookies: the cookies this run
// supplied — a browser login in the wizard or an import, which the running
// cookie service wrote at the cookie file this run booted with — carried into
// cookieFile, the one the wizard is about to save, and nothing when no login
// or import ran (cookies.AutoCookieService.CarryCookieFileTo).
func (s *runState) carrySetupCookies(cookieFile string) error {
	if s.autoCookieSvc == nil {
		return nil
	}
	return s.autoCookieSvc.CarryCookieFileTo(cookieFile)
}

// ffmpegPathOrDefault returns the configured FFmpeg path, or "ffmpeg" for
// the PATH lookup when none is set — the fallback every caller applied
// itself.
func (s *runState) ffmpegPathOrDefault() string {
	path := ""
	s.configStore.Read(func(c *config.MoomboxConfig) { path = c.Paths.FfmpegPath })
	if path == "" {
		return "ffmpeg"
	}
	return path
}

// configLoaded reports whether this run has a config file behind it.
//
// It is NOT a load-time constant: config.Save's last statement is
// `cfg.ConfigLoaded = true`, and Store.SaveLocked / Store.Update call Save on
// the very pointer s.cfg holds. The web handlers reach SaveLocked under the
// store's write lock while runTUI's body is still running — the HTTP server is
// up before the TUI starts — so the direct reads this replaced were a genuine
// data race, which the race detector confirms. The transition is only ever
// false -> true, so no caller's decision changes; the lock is what changes.
func (s *runState) configLoaded() bool {
	loaded := false
	s.configStore.Read(func(c *config.MoomboxConfig) { loaded = c.ConfigLoaded })
	return loaded
}

// readCookieFileCapped reads the cookie file an operator named for E I,
// refusing one larger than the Web import accepts (routes.MaxCookieImportBytes).
// A mistyped path to a recording used to be read whole into memory before
// the import could reject it. Only the size is reported, never the bytes.
func readCookieFileCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, routes.MaxCookieImportBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > routes.MaxCookieImportBytes {
		return nil, fmt.Errorf("that file is larger than the %d KiB a cookie file can be — check the path",
			routes.MaxCookieImportBytes/1024)
	}
	return data, nil
}

// checkUpdateFromTUI is the TUI's R V: a manual check. An up-to-date answer
// withdraws the release that was pending before the check (seen) — and only
// that one, so a release another check found during this one's round trip
// survives it, and is the answer: the release the server still holds, nil
// when it holds none. Answered nil instead, R V dropped the TUI's badge for a
// release the server and every dashboard still offered.
func (s *runState) checkUpdateFromTUI() (*tui.UpdateStatusMsg, error) {
	s.log.Info("Update check requested from TUI")
	seen := routes.SharedUpdateInfo.Load() // what an up-to-date answer may withdraw
	release, err := checkForUpdate(s.upd, context.Background())
	if err != nil {
		return nil, err
	}
	if release == nil {
		if tag := routes.ClearPendingUpdate(seen); tag != "" {
			announceUpdateCleared(s.wsHub, s.tuiUpdateStatusCh, tag)
		}
		kept := routes.SharedUpdateInfo.Load()
		if kept == nil {
			return nil, nil
		}
		return &tui.UpdateStatusMsg{Version: kept.Version, TagName: kept.TagName, ReleaseNotes: kept.ReleaseNotes}, nil
	}
	routes.SharedUpdateInfo.Store(release)
	s.wsHub.Broadcast("update_available", release)
	return &tui.UpdateStatusMsg{
		Version:      release.Version,
		TagName:      release.TagName,
		ReleaseNotes: release.ReleaseNotes,
	}, nil
}

// applyUpdateFromTUI is the TUI's R U, and the U beside a pending update's
// notes: it installs the release tagged tag, the one the TUI shows, and only
// while that is still the pending release (routes.PendingUpdate) — the rule
// POST /api/update/apply holds the dashboard's dialog to. It used to install
// whatever was pending, so a TUI whose copy of the pending release was stale
// applied a release whose notes were never on screen.
//
// The bool is updateApplyAnswer's: true when the updater declined because an
// apply is already running or placed, which R U shows as a notice and not as
// "Update failed" (owner ruling R-H3).
func (s *runState) applyUpdateFromTUI(tag string) (string, bool) {
	release, err := routes.PendingUpdate(tag)
	if err != nil {
		s.resyncTUIUpdate(tag, err)
		return err.Error(), false
	}
	s.log.Info("Update requested from TUI", slog.String("version", release.TagName))
	if err := s.upd.ApplyUpdate(context.Background(), release); err != nil {
		text, refused := updateApplyAnswer(err)
		if refused {
			s.log.Info("[Updater] Update not started from the TUI", slog.String("reason", text))
		} else {
			s.log.Error("[Updater] Update failed", slog.String("error", text))
		}
		return text, refused
	}
	s.triggerRestart("TUI update")
	return "", false
}

// updateApplyAnswer is what the TUI is told about an ApplyUpdate error: its
// text, and whether it is one of the updater's two refusals
// (updater.ErrApplyInProgress, updater.ErrRestartPending) — then in the
// refusal's own words, the ones POST /api/update/apply answers with its 409.
func updateApplyAnswer(err error) (text string, refused bool) {
	if err == nil {
		return "", false
	}
	for _, refusal := range []error{updater.ErrApplyInProgress, updater.ErrRestartPending} {
		if errors.Is(err, refusal) {
			return refusal.Error(), true
		}
	}
	return err.Error(), false
}

// dismissUpdateFromTUI is the TUI's S beside a pending update's notes: it
// skips tag through routes.DismissUpdate, the helper POST /api/update/dismiss
// uses, and then announces the withdrawal the way that route does (its
// OnCleared). Every open dashboard holds its own copy of the pending release,
// and a skip from here used to reach none of them: the badge stayed up until a
// reload, and its Update Now and Skip answered "no update available" and "no
// update pending". A skip DismissUpdate refuses — tag is no longer the pending
// release — saves nothing and re-syncs the TUI instead.
func (s *runState) dismissUpdateFromTUI(tag string) error {
	if err := routes.DismissUpdate(s.configStore, tag); err != nil {
		s.resyncTUIUpdate(tag, err)
		return err
	}
	announceUpdateCleared(s.wsHub, s.tuiUpdateStatusCh, tag)
	return nil
}

// resyncTUIUpdate hands the TUI the server's pending release after an apply
// or a skip of tag was refused because the TUI's own copy is stale — a
// release found or withdrawn while its message to the TUI was dropped (the
// channel is non-blocking). A newer release lights the badge in its place, so
// R N shows the notes the operator has to read first; none pending clears it.
// Any other refusal leaves the badge alone.
func (s *runState) resyncTUIUpdate(tag string, err error) {
	var msg tui.UpdateStatusMsg
	var stale *routes.StalePendingError
	switch {
	case errors.As(err, &stale):
		msg = tui.UpdateStatusMsg{Version: stale.Pending.Version, TagName: stale.Pending.TagName, ReleaseNotes: stale.Pending.ReleaseNotes}
	case errors.Is(err, routes.ErrNoUpdatePending):
		msg = tui.UpdateStatusMsg{TagName: tag}
	default:
		return
	}
	select {
	case s.tuiUpdateStatusCh <- msg:
	default:
	}
}

// forwardTUILogs copies the logger's lines into the TUI's log channel until
// ctx ends, skipping every line numbered at or below backfillSeq: the backfill
// the log panel was seeded with already holds those. The subscription is
// taken before the backfill is read so that no line falls between the two,
// which means a line logged in between is in both — and the panel showed it
// twice (the dashboard's W24-14, at the TUI's start). A full channel drops the
// line and counts it.
//
// Not a `range` over sub: UnsubscribeLines never closes the channel (see
// Logger.Subscribe), and the TUI's exit cancels ctx before it unsubscribes.
func forwardTUILogs(ctx context.Context, sub <-chan logger.Line, backfillSeq uint64, logCh chan<- string, dropped *atomic.Int64) {
	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-sub:
			if !ok {
				return
			}
			if line.Seq <= backfillSeq {
				continue
			}
			select {
			case logCh <- line.Text:
			default:
				dropped.Add(1)
			}
		}
	}
}

// tuiChapterView is a routes.ChapterImportView in the TUI's own shape (the
// tui package does not import routes); nil is the zero view.
func tuiChapterView(v *routes.ChapterImportView) tui.ChapterImportView {
	if v == nil {
		return tui.ChapterImportView{}
	}
	rows := func(list []routes.Chapter) []tui.ChapterImportRow {
		out := make([]tui.ChapterImportRow, 0, len(list))
		for _, c := range list {
			out = append(out, tui.ChapterImportRow{Start: c.Start, End: c.End, Title: c.Title})
		}
		return out
	}
	return tui.ChapterImportView{
		Chapters:             rows(v.Chapters),
		Current:              rows(v.Current),
		HasOriginal:          v.HasOriginal,
		OffsetSeconds:        v.OffsetSeconds,
		DefaultOffsetSeconds: v.DefaultOffsetSeconds,
		DefaultOffsetText:    v.DefaultOffsetText,
		DefaultOffsetNote:    v.DefaultOffsetNote,
		Split:                v.Split,
		Error:                v.Error,
		Embedded:             v.Embedded,
		EmbedError:           v.EmbedError,
	}
}

// muxRefusal marks the worker's refusals of a Mux — ErrNotAllowed and
// ErrStagingBusy (REST's 409), ErrJobNotFound (its 404) — as a
// tui.RefusalError, so A M shows their text as REST answers it; any other
// error is a fault, which A M reports as "Mux failed: ...".
func muxRefusal(err error) error {
	if errors.Is(err, worker.ErrNotAllowed) || errors.Is(err, worker.ErrStagingBusy) || errors.Is(err, worker.ErrJobNotFound) {
		return tui.RefusalError{Err: err}
	}
	return err
}

// quietIfAlreadyPending answers the worker's ErrAlreadyPending — the same
// verb is already waiting on the job, or running — as the success it is to
// the operator (owner ruling R-A3), as the REST layer does (refuseVerbError);
// every other error is the refusal the TUI shows in red.
func quietIfAlreadyPending(err error) error {
	if errors.Is(err, worker.ErrAlreadyPending) {
		return nil
	}
	return err
}
