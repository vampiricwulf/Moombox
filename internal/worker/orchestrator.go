package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/chat"
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/notifications"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

const (
	streamEndVerifyInterval = 5 * time.Minute
	streamSegmentTimeout    = 10 * time.Minute
	// maxConsecutiveLiveChecks pairs with streamEndVerifyInterval (5 min):
	// 6 × 5 min = 30-minute "stream actually ended?" verification window
	// before we accept that the live stream is over (audit reports/worker.md F40).
	maxConsecutiveLiveChecks = 6
	chatWaitTimeout          = 2 * time.Minute
	qualityMonitorInterval   = 30 * time.Second
	// maxVodRefreshAttempts bounds the post-live URL-refresh loop. Googlevideo
	// URLs live ~6h; a marathon post-live backfill can need several refreshes
	// to finish. 4 attempts ≈ 24h of wall clock, past which the incomplete_tail
	// flag + manual retry take over.
	maxVodRefreshAttempts = 4
)

// minSegmentDuration is the shortest part a quality split keeps: a change
// that comes sooner is ignored, and a part that ends sooner is discarded
// rather than muxed. A variable so tests need not wait it out.
var minSegmentDuration = 10 * time.Second

// newSegmentDownloader is engine.NewSegmentDownloader behind a package var, so
// the package's tests can run the real engine loops the orchestrator builds at
// millisecond scale (SegmentDownloader.SetFastDelaysForTests) — their fake
// servers answer at once, and the production retry, reload and connectivity
// waits are all that is left of their run time. Production never writes it.
var newSegmentDownloader = engine.NewSegmentDownloader

// Connectivity is the subset of *connectivity.Monitor the orchestrator uses.
// Defined as an interface so tests can pass a fake and so callers don't have
// to unbundle the monitor's methods into separate func-pointer parameters
// (audit reports/worker.md F54).
type Connectivity interface {
	IsOnline() bool
	OnStateChange(fn func(online bool)) func()
}

// connIsOnline returns a func that calls c.IsOnline, or nil when c is nil.
// Strategies take a func() bool parameter for online checks; this adapts a
// Connectivity value back to that shape without leaking nil pointer calls.
func connIsOnline(c Connectivity) func() bool {
	if c == nil {
		return nil
	}
	return c.IsOnline
}

// DownloadOrchestrator coordinates the full download lifecycle for a job.
type DownloadOrchestrator struct {
	// muxer is guarded by muxerMu: paths.ffmpeg_path is hot-reloadable, and
	// SetFfmpegPath swaps it while downloads run. Read it through mux(),
	// never directly.
	muxer        *engine.Muxer
	muxerMu      sync.RWMutex
	db           *database.Database
	queue        *JobQueue
	cipherSolver *cipher.GojaResolver
	routedCipher cipher.Solver
	potProvider  *bgutils.PotProvider
	notifier     notifications.Sender
	// gapFillKick wakes the worker's gap-fill sweep (runTwitchGapFills) when
	// a live Twitch job finishes and its staging cleanup has run
	// (kickGapFills), so its first look at the archive VOD happens at once
	// rather than at the next 5-minute tick. Buffered 1: a kick while one is
	// pending is dropped, the pending sweep covers it.
	gapFillKick chan struct{}
	// newGapFiller makes the filler a live Twitch capture's early fetch runs
	// on (startEarlyGapFetch); the worker sets it to its newTwitchGapFiller.
	// nil runs no early fetch.
	newGapFiller func() *twitchGapFiller
	conn         Connectivity
	// twitchChats is the live Twitch IRC chat downloaders, shared with the
	// DownloadWorker that owns this orchestrator (NewDownloadWorker assigns
	// ONE registry to both). ExecuteTwitch registers into it; cmd/moombox
	// broadcasts through the worker's accessor. nil is inert.
	twitchChats *twitchChatRegistry
	// runChats is the worker's run-chat registry (runChatRegistry): every chat
	// downloader this orchestrator builds is registered with its job's run.
	// Nil on an orchestrator built on its own, which registers nothing.
	runChats *runChatRegistry
	// trims is the trim service both UIs use (DownloadWorkerDeps.TrimService),
	// which the post-download trim runs through. It built a TrimService of its
	// own, whose one-trim-per-job slot the shared one could not see: a
	// dashboard trim of the range the post-download trim was encoding started
	// beside it, both FFmpegs wrote the same .partial.mp4, and the clip stored
	// was unplayable. Nor did the dashboard see that trim running.
	trims  *TrimService
	logger logger

	// waitArchiveRewrite holds a finalize while a chapter import rewrites the
	// job's archive (DownloadWorker.waitChapterImport, set by the worker;
	// owner decision PR-M5) and reports false when ctx ends first. nil (an
	// orchestrator a test builds by struct literal) never waits.
	waitArchiveRewrite func(ctx context.Context, jobID, what string) bool

	// shuttingDown is the worker's one answer to "has the stop begun"
	// (DownloadWorker.shuttingDown, set by the worker; owner ruling R3-8),
	// read through stopping. nil (an orchestrator a test builds by struct
	// literal) is never stopping.
	shuttingDown func() bool

	// globalOutputDir is paths.output_directory as it stands now, absolute
	// (resolveOutputDir; set by the worker): what the rows' relative columns
	// are read against when a finalize asks whether another row names a file
	// (otherRows). nil (an orchestrator a test builds by struct literal)
	// reads as the default directory.
	globalOutputDir func() string

	// beginFinishing marks a finalize whose archive is written, so a late
	// Cancel is refused rather than land before the Finished write
	// (DownloadWorker.beginFinishing, set by the worker; owner ruling R-C1).
	// muxed says the finalize's mux work completed; with it, a row a Cancel
	// reached just before the mark is re-claimed (reclaimed true; owner ruling
	// R-H2). ok false: the row is no longer the finalize's, and it stops. nil
	// (an orchestrator a test builds by struct literal) always goes on.
	beginFinishing func(jobID string, muxed bool) (release func(), reclaimed, ok bool)

	// muxRootCtx parents every mux that must OUTLIVE its job's own context —
	// the background part muxes, the connectivity-outage finalize and the
	// off-queue restart mux, all of which used context.Background() and were
	// therefore unreachable from DownloadWorker.Stop. muxRootCancel is what
	// Stop cuts (owner decision O-E): the 10 s shutdown backstop "fires
	// routinely" while a part mux drains, and on Windows the orphaned FFmpeg
	// then lived on in the LAUNCHER's kill-on-close job object while the
	// respawned child re-muxed the same output with -y. It dies with the
	// child now (internal/childproc, W28-A01), but cancelled is still the
	// orderly end. Partial part files are re-muxed on restart, so cancelling
	// costs nothing.
	muxRootCtx    context.Context
	muxRootCancel context.CancelFunc
}

// NewDownloadOrchestrator creates a new orchestrator.
// routedCs is the composite cipher.Solver (sidecar primary, goja fallback)
// used for sig/n-param URL decryption in download strategies.  cs
// (*GojaResolver) is kept for GetSts, InvalidateSolver, and other
// goja-internal operations.
func NewDownloadOrchestrator(db *database.Database, queue *JobQueue, ffmpegPath string, logger logger, cs *cipher.GojaResolver, routedCs cipher.Solver, pp *bgutils.PotProvider, nm notifications.Sender, conn Connectivity) *DownloadOrchestrator {
	muxRootCtx, muxRootCancel := context.WithCancel(context.Background())
	return &DownloadOrchestrator{
		muxer:         engine.NewMuxer(ffmpegPath, logger),
		db:            db,
		queue:         queue,
		cipherSolver:  cs,
		routedCipher:  routedCs,
		potProvider:   pp,
		notifier:      nm,
		gapFillKick:   make(chan struct{}, 1),
		conn:          conn,
		logger:        logger,
		muxRootCtx:    muxRootCtx,
		muxRootCancel: muxRootCancel,
	}
}

