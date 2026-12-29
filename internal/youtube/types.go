// Package youtube provides YouTube Innertube API integration.
package youtube

import (
	"strings"
	"time"

	"github.com/vampiricwulf/Moombox/internal/utils"
)

// StreamStatus indicates the current state of a YouTube video.
type StreamStatus string

const (
	StreamLive       StreamStatus = "live"
	StreamUpcoming   StreamStatus = "upcoming"
	StreamVOD        StreamStatus = "vod"
	StreamPostLive   StreamStatus = "post_live"
	StreamNotAStream StreamStatus = "not_a_stream"
)

// IsBroadcast reports whether s is a broadcast that is on or still to come
// (live or upcoming): what the monitors make a broadcast job of, never
// windowed by a date.
func (s StreamStatus) IsBroadcast() bool {
	return s == StreamLive || s == StreamUpcoming
}

// IsVODFamily reports whether s is past content (vod, post_live or
// not_a_stream): what the monitors archive under the channel's VOD rules. The
// empty status (no probe ran) is neither a broadcast nor past content.
func (s StreamStatus) IsVODFamily() bool {
	return s == StreamVOD || s == StreamPostLive || s == StreamNotAStream
}

// PlayabilityError types from YouTube API.
type PlayabilityError string

const (
	PlayabilityOK            PlayabilityError = "ok"
	PlayabilityMembersOnly   PlayabilityError = "members_only"
	PlayabilityLoginRequired PlayabilityError = "login_required"
	PlayabilityAgeRestricted PlayabilityError = "age_restricted"
	PlayabilityUnavailable   PlayabilityError = "unavailable"
	PlayabilityPrivate       PlayabilityError = "private"
	PlayabilityRegionBlocked PlayabilityError = "region_blocked"
	// PlayabilityRateLimited is a refusal of the session rather than of the
	// video: a reason saying "try again later" — yt-dlp's "This content
	// isn't available, try again later", which it explains as the account
	// or session being rate-limited for up to an hour (26feac3dd, #12958) —
	// or a captcha challenge (errorScreen.playerCaptchaViewModel,
	// f484c5159, #12939), which upstream words in the same refusal, and
	// says nothing about passing. Upstream words either and ends the
	// extraction, unless --wait-for-video has it warn and extract again on a
	// flat interval (raise_no_formats, common.py:1264-1271); an archiver
	// waits the rate limit out, and the plan waits a captcha out with it,
	// so the worker treats this verdict as transient and never as the job's
	// end (parsePlayabilityStatus; the worker's playabilityVerdict).
	PlayabilityRateLimited PlayabilityError = "rate_limited"
	PlayabilityUnknown     PlayabilityError = "unknown"
)

// Playable reports whether p is an answer YouTube did not refuse: the
// parser's PlayabilityOK, or the empty verdict of an info no player response
// filled in. It is the worker's one reading of "this answer is playable"
// (its playability check, the discovery embed's wording, the latency mode
// stored at capture and by the backfill). The sites that need YouTube's own
// word that a parsed response was OK compare against PlayabilityOK instead,
// where an empty verdict must not count.
func (p PlayabilityError) Playable() bool {
	return p == "" || p == PlayabilityOK
}

// SessionAuthState is what YouTube itself said about the login state of the
// session that performed an extraction — not what our config claims. It is
// read straight off the watch page's ytcfg, which is the cheapest available
// proof that a cookie file is (or is not) still a live session.
//
// The third state is load-bearing. "YouTube told us this session is signed
// out" and "we have no answer" are different facts, and collapsing them into
// one boolean is what let a members-only failure be blamed on cookies
// unconditionally: an operator whose cookies were fine got told to refresh
// them, and an operator whose cookies were dead got the same line and no way
// to tell which case they were in.
type SessionAuthState string

const (
	// SessionAuthUnknown means no usable answer was obtained. Three
	// producers reach it: the watch-page fetch failed, the code path never
	// fetches one, or a response came back that is not a recognisable
	// watch-page shell (a consent interstitial or edge error page answers
	// 200 carrying no ytcfg — see watchPageSessionAuth). The zero value
	// deliberately lands here so neither a synthesized WatchPageResult nor
	// an unrecognisable page can masquerade as a logged-out observation.
	SessionAuthUnknown SessionAuthState = ""
	// SessionAuthLoggedIn means YouTube answered the watch-page request as
	// a signed-in session.
	SessionAuthLoggedIn SessionAuthState = "logged_in"
	// SessionAuthLoggedOut means YouTube answered the watch-page request as
	// anonymous — either no cookies were sent, or the ones sent are dead.
	SessionAuthLoggedOut SessionAuthState = "logged_out"
)

