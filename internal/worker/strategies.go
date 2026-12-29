package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// StrategyDeps bundles the per-strategy dependencies. Each strategy
// uses only the fields it needs (a strategy ignores irrelevant fields
// rather than rejecting nil), letting the orchestrator pass one
// shared deps struct instead of N per-strategy parameter lists.
//
// Audit reports/worker.md F49/Q9.
type StrategyDeps struct {
	// Solver answers the signatures and n challenges of the stream URLs, for
	// every strategy. It alone decides who is asked, and in which order. With
	// none, only a URL that carries neither can be resolved.
	Solver cipher.Solver

	// Players keeps the files of YouTube's players, and what was made from
	// them. A strategy needs it for one thing: to drop those of the player
	// whose URLs are refused (invalidate403Caches).
	Players *cipher.GojaResolver

	// PotProvider mints PO tokens for GVS (Google Video Server) requests.
	// All YouTube strategies use it when non-nil.
	PotProvider *bgutils.PotProvider

	// IsOnline is the connectivity check every YouTube strategy hands its
	// downloaders, so a fetch that fails during an outage waits it out
	// instead of being charged; the manifest-fetching strategies (DASH,
	// HLS) also bail out early on it during an offline blip.
	IsOnline func() bool
}

// DownloadStrategy is the unified entry-point for platform-specific
// download setup. Each implementation prepares segment downloaders,
// resolves manifest URLs, and returns a DownloadResult ready for the
// orchestrator's progress-tracking + run loop.
//
// Implementations are stateless (zero-sized adapter types) and live
// at the bottom of this file. The orchestrator selects one based on
// videoInfo shape (DASH manifest, HLS manifest, direct formats).
//
// Audit reports/worker.md F49/Q9 — was a chain of top-level functions
// with three different parameter lists; now mockable via the
// interface for table-driven tests.
type DownloadStrategy interface {
	Download(ctx context.Context, job *JobContext, info *youtube.VideoInfo, deps *StrategyDeps) (*DownloadResult, error)
	Kind() string
}

// selectDownloadStrategy picks the download strategy from the resolved stream
// shape. Pure (no I/O) so the routing rules stay unit-testable. Returns an
// error only when no strategy can handle the available formats.
func selectDownloadStrategy(isVod bool, info *youtube.VideoInfo) (DownloadStrategy, error) {
	// not_a_stream, or a VOD without a DASH manifest -> direct whole-file fetch.
	useDirectVod := isVod && (info.StreamStatus == youtube.StreamNotAStream || info.DashManifestURL == "")
	switch {
	// Post-live "manifestless DASH": a was-live stream that just ended is
	// classified StreamPostLive (and folded into isVod), but its open-ended
	// adaptive URLs are segment-addressed (&sq=N). A whole-file VodStrategy
	// GET of those returns a single moov-less fragment ("moov atom not
	// found"); the segment-addressed manifestless path — the same one the
	// live downloader uses — fetches sq=0's ftyp+moov init and terminates
	// once currentSeq passes the head harvested from X-Head-Seqnum.
	// Scoped to StreamPostLive specifically so a genuine finished StreamVOD —
	// whose adaptive URLs DO serve whole files — keeps using VodStrategy.
	// Preferred over DashStrategy even when a dashManifestUrl is present:
	// yt-dlp 8c1f07d81 migrated post-live off DASH manifests entirely
	// (post-live manifests only cover the trailing ~2h window).
	case isVod && info.StreamStatus == youtube.StreamPostLive &&
		HasManifestlessDashFormats(info.Formats):
		return ManifestlessDashStrategy, nil
	// The same path for a finished stream whatever its status, when its split
	// pool carries yt-dlp's own per-format mark of a live adaptive format,
	// targetDurationSec (_video.py:3492-3501 — upstream fetches exactly those
	// as fragments for a post_live stream, 3595-3599). The extraction calls
	// such a stream post-live itself now (finishExtraction reads upstream's
	// isPostLiveDvr), so this is the belt to that brace: a StreamVOD that
	// reaches here with live adaptive URLs and no contentLength, and no
	// video-only + audio-only pair a whole-file GET can fetch beside them
	// (hasWholeFileSplit), has nothing that GET can fetch but a fragment —
	// and on a Resume of an incomplete_tail job VodStrategy would set the
	// live capture aside before failing. A pool that does hold such a pair
	// is a stream nobody calls post-live whose processing has reached some
	// renditions, upstream's was_live: yt-dlp skips every live adaptive
	// format of it (3492-3501, the skip off without live processing) and
	// downloads the files, and so does the whole-file path (wholeFileVodPool)
	// — the 1080p file, where this arm took a 720p live adaptive split.
	// Ahead of a manifest for the post-live arm's reason.
	case isVod && hasLiveAdaptiveSplit(info.Formats) && !hasWholeFileSplit(info.Formats):
		return ManifestlessDashStrategy, nil
	// An OTF VOD with a manifest: the whole-file path cannot fetch an OTF
	// format (youtube.Format.Segmented), and yt-dlp takes those streams from
	// the DASH manifest (_video.py:3503-3507, 3726-3764). Only not_a_stream
	// reaches the whole-file path with a manifest at all — every other VOD
	// with one goes to DashStrategy below — so this is the manually added or
	// include_non_live_content upload YouTube serves on the fly. Not the
	// manifest-free path: its end detection reads X-Head-Seqnum, a live
	// header. Without a manifest the whole-file path takes what it can fetch
	// whole, and says so when that leaves a stream the job wants
	// (DownloadVod, wholeFileVodPool).
	case useDirectVod && info.DashManifestURL != "" && hasSegmentedFormats(info.Formats):
		return DashStrategy, nil
	// A VOD with an HLS master and no video-only + audio-only pair a
	// whole-file GET can fetch: the client was answered with SABR alone —
	// formats without URLs, all but the muxed 360p itag 18 — and its Safari
	// identity brought the pre-merged HLS formats instead (web_safari, and
	// web_embedded since yt-dlp c7fb478d2, #17684). yt-dlp's format sort
	// takes those over a lone 18 (quality ahead of source), so the HLS
	// strategy downloads the master's best variant rather than the whole-file
	// path its 360p file. A pool that does hold the pair keeps the whole-file
	// path, as upstream ranks such a client's HLS below equal https formats
	// ("its pre-merged m3u8 formats may have lower quality audio streams").
	case useDirectVod && info.HlsManifestURL != "" && !hasWholeFileSplit(info.Formats):
		return HlsStrategy, nil
	case useDirectVod && len(info.Formats) > 0:
		return VodStrategy, nil
	case !isVod && HasManifestlessDashFormats(info.Formats):
		// Manifest-free DASH — the PRIMARY live path since yt-dlp 8c1f07d81
		// declared live DASH manifests "no longer properly supported"
		// (2026-07): fetch each selected itag's adaptiveFormats[] URL with
		// `&sq=N` appended, discovering the live edge from the
		// X-Head-Seqnum response header instead of refetching an MPD.
		// Originally built for the yt-dlp#15274 experiment where YouTube
		// withheld dashManifestUrl from cookied clients; now routed ahead
		// of DashStrategy for every live stream that ships split
		// video+audio adaptive URLs. Preempts HLS because DASH gives
		// per-itag selection, separate audio (cleaner mux), and
		// live-from-start segment addressability that HLS can't do.
		return ManifestlessDashStrategy, nil
	case info.DashManifestURL != "":
		// Manifest-driven DASH survives as the fallback for responses whose
		// format pool lacks usable split adaptive URLs.
		return DashStrategy, nil
	case info.HlsManifestURL != "":
		return HlsStrategy, nil
	case len(info.Formats) > 0:
		// Fallback: no DASH/HLS manifest but formats exist — download directly.
		return VodStrategy, nil
	default:
		return nil, fmt.Errorf("no download strategy available")
	}
}

