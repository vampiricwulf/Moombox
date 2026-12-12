package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/chat"
	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/notifications"
	"github.com/vampiricwulf/Moombox/internal/twitch"
	"github.com/vampiricwulf/Moombox/internal/utils"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

const (
	maxConsecutiveProbeErrors = 10
	chatSurgeWindowMs         = 15_000 // 15 seconds (matches TS CHAT_SURGE_WINDOW_MS)
	chatSurgeThreshold        = 30     // messages in window to trigger early probe (matches TS CHAT_SURGE_THRESHOLD)
	// probeJitterMax removed — the upcoming-probe loop now uses jitter
	// proportional to the interval (~10%) instead of a flat 30s that
	// doubled the tightened 30s imminent tier.
	fullFetchInterval   = 30 * time.Minute // Periodic full WEB fetch for metadata ANDROID_VR can't see
	twitchPollInterval  = 15 * time.Second
	twitchPollJitterMax = 5 * time.Second

	// earlyChatMinRestartInterval is the floor between two early-chat starts
	// for the SAME waiting job. tryStartEarlyChat opens with a full watch-page
	// fetch (~5 MB of HTML), and a run that dies immediately — dead cookies
	// returning ErrAuthRequired is the realistic case — would otherwise be
	// restarted on every probe for the rest of the wait. The case the restart
	// exists for, a waiting-room chat YouTube reset, self-limits at roughly
	// the ~35 minutes recoverStaleContinuation spends before giving up, so
	// this floor never delays it.
	earlyChatMinRestartInterval = 5 * time.Minute

	// offlineProbeFloor throttles probing while the oracle reports offline.
	// We probe anyway (not skip) so a wrongly-offline oracle can't strand a
	// waiting stream — network errors no longer count — but no faster than
	// this to avoid hammering during a real outage / chat-surge early wakes.
	offlineProbeFloor = 60 * time.Second
)

// StreamProcessResult contains the result of processing a stream.
type StreamProcessResult struct {
	VideoInfo      *youtube.VideoInfo
	ShouldDownload bool
	IsVod          bool
	Error          string
	// ErrSentinel optionally wraps Error with a worker-package sentinel
	// (ErrCookiesRequired / ErrNonActionable / ErrCancelled) so the
	// downstream consumer can errors.Is the category without parsing
	// the display string. Producers set this when the failure category
	// is known; consumers fall back to plain Error otherwise.
	ErrSentinel error
	// ParkReason is the Error-row park reason a refusal names for itself
	// (the Twitch offline branch, twitchOfflineError): setJobError records
	// it in the write that records Error (AsError → parkReasonForError).
	// Unlike ErrSentinel it adds nothing to the text.
	ParkReason     database.ParkReason
	ChatDownloader *chat.ChatDownloader // Pre-started chat downloader from upcoming phase (B2)

	// Twitch-specific fields
	TwitchStreamInfo     *twitch.TwitchStreamInfo
	TwitchVariant        *twitch.TwitchHLSVariant
	TwitchChatDownloader *twitch.ChatDownloader
	TwitchVodChatDl      *twitch.VodChatDownloader
	// TwitchDownloadChat is download_chat as a live capture's start read it,
	// the reading that started its chat capture (TwitchVariantInfo.DownloadChat).
	TwitchDownloadChat bool
	// TwitchVodRecording marks a Twitch VOD that VideoMetadata reported still
	// recording (twitch.TwitchVodInfo.IsRecording) when the job was set up:
	// its thumbnail and length are re-read once the download ends.
	TwitchVodRecording bool
	// TwitchVodChapters are a Twitch VOD's chapters (GetVodInfo, owner
	// decision D23), which ExecuteTwitch stages for the mux.
	TwitchVodChapters []utils.Chapter
	// TwitchClip is a clip job's download (processTwitchClip, owner decision
	// D26), which ExecuteTwitchClip runs in place of ExecuteTwitch.
	TwitchClip *TwitchClipDownload
}

// AsError converts the result's failure into an error, preserving the
// display string and (when ErrSentinel is set) the categorisation that
// errors.Is can match against. Returns nil when there's no error to
// surface (Error == ""). A ParkReason the result names rides on the error
// as a parkReasonError, which reads exactly as the error it wraps.
func (r *StreamProcessResult) AsError() error {
	if r.Error == "" {
		return nil
	}
	err := errors.New(r.Error)
	if r.ErrSentinel != nil {
		// Multi-%w form: errors.Is matches both the display-only inner
		// error AND the sentinel. The display string is "<message>
		// (<sentinel>)" — slightly longer than just the message but the
		// sentinel suffix is reasonably descriptive.
		err = fmt.Errorf("%w (%w)", err, r.ErrSentinel)
	}
	if r.ParkReason != database.ParkReasonNone {
		return &parkReasonError{err: err, reason: r.ParkReason}
	}
	return err
}

// parkReasonError carries the Error-row park reason a stream-processing
// refusal named (StreamProcessResult.ParkReason) to setJobError, which
// records it with the Error (parkReasonForError). It reads as the error it
// wraps, byte for byte: the reason is the routing, the text is what the
// operator sees (owner ruling R-I1), as twitchUnreachableError does for a
// transport failure.
type parkReasonError struct {
	err    error
	reason database.ParkReason
}

func (e *parkReasonError) Error() string { return e.err.Error() }
func (e *parkReasonError) Unwrap() error { return e.err }

// cancelledResult is what a wait returns when it is cancelled — its ctx done,
// or its row cancelled or deleted. processJob routes it to handleCancellation
// on the ErrCancelled sentinel.
func cancelledResult() *StreamProcessResult {
	return &StreamProcessResult{ShouldDownload: false, Error: "cancelled", ErrSentinel: ErrCancelled}
}