// SetFfmpegPath rebuilds the muxer for a new ffmpeg path (config hot-reload),
// mirroring TrimService.SetFfmpegPath. Downloads already in flight keep the
// muxer they captured; new muxes, probes and part merges see the new binary.
// A post-download trim runs through the shared trim service, which the same
// reload re-points on its own (cmd/moombox applyFfmpegPath).
func (o *DownloadOrchestrator) SetFfmpegPath(path string) {
	m := engine.NewMuxer(path, o.logger)
	o.muxerMu.Lock()
	o.muxer = m
	o.muxerMu.Unlock()
}

// mux returns the current muxer under the read lock.
func (o *DownloadOrchestrator) mux() *engine.Muxer {
	o.muxerMu.RLock()
	defer o.muxerMu.RUnlock()
	return o.muxer
}

// errDownloadSetup marks ExecuteWithChat's failure to set the download up —
// strategy.Download, whose first fetch (the HLS master playlist, the DASH
// manifest) is made outside the engine's own outage waits. Reads as
// "setup download: <cause>". processJob waits one that met a connectivity
// outage out and runs the job again (waitOutSetupOutage).
var errDownloadSetup = errors.New("setup download")

// ExecuteWithChat runs the full download pipeline for a YouTube job,
// optionally with a pre-started chat downloader.
func (o *DownloadOrchestrator) ExecuteWithChat(ctx context.Context, jobCtx *JobContext, videoInfo *youtube.VideoInfo, isVod bool, existingChat *chat.ChatDownloader) error {
	o.logger.Info("starting download", "videoID", jobCtx.Job.VideoID, "isVod", isVod)

	// Subscribe to job status changes for cancellation. Job deletion is
	// handled upstream in processJob (OnJobDeleted registered there covers the
	// full job lifecycle including this function); cancel() here propagates
	// through the parent context automatically. Subscribed BEFORE the status
	// write below, so a Cancel lands either before it, where the write finds
	// it, or after it, where this listener hears it.
	jobCtx2, cancel := context.WithCancel(ctx)
	defer cancel()

	// The ID is read once, here: the callback runs on whichever goroutine
	// wrote the row, and muxAndFinalize replaces jobCtx.Job with a fresh read
	// while those writes continue, so reading jobCtx.Job inside it was a race.
	jobID := jobCtx.Job.ID
	unsubscribe := o.db.OnJobUpdate(func(updatedJob *database.Job) {
		if updatedJob.ID == jobID && updatedJob.Status == database.StatusCancelled {
			o.logger.Info("cancel detected via DB listener", "jobID", jobID)
			cancel()
		}
	})
	defer unsubscribe()

	ctx = jobCtx2

	// Update status — on a row with no outcome only. This was decided on
	// processJob's read of the row, and an operator's Cancel writes the row
	// before it cancels the run: one that lands after the stream processor's
	// go-live write, or after processJob's last ctx check, is in the row and
	// not yet in ctx. The pre-check that stood here read the row and stopped
	// on Cancelled, and a Cancel that landed between that read and the write
	// was still written over. A refusal for the row's outcome (Cancelled,
	// or the row gone) stops the run before "Download Starting" is sent; a
	// write that failed on a row with none does not (writeUnlessOutcome).
	updates := map[string]any{
		"status": database.StatusDownloading,
	}
	if jobCtx.Job.DownloadStartedAt == "" {
		updates["download_started_at"] = time.Now().UTC().Format(time.RFC3339)
	}
	if writeUnlessOutcome(o.db, jobCtx.Job.ID, updates) {
		if existingChat != nil {
			existingChat.Stop()
		}
		return ErrCancelled
	}

	// Send "Download Starting" notification
	if o.notifier != nil {
		dlType := "Live Stream"
		desc := fmt.Sprintf("Now live — beginning download: %s", notifications.EscapeMarkdown(jobCtx.Job.Title))
		if isVod {
			dlType = "VOD"
			desc = fmt.Sprintf("Beginning download: %s", notifications.EscapeMarkdown(jobCtx.Job.Title))
		}
		startFields := []notifications.Field{
			{Name: "Channel", Value: notifications.EscapeMarkdown(jobCtx.Job.ChannelName), Inline: true},
			{Name: "Type", Value: dlType, Inline: true},
		}
		// Include scheduled start time if available
		if t := parseRFC3339(jobCtx.Job.StreamStartTime); !t.IsZero() {
			startFields = append(startFields, notifications.Field{
				Name: "Scheduled For", Value: notifications.Timestamp(t), Inline: true,
			})
		}
		// Include format selection details with human-readable labels
		if jobCtx.Job.SelectedVideoItag != nil {
			label := "None"
			if *jobCtx.Job.SelectedVideoItag >= 0 {
				itag := *jobCtx.Job.SelectedVideoItag
				label = fmt.Sprintf("itag %d", itag)
				if videoInfo != nil {
					for _, f := range videoInfo.Formats {
						if f.Itag == itag && f.QualityLabel != "" {
							label = f.QualityLabel
							break
						}
					}
				}
			}
			startFields = append(startFields, notifications.Field{Name: "Video", Value: label, Inline: true})
		}
		if jobCtx.Job.SelectedAudioItag != nil {
			label := "None"
			if *jobCtx.Job.SelectedAudioItag >= 0 {
				label = fmt.Sprintf("itag %d", *jobCtx.Job.SelectedAudioItag)
			}
			startFields = append(startFields, notifications.Field{Name: "Audio", Value: label, Inline: true})
		}
		// Include post-download trim info
		if jobCtx.Job.StartTime != nil || jobCtx.Job.EndTime != nil {
			startStr := "00:00"
			endStr := "end"
			if jobCtx.Job.StartTime != nil {
				startStr = FormatSecondsToTimestamp(*jobCtx.Job.StartTime)
			}
			if jobCtx.Job.EndTime != nil {
				endStr = FormatSecondsToTimestamp(*jobCtx.Job.EndTime)
			}
			startFields = append(startFields, notifications.Field{
				Name: "Post-Download Trim", Value: startStr + " - " + endStr,
			})
		}
		// The one row→facts mapper (notify_facts.go), as every other job send
		// in this package uses it. `downloading` is a lifecycle event and
		// Manager.planLifecycle keys on Opts.JobID, so an embed without one
		// can never be folded into the job's edited message; the footer's
		// platform and the dashboard deep link ride along with it.
		f := NotifyFacts(jobCtx.Job)
		o.notifier.Send("YouTube Download Starting",
			desc,
			notifications.TypeDownload,
			startFields,
			notifications.SendOptions{
				URL:       f.URL,
				Thumbnail: f.ThumbnailURL,
				Event:     "downloading",
				Author:    notifyAuthor(f),
				Platform:  f.Platform,
				JobID:     f.ID,
			},
		)
	}

	// Create staging directory
	if err := os.MkdirAll(jobCtx.StagingDir, 0o755); err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}

	// Update early chat output file now that staging dir exists
	if existingChat != nil {
		chatPath := filepath.Join(jobCtx.StagingDir, "chat.json")
		existingChat.SetOutputFile(chatPath)
	}

	// Resume into the correct part after a restart (mirrors ExecuteTwitch's
	// discovery): a live job restarted after a quality split must not append
	// into staging whose part index is already muxed — finalize skips
	// recorded indices, so everything captured after the restart would be
	// silently dropped when staging is cleaned up. strategyCtx carries the
	// part's staging dir into the downloaders; jobCtx (root) keeps flowing
	// to chat and finalize.
	strategyCtx := jobCtx
	startSegmentIndex := 0
	startPartResumed := false
	if !isVod {
		var resumeDir string
		startSegmentIndex, resumeDir = o.discoverResumeSegment(jobCtx)
		if resumeDir != jobCtx.StagingDir {
			if mkErr := os.MkdirAll(resumeDir, 0o755); mkErr != nil {
				return fmt.Errorf("create resume part staging dir: %w", mkErr)
			}
			segCtx := *jobCtx
			segCtx.StagingDir = resumeDir
			strategyCtx = &segCtx
			o.logger.Info("resuming YouTube job in part staging",
				"part", startSegmentIndex+1, "dir", resumeDir, "jobID", jobCtx.Job.ID)
		}
		// Staged data pre-dating this session: the short-segment rule must
		// not treat the resumed part as a discardable <10s span (the
		// session-local timer doesn't measure the part's true age).
		startPartResumed = discoverStagingMedia(strategyCtx.StagingDir) != nil
	} else if err := o.claimStagingRootForVod(jobCtx); err != nil {
		// A VOD run records from the start into the staging ROOT. On a job
		// that already split into parts the root is part 0's, and the
		// finalize ignored — then deleted — the complete download written
		// there (vod_supersede.go).
		return fmt.Errorf("prepare staging for the from-the-start download: %w", err)
	}

	// Select download strategy (A1: pass cipher/pot to strategies)
	var result *DownloadResult
	// liveEnded is what the live loop reports about its capture's end
	// (liveEnd): whether YouTube confirmed the stream over, and
	// waitedForResume, which is worker-level Tier 2 evidence, finalize-scoped: true
	// when the live loop's noteRefreshFailure evidence-latch is CURRENTLY
	// armed (or gave up directly out of an unresolved one) — this fires
	// whenever resume evidence held on a failed refresh, whether or not
	// shouldWaitForResume itself actually permitted a wait for it (I1 fix:
	// interruption_timeout=0 disables the WAIT, not this latch) — cleared
	// again by runLiveStreamDownload at every later successful refresh, so
	// a broadcast that actually resumed doesn't permanently taint a clean
	// finish. Set by runLiveStreamDownload below; always the zero value on
	// the VOD branch.
	var liveEnded liveEnd

	// The yt:stretch display aspect, recorded in the staging root for the
	// archive mux (recordDisplayAspect) — or cleared, for a video that no
	// longer asks for one. A failure costs only the aspect fix, so it is
	// logged, not fatal.
	if err := recordDisplayAspect(jobCtx.StagingDir, videoInfo.StretchedRatio); err != nil {
		jobCtx.Logger.Warn("could not record the yt:stretch display aspect; the archive keeps its stored aspect",
			"jobID", jobCtx.Job.ID, "ratio", videoInfo.StretchedRatio, "err", err)
	} else if videoInfo.StretchedRatio > 0 && videoInfo.StretchedRatio != 1 {
		jobCtx.Logger.Info("yt:stretch: the archive's display aspect will be set at mux",
			"jobID", jobCtx.Job.ID, "ratio", videoInfo.StretchedRatio)
	}

	// A live capture's thumbnail, staged now in case it cannot be fetched at
	// the finalize (stageStartThumbnail, owner ruling R2-X2). In the
	// background; the deferred stop cancels a fetch still running and waits
	// for it, so nothing is written into staging after this returns.
	if !isVod {
		defer o.stageStartThumbnail(ctx, jobCtx)()
	}

	strategy, err := selectDownloadStrategy(isVod, videoInfo)
	if err != nil {
		return err
	}
	o.logger.Debug("download strategy selection",
		"isVod", isVod,
		"streamStatus", videoInfo.StreamStatus,
		"hasDash", videoInfo.DashManifestURL != "",
		"hasHls", videoInfo.HlsManifestURL != "",
		"formatCount", len(videoInfo.Formats),
		"strategy", strategy.Kind())
	if videoInfo.JSLess {
		// yt-dlp's own warning when it extracts without a JS runtime
		// (_video.py:2994-3000); here no solver could answer the player
		// (owner ruling RV-16): the extraction ranked visionos first, and
		// the renditions only a JS-solving client serves are not there.
		jobCtx.Logger.Warn("[Cipher] no solver can answer this player's JS challenges (the cipher sidecar is disabled or not running, and the goja fallback refuses the player or there is no player to solve with) — YouTube formats were ranked for a download without player JS (visionos first), and some formats may be missing",
			"jobID", jobCtx.Job.ID)
	}
	deps := &StrategyDeps{
		CipherSolver:       o.cipherSolver,
		RoutedCipherSolver: o.routedCipher,
		PotProvider:        o.potProvider,
		IsOnline:           connIsOnline(o.conn),
	}

	// Seed the continuation position from the DB sequences when restart
	// discovery routed into a non-root part dir: a FRESH dir has no resume
	// sidecar, and the strategies' DB fallback resets to segment 0 when the
	// output file is missing — re-downloading the whole broadcast into the
	// new part. last_video_seq/last_audio_seq hold the LAST-WRITTEN seq
	// uniformly (the HLS downloader was normalized to the DASH convention),
	// so +1 is the next segment regardless of which strategy persisted it
	// or which one runs now. A valid sidecar (resuming into an unmuxed
	// part) still takes priority in the engine.
	if strategyCtx != jobCtx {
		vSeed, aSeed := 0, 0
		if jobCtx.Job.LastVideoSeq != nil && *jobCtx.Job.LastVideoSeq > 0 {
			vSeed = *jobCtx.Job.LastVideoSeq + 1
		}
		if jobCtx.Job.LastAudioSeq != nil && *jobCtx.Job.LastAudioSeq > 0 {
			aSeed = *jobCtx.Job.LastAudioSeq + 1
		}
		// YouTube live A/V share one segment timeline, so the two seeds are
		// numerically close in any healthy row. A missing or wildly diverged
		// audio seed means it's stale from a previous session SHAPE — a capture of a
		// muxed HLS master carries no separate audio downloader (and old builds
		// zeroed the column outright) — and force-starting audio there would
		// rewind hours of audio into this part. Align it to the video seed.
		const avSeedTolerance = 50 // ~2-4 min of segments
		if vSeed > 0 && (aSeed == 0 || aSeed < vSeed-avSeedTolerance || aSeed > vSeed+avSeedTolerance) {
			// Log before overwriting so a rare mis-seed (audio legitimately
			// lagging video past the tolerance after a long outage) is
			// diagnosable from the job log rather than silently realigned.
			o.logger.Info("restart seed: audio seq diverged from video, realigning to video seed",
				"audioSeed", aSeed, "videoSeed", vSeed, "tolerance", avSeedTolerance, "jobID", jobCtx.Job.ID)
			aSeed = vSeed
		}
		strategyCtx.VideoStartSeq = vSeed
		strategyCtx.AudioStartSeq = aSeed
	}

	// The setup, and the one ExecuteWithChat falls to when it fails for want
	// of a GVS token or on the player's JS challenges (setupWithFallback): a
	// live capture records its HLS playlist instead, a VOD or post-live DASH
	// manifest with no token falls to the stream's other formats, a post-live
	// manifest-free one runs again on the formats that need no player JS. A
	// job cancelled meanwhile sets up nothing more.
	result, err = setupWithFallback(ctx, strategyCtx, strategy, isVod, videoInfo, deps)
	// Only the job's first part can be a late start (PR-R2): a restart that
	// resumes into a later part (startSegmentIndex > 0, a quality or gap
	// split already recorded part 1) and falls to the live edge there has
	// the broadcast's start in its earlier part — or, if part 1 itself fell
	// back, the reason is on the row from then — so it records nothing and
	// sends no "the start cannot be recorded" alert.
	if err == nil && result != nil && result.LiveEdgeReason != "" && startSegmentIndex == 0 {
		o.recordLiveEdgeStart(jobCtx, result.LiveEdgeReason)
	}

	// The restart seeds are single-use — the initial downloaders above
	// consumed them. Later refreshDownload call sites manage these fields
	// set-then-clear around each refresh; a stale forced seq surviving on
	// strategyCtx (== curCtx in the live loop) would rewind a stall-refresh
	// hours later to the restart position, duplicating media in the part.
	strategyCtx.VideoStartSeq = 0
	strategyCtx.AudioStartSeq = 0

	if err != nil {
		return fmt.Errorf("%w: %w", errDownloadSetup, err)
	}

	// Check abort immediately after download setup — avoid false progress updates
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Setup progress tracking. The deferred Close covers the exit paths
	// that never reach Finalize (download error, ctx cancel) — without it a
	// pending wait activity would keep the refresh loop rewriting the
	// terminal job's progress line every second for the process lifetime.
	tracker := NewProgressTracker(o.db, jobCtx.Job.ID, o.logger, jobCtx.Config.ProgressInterval)
	defer tracker.Close()

	o.attachTrackerAndProgress(tracker, result)

	// A3: Start chat downloader in parallel
	chatDl := existingChat
	var chatDone chan struct{}
	if !jobCtx.Config.DownloadChat && chatDl != nil {
		// download_chat is disabled but we inherited a pre-started chat — stop it
		chatDl.Stop()
		chatDl = nil
	}
	if chatDl == nil && jobCtx.Config.DownloadChat {
		chatDl = o.setupChatDownloader(ctx, jobCtx, videoInfo)
	}
	// chatRec carries Start's terminal error to the verdict below. Declared
	// out here because it outlives the goroutine.
	var chatRec chatOutcome
	if chatDl != nil {
		chatDone = make(chan struct{})
		chatDl.SetOnProgress(func(p chat.ChatProgress) {
			tracker.SetChatCount(p.MessageCount)
		})
		// The chat waits an outage out as the video does, rather than spending
		// its consecutive-error budget on it and giving the capture up for
		// good — this goroutine starts it once and never again. Set on the
		// inherited early chat as well as a new one.
		chatDl.SetIsOnline(connIsOnline(o.conn))
		go func() {
			defer close(chatDone)
			defer func() {
				if r := recover(); r != nil {
					// A panic is an outcome too: a downloader that died
					// mid-capture has not finished, and recording nothing here
					// would leave a previous run's verdict standing.
					chatRec.record(fmt.Errorf("panic in YouTube chat downloader: %v", r))
					o.logger.Error("panic in YouTube chat downloader", "jobID", jobID, "panic", fmt.Sprint(r))
				}
			}()
			chatRec.record(chatDl.Start(ctx))
		}()
	}

	// lastSegmentTime is the live loop's "a NEW segment landed" clock —
	// armed here (and re-armed at runLiveStreamDownload entry), advanced by
	// that loop's echo-suppressed onSegmentProgress. Shared with the
	// mayResume closure below so the chat-open resume signal releases once
	// chat AND segments have both been quiet for over
	// chatSignalJointIdleAfter — the chat endpoint often keeps issuing
	// continuations after a stream truly ends, and ungated that pinned the
	// pre-mux wait until the InterruptionTimeout ceiling. atomicTimeValue:
	// written from engine progress callbacks, read from the engine
	// download-loop goroutines and the worker live loop.
	var lastSegmentTime atomicTimeValue
	lastSegmentTime.StoreNow()

	// Interruption spec Tier 1 evidence (built once chatDl is resolved so it
	// closes over the final chatDl, not a pre-resolution nil/stale value).
	// Only consulted by the live branch below — VOD downloads never set
	// engine.SegmentDownloader.MayResume, so building this unconditionally
	// here is harmless for the VOD branch (simply unused).
	mayResume := buildMayResume(jobCtx.Interruption, chatDl, &lastSegmentTime)

	// Run download loop
	if isVod {
		// VOD: run downloaders, refreshing URLs across the ~6h googlevideo
		// lifetime for post-live jobs whose wall clock outlives one grant.
		result, err = o.runVodDownloadWithRefresh(ctx, jobCtx, result, tracker)
		// An HLS playlist the engine refused as encrypted (the DRM fallback's,
		// drmHlsFallback) is a stream nothing here can record.
		err = drmUnrecordable(err)

		if err == nil {
			// A zero-byte YouTube finish with a deep HeadSeq is checked for
			// confirmed segment eviction (marathon stream past the ~120h
			// retention window) before the ordinary incomplete-tail
			// accounting below, which assumes a ranging-but-incomplete
			// download rather than a from-the-start failure. Setting err
			// here routes through the normal err!=nil handling further
			// down in this function (chat cleanup, "download: %w" wrap) —
			// the two guards below then no-op for a non-nil err.
			err = o.diagnoseEvictedStart(ctx, jobCtx, videoInfo, result)
		}

		var incomplete bool
		var vSeq, vHead, aSeq, aHead int
		if err == nil {
			// The incomplete_tail flag and, on a split job's claimed root,
			// whether the download may supersede the parts — one verdict,
			// written before the Muxing status below so a restart mux finds
			// it too.
			incomplete, vSeq, vHead, aSeq, aHead = o.settleVodDownload(jobCtx, result)
		}

		// Set 100% progress after VOD download completes (finishVodWithChat equivalent)
		// Include audio percentage and chat count to match TS format. A
		// recording known to be missing its tail (incomplete) must NOT claim
		// 100% here — write an honest progress string instead (FIX 4).
		if err == nil {
			chatCount := 0
			if chatDl != nil {
				chatCount = chatDl.MessageCount()
			}
			var progressStr string
			var percent float64
			if incomplete {
				progressStr, percent = incompleteProgressString(vSeq, vHead, aSeq, aHead, chatCount)
			} else {
				progressStr = "V:100% A:100%"
				percent = 100.0
				if chatCount > 0 {
					progressStr += fmt.Sprintf(" C: %d", chatCount)
				}
			}
			// Close the tracker BEFORE this write, not at Finalize below: a
			// replay-chat tick landing between the two would re-render the
			// line (maybeUpdate stops at the closed flag, and only persists
			// the chat count from then on). Finalize still runs after and
			// flushes the gaps; Close is idempotent.
			tracker.Close()
			// Muxing now, not after the chat wait below — the live branch
			// writes it before that wait too, for the same reason. A VOD's chat
			// replay can page for hours after the media is complete, and a
			// restart in that window found the row still Downloading,
			// re-probed it and downloaded the whole recording again (setting
			// the complete one aside). As Muxing, enqueueExistingJobs re-muxes
			// it from staging (muxOnRestart) — or, for an incomplete tail,
			// still sends it back through the refresh loop.
			//
			// On a row with no outcome only: an operator's Cancel whose row
			// write landed before this run's listener heard it (a slower
			// subscriber ahead of it holds the notification chain) was
			// written over, and the finalize ran on. A refusal stops the run
			// as a cancelled one, the complete download kept in staging.
			if writeUnlessOutcome(o.db, jobCtx.Job.ID, map[string]any{
				"status":   database.StatusMuxing,
				"progress": progressStr,
				"percent":  percent,
			}) {
				err = ErrCancelled
			}
		}
	} else {
		// Live: run with stream-end verification (A2). runLiveStreamDownload
		// returns the FINAL *DownloadResult (see its doc comment) — the loop
		// reassigns result locally on every quality refresh/split, so the
		// pre-call `result` variable would otherwise go stale the moment a
		// single refresh happens.
		result, liveEnded, err = o.runLiveStreamDownload(ctx, jobCtx, strategyCtx, startSegmentIndex, startPartResumed, videoInfo, result, tracker, mayResume, &lastSegmentTime)

		if err == nil {
			// Same eviction guard as the VOD branch (see its call site
			// comment): a marathon channel that's still nominally "live" but
			// has already scrolled its earliest segments out of the ~120h
			// retention window hits this via a different route — the fresh
			// downloader's first-segment hunt exhausts, runLiveStreamDownload
			// treats that as "no progress" and gives up after
			// maxConsecutiveLiveChecks still-live re-verifications, and
			// finalizes cleanly with zero bytes. Setting err here routes
			// through the same err!=nil handling below as every other
			// download failure in this function.
			err = o.diagnoseEvictedStart(ctx, jobCtx, videoInfo, result)
		}

		// Mirror the VOD branch's flag write (see finalizeIncompleteTail):
		// a live YouTube job whose MaxTimeout backstop fires behind head
		// finishes silently otherwise — the staging + resume sidecar it
		// needs for Resume to append the missing tail would be cleaned up
		// like any other cleanly-Finished job. Gated on the SAME err == nil
		// check as the eviction guard above (now possibly re-set by
		// diagnoseEvictedStart) so an eviction error still takes precedence
		// and is never overwritten by a flag write.
		if err == nil {
			o.finalizeIncompleteTail(jobCtx.Job.ID, result, liveEnded)
			// Muxing now, as the VOD branch does and for the same reason: the
			// engine cleared the resume sidecar the moment it saw the stream
			// end, and the chat wait below can hold this row for minutes. A
			// restart in that window found it still Downloading, re-probed a
			// stream now post-live, set the complete recording aside and
			// downloaded it again from the start. As Muxing,
			// enqueueExistingJobs re-muxes it from staging (muxOnRestart) — or,
			// for an incomplete tail, sends it back through the refresh loop.
			// On a row with no outcome only, as the VOD branch's.
			if writeUnlessOutcome(o.db, jobCtx.Job.ID, map[string]any{
				"status": database.StatusMuxing,
			}) {
				err = ErrCancelled
			}
		}
	}

	if err != nil {
		if errors.Is(err, ErrCancelled) {
			// A Muxing write — above, or at the live loop's stream end —
			// found an outcome on the row. ErrCancelled whatever ctx says by
			// now: the write after the Cancel's (a progress tick) carries the
			// Cancelled row to the listener, which cancels ctx, and processJob
			// read the context's error as a failure. Nothing is muxed;
			// staging stays for a later Mux or Resume, as on a cancel.
			o.cleanup(chatDl, chatDone)
			return ErrCancelled
		}
		if ctx.Err() != nil {
			// Shutdown: stop chat but preserve staging dir for resume.
			// cleanup IS this arm's old inline body — Stop, then the bounded
			// chatShutdownGrace wait — so the grace lives in one place
			// instead of a third literal 2*time.Second.
			o.cleanup(chatDl, chatDone)
			return ctx.Err()
		}
		o.cleanup(chatDl, chatDone)
		return fmt.Errorf("download: %w", err)
	}

	tracker.Finalize()

	// Sync total seq counts to last downloaded values so progress shows
	// matching values (e.g., "V: 150/150 A: 150/150") before muxing starts.
	syncUpdates := map[string]any{}
	if result.VideoDownloader != nil {
		if lastSeq := result.VideoDownloader.LastSeq(); lastSeq > 0 {
			syncUpdates["total_video_seq"] = lastSeq
		}
	}
	if result.AudioDownloader != nil {
		if lastSeq := result.AudioDownloader.LastSeq(); lastSeq > 0 {
			syncUpdates["total_audio_seq"] = lastSeq
		}
	}
	if len(syncUpdates) > 0 {
		o.db.UpdateJobFields(jobCtx.Job.ID, syncUpdates)
	}

	// Signal chat to finish and wait.
	// For live streams, MarkStreamEnded() wakes up the polling loop so it exits cleanly.
	// For VODs, chat replay should finish naturally (all pages fetched) — don't cancel it.
	if chatDl != nil {
		if !isVod {
			chatDl.MarkStreamEnded()
		}
		// resolveChatOutcome waits for the goroutine's completion signal
		// before reading chatRec — reading the verdict first can observe a
		// stale nil while the real outcome is still landing (fix round 1,
		// Important 3) — and turns an unconfirmed completion (the wait timed
		// out) into an explicit incomplete rather than letting a nil verdict
		// read as "finished".
		//
		// Owner decision O-A: a VOD waits for its chat to finish paging on a
		// bound scaled to the video's own length, with the download slot
		// released first (resolveVodChatOutcome does both) so the pool is not
		// held through a wait that is no longer downloading anything. A live
		// chat ends when the broadcast does, so the live path keeps the
		// two-minute cut.
		var outcome error
		if isVod {
			outcome = o.resolveVodChatOutcome(ctx, chatDl, &chatRec, chatDone, jobCtx.Job)
		} else {
			outcome = o.resolveChatOutcome(chatDl, &chatRec, chatDone, chatWaitTimeout, chatShutdownGrace)
		}
		o.recordChatOutcome(jobCtx, chatDl.MessageCount(), outcome)
	}

	// Check cancellation between download and mux — preserve staging for resume
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Set streamEndTime fallback for live streams only — VODs/premieres that were never
	// live don't have a meaningful stream end time, so leave it empty.
	if !isVod && jobCtx.Job.StreamEndTime == "" {
		endTime := computeStreamEndFallback(jobCtx.Job)
		o.db.UpdateJobFields(jobCtx.Job.ID, map[string]any{
			"stream_end_time": endTime,
		})
		jobCtx.Job.StreamEndTime = endTime
	}

	// Release download slot before muxing — mux is CPU-bound, not a download
	if o.queue != nil {
		o.queue.ReleaseDownloadSlot(jobCtx.Job.ID)
	}

	// Mux and finalize (B5: includes ffprobe metadata)
	if err := o.muxAndFinalize(ctx, jobCtx, result); err != nil {
		// A row deleted after its archive was written says so through the
		// error, whatever the delete did to ctx: processJob reclaims staging
		// on it (writeFinished).
		if _, gone := finishedRowGone(err); !gone && ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}

	o.trimAfterFinalize(ctx, jobCtx)
	return nil
}