// VideoInfo contains complete video information from YouTube.
//
// StreamStatus is the classification, and IsLive, IsUpcoming and
// IsPostLiveDVR are derived from it, written together by SetStatus and
// nowhere else: live sets IsLive, upcoming IsUpcoming, post_live
// IsPostLiveDVR, anything else none. They stay fields for the JSON shape.
// IsPostLiveDVR means "ended, with formats" — the microformat named an end
// (classifyStream's endTimestampEnded) or the playback said post-live — NOT
// the raw videoDetails.isPostLiveDvr flag, which is one of broadcastEnded's
// end signals and reaches BroadcastEnded instead.
type VideoInfo struct {
	Title              string           `json:"title"`
	ChannelName        string           `json:"channelName"`
	ChannelID          string           `json:"channelId"`
	Description        string           `json:"description"`
	ThumbnailURL       string           `json:"thumbnailUrl,omitempty"`
	Formats            []Format         `json:"formats"`
	PlayerURL          string           `json:"playerUrl"`
	StreamStatus       StreamStatus     `json:"streamStatus"`
	IsLive             bool             `json:"isLive"`
	IsUpcoming         bool             `json:"isUpcoming"`
	IsPostLiveDVR      bool             `json:"isPostLiveDVR"`
	BroadcastEnded     bool             `json:"broadcastEnded,omitempty"`   // over, whatever StreamStatus says; read by the monitors (broadcastEnded)
	BroadcastEndWeak   bool             `json:"broadcastEndWeak,omitempty"` // BroadcastEnded rests on weak signals alone, which the monitors confirm (broadcastEnded)
	BroadcastOnAir     bool             `json:"broadcastOnAir,omitempty"`   // the broadcast's own flags say live now or upcoming, whatever the formats (broadcastEnded)
	LengthSeconds      *int             `json:"lengthSeconds,omitempty"`
	EndTimestamp       string           `json:"endTimestamp,omitempty"`
	ScheduledStartTime string           `json:"scheduledStartTime,omitempty"`
	DashManifestURL    string           `json:"dashManifestUrl,omitempty"`
	HlsManifestURL     string           `json:"hlsManifestUrl,omitempty"`
	PlayabilityError   PlayabilityError `json:"playabilityError,omitempty"`
	PlayabilityReason  string           `json:"playabilityReason,omitempty"`
	// signInGated is set when the response refused with the bare sign-in
	// request (isSignInGate), the refusal the public cascade answers by
	// asking web_embedded. Read within the extraction only.
	signInGated bool

	// DashManifestSource / HlsManifestSource name the client that served
	// the manifest URL of the same kind, in the Format.Source vocabulary
	// ("tv_auth", "web_safari", "visionos", "android_vr_dash_fallback", …).
	// Every extraction site that records a manifest URL records its client
	// too, because the live strategies attach a GVS PO token only when
	// GvsTokenRequired says the manifest's client requires one — a tv,
	// visionos or android_vr manifest rides bare, as upstream
	// does. An empty source reads as not required: no token, the safe
	// default.
	DashManifestSource string `json:"dashManifestSource,omitempty"`
	HlsManifestSource  string `json:"hlsManifestSource,omitempty"`

	// DashManifestPlayerURL / HlsManifestPlayerURL are Format.PlayerURL for
	// the manifest URL of the same kind: the player its client's call went
	// out on, whose n function solves the manifest's and its segments' n.
	// They move with the manifest wherever one is adopted from another
	// client's answer. "" reads as the extraction's own (DashPlayerURL,
	// HlsPlayerURL).
	DashManifestPlayerURL string `json:"dashManifestPlayerUrl,omitempty"`
	HlsManifestPlayerURL  string `json:"hlsManifestPlayerUrl,omitempty"`

	// ExtractedAt is when the extraction was over: since when there have been its
	// URLs. Zero for an answer that is no whole extraction (finishExtraction).
	// Never serialised.
	ExtractedAt time.Time `json:"-"`

	// DashManifestAvailableAt / HlsManifestAvailableAt are Format.AvailableAt
	// for the manifest URL of the same kind: the pre-roll wait of the response
	// that served it, which moves with the URL (and its source) wherever the
	// cascade adopts a manifest from another client. Zero: at once. Never
	// serialised, as Format.AvailableAt is not.
	DashManifestAvailableAt time.Time `json:"-"`
	HlsManifestAvailableAt  time.Time `json:"-"`

	// PlaybackWaitExempt is true when yt-dlp would call this stream is_live
	// or post_live, the two live_status values whose formats it never stamps
	// with available_at, so a download from this info waits for no pre-roll
	// ad (PlaybackWaitApplies). It is upstream's own verdict, read off the
	// values its live_status is decided on (playbackLiveFlags) — not
	// StreamStatus, which calls a finished broadcast post_live where
	// upstream calls it was_live, and waits. A cascade's is the whole
	// extraction's (finishExtraction), a single parse's its own response's.
	// Never serialised, as the instants it gates are not.
	PlaybackWaitExempt bool `json:"-"`

	// PlayabilityStatus is playabilityStatus.status as YouTube sent it — "OK",
	// "LOGIN_REQUIRED", "UNPLAYABLE", "ERROR", "LIVE_STREAM_OFFLINE" and the
	// rest — the code PlayabilityError is read from. Kept for what the verdict
	// cannot say: that a refusal whose reason the keyword rules do not place
	// (PlayabilityUnknown) is the ERROR YouTube files a video that is gone
	// under (yt-dlp's _is_error_response, _video.py:2912 at b77c9304e), which
	// the waiting loop's full fetch gives up on (fullFetchSaysRemoved,
	// internal/worker). One response's own; "" for an info no response
	// produced. Never serialised.
	PlayabilityStatus string `json:"-"`

	// StatusProbeEscalation names the client that answered a status probe in
	// ANDROID_VR's place — StatusProbeEscalationTVAuth or
	// StatusProbeEscalationWebEmbedded — when ANDROID_VR's own answer was a
	// refusal that said nothing about the broadcast and the probe's one
	// escalation answered for it (Service.ProbeVideoStatus,
	// status_probe.go), and the TV member probe the latency backfill asks
	// after a members-only refusal (internal/worker's latencyProbeVia); ""
	// on every other answer. What the answer says about the broadcast is
	// the escalation's, and so is everything else:
	// its formats are another client's, fetched under that client's rules,
	// so the consumers that read ANDROID_VR's shape (the waiting room's B1
	// switch, the stall check's interruption signature, the quality probe's
	// cookied hop) ask which it was. Never serialised.
	StatusProbeEscalation string `json:"-"`

	// JSLess is true when this info came from an extraction that ranked the
	// JS-less client first because no player JS challenge could be solved —
	// the sidecar disabled or down and goja refusing the player (owner ruling
	// RV-16, PlayerAPI.SetJSChallengeSolvable) — as yt-dlp asks
	// _DEFAULT_JSLESS_CLIENTS then. The worker warns, as
	// upstream does, that formats may be missing. Never serialised.
	JSLess bool `json:"-"`

	// liveFlagsStated is whether the response this info was parsed from
	// stated any flag yt-dlp's live_status is decided on
	// (statusLiveFlagsStated). False is the refused answer that says nothing
	// about the broadcast, which the status probe escalates instead of
	// classifying (statusAnswerInconclusive). One response's fact, read only
	// by the status probe, which parses one.
	liveFlagsStated bool

	// SessionAuth is the login state YouTube reported for the session that
	// produced this info (see SessionAuthState). Diagnostic only — nothing
	// downloads differently because of it — but it is what lets a
	// members-only or login-required verdict be attributed to the right
	// cause instead of always to "your cookies expired".
	SessionAuth SessionAuthState `json:"-"`

	// SessionCredentialed is whether the extraction was made with the jar's
	// auth cookies: the authenticated cascade ran, which it does only when the
	// jar holds them. Read with SessionAuth it says whether cookies YouTube was
	// sent are still a session. SessionAuth alone cannot, since a public page
	// reads logged out too. Stamped by withAttestation.
	SessionCredentialed bool `json:"-"`

	// IsPremium is the watch page's verdict that the signed-in session is a
	// YouTube Premium subscriber (WatchPageResult.IsPremium, yt-dlp's
	// _is_premium_subscriber), stamped by withAttestation. False whenever the
	// page did not say so — signed out, a page that could not be fetched, a
	// topbar without the Premium logo — which is the reading that keeps the
	// GVS token mandatory. It waives the web family's HTTPS/DASH token
	// requirement (GvsTokenMandatory: the token is still attached when one
	// is minted, it is no longer required), and the authenticated cascade
	// fetches web_creator for it as a format-pool contributor. Never
	// serialised.
	IsPremium bool `json:"-"`

	// Chat carries what the watch page already said about live chat, so chat
	// setup does not fetch that page a second time. In-process hand-off only.
	Chat ChatSource `json:"-"`

	// FormatDiag records what this info's format list LOST on the way here
	// (see FormatDiag). Diagnostic only — nothing downloads differently
	// because of it — but it is what distinguishes "this client was forced
	// onto SABR" and "every format was DRM" from "streamingData was empty",
	// all three of which used to read as "formats 0".
	FormatDiag FormatDiag `json:"-"`

	// GvsBinding is the content binding GVS (segment-URL) PO tokens for this
	// video must carry, and GvsBindingKind names the rule that produced it
	// ("videoID", "datasyncID", "visitorData", "channelID"). Resolved once in
	// withAttestation per yt-dlp's get_webpo_content_binding — see
	// GvsContentBinding — so download strategies never re-derive it.
	GvsBinding     string `json:"-"`
	GvsBindingKind string `json:"-"`
	// GvsBindingGuessed marks a binding GvsContentBinding had to guess: the
	// session is signed in and the page stated no datasync ID, so the
	// binding fell to the video-ID experiment's video ID, visitor data, the
	// video ID or the channel ID — values a signed-in session's GVS token is
	// not shown to be bound to. yt-dlp mints nothing there, the experiment on
	// or off (fetch_po_token, "Missing required
	// Data Sync ID for account", _video.py:2815-2819); the strategies count
	// it as a missing token (owner decision D12, 2026-10-31): a stream whose
	// token is mandatory prefers its token-free copies, and rides a token
	// minted under the guess only when there is none.
	GvsBindingGuessed bool `json:"-"`

	// PublishedAt is the probe's authoritative publish date, status-aware
	// per spec §12 — see extractPublishedAt. RFC3339: a real broadcast
	// start carries its own time, and a bare-date microformat value is
	// normalized to <date>T23:59:59Z (the newest instant consistent with
	// the imprecise value, per the §12 skew-new rule). Empty when the
	// status can't yield one (upcoming/live) or no source was present.
	PublishedAt string `json:"publishedAt,omitempty"`
	// PublishedPrecision describes what PublishedAt represents: "started"
	// (a real liveBroadcastDetails.startTimestamp, vod/post_live only) or
	// "day" (microformat uploadDate/publishDate fallback). Empty when
	// PublishedAt is empty.
	PublishedPrecision string `json:"publishedPrecision,omitempty"`

	// IsPremiere marks a premiere — an uploaded video played out at a
	// scheduled time — rather than a live broadcast (isPremiereForDisplay).
	// Display only: nothing decides on this field.
	IsPremiere bool `json:"isPremiere,omitempty"`

	// UploadDate is the microformat's uploadDate (or publishDate) as YouTube
	// gives it: when the video was created. For an upcoming broadcast that is
	// when it was set up, which is why ScheduledStartTime no longer falls back
	// to it there. Two uses: the early-chat epoch of a stream with no schedule
	// (earlyChatEpoch), where any fixed instant serves; and telling a bare-date
	// publish date from one that carried a time, for "Stream Found"'s Published
	// field (addFoundFacts, internal/worker/found_announce.go).
	UploadDate string `json:"uploadDate,omitempty"`

	// AudioLanguages is the extraction's language_map: the original and
	// default audio tracks' languages, recorded from every format entry of
	// every response, URL-less ones included (noteAudioLanguages). The
	// selectors that know a rendition only by its language — an HLS
	// variant's YT-EXT-AUDIO-CONTENT-ID, a DASH manifest's lang — rank it
	// against these (LanguageTrackScore). A cascade's VideoInfo carries the
	// whole extraction's (finishExtraction); any other, its one response's.
	AudioLanguages AudioLanguages `json:"audioLanguages,omitzero"`

	// StretchedRatio is the display aspect a `yt:stretch=W:H` keyword asks
	// for (videoDetails.keywords), W/H, or 0 when the video carries none:
	// yt-dlp's `stretched_ratio` (_video.py:4087-4101), which its default
	// fixup applies as `-aspect` on a stream copy (FFmpegFixupStretchedPP).
	// Old anamorphic uploads store 4:3 frames meant for 16:9. The worker
	// records it beside the job's staging for the archive mux
	// (recordDisplayAspect). A cascade's VideoInfo carries the first
	// response's that states keywords (finishExtraction), as upstream's
	// get_first does.
	StretchedRatio float64 `json:"stretchedRatio,omitempty"`

	// LatencyClass is videoDetails.latencyClass as YouTube sent it
	// ("MDE_STREAM_OPTIMIZATIONS_RENDERER_LATENCY_NORMAL", _LOW, _ULTRA_LOW;
	// "" when not stated), and LatencyClassAsked whether the response
	// carried videoDetails at all, so a missing class is YouTube declining
	// to say, not a refusal (readLatencyClass). The worker stores
	// database.ParseLatencyClass of it (owner ruling RV-19). A cascade's
	// VideoInfo carries the first response's that had videoDetails
	// (finishExtraction): the winner can be a client that returned none.
	// Never serialised.
	LatencyClass      string `json:"-"`
	LatencyClassAsked bool   `json:"-"`
}