// writeUnlessOutcome makes a status write decided on an earlier read of the
// row — the go-live writes, an orchestrator's Downloading and Muxing —
// through UpdateJobFieldsUnlessTerminal, and reports whether the row holds
// an outcome the caller must stop for: the write was refused and a fresh
// read finds the row terminal (an operator's Cancel that landed since) or
// gone.
//
// The write's false alone is not that. UpdateJobFieldsUnlessTerminal reports
// false for a statement that failed, too — another process holding the
// database's write lock past busy_timeout, an I/O error — and reading every
// false as a Cancel ended a live job on a database error, unrecorded, with
// nothing set to say why; for Twitch, which has no live-from-start, the
// broadcast's opening went with it. A write that failed on a row with no
// outcome is logged by the database and the run goes on, as it did while
// the write was unconditional; so does one whose read fails, as Process's
// own check of the row stops nothing on a failed read.
func writeUnlessOutcome(db *database.Database, id string, fields map[string]any) (outcome bool) {
	if db.UpdateJobFieldsUnlessTerminal(id, fields) {
		return false
	}
	cur, err := db.GetJob(id)
	return err == nil && (cur == nil || cur.IsTerminal())
}

// StreamProcessor handles stream status probing and waiting.
type StreamProcessor struct {
	yt          *youtube.Service
	tw          *twitch.Service
	cfg         *config.MoomboxConfig // captured for early-init reads before SetConfigStore
	configStore *config.Store         // shared config store (set via SetConfigStore)
	db          *database.Database
	notifier    notifications.Sender
	logger      logger
	isOnline    func() bool

	// wakeScheduler pokes the backlog scheduler after a slot-release flip
	// (queue_priority 1→0, spec §10) so the freed archive slot admits the
	// channel's next backlog VOD promptly instead of waiting for the
	// heartbeat. Wired by NewDownloadWorker via SetWakeScheduler; nil-guarded
	// at call sites.
	wakeScheduler func()

	// onRateLimited places the backlog scheduler's rate-limit hold
	// (Scheduler.holdForRateLimit) for a refusal the waiting loop's full
	// fetch met (loopRateLimit, rate_limit.go): the loop waits a rate limit
	// out itself, where every other refusal reaches processJob, which places
	// it. Wired by NewDownloadWorker via SetOnRateLimited; nil-guarded.
	onRateLimited func()

	// captcha is the session's captcha spell (captchaAlert, rate_limit.go),
	// which a captcha the waiting loop's full fetch meets opens and a fetch
	// it answers ends. The worker's own; set by NewDownloadWorker. nil-safe.
	captcha *captchaAlert

	// onTwitchAuthLoss reports a Twitch auth downgrade to whatever owns the
	// PLATFORM's credential status — cookies.RefreshService.NoteTwitchAuthLoss
	// in production, wired by cmd/moombox. nil is a valid install and the
	// per-job notification still goes out.
	//
	// BOTH routes come through here: the four IRC chat-handshake reasons, via
	// twitchChatDowngradeCallback, and the HLS playback-token reason, via
	// noteAnonymousPlayback. The second is the only one a job with chat
	// capture switched off can produce, and it sends no notification — the
	// mark and GetHLSMasterPlaylist's Warn are the whole report.
	//
	// A func rather than the service, so internal/worker does not import
	// internal/cookies. Same inversion, and the same reason, as
	// DownloadWorker.CurrentCredentialIdentity.
	onTwitchAuthLoss func(reason string)

	twitchHints *twitchHintCache // populated by OnStreamFound; consumed by processTwitchLive

	// getVideoInfoFn replaces yt.GetVideoInfo — in Process and in the waiting
	// loop's full fetches — when set: a test seam, as
	// DownloadWorker.processStreamFn is, since youtube.Service has none of its
	// own and a real fetch needs the network.
	getVideoInfoFn func(ctx context.Context, videoID string) (*youtube.VideoInfo, error)

	// probeStatusFn and probeScheduleFn replace the waiting loop's status
	// probe and its schedule probe when set, for the same reason: with
	// getVideoInfoFn they let a test drive waitForLive with no network
	// (wait_for_live_test.go). authenticated says which status probe the loop
	// asked for — ProbeVideoStatusAuthenticated once it has switched to the
	// cookied one, ProbeVideoStatus before.
	probeStatusFn   func(ctx context.Context, videoID string, authenticated bool) (*youtube.VideoInfo, error)
	probeScheduleFn func(ctx context.Context, videoID string) (*youtube.VideoInfo, error)

	// hlsMasterFn replaces tw.GetHLSMasterPlaylist in processTwitchLive when
	// set, for the same reason: twitch.Service has no seam of its own, and
	// the playback token and the Usher playlist are network calls.
	hlsMasterFn func(ctx context.Context, login string) ([]twitch.TwitchHLSVariant, bool, error)

	// twitchLookupFn replaces tw.LookupStreamInfo in waitForTwitchLive when
	// set, for the same reason (twitchStreamLookup).
	twitchLookupFn func(ctx context.Context, login string) (*twitch.TwitchStreamInfo, error)

	// clipFn replaces tw.GetClip in processTwitchClip, and in the clip
	// download's URL refresh, when set (getClip): ShareClipRenderStatus is a
	// network call.
	clipFn func(ctx context.Context, slug string) (*twitch.TwitchClipInfo, error)

	mu          sync.Mutex
	activeChats []*chat.ChatDownloader // Track active chat downloaders for cleanup

	// runChats is the worker's run-chat registry (runChatRegistry); nil on a
	// processor built on its own.
	runChats *runChatRegistry
}

// NewStreamProcessor creates a new stream processor.
func NewStreamProcessor(yt *youtube.Service, tw *twitch.Service, cfg *config.MoomboxConfig, db *database.Database, logger logger) *StreamProcessor {
	return &StreamProcessor{
		yt:          yt,
		tw:          tw,
		cfg:         cfg,
		db:          db,
		logger:      logger,
		twitchHints: newTwitchHintCache(),
	}
}