// hasLiveAdaptiveSplit is HasManifestlessDashFormats over the formats that
// carry targetDurationSec alone: a split video-only + audio-only pair of
// live adaptive formats, both open-ended (no contentLength), both with a URL.
func hasLiveAdaptiveSplit(formats []youtube.Format) bool {
	live := make([]youtube.Format, 0, len(formats))
	for _, f := range formats {
		if f.TargetDurationSec > 0 {
			live = append(live, f)
		}
	}
	return HasManifestlessDashFormats(live)
}

// hasWholeFileSplit reports whether formats holds a video-only and an
// audio-only format a whole-file GET can fetch (not youtube.Format.Segmented,
// the whole-file pool's own test), both with a URL: the split pair the
// whole-file path downloads. A muxed itag 18 is no video half
// (youtube.Format.IsVideoOnly), so a pool whose only video file is the
// progressive one counts as having none, and its live adaptive split goes
// to the manifest-free path. That much goes beyond upstream on purpose:
// yt-dlp's was_live would merge the 360p 18 with an audio file there, but a
// stream whose every video-only rendition is live adaptive is one in its
// post-live window that no response happened to call post-live.
func hasWholeFileSplit(formats []youtube.Format) bool {
	var video, audio bool
	for i := range formats {
		f := &formats[i]
		if f.URL == "" || f.Segmented() {
			continue
		}
		if f.IsAudio() {
			audio = true
		} else if f.IsVideoOnly() {
			video = true
		}
	}
	return video && audio
}

// hasSegmentedFormats reports whether formats holds a fetchable format a
// whole-file GET cannot serve (youtube.Format.Segmented).
func hasSegmentedFormats(formats []youtube.Format) bool {
	for i := range formats {
		if formats[i].URL != "" && formats[i].Segmented() {
			return true
		}
	}
	return false
}

// vodStrategyT / dashStrategyT / hlsStrategyT — stateless adapters
// that delegate to the existing Download* functions. Kept stateless
// (zero-size) so the package-level singletons below cost nothing at
// runtime.
type vodStrategyT struct{}
type dashStrategyT struct{}
type manifestlessDashStrategyT struct{}
type hlsStrategyT struct{}

func (vodStrategyT) Kind() string              { return "vod" }
func (dashStrategyT) Kind() string             { return "dash" }
func (manifestlessDashStrategyT) Kind() string { return "manifestless_dash" }
func (hlsStrategyT) Kind() string              { return "hls" }

func (vodStrategyT) Download(ctx context.Context, job *JobContext, info *youtube.VideoInfo, deps *StrategyDeps) (*DownloadResult, error) {
	return DownloadVod(ctx, job, info, deps.Solver, deps.PotProvider, deps.IsOnline)
}

func (dashStrategyT) Download(ctx context.Context, job *JobContext, info *youtube.VideoInfo, deps *StrategyDeps) (*DownloadResult, error) {
	return DownloadDash(ctx, job, info, deps.Solver, deps.Players, deps.PotProvider, deps.IsOnline)
}

func (manifestlessDashStrategyT) Download(ctx context.Context, job *JobContext, info *youtube.VideoInfo, deps *StrategyDeps) (*DownloadResult, error) {
	return DownloadManifestlessDash(ctx, job, info, deps.Solver, deps.Players, deps.PotProvider, deps.IsOnline)
}

func (hlsStrategyT) Download(ctx context.Context, job *JobContext, info *youtube.VideoInfo, deps *StrategyDeps) (*DownloadResult, error) {
	return DownloadHls(ctx, job, info, deps.Solver, deps.Players, deps.PotProvider, deps.IsOnline)
}

// VodStrategy / DashStrategy / ManifestlessDashStrategy / HlsStrategy
// are the package-level singletons used by the orchestrator's
// strategy-selection switch. Tests can substitute their own
// DownloadStrategy implementations.
var (
	VodStrategy              DownloadStrategy = vodStrategyT{}
	DashStrategy             DownloadStrategy = dashStrategyT{}
	ManifestlessDashStrategy DownloadStrategy = manifestlessDashStrategyT{}
	HlsStrategy              DownloadStrategy = hlsStrategyT{}
)