// ChatSource carries the chat-setup facts the WATCH PAGE this VideoInfo was
// extracted from already yielded. FetchWatchPage extracts them on every call
// and the strategies used to discard them, so both chat-start sites paid for a
// SECOND 1-5 MB authenticated page moments after the first.
//
// The zero value means "no page was parsed for this info" — which is exactly
// what a cookieless ANDROID_VR probe returns — and a consumer must fall back
// to FetchWatchPage then.
type ChatSource struct {
	// FetchedAt is when the PAGE was fetched (WatchPageResult.FetchedAt),
	// which is what the age window has to measure: a cascade can run for tens
	// of seconds after the page arrived, so stamping this at the extraction's
	// end made a token look fresher than it was (close-review Finding 10). A
	// continuation is short-lived, so a consumer checks Usable rather than
	// trusting the token forever.
	FetchedAt time.Time
	// Continuation is the chat continuation token. Empty means the page had
	// no chat.
	Continuation string
	// IsReplay says which chat endpoint the token belongs to.
	IsReplay bool
	// Err is why extraction failed, for the consumer's debug log. Non-nil with
	// an empty Continuation means "no chat available" with context.
	Err error
	// VisitorData is the page's own visitor data, which the chat poller sends
	// as X-Goog-Visitor-Id.
	VisitorData string
}

// chatSourceMaxAge bounds how long a carried continuation is trusted. Short,
// because the token is short-lived; generous enough to cover the gap between
// GetVideoInfo and the orchestrator actually starting chat. Past it the
// consumer re-fetches, which is the old behaviour.
const chatSourceMaxAge = 2 * time.Minute

// Usable reports whether this source is recent enough to start a chat
// downloader from without re-fetching the watch page.
func (c ChatSource) Usable() bool {
	return c.Continuation != "" && !c.FetchedAt.IsZero() && time.Since(c.FetchedAt) <= chatSourceMaxAge
}