// SetConfigStore wires the shared *config.Store onto the stream processor.
// Called by DownloadWorker.SetConfigStore during startup.
func (sp *StreamProcessor) SetConfigStore(store *config.Store) {
	sp.configStore = store
}

// readConfig runs fn under configStore's read lock when wired, or against
// sp.cfg directly during early init (matches DownloadWorker.readConfig).
func (sp *StreamProcessor) readConfig(fn func(*config.MoomboxConfig)) {
	if sp.configStore != nil {
		sp.configStore.Read(fn)
		return
	}
	fn(sp.cfg)
}

// SetNotifier sets the notification manager for the stream processor.
func (sp *StreamProcessor) SetNotifier(nm notifications.Sender) {
	sp.notifier = nm
}

// SetIsOnline sets the connectivity check function.
func (sp *StreamProcessor) SetIsOnline(fn func() bool) {
	sp.isOnline = fn
}

// SetWakeScheduler wires the backlog scheduler's Wake onto the stream
// processor. Called by NewDownloadWorker during construction.
func (sp *StreamProcessor) SetWakeScheduler(fn func()) {
	sp.wakeScheduler = fn
}

// SetOnRateLimited wires the backlog scheduler's rate-limit hold onto the
// stream processor. Called by NewDownloadWorker during construction.
func (sp *StreamProcessor) SetOnRateLimited(fn func()) {
	sp.onRateLimited = fn
}

// SetOnTwitchAuthLoss wires the platform-mark seam. Called during startup,
// long before any job goroutine exists.
func (sp *StreamProcessor) SetOnTwitchAuthLoss(fn func(reason string)) {
	sp.onTwitchAuthLoss = fn
}

// releaseArchiveSlot wakes the scheduler after a slot-release flip when the
// job actually held a slot (priority 1). Ordinary broadcasts (priority 0)
// free nothing, so no sweep is provoked for them.
//
// Both flip sites have just written queue_priority 0 to the row; this brings
// the *Job that processJob carries for the rest of the run into line. It used
// to keep the stale 1, and CookieResumeStatus reads the struct: a backlog
// row that turned out to be a live broadcast, then lost its cookies mid-
// capture, was resumed by the automatic refresh as Queued — a live broadcast
// waiting for its channel's archive slot behind the VOD downloads.
func (sp *StreamProcessor) releaseArchiveSlot(job *database.Job) {
	if job.QueuePriority == 1 && sp.wakeScheduler != nil {
		sp.wakeScheduler()
	}
	job.QueuePriority = 0
}

// Stop gracefully stops the stream processor and any active chat downloaders.
func (sp *StreamProcessor) Stop() {
	sp.mu.Lock()
	chats := make([]*chat.ChatDownloader, len(sp.activeChats))
	copy(chats, sp.activeChats)
	sp.mu.Unlock()

	for _, c := range chats {
		c.Stop()
	}
}

func (sp *StreamProcessor) trackChat(dl *chat.ChatDownloader) {
	sp.mu.Lock()
	sp.activeChats = append(sp.activeChats, dl)
	sp.mu.Unlock()
}

func (sp *StreamProcessor) untrackChat(dl *chat.ChatDownloader) {
	sp.mu.Lock()
	for i, c := range sp.activeChats {
		if c == dl {
			sp.activeChats = append(sp.activeChats[:i], sp.activeChats[i+1:]...)
			break
		}
	}
	sp.mu.Unlock()
}

