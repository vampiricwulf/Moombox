package worker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/jobfilter"
	"github.com/vampiricwulf/Moombox/internal/jobstate"
	"github.com/vampiricwulf/Moombox/internal/notifications"
	"github.com/vampiricwulf/Moombox/internal/twitch"
)

// TwitchOfflineErrMsg is the literal error string emitted when a non-manual
// Twitch job's GetStreamInfo returns nil/!IsLive. It is
// jobstate.TwitchOfflineErrMsg, written beside
// database.ParkReasonTwitchOffline — the reason, not this text, is what the
// auto-recovery predicate (jobstate.TwitchAutoRetryPending) keys on (owner
// ruling R-I1).
const TwitchOfflineErrMsg = jobstate.TwitchOfflineErrMsg

// twitchEndedOfflineErrMsg is the error a Twitch job interrupted mid-capture
// takes when its broadcast is over by the time Moombox is back: the staged
// footage is complete as far as the live edge will ever give it (the live
// playlist has no DVR to fetch the gap from), and the Mux action turns it into
// the archive. Such a muxed job keeps a gap-fill plan, its tail open
// (twitchMuxGapFillPlan, owner decision D17) — by the park reason written
// beside this text, database.ParkReasonTwitchEndedOffline, not by the text
// (owner ruling R-I1). It still reads as the frozen
// database.LegacyTwitchEndedOfflineError, the text rows from before the
// reason carry and database.Open's backfill matches; that constant is the
// backfill's and stays as it is, and this one may be reworded without it.
const twitchEndedOfflineErrMsg = "stream ended while Moombox was offline — captured data can be muxed via the Mux action"

// twitchOfflineError picks the error a non-manual Twitch job takes when its
// channel is offline. A Downloading row re-enqueued at boot whose staging
// holds footage was interrupted mid-broadcast, and "twitch channel is
// offline" told its operator nothing about the hours of capture sitting in
// staging — the auto-recovery never takes it (LastVideoSeq is set), so the
// only way forward is the Mux action, which the message now names, as the
// changed-broadcast branch in processTwitchLive already does. Every other
// offline job keeps TwitchOfflineErrMsg.
//
// Each comes with the park reason setJobError records in the same write
// (StreamProcessResult.ParkReason → parkReasonForError), the one thing its
// readers key on: ParkReasonTwitchOffline is the monitor's recovery's
// (jobstate.TwitchAutoRetryPending), ParkReasonTwitchEndedOffline keeps the
// Mux's gap-fill tail open (twitchMuxTailOpen). This is the only writer of
// either text or either reason.
func twitchOfflineError(job *database.Job, stagingBase string) (string, database.ParkReason) {
	if job.Status == database.StatusDownloading && HasSegmentFiles(stagingBase, job.ID) {
		return twitchEndedOfflineErrMsg, database.ParkReasonTwitchEndedOffline
	}
	return TwitchOfflineErrMsg, database.ParkReasonTwitchOffline
}

// sameBroadcastStart is THE broadcast-identity rule for Twitch jobs:
// stream_start_time is written once per job and compared against the
// currently-live broadcast's StartedAt with ±1 minute of tolerance (absorbs
// API formatting jitter; distinct broadcasts differ by far more). Missing or
// unparseable values on either side trust the match — the engine's
// resume-identity check still guards the recording itself. Shared by the
// restart-attach guard (processTwitchLive) and the post-outage resume guard
// (ExecuteTwitch) so the two paths can never disagree about what counts as
// "the same broadcast".
func sameBroadcastStart(knownStartISO, currentStartISO string) bool {
	if knownStartISO == "" || currentStartISO == "" {
		return true
	}
	oldStart, errOld := time.Parse(time.RFC3339, knownStartISO)
	newStart, errNew := time.Parse(time.RFC3339, currentStartISO)
	if errOld != nil || errNew != nil {
		return true
	}
	diff := newStart.Sub(oldStart)
	return diff <= time.Minute && diff >= -time.Minute
}

// selectTwitchVariant is the selection a Twitch capture starts on, live and
// VOD alike: the job's quality_preference — never twitch_quality, which names
// the variant an earlier run recorded (D-T9) — under the downloader's
// max_video_resolution and prefer_60fps, both read fresh from the config. The
// re-selections that follow during the capture (the quality probe, every
// downloader restart) make the same call through TwitchVariantInfo.selectFrom,
// with the same three inputs — processJob copies them across in
// newTwitchVariantInfo.
//
// prefer_60fps was read by every YouTube selector and by no Twitch one, so a
// channel whose source is 60 fps was archived at 60 fps whatever the setting
// said (D-Y2).
func (sp *StreamProcessor) selectTwitchVariant(variants []twitch.TwitchHLSVariant, job *database.Job) *twitch.TwitchHLSVariant {
	var maxRes int
	var prefer60fps bool
	sp.readConfig(func(c *config.MoomboxConfig) {
		maxRes = c.Downloader.MaxVideoResolution
		prefer60fps = c.Downloader.Prefer60fps
	})
	return twitch.SelectBestVariant(variants, job.QualityPreference, maxRes, prefer60fps)
}

// startTwitchVariant selects the variant a capture starts on and records it:
// twitch_quality is written with the pick's playlist name in the same write
// as the caller's extra fields (the live start's Live status). Returns nil,
// writing nothing, when no variant fits.
//
// twitch_quality is the variant being recorded and nothing else (D-T9): the
// selection never reads it back, and every split that moves the capture to
// another variant writes it again (ExecuteTwitch's recordVariant). A VOD start
// used to write nothing, so its row went on showing the preference it was
// created with as its "Quality".
//
// A write that sets a status — the live start's Live, decided on the row
// processJob read — applies only to a row with no outcome, and outcome is
// true when it was refused for one (writeUnlessOutcome): an operator's Cancel
// that landed during the stream lookup or the playlist fetch writes the row
// before it cancels ctx, and Live used to be written over it. The caller
// stops on an outcome. A write that failed on a row with none reports none,
// and the capture starts as it did while the write was unconditional. The
// VOD start's write sets no status and is made as before (outcome is then
// always false).
func (sp *StreamProcessor) startTwitchVariant(variants []twitch.TwitchHLSVariant, job *database.Job, extra map[string]any) (variant *twitch.TwitchHLSVariant, outcome bool) {
	variant = sp.selectTwitchVariant(variants, job)
	if variant == nil {
		return nil, false
	}
	fields := map[string]any{"twitch_quality": variant.Name}
	maps.Copy(fields, extra)
	if _, setsStatus := fields["status"]; setsStatus {
		return variant, writeUnlessOutcome(sp.db, job.ID, fields)
	}
	sp.db.UpdateJobFields(job.ID, fields)
	return variant, false
}