// FormatDiag records why a client's format list came out the size it did.
//
// A client YouTube has forced onto SABR returns formats with neither `url`
// nor `signatureCipher` plus a `streamingData.serverAbrStreamingUrl` — yt-dlp
// says so out loud ("YouTube is forcing SABR streaming for this client",
// _video.py:3527-3548). Moombox skipped those formats silently, so the death
// of a client looked exactly like an empty response.
//
// The four counters are read at two different scopes, and the doc on each
// says which:
//
//   - URLlessFormats and SabrForced describe the ONE response this VideoInfo
//     was parsed from, because "which client was forced onto SABR" is a
//     per-client fact and the per-client result log lines print them.
//   - DRMSkipped and CollapsedRenditions describe the whole EXTRACTION: the
//     cascade's single exit (finishExtraction) restamps them on the VideoInfo
//     it returns, which is the object the worker reads when it has to explain
//     why no suitable formats were found. On a VideoInfo that never went
//     through a cascade — a probe, a direct parse — they hold that one
//     response's figures instead.
type FormatDiag struct {
	// URLlessFormats — PER RESPONSE. Entries skipped for carrying no
	// fetchable URL (no `url`, no usable `signatureCipher`).
	URLlessFormats int
	// SabrForced — PER RESPONSE. True when this response's streamingData
	// carried serverAbrStreamingUrl.
	SabrForced bool
	// DRMSkipped — PER EXTRACTION on the VideoInfo a cascade returned; per
	// response on any other. Entries dropped for carrying drmFamilies,
	// SUMMED over the extraction's responses. A DRM entry never reaches the
	// format pool, so there is no pool identity to collapse the copies
	// several clients each returned against; the figure is entries dropped,
	// and the per-client log lines are what attribute them to a client.
	DRMSkipped int
	// CollapsedRenditions — PER EXTRACTION on the VideoInfo a cascade
	// returned; zero on any other, because nothing else builds a pool. The
	// alternate audio renditions the POOL lost: dubbed and DRC entries that
	// shared an itag with the rendition the audio-track preference kept.
	// Counted where the collapse happens, in deduplicateFormats, and
	// therefore AFTER the cross-client merge — a rendition three clients each
	// returned counts once, where summing the per-response figures would
	// count it three times.
	CollapsedRenditions int
}

// Format contains video/audio format information from YouTube API.
//
// URL holds either a fully-resolved direct URL (when the YouTube response
// shipped one inline) OR the raw `url=` value parsed out of a
// signatureCipher entry — in the latter case EncryptedSig is set and the
// format is not fetchable until cipher.ResolveFormatURL has been called
// to append the decrypted signature and decrypt the n-param. Both URL
// shapes also carry an encrypted n-param that ResolveFormatURL must
// decrypt before the URL can be used.
//
// Stage 3 of the cipher pipeline rework defers cipher decryption from
// parse-time to post-selection so we don't pay for decrypting 7-26
// formats per stream when only 1-2 will actually be used. See
// docs/plans/cipher-pipeline-rework.md.
type Format struct {
	Itag            int    `json:"itag"`
	URL             string `json:"url,omitempty"`
	MimeType        string `json:"mimeType"`
	Bitrate         int    `json:"bitrate"`
	Width           *int   `json:"width,omitempty"`
	Height          *int   `json:"height,omitempty"`
	ContentLength   string `json:"contentLength,omitempty"`
	QualityLabel    string `json:"qualityLabel,omitempty"`
	AudioQuality    string `json:"audioQuality,omitempty"`
	AudioSampleRate string `json:"audioSampleRate,omitempty"`
	Fps             *int   `json:"fps,omitempty"`
	Source          string `json:"source,omitempty"`
	AuthLevel       *int   `json:"authLevel,omitempty"`
	// PlayerURL is the player JS whose functions solve this format's
	// signature and n challenges: the one its client's player call went out
	// on (parsePlayerResponse). One extraction can hold two — a client
	// YouTube answers only on the `tcl` variant family (ForceSTSV8) beside
	// the page's regular one — and each answer is solved by its own (yt-dlp's
	// player_url_map, 129be0853 / #18135). "" for a format parsed with none;
	// the worker then uses the extraction's (VideoInfo.PlayerURL).
	PlayerURL string `json:"playerUrl,omitempty"`
	// TokenFreeAlternate is the best copy of this same stream from a client
	// whose URLs need no GVS token (youtube.GvsTokenRequired false), kept by
	// deduplicateFormats only when THIS copy won the stream and its own client
	// requires one. Consumed by the VOD missing_pot degrade, which swaps to it
	// when no token can be minted. The alternate never carries one of its own.
	// Never serialised: a resume re-extracts. See the AuthLevel block.
	TokenFreeAlternate *Format `json:"-"`
	// TokenAlternate is TokenFreeAlternate's mirror: the best copy of this
	// same stream from a client whose URLs DO need the GVS token
	// (youtube.GvsTokenRequired true), kept by deduplicateFormats only when
	// THIS copy won the stream and its own client requires none — a tv or
	// web_embedded winner over a watch-page or web copy. Consumed by the VOD
	// URL refresh's token fallback (the worker's refreshVodURL), which moves a
	// token-free stream whose URLs are refused long before their expiry onto
	// it, with a minted token. A winner carries one shadow or the other, never
	// both, and an alternate carries neither. Never serialised: a resume
	// re-extracts. See the AuthLevel block.
	TokenAlternate *Format `json:"-"`

	// AvailableAt is when YouTube first lets this format's media be
	// requested: the end of the pre-roll ad the player response that yielded
	// it carries, or the moment it may be skipped (yt-dlp's available_at —
	// see playbackAvailableAt). Zero when that response carried no pre-roll
	// ad, as a Premium account's never does, which is "at once". Every copy
	// keeps its own response's value: a shadow of either kind came from
	// another client's response, with an ad of its own. Whether a download
	// waits on it is PlaybackWaitApplies' (VideoInfo.PlaybackWaitExempt). Never
	// serialised: a resume re-extracts, and the instant is long past by then.
	AvailableAt time.Time `json:"-"`

	// AudioTrackID is `audioTrack.id` — the per-language identity of a dubbed
	// audio rendition ("en.4", "ja.3"). Two thirds of upstream's stream
	// identity live here and in IsDrc: a dubbed video lists SEVERAL itag-140
	// entries from the same client that differ only by this field.
	AudioTrackID string `json:"audioTrackId,omitempty"`
	// AudioTrackName is `audioTrack.displayName`. The only place upstream can
	// read "original" or "descriptive" from, so it is what ranks the tracks.
	AudioTrackName string `json:"audioTrackName,omitempty"`
	// AudioIsDefault mirrors `audioTrack.audioIsDefault` — YouTube's own pick
	// for this viewer, upstream's DEFAULT_LANG_VALUE.
	AudioIsDefault bool `json:"audioIsDefault,omitempty"`
	// IsDrc marks a Dynamic Range Compression (loudness-normalised) rendition.
	// A separate STREAM upstream, not a variant of the clean one, so it must
	// not evict its twin — and the clean one is preferred when both exist.
	IsDrc bool `json:"isDrc,omitempty"`

	// AudioChannels is `audioChannels`: 2 for stereo, 6 for the 5.1
	// renditions (256/258 AAC, 328 E-AC-3, 380 AC-3) some clients list. 0
	// when unstated. yt-dlp's `channels` rung (_video.py:3464), which ranks
	// a 5.1 track above stereo Opus (AudioRank).
	AudioChannels int `json:"audioChannels,omitempty"`

	// ApproxDurationMs is the format's own `approxDurationMs`, the length of
	// media it serves, or nil when the response stated none. Read only to
	// stamp Damaged; a live or upcoming broadcast states no length of its own
	// (lengthSeconds 0), so its formats are never held to one.
	ApproxDurationMs *int64 `json:"-"`
	// Damaged marks a rendition serving under half the video's length
	// (markDamagedFormats): one encoded short, whose archive's track stops
	// partway while the other runs on. The selector ranks it below every
	// intact rendition, as yt-dlp's preference -10 does. Each copy carries its
	// own response's verdict, through the dedup and into a shadow. Neither
	// field is in the Format's own JSON: the format picker's answer marks a
	// damaged rendition `damaged` beside it, as yt-dlp's format list notes it
	// DAMAGED, and badges an intact one (cmd/moombox's pickerFormat).
	Damaged bool `json:"-"`

	// EncryptedSig is the `s` field from a signatureCipher entry, captured
	// at parse-time and decrypted on demand by cipher.ResolveFormatURL.
	// Empty when the format originated from a direct URL response (no sig
	// needed).
	EncryptedSig string `json:"encryptedSig,omitempty"`
	// SigKey is the `sp` field from a signatureCipher entry, defaulting to
	// "signature" when absent. Used as the URL parameter name when
	// appending the decrypted sig.
	SigKey string `json:"sigKey,omitempty"`

	// TargetDurationSec is the per-segment duration (seconds) YouTube
	// advertises for an OTF/live adaptive format — the same value that
	// yt-dlp reads to compute a manifest-free DASH format's segment count.
	// Used by the worker's eviction diagnosis (Task 9) to convert a
	// bisected evicted-segment count into an approximate evicted duration,
	// and — yt-dlp's own per-format mark of a live adaptive format
	// (_video.py:3492-3501) — by the routing (Segmented).
	// Zero when the source format omitted it (a whole-file / non-OTF
	// format never carries this field).
	TargetDurationSec int `json:"targetDurationSec,omitempty"`

	// IsOTF marks a format whose `type` is FORMAT_STREAM_TYPE_OTF: an "on
	// the fly" stream YouTube serves only as &sq=N fragments — the sq=0 init,
	// then as many fragments as that init's emsg box says — and never as one
	// file. yt-dlp skips every one on its https pass (_video.py:3503-3507;
	// the DRM exception there never reaches Moombox, which drops DRM formats
	// at parse) and takes the stream from the DASH manifest instead
	// (3726-3764). See Segmented.
	IsOTF bool `json:"isOtf,omitempty"`
}