// Process probes a video and determines if/how to download it.
func (sp *StreamProcessor) Process(ctx context.Context, job *database.Job) (*StreamProcessResult, error) {
	sp.logger.Info("processing stream", "videoID", job.VideoID, "jobID", job.ID, "platform", job.Platform)

	// Twitch path — completely separate from YouTube
	if job.Platform == "twitch" {
		return sp.processTwitch(ctx, job)
	}

	// Full multi-client fetch on first discovery. The lightweight ANDROID_VR probe
	// is reserved for the waitForLive polling loop where speed matters and we already
	// know the video exists. On initial processing, use the full WEB + TV fetch to
	// get accurate playability and complete metadata.
	//
	// A job the monitor just discovered announces itself after this fetch, so
	// its "Stream Found" carries what the fetch learned (found_announce.go).
	// The flag is taken from the row only once the fetch is over, and only by
	// a run still live: a failed fetch announces from what the row already
	// held, ahead of the error it ends in, but a cancelled run takes nothing —
	// a cancel or delete has cleared the flag or the row already (the take
	// then matches nothing), and a run stopped by shutdown leaves it owed to
	// the next one.
	//
	// Nor does a fetch that never reached YouTube (isTransportFailure) take
	// it here: processJob waits an outage out and runs this again
	// (processStreamThroughOutages), and the fetch that then answers
	// announces with what it learned. Taken here, the flag went on a
	// feed-title embed sent into the dead link, and the retry's schedule
	// followed as a "YouTube Start Time Confirmed" of its own — the two
	// embeds the deferral exists to merge. When processJob records the
	// failure instead, it announces from the row itself
	// (announceFoundOnFailure). An Innertube 429 on the whole cascade
	// (isRateLimited) leaves it owed as a rate-limit verdict does, below:
	// processJob waits that out too.
	info, err := sp.fetchVideoInfo(ctx, job.VideoID)
	if err != nil {
		if !isTransportFailure(err) && !isRateLimited(err) && sp.takeAnnounceFound(ctx, job) {
			sp.sendStreamFound(job, nil)
		}
		return nil, fmt.Errorf("full fetch failed: %w", err)
	}
	// A fetch YouTube answered with no rate-limit verdict ends the session's
	// captcha spell (captchaAlert), whatever the job then does with it — goes
	// on to download, ends on a verdict on the video (private, removed,
	// members-only), or waits for a broadcast to begin, which it does inside
	// this call, for as long as the wait lasts. Read here, at the fetch, as
	// the waiting loop's fetches (noteFetch) and a stale VOD's re-extraction
	// (refreshStaleVodInfo) are. Read only where a pass went on to download
	// (processJob), the spell outlived every other answer, and a captcha that
	// came back after one told no one.
	if answeredFetch(info) {
		sp.captcha.clear()
	}

	sp.logger.Debug("fetch result",
		"status", info.StreamStatus,
		"playability", info.PlayabilityError,
		"sessionAuth", string(info.SessionAuth),
		"videoID", job.VideoID)

	// A fetch can succeed on a run already cancelled: GetVideoInfo returns
	// the watch page's parse when every client after it fails on the
	// cancelled ctx. Such a run stops here, writing nothing and sending
	// nothing. It used to go on, write the start time and — the flag refused
	// it — send "YouTube Start Time Confirmed" on its own, for a discovery
	// never announced; after a shutdown the owed "Stream Found" followed on
	// the next run, so the two embeds the deferral merged arrived apart, the
	// confirmation first.
	//
	// Cancelled is what the ROW says as well as what ctx says, read as the
	// waiting loop reads it on every tick. The operator's Cancel writes the
	// row (Cancelled, the flag cleared) before it cancels ctx, with the
	// write's subscribers run in between; DeleteJob removes the row before
	// its OnJobDeleted cancels ctx; and a channel removal's "delete its
	// pending jobs" deletes the row in bulk and cancels no run at all. A
	// fetch that returned in any of those windows found ctx live and went on
	// to the same orphan confirmation, for a job just cancelled or no longer
	// there. The take comes first, so a run whose take came after the write
	// sees it in the row; a run whose take came before took the flag, and
	// sends what it took. A read that fails stops nothing, as it stops
	// nothing in the waiting loop: a database error must not end a live job.
	//
	// A fetch YouTube refused for a rate limit does not take it either:
	// processJob waits the limit out and runs this again (outlastRateLimit),
	// and the fetch that answers announces with what it learned, where this
	// one would have sent the feed's title alone, and the answer's schedule
	// would have followed as a confirmation of its own. A backlog VOD, which
	// goes back to Queued instead, is never owed one.
	announce := !rateLimitedFetch(info) && sp.takeAnnounceFound(ctx, job)
	if !announce {
		if ctx.Err() != nil {
			return cancelledResult(), nil
		}
		if cur, err := sp.db.GetJob(job.ID); err == nil && (cur == nil || cur.Status == database.StatusCancelled) {
			return cancelledResult(), nil
		}
	}

	sp.applyJobMetadata(job, info, false, announce)

	if errMsg, sentinel := sp.checkPlayability(info); errMsg != "" {
		// The one log line that answers "were we even signed in?" at the
		// moment the answer decides what the operator should do. Warn, not
		// Debug: this is the failure the user is reading the log to explain,
		// and it fires once per failed job — not on any hot path.
		sp.logger.Warn("playability check failed",
			"videoID", job.VideoID,
			"playability", string(info.PlayabilityError),
			"sessionAuth", string(info.SessionAuth),
			"reason", errMsg)
		return &StreamProcessResult{
			VideoInfo:      info,
			ShouldDownload: false,
			Error:          errMsg,
			ErrSentinel:    sentinel,
		}, nil
	}

	return sp.handleStreamStatus(ctx, job, info)
}

// handleStreamStatus handles the stream after full video info fetch.
func (sp *StreamProcessor) handleStreamStatus(ctx context.Context, job *database.Job, info *youtube.VideoInfo) (*StreamProcessResult, error) {
	switch info.StreamStatus {
	case youtube.StreamLive:
		sp.logger.Info("stream is live, starting download", "videoID", job.VideoID)
		// Fallback: use current time if YouTube didn't provide a start time
		if info.ScheduledStartTime == "" && job.StreamStartTime == "" {
			now := time.Now().UTC().Format(time.RFC3339)
			info.ScheduledStartTime = now
		}
		sp.updateJobMetadata(job, info, true)
		// Slot-release flip (spec §10): a backlog job that turns out to be a
		// live BROADCAST stops holding its channel's archive slot. One-way
		// write joined onto the existing status update — one call, one row
		// touch; a no-op for jobs already at priority 0.
		//
		// Conditional, as waitForLive's first write is: Live was decided on
		// the row processJob read, and an operator's Cancel that landed
		// since — after the take, or after Process's own read of the row —
		// writes the row before it cancels ctx. This write used to turn that
		// Cancelled row into Live and hand the job to a download, until
		// handleCancellation wrote Cancelled again. A write refused for the
		// row's outcome stops the run as a cancelled one; one that failed on
		// a row with none does not (writeUnlessOutcome).
		if writeUnlessOutcome(sp.db, job.ID, map[string]any{
			"status":         database.StatusLive,
			"is_vod":         false,
			"queue_priority": 0,
		}) {
			return cancelledResult(), nil
		}
		sp.releaseArchiveSlot(job)
		return &StreamProcessResult{
			VideoInfo:      info,
			ShouldDownload: true,
			IsVod:          false,
		}, nil

	case youtube.StreamVOD, youtube.StreamPostLive:
		sp.logger.Info("stream is VOD, downloading directly", "videoID", job.VideoID)
		vodUpdates := vodStatusUpdates(job, info)
		sp.db.UpdateJobFields(job.ID, vodUpdates)
		// Sync local job object — jobCtx.Job is this same pointer, and a
		// refreshed stream_start_time (F-D) must not go stale on it the way
		// updateJobMetadata already guards against for its own fields.
		if v, ok := vodUpdates["stream_start_time"].(string); ok {
			job.StreamStartTime = v
		}
		return &StreamProcessResult{
			VideoInfo:      info,
			ShouldDownload: true,
			IsVod:          true,
		}, nil

	case youtube.StreamNotAStream:
		if job.ManuallyAdded || job.AllowNonStream {
			reason := "include_non_live_content enabled"
			if job.ManuallyAdded {
				reason = "manually added"
			}
			sp.logger.Info("not a stream but downloading as VOD",
				"videoID", job.VideoID, "reason", reason)
			// No status, as vodStatusUpdates writes none: the download-slot
			// wait is still ahead.
			sp.db.UpdateJobFields(job.ID, map[string]any{
				"is_vod": true,
			})
			return &StreamProcessResult{
				VideoInfo:      info,
				ShouldDownload: true,
				IsVod:          true,
			}, nil
		}
		return &StreamProcessResult{
			ShouldDownload: false,
			Error:          "not a stream",
		}, nil

	case youtube.StreamUpcoming:
		// Slot-release flip (spec §10): the upcoming wait can last days, and
		// a broadcast waiting to start isn't backlog work — it must not
		// starve the channel's backlog throughput. This path has NO status
		// write (the job stays Upcoming through the whole wait), so the flip
		// is its own one-way write, guarded so ordinary broadcasts don't pay
		// an extra row touch on every upcoming discovery.
		if job.QueuePriority == 1 {
			sp.db.UpdateJobFields(job.ID, map[string]any{"queue_priority": 0})
			sp.releaseArchiveSlot(job)
		}
		return sp.waitForLive(ctx, job, info)

	default:
		return &StreamProcessResult{
			ShouldDownload: false,
			Error:          fmt.Sprintf("unhandled status: %s", info.StreamStatus),
		}, nil
	}
}