// DownloadResult contains the result of a download strategy.
type DownloadResult struct {
	VideoDownloader *engine.SegmentDownloader
	AudioDownloader *engine.SegmentDownloader
	VideoPath       string
	AudioPath       string
	HasVideo        bool
	HasAudio        bool
	VideoFormat     *youtube.Format
	AudioFormat     *youtube.Format
	IsHls           bool // true if HLS strategy was used
	// ChatPath is the staged chat JSON belonging to this capture span
	// (Twitch per-part chat — set when the chat file was rolled at the
	// part boundary). muxSegment copies it next to the part's video and
	// records it on the segment row. Empty for platforms/jobs whose chat
	// is one file handled at finalize (YouTube, legacy staging layouts).
	ChatPath string
	// Stream dimensions (populated by all strategies for quality monitoring)
	VideoWidth  int
	VideoHeight int
	VideoFps    int
	// VideoItag / AudioItag name the renditions a DASH or manifest-free DASH
	// capture writes (0 when unknown — HLS variants carry no itag). A
	// refresh that would continue the same files must keep them: the
	// engine's append path is codec-blind, and two itags can share a
	// width/height/fps tuple (avc1 299 and vp9 303 are both 1080p60), so the
	// dimensions alone cannot rule out new-codec fragments under the old init
	// segment (streamIdentityChanged).
	VideoItag int
	AudioItag int
	// SegmentDurationSec is the live stream's advertised per-segment
	// duration where no VideoFormat/AudioFormat carries it (0 when unknown):
	// the live HLS path, whose variants map to no player-response format, sets
	// it from the extraction's adaptive formats (advertisedSegmentDuration) —
	// every format of one live broadcast shares the cadence its sequence
	// numbers count in. The finalize's join point (joinOffsetSeconds, owner
	// decision CJ-3) multiplies an MPEG-TS capture's first sequence by it.
	SegmentDurationSec int
	// AdvertisedAudio is set by the HLS strategy when the master advertised
	// sound for what it records: the picked variant's CODECS names an audio
	// codec, or an audio rendition is recorded beside it (audio.ts). The
	// finalize's missing-audio guard reads it, and the staging record it is
	// kept in (noteAdvertisedAudio) for a finalize that has no result.
	AdvertisedAudio bool
	// LiveEdgeReason is set by the setup fallbacks that put a live capture's
	// first setup on the live HLS playlist instead of from the start, saying
	// why (owner decision PR-R2): setupMarathonOr's age arm and
	// setupOrFallback's DRM, missing_pot and no-JS arms — the DRM arm also
	// for a post-live stream, whose HLS holds only the last ~2 h
	// (drmLiveEdgeReason). ExecuteWithChat records it on the row and
	// notifies on every fall (recordLiveEdgeStart, owner decision PE-4), for
	// the job's first part only.
	// Empty for every capture that records from the start. A live stream
	// whose extraction offers no from-start format at all is put on HLS by
	// selectDownloadStrategy, not by a setup fallback, and is not marked:
	// the plan (PR-R2) names only the setup fallbacks.
	LiveEdgeReason string
}

// liveLinkOver reports whether the link that d has, and that YouTube has just
// refused, has merely come to its end (refusedAtExpiry). Whoever answers a refusal
// in a live capture asks this first. A recording of many hours gets there about
// every six, and its link is renewed then like any refused one. But nothing else
// is stale: the finished tokens, what they were made from and the player are as
// good as before, for this recording and for all others. So is the visitor
// session, and the renewal needs that one: a link from another session does not go
// with the token that the download has (renewGvsCredentials).
//
// A link that does not say when it expires counts as refused. YouTube's live links
// all say it, so nothing is known about such a one, and the two mistakes differ: an
// end that is reported costs every other job a new token, while a refused token
// that is not reported would go into one new link after the other.
//
// A link that says it can be judged wrongly too, if its token is refused in its
// last half hour. That happens once: the new link gets the same token, but it has
// hours left, so its refusal is reported.
func liveLinkOver(job *JobContext, d *engine.SegmentDownloader, tag string) bool {
	link, now := d.BaseURL(), time.Now()
	over, _ := refusedAtExpiry(link, now)
	if over {
		exp, _ := formatURLExpiry(link)
		job.Logger.Info("[POT] "+tag+": the link has come to its end — it is renewed, and everything else stays",
			"jobID", job.Job.ID, "expiresIn", exp.Sub(now).Round(time.Second).String())
	}
	return over
}

// invalidate403Caches clears cipher solver state, POT caches, and visitor data
// after a 403 burst. Cipher rotation and POT expiry both surface as 403 from
// segment fetches; without distinguishing signal, invalidate everything that
// could be stale and let the next manifest refresh repopulate. Only the end of a
// link can be told apart, and then nothing here is stale: callers ask liveLinkOver
// first.
//
// The POT half is the report of the refused link
// (bgutils.PotProvider.LinkRefused): no finished token stays, and what the last
// ones were made from is used up, so a mint that begins afterwards starts from
// scratch.
//
// Order matters: POT caches wipe BEFORE visitor data invalidation. A
// concurrent goroutine that observed empty visitor data after invalidation
// would otherwise fetch a fresh watch page, install fresh visitor data, and
// mint a POT bound to that new value — which the report would then wipe.
// Empty cache → fresh visitor data → fresh mint is the cheaper sequence.
//
// `tag` is a short label included in the log line for triage (e.g. "DASH
// video", "DASH audio", "HLS").
func invalidate403Caches(job *JobContext, playerURL string, players *cipher.GojaResolver, potProvider *bgutils.PotProvider, tag string) {
	job.Logger.Warn("[Cipher] "+tag+" 403 signal — invalidating solver and POT", "jobID", job.Job.ID, "playerURL", playerURL)
	// A job that has no player URL compiled no solver to drop; "" names
	// none, and InvalidateSolver would only hash it into a key nothing holds
	// (and warn that "" is no player URL). The POT and visitor-data halves
	// below apply with or without a player.
	if players != nil && playerURL != "" {
		players.InvalidateSolver(playerURL)
	}
	if potProvider != nil {
		potProvider.LinkRefused()
	}
	if job.YT != nil {
		job.YT.InvalidateVisitorData()
	}
}

// reportRefusedLink tells the token provider that YouTube refused a link of this
// job, so that no finished token stays (bgutils.PotProvider.LinkRefused): one of
// them is in that link, and the next setup would take it again, for hours if
// nobody else reports one. what says which link it was. This is for the refusals
// that no 403 hook answers: those that end a run of downloads
// (renewRefusedLink), and those of a setup's own master playlist or manifest.
func reportRefusedLink(job *JobContext, potProvider *bgutils.PotProvider, what string) {
	if potProvider == nil {
		return
	}
	job.Logger.Warn("[POT] YouTube refused "+what+" — no token made before now is handed out again", "jobID", job.Job.ID)
	potProvider.LinkRefused()
}

