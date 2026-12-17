// Package constants centralizes all hardcoded values used throughout Moombox.
package constants

import (
	"fmt"
	"math/rand/v2"
)

// ProjectRepoURL is the Moombox GitHub repository page — opened by the TUI's
// O G chord; the Web UI's version-indicator click mirrors it as
// GITHUB_REPO_URL in web/public/modules/update-indicator.js (keep the two in
// sync).
const ProjectRepoURL = "https://github.com/vampiricwulf/Moombox"

// =============================================================================
// HTTP CONSTANTS
// =============================================================================

// Chrome-major window for the randomized desktop Web UA. Keep in lockstep
// with yt-dlp's random_user_agent() range (utils/networking.py — 152-158 as
// of 2026-12, 91171a9d1) so live Google/Twitch endpoints never see an
// implausibly stale or not-yet-released browser. Bump both bounds when yt-dlp's window moves.
const (
	chromeMajorMin = 152
	chromeMajorMax = 158
)

// randomizedWebUA builds the desktop Web UA with a Chrome major picked
// randomly ONCE per process start (this runs during package init). Per-start
// randomization spreads Moombox installs across the same version window real
// Chrome users occupy — a single fixed pin makes every install fingerprint
// identically, so one flagged UA+behavior tuple degrades everyone at once
// (yt-dlp randomizes for the same reason). The value must stay fixed for the
// process lifetime: BotGuard's DOM shim reports it as navigator.userAgent
// while the HTTP layer sends it on every request, and those two views must
// never disagree.
func randomizedWebUA() string {
	major := chromeMajorMin + rand.IntN(chromeMajorMax-chromeMajorMin+1)
	return fmt.Sprintf("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", major)
}

// UserAgents contains User-Agent strings for different platforms.
var UserAgents = struct {
	Web       string
	WebSafari string
	Android   string
	AndroidVR string
	TV        string
	TVSamsung string
	VisionOS  string
	// IOSProducer and MWeb are yt-dlp's ios_producer and mweb strings
	// verbatim (_base.py).
	IOSProducer string
	MWeb        string
}{
	// Randomized per process start (see randomizedWebUA). This is the single
	// source of truth for the desktop Web UA — every other site references
	// it. The app UAs below stay PINNED: they embed app versions that must
	// exactly match the Innertube clientVersion each client config claims,
	// so randomizing them independently would create a contradictory
	// fingerprint rather than blend into one.
	Web:       randomizedWebUA(),
	WebSafari: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/15.5 Safari/605.1.15,gzip(gfe)",
	Android:   "com.google.android.youtube/21.26.364 (Linux; U; Android 11) gzip",
	AndroidVR: "com.google.android.apps.youtube.vr.oculus/1.65.10 (Linux; U; Android 12L; eureka-user Build/SQ3A.220605.009.A1) gzip",
	TV:        "Mozilla/5.0 (ChromiumStylePlatform) Cobalt/Version",
	// A 2016 Samsung Tizen set, per Samsung's own platform-information guide;
	// see TVSamsungClient.
	TVSamsung: "Mozilla/5.0 (SMART-TV; Linux; Tizen 2.4.0) AppleWebKit/538.1 (KHTML, like Gecko) Version/2.4.0 TV Safari/538.1",
	VisionOS:  "Mozilla/5.0 (Macintosh; Intel Mac OS X 15_7_3) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15",

	IOSProducer: "com.google.ios.youtubeproducer/0.147.945 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
	MWeb:        "Mozilla/5.0 (iPad; CPU OS 16_7_10 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/16.6 Mobile/15E148 Safari/604.1,gzip(gfe)",
}

// =============================================================================
// YOUTUBE URLS
// =============================================================================

// YouTubeURLs contains base URLs for YouTube services.
var YouTubeURLs = struct {
	Base  string
	API   string
	Watch string
	Embed string
}{
	Base:  "https://www.youtube.com",
	API:   "https://www.youtube.com/youtubei/v1",
	Watch: "https://www.youtube.com/watch",
	Embed: "https://www.youtube.com/embed",
}