// trimAfterFinalize runs the post-download trim a job asked for when it was
// added (StartTime/EndTime), once its recording is finalized, unless the run
// was cancelled or stopped meanwhile.
//
// A finalize that re-claimed its row from a Cancel (JobContext.FinishReclaimed,
// owner ruling R-H2) ran on with the run's context ended by that Cancel: the
// job is Finished, and the trim it asked for runs on the mux root, which only
// a shutdown cuts. Read off the run's context, the trim was skipped there
// with nothing said.
func (o *DownloadOrchestrator) trimAfterFinalize(ctx context.Context, jobCtx *JobContext) {
	if jobCtx.Job.StartTime == nil && jobCtx.Job.EndTime == nil {
		return
	}
	if jobCtx.FinishReclaimed {
		ctx = o.muxRoot()
	}
	if ctx.Err() != nil {
		return
	}
	o.postDownloadTrim(ctx, jobCtx.Job)
}

// postDownloadTrim creates the trim a job asked for when it was added
// (StartTime/EndTime), once its recording is finalized. A method of its own
// so its failure sends can be asserted without running a download.
//
// It runs through o.trims, the service both UIs use, so it holds the job's
// trim slot like any other trim (a dashboard or TUI trim of the job is
// refused while it encodes), shows in RunningTrims and trim_status, and
// TrimService.Stop reaches it.
func (o *DownloadOrchestrator) postDownloadTrim(ctx context.Context, job *database.Job) {
	o.logger.Info("creating post-download trim",
		"jobID", job.ID,
		"startTime", job.StartTime,
		"endTime", job.EndTime)

	if o.trims == nil {
		// Unreachable from cmd/moombox, which always hands the worker its
		// trim service; a worker built without one says so, not nothing.
		o.failPostDownloadTrim(job, errors.New("no trim service to run the trim"))
		return
	}
	startSec := 0.0
	if job.StartTime != nil {
		startSec = *job.StartTime
	}
	// Re-fetch job FIRST: muxAndFinalize set output_file and probed
	// length_seconds after jobCtx.Job was last refreshed, so for a live
	// recording with only StartTime set, the stale row would compute
	// endSec == 0 and skip the requested trim.
	freshJob, err := o.db.GetJob(job.ID)
	if err != nil {
		o.failPostDownloadTrim(job, fmt.Errorf("read the job: %w", err))
		return
	}
	if freshJob == nil {
		o.logger.Info("post-download trim skipped: the job was deleted", "jobID", job.ID)
		return
	}
	// Every way out from here that makes no trim says so. A start past the
	// end of the recording, an unknown length or a row no longer Finished
	// used to return in silence, and the trim the job asked for simply never
	// appeared. A row no longer Finished, and an end given at or before the
	// start, the service refuses with its own reason, sent below.
	var endSec float64
	switch {
	case job.EndTime != nil:
		endSec = *job.EndTime
	case freshJob.LengthSeconds != nil && *freshJob.LengthSeconds > 0:
		endSec = float64(*freshJob.LengthSeconds)
		if endSec <= startSec {
			o.failPostDownloadTrim(job, refuseTrim("start time (%s) is at or past the end of the recording (%s)",
				trimSeconds(startSec), trimSeconds(endSec)))
			return
		}
	default:
		o.failPostDownloadTrim(job, refuseTrim("the recording's length is unknown, so a trim with no end time cannot be made"))
		return
	}
	_, trimErr := o.trims.CreateTrim(ctx, freshJob, startSec, endSec, nil)
	if trimErr == nil {
		return
	}
	// The service sends Trim Failed itself for a trim that broke. A refusal
	// (the range the job asked for, or a trim of the job already running) it
	// leaves to its caller to answer, and a run cut short — by this context,
	// or by the service's Stop at shutdown, which leaves this context live —
	// it does not count as a failure. But nobody asked for this trim from a
	// dialog, so both are told here: one Trim Failed per failed post-download
	// trim, as before.
	// One the operator stopped (StopTrim) is an answer they gave: nothing to
	// tell them.
	if errors.Is(trimErr, ErrTrimStopped) {
		o.logger.Info("post-download trim stopped by the operator", "jobID", job.ID)
		return
	}
	_, refused := errors.AsType[*TrimRefusedError](trimErr)
	if refused || errors.Is(trimErr, errTrimInterrupted) {
		o.failPostDownloadTrim(job, trimErr)
		return
	}
	o.logger.Error("post-download trim failed", "err", trimErr, "jobID", job.ID)
}