// gvsTokenMinter is the slice of *bgutils.PotProvider that the credential
// refreshes need: to mint a fresh GVS token, and to report the refused link that
// they answer (the whole-file refresh; the live one does so through
// invalidate403Caches). Declared here (consumer side) so that they are testable
// without a token maker; *bgutils.PotProvider satisfies it implicitly.
//
// invalidate403Caches deliberately keeps taking the concrete
// *bgutils.PotProvider rather than this interface: widening it would let a
// caller's typed-nil *bgutils.PotProvider (PotProvider disabled — every
// existing 403 call site nil-checks it, so this is a real, live case, not
// hypothetical) box into a NON-nil gvsTokenMinter value. Its own
// `if potProvider != nil` guard would then read true and dereference a nil
// receiver. refreshGvsCredentials bridges the two via asPotProvider /
// minterUsable below instead of touching invalidate403Caches's signature.
type gvsTokenMinter interface {
	GeneratePoTokenString(ctx context.Context, contentBinding string, bypassCache bool) (string, error)
	LinkRefused()
}

// credentialRefreshTimeout is the CEILING refreshGvsCredentials' entire
// round trip (player-response re-fetch + cipher URL re-resolve + GVS token
// re-mint) is bounded by. The engine calls OnCredentialRefresh
// SYNCHRONOUSLY on the download-loop goroutine and does NOT reset
// lastSegTime around it (internal/engine/downloader.go refreshCredentials)
// — an unbounded refresh would silently spend the operator's MaxTimeout
// stall budget on network calls instead of segment retries, defeating the
// recovery it exists to provide.
//
// 45s sits comfortably above a normal mint: a refused link has the token made
// from scratch (YouTube's homepage, a BotGuard run, the integrity token), which
// takes about a second on a PC and about 5s on a board ten times slower. It
// costs at most 7.5% of config.MaximumTimeout's 600s default.
//
// This ceiling is clamped per-job by credentialRefreshTimeoutFor against
// job.Config.MaximumTimeout, specifically so a job running near the 30s
// validated floor can't have one refresh attempt consume its ENTIRE stall
// budget — see that function's doc for why a flat 45s was unsafe there
// (behindHeadTailPending would read false right as working credentials
// arrived, and the very next 403 would force-finalize the recording).
const credentialRefreshTimeout = 45 * time.Second

// credentialRefreshTimeoutFor clamps credentialRefreshTimeout to at most
// MaxTimeout/3, keyed off job.Config.MaximumTimeout (the same value that
// seeds engine.DownloaderOptions.MaxTimeout for this job).
//
// At the operator-configured floor (config.MaximumTimeout validated to a
// 30s minimum), a flat 45s ceiling would let one refresh attempt consume
// the WHOLE stall budget by itself — worse, since the engine doesn't reset
// lastSegTime around the callback, behindHeadTailPending's
// `lastSegTime.Since() < MaxTimeout` check would read false the moment the
// refresh returns, so a subsequent 403 force-finalizes the recording at
// the exact instant working credentials arrived. MaxTimeout/3 leaves at
// least two more retry cycles' worth of budget after a refresh lands,
// whatever MaxTimeout is configured to. A missing/zero Config leaves the
// flat ceiling in place (tests that don't wire JobConfig get the documented
// 45s default rather than a divide-by-zero-shaped clamp to 0).
//
// A fresh player response's pre-roll ad (waitForFreshPlayback) is not always
// waited out inside this bound. The segmented refresh, refreshGvsCredentials,
// keeps it inside: the stall budget above is exactly what a long wait would
// eat, and only a stream YouTube processed into a VOD mid-download can meet
// one there — a live or post-live response never waits. The whole-file
// refresh, refreshVodURL, waits its ad out on the job's context instead: that
// path has no stall budget (the engine calls it inline, between one refused
// request and its retry, with no cooldown and no segment clock running), and
// this bound is the mint's and the cascade's — 10 s at the 30 s floor,
// shorter than an unskippable ad, and a cold mint plus the cascade can spend
// most of the 45 s ceiling before the ad's turn comes.
func credentialRefreshTimeoutFor(cfg *JobConfig) time.Duration {
	if cfg == nil || cfg.MaximumTimeout <= 0 {
		return credentialRefreshTimeout
	}
	if third := time.Duration(cfg.MaximumTimeout) * time.Second / 3; third < credentialRefreshTimeout {
		return third
	}
	return credentialRefreshTimeout
}

// asPotProvider extracts the concrete *bgutils.PotProvider from a
// gvsTokenMinter for invalidate403Caches, which takes the concrete type
// (gvsTokenMinter's comment says why). Returns nil for a test fake (or any
// other non-PotProvider implementation) and for a genuinely nil
// *bgutils.PotProvider — both read as "nothing to invalidate", which is
// exactly what invalidate403Caches's own nil check already expects.
func asPotProvider(m gvsTokenMinter) *bgutils.PotProvider {
	concrete, _ := m.(*bgutils.PotProvider)
	return concrete
}

// minterUsable reports whether m is safe to call GeneratePoTokenString on.
// A plain `m != nil` is not enough: a caller holding a nil
// *bgutils.PotProvider (PotProvider disabled) passes it here as a NON-nil
// gvsTokenMinter interface value wrapping a nil pointer — Go's classic
// typed-nil footgun — and `m != nil` would read true right before the call
// dereferences a nil receiver.
func minterUsable(m gvsTokenMinter) bool {
	if m == nil {
		return false
	}
	if concrete, ok := m.(*bgutils.PotProvider); ok {
		return concrete != nil
	}
	return true
}