// RefreshVodInfo re-extracts a VOD's player response for a download that is
// starting long after Process extracted it — the download-slot wait sits
// between the two, and googlevideo format URLs expire (vodInfoStale). The
// same full fetch and playability verdict Process applies, so a video that
// went private or members-only while it queued fails the way it would have
// failed up front. A stream no longer classified as finished is refused
// rather than downloaded with the whole-file or post-live strategy.
func (sp *StreamProcessor) RefreshVodInfo(ctx context.Context, job *database.Job) (*youtube.VideoInfo, error) {
	info, err := sp.yt.GetVideoInfo(ctx, job.VideoID)
	if err != nil {
		return nil, fmt.Errorf("full fetch failed: %w", err)
	}
	return judgeRefreshedVodInfo(info)
}

// judgeRefreshedVodInfo is RefreshVodInfo's reading of the player response it
// fetched. A refusal is returned as an error, where Process returns one as a
// result, so it is marked as the answer it is (vodRefreshVerdict): unmarked,
// processJob's retry rule could not tell it from a fetch that failed, and a
// backlog VOD that went private or members-only while it queued was sent back
// to Queued for a retry instead of to the Error or COOKIES? its verdict names.
func judgeRefreshedVodInfo(info *youtube.VideoInfo) (*youtube.VideoInfo, error) {
	if errMsg, sentinel := playabilityVerdict(info); errMsg != "" {
		res := &StreamProcessResult{Error: errMsg, ErrSentinel: sentinel}
		return nil, &vodRefreshVerdict{err: res.AsError()}
	}
	switch info.StreamStatus {
	case youtube.StreamVOD, youtube.StreamPostLive, youtube.StreamNotAStream:
		return info, nil
	}
	return nil, &vodRefreshVerdict{err: fmt.Errorf("stream status changed to %s while the download waited for a slot", info.StreamStatus)}
}

// checkPlayability returns an error string and an optional sentinel for
// classification when the video is not playable. The display string is
// the user-facing error; the sentinel (ErrCookiesRequired for member /
// login, ErrNotAMember for a members-only wall hit by a live session,
// ErrNonActionable for age-restricted, ErrRateLimited for a rate limit,
// errCaptchaRequired — an ErrRateLimited too — for a captcha) lets the
// downstream worker route the job to StatusCookies, wait it out or suppress
// notifications via errors.Is rather than substring matching. Both
// empty/nil → playable.
//
// The members-only branch consults info.SessionAuth — YouTube's own verdict
// on whether the failing request was signed in — because the two causes need
// opposite actions and used to be indistinguishable. "Cookies expired" and
// "this account is signed in but is not a member of that channel" both
// produced the identical string and both parked the job in COOKIES?, so an
// operator whose credentials were perfectly healthy was told to refresh them.
//
// A private verdict is ErrCookiesRequired on the one reading that repairing the
// cookies could change: see its arm in playabilityVerdict.
func (sp *StreamProcessor) checkPlayability(info *youtube.VideoInfo) (string, error) {
	return playabilityVerdict(info)
}

