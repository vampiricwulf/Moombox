package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/vampiricwulf/Moombox/internal/botguard"
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

var (
	// jsURLRegex matches the JSON field holding the player script URL.
	// YouTube has historically used several names for the same value
	// ("jsUrl", "PLAYER_JS_URL", and more recently "scriptSrc"); match any
	// of them so a rename doesn't quietly disable cipher compilation.
	jsURLRegex = regexp.MustCompile(`"(?:jsUrl|PLAYER_JS_URL|scriptSrc)":"([^"]+)"`)
	// visitorDataRegex matches both the camel-case form seen on watch pages
	// and the snake-case form the homepage has historically used. Kept in
	// sync with service.go's homepage extraction so a single rename only
	// has to be edited in one place.
	visitorDataRegex      = regexp.MustCompile(`"(?:visitorData|visitor_data)":"([^"]+)"`)
	sessionIndexRegex     = regexp.MustCompile(`"SESSION_INDEX":"?(\d+)"?`)
	delegatedSessionRegex = regexp.MustCompile(`"DELEGATED_SESSION_ID":"([^"]+)"`)
	// The account's datasync id has two spellings, and yt-dlp reads both
	// (_extract_data_sync_id, _base.py:929-939): ytcfg's DATASYNC_ID, and the
	// responseContext.mainAppWebResponseContext.datasyncId of an Innertube
	// response (ytInitialData's and ytInitialPlayerResponse's on a page). It
	// reads ytcfg first, so ytcfgDataSyncIDRegex is tried first (dataSyncID).
	ytcfgDataSyncIDRegex = regexp.MustCompile(`"DATASYNC_ID":"([^"]+)"`)
	dataSyncIDRegex      = regexp.MustCompile(`"datasyncId":"([^"]+)"`)
	// userSessionIDRegex is ytcfg's USER_SESSION_ID, which yt-dlp prefers to
	// the datasync id's user half (_extract_user_session_id, _base.py:917-927).
	userSessionIDRegex = regexp.MustCompile(`"USER_SESSION_ID":"([^"]+)"`)
	// ytcfgSTSRegex is ytcfg's "STS" (the player's signature timestamp).
	// The quote before the key is a JSON quote, not a backslash-escaped one,
	// so a description or title carrying the text cannot match it.
	ytcfgSTSRegex = regexp.MustCompile(`"STS":(\d+)`)
	// ytcfg's INNERTUBE_CLIENT_VERSION and INNERTUBE_CONTEXT_CLIENT_NAME,
	// which yt-dlp's generate_api_headers reads for the two X-YouTube-Client
	// headers (_base.py), and the anchor of its INNERTUBE_CONTEXT object.
	ytcfgClientVersionRegex = regexp.MustCompile(`"INNERTUBE_CLIENT_VERSION":"([^"]+)"`)
	ytcfgClientNameIDRegex  = regexp.MustCompile(`"INNERTUBE_CONTEXT_CLIENT_NAME":(\d+)`)
	innertubeContextAnchors = []*regexp.Regexp{regexp.MustCompile(`"INNERTUBE_CONTEXT"\s*:\s*\{`)}
	// gvsBindVideoIDRegex detects the html5_generate_content_po_token
	// experiment inside WEB_PLAYER_CONTEXT_CONFIGS' serializedExperimentFlags.
	// Those flags are a query string embedded in a JSON string, so '=' arrives
	// backslash-u-escaped on real pages (verified 2026-08-15); accept the
	// escaped and literal forms.
	gvsBindVideoIDRegex = regexp.MustCompile(`html5_generate_content_po_token(?:=|\\u003d)true`)
	// embeddedPlayerConfigRegex ends on the opening brace of the embedded
	// player's config, which extractEncryptedHostFlags scans to its close.
	embeddedPlayerConfigRegex = regexp.MustCompile(`"WEB_PLAYER_CONTEXT_CONFIG_ID_EMBEDDED_PLAYER"\s*:\s*\{`)
	// Assignment-PREFIX anchors for ytInitialPlayerResponse. Each pattern
	// ends ON the opening brace; the object's extent then comes from
	// utils.ScanBalancedJSONObject, never from the regex.
	//
	// These used to end in a lazy `({.+?});`, which stops at the first `};`
	// anywhere in the page. A shortDescription carrying `};` (a code sample,
	// an emoticon) therefore yielded unbalanced JSON — and because all three
	// patterns shared the flaw, all three failed identically, leaving
	// PlayerResponse nil. That silently costs the watch page's
	// ScheduledStartTime (the reschedule source) and its format pool, with
	// nothing in the log to distinguish it from "the page had no player
	// response". Same failure and same fix as ytAtNOpenRe in internal/botguard.
	//
	// Order is load-bearing and unchanged: the `var` form, then the
	// window-property form (whose `"]` means the bare anchor cannot match
	// it), then the bare form.
	playerResponseAnchors = []*regexp.Regexp{
		regexp.MustCompile(`var ytInitialPlayerResponse\s*=\s*\{`),
		regexp.MustCompile(`window\["ytInitialPlayerResponse"\]\s*=\s*\{`),
		regexp.MustCompile(`ytInitialPlayerResponse\s*=\s*\{`),
	}
)