// refreshGvsCredentials produces a fresh URL + PO token for a live segment
// downloader whose current credentials started earning 403s below the live
// head. It is the in-process equivalent of cancelling and resuming a job,
// which is what operators had to do manually before this existed.
//
// Both upstreams recover the same way — yt-dlp's url_feed and moonarchive's
// "stream access expired? retrieve a fresh manifest" both go back to the
// player response rather than refreshing the URL alone, because the URL's
// own expiry/session parameters (`expire`, `ei`, …) come from the player
// response, not from cipher decryption — re-resolving a cached, already-
// expired Format through a freshly invalidated cipher solver still
// reproduces the SAME expired URL byte-for-byte. So this function re-fetches
// the player response (job.YT.GetVideoInfo — the same call the job-start and
// quality-recovery paths use to obtain VideoInfo) and resolves the chosen
// itag from ITS formats, falling back to the caller's cached
// videoInfo.Formats/PlayerURL only if that fetch fails. GetVideoInfo itself
// does not decrypt sig/n — parsing leaves Format.URL raw — so
// resolveFormatURLByItag still runs cipher resolution afterward exactly as
// before, just against fresh formats instead of stale ones.
//
// The whole call (mint + re-fetch + resolve) is bounded by a per-job
// timeout derived from ctx — see credentialRefreshTimeoutFor. The mint runs
// FIRST, against that full remaining budget, and the URL half (re-fetch +
// resolve) spends whatever is left on the SAME shared deadline. This order
// is deliberate, not incidental: credentialRefreshTimeoutFor's clamp can
// take the whole budget as low as ~1/3 of a 30s-floor MaxTimeout (10s), and
// a mint from scratch needs about half of that on a slow board. If the player-
// response re-fetch ran first on a tight budget, a slow-but-honest fetch
// could exhaust the whole window and hand GeneratePoTokenString an
// already-expired context, killing the re-mint — which is the half this
// entire recovery path exists for; a stale URL still fetches the same
// (still-valid-until-expiry) bytes, but the stale token is the exact
// credential that just earned the 403. Minting first guarantees it gets a
// full shot at the budget regardless of how slow the URL half turns out to
// be; the URL half degrading to "" under a starved remainder is the
// acceptable half to lose, matching the manual cancel-and-resume workaround
// this callback replaces — a fresh mint alone is a genuine (if partial)
// recovery, a fresh URL alone with a stale token is not.
//
// binding is the GVS content binding to mint under, resolved ONCE by the
// caller (gvsBinding, at strategy setup) rather than recomputed here. The
// current binding source (VideoInfo.GvsBinding, stamped at extraction) is
// immune to cache invalidation, but the pass-the-stable-value contract
// stays: invalidate403Caches clears job.YT's visitor data mid-refresh, and
// any future binding source that reads live session state would silently
// drift between refreshes — or between the two downloaders sharing job.YT —
// if it were recomputed per call. One resolution at setup keeps every mint,
// across both downloaders and every retry, under the one binding scheme the
// job started with.
//
// The URL half (re-fetch + resolve) only runs when a cipher solver is
// actually wired — mirroring OnCipherFailure's install guard. Without one it
// skips the GetVideoInfo call and the Warn every attempt would otherwise pay
// for a resolve that would mostly fail; the token half still runs
// unconditionally. It is NOT gated on the job's original PlayerURL any
// more, and the player it resolves with is the fresh response's whenever
// that names one: the gate on the original used to mean a job whose
// extraction started without a player URL (its watch page failed) never
// picked one up on any refresh, even once a later watch page succeeded
// (audit G2). With no player URL from either, resolution still succeeds for
// a URL that needs none (cipher's needsNoPlayer) and fails, as before, for
// one that does.
//
// Nor is a fresh URL installed on a stream that carries a token when the
// re-extraction ran under another visitor session than the one the token is
// bound to (the binding guard below, audit G51): the token alone is.
//
// A URL from a fresh player response is not installed before that
// response's pre-roll ad is over (waitForFreshPlayback, yt-dlp's
// available_at), and the wait runs within refreshCtx — see
// credentialRefreshTimeoutFor for why this refresh's wait is bounded and the
// whole-file one's is not. An ad that outlasts what is left of the budget
// keeps the current URL, the token half standing.
//
// Never returns an error: a failed refresh yields empty strings, the engine
// keeps its existing credentials, and the download fails the same way it
// would have without this callback.
//
// This is for a link that was refused before its end. At its end a link is
// renewed as it would have been shortly before (renewGvsCredentials with
// recovering false; liveLinkOver decides).
func refreshGvsCredentials(
	ctx context.Context,
	job *JobContext,
	videoInfo *youtube.VideoInfo,
	itag int,
	solver cipher.Solver,
	players *cipher.GojaResolver,
	potProvider gvsTokenMinter,
	binding string,
	tag string,
) (baseURL string, poToken string) {
	return renewGvsCredentials(ctx, job, videoInfo, itag, solver, players, potProvider, binding, tag, true)
}