// failPostDownloadTrim logs a post-download trim that made no file and sends
// Trim Failed for it — unless the job is gone: a job deleted before its trim
// ran, or while it ran (the trim service cancels a trim whose job is deleted,
// whichever context it runs under — the mux root of a re-claimed finalize
// included), is one whoever deleted it wants none of.
func (o *DownloadOrchestrator) failPostDownloadTrim(job *database.Job, trimErr error) {
	if fresh, err := o.db.GetJob(job.ID); err == nil && fresh == nil {
		o.logger.Info("post-download trim dropped: the job was deleted", "jobID", job.ID, "err", trimErr)
		return
	}
	o.logger.Error("post-download trim failed", "err", trimErr, "jobID", job.ID)
	o.sendTrimFailed(job, trimErr)
}

// sendTrimFailed is the "Trim Failed" embed for a post-download trim that did
// not produce a file, through the builder TrimService sends it with.
//
// A method rather than the inline block it was, for the same reason
// sendMuxingStarting is one: the only caller sits at the end of
// ExecuteWithChat, past the whole download, so nothing could assert on the
// embed it built — and the options it built by hand named no job.
func (o *DownloadOrchestrator) sendTrimFailed(job *database.Job, trimErr error) {
	sendTrimFailed(o.notifier, job, trimErr)
}