// IsVideo returns true if this format contains video.
func (f *Format) IsVideo() bool {
	return f.Width != nil || f.Height != nil
}

// IsAudio returns true if this format contains audio only. Uses mimeType as
// the primary signal because some Innertube responses (notably TV client
// adaptiveFormats) omit audioQuality entirely — relying on AudioQuality alone
// would misclassify those as non-audio and trip hasAdequateFormats into an
// unnecessary ANDROID_VR fallback.
func (f *Format) IsAudio() bool {
	return strings.Contains(f.MimeType, "audio") && f.Width == nil
}

// dims returns the format's frame dimensions with an absent one as 0.
func (f *Format) dims() (int, int) {
	w, h := 0, 0
	if f.Width != nil {
		w = *f.Width
	}
	if f.Height != nil {
		h = *f.Height
	}
	return w, h
}

// MaxDimension returns max(width, height). It is no longer the resolution CAP
// comparison (see CapDimension and ruling R1) — it is the tie-break the format
// selector applies BETWEEN two renditions that already share a short edge, so
// an anamorphic 2560x1080 still outranks a 1920x1080.
func (f *Format) MaxDimension() int {
	w, h := f.dims()
	return max(w, h)
}

// CapDimension returns the dimension downloader.max_video_resolution is
// compared against — the shorter positive one. See utils.CapDimension for the
// rule and why it is not the long edge.
func (f *Format) CapDimension() int {
	w, h := f.dims()
	return utils.CapDimension(w, h)
}

// DashPlayerURL is the player that solves the DASH manifest's n challenges:
// the manifest's own client's (DashManifestPlayerURL), else the
// extraction's.
func (v *VideoInfo) DashPlayerURL() string {
	if v.DashManifestPlayerURL != "" {
		return v.DashManifestPlayerURL
	}
	return v.PlayerURL
}

// HlsPlayerURL is DashPlayerURL for the HLS manifest.
func (v *VideoInfo) HlsPlayerURL() string {
	if v.HlsManifestPlayerURL != "" {
		return v.HlsManifestPlayerURL
	}
	return v.PlayerURL
}

// SolverPlayerURL is the player that solves this format's challenges: its
// own client's (PlayerURL), else fallback, the extraction's.
func (f *Format) SolverPlayerURL(fallback string) string {
	if f != nil && f.PlayerURL != "" {
		return f.PlayerURL
	}
	return fallback
}

// YtcfgData holds configuration extracted from YouTube watch page.
type YtcfgData struct {
	PlayerURL          string
	VisitorData        string
	SessionIndex       *int
	DelegatedSessionID string
	// DataSyncID is the account's datasync id as the page states it, whole —
	// "delegated||user" or "user||" (see parseDataSyncID): the GVS PO-token
	// binding of a signed-in session (GvsContentBinding), as yt-dlp binds to
	// the unsplit value.
	DataSyncID string
	// UserSessionID is the signed-in user's session id: ytcfg's
	// USER_SESSION_ID, else the datasync id's user half
	// (fillSessionFromDataSync). GenerateAPIHeaders hashes it into the
	// Authorization header as yt-dlp does ('<uid> ' before the hash input,
	// '_u' after the hash: _make_sid_authorization, _base.py:762-775, fed by
	// _extract_user_session_id in _generate_cookie_auth_headers, :970);
	// "" sends the unbound form (cookies.CookieJar.GenerateAuthorizationHeaderForUser).
	UserSessionID string
	// LoginState is the page's own LOGGED_IN verdict: the watch page's
	// (watchPageSessionAuth) or the homepage's (livenessVerdict), Unknown for
	// a ytcfg no page stated. Only SessionAuthLoggedIn sends
	// X-Youtube-Bootstrap-Logged-In, and only from a client that carries a
	// page ytcfg (clientCarriesPageYtcfg: not tv_samsung, android_vr or
	// visionos, whose upstream ytcfg is empty), as upstream's
	// `if traverse_obj(ytcfg, 'LOGGED_IN', expected_type=bool)` decides it
	// (_base.py:975-976), so a request whose ytcfg is not a signed-in page's —
	// a watch page YouTube answered logged out on cookies it no longer
	// honours, a probe with no kept session — makes no such claim, whatever
	// the jar holds. LoggedOut is kept apart from Unknown for the probes'
	// sake: a page stating it withdraws the claim the kept session made
	// (PlayerAPI.captureVisitorData), where a page stating nothing leaves it.
	LoginState SessionAuthState
	// STS is the signature timestamp the page's ytcfg states, or 0; the one
	// extractSTS prefers to reading the player JS for it, when it is of
	// PlayerURL's variant family (five digits for a regular variant, eight
	// for a `tcl` one).
	STS int
	// GvsBindToVideoID mirrors yt-dlp's gvs_bind_to_video_id: true when the
	// page's player configs carry html5_generate_content_po_token=true, the
	// experiment under which GVS PO tokens bind to the video ID instead of
	// the datasync ID / visitor data. See GvsContentBinding.
	GvsBindToVideoID bool
	Title            string
	Author           string
	ChannelID        string
	Description      string
	ThumbnailURL     string
	// InnertubeContext is the page ytcfg's INNERTUBE_CONTEXT, whole — the
	// `client` object and whatever stands beside it (user, request,
	// clickTracking) — nil when the page stated none. A player call by the
	// client this page is the config of sends it as its context, with the
	// language and zone forced, in place of the pinned table's (yt-dlp's
	// _extract_context: `get_first((ytcfg, default_ytcfg), 'INNERTUBE_CONTEXT')`).
	// Numbers are json.Number, so a value goes back out as it came in. Never
	// written after the page is parsed: calls copy what they change.
	InnertubeContext map[string]any
	// ClientVersion and ClientNameID are the page's INNERTUBE_CLIENT_VERSION
	// (else its context's clientVersion) and INNERTUBE_CONTEXT_CLIENT_NAME,
	// the X-YouTube-Client-Version and -Name a call under this page's
	// context states (yt-dlp's _extract_client_version, generate_api_headers).
	// "" where the page stated none.
	ClientVersion string
	ClientNameID  string
}