// renewGvsCredentials is refreshGvsCredentials, and the live downloaders'
// proactive renewal before their URL expires (liveURLRenewal, audit G48) when
// recovering is false, or the same renewal come late, when the URL was refused
// at its end (liveLinkOver). A renewal recovers from nothing — no segment was
// refused, or only for the URL's age — so it skips invalidate403Caches: it has
// no refused link to report, and the shared cipher solver, the POT caches and
// the session's visitor data are all still good. Dropping them would cost a
// player-JS recompile for the sibling downloader for nothing (the cost the
// verifier of yt-live-5 named), and, for a token bound to the visitor session,
// hand the re-extraction a session of its own, whose URL the binding guard below
// then refuses to install — leaving the renewal a token alone and the URL to
// expire after all. The token is still re-minted fresh (bypassCache), as yt-dlp
// mints each re-extraction's own.
func renewGvsCredentials(
	ctx context.Context,
	job *JobContext,
	videoInfo *youtube.VideoInfo,
	itag int,
	solver cipher.Solver,
	players *cipher.GojaResolver,
	potProvider gvsTokenMinter,
	binding string,
	tag string,
	recovering bool,
) (baseURL string, poToken string) {
	var cfg *JobConfig
	if job != nil {
		cfg = job.Config
	}
	refreshCtx, cancel := context.WithTimeout(ctx, credentialRefreshTimeoutFor(cfg))
	defer cancel()

	if recovering {
		invalidate403Caches(job, formatByItag(videoInfo.Formats, itag).SolverPlayerURL(videoInfo.PlayerURL), players, asPotProvider(potProvider), tag)
	}

	// Mint FIRST — before the URL half spends any of the shared refreshCtx
	// deadline. See the doc comment above for why: the clamp can leave as
	// little as ~10s, a mint from scratch can need half of that, and the token
	// is the credential that actually went stale.
	//
	// While no script worker can be started, the mint does not wait for one
	// here: refreshCtx has less than a minute left, so the mint fails at once
	// (jshost.MayWait) and the URL half below has the whole budget.
	//
	// Gated by the refreshed stream's own client, read from the same setup
	// format the strategy chose (formatSourceByItag), by the rule every
	// strategy uses (youtube.GvsTokenRequired): a tv, web_embedded, visionos
	// or android_vr stream was left bare at setup and must stay bare here, or
	// its first 403 would put a token on exactly the URL the setup gate kept
	// clean. The URL half below still runs for it.
	//
	// bypassCache=true on the re-mint: a renewal must not get back the token
	// that it replaces, which is still held when no link was refused, nor may
	// a recovery join an ordinary mint that began before its refusal.
	streamSource := formatSourceByItag(videoInfo.Formats, itag)
	if minterUsable(potProvider) {
		if !youtube.GvsTokenRequired(streamSource) {
			logGvsTokenSkipped(job, streamSource, "tag", tag)
		} else if token, err := potProvider.GeneratePoTokenString(refreshCtx, binding, true); err != nil {
			job.Logger.Warn("[POT] credential refresh: re-mint failed",
				"jobID", job.Job.ID, "tag", tag, "err", err)
		} else {
			poToken = token
		}
	}

	if solver != nil {
		formats := videoInfo.Formats
		playerURL := videoInfo.PlayerURL
		waitInfo := videoInfo
		// freshVisitorBinding is the re-extraction's own GVS binding when it is
		// a visitor-data one, "" otherwise — see the binding guard below.
		freshVisitorBinding := ""
		if job.YT != nil {
			fresh, err := refreshVideoInfo(job.YT, refreshCtx, job.Job.VideoID)
			if err != nil {
				job.Logger.Warn("[POT] credential refresh: player response re-fetch failed; resolving against cached formats",
					"jobID", job.Job.ID, "tag", tag, "err", err)
			} else if fresh != nil {
				formats = fresh.Formats
				waitInfo = fresh
				if fresh.PlayerURL != "" {
					playerURL = fresh.PlayerURL
				}
				if fresh.GvsBindingKind == youtube.BindingVisitorData {
					freshVisitorBinding = fresh.GvsBinding
				}
			}
			// Interruption spec Tier 1 evidence: this re-fetch runs on every
			// 403 recovery attempt (OnCredentialRefresh), a ~20-30s cadence
			// under a stall — success or formats-empty, either way the
			// signal should observe it so a fresh signature stays trusted
			// across the whole interruption, not just the moment it started.
			// AUTHENTICATED fetch — dead cookies mid-stream can produce the
			// same shape as a healthy auth-walled stream; observe() itself
			// guards against arming on that (I4 fix).
			job.Interruption.observe(fresh)
		}
		if formatBecameWholeFile(formats, itag) {
			// The itag that was segmented (OTF/live, no contentLength) at
			// strategy setup has since resolved to a complete-file format —
			// YouTube finished VOD processing mid-job, which happens exactly
			// during the post-live tail where behind-head 403 bursts (and
			// this refresh) occur. SetBaseURL would install it and
			// buildSegmentURL would append &sq=N to a byte-range URL:
			// YouTube ignores &sq on a whole-file URL and returns the ENTIRE
			// file for every sequence number — the disk-filling runaway
			// HasManifestlessDashFormats' doc comment describes (it guards
			// the same discriminator at strategy-selection time; this is the
			// same check applied mid-download, after the itag was already
			// chosen). OnCipherFailure cannot hit this because it resolves
			// against the cached live formats, never a fresh player-response
			// fetch. Skip the URL install; the token half above still ran.
			job.Logger.Warn("[POT] credential refresh: itag now resolves to a whole-file format (VOD processing finished mid-job) — skipping URL install to avoid feeding a non-segmented URL to the &sq loop",
				"jobID", job.Job.ID, "tag", tag, "itag", itag)
		} else if fresh, err := resolveFormatURLByItag(refreshCtx, formats, itag, solver, playerURL, job.Logger); err != nil {
			job.Logger.Warn("[POT] credential refresh: URL re-resolve failed",
				"jobID", job.Job.ID, "tag", tag, "err", err)
		} else if freshSource := formatSourceByItag(formats, itag); tokenClassChanged(streamSource, freshSource) {
			// The re-fetch ran the full cascade, and the itag's dedup winner
			// changed since setup to a client whose GVS token requirement
			// differs — the token half above followed the SETUP client, so
			// installing this URL would break the (URL, token) pair. Keep
			// the current URL, the same way the whole-file guard above does.
			reason := "fresh client requires the GVS token, setup client does not"
			if youtube.GvsTokenRequired(streamSource) {
				reason = "setup client requires the GVS token, fresh client does not"
			}
			job.Logger.Warn("[POT] credential refresh: itag now served by a client of a different token class — keeping the current URL",
				"jobID", job.Job.ID, "tag", tag, "itag", itag, "setupSource", streamSource, "freshSource", freshSource, "reason", reason)
		} else if youtube.GvsTokenRequired(streamSource) && freshVisitorBinding != "" && freshVisitorBinding != binding {
			// The binding guard (audit G51). A token rides this stream, and it
			// is minted under the setup binding; the re-extraction ran under a
			// visitor session of its own — invalidate403Caches dropped the
			// cached visitor data above, and a watch page hands out a fresh one
			// — so its URL and the token would disagree on the session.
			// yt-dlp never pairs them: each extraction, a live-from-start
			// refetch included, mints its tokens under its own visitor_data
			// (_video.py:3084-3096, 1953-1960). Keep the current URL, whose
			// session the token matches, and install the token alone, as the
			// token-class guard above does. Only a fresh visitor-data binding
			// is read: the video-ID experiment's and a datasync ID are the
			// same on every extraction of the job. A stall refresh rebuilds the
			// downloaders under the fresh extraction's own binding
			// (refreshDownload → gvsBinding), so the URL is renewed there.
			job.Logger.Warn("[POT] credential refresh: the re-extraction's visitor session is not the one the token is bound to — keeping the current URL",
				"jobID", job.Job.ID, "tag", tag, "itag", itag)
		} else if waitForFreshPlayback(refreshCtx, job, waitInfo, formatByItag(formats, itag), tag) {
			// The fresh response's pre-roll ad is waited out first, within
			// refreshCtx (see the doc above); one that outlasts it leaves the
			// URL uninstalled, the token half standing.
			baseURL = fresh
		}
	}

	summary := []any{"jobID", job.Job.ID, "tag", tag, "newURL", baseURL != "", "newToken", poToken != ""}
	if poToken != "" {
		// poToken is set only by the bypassing re-mint above, under binding.
		summary = append(summary, "itBytes", itBytesAttr(poToken, binding))
	}
	job.Logger.Info("[POT] credential refresh", summary...)
	return baseURL, poToken
}