// attachTrackerAndProgress attaches the progress tracker to whatever
// downloaders `result` holds. Mechanical extraction of the block that used
// to run once inline in ExecuteWithChat before the isVod/live branch split —
// the VOD-refresh loop needs to re-run it after every rebuilt downloader
// pair, not just at job start.
func (o *DownloadOrchestrator) attachTrackerAndProgress(tracker *ProgressTracker, result *DownloadResult) {
	if result.VideoDownloader != nil {
		tracker.AttachVideoDownloader(result.VideoDownloader)
	}
	if result.AudioDownloader != nil {
		tracker.AttachAudioDownloader(result.AudioDownloader)
	}
}

// shouldRefreshVodDownload is the pure decision for one more refresh pass:
// the run must have ended knowing a tail is missing, must have actually
// advanced (a zero-progress rebuild would spin extraction calls against a
// dead stream), must have budget left, and the fresh extraction must still
// offer segment-addressable formats (a stream that finished processing into
// a true VOD is handled by the flag + retry path instead).
func shouldRefreshVodDownload(behindHead, progressed bool, attempt int, manifestlessStillAvailable bool) bool {
	return behindHead && progressed && attempt < maxVodRefreshAttempts && manifestlessStillAvailable
}

// runVodDownloadWithRefresh runs the VOD-branch downloaders, and — for
// YouTube post-live jobs that finalize behind head (URL expiry, POT decay)
// — re-extracts fresh URLs and continues from the last written segment,
// bounded by maxVodRefreshAttempts. The live branch has had this recovery
// via ErrQualityLost→refreshDownload since the beginning; the VOD branch
// ran exactly once, so any download whose wall clock outlived the ~6h URL
// lifetime was truncated.
func (o *DownloadOrchestrator) runVodDownloadWithRefresh(ctx context.Context, jobCtx *JobContext, result *DownloadResult, tracker *ProgressTracker) (*DownloadResult, error) {
	for attempt := 1; ; attempt++ {
		preVideo, preAudio := downloaderSeq(result.VideoDownloader), downloaderSeq(result.AudioDownloader)
		if err := o.runDownloaders(ctx, result); err != nil {
			return result, err
		}
		if jobCtx.Job.Platform != "youtube" || ctx.Err() != nil {
			return result, nil
		}
		behindHead := downloaderBehindHead(result.VideoDownloader) || downloaderBehindHead(result.AudioDownloader)
		progressed := downloaderSeq(result.VideoDownloader) > preVideo || downloaderSeq(result.AudioDownloader) > preAudio
		if !behindHead {
			return result, nil
		}
		freshInfo, err := jobCtx.YT.GetVideoInfo(ctx, jobCtx.Job.VideoID)
		if err != nil || freshInfo == nil {
			o.logger.Warn("VOD refresh: re-extraction failed; keeping incomplete result", "err", err, "jobID", jobCtx.Job.ID)
			return result, nil
		}
		if !shouldRefreshVodDownload(behindHead, progressed, attempt, HasManifestlessDashFormats(freshInfo.Formats)) {
			return result, nil
		}
		if result.VideoDownloader != nil {
			jobCtx.VideoStartSeq = downloaderSeq(result.VideoDownloader)
		}
		if result.AudioDownloader != nil {
			jobCtx.AudioStartSeq = downloaderSeq(result.AudioDownloader)
		}
		o.logger.Info("VOD refresh: tail incomplete, re-extracting and continuing",
			"attempt", attempt, "videoSeq", jobCtx.VideoStartSeq, "audioSeq", jobCtx.AudioStartSeq, "jobID", jobCtx.Job.ID)
		fresh, err := o.refreshDownload(ctx, jobCtx, freshInfo, false)
		// Single-use seeds, same invariant as every other refreshDownload call
		// site in this file: a stale forced seq surviving on jobCtx would
		// rewind a later attempt to this attempt's start position.
		jobCtx.VideoStartSeq = 0
		jobCtx.AudioStartSeq = 0
		if err != nil {
			o.logger.Warn("VOD refresh: rebuild failed; keeping incomplete result", "err", err, "jobID", jobCtx.Job.ID)
			return result, nil
		}
		if !refreshFormatMatches(result, fresh) {
			// The fresh extraction picked a different itag/resolution/fps than
			// the one already on disk (SelectBestDashStream silently falls
			// back when the pinned itag vanished from the refreshed pool).
			// Appending fresh's segments now would splice a different codec
			// under the existing init — a silent, unrecoverable mixed-codec
			// file. Keep the old (incomplete) result instead; the
			// incomplete_tail flag path above reports the truncation
			// truthfully so Retry can pick it up later.
			o.logger.Warn("refresh selected a different format; keeping incomplete result rather than appending mixed codecs",
				"attempt", attempt, "jobID", jobCtx.Job.ID,
				"oldWidth", result.VideoWidth, "oldHeight", result.VideoHeight, "oldFps", result.VideoFps,
				"freshWidth", fresh.VideoWidth, "freshHeight", fresh.VideoHeight, "freshFps", fresh.VideoFps)
			return result, nil
		}
		o.attachTrackerAndProgress(tracker, fresh)
		result = fresh
	}
}