// playabilityVerdict is checkPlayability's rule, free of the processor so the
// live loop can apply it to a mid-capture player response too.
func playabilityVerdict(info *youtube.VideoInfo) (string, error) {
	if info.PlayabilityError.Playable() {
		return "", nil
	}
	reason := info.PlayabilityReason
	if reason == "" {
		reason = "Unknown error"
	}
	switch info.PlayabilityError {
	case youtube.PlayabilityMembersOnly:
		switch info.SessionAuth {
		case youtube.SessionAuthLoggedIn:
			// Phrased as an inference, not a fact: SessionAuth comes from the
			// watch-page fetch (plain Cookie header) while the members_only
			// verdict comes from a separate SAPISIDHASH-signed Innertube call,
			// so the two can in principle disagree. And the remedy is a
			// browser-side account switch — a Netscape export carries whatever
			// account the profile is currently on; there is no account choice
			// at export time to get right.
			return fmt.Sprintf("Member-only: %s — YouTube served this session a signed-in watch page, so the cookies are alive; most likely this account is not a member of this channel (switch the browser to the account that holds the membership, then export again)", reason), ErrNotAMember
		case youtube.SessionAuthLoggedOut:
			return fmt.Sprintf("Member-only: %s — the request was not signed in: the cookie file is missing, or its session is dead (export a fresh Netscape cookies.txt from a signed-in browser)", reason), ErrCookiesRequired
		default:
			// Login state unobserved (no watch page this round). Keep the
			// original wording rather than guessing at a cause.
			return fmt.Sprintf("Member-only: %s", reason), ErrCookiesRequired
		}
	case youtube.PlayabilityLoginRequired:
		return fmt.Sprintf("Login required: %s", reason), ErrCookiesRequired
	case youtube.PlayabilityPrivate:
		// An account granted access whose cookies have lapsed is refused in the
		// same words as everyone else, so this much can be told apart only by
		// YouTube answering cookies it was sent as signed out. Repairing those
		// may restore the access, and it is what the park and its sweep do; if
		// not, the sweep's next fetch reads signed in and ends here in Error.
		// Without cookies a signed-out answer means nothing, since public pages
		// read that way too, and a session that is signed in or unread has
		// nothing to repair. What YouTube sends a dead session for a private
		// video has not been captured; this reads it as it read signed out.
		if info.SessionCredentialed && info.SessionAuth == youtube.SessionAuthLoggedOut {
			return fmt.Sprintf("Private video: %s — YouTube answered this request as signed out though cookies are loaded, so they look dead; if this account was granted access, export a fresh Netscape cookies.txt from a signed-in browser", reason), ErrCookiesRequired
		}
		return reason, nil
	case youtube.PlayabilityAgeRestricted:
		// ErrNonActionable suppresses the notification, so the display
		// string is the user's only breadcrumb — say that cookies are the
		// fix or a cookie-less user gets a dead-end Error.
		return fmt.Sprintf("Age restricted: %s (cookies from an age-verified account would allow this)", reason), ErrNonActionable
	case youtube.PlayabilityRateLimited:
		// Upstream words a rate limit, as every refusal, only for an
		// extraction that came back with no formats (`if not formats:`,
		// _video.py:4045 at b77c9304e); one that came back with some is
		// downloaded. Moombox takes its other verdicts at their word with
		// formats or without, but this one is the session's and says nothing
		// of the video: an extraction that pooled formats from a client the
		// limit spared — the watch page's verdict returned over them, say —
		// went to the wait (or the backlog to Queued) with what it needed
		// already in hand. rateLimitedFetch is the same reading.
		if probeFormatCount(info) > 0 {
			return "", nil
		}
		// Transient: processJob waits it out (outlastRateLimit) rather than
		// recording it, so this text reaches the job's log, and its error
		// only once the requeue cannot be made or the wait has lasted a day.
		// A captcha is one too (errCaptchaRequired), which someone has to
		// solve: the operator is told, once a spell (captchaAlert).
		if isCaptchaReason(reason) {
			return rateLimitVerdictMessage(reason, info.SessionAuth), errCaptchaRequired
		}
		return rateLimitVerdictMessage(reason, info.SessionAuth), ErrRateLimited
	default:
		return reason, nil
	}
}

// Probe-interval bands. Tighter polling near the scheduled go-live time so
// we don't miss the live transition, looser polling for distant streams to
// avoid hammering YouTube. Audit reports/worker.md F46.
const (
	probeIntervalImminent = 30 * time.Second // < 5 min until scheduled start, or no schedule at all
	probeIntervalNear     = 5 * time.Minute  // < 1 hour
	probeIntervalDistant  = 10 * time.Minute // ≥ 1 hour with a schedule
)

func (sp *StreamProcessor) calculateProbeInterval(info *youtube.VideoInfo) time.Duration {
	if info.ScheduledStartTime != "" {
		if t, err := time.Parse(time.RFC3339, info.ScheduledStartTime); err == nil {
			until := time.Until(t)
			switch {
			case until <= 5*time.Minute:
				return probeIntervalImminent
			case until <= 1*time.Hour:
				return probeIntervalNear
			default:
				return probeIntervalDistant
			}
		}
	}
	// No schedule = the stream can go live at ANY moment (unscheduled or
	// early start), so it is polled as one whose start is imminent. Any looser
	// band is a blind window that long: the 5-min "near" band caught an
	// unscheduled start up to 5 min late, losing that much video on DVR-off
	// streams. 30 s is also the cadence these streams effectively had while an
	// upcoming stream's start time fell back to its upload date, which lies
	// in the past and so read as imminent (owner decision, 2026-10-11).
	return probeIntervalImminent
}

// The schedule probe: how often the waiting loop asks YouTube whether an
// upcoming stream's scheduled start moved. The status probes carry no
// schedule (youtube.ProbeVideoSchedule), and the 30-minute full fetch was
// the only thing that did — a start pushed back AT the scheduled time, the
// usual reschedule, stayed stale past the new one. The cadence tapers with
// the time left (owner decision, 2026-10-14): one twelfth of it, so an hour
// out is every 5 min and three hours out every 15, clamped between
// scheduleProbeMin and scheduleProbeMax. The cap is the full fetch's own
// interval, and the full fetch resets the probe's clock — the loop asks
// after it, so on the tick the fetch comes due a fetch that succeeds has
// reset it already — so a start six hours or more away costs no call the
// full fetch was not already making. A fetch that fails leaves the probe
// due, and it asks on that tick instead.
// The loop asks on its status-probe ticks, so the real cadence is the first
// tick at or past the interval: three hours out (15 min, on 10-minute ticks)
// the schedule is read every 20.
const (
	scheduleProbeMin     = 2 * time.Minute
	scheduleProbeMax     = fullFetchInterval
	scheduleProbeDivisor = 12
)

// scheduleProbeOvertakes reports whether a schedule probe's answer — or the
// periodic full fetch's, which on its tick takes the probe's place — says
// the stream has begun, live or already over, and so may stand in for the
// status probe's in the waiting loop's switch, whose live and VOD arms
// confirm with a full fetch before acting. An ALLOW-list on purpose: every
// other answer stays with the status probe. not_a_stream is what a refused
// WEB call reads as, and the switch's default arm ends the job on it;
// upcoming and unknown have nothing to act on.
func scheduleProbeOvertakes(sched *youtube.VideoInfo) bool {
	switch sched.StreamStatus {
	case youtube.StreamLive, youtube.StreamVOD, youtube.StreamPostLive:
		return true
	}
	return false
}