// DefaultAPIKey is the default YouTube API key.
const DefaultAPIKey = "AIzaSyAO_FJ2SlqU8Q4STEHLGCilw_Y9_11qcW8"

// SignedOutYouTubePageCookie is the Cookie header of a YouTube page fetched
// with no cookie jar at all: the consent and language pair yt-dlp's jar
// carries for a session with no cookies of its own (_initialize_consent and
// _initialize_pref, yt_dlp/extractor/youtube/_base.py:675-692; SOCS=CAI
// since 378ae9f9f, #7774, hl since f3aa3c3f9, #1018, tz since 396a76f7b,
// #2402). It is what cookies.CookieJar.YouTubeConsentCookieHeader yields on
// an empty jar, and what the BotGuard sidecar's homepage fetch sends
// (HOMEPAGE_COOKIE, bgutil-sidecar/src/server.js), both pinned by
// TestSignedOutPageCookieIsTheEmptyJarsPair. It is for the pages that cannot
// reach the jar: internal/utils' channel-page read, which sits below
// internal/cookies in the import graph.
const SignedOutYouTubePageCookie = "PREF=hl=en&tz=UTC; SOCS=CAI"

// =============================================================================
// YOUTUBE CLIENT CONFIGURATIONS
// =============================================================================
//
// Where a client below stands in yt-dlp's default requested-client tuples
// (yt-dlp master, _video.py, as of 484e9d210, 2026-12-14):
//
//	_DEFAULT_CLIENTS         = (tv_samsung, visionos)
//	_DEFAULT_JSLESS_CLIENTS  = (visionos,)
//	_DEFAULT_AUTHED_CLIENTS  = (tv_downgraded, web)
//	_DEFAULT_PREMIUM_CLIENTS = (tv_downgraded, web)
//
// yt-dlp asks the premium tuple for a Premium subscriber, else the authed one
// for a signed-in session, else the jsless one when no JS runtime is
// available, else the default; and appends a client where a response calls
// for one: web_embedded on an age gate or a sign-in gate, web_creator behind
// an age-verification wall, ios_producer then web_embedded for a made-for-kids
// video the cookieless clients refuse, android (signed out) or mweb (signed
// in) for a live stream's HLS formats. How Moombox's format ranking follows
// them is the AuthLevel block in internal/youtube (types.go).
//
// Every Context states hl=en, timeZone=UTC and utcOffsetMinutes=0, the three
// fields yt-dlp's _extract_context forces into every Innertube context
// (_base.py:753-759; the zone since 396a76f7b, #2402, "Enforce UTC"):
// English reasons for the keyword classification, and
// times stated in UTC, the zone every stored time is in. The YouTube pages
// get the same language and zone from their PREF cookie
// (internal/cookies/page_cookies.go).
//
// A Context states userAgent exactly where yt-dlp's INNERTUBE_CONTEXT.client
// does — web_safari, tv_samsung, visionos and android_vr (_base.py:116,
// 238, 303, 374) — and always as the client's own UserAgent, so the body and
// the User-Agent header cannot disagree. web and web_creator state none
// upstream (their header UA comes from yt-dlp's default), and none here.
// Upstream's web_embedded states the Safari UA (_base.py, c7fb478d2), as
// here, and so do mweb, android and ios_producer their own. tv_downgraded
// states the bare Cobalt one (_base.py), as here.
//
// The table is the fallback: a client that has a config page
// (YouTubeClientConfig.ConfigPage) sends the context that page stated, and
// the version with it, whenever the page could be read (youtube's
// clientContext; yt-dlp's _extract_context and _extract_client_version).