// downloaderSeq returns d.CurrentSeq(), or 0 for a nil downloader (audio-only
// or video-only jobs leave the other slot nil).
func downloaderSeq(d *engine.SegmentDownloader) int {
	if d == nil {
		return 0
	}
	return d.CurrentSeq()
}

// downloaderBehindHead reports whether d finalized knowing more segments
// were available at the head — false (not true) for a nil downloader.
func downloaderBehindHead(d *engine.SegmentDownloader) bool {
	return d != nil && d.FinalizedBehindHead()
}

// downloaderHead returns d.HeadSeq(), or -1 for a nil downloader — used only
// for diagnostic logging alongside downloaderSeq.
func downloaderHead(d *engine.SegmentDownloader) int {
	if d == nil {
		return -1
	}
	return d.HeadSeq()
}

// downloaderInterrupted reports whether d finalized after latching a Tier-2
// interruption finalize (engine.SegmentDownloader.FinalizedDuringInterruption:
// stallForPossibleResume deferred at least once believing the broadcast
// could resume, then gave up when MayResume flipped false or the
// InterruptionTimeout ceiling expired) — false (not true) for a nil
// downloader.
func downloaderInterrupted(d *engine.SegmentDownloader) bool {
	return d != nil && d.FinalizedDuringInterruption()
}