// scheduleProbeInterval is how often to re-check the schedule for a stream
// scheduled to start at scheduledStart (RFC 3339), or 0 for never: no
// schedule at all (there is nothing to move; the full fetch picks one up), or
// a value that does not parse. A start already past probes at the minimum.
func scheduleProbeInterval(scheduledStart string, now time.Time) time.Duration {
	t := parseRFC3339(scheduledStart)
	if t.IsZero() {
		return 0
	}
	return min(max(t.Sub(now)/scheduleProbeDivisor, scheduleProbeMin), scheduleProbeMax)
}

// vodStatusUpdates builds the row update for a stream classified VOD or
// post-live. A job created Upcoming still carries the SCHEDULED start; for a
// finished stream YouTube's ScheduledStartTime is the actual start the replay
// chat offsets count from, so it is refreshed here (review 2026-09-03, T-F4).
//
// No status. A VOD still has the download-slot wait ahead of it, which can
// last hours behind a busy pool, and writing Downloading here showed every
// queued VOD as downloading through all of it. ExecuteWithChat writes
// Downloading once the slot is held; until then the row keeps the status it
// came in with and processJob's progress line says what it is waiting for
// (vodSlotWaitProgress).
func vodStatusUpdates(job *database.Job, info *youtube.VideoInfo) map[string]any {
	updates := map[string]any{
		"is_vod": true,
	}
	if info != nil && info.ScheduledStartTime != "" && info.ScheduledStartTime != job.StreamStartTime {
		updates["stream_start_time"] = info.ScheduledStartTime
	}
	return updates
}

// updateJobMetadata updates job metadata from video info.
//
// When overwrite is false (initial fetch): fills blank fields only.
// When overwrite is true (probe refresh / live transition): overwrites fields
// that have actually changed, skipping DB writes when nothing differs.
//
// In both modes, guards apply: empty strings and "Unknown Title"/"Unknown Channel"
// sentinel values are never written.
func (sp *StreamProcessor) updateJobMetadata(job *database.Job, info *youtube.VideoInfo, overwrite bool) {
	sp.applyJobMetadata(job, info, overwrite, false)
}

// applyJobMetadata is updateJobMetadata with one more decision: announceFound
// sends the job's deferred "Stream Found" once the row is updated, and that
// embed carries the schedule in place of a separate "YouTube Start Time
// Confirmed" (found_announce.go).
func (sp *StreamProcessor) applyJobMetadata(job *database.Job, info *youtube.VideoInfo, overwrite, announceFound bool) {
	updates := map[string]any{}
	notifyStartTimeConfirmed := false
	notifyScheduleChanged := false
	oldStartTime := ""

	// Title
	if info.Title != "" && info.Title != "Unknown Title" {
		if overwrite {
			if info.Title != job.Title {
				updates["title"] = info.Title
			}
		} else {
			updates["title"] = info.Title
		}
	}

	// Channel name
	if info.ChannelName != "" && info.ChannelName != "Unknown Channel" {
		if overwrite {
			if info.ChannelName != job.ChannelName {
				updates["channel_name"] = info.ChannelName
			}
		} else {
			updates["channel_name"] = info.ChannelName
		}
	}

	// Thumbnail
	if info.ThumbnailURL != "" {
		if overwrite {
			if info.ThumbnailURL != job.ThumbnailURL {
				updates["thumbnail_url"] = info.ThumbnailURL
			}
		} else {
			updates["thumbnail_url"] = info.ThumbnailURL
		}
	}

	// Description
	if info.Description != "" {
		if overwrite {
			if info.Description != job.Description {
				updates["description"] = info.Description
			}
		} else {
			updates["description"] = info.Description
		}
	}

	// Stream start time. Compared as instants, not strings: the watch page's
	// microformat spells a start "+00:00" and the offline slate's epoch "Z",
	// and a row written from one source then read against the other is the
	// same moment — not a reschedule to announce.
	if info.ScheduledStartTime != "" {
		if overwrite {
			if !sameInstant(info.ScheduledStartTime, job.StreamStartTime) {
				if job.StreamStartTime == "" {
					notifyStartTimeConfirmed = true
				} else if info.NotYetLive() {
					// Only notify schedule change for genuine reschedules: a
					// stream still upcoming, as the confirmation below asks.
					// Once a stream has begun YouTube puts its ACTUAL start in
					// the same field — that's not a reschedule, and Download
					// Starting covers it. !IsLive alone let through a stream
					// already over (post_live, VOD): the waiting loop's
					// periodic full fetch, or the go-live transition, that
					// found it ended announced its actual start as a new time.
					notifyScheduleChanged = true
					oldStartTime = job.StreamStartTime
				}
				updates["stream_start_time"] = info.ScheduledStartTime
			}
		} else if job.StreamStartTime == "" {
			updates["stream_start_time"] = info.ScheduledStartTime
			notifyStartTimeConfirmed = true
		}
	}

	// Stream end time
	if info.EndTimestamp != "" {
		if overwrite {
			if info.EndTimestamp != job.StreamEndTime {
				updates["stream_end_time"] = info.EndTimestamp
			}
		} else if job.StreamEndTime == "" {
			updates["stream_end_time"] = info.EndTimestamp
		}
	}

	// Length
	if info.LengthSeconds != nil && *info.LengthSeconds > 0 {
		if overwrite {
			if job.LengthSeconds == nil || *info.LengthSeconds != *job.LengthSeconds {
				updates["length_seconds"] = *info.LengthSeconds
			}
		} else {
			updates["length_seconds"] = *info.LengthSeconds
		}
	}

	// The broadcast's latency mode (owner ruling RV-19), once.
	if mode, ok := latencyModeToStore(job, info); ok {
		updates["latency_mode"] = mode
	}

	if len(updates) > 0 {
		sp.db.UpdateJobFields(job.ID, updates)

		// Sync local job object
		if v, ok := updates["latency_mode"].(database.LatencyMode); ok {
			job.LatencyMode = v
		}
		if v, ok := updates["title"].(string); ok {
			job.Title = v
		}
		if v, ok := updates["channel_name"].(string); ok {
			job.ChannelName = v
		}
		if v, ok := updates["thumbnail_url"].(string); ok {
			job.ThumbnailURL = v
		}
		if v, ok := updates["description"].(string); ok {
			job.Description = v
		}
		if v, ok := updates["stream_start_time"].(string); ok {
			job.StreamStartTime = v
		}
		if v, ok := updates["stream_end_time"].(string); ok {
			job.StreamEndTime = v
		}
		if v, ok := updates["length_seconds"].(int); ok {
			job.LengthSeconds = &v
		}
	}

	// Notifications
	//
	// NotYetLive (IsUpcoming && !IsLive), not ||: a stream first observed ALREADY LIVE
	// produced a "Scheduled:" embed seconds before "YouTube Download
	// Starting", which carries the same time in its own "Scheduled For"
	// field. Two embeds for one moment, the first of them announcing a
	// schedule for a stream that had already begun.
	//
	// A deferred discovery takes the confirmation's place: "Stream Found"
	// carries the same start time as its Starts At field, and the two used to
	// arrive seconds apart. The confirmation stays for a schedule that appears
	// on a LATER fetch, when the discovery is long announced.
	if announceFound {
		sp.sendStreamFound(job, info)
	} else if notifyStartTimeConfirmed && info.NotYetLive() && sp.notifier != nil {
		sp.notifier.Send(startTimeConfirmed(job))
	}

	if notifyScheduleChanged && sp.notifier != nil {
		// Same mapper, same three identity fields, same reason as the
		// confirmation's (startTimeConfirmed, found_announce.go): `rescheduled`
		// is a lifecycle event too, and the two are the same job's story.
		f := NotifyFacts(job)
		sp.notifier.Send("YouTube Schedule Changed",
			fmt.Sprintf("Rescheduled: %s", notifications.EscapeMarkdown(job.Title)),
			notifications.TypeInfo,
			[]notifications.Field{
				{Name: "Channel", Value: notifications.EscapeMarkdown(job.ChannelName), Inline: true},
				{Name: "Old Time", Value: discordTimestamp(oldStartTime), Inline: true},
				{Name: "New Time", Value: discordTimestamp(info.ScheduledStartTime), Inline: true},
			},
			notifications.SendOptions{
				URL:       f.URL,
				Thumbnail: f.ThumbnailURL,
				Event:     "rescheduled",
				Author:    notifyAuthor(f),
				Platform:  f.Platform,
				JobID:     f.ID,
			},
		)
	}
}