// YouTubeClientConfig holds configuration for a YouTube API client.
type YouTubeClientConfig struct {
	ClientName    string
	ClientVersion string
	ClientID      string
	UserAgent     string
	Context       map[string]any
	// ForceSTSV8 is yt-dlp's FORCE_STS_SUFFIX '001' (2dac3f3f7, #18199; named
	// FORCE_STS_V8 until 4a30f99a1): YouTube
	// answers this client only when its player call states the eight-digit
	// signature timestamp of a `tcl` player variant, and refuses a five-digit
	// one with "The page needs to be reloaded". Its call goes out on the
	// `tcl` variant of the extraction's player (youtube's playerForClient).
	// Upstream marks tv, tv_downgraded and tv_simply; re-evaluate it on any
	// change to the client's Context, as upstream's own note says.
	ForceSTSV8 bool
	// ConfigPage is the page yt-dlp's _download_ytcfg reads this client's
	// config off (_base.py), "" for a client that has none (the app clients,
	// and web_embedded, whose page is the video's own embed page). The
	// client's player call takes its player JS URL from that page's ytcfg,
	// ahead of the watch page's, and — unless DiscardFetchedConfig — its
	// Innertube context, client version and signature timestamp too
	// (youtube's clientConfig).
	ConfigPage string
	// DiscardFetchedConfig is yt-dlp's DISCARD_FETCHED_CONFIG: the page is
	// read for the player URL alone and the rest discarded, because taking
	// its context would bump the clientVersion these downgraded identities
	// exist to hold.
	DiscardFetchedConfig bool
	// RequireAuth is yt-dlp's REQUIRE_AUTH: the client asks every video to
	// be signed in for, and its config page is not read without a session.
	RequireAuth bool
	// WebpageClient marks the client whose config page is the watch page
	// itself (yt-dlp's webpage_client, web): its calls take the context and
	// version the extraction's own watch page stated.
	WebpageClient bool
}

// The config pages of yt-dlp's _download_ytcfg (_base.py).
const (
	ConfigPageWeb        = "https://www.youtube.com"
	ConfigPageTV         = "https://www.youtube.com/tv"
	ConfigPageWebCreator = "https://studio.youtube.com"
	ConfigPageMWeb       = "https://m.youtube.com"
)