// resultIncompleteTail is the incomplete-tail verdict for a finished
// download, with nothing written: what finalizeIncompleteTail persists, for
// a caller that needs the answer before that write (muxLiveFinalPart). The
// rule itself is incompleteTail (tail_tolerance.go); this reads its facts
// off the downloaders.
func resultIncompleteTail(result *DownloadResult, end liveEnd) bool {
	return incompleteTail(resultTailFacts(result, end))
}

// finalizeIncompleteTail computes and unconditionally persists the
// incomplete_tail flag once a download (VOD or live) has returned with
// err == nil. Shared by both branches of ExecuteWithChat's isVod switch — a
// downloader can only report FinalizedBehindHead()==true on the run that
// naturally finalized: quality/gap splits always Cancel() the prior
// downloader, and a cancelled downloader returns via cancelErr before ever
// reaching the finalize path, so it can never set that flag. That means the
// *DownloadResult each branch holds at its call site — VOD's after its
// refresh loop, live's after runLiveStreamDownload — is always the right,
// final downloader to inspect, for both branches alike.
//
// Returns the computed flag plus the seq/head values used, so a caller that
// also needs to render an honest (non-100%) progress string for an
// incomplete finish (see incompleteProgressString) can reuse them without
// re-deriving.
//
// workerWaitedForResume is worker-level Tier 2 evidence (only ever true
// from the live branch), FINALIZE-scoped: true when the live loop's
// noteRefreshFailure evidence-latch is still unresolved at the moment the
// loop gives up — NOT "fired at some point during this call"
// (runLiveStreamDownload clears it again at every later successful
// refresh, so a broadcast that actually resumed doesn't taint a clean
// finish). Latches whenever resume evidence held on a failed refresh, even
// when shouldWaitForResume itself never permitted an actual wait
// (interruption_timeout=0 disables the WAIT, not Tier-2 preservation — I1
// fix). This is deliberately SEPARATE from downloaderInterrupted's
// engine-latched evidence (FinalizedDuringInterruption) — a live loop that
// repeatedly hit ErrQualityLost/refresh-failure and waited (or, config
// permitting, evidenced) via noteRefreshFailure, then eventually gave up
// when maxConsecutiveLiveChecks exhausted without an intervening
// successful refresh, never once reaches the engine's own
// stallForPossibleResume on any downloader (the loop dies from the
// OUTSIDE, not from an engine-side budget expiry), so
// FinalizedDuringInterruption stays false on every downloader even though
// the job genuinely waited for a resume that never came. Without ORing
// this in, that case would self-clear incomplete_tail and let ordinary
// cleanup discard staging + the resume sidecar right after deliberately
// waiting for exactly the resume that data was preserved for.
//
// end.confirmedOver is the other thing only the live loop knows: YouTube
// answered its own end verification with the stream over. It is what lets a
// stop within the end-of-stream margin count as complete (incompleteTail,
// owner ruling R-T1); the VOD branch passes the zero liveEnd and is judged
// exactly as before.
func (o *DownloadOrchestrator) finalizeIncompleteTail(jobID string, result *DownloadResult, end liveEnd) (incomplete bool, vSeq, vHead, aSeq, aHead int) {
	workerWaitedForResume := end.waitedForResume
	vSeq = downloaderSeq(result.VideoDownloader)
	vHead = downloaderHead(result.VideoDownloader)
	aSeq = downloaderSeq(result.AudioDownloader)
	aHead = downloaderHead(result.AudioDownloader)
	videoBehind := downloaderBehindHead(result.VideoDownloader)
	audioBehind := downloaderBehindHead(result.AudioDownloader)
	interrupted := downloaderInterrupted(result.VideoDownloader) || downloaderInterrupted(result.AudioDownloader) || workerWaitedForResume
	facts := resultTailFacts(result, end)
	incomplete = incompleteTail(facts)
	// Unconditional write: a retry that completes cleanly clears the flag by
	// writing false through the same path.
	o.db.UpdateJobFields(jobID, map[string]any{"incomplete_tail": incomplete})
	if incomplete {
		o.logger.Warn("recording finished with an unfetched tail — staging preserved; Resume will append the missing segments",
			"jobID", jobID,
			"videoSeq", vSeq, "videoHead", vHead,
			"audioSeq", aSeq, "audioHead", aHead,
			"videoBehindHead", videoBehind, "audioBehindHead", audioBehind,
			"interrupted", interrupted, "workerWaitedForResume", workerWaitedForResume,
			"streamConfirmedOver", end.confirmedOver)
	} else if videoBehind || audioBehind {
		// Not a warning: this is how every ended broadcast looks.
		o.logger.Info("recording stopped short of the reported head, within the end-of-stream margin, with the stream confirmed over and nothing interrupted — complete",
			"jobID", jobID,
			"videoLastSeq", facts.video.lastSeq, "videoHead", vHead,
			"audioLastSeq", facts.audio.lastSeq, "audioHead", aHead,
			"margin", engine.EndOfStreamHeadMargin)
	}
	return incomplete, vSeq, vHead, aSeq, aHead
}