// latencyModeToStore is the latency mode a YouTube job's row takes from info
// (owner ruling RV-19): written once, at the first extraction that shows the
// broadcast begun, and never replaced (a stored mode wins, and a later
// answer that does not say keeps it).
//
//   - live or post_live: the stated mode, or LatencyModeUnstated when the
//     response carried videoDetails without a class YouTube gave (only a
//     playable one: a refusal's classless details store nothing);
//   - vod: only a stated class (YouTube gives an ended stream's class on
//     every client); a classless VOD answer keeps NULL;
//   - upcoming, not_a_stream, and an answer with no videoDetails: nothing.
//     An ordinary upload parses as not_a_stream (no liveBroadcastDetails,
//     not live content), so it stores nothing at download and never
//     reaches the VOD arm; the latency backfill settles it as unstated.
func latencyModeToStore(job *database.Job, info *youtube.VideoInfo) (database.LatencyMode, bool) {
	if job == nil || info == nil || job.LatencyMode != database.LatencyModeNone || !info.LatencyClassAsked {
		return "", false
	}
	switch info.StreamStatus {
	case youtube.StreamLive, youtube.StreamPostLive:
		if info.LatencyClass == "" && !info.PlayabilityError.Playable() {
			// A refusal's videoDetails without a class (a members-only
			// broadcast seen signed out) say nothing; a later answer may.
			return "", false
		}
		return database.ParseLatencyClass(info.LatencyClass), true
	case youtube.StreamVOD:
		if info.LatencyClass != "" {
			return database.ParseLatencyClass(info.LatencyClass), true
		}
	}
	return "", false
}

// StashTwitchStreamInfo records a freshly-fetched Twitch stream info under its
// own channel. The next job to ask whether THAT CHANNEL is live — a fresh
// processTwitchLive, or a manually added job parked in waitForTwitchLive —
// uses this info instead of re-querying Twitch, eliminating the duplicate GQL
// call that exposed the worker to transient StreamMetadata flaps.
//
// The key comes off the info rather than from the caller so a producer cannot
// file a hint under something no consumer looks up, which is exactly what a
// jobID parameter did (sweep-2 Task 11 fix round 1, Important 3). An info with
// no channel on it is not stashed: there is no key for it.
//
// Take-once: the hint is removed on consumption. If never consumed, it
// expires after twitchHintTTL.
func (sp *StreamProcessor) StashTwitchStreamInfo(info *twitch.TwitchStreamInfo) {
	if info == nil || info.ChannelLogin == "" {
		return
	}
	sp.twitchHints.stash(twitchHintKey(info.ChannelLogin), info)
}

// TwitchHintStats returns a snapshot of hit/miss counters for the take-once
// hint cache. Exposed so the stats endpoint can surface whether the
// monitor → processor pass-through is actually firing in production. A drop
// to zero after a refactor would otherwise be invisible.
func (sp *StreamProcessor) TwitchHintStats() TwitchHintStats {
	return sp.twitchHints.Stats()
}