// hlsMasterPlaylist is tw.GetHLSMasterPlaylist, or hlsMasterFn when a test
// set one.
func (sp *StreamProcessor) hlsMasterPlaylist(ctx context.Context, login string) ([]twitch.TwitchHLSVariant, bool, error) {
	if sp.hlsMasterFn != nil {
		return sp.hlsMasterFn(ctx, login)
	}
	return sp.tw.GetHLSMasterPlaylist(ctx, login)
}

// twitchAuthSentinel returns ErrCookiesRequired when err is (or wraps)
// twitch.ErrTwitchAuthExpired or twitch.ErrSubscriberOnly so VOD/HLS
// errors that lost their wrap via %v formatting still get classified as
// auth-required by the downstream consumer. Subscriber-only restrictions
// route the same way as expired auth: logging into an account that has
// access is the fix, so StatusCookies (not a generic Error) is the right
// resting state. Returns nil for non-auth errors so plain failures don't
// get spuriously routed to StatusCookies.
//
// The one exception is the refusal of a SIGNED-IN session,
// twitch.ErrSubscriberOnlyNotEntitled (G52, owner decision D20), which is
// returned as itself: it must keep its identity through the same %v
// flattening — cookieRefreshWorthAttempting and anything after it read it —
// and it must not become ErrCookiesRequired, because no cookie fixes an
// account without the subscription. It parks in Error, as the live path's
// wrapped form does.
func twitchAuthSentinel(err error) error {
	if errors.Is(err, twitch.ErrSubscriberOnlyNotEntitled) {
		return twitch.ErrSubscriberOnlyNotEntitled
	}
	if errors.Is(err, twitch.ErrTwitchAuthExpired) || errors.Is(err, twitch.ErrSubscriberOnly) {
		return ErrCookiesRequired
	}
	return nil
}

// twitchChatCredentials returns the getter a live Twitch chat session
// authenticates with, or nil when there is no auth to read from.
//
// ONE getter for the token AND the login, because the handshake is a single
// authenticated-or-anonymous decision over the pair: a real OAuth token beside
// the anonymous `justinfan<random>` nickname is refused or downgraded by
// Twitch, and the symptom is chat that connects normally and never carries
// subscriber-only messages or badges. Wiring the two halves separately could
// produce that state two ways — one half left nil, or both read either side of
// a concurrent cookie Reload — so the pair is never split, here or in the jar
// (see cookies.CookieJar.GetTwitchCredentials, which reads both under one
// RLock).
//
// A method value, not a snapshot: it is re-read on every IRC reconnect, so a
// credential re-imported mid-stream reaches the next session. nil is the
// documented "log in anonymously" signal.
func twitchChatCredentials(auth *twitch.Auth) func() (token, login string) {
	if auth == nil {
		return nil
	}
	return auth.GetCredentials
}

// notifySend is Manager.Send's shape, taken as a value so the downgrade notice
// can be delivered through a recorder in a test. The production value is
// literally the method — nothing reimplements dispatch.
type notifySend func(title, description string, ntype notifications.NotificationType,
	fields []notifications.Field, opts notifications.SendOptions)

// twitchChatDowngradeReason turns one of twitch's fixed AuthDowngrade* tokens
// into the sentence an operator reads.
//
// The mapping lives at THIS end on purpose. internal/twitch reports a state; the
// operator-facing wording, and the remedy attached to it, belong beside the
// other things this process tells an operator to do. The inputs are a closed
// vocabulary, so the default arm exists only for a future value added
// upstream without a matching arm here — it must still describe the degradation
// rather than say nothing, because a notification that names no problem is
// worse than the log line it was meant to escape.
//
// It covers the WHOLE vocabulary, including the playback-token and stream-check
// routes that no caller can reach today, so that a later caller cannot land on
// the generic sentence — a partial mirror is the drift this arc was written to
// stop. Those arms' sentences are correct in isolation; the payload built
// AROUND them is not.
// See twitchChatDowngradeNotice's SCOPE note before wiring anything to it.
func twitchChatDowngradeReason(reason string) string {
	switch reason {
	case twitch.AuthDowngradeLoginRefused:
		return "Twitch refused the saved login."
	case twitch.AuthDowngradeLoginUnacknowledged:
		return "Twitch never acknowledged the saved login."
	case twitch.AuthDowngradeNoLoginCookie:
		return "The cookie file has a Twitch auth-token but no login cookie beside it."
	case twitch.AuthDowngradeUnusableLoginCookie:
		return "The Twitch login cookie is not a name that can be sent to chat."
	case twitch.AuthDowngradePlaybackTokenAnonymous:
		return "Twitch issued an anonymous playback token although saved credentials were sent."
	case twitch.AuthDowngradeStatusTokenRefused:
		return "Twitch refused the saved auth-token on a stream check."
	default:
		return "The saved Twitch login could not be used."
	}
}