// AuthLevel constants for format deduplication. Lower = preferred when two
// clients return the same itag.
//
// The tier order mirrors yt-dlp's client priority
// (references/yt-dlp/yt_dlp/extractor/youtube/_base.py, build_innertube_clients):
//
//	BASE_CLIENTS = ('tv', 'web', 'mweb', 'android', 'ios')  # highest→lowest
//	priority = 10 * index  =>  tv 40, web 30, mweb 20, android 10, ios 0
//
// android_vr's base client is `android`, so upstream ranks it near the
// BOTTOM. Moombox ranked it at the TOP until 2026-08-15, which meant every
// same-itag tie went to android_vr and live segment downloads ran off
// ANDROID_VR URLs.
//
// That is not a cosmetic difference. ANDROID_VR is absent from yt-dlp's
// WEBPO_CLIENTS, so get_webpo_content_binding produces no WebPO for it at
// all — upstream never attaches one, relying instead on that client's
// not_required_with_player_token policy. Moombox was attaching a
// visitorData-bound WebPO to android_vr URLs, a token type that does not
// apply to them, against a client yt-dlp documents as having "intermittent,
// selective POT enforcement" since 2026.07. Field result: a 403 every ~20s
// on a live archive, each one costing a credential refresh, holding catch-up
// to a quarter of its healthy rate. The same mismatch is the leading
// explanation for the 2026-08-14 premiere that 403'd every segment.
//
// The ANDROID_VR fallback still earns its place — it is the only source of a
// dashManifestUrl when the account experiment withholds one, and the only
// source of formats at all for some restricted videos — it simply must not
// displace a WEB/TV format that carries the same itag.
//
// A correction on what "upstream priority" means here, since the wrong
// reading is easy and was recorded once already: yt-dlp's numeric `priority`
// field is NOT its format-preference ranking. It is read in exactly one
// place — sorting `allowed_clients` for the `player_client=all` expansion.
// Actual preference comes from the ORDER of the requested-client tuple,
// because player responses are appended in that order and the first-seen
// stream_id wins. The tuples, as yt-dlp master's _video.py has them since
// #17805 ("Set tv_samsung as a default client", 2026-10-10) and ee2559128
// (#18051, 2026-11-14, which moved web_embedded behind tv_samsung and gave
// it the web family's PO token policies):
//
//	_DEFAULT_CLIENTS         = (tv_samsung, visionos, web)
//	_DEFAULT_JSLESS_CLIENTS  = (visionos,)
//	_DEFAULT_AUTHED_CLIENTS  = (tv_samsung, web_embedded, web)
//	_DEFAULT_PREMIUM_CLIENTS = (web_creator, tv_samsung, web)
//
// A Premium subscriber gets the premium tuple ("Premium does not require
// POT (except for subtitles)"), else a signed-in session the authed one,
// else an install with no JS runtime the jsless one, else the default; a
// signed-in session also drops every client that does not support cookies.
// So upstream led with tv_samsung signed out and signed in, and
// web_creator for Premium; visionos leads only the no-JS-runtime fallback.
// 7912b5ffb (#18187, 2026-12-06) made the authed and the premium tuple both
// (tv_downgraded, web): tv still leads, on the other TV identity, and
// upstream's defaults ask neither web_embedded nor web_creator any more.
// Moombox's signed-in cascade follows the lead (constants.TVDowngradedClient)
// and keeps its web_embedded call and its Premium web_creator contributor,
// ranked as below.
//
// The ranking follows that tuple order where the two paths can be matched
// (owner decision, 2026-10-14): yt-dlp PICKS one client's response, while
// Moombox POOLS every client's formats and dedups by itag, so the ranking
// has to say which copy of a stream is best, and the answer is the copy
// upstream's first-seen rule would have kept. The authed cascade follows
// _DEFAULT_AUTHED_CLIENTS (tv_downgraded, web): tv leads, then the web
// family — the watch page IS the web client, and the web client is asked by
// API only when the page carried no response. web_embedded, asked only on an age gate or a sign-in
// gate since yt-dlp 7912b5ffb took it out of the signed-in defaults, keeps
// the level it had as their second client. The public cascade follows
// _DEFAULT_CLIENTS: tv leads.
// The two cascades never share a pool, so the two tv levels only need to sit
// right within their own. web_creator led upstream's premium tuple until
// 7912b5ffb; it is asked only as the fallback behind a lead with no formats,
// Premium or not, so it stays behind the web family.
//
// Until 2026-10-14 tv led the authed tier too, on the reading that upstream
// "ranks tv first" — the priority-field misreading above — and because its
// URLs need no GVS token. That never decided a download: the TV client was
// refused for signed-in sessions (constants.TVSamsungClient) and returned no
// formats, so every cookied recording came from the watch page's copy with
// a minted token. With TV answering again, tv-first would have moved every
// cookied install onto URLs from an identity upstream then ranked second;
// so web_embedded led from 2026-10-14 until upstream's ee2559128
// (2026-11-14) moved it behind tv and gave it the web family's GVS token
// policy, which this ranking follows. A tv winner carries no token-free
// shadow (below): it outranks the whole web family, web_embedded included,
// so a winner that carries a token-free shadow is a stream tv did not
// return, and its shadow is a cookieless copy. A live broadcast is rarely
// embeddable — web_embedded answers "unavailable" with no formats — so a
// live recording's winner was already the tv copy (verified 2026-10-14 on a
// cookied live extraction: 13 of 14 winners tv_auth).
//
// Where the tuple order is NOT followed: visionos. The public cascade asks
// it on every extraction, as the tuple does (since 2026-12-17; only behind
// an inadequate TV before), but by first-seen it would
// rank second on the public path, behind tv and ahead of web; here the
// cookieless clients stay the last-resort tier, because a cookieless client
// winning a same-itag tie is the 2026-08-15 incident this comment block
// opens with, and android_vr sits under selective enforcement with no token
// that applies to it. Save while no player JS challenge can be solved (the
// sidecar disabled or down and goja refusing the player, ruling RV-16):
// visionos is then pooled at
// AuthLevelVisionOSJSLess, ahead of every tier here, because every other
// client's copy needs the player JS (yt-dlp asks visionos alone then,
// _DEFAULT_JSLESS_CLIENTS; challenge_free.go's jslessState) — and so it is
// a token-free winner too, carrying a web-family copy as its TokenAlternate.
//
// Within the last-resort tier, VISIONOS sits above ANDROID_VR. That much IS
// monotone with upstream, which dropped android_vr from every default client
// tuple (its _base.py entry remains, noting all formats 403 since 2026-08-17)
// while keeping visionos in _DEFAULT_CLIENTS and making it the whole of
// _DEFAULT_JSLESS_CLIENTS: under selective enforcement a 403-dead android_vr
// URL must never displace a working visionos one.
//
// Within a tier the previous relative order is preserved: public watch-page
// formats still rank ahead of authenticated ones (audit I5).
//
// The token-free shadow (Format.TokenFreeAlternate). yt-dlp decides the GVS
// token BEFORE it deduplicates: a format skipped for a missing token never
// records its stream id, so the next client's copy of that stream is still
// first-seen. Moombox dedups first, by this ranking, and only learns that no
// token can be minted at download time — by which point the token-free copy
// would be gone. So when a stream's winner here comes from a client that
// requires the token (GvsTokenRequired), deduplicateFormats also keeps the
// lowest-level token-free copy of that stream as the winner's shadow, and the
// VOD missing_pot degrade swaps to it. A token-free winner — tv — carries no
// token-free shadow (it carries the token-carrying one, below), and it
// outranks the whole web family (web_embedded included) wherever it
// returned the stream, save one case: deduplicateFormats lets a copy a
// whole-file GET cannot fetch (Format.Segmented; a live adaptive one only
// outside live processing) lose to one that can, whatever their levels, and
// ranks each class's shadow the same way. So a web-family winner's shadow is
// a cookieless (visionos, android_vr) copy, or — where tv listed the stream
// segmented, the web family as a file, and no token-free
// client as one — that segmented copy, which the VOD path's whole-file
// re-filter leaves out again, failing the job clearly when no other file of
// the stream is left (DownloadVod). The shadow never changes which copy
// wins.
//
// The token-carrying shadow (Format.TokenAlternate) is its mirror. When a
// stream's winner comes from a client that needs no token — tv, the usual
// winner on both cascades — deduplicateFormats keeps the lowest-level copy
// of that stream from a client that DOES need one (web_embedded's, the
// watch page's, web_safari's or web's, whichever the cascade fetched with a
// URL) as the winner's TokenAlternate. It is for the VOD URL
// refresh's token fallback: a token-free stream whose URLs are refused long
// before their expiry is, after a fresh token-free URL with a minted token
// has been refused too — or at once, when its fresh token-free copy is
// visionos's or android_vr's, URLs that take no WebPO — moved onto this
// copy of the same file with that token (the worker's refreshVodURL). That
// is the field report's shape: a signed-in account without Premium,
// web_embedded holding no copy of the VOD, and every tv_auth URL refused at
// its first request, while a Premium account downloaded the same video.
// yt-dlp has no such copy — it downloads its first-seen one — but its web
// family's GVS policy is not_required_for_premium, so a Premium subscriber,
// who never sees the refusal, is exactly the account upstream exempts. A
// winner carries one shadow or the other, never both, and the copy never
// changes which wins.
const (
	// Public cascade: tv leads, as in _DEFAULT_CLIENTS. Its URLs need no GVS
	// token (GvsTokenRequired is false).
	AuthLevelTVPublic = 0
	// Authed cascade: tv leads, as in _DEFAULT_AUTHED_CLIENTS (tv_downgraded,
	// web since yt-dlp 7912b5ffb; tv_samsung, web_embedded, web before it).
	// tv needs no GVS token, so it carries no token-free
	// shadow — it carries the token-carrying one instead, when a web-family
	// client returned the stream too — and it outranks the web family.
	AuthLevelTVAuth = 1
	// web_embedded shares the web family's PO token policies since yt-dlp
	// ee2559128: its URLs need the GVS token (GvsTokenRequired), so a
	// web_embedded winner carries a token-free shadow like any web-family
	// one. It still ranks ahead of the rest of the family, as upstream asks
	// it before web.
	AuthLevelWebEmbedded = 2
	// The web family. The watch page IS the web client; web is asked by API
	// when the page carried no response, and web_safari by no cascade since
	// the signed-in one followed upstream (its level is kept for the pools
	// that predate that). Their URLs need the GVS token.
	AuthLevelWatchPagePublic = 3
	AuthLevelWatchPageAuth   = 4
	AuthLevelWebSafari       = 5
	AuthLevelWeb             = 6
	AuthLevelWebCreator      = 7
	// Last-resort tier: cookieless non-WebPO clients. VISIONOS ahead of
	// ANDROID_VR — see the block comment above.
	AuthLevelVisionOS  = 8
	AuthLevelAndroidVR = 9
	// ios_producer, the made-for-kids fallback (yt-dlp 7940e14e3): asked
	// only where visionos and android_vr refused, so it never meets their
	// copies; behind them all the same, upstream's `ios` being the lowest
	// base priority.
	AuthLevelIOSProducer = 10
	// mweb, the signed-in live extraction's extra client (yt-dlp 1cc573c4f).
	// Upstream ranks the mweb base under web and over android and ios; here
	// it sits behind every client an extraction asked before it, so a stream
	// another client returned keeps that copy, and mweb's own are a
	// web-family copy like any other (GvsTokenRequired).
	AuthLevelMWeb = 11
)