// formatBecameWholeFile reports whether the format matching itag in formats
// now carries a non-empty ContentLength — the same discriminator
// HasManifestlessDashFormats (strategy_youtube_manifestless_dash.go) uses at
// strategy-selection time to identify a complete-file format that is served
// by byte-range and never &sq=N-addressable. A live itag can cross that
// boundary mid-job: YouTube can finish VOD processing while a post-live tail
// is still downloading, at which point the same itag's OTF/live entry is
// replaced by a whole-file one. Returns false (safe to resolve) when the
// itag isn't present in formats at all; resolveFormatURLByItag's own
// not-found error handles that case.
func formatBecameWholeFile(formats []youtube.Format, itag int) bool {
	for i := range formats {
		if formats[i].Itag == itag {
			return formats[i].ContentLength != ""
		}
	}
	return false
}

// gvsBinding returns the content binding a GVS mint must use for this job,
// plus the label the provenance log reports. The value is resolved once
// during extraction (youtube.GvsContentBinding, mirroring yt-dlp's
// get_webpo_content_binding — experiment flag → videoID, authenticated →
// datasyncID, otherwise visitorData) and carried on VideoInfo, so every
// strategy asks the same question and gets the same answer.
//
// ACTIVE since 2026-08-16 — yt-dlp's rule is the golden standard. The
// interim visitorData-always policy (poTokenBinding, removed; see 10c2efd
// and git history) existed because the rule's first live trial stalled, but
// that stall reproduced on baseline and traced to the ANDROID_VR client
// ranking (e9d1388), exonerating the binding. visitorData-always survived
// only while YouTube wasn't enforcing bindings on GVS: the
// html5_generate_content_po_token experiment (verified ON, 2026-08-15) is
// exactly how enforcement rolls out, and authenticated sessions upstream
// bind datasyncID, which visitorData-always never did.
//
// The videoID fallback covers VideoInfo values that never passed through a
// watch-page fetch (probe-only paths); it matches what the experiment branch
// would have chosen and is never empty.
func gvsBinding(job *JobContext, videoInfo *youtube.VideoInfo) (value, kind string) {
	if videoInfo != nil && videoInfo.GvsBinding != "" {
		return videoInfo.GvsBinding, videoInfo.GvsBindingKind
	}
	return job.Job.VideoID, youtube.BindingVideoID
}

// mintGvsPoToken is every strategy's first GVS PO token mint (VOD, DASH, HLS,
// manifestless), behind a package var so the strategy tests can swap in a
// fake without a real *bgutils.PotProvider. Production never writes it. The
// 403-recovery re-mints (refreshGvsCredentials, and the whole-file
// refreshVodURL through vodRefreshMinter) go through the gvsTokenMinter
// interface and are not routed here; they are gated by the same
// youtube.GvsTokenRequired policy as every other mint, save the VOD
// refresh's token fallback, which mints for a token-free stream only once a
// refusal long before its URL's expiry says it needs one.
var mintGvsPoToken = func(ctx context.Context, p *bgutils.PotProvider, binding string) (string, error) {
	return p.GeneratePoTokenString(ctx, binding, false)
}

// errGuessedGvsBinding is the missing_pot cause when the job's GVS content
// binding is a guess (youtube.VideoInfo.GvsBindingGuessed): signed in, and no
// datasync ID on the page, the video-ID experiment on or off. yt-dlp mints
// nothing there; a strategy counts it as a token it does not have (owner
// decision D12) and mints under the guess only for a stream whose token is
// mandatory and that has no token-free copy to take instead.
var errGuessedGvsBinding = errors.New("the GVS content binding is a guess — signed in, but the page stated no datasync ID")

// errMissingPot marks a strategy setup that failed because a stream it would
// record needs a GVS PO token (youtube.GvsTokenMandatory) that could not be
// minted, and no token-free copy of it was left to record instead —
// upstream's missing_pot skip, which it reports and passes over
// (_video.py:3440-3442, 3746-3749). missingPotFallback reads it.
var errMissingPot = errors.New("missing_pot")

// strategyGvsToken is a strategy's first GVS mint (mintGvsPoToken) under
// binding, and the cause of a missing token: the mint's error, an empty
// token (errEmptyGvsToken), or — unless guessOK — a guessed binding
// (errGuessedGvsBinding), for which nothing is minted at all. guessOK is the
// one exit D12 leaves: a stream whose token is mandatory and that has no
// token-free copy rides a token minted under the guess.
func strategyGvsToken(ctx context.Context, p *bgutils.PotProvider, videoInfo *youtube.VideoInfo, binding string, guessOK bool) (string, error) {
	if !guessOK && videoInfo != nil && videoInfo.GvsBindingGuessed {
		return "", errGuessedGvsBinding
	}
	tok, err := mintGvsPoToken(ctx, p, binding)
	if err == nil && tok == "" {
		err = errEmptyGvsToken
	}
	if err != nil {
		return "", err
	}
	return tok, nil
}

// missingPotFallback returns the strategy a failed setup falls to, or nil:
// HlsStrategy for a live capture whose manifest-free or DASH-manifest setup
// failed for want of a GVS token (errMissingPot) when the extraction carries
// an HLS manifest. The web family's HLS policy is recommended, not required
// (_base.py:85-88): upstream records that HLS bare when no token can be had,
// and so does DownloadHls — the visionos and tv masters need none at all. So
// a capture that yt-dlp would record from HLS is recorded from HLS — from
// the oldest segment the playlist's window holds, as any HLS capture records
// — instead of failing; a VOD or post-live setup has no live HLS to fall to,
// and falls to its other formats instead (vodMissingPotFallback). The
// strategy is read by its kind, as setupOrFallback's challenge arm reads it. Only the first setup falls back
// (setupWithFallback, ExecuteWithChat's one fallback site, which sets an
// earlier capture of the other shape aside first): a mid-stream refresh
// (refreshDownload) keeps the strategy the capture runs on, and a refresh
// that cannot set it up fails as a refresh.
func missingPotFallback(strategy DownloadStrategy, info *youtube.VideoInfo, err error) DownloadStrategy {
	if !errors.Is(err, errMissingPot) || info == nil || info.StreamStatus != youtube.StreamLive || info.HlsManifestURL == "" {
		return nil
	}
	if k := strategy.Kind(); k != ManifestlessDashStrategy.Kind() && k != DashStrategy.Kind() {
		return nil
	}
	return HlsStrategy
}