// TVSamsungClient is the lead client of a signed-out extraction and of the
// authenticated status probe: TVHTML5 identifying itself as a 2016 Samsung
// Tizen set (yt-dlp's tv_samsung, #17723; first of _DEFAULT_CLIENTS since
// #17805). It led the signed-in cascade too until upstream moved that to
// tv_downgraded (7912b5ffb, #18187; TVDowngradedClient). Unlike the bare
// TVHTML5 identity it is answered on a five-digit STS as well as an
// eight-digit one (checked signed out, 2026-12-10); the device fields are
// what YouTube keys on, and they are sent in the Innertube context as well
// as the User-Agent.
var TVSamsungClient = YouTubeClientConfig{
	ClientName:    "TVHTML5",
	ClientVersion: "5.20260707",
	ClientID:      "7",
	UserAgent:     UserAgents.TVSamsung,
	ConfigPage:    ConfigPageTV,
	// Read for the player URL alone, as upstream's tv_samsung.
	DiscardFetchedConfig: true,
	Context: map[string]any{
		"clientName":    "TVHTML5",
		"clientVersion": "5.20260707",
		"deviceMake":    "Samsung",
		"deviceModel":   "UKS9800",
		"userAgent":     UserAgents.TVSamsung,
		"osName":        "Tizen",
		"osVersion":     "2.4.0",
		"hl":            "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// TVDowngradedClient is TVHTML5 under the bare Cobalt identity — yt-dlp's
// tv_downgraded, the lead client of a signed-in extraction, Premium or not
// (_DEFAULT_AUTHED_CLIENTS and _DEFAULT_PREMIUM_CLIENTS since 7912b5ffb,
// #18187). YouTube forces this identity onto the `tcl` player variants: a
// call stating a five-digit STS is answered "The page needs to be reloaded"
// with no formats, one stating the `tcl` player's eight-digit STS is answered
// in full (checked signed out, 2026-12-10), which is what ForceSTSV8 has
// every call of it state.
var TVDowngradedClient = YouTubeClientConfig{
	ClientName:    "TVHTML5",
	ClientVersion: "5.20260707",
	ClientID:      "7",
	UserAgent:     UserAgents.TV,
	ForceSTSV8:    true,
	ConfigPage:    ConfigPageTV,
	// Read for the player URL alone, as upstream's tv_downgraded.
	DiscardFetchedConfig: true,
	Context: map[string]any{
		"clientName":    "TVHTML5",
		"clientVersion": "5.20260707",
		"userAgent":     UserAgents.TV,
		"hl":            "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// WebCreatorClient is a fallback for member content.
var WebCreatorClient = YouTubeClientConfig{
	ClientName:    "WEB_CREATOR",
	ClientVersion: "1.20260708.06.00",
	ClientID:      "62",
	UserAgent:     UserAgents.Web,
	ConfigPage:    ConfigPageWebCreator,
	RequireAuth:   true,
	Context: map[string]any{
		"clientName":    "WEB_CREATOR",
		"clientVersion": "1.20260708.06.00",
		"hl":            "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// WebClient is for watch page fetching.
var WebClient = YouTubeClientConfig{
	ClientName:    "WEB",
	ClientVersion: "2.20260708.00.00",
	ClientID:      "1",
	UserAgent:     UserAgents.Web,
	WebpageClient: true,
	Context: map[string]any{
		"clientName":    "WEB",
		"clientVersion": "2.20260708.00.00",
		"hl":            "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// WebSafariClient is the WEB client with Safari UA, the client of the date
// and schedule probes. It was the signed-in cascade's web call too, until
// that followed upstream's `web` — the watch page's own response (see
// GetVideoInfoAuthenticated). Returns pre-merged HLS formats. Since 2026-07 YouTube only serves those
// HLS formats to some logged-in or "trusted" sessions (yt-dlp demoted
// web_safari from its defaults for this reason, 69ea20006); logged-out
// sessions get the same adaptive formats a plain WEB client would.
//
// Its UA is yt-dlp's web_safari string verbatim (_base.py:116), Version/15.5
// and the ",gzip(gfe)" tail included — it was Version/17.6 with no tail — and
// it is the User-Agent header and the context's client.userAgent alike, as
// generate_api_headers reads the header off that context (_base.py:997).
var WebSafariClient = YouTubeClientConfig{
	ClientName:    "WEB",
	ClientVersion: "2.20260708.00.00",
	ClientID:      "1",
	UserAgent:     UserAgents.WebSafari,
	ConfigPage:    ConfigPageWeb,
	Context: map[string]any{
		"clientName":    "WEB",
		"clientVersion": "2.20260708.00.00",
		"userAgent":     UserAgents.WebSafari,
		"hl":            "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// WebEmbeddedClient is for age-restricted content via embedded player.
// Uses a non-YouTube embedUrl per yt-dlp requirements.
//
// Under Safari's UA, header and context alike, since yt-dlp c7fb478d2
// (#17684, for #17666): some sessions answer web_embedded with SABR alone —
// no URL on any format but the muxed itag 18 — and the Safari identity gets
// the pre-merged HLS formats (91-96) back, as it does for web_safari. Its
// config page is the video's own embed page (fetchWithEmbedded), so it names
// no ConfigPage.
var WebEmbeddedClient = YouTubeClientConfig{
	ClientName:    "WEB_EMBEDDED_PLAYER",
	ClientVersion: "2.20260708.00.00",
	ClientID:      "56",
	UserAgent:     UserAgents.WebSafari,
	Context: map[string]any{
		"clientName":    "WEB_EMBEDDED_PLAYER",
		"clientVersion": "2.20260708.00.00",
		"userAgent":     UserAgents.WebSafari,
		"hl":            "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// VisionOSClient is in yt-dlp's cookieless defaults since 2026.08.19
// (dae52d838 removed android_vr from every default list): second in
// _DEFAULT_CLIENTS, behind tv_samsung, and the whole of
// _DEFAULT_JSLESS_CLIENTS, the tuple for an install with no JS runtime.
// Cookieless, no JS player required, no PO-token policy. Serves direct-URL
// adaptive formats for VODs and HLS for live — verified 2026-08-24 that it
// does NOT return dashManifestUrl for live streams, so it cannot replace
// ANDROID_VR as the live-DASH enrichment source. Caveat per upstream: "Made
// for kids" videos aren't available.
var VisionOSClient = YouTubeClientConfig{
	ClientName:    "VISIONOS",
	ClientVersion: "1.02",
	ClientID:      "101",
	UserAgent:     UserAgents.VisionOS,
	Context: map[string]any{
		"clientName":    "VISIONOS",
		"clientVersion": "1.02",
		"deviceMake":    "Apple",
		"deviceModel":   "RealityDevice17,1",
		"userAgent":     UserAgents.VisionOS,
		"osName":        "visionOS",
		"osVersion":     "26.5.23O471",
		// hl is not in yt-dlp's visionos entry because build_innertube_clients
		// applies `setdefault('hl', 'en')` to EVERY client. It is not optional
		// here: classifyStream matches English substrings in playability
		// reasons ("member", "age", "private", "live event will begin", …), so
		// a localized response misclassifies the stream.
		"hl": "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// AndroidVRClient is for status probes and as a live-DASH / VOD-format
// fallback without cookies.
// clientVersion is deliberately held at 1.65.10 — versions >1.65 may return
// SABR-only streams (yt-dlp keeps the same pin). yt-dlp reports escalating
// enforcement: intermittent/selective PO-token enforcement on non-HLS formats
// since 2026-07 (69ea20006), and "ALL formats (including live HLS and itag
// 18) are 403'd" since 2026-08-17 (dae52d838 removed it from every default
// client list). Verified 2026-08-24 from this vantage that the player API,
// live DASH manifests+segments, and VOD format URLs all still work — the
// enforcement is selective, not universal. The probe keeps using it (the
// player response itself is unaffected), VISIONOS now leads the VOD-format
// fallbacks, and this client remains the only cookieless source of live
// dashManifestUrl (VISIONOS is HLS-only for live), so the DASH enrichment
// fallback stays here until enforcement or a replacement forces a change.
var AndroidVRClient = YouTubeClientConfig{
	ClientName:    "ANDROID_VR",
	ClientVersion: "1.65.10",
	ClientID:      "28",
	UserAgent:     UserAgents.AndroidVR,
	Context: map[string]any{
		"clientName":        "ANDROID_VR",
		"clientVersion":     "1.65.10",
		"androidSdkVersion": 32,
		"osName":            "Android",
		"osVersion":         "12L",
		"deviceMake":        "Oculus",
		"deviceModel":       "Quest 3",
		"userAgent":         UserAgents.AndroidVR,
		// See VisionOSClient for why hl is mandatory rather than cosmetic.
		// It matters most on THIS client: ANDROID_VR serves ProbeVideoStatus,
		// whose playability reason is what classifyStream reads, so without
		// it a non-English locale misclassifies every probed stream.
		"hl": "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// IOSProducerClient is yt-dlp's ios_producer (7940e14e3, #17866): the
// YouTube Studio app for iOS, asked for a "made for kids" video the
// cookieless clients refuse, which neither visionos nor android_vr serves
// (yt-dlp says so above each). Cookieless, no JS player, no PO-token policy;
// upstream notes that only H.264 and mp4a formats are available with it.
var IOSProducerClient = YouTubeClientConfig{
	ClientName:    "IOS_PRODUCER",
	ClientVersion: "0.147.945",
	ClientID:      "92",
	UserAgent:     UserAgents.IOSProducer,
	Context: map[string]any{
		"clientName":    "IOS_PRODUCER",
		"clientVersion": "0.147.945",
		"deviceMake":    "Apple",
		"deviceModel":   "iPhone16,2",
		"userAgent":     UserAgents.IOSProducer,
		"osName":        "iPhone",
		"osVersion":     "18.3.2.22D82",
		"hl":            "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// AndroidClient is yt-dlp's android, the YouTube app for Android: asked on a
// signed-out extraction of a live stream for its muxed HLS formats
// (1cc573c4f, #18251). Cookieless, no JS player. Its https and DASH formats
// require a GVS PO token no provider here mints for it (it is not a WebPO
// client), so only its HLS master is taken; that one's policy is recommended,
// not required.
var AndroidClient = YouTubeClientConfig{
	ClientName:    "ANDROID",
	ClientVersion: "21.26.364",
	ClientID:      "3",
	UserAgent:     UserAgents.Android,
	Context: map[string]any{
		"clientName":        "ANDROID",
		"clientVersion":     "21.26.364",
		"androidSdkVersion": 30,
		"userAgent":         UserAgents.Android,
		"osName":            "Android",
		"osVersion":         "11",
		"hl":                "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// MWebClient is yt-dlp's mweb, the mobile web client under an iPad's Safari:
// asked on a signed-in extraction of a live stream for its muxed HLS formats
// (1cc573c4f, #18251), where android cannot be (it takes no cookies). It
// takes a JS player and the web family's PO token policies.
var MWebClient = YouTubeClientConfig{
	ClientName:    "MWEB",
	ClientVersion: "2.20260708.05.00",
	ClientID:      "2",
	UserAgent:     UserAgents.MWeb,
	ConfigPage:    ConfigPageMWeb,
	Context: map[string]any{
		"clientName":    "MWEB",
		"clientVersion": "2.20260708.05.00",
		"userAgent":     UserAgents.MWeb,
		"hl":            "en",

		"timeZone":         "UTC",
		"utcOffsetMinutes": 0,
	},
}

// =============================================================================
// TWITCH CONSTANTS
// =============================================================================

// TwitchURLs contains base URLs for Twitch services.
var TwitchURLs = struct {
	GQL           string
	UsherLive     string
	UsherVOD      string
	PreviewCDN    string
	IRCWS         string
	OAuthValidate string
}{
	GQL:           "https://gql.twitch.tv/gql",
	UsherLive:     "https://usher.ttvnw.net/api/channel/hls",
	UsherVOD:      "https://usher.ttvnw.net/vod",
	PreviewCDN:    "https://static-cdn.jtvnw.net/previews-ttv",
	IRCWS:         "wss://irc-ws.chat.twitch.tv:443",
	OAuthValidate: "https://id.twitch.tv/oauth2/validate",
}

// TwitchGQLClientID is the public GQL Client-ID.
//
// This is the *classic* Twitch web Client-ID. Upstream yt-dlp now defaults
// to "ue6666qo983tsx6so1t0vnawi233wa" (see references/yt-dlp twitch.py
// _CLIENT_ID), driven by integrity-token enforcement on the old ID. The
// classic ID still works for our persisted queries and Usher access tokens
// today, but if Twitch tightens GQL access this is the first thing to
// rotate. Audit-finding #9. An install can now rotate it without a release:
// `[twitch] client_id` in config.toml overrides it (twitch.SetClientID, G70),
// as yt-dlp's `--extractor-args twitch:client_id=` overrides its _CLIENT_ID.
const TwitchGQLClientID = "kimne78kx3ncx6brgo4mv6wki5h1ko"

// TwitchGQLHashes contains persisted query hashes for Twitch GQL.
//
// Last verified against references/yt-dlp twitch.py _OPERATION_HASHES on
// 2026-04-23. When syncing yt-dlp, diff the four hashes below against
// upstream and bump as needed — Twitch invalidates persisted queries on
// schema changes, so a stale hash returns a "PersistedQueryNotFound"
// error and breaks the relevant code path silently. Audit-finding #33.
//
// VideoPlayerChapterSelectButtonVideo (a VOD's moments, its chapters) and
// FilterableVideoTowerVideos (a channel's video list, which finds a live
// broadcast's archive VOD) were added 2026-10-31 from the same table at
// b77c9304e, for the chapter port (owner decision D23). CollectionSideBar (a
// collection's videos, /collections/<id>) was added 2026-10-31 from the same
// table, for the VOD discovery port (owner decision D18).
//
// ChannelCollectionsContent (a channel's collections, /<ch>/videos?filter=
// collections — TwitchVideosCollectionsIE) was added 2026-10-31 from the same
// table at b77c9304e, so the collection list queues each collection's VODs
// (owner decision FE-27).
//
// ShareClipRenderStatus (one clip: its metadata and signed MP4 renditions)
// and ClipsCards__User (a channel's clip list) were added 2026-10-31 from the
// same table at b77c9304e, for clip jobs (owner decision D26). yt-dlp
// re-hashed ShareClipRenderStatus three times in 14 months: these two lines
// are the one place a re-hash is applied, and a stale one fails the job with
// "Twitch changed its clip API (<op>); update Moombox"
// (twitch.ClipAPIChangedError), never a generic error.
var TwitchGQLHashes = struct {
	StreamMetadata                      string
	ComscoreStreamingQuery              string
	VideoMetadata                       string
	VideoCommentsByOffsetOrCursor       string
	VideoPlayerChapterSelectButtonVideo string
	FilterableVideoTowerVideos          string
	CollectionSideBar                   string
	ChannelCollectionsContent           string
	ShareClipRenderStatus               string
	ClipsCardsUser                      string
}{
	StreamMetadata:                      "ad022ca32220d5523d03a23cbcb5beaa1e0999889c1f8f78f9f2520dafb5cae6",
	ComscoreStreamingQuery:              "e1edae8122517d013405f237ffcc124515dc6ded82480a88daef69c83b53ac01",
	VideoMetadata:                       "45111672eea2e507f8ba44d101a61862f9c56b11dee09a15634cb75cb9b9084d",
	VideoCommentsByOffsetOrCursor:       "b70a3591ff0f4e0313d126c6a1502d79a1c02baebb288227c582044aa76adf6a",
	VideoPlayerChapterSelectButtonVideo: "71835d5ef425e154bf282453a926d99b328cdc5e32f36d3a209d0f4778b41203",
	FilterableVideoTowerVideos:          "67004f7881e65c297936f32c75246470629557a393788fb5a69d6d9a25a8fd5f",
	CollectionSideBar:                   "016e1e4ccee0eb4698eb3bf1a04dc1c077fb746c78c82bac9a8f0289658fbd1a",
	ChannelCollectionsContent:           "5247910a19b1cd2b760939bf4cba4dcbd3d13bdf8c266decd16956f6ef814077",
	ShareClipRenderStatus:               "2db6a3b20eabf510bd3cf465ae2408834b59eb6b8af89ca73ab1486cacecfb63",
	ClipsCardsUser:                      "1cd671bfa12cec480499c087319f26d21925e9695d1f80225aae6a4354f23088",
}

// TwitchEmoteAPIs contains third-party emote API endpoints.
//
// The per-channel endpoints take a Twitch channel ID as a further path
// segment; the global ones are fetched as they are (internal/twitch/emotes.go
// and emotes_global.go).
var TwitchEmoteAPIs = struct {
	BTTVChannel   string
	FFZChannel    string
	SevenTVUser   string
	BTTVGlobal    string
	FFZGlobal     string
	SevenTVGlobal string
}{
	BTTVGlobal:    "https://api.betterttv.net/3/cached/emotes/global",
	FFZGlobal:     "https://api.frankerfacez.com/v1/set/global",
	SevenTVGlobal: "https://7tv.io/v3/emote-sets/global",
	BTTVChannel:   "https://api.betterttv.net/3/cached/users/twitch",
	FFZChannel:    "https://api.frankerfacez.com/v1/room/id",
	SevenTVUser:   "https://7tv.io/v3/users/twitch",
}

// =============================================================================
// DOWNLOAD CONSTANTS
// =============================================================================

const (
	// DownloadChunkSize is 5 MB — VOD Range-request chunk size used by
	// internal/engine/downloader_direct.go. Only shared constant that is still
	// actively consumed from this package; the rest of the earlier catalog was
	// aspirational and has been removed in favour of consumers owning their own
	// values.
	DownloadChunkSize = 5 * 1024 * 1024
)

// MaxImportUploadBytes caps an archive import's upload, the whole request
// body of POST /api/import: the server refuses a larger one (413), and both
// clients refuse a file over it before sending a byte — the TUI's A Z by
// this constant, the dashboard by the importMaxBytes /api/status carries.
const MaxImportUploadBytes = 500 << 20