// GvsTokenRequired reports whether a URL from source — a Format.Source label
// (the client label collectFormats stamps) or a VideoInfo manifest source —
// takes the GVS PO token: the client's own policy, upstream's
// required/recommended, before the session and the stream are asked. It is
// Moombox's single GVS token policy: the VOD direct path, the live
// DASH/HLS/manifest-free strategies and the 403 re-mint all attach a minted
// token iff it answers true — whether a stream may go without one when none
// can be minted is GvsTokenMandatory's question — save one deliberate
// exception, the whole-file VOD refresh's token fallback, which tokenises a
// token-free stream once its URLs are refused long before their expiry, and
// may move it onto its TokenAlternate (the worker's refreshVodURL) — never
// putting a token on a visionos or android_vr URL, clients upstream binds no
// WebPO to (pot/utils.py's WEBPO_CLIENTS; the worker's takesNoWebPo). It
// mirrors the answer yt-dlp's per-client GVS_PO_TOKEN_POLICY gives
// (references/yt-dlp/yt_dlp/extractor/youtube/_base.py, WEB_PO_TOKEN_POLICIES
// and the per-client entries), label by label:
//
//   - watch_page, web, web_safari, web_creator, web_embedded: true. The WEB family's
//     HTTPS and DASH policy is required=True, recommended=True,
//     not_required_for_premium=True, so the token is attached whenever one
//     is minted — for a Premium session too, whose waiver only lets a
//     stream go without one (GvsTokenMandatory) — and the watch page IS the
//     web client. Its HLS policy is recommended rather than required, and
//     yt-dlp fetches and attaches a token there too, so the HLS gate asks
//     this same question.
//     web_embedded joined the family's policies in yt-dlp ee2559128
//     (#18051, closing #17989); it had had no entry before.
//
//   - tv_auth, tv_public: false. tv has no GVS_PO_TOKEN_POLICY entry
//     upstream, so the default applies (required=False) and yt-dlp fetches
//     no GVS token for it.
//
//   - visionos: false, for the same reason — no policy entry — and it is
//     not a WEBPO client either, so upstream never sends it a WebPO.
//
//   - android_vr, android_vr_dash_fallback: false. android_vr's policy is
//     required-unless-player-token and upstream attaches no WebPO to it (it
//     is not a WEBPO client); a WebPO on an android_vr URL is the 2026-08-15
//     403 cause the AuthLevel block names.
//
//   - mweb: true. Its entry is the web family's, premium waiver included.
//
//   - ios_producer: false. No policy entry, and not a WebPO client.
//
//   - android: false, and its https and DASH formats are never pooled: their
//     policy is required-unless-player-token for a client no provider here
//     mints for, so upstream skips them as missing a token. Its HLS master's
//     policy is recommended only, and rides bare.
//
// An empty or unrecognised label answers false: a URL nobody can attribute
// to a client that requires the token gets none.
func GvsTokenRequired(source string) bool {
	switch source {
	case "watch_page", "web", "web_safari", "web_creator", "web_embedded", "mweb":
		return true
	}
	return false
}