// twitchChatDowngradeNotice renders the whole operator-facing payload for one
// chat auth downgrade. Pure, and split from the send so a test can assert on
// what a target would actually receive rather than on the fact that something
// was sent.
//
// The inputs are the reason token, the job, and the channel — and that is the
// leak proof. There is no path from here to the cookie jar, to the credential
// getter, or to a chat line, so no title, description, or field can carry a
// token, a login, or a viewer's message. The check is structural; the test that
// asserts on the rendered payload is the second lock, not the first.
//
// The description names the VIDEO consequence as well as the chat one, and that
// sentence is the part an operator acts on. Chat is where the broken credential
// is DETECTED, not the extent of what it costs. The playback access token is
// fetched once per capture — Service.GetHLSMasterPlaylist calls
// GetStreamAccessToken with whatever auth-token the jar held at that moment —
// and the signed playlist is then polled without re-checking it, so THIS
// download keeps the entitlements it was issued and finishes normally. The next
// one does not: it requests its token anonymously, and an anonymous token is
// served stitched ads, which the downloader skips (correctly — the real feed
// is not served during the break) leaving a timestamp jump in the archive, and
// is refused outright on subscriber-only content.
//
// A notice that said "chat only" would therefore be read as "no rush", and the
// cost of that misreading lands silently: an archive with holes in it, hours
// later, with nothing above Info in the log to explain them.
//
// SCOPE: the four IRC chat-handshake routes ONLY. The vocabulary has a fifth
// and a sixth member — twitch.AuthDowngradePlaybackTokenAnonymous and
// twitch.AuthDowngradeStatusTokenRefused — and this payload is wrong for
// both. The sixth is a stream check, not a capture: no job, no chat, no
// "this download". The fifth is wrong in THREE places, not one: the title
// says "chat"; the first clause says chat is still being recorded, when that
// route's whole reason to exist is the job with chat capture OFF; and the
// tail says THIS download is unaffected, which is the exact inverse of what
// that route reports — the token this capture is being served under is the
// anonymous one.
//
// Nothing routes either here today: the HLS side and twitch.Service's stream
// checks mark the platform and log, they do not notify. A caller that wants a
// notice for one needs its OWN renderer. Do not widen this one, and do not
// add the fifth or sixth reason to
// TestTwitchChatDowngradeNoticeCarriesNoCredential's list expecting the shared
// tail to hold — it asserts "NEXT capture will start anonymous", which is
// false for the fifth route.
func twitchChatDowngradeNotice(job *database.Job, channel, reason string) (
	title, description string, fields []notifications.Field, opts notifications.SendOptions,
) {
	title = "Twitch chat is anonymous for " + channel
	description = twitchChatDowngradeReason(reason) +
		" Chat is still being recorded, but subscriber-only messages and badges will be missing " +
		"for this job. This download is unaffected — its playback token was already issued — but " +
		"the NEXT capture will start anonymous: expect ad-break gaps in the archive, and outright " +
		"failure on subscriber-only content, until the cookies are fixed. Re-export cookies from " +
		"a browser signed in to Twitch, or run R F (Refresh Cookies from Browser)."
	fields = []notifications.Field{
		{Name: "Channel", Value: channel, Inline: true},
		{Name: "Job", Value: job.ID, Inline: true},
		{Name: "Reason", Value: reason, Inline: true},
	}
	// The one row→facts mapper, exactly as the worker's "Authentication
	// Required" and "Job Failed" sends use it. This notice is per JOB, and
	// isBatchable (internal/notifications/batch.go) admits `auth` into the 5 s
	// coalescing window only when it carries a JobID — so without these the
	// per-job auth burst never folds, the footer reads "Moombox" instead of
	// "Moombox · twitch · {id}", and the dashboard deep link, which keys on
	// JobID and Author both, never applies.
	f := NotifyFacts(job)
	opts = notifications.SendOptions{
		URL:       f.URL,
		Thumbnail: f.ThumbnailURL,
		// The same event as the worker's "Authentication Required" and the
		// monitor's auth-loss alerts: an operator filtering for credential
		// trouble is filtering for this too.
		Event:    "auth",
		Author:   notifyAuthor(f),
		Platform: f.Platform,
		JobID:    f.ID,
	}
	return title, description, fields, opts
}

// sendTwitchChatDowngrade delivers exactly one downgrade notice through send.
//
// TypeWarning, not TypeError: nothing has failed. This job's capture is running
// and will produce a usable archive; what the notice is about is a credential
// that will not serve the NEXT one. Dressing a degradation as a failure trains
// an operator to ignore the ones that are.
//
// nil send is the no-notifier install and is not an error — every other
// notification site in this package is guarded the same way.
func sendTwitchChatDowngrade(send notifySend, job *database.Job, channel, reason string) {
	if send == nil {
		return
	}
	title, description, fields, opts := twitchChatDowngradeNotice(job, channel, reason)
	send(title, description, notifications.TypeWarning, fields, opts)
}

// notifierSend resolves the notification manager to a send seam, or nil when
// none is wired.
//
// Read at CALL time rather than captured. The field is written once, by
// SetNotifier during worker construction and long before any job goroutine
// exists, so this read races nothing; and a config hot-reload swaps the
// manager's TARGET LIST rather than the pointer, so a notice reaches whatever
// webhooks are configured when it fires rather than whatever was configured
// when the stream started.
func (sp *StreamProcessor) notifierSend() notifySend {
	if sp.notifier == nil {
		return nil
	}
	return sp.notifier.Send
}

// twitchAuthLossReporter resolves the platform-mark seam, or nil when none is
// wired.
//
// Read at CALL time rather than captured, for the reason notifierSend states
// and one sharper: a downgrade report can arrive hours into a capture, so a
// value captured when the downloader was built could be a nil from before
// startup finished wiring.
func (sp *StreamProcessor) twitchAuthLossReporter() func(reason string) {
	return sp.onTwitchAuthLoss
}

// noteAnonymousPlayback marks the PLATFORM when Service.GetHLSMasterPlaylist
// reported that this install's Twitch credentials were sent and Twitch minted
// the playback token for nobody anyway (Arc 10 R6).
//
// This is the HLS half of the same seam the chat downgrade uses, and the
// reason it exists is the job that has chat capture switched OFF: every other
// detector in this arc runs on the IRC handshake, so without this one a dead
// Twitch credential on such a job is invisible until an archive comes back
// with ad-break gaps in it.
//
// A mark and no notification, deliberately. The chat route notifies because it
// can name the job whose chat is degraded; here the whole statement is about
// the credential, which is what the platform mark already says — and
// GetHLSMasterPlaylist has already written the Warn line that names the
// channel. A second Discord embed per capture start would be noise.
//
// Extracted from processTwitchLive rather than written inline there because
// processTwitchLive is unreachable offline (it needs a live GQL reply and a
// real Usher playlist); inline, the reason constant could be swapped for
// another member of the vocabulary, or the guard dropped so every capture
// marks, and no test could see it.
//
// The resolver is read at FIRE time for the reason twitchAuthLossReporter
// documents. The call is synchronous and must stay cheap: it runs on the job
// goroutine that is starting the capture, and cmd/moombox's SetOnTwitchAuthLoss
// wiring is what makes it non-blocking — that closure spawns its own goroutine,
// exactly as the chat route relies on.
func (sp *StreamProcessor) noteAnonymousPlayback(anonymousPlayback bool) {
	if !anonymousPlayback {
		return
	}
	if mark := sp.twitchAuthLossReporter(); mark != nil {
		mark(twitch.AuthDowngradePlaybackTokenAnonymous)
	}
}