// vodMissingPotFallback is missingPotFallback's sibling for a stream that is
// not live (owner decision, wave FC): the strategy a VOD or post-live
// DASH-manifest setup that failed for want of a GVS token (errMissingPot —
// the manifest's token is mandatory and none could be minted, its skip in
// DownloadDash) falls to, or nil. yt-dlp skips only the manifest
// (_video.py:3746-3749, yt-dlp 5b57b72c1, #13640) and keeps every other
// format the responses listed, so a stream it would download from those is
// downloaded from them here too:
//
//   - a post-live stream whose pool holds a manifest-free split
//     (HasManifestlessDashFormats) records it from the start on the
//     manifest-free path (ManifestlessDashStrategy). selectDownloadStrategy
//     already takes that path for such a stream ahead of any manifest, so
//     no caller today reaches this arm with one; it is the decision's
//     post-live route, kept for any future caller that hands such a stream
//     to DashStrategy rather than left to the whole-file arm below, which
//     cannot fetch a live adaptive fragment;
//   - otherwise a stream whose pool holds a format a whole-file GET can
//     fetch (wholeFileVodPool) takes the whole-file path (VodStrategy). A
//     post-live stream with no manifest-free split lands here too: the
//     files upstream lists for it are the ones it would download
//     (_video.py:3492-3501 skips only the live adaptive formats), and
//     wholeFileVodPool admits only those.
//
// Each runs its own missing_pot degrade — the token-free copies, the
// cookieless re-extract, D12's last resort — and fails with the missing_pot
// cause when it has nothing either, which setupOrFallback joins to the DASH
// setup's. A live stream is missingPotFallback's (its HLS manifest), and a
// setup that failed for another reason, or any strategy but DASH, falls to
// nothing here. A stream with no format either path can take fails as it
// did, with the DASH setup's missing_pot cause.
func vodMissingPotFallback(strategy DownloadStrategy, isVod bool, info *youtube.VideoInfo, err error) DownloadStrategy {
	if !isVod || !errors.Is(err, errMissingPot) || info == nil || info.StreamStatus == youtube.StreamLive || strategy.Kind() != DashStrategy.Kind() {
		return nil
	}
	if info.StreamStatus == youtube.StreamPostLive && HasManifestlessDashFormats(info.Formats) {
		return ManifestlessDashStrategy
	}
	if pool, _ := wholeFileVodPool(info.Formats); len(pool) > 0 {
		return VodStrategy
	}
	return nil
}

// tokenClassChanged reports whether a 403 refresh must NOT install the fresh
// URL for a stream whose setup format came from setupSource and whose fresh
// format now comes from freshSource: whenever the two clients' GVS token
// requirements (youtube.GvsTokenRequired) differ. Both directions break the
// (URL, token) pair the engine holds:
//
//   - a bare setup → a URL that REQUIRES the token (visionos or tv_auth →
//     web_creator): the stream was left bare at setup and the refresh does
//     not mint for it, so the URL 403s until the refresh attempts run out.
//   - a tokenised setup → a URL that needs none (web_creator → tv_auth or
//     visionos): the engine keeps the token it was given (the refresh
//     callback cannot clear one) on a URL upstream fetches bare. For a tv
//     URL that is probably harmless, but android_vr was not (the 2026-08-15
//     403s), and the rule stays symmetric rather than betting on which bare
//     clients tolerate a stray token.
//
// A move within one class (web_creator → web, visionos ↔ tv_auth) installs.
//
// The whole-file VOD refresh holds the same line (sameVodFile) save for one
// deliberate crossing: its token fallback's second step moves a token-free
// stream whose URLs are refused long before their expiry onto a
// token-requiring copy of the same file, minting the token that copy needs
// (refreshVodURL), and the stream rides that class from then on.
func tokenClassChanged(setupSource, freshSource string) bool {
	return youtube.GvsTokenRequired(setupSource) != youtube.GvsTokenRequired(freshSource)
}

// refreshVideoInfo is the 403 refresh's player-response re-fetch
// ((*youtube.Service).GetVideoInfo) behind a package var so the refresh
// tests can hand refreshGvsCredentials a changed fresh pool — job.YT is the
// concrete *youtube.Service, with no other seam. Production never writes it.
var refreshVideoInfo = (*youtube.Service).GetVideoInfo

// fetchCookielessFormats is the VOD missing_pot re-extract's fetch
// ((*youtube.Service).CookielessFormats) behind a package var for the same
// reason as refreshVideoInfo: job.YT is the concrete *youtube.Service, with no
// other seam. Production never writes it.
var fetchCookielessFormats = (*youtube.Service).CookielessFormats

// formatSourceByItag returns the Format.Source of the first format carrying
// itag — the same first match resolveFormatURLByItag resolves the URL from —
// or "" when the pool has none. It is how the manifest-free strategy and its
// 403 refresh learn which client served a chosen stream: DashStreamInfo, the
// shape selection works on, does not carry the source.
//
// It reads the SETUP pool: on the VOD path a missing_pot swap replaces an
// itag's winner with its token-free shadow in a filtered copy only, so this
// would still name the winner's client for a stream riding the shadow's URL.
// The VOD refresh (refreshVodURL) therefore holds the served format itself
// (vodRefreshState) and never asks this.
func formatSourceByItag(formats []youtube.Format, itag int) string {
	for i := range formats {
		if formats[i].Itag == itag {
			return formats[i].Source
		}
	}
	return ""
}

// logGvsTokenSkipped records that a live strategy (or its 403 refresh)
// deliberately minted and attached NO GVS PO token because the URL came from
// a client youtube.GvsTokenRequired answers false for: tv, web_embedded,
// visionos and android_vr, whose URLs upstream fetches without a GVS token.
// A URL with no recorded client is treated the same way and says so
// ("unknown"), because every extraction site stamps one and a missing label
// is a bug to see in the log rather than a token to guess at.
func logGvsTokenSkipped(job *JobContext, source string, args ...any) {
	label, reason := source, "no GVS token required for this client"
	if source == "" {
		label, reason = "unknown", "source not recorded"
	}
	job.Logger.Info("[POT] GVS token skipped",
		append([]any{"jobID", job.Job.ID, "source", label, "reason", reason}, args...)...)
}

// itBytesAttr is the itBytes value of a "[POT]" log line that reports a
// minted token: the byte length of the integrity token tok was minted from
// (bgutils.ITBytes), given the binding it was minted under, or "unknown"
// when tok cannot be read. Field data only (owner ruling RV-18): nothing
// reads it, and the line never carries the token or the binding.
func itBytesAttr(tok, binding string) any {
	if n, ok := bgutils.ITBytes(tok, binding); ok {
		return n
	}
	return "unknown"
}