// WatchPageResult contains data extracted from a YouTube watch page.
//
// The raw HTML is intentionally NOT a field. Watch-page responses for popular
// live streams routinely exceed 5 MB, and quality-monitor polling fetches the
// page every interval — keeping HTML on the result struct produced a ~5 MB/min
// leak (every poll's HTML pinned in the heap, observed in pprof). All
// downstream needs (ytcfg fields, player response, chat continuation) are
// extracted at parse time so the response body can be GC'd as soon as
// FetchWatchPage returns.
type WatchPageResult struct {
	// reply is the page's HTTP reply with this page's own session verdict,
	// for the caller that fetched it with the jar's session to offer to the
	// cookie store (Auth.OfferReply). It holds the cookies the page renewed
	// behind a pointer and prints as counts (cookies.YouTubeReply).
	reply cookies.YouTubeReply
	// setCookies is the cookies the page's reply set, as a Cookie header
	// fragment (replySetCookies). A signed-out extraction sends them with
	// the embed page's fetch, so YouTube serves both pages to one visitor
	// (PlayerAPI.embedPageCookieHeader). Never logged.
	setCookies string

	Ytcfg *YtcfgData
	// FetchedAt is when this page's bytes arrived. It is what bounds the age
	// of the chat continuation the page carried (ChatSource.Usable): stamping
	// that at the END of an extraction instead measured the two-minute window
	// from up to tens of seconds later than the page's real age, which is the
	// wrong direction — it trusts a token for longer than it should
	// (close-review Finding 10). Zero when a caller synthesized the result
	// after a failed fetch; consumers fall back to their own clock.
	FetchedAt time.Time
	// SessionAuth is YouTube's own verdict on whether this fetch was a
	// signed-in session. The zero value is SessionAuthUnknown, which is what
	// callers that synthesize a WatchPageResult after a failed fetch get for
	// free — and what watchPageSessionAuth returns for a 200 that is not a
	// recognisable watch-page shell. Neither "we never saw a page" nor "we
	// saw something we can't read" may be reported as "logged out": that
	// verdict is now printed to the user as "your cookies are dead".
	SessionAuth SessionAuthState
	// Credentialed is set by the authenticated cascade, on a fetched page and a
	// synthesized one alike: it holds the jar's auth cookies, and asked with
	// them. Stamped as VideoInfo.SessionCredentialed.
	Credentialed bool
	// IsPremium is yt-dlp's _is_premium_subscriber (_video.py:3899-3908): the
	// page's ytInitialData topbar logo is YouTube Premium's —
	// topbar.desktopTopbarRenderer.logo.topbarLogoRenderer carries iconImage
	// iconType YOUTUBE_PREMIUM_LOGO, or a tooltip that says "premium". Read
	// only off a page YouTube answered as signed in (SessionAuthLoggedIn), as
	// upstream reads it only when authenticated: a signed-out page never
	// claims Premium, whatever its topbar shows. See extractPremiumSubscriber.
	IsPremium bool
	// MadeForKids is yt-dlp's `'made for kids' in webpage` (_video.py, the
	// made-for-kids fallback of 7940e14e3): the page's text says so
	// somewhere. It is what sends an extraction whose cookieless clients
	// were refused to ios_producer (tryCookielessFallbacks).
	MadeForKids      bool
	PlayerResponse   map[string]any
	ChatContinuation string
	ChatIsReplay     bool
	// ChatErr captures any failure encountered while extracting the chat
	// continuation token. Non-nil + empty ChatContinuation means "no chat
	// available" with diagnostic context for the caller's debug log.
	ChatErr error
	// AttestationChallenge is the compact JSON of the BotGuard bgChallenge
	// YouTube embedded in this page load via window.ytAtN(...) — the session's
	// own attestation challenge (moonarchive 96344fe parity). Empty when the
	// page did not carry one or it failed to parse.
	//
	// NOT used to mint anything. The challenge-sourced GVS mint it was
	// extracted for was deleted by owner ruling R1 (2026-09-15); the field's
	// only readers are the two "no attestation challenge from watch page"
	// Debug lines in player_api_strategy.go, which test it for emptiness and
	// report AttestationReason. It is kept deliberately (that same ruling) so
	// restoring the path is a one-line call, and because the reason string
	// beside it is the diagnostic a premiere's 403s would be read from.
	AttestationChallenge string
	// AttestationReason names WHY AttestationChallenge is empty
	// (botguard.ChallengeFromPage). A genuine absence and a silently-broken
	// extractor both yield "", and this feature exists to diagnose 403s — so
	// the two must be distinguishable in a log line. It quotes nothing of the
	// page but the name of a refused script host.
	AttestationReason string
}

// isConsentRedirect reports whether a watch-page fetch's FINAL URL (after
// redirects) landed on the EU consent interstitial (consent.youtube.com /
// consent.google.com). The interstitial answers 200 with none of the
// watch-page payloads, so extraction would silently yield an empty ytcfg —
// no visitorData, PlayerURL, STS, or PO token — with nothing in the log.
// Mirrors the chat API's detection (audit chat.md C14).
func isConsentRedirect(resp *http.Response) bool {
	return resp != nil && resp.Request != nil && resp.Request.URL != nil &&
		strings.HasPrefix(resp.Request.URL.Host, "consent.")
}

// watchPageURL builds the watch-page URL. bpctr and has_verified are yt-dlp's
// age-gate bypass pair (_video.py:3809, `query = {'bpctr': '9999999999',
// 'has_verified': '1'}`): without them an age-restricted video answers with
// the age-gate shell instead of the page, so its embedded player response —
// the watch-page ScheduledStartTime source and the WatchPage format tier —
// is lost for exactly the videos that need every source they can get.
func watchPageURL(videoID string) string {
	return fmt.Sprintf("%s?v=%s&bpctr=9999999999&has_verified=1", constants.YouTubeURLs.Watch, videoID)
}

// FetchWatchPage fetches and parses a YouTube watch page.
//
// The fetch is retried (fetchYouTubePage): yt-dlp downloads the watch page
// through _download_webpage_with_retries (_video.py:3815-3819), and a single
// attempt here meant one connection reset or 5xx at go-live cost the whole
// extraction its player URL, STS, visitor data, session verdict and chat
// continuation (audit G13).
// madeForKidsMark is the text upstream looks a watch page over for.
var madeForKidsMark = []byte("made for kids")

func FetchWatchPage(ctx context.Context, videoID string, cookieHeader string) (*WatchPageResult, error) {
	url := watchPageURL(videoID)

	headers := map[string]string{
		"User-Agent":      constants.UserAgents.Web,
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8",
		"Accept-Language": "en-US,en;q=0.5",
	}
	if cookieHeader != "" {
		headers["Cookie"] = cookieHeader
	}

	ctx, setCookies := withSetCookieSink(ctx)
	body, reply, err := fetchYouTubePage(ctx, "watch page", url, 30*time.Second, headers, utils.MaxFetchBodySize)
	if err != nil {
		return nil, err
	}
	// Stamped here, at the instant the page's bytes exist — not at the end of
	// the extraction that consumes them (close-review Finding 10).
	fetchedAt := time.Now()

	// No string(body) here: every extractor below reads the page as bytes,
	// so the ~1-5 MB copy this used to make on every watch-page fetch —
	// monitor polls and quality probes included — is gone.
	sessionAuth := watchPageSessionAuth(body)
	// A second, typed pass over ytInitialData for the topbar alone, on a
	// signed-in page only (WatchPageResult.IsPremium).
	isPremium := sessionAuth == SessionAuthLoggedIn && extractPremiumSubscriber(body)

	ytcfg, playerResponse := extractYtcfgAndPlayerResponse(body)
	// The page's LOGGED_IN verdict, carried on the ytcfg the player calls'
	// headers are built from (YtcfgData.LoginState).
	ytcfg.LoginState = sessionAuth
	chatContinuation, chatIsReplay, chatErr := extractChatContinuation(body)
	attestationChallenge, attestationReason := botguard.ChallengeFromPage(body)

	return &WatchPageResult{
		reply:                reply.From("watch page", pageReplyClient, replyVerdict(sessionAuth)),
		setCookies:           setCookies.pairs,
		Ytcfg:                ytcfg,
		FetchedAt:            fetchedAt,
		SessionAuth:          sessionAuth,
		IsPremium:            isPremium,
		MadeForKids:          bytes.Contains(body, madeForKidsMark),
		PlayerResponse:       playerResponse,
		ChatContinuation:     chatContinuation,
		ChatIsReplay:         chatIsReplay,
		ChatErr:              chatErr,
		AttestationChallenge: attestationChallenge,
		AttestationReason:    attestationReason,
	}, nil
}