// GvsTokenMandatory reports whether a URL from source cannot be fetched
// without the GVS PO token, for a session isPremium says is or is not a
// Premium subscriber — yt-dlp's gvs_pot_required for the HTTPS and DASH
// protocols (_video.py:3267-3271): the client's policy is required
// (GvsTokenRequired), and not waived by not_required_for_premium, which the
// whole web family carries (_base.py:71-88, and web_creator's own entry at
// 165-190). A token-requiring URL with no token is what upstream calls
// missing_pot and skips (_video.py:3440-3442, 3746-3749); the strategies
// drop it for a token-free copy, or fail the setup (the worker's
// withoutGvsRequiredFormats and its callers). A Premium session's web-family
// URL is only recommended a token: one is attached when minted
// (GvsTokenRequired), and the URL goes out bare when none is. HLS is never
// mandatory — the web family's HLS policy is recommended only
// (_base.py:85-88) — so the HLS strategy never asks. An https format's own
// answer adds the itag 18 exemption (FormatGvsTokenMandatory).
func GvsTokenMandatory(source string, isPremium bool) bool {
	return GvsTokenRequired(source) && !isPremium
}

// FormatGvsTokenMandatory is GvsTokenMandatory for one format: upstream's
// require_po_token, `stream_id[0] not in ['18'] and gvs_pot_required(...)`
// (_video.py:3516-3518). The muxed 360p itag 18 is token-optional on every
// client — upstream still fetches and attaches a token for it when its
// policy recommends one (3519-3525, 3582-3583), and saves it bare when no
// token can be had — so it is never dropped from a missing_pot pool and its
// token is attached when minted (GvsTokenRequired) without being required.
// A nil format needs nothing.
func FormatGvsTokenMandatory(f *Format, isPremium bool) bool {
	return f != nil && f.Itag != 18 && GvsTokenMandatory(f.Source, isPremium)
}

// HasSplitAdaptiveFormats reports whether formats contains the split
// video + audio adaptive entries that make a manifest-free, &sq=N-segmented
// download viable: at least one audio-only AND one video-only entry
// (IsVideoOnly — a muxed format such as itag 18 is neither), both with a
// non-empty URL and NO contentLength.
//
// This is the canonical implementation of the predicate the worker exposes
// as HasManifestlessDashFormats, which delegates here — see that function
// for why the contentLength exclusion is load-bearing (feeding a whole-file
// URL to the &sq loop re-downloads the file forever).
//
// It lives in this package because the extraction cascade needs it too: a
// live response carrying these formats is already segment-addressable, so
// the cascade must not spend an extra round trip chasing a DASH manifest it
// will never read.
func HasSplitAdaptiveFormats(formats []Format) bool {
	hasAudio, hasVideo := false, false
	for i := range formats {
		f := &formats[i]
		if f.URL == "" || f.ContentLength != "" {
			continue
		}
		if f.IsAudio() {
			hasAudio = true
		} else if f.IsVideoOnly() {
			hasVideo = true
		}
		if hasAudio && hasVideo {
			return true
		}
	}
	return false
}

// IsVideoOnly reports whether f is a video rendition that carries no audio:
// an adaptive video-only stream, the half of a split pair. A muxed format —
// itag 18, whose mimeType names `avc1.42001E, mp4a.40.2` — is not one: it
// is the progressive file of formats[], which a contentLength-less listing
// (a post-live response can carry one) used to count as the video half of a
// manifest-free pair, handing a whole-file URL to the &sq loop that the
// contentLength rule exists to keep it from. The test is upstream's own:
// yt-dlp splits the mimeType's codecs into vcodec and acodec (parse_codecs,
// _video.py:3476-3484), and a stream with both is not single_stream. A
// mimeType that names no codecs at all reads as video-only, as it did before
// the test existed.
func (f *Format) IsVideoOnly() bool {
	if f.Width == nil || *f.Width <= 0 || f.IsAudio() {
		return false
	}
	_, codecs, named := strings.Cut(f.MimeType, "codecs=")
	return !named || !strings.Contains(codecs, ",")
}

// Segmented reports whether f is served only as &sq=N fragments, so that a
// whole-file GET of its URL answers with one fragment rather than the file —
// the moov-less "bare media fragment" the whole-file path rejects
// (engine/downloader_direct.go). Two kinds, the two yt-dlp's https pass
// skips (_video.py:3492-3507): an OTF stream (IsOTF), skipped always, and a
// live adaptive one (TargetDurationSec), skipped unless the stream needs
// live processing (post_live, or a live capture from its start). Either way
// only one without a contentLength: a format that states its length is a
// file, whatever else it says, and the whole-file path fetches it whole.
// That condition is Moombox's own narrowing — upstream's two skips read no
// length and drop both kinds whatever they state — kept because a stated
// contentLength is exactly what the whole-file path's Range requests need.
func (f *Format) Segmented() bool {
	return f.ContentLength == "" && (f.IsOTF || f.TargetDurationSec > 0)
}

// Sentinel values written by parsePlayerResponse when metadata is missing.
// mergeWatchPageMetadata inspects these to decide whether to overwrite with
// a source value; they must stay in sync with the strings produced in
// parsePlayerResponse.
const (
	UnknownTitleSentinel   = "Unknown Title"
	UnknownChannelSentinel = "Unknown Channel"
)

// SetStatus records s as the classification and sets the three bools derived
// from it in the same place, so they cannot disagree with it: IsLive for
// live, IsUpcoming for upcoming, IsPostLiveDVR for post_live, none otherwise.
// Every writer of StreamStatus goes through it.
func (v *VideoInfo) SetStatus(s StreamStatus) {
	v.StreamStatus = s
	v.IsLive = s == StreamLive
	v.IsUpcoming = s == StreamUpcoming
	v.IsPostLiveDVR = s == StreamPostLive
}

// NotYetLive reports whether the stream is still to begin: upcoming and not
// live. The worker's one reading of "a schedule still stands" — the found
// embed's start time and kind, a reschedule versus an actual start, the
// confirmation of a first schedule, a schedule probe's answer.
func (v *VideoInfo) NotYetLive() bool {
	return v.IsUpcoming && !v.IsLive
}