// incompleteProgressString builds an honest, non-100% progress string +
// percent for a job whose download finalized with a known-incomplete tail —
// used in place of the flat "V:100% A:100%"/100.0 write so a knowingly-
// truncated recording doesn't show a full bar while muxing. Mirrors the
// DASH-style "(V: x/y A: x/y)" shape ProgressTracker.buildProgressString
// (progress.go) already uses — and that app.js's dashMatch regex already
// parses — omitting the "/head" part when head <= 0 (downloaderHead returns
// -1 for a nil downloader).
func incompleteProgressString(vSeq, vHead, aSeq, aHead, chatCount int) (string, float64) {
	vPart := fmt.Sprintf("%d", vSeq)
	if vHead > 0 {
		vPart = fmt.Sprintf("%d/%d", vSeq, vHead)
	}
	aPart := fmt.Sprintf("%d", aSeq)
	if aHead > 0 {
		aPart = fmt.Sprintf("%d/%d", aSeq, aHead)
	}
	s := fmt.Sprintf("(V: %s A: %s", vPart, aPart)
	if chatCount > 0 {
		s += fmt.Sprintf(" C: %d", chatCount)
	}
	s += ")"

	percent := 0.0
	if vHead > 0 {
		percent = float64(vSeq) / float64(vHead) * 100
	}
	return s, percent
}

// refreshFormatMatches guards against appending a DIFFERENT codec/quality
// into the same staging file across a VOD refresh pass. Each attempt
// re-runs format selection against a freshly re-extracted pool
// (runVodDownloadWithRefresh -> refreshDownload -> DownloadManifestlessDash
// / DownloadDash / DownloadHls -> SelectBestDashStream), which silently
// falls back to a different itag when the previously pinned one has
// disappeared from the pool. The engine's ForceStartSeq append path has no
// codec awareness — it will happily write new-codec fragments under the
// old init, producing a silently corrupt mixed-codec file. Returns false
// (never a match) whenever that can't be ruled out, so the caller's
// "discard fresh, keep the old incomplete result" fallback is the default,
// not the exception.
//
// Video identity is the width/height/fps tuple AND, for the two DASH
// strategies, the itags they record (VideoItag/AudioItag — HLS variants carry
// none): the tuple alone let a same-size codec swap through (avc1 299 and vp9
// 303 are both 1080p60), and audio was never compared at all, so a refresh
// that lost the opus itag appended AAC fragments onto the opus/webm
// audio_stream. VideoFormat/AudioFormat.Itag are compared too whenever BOTH
// sides carry them.
func refreshFormatMatches(old, fresh *DownloadResult) bool {
	if old == nil || fresh == nil {
		return false
	}
	if old.HasVideo != fresh.HasVideo || old.HasAudio != fresh.HasAudio {
		return false
	}
	if old.HasVideo {
		if old.VideoWidth != fresh.VideoWidth || old.VideoHeight != fresh.VideoHeight || old.VideoFps != fresh.VideoFps {
			return false
		}
		if old.VideoFormat != nil && fresh.VideoFormat != nil && old.VideoFormat.Itag != fresh.VideoFormat.Itag {
			return false
		}
	}
	if old.HasAudio && old.AudioFormat != nil && fresh.AudioFormat != nil && old.AudioFormat.Itag != fresh.AudioFormat.Itag {
		return false
	}
	return !streamIdentityChanged(old, fresh)
}

// streamIdentityChanged reports whether fresh would write a different
// rendition into either stream than old does: a video or audio itag both
// sides know and that differs. An unknown itag (0 — HLS, or a stream one side
// does not have) decides nothing. The live loop splits on it exactly as on a
// quality change, since a refreshed downloader continues the current part's
// files and the engine's append path cannot tell codecs apart.
//
// Two HLS captures of different shapes are different renditions too: a muxed
// master's (video.ts alone, its sound in it), a demuxed master's (video.ts
// video-only, audio.ts beside it) and an audio-only recording's (audio.ts
// alone) record different things into the same file names, so a refresh that
// came back in another shape continuing the part would leave a stale audio.ts
// beside a muxed video.ts, or start an audio.ts mid-part beside a video.ts
// that carried its own sound until then. HasVideo and HasAudio say which
// halves an HLS result records (a muxed master's sets no HasAudio).
func streamIdentityChanged(old, fresh *DownloadResult) bool {
	if old == nil || fresh == nil {
		return false
	}
	if old.IsHls && fresh.IsHls && (old.HasVideo != fresh.HasVideo || old.HasAudio != fresh.HasAudio) {
		return true
	}
	return (old.VideoItag != 0 && fresh.VideoItag != 0 && old.VideoItag != fresh.VideoItag) ||
		(old.AudioItag != 0 && fresh.AudioItag != 0 && old.AudioItag != fresh.AudioItag)
}

// finishing is beginFinishing, or a no-op mark for an orchestrator built
// without a worker.
func (o *DownloadOrchestrator) finishing(jobID string, muxed bool) (release func(), reclaimed, ok bool) {
	if o.beginFinishing == nil {
		return func() {}, false, true
	}
	return o.beginFinishing(jobID, muxed)
}