// Login-verdict markers, shared by the watch-page and liveness detectors so
// the two can never drift. Two ytcfg spellings have been observed for the same
// flag; either counts.
//
// The keys are the quoted NAME only — the colon is deliberately not part of
// them. It used to be, and that made the key match strict in exactly the way
// the value match had already been fixed not to be: `"LOGGED_IN" : true`, with
// a space BEFORE the colon, matched nothing. On the liveness path that is
// merely silence, but watchPageSessionAuth would then fall through to the
// ytcfg-bootstrap branch and answer LoggedOut — reading a genuinely
// authenticated watch page as anonymous and dropping its authenticated GVS
// binding. Both sides of the colon are now walked by the same bounded
// whitespace skip; see sessionAuthMarkerAt.
const (
	sessionAuthKey       = `"LOGGED_IN"`
	sessionAuthCamelKey  = `"isLoggedIn"`
	sessionAuthTrue      = "true"
	sessionAuthFalse     = "false"
	sessionAuthYtcfgMark = "ytcfg.set"
)

// sessionAuthMaxSpaceSkip bounds how far the marker reader will walk through
// whitespace before giving up — applied on EACH side of the colon
// independently, once between the key name and the colon and once between the
// colon and the value.
//
// A bound rather than an unbounded loop because these functions run over a
// ~1MB page on a monitor cadence and must stay O(1) per candidate. Eight is
// far more than any serialiser puts around a colon (one space is the realistic
// maximum) while still being a run no plausible emitter produces by accident —
// past it we are no longer looking at a marker we recognise, and Unknown is
// the honest answer.
const sessionAuthMaxSpaceSkip = 8

// sessionAuthWordAt reports whether word sits at b[i:] as a complete token —
// i.e. not merely as the prefix of a longer identifier, so `truthy` does not
// read as `true`. Byte-by-byte rather than a slice conversion so no []byte
// ever becomes a string here; see TestLivenessVerdictDoesNotAllocate, which is
// the allocation pin that depends on it.
func sessionAuthWordAt(b []byte, i int, word string) bool {
	if i < 0 || i+len(word) > len(b) {
		return false
	}
	for k := 0; k < len(word); k++ {
		if b[i+k] != word[k] {
			return false
		}
	}
	j := i + len(word)
	return j >= len(b) || !isSessionAuthWordByte(b[j])
}