// twitchChatDowngradeCallback builds the OnAuthDowngrade callback for one live
// chat downloader. It does TWO things with ONE report, and the split is the
// point: the notification names the JOB, the mark names the PLATFORM.
//
// Neither replaces the other. Without the notice an operator is not told which
// capture is degraded, or which channel's subscriber-only messages are being
// lost. Without the mark the platform stays green — validate answers 200 for
// two of the four routes — so nothing attempts recovery and the next capture
// starts anonymous too.
//
// BOTH resolvers are called at FIRE time and both may yield nil. Injecting the
// LOOKUP rather than the sender is what makes this closure the same object in
// production and under test, and it is the one place a reason could be
// dropped, rewritten, or replaced by a constant on its way from the downloader
// to either consumer — a defect no test that calls sendTwitchChatDowngrade
// directly can see. The production lookups are StreamProcessor.notifierSend
// and StreamProcessor.twitchAuthLossReporter.
//
// Order: the mark first. Both are cheap and neither can fail, but the mark is
// what a UI reads on the next request and what fires the recovery attempt,
// and sendTwitchChatDowngrade's target list can be long.
//
// The downloader guarantees at most one call per CREDENTIAL PAIR (Arc 10:
// Reauthenticate resets its latches when the cookie file changes), so there is
// no dedup here — and dedup ACROSS jobs is deliberately absent: a second job on
// the same channel an hour later with the same dead cookies must notify again,
// because by then the operator may believe they fixed it.
func twitchChatDowngradeCallback(
	resolveSend func() notifySend,
	resolveMark func() func(reason string),
	job *database.Job,
	channel string,
) func(reason string) {
	return func(reason string) {
		if mark := resolveMark(); mark != nil {
			mark(reason)
		}
		sendTwitchChatDowngrade(resolveSend(), job, channel, reason)
	}
}

// processTwitch handles Twitch stream/VOD processing.
func (sp *StreamProcessor) processTwitch(ctx context.Context, job *database.Job) (*StreamProcessResult, error) {
	if sp.tw == nil && sp.clipFn == nil {
		return &StreamProcessResult{ShouldDownload: false, Error: "twitch service not available"}, nil
	}

	// A clip (owner decision D26) is addressed by its slug, as a VOD is by
	// its ID, and is routed before the login below: a pasted
	// clips.twitch.tv/<slug> names no channel at all. The kind is the one clip
	// predicate's (jobfilter.IsClipJob, read off the job ID; every clip row
	// writes the same ID and video ID).
	if jobfilter.IsClipJob(job) {
		slug, _ := twitch.ClipSlugFromJobID(job.ID)
		return sp.processTwitchClip(ctx, job, slug)
	}
	if sp.tw == nil {
		return &StreamProcessResult{ShouldDownload: false, Error: "twitch service not available"}, nil
	}

	login := extractTwitchLoginFromJob(job)
	if login == "" {
		return &StreamProcessResult{ShouldDownload: false, Error: "could not determine Twitch channel login"}, nil
	}

	isVodJob := strings.HasPrefix(job.VideoID, twitch.VodJobIDPrefix)

	if isVodJob {
		// No login: a VOD is addressed by its own ID, and the login above is
		// only computed to reject a job Moombox cannot place at all.
		return sp.processTwitchVod(ctx, job)
	}
	return sp.processTwitchLive(ctx, job, login)
}