// isSessionAuthWordByte reports whether c can continue a JS/JSON identifier
// or number, which is what makes `true` in `truthy` not a value of `true`.
func isSessionAuthWordByte(c byte) bool {
	return c == '_' || c == '.' ||
		(c >= '0' && c <= '9') ||
		(c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z')
}

// isSessionAuthSpace is the whitespace a serialiser may put around the colon.
func isSessionAuthSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

// sessionAuthSkipSpace returns the first index at or after i that is not
// whitespace, walking at most sessionAuthMaxSpaceSkip bytes. Both sides of the
// colon go through this one function so the two can never acquire different
// tolerances.
func sessionAuthSkipSpace(b []byte, i int) int {
	for end := i + sessionAuthMaxSpaceSkip; i < len(b) && i < end && isSessionAuthSpace(b[i]); i++ {
	}
	return i
}

// sessionAuthMarkerAt reads the login marker whose key NAME ends at index i —
// that is, i is the offset just past the key's closing quote.
//
// It reports ok=false only when b[i:] is not a marker AT ALL: no colon within
// the whitespace bound, so the key name we matched was some other occurrence
// of that string and not this flag. The caller keeps looking for a later one.
// Everything else is ok=true with a verdict, INCLUDING SessionAuthUnknown for
// a colon whose value cannot be read — that is a marker we found and failed to
// understand, and the established rule is that it stops the search rather than
// licensing a weaker signal (see watchPageSessionAuth).
func sessionAuthMarkerAt(b []byte, i int) (SessionAuthState, bool) {
	j := sessionAuthSkipSpace(b, i)
	if j >= len(b) || b[j] != ':' {
		return SessionAuthUnknown, false
	}
	return sessionAuthValue(b, j+1), true
}

// sessionAuthMarkerIn finds the first occurrence of `key` in b that is
// actually a marker and returns its verdict. ok=false means the page carries
// no such marker, whatever else it carries.
//
// The scan continues past an occurrence that is not a marker — a bare
// `"LOGGED_IN"` in some unrelated list, say — rather than giving up on it,
// because the previous colon-bearing key would have skipped it silently and
// found the real marker further on. Answering Unknown there instead would be a
// new way to lose a LoggedIn read, and a lost LoggedIn costs an authenticated
// download its datasyncID binding.
//
// Total work stays linear in the page: each iteration resumes past the
// previous match, so the Index scans partition the body.
//
// The []byte(key) conversion is hoisted out of the loop and never escapes
// (bytes.Index does not retain it), which is what keeps the zero-allocation
// pins in session_auth_test.go holding.
func sessionAuthMarkerIn(b []byte, key string) (SessionAuthState, bool) {
	needle := []byte(key)
	for from := 0; from <= len(b)-len(needle); {
		i := bytes.Index(b[from:], needle)
		if i < 0 {
			return SessionAuthUnknown, false
		}
		past := from + i + len(needle)
		if st, ok := sessionAuthMarkerAt(b, past); ok {
			return st, true
		}
		from = past
	}
	return SessionAuthUnknown, false
}

// sessionAuthValue reads the login-marker value that begins at b[start] —
// start being the index just past the marker's colon.
//
// This function is the fix for the failure mode that shaped it. The value
// used to be tested with a single HasPrefix against the literal `true`, and
// EVERYTHING else — one space, a quoted boolean, any form not yet seen —
// fell to LoggedOut. LoggedOut is the only verdict the liveness arc acts on,
// so a serialisation change on YouTube's side, entirely outside our control,
// would have told every healthy install at once that its cookies were dead
// and sent its operator to re-export credentials that were fine. A false
// failure is worse than a missed one, and that was a false failure at fleet
// scale in the only direction that matters.
//
// So the rule is inverted: LoggedOut is claimed ONLY from a value that reads
// as an explicit false. LoggedIn only from an explicit true. Anything this
// reader cannot read is Unknown — including a value that is truncated,
// absent, or in a shape not listed here.
//
// Recognised forms, both spellings of the key, whitespace-tolerant up to
// sessionAuthMaxSpaceSkip: bare `true`/`false`, and the same two wrapped in
// single or double quotes. Numbers are deliberately NOT mapped: nothing
// in-tree or upstream establishes that YouTube ever emits this flag as 1/0,
// and a guess in the false direction is the alarm this fix exists to prevent.
// If that form is ever observed, adding it is two cases here.
//
// Unknown is safe on every path that can see it, verified from source rather
// than assumed:
//
//   - withAttestation (player_api_strategy.go) tests
//     `SessionAuth == SessionAuthLoggedIn` for the GVS content binding, so
//     Unknown and LoggedOut select the identical visitorData branch. No
//     behaviour change at all.
//   - StreamProcessor.checkPlayability (internal/worker) switches on it for
//     the members-only message. Unknown takes the default branch, which
//     keeps the plain "Member-only: <reason>" wording and the SAME
//     ErrCookiesRequired sentinel as the LoggedOut branch — identical job
//     routing, only a less specific sentence.
//   - The liveness probes route it through livenessFromProbe /
//     routeLivenessVerdict, both of which already treat Unknown as "learned
//     nothing" and observe no verdict at all.
//
// Note the direction of the two remaining risks, which is why this shape was
// chosen. Nothing that read LoggedIn before reads Unknown now (the accepted
// true forms only grew), so no authenticated download loses its datasyncID
// binding. And a marker that drifts into an unrecognised shape now goes
// quiet rather than alarming — a missed failure, the acceptable direction.
func sessionAuthValue(b []byte, start int) SessionAuthState {
	i := sessionAuthSkipSpace(b, start)
	if i >= len(b) {
		return SessionAuthUnknown
	}

	if q := b[i]; q == '"' || q == '\'' {
		v := i + 1
		switch {
		case sessionAuthWordAt(b, v, sessionAuthTrue) && sessionAuthClosedBy(b, v+len(sessionAuthTrue), q):
			return SessionAuthLoggedIn
		case sessionAuthWordAt(b, v, sessionAuthFalse) && sessionAuthClosedBy(b, v+len(sessionAuthFalse), q):
			return SessionAuthLoggedOut
		}
		return SessionAuthUnknown
	}

	switch {
	case sessionAuthWordAt(b, i, sessionAuthTrue):
		return SessionAuthLoggedIn
	case sessionAuthWordAt(b, i, sessionAuthFalse):
		return SessionAuthLoggedOut
	}
	return SessionAuthUnknown
}

// sessionAuthClosedBy reports whether b[i] is the closing quote q. A value
// whose quote never closes — the page was truncated there, or the opening
// quote was not a quote at all — is unreadable, not false.
func sessionAuthClosedBy(b []byte, i int, q byte) bool {
	return i < len(b) && b[i] == q
}

// watchPageSessionAuth reads YouTube's own login verdict off a watch page.
// Two ytcfg spellings have been observed for the same flag; either counts.
//
// A 200 is NOT by itself an observation of the session. Consent
// interstitials, edge error pages and A/B shells all answer 200 carrying no
// ytcfg at all, and treating "marker absent" as "logged out" would assert a
// dead session at an operator whose cookies are fine — the precise failure
// this whole change exists to remove, and one that only became user-visible
// once the state started being printed. So logged-out is claimed only from a
// recognisable watch-page shell: the explicit negative marker, or the ytcfg
// bootstrap that every genuine watch page carries. Anything else is unknown,
// which callers already render as the safe generic wording.
//
// A key that is PRESENT but whose value cannot be read returns straight away
// with sessionAuthValue's answer — it does not fall through to the camelCase
// spelling or to the ytcfg bootstrap. The marker is the signal we came for;
// having failed to read it is not a licence to answer from a weaker one, and
// the bootstrap branch would answer LoggedOut, which is exactly the false
// alarm sessionAuthValue exists to prevent. The fallbacks stay reachable for
// their real case: no key at all.
//
// Cost is one pass over the page for the primary key plus, on pages that lack
// it, one each for the camelCase spelling and the ytcfg bootstrap, and a
// bounded read of a few bytes per candidate — no allocation and no regex,
// because this runs on every watch-page fetch including quality-monitor
// polling. A key that occurs several times without being a marker resumes the
// scan past each hit, so the total stays linear in the page either way.
func watchPageSessionAuth(page []byte) SessionAuthState {
	if st, ok := sessionAuthMarkerIn(page, sessionAuthKey); ok {
		return st
	}
	if st, ok := sessionAuthMarkerIn(page, sessionAuthCamelKey); ok {
		return st
	}
	// No login key, but a real watch-page shell: YouTube answered as a page
	// it would have stamped the key onto, so an anonymous session is the
	// sound reading.
	if bytes.Contains(page, []byte(sessionAuthYtcfgMark)) {
		return SessionAuthLoggedOut
	}
	return SessionAuthUnknown
}

// There used to be a string twin of the marker scan here
// (sessionAuthMarkerInString), plus a TestMarkerLookupTwinsAgree that pinned
// it against the byte-side one. Both are gone: FetchWatchPage now hands the
// raw response bytes to every extractor rather than copying the ~1-5 MB page
// into a string, so the string side had no production caller left, and a twin
// kept alive only by the test that compares it to the live one is duplication
// pretending to be coverage.
//
// What remains is ONE reader. watchPageSessionAuth and livenessVerdict below
// differ in exactly one thing — the ytcfg-bootstrap fallback, which is sound
// for a watch page and unsafe for the liveness probe — and each is pinned
// directly rather than inferred from the other.

// livenessVerdict is watchPageSessionAuth with the ytcfg fallback removed.
//
// That fallback ("a shell carrying ytcfg.set but no login key is anonymous")
// is sound for watch pages, which may legitimately omit the key. It is NOT
// safe for the liveness probe: a consent interstitial carrying ytcfg would
// read as a dead session and alarm an operator whose cookies are fine —
// from an EU or datacenter IP, i.e. the Docker deployment this targets.
//
// The probe does not need it. Measured 2026-08-25, both probe pages stamp
// the explicit key in both directions (anonymous false / authenticated
// true), on /feed/subscriptions and /channel/<id>/membership alike. So
// requiring the explicit marker costs nothing real and makes the consent
// question moot: an unrecognised page is Unknown, which is the truthful
// answer for a page we cannot read.
//
// Both routes to the ytcfg branch are closed, and structurally: this function
// asks the marker lookups directly and has nowhere else to go. No marker at
// all falls off the end as Unknown; a marker whose value is unreadable comes
// back as ok=true carrying Unknown and returns immediately. That second case
// is the one worth stating, because "unreadable" is a verdict this function
// must pass through unchanged — routing it into the bootstrap would answer
// LoggedOut off a shell, which is the alarm the value reader exists to
// prevent. TestUnreadableValueDoesNotFallThrough pins it here, not just one
// layer down.
//
// This used to be a Contains-guard in front of sessionAuthFromBytes. That
// shape stopped being safe once the marker keys dropped their colon: a page
// carrying the bare string `"LOGGED_IN"` and a ytcfg bootstrap would pass the
// guard, find no actual marker, and reach the bootstrap branch — exactly the
// LoggedOut-off-a-consent-shell this function exists to refuse. Asking for the
// marker itself cannot make that mistake, and it also drops a whole redundant
// scan of the page.
func livenessVerdict(b []byte) SessionAuthState {
	if st, ok := sessionAuthMarkerIn(b, sessionAuthKey); ok {
		return st
	}
	if st, ok := sessionAuthMarkerIn(b, sessionAuthCamelKey); ok {
		return st
	}
	return SessionAuthUnknown
}

// watchNextChatEnvelope decodes ONLY the path from ytInitialData down to the
// live-chat renderer. Everything else in the document — the megabytes of
// video renderers, the sidebar, the engagement panels — is skipped by
// encoding/json without being materialised.
//
// The renderer itself stays a json.RawMessage so its two load-bearing fields
// are decoded from a kilobyte-sized slice in a second pass. Capturing higher
// up (at `contents`, say) would defeat the point: RawMessage.UnmarshalJSON
// COPIES the bytes it captures, and at `contents` that is most of the page.
// Same shape, same reasoning, as membershipTabHeader in channel_membership.go.
type watchNextChatEnvelope struct {
	Contents struct {
		TwoColumnWatchNextResults struct {
			ConversationBar struct {
				LiveChatRenderer json.RawMessage `json:"liveChatRenderer"`
			} `json:"conversationBar"`
		} `json:"twoColumnWatchNextResults"`
	} `json:"contents"`
}

// liveChatRendererEnvelope is the renderer's two load-bearing fields. The
// four continuation shapes are tried per element in the order the live chat
// API emits them; a renderer carrying several keeps today's winner.
type liveChatRendererEnvelope struct {
	IsReplay      bool `json:"isReplay"`
	Continuations []struct {
		Reload       *chatContinuationData `json:"reloadContinuationData"`
		Invalidation *chatContinuationData `json:"invalidationContinuationData"`
		Timed        *chatContinuationData `json:"timedContinuationData"`
		Replay       *chatContinuationData `json:"liveChatReplayContinuationData"`
	} `json:"continuations"`
}

type chatContinuationData struct {
	Continuation string `json:"continuation"`
}

// extractChatContinuation pulls the live-chat continuation token (and its
// isReplay flag) out of a watch page's ytInitialData blob. Returns an empty
// token + descriptive error when chat isn't available (most non-live videos,
// streams with chat disabled, etc.) — callers treat that as "no chat" rather
// than a hard failure. Shape mirrors chat.ExtractChatContinuation; duplicated
// here so the youtube package owns its own extraction and watch_page.go can
// drop the raw page before returning. json.Unmarshal allocates fresh strings,
// so the returned token does not alias the page's backing array.
//
// The blob is located by extractYtInitialDataInto (channel_membership.go),
// the same brace-depth scan the membership path uses — which drops the old
// regex's `;</script>` terminator while keeping its two anchored assignment
// spellings. A page-authored assignment CAN present itself as a candidate —
// e.g. a page-authored `var ytInitialData = {}` — but since the 2026-09-15
// chain close every candidate is tried, so a forged or empty first candidate
// is skipped rather than denying the real blob.
//
// A decode error is reported ONLY when no token came out of the decode, and
// that rule governs BOTH passes. encoding/json records the first type error
// and keeps decoding, so `"isReplay":"true"`, a non-object element in
// continuations, or a numeric `continuation` on the first element all leave
// err != nil AND a perfectly good token on a later field. The map[string]any
// walk this replaces returned the token in every one of those cases (its type
// assertions simply yielded the zero value and it read on), and both consumers
// — orchestrator_chat.go and stream_processor_youtube.go — skip chat
// archiving on an empty token, so surfacing the error instead would silently
// stop chat capture on a YouTube type drift the old shape survived.
//
// The point of the replacement is cost, not behaviour: at 500 filler
// renderers the map decode cost 32,593 allocations to read one string, and it
// is linear in page size.
func extractChatContinuation(page []byte) (string, bool, error) {
	// The envelope decode IS the candidate acceptance now (report #60 /
	// YOUTUBE-15). json.Valid answered the same question with a second full
	// pass over the multi-megabyte literal — a third, really, since
	// json.Unmarshal validates the whole input itself before decoding
	// anything. On go1.27 that guarantee is `encoding/json`'s
	// DefaultOptionsV1 option ReportErrorsWithLegacySemantics ("the syntactic
	// structure of the JSON input is fully validated before performing the
	// semantic unmarshaling"), not the v1 implementation detail it used to be
	// — named here so the next Go bump does not read this as stale.
	//
	// A SYNTAX error is precisely what json.Valid rejected, so it is what
	// rejects a candidate here. A TYPE error is NOT: encoding/json records the
	// first one and keeps decoding, and the four partial-decode rows of
	// TestExtractChatContinuationShapes — plus the "renderer absent and the
	// envelope decode errored" row, which needs the error, not a skip — are
	// exactly the candidates the old acceptance let through. Rejecting them
	// here would search on past the real document and lose both the token and
	// the diagnosis.
	var env watchNextChatEnvelope
	var err error
	if !extractYtInitialDataInto(page, func(obj []byte) bool {
		var cand watchNextChatEnvelope
		decodeErr := json.Unmarshal(obj, &cand)
		if _, ok := errors.AsType[*json.SyntaxError](decodeErr); ok {
			return false
		}
		env, err = cand, decodeErr
		return true
	}) {
		return "", false, fmt.Errorf("ytInitialData not found")
	}

	rendererRaw := env.Contents.TwoColumnWatchNextResults.ConversationBar.LiveChatRenderer
	if len(rendererRaw) == 0 || string(rendererRaw) == "null" {
		if err != nil {
			return "", false, fmt.Errorf("parse ytInitialData: %w", err)
		}
		return "", false, fmt.Errorf("no liveChatRenderer found")
	}

	// Read the token FIRST and explain a failure only afterwards — a partial
	// type error elsewhere in the renderer must not cost us a token that
	// decoded fine. See the rule in the doc comment.
	var renderer liveChatRendererEnvelope
	rendererErr := json.Unmarshal(rendererRaw, &renderer)

	for _, cont := range renderer.Continuations {
		for _, data := range [...]*chatContinuationData{cont.Reload, cont.Invalidation, cont.Timed, cont.Replay} {
			if data != nil && data.Continuation != "" {
				return data.Continuation, renderer.IsReplay, nil
			}
		}
	}

	if rendererErr != nil {
		return "", false, fmt.Errorf("parse ytInitialData: %w", rendererErr)
	}
	if len(renderer.Continuations) == 0 {
		return "", false, fmt.Errorf("no continuations found")
	}
	return "", false, fmt.Errorf("no continuation token found")
}

// topbarLogoEnvelope decodes ONLY the path from ytInitialData down to the
// topbar's logo renderer, which stays a json.RawMessage so its two fields are
// read from a slice of a few hundred bytes — the shape watchNextChatEnvelope
// uses, for the same reason: everything else in the document is skipped
// without being materialised.
type topbarLogoEnvelope struct {
	Topbar struct {
		DesktopTopbarRenderer struct {
			Logo struct {
				TopbarLogoRenderer json.RawMessage `json:"topbarLogoRenderer"`
			} `json:"logo"`
		} `json:"desktopTopbarRenderer"`
	} `json:"topbar"`
}

// premiumLogoIconType is the topbar logo's iconType on a Premium
// subscriber's pages (yt-dlp's _is_premium_subscriber).
const premiumLogoIconType = "YOUTUBE_PREMIUM_LOGO"

// extractPremiumSubscriber reports whether a watch page's ytInitialData
// topbar shows the YouTube Premium logo: yt-dlp's _is_premium_subscriber
// (_video.py:3899-3908), which reads topbar.desktopTopbarRenderer.logo.
// topbarLogoRenderer and answers yes for iconImage.iconType
// YOUTUBE_PREMIUM_LOGO, or for "premium" anywhere in the lower-cased
// tooltipText (simpleText or runs, as _get_text reads it). The caller asks
// only of a signed-in page (FetchWatchPage), as upstream asks only when
// authenticated.
//
// The blob is located by extractYtInitialDataInto, as the chat continuation
// is, and a candidate is rejected only on a syntax error — a type error
// elsewhere in the document leaves the logo decoded where it can be. Any
// other shape — no ytInitialData, no topbar, no logo, a logo of another
// kind — answers false: the reading under which the GVS token stays
// mandatory, as it was before this detection existed.
func extractPremiumSubscriber(page []byte) bool {
	var env topbarLogoEnvelope
	if !extractYtInitialDataInto(page, func(obj []byte) bool {
		var cand topbarLogoEnvelope
		if _, ok := errors.AsType[*json.SyntaxError](json.Unmarshal(obj, &cand)); ok {
			return false
		}
		env = cand
		return true
	}) {
		return false
	}
	raw := env.Topbar.DesktopTopbarRenderer.Logo.TopbarLogoRenderer
	if len(raw) == 0 {
		return false
	}
	var logo struct {
		IconImage struct {
			IconType string `json:"iconType"`
		} `json:"iconImage"`
		TooltipText any `json:"tooltipText"`
	}
	// A type error leaves whichever field decoded; both are read anyway.
	_ = json.Unmarshal(raw, &logo)
	return logo.IconImage.IconType == premiumLogoIconType ||
		strings.Contains(strings.ToLower(innertubeText(logo.TooltipText)), "premium")
}

// normalizePlayerJSURL un-escapes a JSON-encoded URL (YouTube emits forward
// slashes as \/ inside its JSON blobs), prefixes the YouTube base URL for
// absolute-path URLs, and rewrites the result to the one variant of its
// family Moombox fetches (cipher.CanonicalPlayerURL): the main variant for a
// regular one, player_ias_tcl for a `tcl` one. Keeps cipher compilation
// robust against literal backslashes that can trip some parsers downstream.
//
// The variant rewrite is yt-dlp's _construct_player_url, which every page's
// player URL goes through (_extract_player_url; the rewrite from b7b7910d9 /
// #14430, keeping the page's variant family since 129be0853 / #18135). The
// family is kept because the page's STS and its own player response's
// challenges belong to it. The page's own build within the family — es6,
// tce — used to be what STS and the goja fallback fetched while the sidecar
// fetched main, under one disk entry keyed by player id, so each overwrote
// the other's in turn (audit G50). A locale other than en_US is rewritten as
// well, which goes beyond upstream (it keeps the page's locale): see
// CanonicalPlayerURL.
//
// The final Clone matters: raw is a regexp submatch of the full ~5 MB watch
// page, and when the URL needs no un-escaping, no base prefix and no rewrite,
// it comes back unchanged — an alias that would pin the whole page in memory
// for as long as the PlayerURL lives (job state, solver caches). Same
// discipline as the VisitorData Clone below.
//
// Whatever scheme and host the page stated, the URL comes back on
// https://www.youtube.com (onYouTubeHost), as upstream's does since
// 78bf75243 (#18223, "ensure scheme and host for user safety"): the body is
// fetched and run, so a page must not be able to name where it is fetched
// from. "" for a value that is no URL at all.
func normalizePlayerJSURL(raw string) string {
	u := onYouTubeHost(strings.ReplaceAll(raw, `\/`, "/"))
	if u == "" {
		return ""
	}
	// A variant no table names keeps its own path: its family is what its
	// body states, which PlayerAPI.settlePlayerFamily reads before anything
	// fetches it (yt-dlp 4a30f99a1). Anything else is rewritten here.
	if _, known := cipher.KnownPlayerVariant(u); !known && cipher.PlayerIDOf(u) != "" {
		return strings.Clone(u)
	}
	return strings.Clone(cipher.CanonicalPlayerURL(u))
}

// onYouTubeHost is yt-dlp's
// update_url(urljoin('https://www.youtube.com', u), scheme='https',
// netloc='www.youtube.com') (_construct_player_url, _video.py): u resolved
// against YouTube's base, then put on its scheme and host whatever its own
// were. Path and query are u's. "" when u does not parse.
func onYouTubeHost(u string) string {
	base, err := url.Parse(constants.YouTubeURLs.Base)
	if err != nil {
		return ""
	}
	ref, err := url.Parse(u)
	if err != nil {
		return ""
	}
	abs := base.ResolveReference(ref)
	abs.Scheme, abs.Host, abs.User = base.Scheme, base.Host, nil
	return abs.String()
}

// extractPlayerResponse returns the decoded ytInitialPlayerResponse object.
//
// Per anchor: match the assignment prefix, brace-scan the literal from the
// `{` the match ends on, unmarshal. The first anchor that yields a balanced
// literal decoding to a NON-EMPTY object wins; anything short of that falls
// through, which is the control flow the lazy patterns had.
//
// Every occurrence of an anchor is tried, not just the first. First-occurrence
// was never the safety property an earlier version of this comment claimed:
// on a real watch page today the `name="description"` meta tag (byte ~704510)
// and `og:description` (~706468) both precede `var ytInitialPlayerResponse = `
// (~714427), so page-authored text genuinely does come first. What limits
// forgery is that such text cannot yield a valid non-empty JSON object — HTML
// attribute escaping turns `"` into `&quot;`, and inside a JSON string `\"`
// breaks the scan — so a forged candidate can only fail the scan, fail the
// decode, or decode to an empty object. Stopping at the first match turned
// that harmless inability into a denial of the real player response (and with
// it the watch page's ScheduledStartTime and format pool); skipping the failed
// candidate and searching on turns it back into nothing at all. The empty-map
// rejection is part of that: `{}` decodes fine, so without it a forged `{}`
// would still win.
//
// The loop itself — every occurrence of every anchor, skipping a candidate
// whose scan or accept fails, and never re-offering a `{` an earlier anchor
// already rejected — lives in utils.FindJSONObjectCandidate. The bare third
// anchor matches inside every `var` occurrence, so that last part is what
// keeps a failing page from paying for each candidate twice.
func extractPlayerResponse(page []byte) (map[string]any, bool) {
	var pr map[string]any
	// The decode happens inside accept because it IS the acceptance test: a
	// candidate that does not decode, or decodes to an empty object, is not
	// the player response and must not end the search.
	if _, ok := utils.FindJSONObjectCandidate(page, playerResponseAnchors, func(obj []byte) bool {
		var cand map[string]any
		if json.Unmarshal(obj, &cand) != nil || len(cand) == 0 {
			return false
		}
		pr = cand
		return true
	}); !ok {
		return nil, false
	}
	return pr, true
}

func extractYtcfgAndPlayerResponse(page []byte) (*YtcfgData, map[string]any) {
	ytcfg := &YtcfgData{}

	// Extract player URL: the first one that names a player
	ytcfg.PlayerURL = watchPagePlayerURL(page)

	// The signature timestamp ytcfg states for that player. yt-dlp reads it
	// before ever opening the player JS (_extract_signature_timestamp:
	// `traverse_obj(ytcfg, ('STS', {int_or_none}))` first, _video.py:
	// 2239-2241); extractSTS prefers it the same way.
	if m := ytcfgSTSRegex.FindSubmatch(page); m != nil {
		if sts, err := strconv.Atoi(string(m[1])); err == nil && sts > 0 {
			ytcfg.STS = sts
		}
	}

	// The Innertube context, client version and client id the page's ytcfg
	// states: what a call by this page's client sends (clientContext).
	ytcfg.InnertubeContext = extractInnertubeContext(page)
	if m := ytcfgClientVersionRegex.FindSubmatch(page); m != nil {
		ytcfg.ClientVersion = string(m[1])
	} else if c, ok := ytcfg.InnertubeContext["client"].(map[string]any); ok {
		ytcfg.ClientVersion, _ = c["clientVersion"].(string)
	}
	if m := ytcfgClientNameIDRegex.FindSubmatch(page); m != nil {
		ytcfg.ClientNameID = string(m[1])
	}

	// Extract visitor data. string(m[1]) is the copy that breaks the
	// substring→backing-array alias: regexp submatches over `page` are
	// slices of the full ~5 MB watch-page response, and storing one
	// anywhere persistent (Service.visitorData, sessionCache keys, …)
	// would pin the entire page in memory. Per-poll leak observed at
	// ~5 MB/min in pprof. On the string side this needed an explicit
	// strings.Clone; converting a []byte submatch always copies.
	if m := visitorDataRegex.FindSubmatch(page); m != nil {
		ytcfg.VisitorData = string(m[1])
	}

	// Extract session index
	if m := sessionIndexRegex.FindSubmatch(page); m != nil {
		if idx, err := strconv.Atoi(string(m[1])); err == nil {
			ytcfg.SessionIndex = &idx
		}
	}

	// Extract delegated session ID (copied — see VisitorData comment).
	if m := delegatedSessionRegex.FindSubmatch(page); m != nil {
		ytcfg.DelegatedSessionID = string(m[1])
	}

	// Extract datasync ID (copied — see VisitorData comment), and the two
	// session ids it carries (fillSessionFromDataSync).
	ytcfg.DataSyncID = dataSyncID(func(re *regexp.Regexp) string {
		if m := re.FindSubmatch(page); m != nil {
			return string(m[1])
		}
		return ""
	})
	userSessionID := ""
	if m := userSessionIDRegex.FindSubmatch(page); m != nil {
		userSessionID = string(m[1])
	}
	ytcfg.fillSessionFromDataSync(userSessionID)

	// Detect the experiment that switches GVS PO-token binding to the video
	// ID (see GvsContentBinding). Presence of the flag anywhere in the page's
	// player configs is sufficient — yt-dlp parses each config's
	// serializedExperimentFlags and takes the last value, but YouTube ships
	// the same value across all of them.
	ytcfg.GvsBindToVideoID = gvsBindVideoIDRegex.Match(page)

	// Extract ytInitialPlayerResponse (anchor + balanced scan, see above)
	playerResponse, _ := extractPlayerResponse(page)
	if vd, ok := playerResponse["videoDetails"].(map[string]any); ok {
		if title, ok := vd["title"].(string); ok {
			ytcfg.Title = title
		}
		if author, ok := vd["author"].(string); ok {
			ytcfg.Author = author
		}
		if channelID, ok := vd["channelId"].(string); ok {
			ytcfg.ChannelID = channelID
		}
		if desc, ok := vd["shortDescription"].(string); ok {
			ytcfg.Description = desc
		}
		if thumb, ok := vd["thumbnail"].(map[string]any); ok {
			if thumbs, ok := thumb["thumbnails"].([]any); ok && len(thumbs) > 0 {
				if last, ok := thumbs[len(thumbs)-1].(map[string]any); ok {
					if url, ok := last["url"].(string); ok {
						ytcfg.ThumbnailURL = url
					}
				}
			}
		}
	}

	return ytcfg, playerResponse
}

// extractInnertubeContext reads the INNERTUBE_CONTEXT object off a page's
// ytcfg, nil when the page states none that holds a `client` object. Numbers
// are decoded as json.Number so every value is sent back as it was stated.
// The decode copies, so nothing here aliases the page.
func extractInnertubeContext(page []byte) map[string]any {
	var context map[string]any
	utils.FindJSONObjectCandidate(page, innertubeContextAnchors, func(obj []byte) bool {
		var cand map[string]any
		dec := json.NewDecoder(bytes.NewReader(obj))
		dec.UseNumber()
		if dec.Decode(&cand) != nil {
			return false
		}
		if _, ok := cand["client"].(map[string]any); !ok {
			return false
		}
		context = cand
		return true
	})
	return context
}

// dataSyncID is the account's datasync id off a page, read through find
// (which returns the copied first submatch of a regex, or ""): ytcfg's
// DATASYNC_ID when the page states it, else an Innertube response's
// datasyncId — yt-dlp's order (_extract_data_sync_id, _base.py:929-939, whose
// traversal visits the webpage ytcfg before the initial player response).
// Shared by the watch page (extractYtcfgAndPlayerResponse) and the homepage
// (homepageSession), whose bodies are []byte and string.
func dataSyncID(find func(*regexp.Regexp) string) string {
	if id := find(ytcfgDataSyncIDRegex); id != "" {
		return id
	}
	return find(dataSyncIDRegex)
}

// parseDataSyncID splits a datasync id into the delegated and the user
// session id, a port of yt-dlp's _parse_data_sync_id (_base.py:886-902): a
// brand (secondary) channel's id is "delegated||user", the primary channel's
// "user||" — so a value with nothing after its "||", or with no "||" at all,
// is the user session id alone.
func parseDataSyncID(id string) (delegated, user string) {
	if id == "" {
		return "", ""
	}
	first, second, _ := strings.Cut(id, "||")
	if second != "" {
		return first, second
	}
	return "", first
}

// fillSessionFromDataSync fills the session ids a page did not state
// literally from its datasync id, as yt-dlp's extractors fall back
// (_extract_delegated_session_id, _base.py:904-915, and
// _extract_user_session_id, _base.py:917-927): DelegatedSessionID only when
// DELEGATED_SESSION_ID was absent — a brand account's page that states its
// datasync id and not the literal key would otherwise send no X-Goog-PageId,
// and be judged as the primary account — and UserSessionID from
// USER_SESSION_ID (userSessionID, "" when the page has none) before the
// datasync id's user half. The datasync id read here is either spelling
// (dataSyncID), the response's responseContext datasyncId included, as
// yt-dlp's player and tab requests read it (_video.py:2920-2927, passing the
// initial player response; _tab.py:834, passing the tab's data); its live
// chat path reads the ytcfg alone (_base.py:962 with ytcfg only), so for chat
// Moombox's page-wide read is a superset — one session, kept once, for every
// caller.
func (y *YtcfgData) fillSessionFromDataSync(userSessionID string) {
	delegated, user := parseDataSyncID(y.DataSyncID)
	if y.DelegatedSessionID == "" {
		y.DelegatedSessionID = delegated
	}
	if userSessionID == "" {
		userSessionID = user
	}
	y.UserSessionID = userSessionID
}

// DefaultYtcfg creates a default (empty) ytcfg.
func DefaultYtcfg() *YtcfgData {
	return &YtcfgData{}
}

// extractEncryptedHostFlags reads the embed page's
// WEB_PLAYER_CONTEXT_CONFIGS.WEB_PLAYER_CONTEXT_CONFIG_ID_EMBEDDED_PLAYER
// .encryptedHostFlags, the path yt-dlp traverses (_video.py). The config is
// cut out by brace balancing and parsed: YouTube puts nested objects (a
// device object, the experiment flags) ahead of the flags, about 47 KB in,
// so a pattern that runs to the first closing brace reads nothing — and a
// web_embedded call without the flags is refused ("This video is
// unavailable. Error code: 152 - 18", seen 2026-12-17 on every video).
func extractEncryptedHostFlags(html string) string {
	loc := embeddedPlayerConfigRegex.FindStringIndex(html)
	if loc == nil {
		return ""
	}
	obj, ok := utils.ScanBalancedJSONObject([]byte(html[loc[1]-1:]))
	if !ok {
		return ""
	}
	var cfg struct {
		EncryptedHostFlags string `json:"encryptedHostFlags"`
	}
	if err := json.Unmarshal(obj, &cfg); err != nil {
		return ""
	}
	return cfg.EncryptedHostFlags
}

// EmbedPageResult contains data extracted from a YouTube embed page.
type EmbedPageResult struct {
	// reply is the page's HTTP reply, for the caller to offer to the cookie
	// store (Auth.OfferReply). The embed page states no session verdict.
	reply cookies.YouTubeReply

	EncryptedHostFlags string
	// PlayerURL is the player the embed page names, on the main variant
	// (pagePlayerURL), or "". yt-dlp reads the player URL off this same page's
	// ytcfg for web_embedded (_download_ytcfg, _base.py:1013-1038).
	PlayerURL string
	// Ytcfg is the page's whole config: the web_embedded call's player, STS,
	// Innertube context and client version, as upstream's player_ytcfg for
	// that client (fetchWithEmbedded).
	Ytcfg *YtcfgData
}

// embedThirdPartyURL is the page web_embedded claims to be embedded on: the
// player call's context.thirdParty.embedUrl (fetchWithEmbedded) and the
// Referer of the embed page that call's encryptedHostFlags are read off
// (FetchEmbedPage). One constant, because upstream's is one value read twice:
// _fix_embedded_ytcfg puts https://www.reddit.com/ ("can be any valid
// non-YouTube URL") on the web_embedded ytcfg's INNERTUBE_CONTEXT, and
// _download_ytcfg sends that same thirdParty.embedUrl as the embed page's
// Referer (yt_dlp/extractor/youtube/_base.py:420-423, 1013-1037). The Referer,
// the reddit embedUrl and the encryptedHostFlags plumbing all came in one
// fix, f2bd3202c (#16177, "Fix web_embedded player client"): flags read off a
// page fetched with no embedding host are flags for no host, sent beside a
// request that claims reddit.
const embedThirdPartyURL = "https://www.reddit.com/"

// FetchEmbedPage fetches a YouTube embed page and extracts encryptedHostFlags
// and the player URL. It is fetched as yt-dlp's _download_ytcfg fetches it
// (_base.py:1013-1037, f2bd3202c): Referer embedThirdPartyURL, the page the
// player call then claims as its embedUrl, so the flags the page states are
// the flags for that host. The User-Agent is the web_embedded client's own,
// Safari's since c7fb478d2 (#17684), as _download_ytcfg sends the client's
// context userAgent on its config page.
//
// cookieHeader is the caller's (PlayerAPI.embedPageCookieHeader): the page
// cookies (Auth.PageCookieHeader) when the jar is signed in, as yt-dlp's jar
// sends the session on this page as on every other, and otherwise the
// consent and language pair alone (Auth.ConsentCookieHeader), the public
// watch page's — the consent wall stands in front of this page as in front of
// that one, and yt-dlp fetches it behind the same SOCS (_initialize_consent).
//
// The fetch is retried as the watch page's is (fetchYouTubePage, the one
// policy): _download_ytcfg downloads this page through the same
// _download_webpage_with_retries (_base.py:1030-1035) as the watch page, so a
// transport error, a cut-off body or a 5xx gets another attempt with the
// watch page's backoff and window, and a 403, a 429 or the consent wall ends
// it at once. It used to be one attempt, so a single reset or 503 cost the
// age-gate bypass (and the signed-out status escalation) its
// encryptedHostFlags and the page's player. Two smaller things changed with
// the helper, both the watch page's own behaviour: a body past
// utils.MaxFetchBodySize is cut off at the cap rather than refused, and a
// consent-wall redirect is an error (consentWallError) where the single
// attempt read the wall's 200 as a page with no flags.
func FetchEmbedPage(ctx context.Context, videoID, cookieHeader string) (*EmbedPageResult, error) {
	url := fmt.Sprintf("%s/%s?html5=1", constants.YouTubeURLs.Embed, videoID)

	headers := map[string]string{
		"User-Agent":      constants.WebEmbeddedClient.UserAgent,
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "en-US,en;q=0.5",
		"Referer":         embedThirdPartyURL,
	}
	if cookieHeader != "" {
		headers["Cookie"] = cookieHeader
	}

	body, reply, err := fetchYouTubePage(ctx, "embed page", url, 30*time.Second, headers, utils.MaxFetchBodySize)
	if err != nil {
		return nil, err
	}

	html := string(body)
	ytcfg, _ := extractYtcfgAndPlayerResponse(body)
	return &EmbedPageResult{
		reply:              reply.From("embed page", pageReplyClient, cookies.ReplyNoVerdict),
		EncryptedHostFlags: extractEncryptedHostFlags(html),
		PlayerURL:          pagePlayerURL(html),
		Ytcfg:              ytcfg,
	}, nil
}