// twitchVodFetchError is the error a Twitch VOD fetch that got no answer
// makes stream processing return, rather than a result: one that never
// reached Twitch (isTransportFailure), or a cancelled run. The result form is
// a verdict on the VOD, which processJob records as the job's failure at
// once; as an error, processJob waits an outage out and fetches again
// (processStreamThroughOutages), and routes a cancelled run to
// handleCancellation — a shutdown in the middle of the fetch used to end the
// VOD in Error with "context canceled". The message is the one the result
// form carries. nil for an answer from Twitch, which stays a result.
func twitchVodFetchError(ctx context.Context, what string, err error) error {
	if ctx.Err() == nil && !isTransportFailure(err) {
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}

// twitchTransientAnswerError is the error a Twitch VOD or clip fetch that
// Twitch answered with a server error or a rate limit makes stream
// processing return, rather than a result (owner ruling R4-5): a 5xx that
// outlasted gqlRequest's own retries, or a 429 whose Retry-After was too long
// for it to wait (internal/twitch/api.go). As an error it reaches processJob's
// requeueBacklogAfterTransientFailure, so a swept clip or a Twitch backlog VOD
// goes back to Queued for the backlog retry, as a YouTube backlog VOD's 5xx
// or 429 does; any other job ends in Error with the text the result form
// carried. It is an answer from Twitch, so it is never waited out as an
// outage (outageCalled) nor parked as unreachable: probeVote is unchanged.
// nil for any other failure.
func twitchTransientAnswerError(what string, err error) error {
	if !isTwitchTransientAnswer(err) {
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}

// isTwitchTransientAnswer reports whether err is a Twitch GQL 5xx ("gql http
// 5xx", also after "gql exhausted N retries: ") or 429 ("gql rate limited
// ("), read from the head before " — " as probeVote reads it.
func isTwitchTransientAnswer(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if i := strings.Index(msg, " — "); i >= 0 {
		msg = msg[:i]
	}
	return strings.Contains(msg, "gql http 5") || strings.Contains(msg, "gql rate limited (")
}

func (sp *StreamProcessor) processTwitchVod(ctx context.Context, job *database.Job) (*StreamProcessResult, error) {
	vodID, _ := twitch.VodIDFromJobID(job.VideoID)

	vodInfo, err := sp.tw.GetVodInfo(ctx, vodID)
	if err != nil {
		if err := twitchVodFetchError(ctx, "twitch VOD error", err); err != nil {
			return nil, err
		}
		if err := twitchTransientAnswerError("twitch VOD error", err); err != nil {
			return nil, err
		}
		return &StreamProcessResult{
			ShouldDownload: false,
			IsVod:          true,
			Error:          fmt.Sprintf("twitch VOD error: %v", err),
			ErrSentinel:    twitchAuthSentinel(err),
		}, nil
	}

	// No status, as for a YouTube VOD (vodStatusUpdates): the download-slot
	// wait is still ahead, and a Twitch VOD queueing behind a busy pool read
	// Downloading through all of it. ExecuteTwitch writes Downloading once
	// the slot is held; until then the row keeps the status it came in with
	// and processJob's progress line says what it is waiting for.
	vodUpdates := map[string]any{
		"is_vod":         true,
		"title":          vodInfo.ChannelDisplayName + " — " + vodInfo.Title,
		"channel_name":   vodInfo.ChannelDisplayName,
		"thumbnail_url":  vodInfo.ThumbnailURL,
		"length_seconds": vodInfo.Duration,
	}
	// The VOD's own description (G68), which copyAssets writes beside the
	// archive as .description, as it does for YouTube.
	if vodInfo.Description != "" {
		vodUpdates["description"] = vodInfo.Description
	}
	if vodInfo.GameCategory != "" {
		vodUpdates["twitch_category"] = vodInfo.GameCategory
	}
	sp.db.UpdateJobFields(job.ID, vodUpdates)
	syncTwitchJobMetadata(job, vodUpdates)
	if vodInfo.IsRecording {
		// The broadcast is still live and this is its growing archive: the
		// playlist has no ENDLIST yet (the download follows it until it
		// does), the length is the length so far, and GetVodInfo stored no
		// thumbnail — Twitch shows only a processing placeholder. Both are
		// re-read once the download ends (refreshRecordedVodInfo).
		sp.logger.Info("twitch VOD is still recording; following it until the broadcast ends",
			"vodID", vodID, "lengthSoFar", vodInfo.Duration)
	}

	variants, err := sp.tw.GetVodHLSPlaylist(ctx, vodID)
	if err != nil {
		if err := twitchVodFetchError(ctx, "twitch VOD HLS error", err); err != nil {
			return nil, err
		}
		// The access-token request ahead of the playlist is a GQL call too.
		if err := twitchTransientAnswerError("twitch VOD HLS error", err); err != nil {
			return nil, err
		}
		return &StreamProcessResult{
			ShouldDownload: false,
			IsVod:          true,
			Error:          fmt.Sprintf("twitch VOD HLS error: %v", err),
			ErrSentinel:    twitchAuthSentinel(err),
		}, nil
	}

	var vodDownloadChat bool
	var vodStagingDir string
	sp.readConfig(func(c *config.MoomboxConfig) {
		vodDownloadChat = c.Downloader.DownloadChat
		vodStagingDir = c.Paths.StagingDirectory
	})

	variant, _ := sp.startTwitchVariant(variants, job, nil)
	if variant == nil {
		return &StreamProcessResult{ShouldDownload: false, IsVod: true, Error: "no suitable HLS quality found for VOD"}, nil
	}

	sp.logger.Info("twitch VOD ready", "vodID", vodID, "quality", variant.Name)

	result := &StreamProcessResult{
		ShouldDownload:     true,
		IsVod:              true,
		TwitchVariant:      variant,
		TwitchVodRecording: vodInfo.IsRecording,
		TwitchVodChapters:  vodInfo.Chapters,
	}

	// Create VOD chat downloader if chat download is enabled
	if vodDownloadChat {
		stagingDir := filepath.Join(vodStagingDir, job.ID)
		if vodStagingDir == "" {
			stagingDir = filepath.Join("staging", job.ID)
		}
		if err := os.MkdirAll(stagingDir, 0o755); err != nil {
			sp.logger.Warn("failed to create staging dir for VOD chat", "err", err)
		} else {
			chatPath := filepath.Join(stagingDir, "chat.json")
			var vodStartMs int64
			if vodInfo.CreatedAt != "" {
				if t, parseErr := time.Parse(time.RFC3339, vodInfo.CreatedAt); parseErr == nil {
					vodStartMs = t.UnixMilli()
				}
			}

			// Method value, not a snapshot: the comment-paging loop below runs
			// for the length of the VOD, and a token captured here would be
			// presented unchanged long after it rotated or died.
			var authToken func() string
			if sp.tw != nil && sp.tw.Auth != nil {
				authToken = sp.tw.Auth.GetAuthToken
			}

			vodChatDl := twitch.NewVodChatDownloader(sp.tw.API, twitch.VodChatOptions{
				VodID:         vodID,
				ChannelLogin:  vodInfo.ChannelLogin,
				ChannelName:   vodInfo.ChannelDisplayName,
				ChannelID:     vodInfo.ChannelID,
				AuthToken:     authToken,
				OutputPath:    chatPath,
				VodDuration:   vodInfo.Duration,
				VodStartMs:    vodStartMs,
				EmoteResolver: sp.tw.Emotes,
				// Scoped to the job: the downloader logs vodID=<digits>, which is
				// not the job ID the per-job log routes on (RouteLogToJobs).
			}, newScopedLogger(sp.logger, "jobID", job.ID))
			result.TwitchVodChatDl = vodChatDl
			// Registered with the run: a panic or a failure stops it
			// (runChatRegistry). Its "downloading" write is ExecuteTwitch's own
			// (startChat), on the run's goroutine, so it needs no gate.
			sp.runChats.add(job.ID, vodChatDl)

			// "pending" until ExecuteTwitch starts it (startChat writes
			// "downloading"): a VOD still has the download-slot wait ahead of
			// it, and the chat was shown downloading through all of it.
			sp.db.UpdateJobFields(job.ID, map[string]any{
				"chat_status": database.ChatPending,
			})
		}
	} else {
		sp.db.UpdateJobFields(job.ID, map[string]any{
			"chat_status": database.ChatUnavailable,
		})
	}

	return result, nil
}

func (sp *StreamProcessor) processTwitchLive(ctx context.Context, job *database.Job, login string) (*StreamProcessResult, error) {
	// Consume any monitor-stashed hint for this CHANNEL first — avoids a
	// redundant GetStreamInfo call that exposed us to transient Twitch
	// StreamMetadata flaps where the API briefly returned Stream=nil between
	// two consecutive requests for the same channel. take() is a no-op if no
	// hint exists (manual add, user reinit, app restart, etc.) and we fall back
	// to a fresh fetch.
	streamInfo := sp.twitchHints.take(twitchHintKey(login))
	if streamInfo != nil && !streamInfo.IsLive {
		// Defense-in-depth: producer should only stash live infos, but if a
		// non-live one slips through we'd rather refetch than log a misleading
		// "using hint" line and fall straight into the offline branch.
		sp.logger.Warn("twitch stashed hint is not live; refetching",
			"jobID", job.ID, "streamID", streamInfo.StreamID, "channel", login)
		streamInfo = nil
	}
	if streamInfo != nil {
		sp.logger.Debug("twitch using stashed monitor hint",
			"jobID", job.ID, "streamID", streamInfo.StreamID, "channel", login)
	}

	if streamInfo == nil {
		// Two samples, same rule as the download closures (owner decision
		// O-C): a transient StreamMetadata slot failure now reaches us as an
		// error, and erroring the job on one of those would strand a row the
		// Twitch recovery only picks up as an offline flap (twitchOfflineError).
		fetched, err := confirmTwitchLiveness(ctx, func() (*twitch.TwitchStreamInfo, error) {
			return sp.tw.GetStreamInfo(ctx, login)
		})
		if err != nil {
			return nil, fmt.Errorf("twitch stream info: %w", err)
		}
		streamInfo = fetched
	}

	if streamInfo == nil || !streamInfo.IsLive {
		if job.ManuallyAdded {
			sp.logger.Info("twitch channel is offline, waiting for stream", "channel", login)
			waitInfo, err := sp.waitForTwitchLive(ctx, job, login)
			if err != nil {
				return nil, err
			}
			if waitInfo == nil {
				return cancelledResult(), nil
			}
			streamInfo = waitInfo
			// Fall through to existing live handling below
		} else {
			var stagingBase string
			sp.readConfig(func(c *config.MoomboxConfig) { stagingBase = c.Paths.EffectiveStagingDir() })
			msg, reason := twitchOfflineError(job, stagingBase)
			sp.logger.Info(msg, "channel", login, "jobID", job.ID)
			return &StreamProcessResult{ShouldDownload: false, Error: msg, ParkReason: reason}, nil
		}
	}

	// A job that already holds a capture belongs to a specific broadcast. If
	// the channel is now live with a DIFFERENT broadcast (the old one ended
	// while Moombox was down), do not attach: the engine would discard the
	// old broadcast's resume state and truncate its staging data, and the new
	// broadcast would record under the old job's metadata. stream_start_time
	// is the stable cross-restart identity — it is written once per job
	// (guarded by `job.StreamStartTime == ""` below) for monitor-created and
	// manually-added jobs alike, and replaced only when a manually added row
	// that holds no capture (a re-initialised one) takes a later broadcast,
	// in the write that claims Live. The minute of tolerance absorbs any API
	// formatting jitter; distinct broadcasts differ by far more. The captured
	// data stays recoverable via the Mux action, and the monitor picks the new
	// broadcast up as its own job.
	//
	// "Holds a capture" is not the same as Downloading. A manually-added job
	// interrupted mid-broadcast and restarted while the channel was offline
	// waits as Upcoming (waitForTwitchLive), and a monitor-created row reads
	// Live until ExecuteTwitch starts — a second restart in either state
	// skipped a Downloading-only guard and appended the next broadcast to the
	// old one's footage, under the old stream_start_time.
	var guardStaging string
	sp.readConfig(func(c *config.MoomboxConfig) { guardStaging = c.Paths.EffectiveStagingDir() })
	holdsCapture := job.Status == database.StatusDownloading || job.LastVideoSeq != nil ||
		len(job.Segments) > 0 || HasSegmentFiles(guardStaging, job.ID)
	if holdsCapture && !sameBroadcastStart(job.StreamStartTime, streamInfo.StartedAt) {
		sp.logger.Warn("twitch broadcast changed while job was interrupted; not attaching to the new broadcast",
			"jobID", job.ID, "channel", login,
			"oldStart", job.StreamStartTime, "newStart", streamInfo.StartedAt)
		return &StreamProcessResult{
			ShouldDownload: false,
			Error:          "stream ended while Moombox was offline; a new broadcast is live — captured data can be muxed via the Mux action",
		}, nil
	}

	// Update job metadata from stream info
	updates := map[string]any{}
	if streamInfo.Title != "" {
		updates["title"] = streamInfo.ChannelDisplayName + " — " + streamInfo.Title
	}
	if streamInfo.ChannelDisplayName != "" {
		updates["channel_name"] = streamInfo.ChannelDisplayName
	}
	if streamInfo.ThumbnailURL != "" {
		updates["thumbnail_url"] = streamInfo.ThumbnailURL
	}
	if streamInfo.ProfileImageURL != "" {
		updates["channel_avatar_url"] = streamInfo.ProfileImageURL
	}
	if streamInfo.StartedAt != "" && job.StreamStartTime == "" {
		updates["stream_start_time"] = streamInfo.StartedAt
	}
	if streamInfo.GameCategory != "" {
		updates["twitch_category"] = streamInfo.GameCategory
	}
	if len(updates) > 0 {
		sp.db.UpdateJobFields(job.ID, updates)
		syncTwitchJobMetadata(job, updates)
	}

	// Get HLS variants
	variants, anonymousPlayback, err := sp.hlsMasterPlaylist(ctx, login)
	// BEFORE the error check: the playback token already answered the
	// credential question, and a capture that then fails to start is exactly
	// when an operator needs to be told which of the two problems they have.
	sp.noteAnonymousPlayback(anonymousPlayback)
	if err != nil {
		return nil, fmt.Errorf("twitch HLS: %w", err)
	}

	var liveDownloadChat bool
	var liveStagingBase string
	sp.readConfig(func(c *config.MoomboxConfig) {
		liveDownloadChat = c.Downloader.DownloadChat
		liveStagingBase = c.Paths.StagingDirectory
	})

	start := map[string]any{
		"status": database.StatusLive,
		"is_vod": false,
	}
	// A manually added job also names the broadcast it is about to record
	// (Job.TwitchStreamID, owner ruling RV-6), in the write that claims
	// Live, so the operator's Delete can leave the history row that holds
	// that broadcast back from the live monitor. It overwrites: a
	// re-initialised row that takes a later broadcast names the later one. A
	// monitor-created job's ID is already the monitor's key.
	if job.ManuallyAdded && streamInfo.StreamID != "" {
		start["twitch_stream_id"] = streamInfo.StreamID
	}
	// A manually added row that holds no capture takes the start of the
	// broadcast it is about to record, beside twitch_stream_id: it is the
	// identity the restart guard above, the outage path (sameTwitchBroadcast)
	// and the end-unconfirmed mux (TwitchBroadcastOver) read, and a
	// re-initialised row kept the start of the broadcast it recorded before.
	// Only a manually added row: it alone carries twitch_stream_id, so its
	// two identities stay in step. A monitor-created row is keyed by its job
	// ID (tw_<stream id>), which TwitchBroadcastOver reads first; giving it a
	// later broadcast's start would leave the two disagreeing, and the
	// monitor records that broadcast as its own job. A row that holds a
	// capture belongs to its own broadcast, and the guard above has already
	// refused a different one.
	if job.ManuallyAdded && !holdsCapture && streamInfo.StartedAt != "" && job.StreamStartTime != streamInfo.StartedAt {
		start["stream_start_time"] = streamInfo.StartedAt
	}
	variant, outcome := sp.startTwitchVariant(variants, job, start)
	if variant == nil {
		return &StreamProcessResult{ShouldDownload: false, Error: "no suitable HLS quality found"}, nil
	}
	if outcome {
		// The row already holds an outcome — a Cancel that landed since
		// processJob read it — and Live was not written over it.
		return cancelledResult(), nil
	}
	if id, ok := start["twitch_stream_id"].(string); ok {
		job.TwitchStreamID = id
	}
	if st, ok := start["stream_start_time"].(string); ok {
		job.StreamStartTime = st
	}

	sp.logger.Info("twitch live stream ready",
		"channel", login, "quality", variant.Name,
		"resolution", fmt.Sprintf("%dx%d", variant.Width, variant.Height))

	// Start Twitch IRC chat downloader if chat recording is enabled
	var twitchChatDl *twitch.ChatDownloader
	if liveDownloadChat && sp.tw != nil {
		stagingBase := liveStagingBase
		if stagingBase == "" {
			stagingBase = "./staging"
		}
		chatStagingDir := filepath.Join(stagingBase, job.ID)
		if err := os.MkdirAll(chatStagingDir, 0o755); err == nil {
			chatPath := filepath.Join(chatStagingDir, "chat.json")
			chatCredentials := twitchChatCredentials(sp.tw.Auth)
			chatChannel := streamInfo.ChannelDisplayName
			if chatChannel == "" {
				chatChannel = login
			}
			twitchChatDl = twitch.NewChatDownloader(twitch.ChatDownloaderOptions{
				ChannelLogin:    login,
				ChannelDisplay:  streamInfo.ChannelDisplayName,
				ChannelID:       streamInfo.ChannelID,
				StreamID:        streamInfo.StreamID,
				OutputPath:      chatPath,
				StreamStartTime: streamInfo.StartedAt,
				// Method value, not a snapshot — read fresh on every IRC
				// reconnect so a rotated credential doesn't silently downgrade
				// the rest of the stream to anonymous chat capture.
				Credentials: chatCredentials,
				// And when it downgrades anyway, say so ONCE, where the
				// operator is already looking. Fires only when this job HAD
				// credentials — a cookieless install captures chat anonymously
				// by design and must never be notified about it.
				OnAuthDowngrade: twitchChatDowngradeCallback(
					sp.notifierSend, sp.twitchAuthLossReporter, job, chatChannel),
				EmoteResolver: sp.tw.Emotes,
				// Scoped to the job, as the VOD twin's: these lines carry
				// channel=<login> and no job ID of their own.
			}, newScopedLogger(sp.logger, "jobID", job.ID))
			sp.runChats.add(job.ID, twitchChatDl) // as the VOD twin's

			// "pending" until ExecuteTwitch starts it — see the VOD twin.
			sp.db.UpdateJobFields(job.ID, map[string]any{
				"chat_status": database.ChatPending,
			})
		}
	}

	return &StreamProcessResult{
		ShouldDownload:       true,
		IsVod:                false,
		TwitchStreamInfo:     streamInfo,
		TwitchVariant:        variant,
		TwitchChatDownloader: twitchChatDl,
		TwitchDownloadChat:   liveDownloadChat,
	}, nil
}

// takeLiveHint consumes a monitor-stashed TwitchStreamInfo for the given
// channel when it says that channel is live. The Twitch monitor batch-polls
// every configured channel and stashes what it fetched, so a manually added
// job waiting on a channel the monitor also watches had two GQL streams
// answering one question (sweep-2 ENGINE-18). Take-once, so a hint consumed
// here is not re-read by processTwitchLive.
//
// A non-live hint is consumed and reported rather than silently dropped: the
// producers only ever stash live info, so one arriving here means a producer
// or the API surprised us, and the sibling consumer in processTwitchLive warns
// about exactly this (sweep-2 Task 11 fix round 1, Minor 1).
func takeLiveHint(c *twitchHintCache, lg logger, login string) *twitch.TwitchStreamInfo {
	if c == nil {
		return nil
	}
	info := c.take(twitchHintKey(login))
	if info == nil {
		return nil
	}
	if !info.IsLive {
		if lg != nil {
			lg.Debug("twitch stashed hint is not live; still waiting",
				"channel", login, "streamID", info.StreamID)
		}
		return nil
	}
	return info
}

// syncTwitchJobMetadata copies the metadata a Twitch path just wrote back onto
// the in-memory job, the way the YouTube path syncs its own. processJob hands
// this struct to buildJobContext, and every embed of the capture (Download
// Starting, Quality Split, Gap Split, Finalizing, ...) reads it — so without
// the sync a channel added manually while offline announced itself
// throughout as its placeholder, "<login> — Manual Add", while the dashboard
// already showed the real title.
func syncTwitchJobMetadata(job *database.Job, updates map[string]any) {
	if v, ok := updates["title"].(string); ok {
		job.Title = v
	}
	if v, ok := updates["channel_name"].(string); ok {
		job.ChannelName = v
	}
	if v, ok := updates["thumbnail_url"].(string); ok {
		job.ThumbnailURL = v
	}
	if v, ok := updates["channel_avatar_url"].(string); ok {
		job.ChannelAvatarURL = v
	}
	if v, ok := updates["stream_start_time"].(string); ok {
		job.StreamStartTime = v
	}
	if v, ok := updates["twitch_category"].(string); ok {
		job.TwitchCategory = v
	}
	if v, ok := updates["length_seconds"].(int); ok {
		job.LengthSeconds = &v
	}
	if v, ok := updates["description"].(string); ok {
		job.Description = v
	}
}

// twitchNotFoundGiveUp is how many "this login does not exist" answers in a
// row end a manual wait (G53). yt-dlp raises "<channel> does not exist" on the
// FIRST user:null and waits only on UserNotLive (TwitchStreamIE._real_extract,
// twitch.py b77c9304e); a wait that can run for days gives Twitch a few
// minutes' grace instead — ten polls at 15-20 s each — so one odd answer, or an
// account whose page is down for a moment, does not fail an operator's add.
// The add route has already refused a login that did not resolve when it was
// added (404), so what this catches is a channel renamed, banned or deleted
// while the job waits, and a job whose add-time lookup never got an answer.
const twitchNotFoundGiveUp = 10

// twitchStreamLookup is tw.LookupStreamInfo — the single lookup that keeps
// "the login does not exist" apart from "offline" — or twitchLookupFn when a
// test set one.
func (sp *StreamProcessor) twitchStreamLookup(ctx context.Context, login string) (*twitch.TwitchStreamInfo, error) {
	if sp.twitchLookupFn != nil {
		return sp.twitchLookupFn(ctx, login)
	}
	return sp.tw.LookupStreamInfo(ctx, login)
}

// waitForTwitchLive polls a Twitch channel until it goes live or is cancelled.
// Returns (streamInfo, nil) when live, (nil, nil) when cancelled, (nil, err) on fatal error.
//
// A login Twitch answers twitchNotFoundGiveUp times in a row as not existing
// is one of those fatal errors, wrapped ErrNonActionable like the probe
// budget's: it used to read as offline (GetStreamInfo's collapse), and a typo,
// a rename or a deleted account waited at "Waiting for stream..." forever,
// polling GQL every 15-20 s. Only answers count, and any answer that resolves
// the login ends the run; a failed poll is no answer and leaves it as it was.
func (sp *StreamProcessor) waitForTwitchLive(ctx context.Context, job *database.Job, login string) (*twitch.TwitchStreamInfo, error) {
	// Conditional, as waitForLive's is: an operator's Cancel can land after
	// processJob read the row, and this write turned that Cancelled row back
	// into Upcoming, "Waiting for stream..." and all, until
	// handleCancellation wrote Cancelled again. A write it refuses changes
	// nothing: the loop's first check reads the Cancelled row and stops.
	sp.db.UpdateJobFieldsUnlessTerminal(job.ID, map[string]any{
		"status":          database.StatusUpcoming,
		"progress":        "Waiting for stream...",
		"last_recheck_at": time.Now().UTC().Format(time.RFC3339),
	})
	// Every exit clears the line, not only going live: a cancel or a give-up
	// left "Waiting for stream..." on the Cancelled row until a Retry.
	defer sp.db.UpdateJobFields(job.ID, map[string]any{"progress": ""})

	consecutiveErrors := 0
	notFound := 0 // consecutive "does not exist" answers (twitchNotFoundGiveUp)
	var lastOfflineProbe time.Time

	for {
		select {
		case <-ctx.Done():
			return nil, nil
		default:
		}

		// Check if job was cancelled by user — or deleted (see waitForLive).
		currentJob, err := sp.db.GetJob(job.ID)
		if err == nil && (currentJob == nil || currentJob.Status == database.StatusCancelled) {
			return nil, nil
		}

		// The monitor batch-polls every configured channel and stashes what it
		// fetched, so the answer to this loop's question may already be in
		// hand (sweep-2 ENGINE-18). Consumed BEFORE the sleep, not after it:
		// checking on the far side would make a job that entered the wait a
		// moment after the monitor's poll sit out a full interval — and then
		// pay the GQL round trip anyway on the iteration that finally looks.
		if hint := takeLiveHint(sp.twitchHints, sp.logger, login); hint != nil {
			sp.logger.Info("twitch channel is now live (monitor hint)", "channel", login)
			return hint, nil
		}

		// Sleep with jitter (15-20s effective)
		jitter := time.Duration(rand.Int63n(int64(twitchPollJitterMax)))
		pollTimer := time.NewTimer(twitchPollInterval + jitter)
		select {
		case <-ctx.Done():
			pollTimer.Stop()
			return nil, nil
		case <-pollTimer.C:
		}

		sp.db.UpdateJobFields(job.ID, map[string]any{
			"last_recheck_at": time.Now().UTC().Format(time.RFC3339),
		})

		// When the oracle reports offline, still probe occasionally (floor) so a
		// wrongly-offline oracle can't strand a waiting stream. Safe because
		// network-class errors no longer count (see applyProbeError), and a
		// success self-corrects the oracle via reportProbeResult.
		if sp.isOnline != nil && !sp.isOnline() {
			if time.Since(lastOfflineProbe) < offlineProbeFloor {
				sp.logger.Debug("skipping Twitch probe — device offline (within floor)", "login", login)
				continue
			}
			lastOfflineProbe = time.Now()
		}

		streamInfo, err := sp.twitchStreamLookup(ctx, login)
		if errors.Is(err, twitch.ErrChannelNotFound) {
			// An answer, not a failure: Twitch was reached and resolved no
			// such user. Fed to the oracle as the success it is, and kept off
			// the probe-error budget, which counts failures to get one.
			reportProbeResult("probe/twitch", false)
			consecutiveErrors = 0
			notFound++
			if notFound >= twitchNotFoundGiveUp {
				return nil, fmt.Errorf("%s does not exist on Twitch (%d checks in a row): %w (%w)",
					login, notFound, twitch.ErrChannelNotFound, ErrNonActionable)
			}
			if notFound == 1 {
				sp.logger.Warn("twitch says this channel does not exist (renamed, banned, or a typo); the job fails if the next checks agree",
					"channel", login, "checks", twitchNotFoundGiveUp)
			} else {
				sp.logger.Debug("twitch channel still does not exist", "channel", login, "consecutive", notFound)
			}
			continue
		}
		if err != nil {
			newCount, giveUp, report, cancelled := applyProbeError(err, consecutiveErrors)
			switch report {
			case reportFailure:
				reportProbeResult("probe/twitch", true)
			case reportSuccess:
				reportProbeResult("probe/twitch", false)
			}
			if cancelled {
				return nil, nil
			}
			counted := newCount != consecutiveErrors
			consecutiveErrors = newCount // unchanged for network-class failures
			if !counted {
				sp.logger.Debug("probe network error — not counting, still waiting", "channel", login, "err", err)
			} else {
				sp.logger.Warn("probe error (definitive)", "channel", login, "err", err, "consecutive", consecutiveErrors)
			}
			if giveUp {
				// Wrap with ErrNonActionable so worker.setJobError suppresses
				// the user notification — exhausted DEFINITIVE retries mean
				// the stream isn't coming up regardless of further probes.
				return nil, fmt.Errorf("max probe errors: %w (%w)", err, ErrNonActionable)
			}
			continue
		}
		consecutiveErrors = 0
		notFound = 0
		// Successful poll reached Twitch — feed the oracle (Layer 4).
		reportProbeResult("probe/twitch", false)

		if streamInfo != nil && streamInfo.IsLive {
			sp.logger.Info("twitch channel is now live", "channel", login)
			return streamInfo, nil
		}
	}
}

// extractTwitchLoginFromJob extracts the Twitch channel login from a job.
func extractTwitchLoginFromJob(job *database.Job) string {
	// Try URL first. clips.twitch.tv/<slug> names a clip and no channel:
	// its first path segment is the slug.
	if job.URL != "" && strings.Contains(job.URL, "twitch.tv/") && !strings.Contains(job.URL, "clips.twitch.tv/") {
		parts := strings.Split(job.URL, "twitch.tv/")
		if len(parts) >= 2 {
			login, _, _ := strings.Cut(parts[1], "/")
			login, _, _ = strings.Cut(login, "?")
			if login != "" {
				return strings.ToLower(login)
			}
		}
	}

	// Try channel name (but not placeholder "Unknown")
	if job.ChannelName != "" && job.ChannelName != "Unknown" {
		return strings.ToLower(job.ChannelName)
	}

	// Try videoID (tw_manual_{login}_{timestamp}, tw_{login}, or tw_v{vodId})
	id := job.VideoID
	if remainder, ok := strings.CutPrefix(id, "tw_manual_"); ok {
		if idx := strings.LastIndex(remainder, "_"); idx > 0 {
			return strings.ToLower(remainder[:idx])
		}
		return strings.ToLower(remainder)
	}
	if strings.HasPrefix(id, twitch.VodJobIDPrefix) {
		return "" // VOD ID, not a login
	}
	if after, ok := strings.CutPrefix(id, "tw_"); ok {
		return after
	}

	return ""
}
