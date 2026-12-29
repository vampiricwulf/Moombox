package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// fetchWatchPage is FetchWatchPage behind a package var, purely so the cascade
// tests can exercise the whole client chain without a real watch-page round
// trip (the playerRetryBackoffBase seam below exists for the same reason).
// Production never writes it.
var fetchWatchPage = FetchWatchPage

// mismatchTally records, across one extraction, how many client player
// responses were rejected because YouTube answered about a different video and
// how many came back usable. Upstream skips a substituting client with a
// warning and fails the whole extraction only when NOTHING survived
// (_video.py:3181-3187); the tally is how this cascade reproduces both halves
// of that condition.
type mismatchTally struct {
	attempts   int
	mismatched int
	survived   int
	got        string // the first substitute id seen, for the verdict's log line
	// lastErr is the last non-mismatch client failure. It is what the
	// exhaustion verdict wraps, so the client's own "HTTP <code>" survives
	// into the string worker/probe_classify.go reads. Only the LAST is kept:
	// the clients answer the same question, so the earlier errors are
	// duplicates of it or of each other, and all of them are already logged.
	lastErr error
}

// note records one client attempt and passes its result through unchanged, so
// call sites read `result, err := tally.note(p.fetchWithClient(...))`.
//
// A client that failed for some OTHER reason — transport, HTTP status — counts
// as neither a substitute nor a survivor. That is upstream's shape: such a
// client raises, hits `continue` (_video.py:3119-3121) and contributes nothing
// to `prs` either, so it must not veto the verdict.
func (t *mismatchTally) note(info *VideoInfo, err error) (*VideoInfo, error) {
	t.attempts++
	var mm *VideoIDMismatchError
	switch {
	case errors.As(err, &mm):
		t.mismatched++
		if t.got == "" {
			t.got = mm.Got
		}
	case err == nil:
		t.survived++
	default:
		t.lastErr = err
	}
	return info, err
}

// exhausted is upstream's OTHER raise condition, the one beside the IP block:
// `elif not prs: raise ExtractorError('Failed to extract any player response')`
// (_video.py:3188-3189). Nothing usable exists — every client this cascade
// asked errored, and the watch page carried no player response of its own.
//
// It cannot fire on a path that produced anything: the O-I waiting room, a
// members-only verdict and every successful extraction all leave a TV (or
// later) response in survived.
func (t *mismatchTally) exhausted(wpParsed *VideoInfo) bool {
	return t.survived == 0 && wpParsed == nil
}

// ipBlockShape is upstream's `if skipped_clients: ... if not prs: raise`
// (_video.py:3181-3187): at least one client was served a substitute AND
// nothing survived.
//
// Both halves matter. Requiring `mismatched > 0` means the verdict only ever
// fires on a POSITIVE substitution signal, never on a flaky network alone.
// NOT requiring "every attempt mismatched" is the other half: a client that
// failed for another reason produces no usable response either, so letting it
// veto the verdict would turn a real IP block into an empty VideoInfo the
// worker renders as "unhandled status: " — a diagnosis-free dead end.
func (t *mismatchTally) ipBlockShape() bool {
	return t.mismatched > 0 && t.survived == 0
}

// finishExtraction is the single exit both cascades take. It applies
// withAttestation and raises the IP-block verdict when a client was served a
// substitute, no client survived, and the watch page produced nothing usable
// either. wpParsed is that last survivor test: upstream keeps the watch page's
// own player response in `prs` and only raises when `prs` is empty.
//
// Being the single exit is also why the two extraction-wide FormatDiag
// figures are stamped here: the VideoInfo handed back is whichever client won,
// and its own parse only ever saw its own response. The worker reads these to
// explain an extraction that produced no usable formats, so they have to
// describe the whole cascade, not the last client in it. The pre-roll wait's
// live_status verdict (PlaybackWaitExempt) is stamped here for the same
// reason: upstream's is one over every player response it holds, the watch
// page's first, and the winner's own parse read only its own.
//
// The same verdict decides post-live. Upstream's first live_status rule is
// videoDetails.isPostLiveDvr (_video.py:3868-3874), read with get_first over
// every response; classifyStream reads post-live off the microformat's
// endTimestamp alone, and TV — this cascade's status authority — sends no
// microformat. So a broadcast in its post-live DVR window, answered by TV
// with isPostLiveDvr, segmented formats and no dashManifestUrl, came back
// StreamVOD, went to the whole-file VodStrategy, and failed as a "bare media
// fragment" — on a Resume of an incomplete_tail job too, after VodStrategy
// had set the live capture aside. Here a VOD the extraction's responses call
// post_live becomes StreamPostLive, which the worker routes to the
// manifest-free path whenever its formats are segmented (the shape gate,
// HasSplitAdaptiveFormats, still decides that: a processed copy whose
// formats are whole files keeps the whole-file path). Only here, at the
// cascade's exit: classifyStream is left as it is, so a single response's
// parse — every monitor's and probe's — reads as it did. Only a VOD moves:
// an upcoming verdict has no formats to route, a live one already takes the
// live path, and not_a_stream is an answer that is not live content at all
// (a TV answer for a broadcast states isLiveContent, and reads VOD).
func (p *PlayerAPI) finishExtraction(ctx context.Context, info *VideoInfo, wp *WatchPageResult, videoID string, tally *mismatchTally, wpParsed *VideoInfo) (*VideoInfo, error) {
	if info != nil {
		info.ExtractedAt = p.playbackNow()
		info.FormatDiag.DRMSkipped, info.FormatDiag.CollapsedRenditions = extractionStateFrom(ctx).poolCounts()
		// The whole extraction's language_map, the response that yielded info
		// filling in whatever no earlier response stated.
		langs := extractionStateFrom(ctx).audioLanguages()
		langs.merge(info.AudioLanguages)
		info.AudioLanguages = langs
		if ratio, stated := extractionStateFrom(ctx).stretchedRatio(); stated {
			info.StretchedRatio = ratio
		}
		if class, asked := extractionStateFrom(ctx).latency(); asked {
			info.LatencyClass, info.LatencyClassAsked = class, true
		}
		if live, ok := extractionStateFrom(ctx).playbackLive(); ok {
			info.PlaybackWaitExempt = live.exempt()
			if info.StreamStatus == StreamVOD && live.postLive() {
				info.SetStatus(StreamPostLive)
			}
		}
	}
	if tally.ipBlockShape() && wpParsed == nil {
		// Name the substitute, as upstream's warning does
		// (_video.py:3182-3184). Every per-client mismatch below is logged at
		// Debug, so without this field an operator at the default level sees
		// the verdict and cannot learn WHICH video YouTube served instead.
		p.logger.Warn("[PlayerApi] Innertube clients were served a different video and none survived",
			"videoID", videoID, "substitute", capSubstituteID(tally.got),
			"clients", tally.attempts, "mismatched", tally.mismatched)
		return nil, ErrAllClientsMismatched
	}
	if tally.exhausted(wpParsed) {
		// Upstream's sibling raise (see exhausted). Returning the empty
		// VideoInfo instead hands the worker "unhandled status: " with no
		// cause anywhere in it — the same dead end ipBlockShape's doc names.
		// AFTER the IP-block branch on purpose: a positive substitution
		// signal is a better diagnosis than plain exhaustion, so Task 3's
		// verdict keeps its precedence.
		// A cancelled job or a shutdown fails every client with
		// context.Canceled; that is the operator's own stop, not an
		// extraction failure worth a warning.
		logExhausted := p.logger.Warn
		if errors.Is(tally.lastErr, context.Canceled) {
			logExhausted = p.logger.Debug
		}
		logExhausted("[PlayerApi] no Innertube client produced a player response",
			"videoID", videoID, "clients", tally.attempts, "lastError", errText(tally.lastErr))
		if tally.lastErr != nil {
			// Wrapped, not replaced: probe_classify.go keys on the
			// "HTTP <code>" this carries.
			return nil, fmt.Errorf("failed to extract any player response: %w", tally.lastErr)
		}
		// Unreachable from either cascade today — both always attempt at
		// least one client, so an exhausted tally always holds its error —
		// but the verdict must not depend on that to stay a sentence.
		return nil, errors.New("failed to extract any player response")
	}
	p.addLiveHLSClient(ctx, info, wp, videoID)
	p.rankJSLess(ctx, info, wp, videoID)
	return withAttestation(info, wp, videoID), nil
}

// errText renders an optional error for a log field without the "%!v(<nil>)"
// an absent one would otherwise print.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// withAttestation stamps the watch page's session verdict, its Premium
// verdict, its chat facts and the GVS PO-token content binding (with whether
// it is a guess) onto the VideoInfo being returned. Applied
// at every GetVideoInfo* return site explicitly — NOT via
// mergeWatchPageMetadata, which several early returns skip or call with a nil
// source.
//
// The chat facts ride along here for the same reason the binding does: this is
// the one function holding BOTH the info and the page, and FetchWatchPage
// already extracted the continuation, the replay flag and the visitor data on
// its way through. Throwing them away is what made every chat start fetch that
// 1-5 MB page a second time (report #56 / YOUTUBE-10).
//
// The binding is resolved here, at the one point that holds all three inputs
// (the experiment flag and datasync ID from ytcfg, the login state from the
// page), so download strategies never re-derive it and cannot drift apart.
//
// It no longer stamps the page's attestation challenge: that VideoInfo field
// was write-only and went with the rest of the challenge path (owner ruling
// R1, 2026-09-15). The name is kept because every return site names it, and
// it is where a re-wired challenge would be stamped again.
func withAttestation(info *VideoInfo, wp *WatchPageResult, videoID string) *VideoInfo {
	if info == nil {
		return info
	}
	if wp != nil {
		// Carry the chat facts the page already yielded, so setupChatDownloader
		// and tryStartEarlyChat do not fetch this 1-5 MB page again moments
		// from now (report #56 / YOUTUBE-10).
		//
		// The PAGE's own fetch instant, not this extraction's end: the cascade
		// can run for tens of seconds after the page arrived, and measuring
		// the two-minute window from here would trust the token past its real
		// age (close-review Finding 10). A synthesized result (failed fetch)
		// carries no stamp, so fall back to now — it has no continuation
		// either, and Usable() rejects it on that.
		fetchedAt := wp.FetchedAt
		if fetchedAt.IsZero() {
			fetchedAt = time.Now()
		}
		info.Chat = ChatSource{
			FetchedAt:    fetchedAt,
			Continuation: wp.ChatContinuation,
			IsReplay:     wp.ChatIsReplay,
			Err:          wp.ChatErr,
		}
		if wp.Ytcfg != nil {
			info.Chat.VisitorData = wp.Ytcfg.VisitorData
		}
		// Carry YouTube's own login verdict onto the result. It costs a
		// string copy and it is the only thing that can tell a dead cookie
		// file apart from a live session that simply lacks a membership.
		info.SessionAuth = wp.SessionAuth
		info.SessionCredentialed = wp.Credentialed
		// The page's Premium verdict, which is only ever made for a signed-in
		// page (WatchPageResult.IsPremium): it waives the web family's GVS
		// token requirement for this extraction's streams (GvsTokenMandatory).
		info.IsPremium = wp.IsPremium
		info.GvsBinding, info.GvsBindingKind, info.GvsBindingGuessed = gvsContentBinding(videoID, wp.Ytcfg, wp.SessionAuth == SessionAuthLoggedIn, info.ChannelID)
		return info
	}
	// No watch page at all (fetch failed): still produce a usable binding
	// rather than leaving the strategies to invent one. SessionAuth stays
	// unknown — absence of evidence, not evidence of a logged-out session.
	info.GvsBinding, info.GvsBindingKind = GvsContentBinding(videoID, nil, false, info.ChannelID)
	return info
}

// ProbeVideoStatus performs a lightweight probe using ANDROID_VR (no cookies
// needed). Marked probe-only: the live strategies re-run it on their own
// interrupt cadence, so its DRM report belongs at Debug (ANDROID_VR is
// cookieless and mints no PLAYER token either way, so O-R does not bite here).
//
// This is the raw ANDROID_VR answer, refusals included; Service.ProbeVideoStatus
// is the probe every consumer calls, and it escalates a refusal that says
// nothing about the broadcast instead of passing it on (status_probe.go).
func (p *PlayerAPI) ProbeVideoStatus(ctx context.Context, videoID string, visitorData string) (*VideoInfo, error) {
	info, err := p.fetchWithAndroidVR(withProbeOnlyCall(ctx), videoID, visitorData)
	stampManifestSources(info, "android_vr")
	return info, err
}

// ProbeVideoDate fetches ONLY a video's publish date via one WEB-family player
// call, carrying whatever credentials the jar holds.
//
// NOT anonymous, and the distinction is load-bearing for members-only content:
// this goes through fetchWithClientProbe, so Auth.GenerateAPIHeaders attaches
// the jar's Cookie header and the SAPISIDHASH Authorization whenever YouTube
// auth is configured — the probe-only flag (owner decision O-R) skips the
// PLAYER PO token and nothing else. (ProbeVideoStatus is the anonymous one —
// ANDROID_VR through fetchWithCookielessClient.) The comment here claimed
// "anonymous" until 2026-09-18 and sent a sweep looking for a members-only
// date-fetch bug that does not exist; TestProbeVideoDateSendsTheJarsCredentials
// pins it.
//
// The status probes cannot supply dates: microformat (the source of
// publishDate AND liveBroadcastDetails.startTimestamp) is a WEB-client
// response feature, and ANDROID_VR/TV probe responses omit it
// entirely — verified against live YouTube. The date parse rides the normal
// parsePlayerResponse → extractPublishedAt path, so precision semantics
// ("started"/"day", Z-normalized) are identical to every other probe.
//
// A response without a microformat date returns ""/"" with a nil error —
// "YouTube has no date" is a result, not a failure; only transport-level
// errors are errors. Callers gate the retry-vs-proceed decision on that
// distinction (spec §9's two-phase probe).
func (p *PlayerAPI) ProbeVideoDate(ctx context.Context, videoID, visitorData string) (publishedAt, precision string, err error) {
	// No watch page fetched on this probe-only path, so no ytcfg beyond the
	// visitor data the caller cached, the session the last watch page
	// stated (probeYtcfg) and the remembered player with its STS
	// (probePlayer). And no PLAYER PO token: owner decision O-R, see
	// fetchWithClientProbe.
	ytcfg, sts := p.probePlayer(ctx, p.probeYtcfg(visitorData))
	info, err := p.fetchWithClientProbe(ctx, videoID, constants.WebSafariClient, ytcfg, sts)
	if err != nil {
		return "", "", err
	}
	return info.PublishedAt, info.PublishedPrecision, nil
}

// ProbeVideoSchedule fetches ONLY an upcoming stream's scheduled start via one
// WEB-family player call — the same call as ProbeVideoDate, read for its other
// microformat field: liveBroadcastDetails.startTimestamp, which YouTube
// updates when a stream is rescheduled. The status probes cannot see it:
// ANDROID_VR and TV carry no microformat (verified against live YouTube,
// 2026-10-14), so the waiting loop that polls them every 30 s learned of a
// reschedule only from its 30-minute full fetch, and a start pushed back at
// the scheduled time — the usual reschedule — stayed stale past the new one.
//
// Credentialed like ProbeVideoDate (the jar's cookies ride along), so a
// members-only waiting room answers too. The whole parse is returned, not
// the schedule alone: the caller must read it together with IsLive and
// IsUpcoming, because a stream that has just begun carries its ACTUAL start
// in the same field, and that is no reschedule. A refused response, or one
// with no schedule, carries "" with a nil error: "YouTube has no schedule"
// is a result, not a failure.
func (p *PlayerAPI) ProbeVideoSchedule(ctx context.Context, videoID, visitorData string) (*VideoInfo, error) {
	ytcfg, sts := p.probePlayer(ctx, p.probeYtcfg(visitorData))
	return p.fetchWithClientProbe(ctx, videoID, constants.WebSafariClient, ytcfg, sts)
}

// ProbeVideoStatusAuthenticated performs a lightweight authenticated status probe
// using the TV_SAMSUNG client with cookies (no watch page; the remembered
// player's STS, probePlayer).
// Used for polling members-only upcoming streams, and by the worker's one-call
// quality probe. Pass an empty string for visitorData when none has been
// captured yet.
//
// On the probe variant for the DRM report's sake, not for O-R's: TV_SAMSUNG
// is not WEB-family, so clientAcceptsPlayerPoToken already returns false and
// no token was ever minted here either way. What the marking changes is that
// the tv client's DRM skip — which this exact call meets every 30 s of a
// waiting room, on precisely the accounts the experiment hits — reports at
// Debug instead of Warn.
func (p *PlayerAPI) ProbeVideoStatusAuthenticated(ctx context.Context, videoID, visitorData string) (*VideoInfo, error) {
	ytcfg, sts := p.probePlayer(ctx, p.probeYtcfg(visitorData))
	info, err := p.fetchWithClientProbe(ctx, videoID, constants.TVSamsungClient, ytcfg, sts)
	stampManifestSources(info, "tv_auth")
	return info, err
}

// probePlayer gives a probe-only call the player its answer is built for
// and the signature timestamp that goes with it: the player the last page
// named (rememberPlayerURL — the homepage read at startup, any extraction's
// watch page since), on its family's variant, and the STS read out of it
// (extractSTS, cached per player, so one player fetch per rotation and none
// per probe). yt-dlp states the STS on every call of a client that takes a
// JS player (_extract_player_response: `sts = ... if player_url else None`),
// and a TV call that states none is answered "The page needs to be reloaded"
// (tv_samsung and tv_downgraded, signed out, 2026-12-10), a refusal that
// says nothing about the broadcast the probe asked after. With no player
// remembered yet, or an STS that could not be read, the call goes out as it
// used to: no player, no timestamp. ytcfg is the probe's own (probeYtcfg) and
// is returned for the call.
func (p *PlayerAPI) probePlayer(ctx context.Context, ytcfg *YtcfgData) (*YtcfgData, int) {
	if ytcfg == nil {
		return nil, 0
	}
	ytcfg.PlayerURL = p.rememberedPlayerURL()
	sts := p.extractSTS(ctx, ytcfg)
	if sts == 0 {
		ytcfg.PlayerURL = ""
	}
	return ytcfg, sts
}

// probeYtcfg is the ytcfg a probe-only call carries: the visitor data the
// caller cached, and the signed-in session the last page fetched with the
// jar's cookies stated (see the session fields on PlayerAPI) — only while the
// jar still holds the account it was read under. A jar with no account, or
// with another one, gets no session: judged as the primary account is what a
// probe without one always was, while another account's page id is an
// account the credentials do not hold. Nothing else — a probe fetches no
// watch page of its own.
func (p *PlayerAPI) probeYtcfg(visitorData string) *YtcfgData {
	ytcfg := DefaultYtcfg()
	if visitorData != "" {
		ytcfg.VisitorData = visitorData
	}
	account := p.auth.Identity()
	p.sessionMu.RLock()
	if account != "" && account == p.sessionAccount {
		ytcfg.SessionIndex, ytcfg.DelegatedSessionID = p.sessionIndex, p.delegatedSessionID
		ytcfg.UserSessionID = p.sessionUserID
	}
	if account != "" && account == p.loginAccount && p.sessionLoggedIn {
		ytcfg.LoginState = SessionAuthLoggedIn
	}
	p.sessionMu.RUnlock()
	return ytcfg
}

// captureVisitorData forwards watch-page visitor data to the service cache
// (OnVisitorData → Service.SetVisitorData), and keeps the page's session
// identity for the probe-only calls (probeYtcfg). Shared by the
// authenticated AND public extraction paths — the public call is
// load-bearing for anonymous users: after invalidate403Caches clears the
// cache, Init() never re-runs (startup-only call site), so this hand-off is
// the only refill source.
//
// account is the jar's account (Auth.Identity) the page was fetched under,
// read BEFORE its cookie header: a reload between the two can then only pair
// a session with an account it does not match, which probeYtcfg never
// attaches, and never the other way round. The session is kept only from a
// page that states one and was fetched with an account: the public path's
// page (account ""), fetched without the jar's session — the consent and
// language pair alone — states none, and must not clear what the
// authenticated path learned.
//
// There is one slot, so keeping account B's session evicts whatever the
// slot held. A homepage read claimed for another account then stands for a
// session no longer kept, and is handed back: otherwise an operator who
// boots on account A, has a job fetch a watch page under account B, and
// imports A again (Moombox's own not-a-member remedy) would find A's read
// still counted as done, and A's probes would go without its session until a
// watch page under A happened to state it — on a feed-monitor-only install,
// never.
func (p *PlayerAPI) captureVisitorData(ytcfg *YtcfgData, account string) {
	if ytcfg == nil {
		return
	}
	if ytcfg.VisitorData != "" && p.OnVisitorData != nil {
		p.OnVisitorData(ytcfg.VisitorData)
	}
	if account == "" {
		return
	}
	loggedIn := ytcfg.LoginState == SessionAuthLoggedIn
	p.sessionMu.Lock()
	defer p.sessionMu.Unlock()
	if ytcfg.SessionIndex != nil || ytcfg.DelegatedSessionID != "" || ytcfg.UserSessionID != "" {
		p.sessionIndex, p.delegatedSessionID = ytcfg.SessionIndex, ytcfg.DelegatedSessionID
		p.sessionUserID = ytcfg.UserSessionID
		p.sessionAccount = account
		if p.sessionAsked != account {
			p.sessionAsked, p.sessionRetryAt = "", time.Time{}
		}
		// The verdict is the page's own, whatever it says: a page that
		// states a session but not LOGGED_IN (logged out, or silent)
		// claims no logged-in bootstrap for it.
		p.loginAccount, p.sessionLoggedIn = account, loggedIn
		return
	}
	// A page that states its LOGGED_IN verdict but no session carries the
	// verdict alone (loginAccount): the page id, index and user session id
	// it did not restate stay as they were, as a page naming no session
	// never cleared them, and it is not kept as its account's session, so a
	// homepage read that account still wants (claimSessionRead) is still
	// made. Its logged-out answer — cookies YouTube stopped honouring — is
	// what stops the probes and chat sending X-Youtube-Bootstrap-Logged-In
	// on a session its own page just denied — those that send it at all: the
	// header goes only from a client that carries a page ytcfg
	// (clientCarriesPageYtcfg), so the web_safari schedule probe and chat,
	// never the tv_samsung status probe. Another account's logged-out
	// page changes nothing: it has no claim of its own to withdraw.
	if ytcfg.LoginState == SessionAuthUnknown {
		return
	}
	if loggedIn || account == p.loginAccount {
		p.loginAccount, p.sessionLoggedIn = account, loggedIn
	}
}

// sessionReadRetryAfter is how long a homepage session read that failed — a
// transport error, the fetch's own timeout, a 5xx — holds its account before
// a probe may read it again. A failure says nothing about the account, so it
// must not stand as the account's one read: a startup read that met a network
// not yet up, or one 503, would otherwise leave that account's probes without
// its session for the rest of the run. But not once per probe either: a
// members-only waiting room polls every 30 s, offline as much as online.
const sessionReadRetryAfter = 5 * time.Minute

// claimSessionRead reports whether the jar's account still wants its session
// read off the homepage — a jar that holds an account (account != "") whose
// session is neither kept nor already asked for — and claims the read, so the
// probes running into a changed account fetch the homepage once between
// them. One read per account that came back with a page, whatever the page
// stated: a homepage stating no session (cookies YouTube no longer signs in)
// leaves the probes without one until a watch page states it. A read that did
// not come back is not the account's one (releaseSessionRead), and once the
// retry deadline of a failed one has passed the account is claimed again. See
// Service.readAccountSession.
func (p *PlayerAPI) claimSessionRead(account string) bool {
	if account == "" {
		return false
	}
	p.sessionMu.Lock()
	defer p.sessionMu.Unlock()
	if account == p.sessionAccount {
		return false
	}
	if account == p.sessionAsked && (p.sessionRetryAt.IsZero() || p.sessionNow().Before(p.sessionRetryAt)) {
		return false
	}
	p.sessionAsked, p.sessionRetryAt = account, time.Time{}
	return true
}

// releaseSessionRead hands back the claim on account's homepage read when the
// read did not come back with a page. abandoned is a read its caller gave up
// on — the probe's context ended: a cancelled job, the feed walk's pass
// budget or the DECAPI probe budget running out — which says nothing about
// the homepage, so the next probe reads it at once. Any other failure holds
// the account for sessionReadRetryAfter. A claim that has moved on since (to
// another account) is left alone.
func (p *PlayerAPI) releaseSessionRead(account string, abandoned bool) {
	p.sessionMu.Lock()
	defer p.sessionMu.Unlock()
	if account != p.sessionAsked {
		return
	}
	if abandoned {
		p.sessionAsked, p.sessionRetryAt = "", time.Time{}
		return
	}
	p.sessionRetryAt = p.sessionNow().Add(sessionReadRetryAfter)
}

// sessionNow is the clock the session-read retry deadline is read on.
func (p *PlayerAPI) sessionNow() time.Time {
	if p.sessionClock != nil {
		return p.sessionClock()
	}
	return time.Now()
}

// tvSaysWaitingRoom reports the one verdict owner decision O-I short-circuits
// on: the TV authority says the stream is UPCOMING and playability is fine.
//
// An upcoming stream has no formats BY DEFINITION, so the three clients the
// cascade consults to go find some (WEB_CREATOR, VISIONOS, ANDROID_VR — the
// last of them twice) cannot succeed, and a waiting room re-runs them every
// 30 s for its whole duration. PlayabilityOK is required because an upcoming
// MEMBERS-ONLY or login-required stream is precisely what the chain exists
// for.
//
// This does NOT touch the protected "android_vr retained" ruling: that ruling
// keeps android_vr in the client roster against upstream dropping it, and it
// stays there for every other verdict. The cost of the rule is bounded and
// was accepted: up to one 30 s poll of delay in the rare case a cookieless
// client sees the stream live before TV does.
func tvSaysWaitingRoom(result *VideoInfo) bool {
	return result != nil && result.StreamStatus == StreamUpcoming && result.PlayabilityError == PlayabilityOK
}

// ageGateWitness is one answer an extraction holds that may say the video is
// age-gated, under the label the age-gate retry's log line names it by.
type ageGateWitness struct {
	label string
	info  *VideoInfo
}

// ageGateRetryWitness names what sends a cascade to its web_embedded
// age-gate retry — "tv", or the label of the first of others that says
// PlayabilityAgeRestricted — or "" when nothing does.
//
// TV's verdict first and, when TV answered, alone: it is each cascade's
// playability authority, and an answer TV gave that is not the age gate
// (formats, a members-only refusal) is not overruled by another client's.
// When TV failed at the HTTP level (tvFailed: its call returned an error — a
// 403, a 5xx after the retry ladder, or an answer about another video, which
// is no verdict about this one either) there is nothing to defer to, and the
// others' stand in for it —
// the watch page's player response on both cascades, the web client's on the
// authenticated one (owner decision D24, 2026-10-31; audit G29). Before, the
// retry was keyed on TV alone, so an age-gated video whose TV call failed was
// never asked of web_embedded, the one client that can bypass the gate, and
// the job ended "Age restricted" where yt-dlp would have downloaded it.
//
// Upstream goes further: _is_agegated is evaluated on every player response
// it holds, the webpage's initial one included (it is the web client's pr,
// _video.py:3078-3080), and any of them appends web_embedded
// (_video.py:3155-3157). Moombox stops at D24's line, keeping TV's verdict
// final whenever TV answered, so a TV that serves an age-gated video's
// formats does not cost an embed page and a player call on every extraction.
// nil infos are skipped.
func ageGateRetryWitness(tv *VideoInfo, tvFailed bool, others ...ageGateWitness) string {
	if tv != nil && tv.PlayabilityError == PlayabilityAgeRestricted {
		return "tv"
	}
	if !tvFailed {
		return ""
	}
	for _, w := range others {
		if w.info != nil && w.info.PlayabilityError == PlayabilityAgeRestricted {
			return w.label
		}
	}
	return ""
}

// signInGateWitness is ageGateRetryWitness for the bare sign-in request
// (VideoInfo.signInGated, yt-dlp's _is_gated_community): "tv" when TV's
// answer is that refusal, the label of the first of others that is when TV
// failed at the HTTP level, "" otherwise. It keeps the age gate's line
// (owner decision D24): an answer TV gave stands over another client's.
// Upstream evaluates it on every player response it holds and adds
// web_embedded on any; the public cascade asks web_embedded on this, and the
// authenticated one asks it on every extraction already.
func signInGateWitness(tv *VideoInfo, tvFailed bool, others ...ageGateWitness) string {
	if tv != nil && tv.signInGated {
		return "tv"
	}
	if !tvFailed {
		return ""
	}
	for _, w := range others {
		if w.info != nil && w.info.signInGated {
			return w.label
		}
	}
	return ""
}

// GetVideoInfoAuthenticated fetches video info using the full multi-client strategy.
func (p *PlayerAPI) GetVideoInfoAuthenticated(ctx context.Context, videoID string) (*VideoInfo, error) {
	// One extraction's scratch state, shared by every player response this
	// cascade parses (see extractionState) — it is what keeps the DRM-skip
	// report to one line per extraction rather than one per client.
	ctx = withExtractionState(ctx)

	// Fetch watch page
	if err := p.auth.SyncCookies(); err != nil {
		p.logger.Warn("[PlayerApi] SyncCookies failed", slog.String("error", err.Error()))
	}
	// The account first, then the cookie header the page is fetched with:
	// see captureVisitorData for why that order. The page header, not the
	// jar's own: PREF with hl=en and tz=UTC, as yt-dlp's _initialize_pref
	// sends it, because the members-only verdict this cascade can return is
	// this page's own parse, read by English keyword — a Japanese PREF turned
	// "not a member" into "Login required" (Auth.PageCookieHeader).
	account := p.auth.Identity()
	wp, err := fetchWatchPage(ctx, videoID, p.auth.PageCookieHeader())
	if err == nil {
		// The page was fetched with the jar's session, so what it renewed is
		// the jar's to keep. The public cascade's page (the consent cookies
		// alone) is not offered.
		p.auth.OfferWatchPage(wp)
	}
	pageFetched := err == nil
	if err != nil {
		p.logger.Warn("[PlayerApi] Could not fetch watch page", slog.String("error", err.Error()))
		wp = &WatchPageResult{Ytcfg: p.fallbackYtcfg(true)}
	}
	wp.Credentialed = true

	ytcfg := wp.Ytcfg

	// Log what YouTube thought of our session BEFORE any playability verdict
	// exists to argue about. The startup "Cookies loaded" line upstream
	// (completeAuthSet / anyAuthCookie) reports only what a parsed cookie
	// file CONTAINS; this line is the first place the answer to "are those
	// cookies still a session?" appears in the log.
	p.logger.Debug("[PlayerApi] watch page session state",
		"videoID", videoID, "sessionAuth", string(wp.SessionAuth))

	if wp.AttestationChallenge == "" {
		p.logger.Debug("[PlayerApi] no attestation challenge from watch page", "videoID", videoID, "reason", wp.AttestationReason)
	}

	// Capture visitor data, and the session under the account the page was
	// fetched with, for future probe calls. Only off a page: a fallback
	// ytcfg holds what the caches already do (fallbackYtcfg).
	if pageFetched {
		p.captureVisitorData(ytcfg, account)
	}

	formatPool := []Format{}
	tally := &mismatchTally{}

	// The player URL, the page's or a fallback source's (resolvePlayerURL),
	// then STS (signatureTimestamp) for format decryption — so the page's
	// own parse and every client below carry both.
	ytcfg.PlayerURL = p.resolvePlayerURL(ctx, videoID, ytcfg.PlayerURL)
	// The JS-less ranking (no solver can answer this player's challenges) is
	// decided on the player the extraction runs on (owner ruling RV-16),
	// before any client is asked.
	extractionStateFrom(ctx).markJSLess(p.jsLess(ytcfg.PlayerURL))
	extractionStateFrom(ctx).madeForKids.Store(wp.MadeForKids)
	sts := p.extractSTS(ctx, ytcfg)

	// Parse watch page player response
	var wpParsed *VideoInfo
	if wp.PlayerResponse != nil {
		var wpErr error
		wpParsed, wpErr = p.parsePlayerResponse(withPlayerClient(ctx, "watch_page"), wp.PlayerResponse, ytcfg.PlayerURL, ytcfg, videoID)
		if wpErr != nil {
			// Today the only error this can be is a video-ID mismatch: the page
			// itself was served for another video, which upstream also drops
			// (_video.py:3038). Nothing downstream may use it.
			p.logger.Warn("[PlayerApi] watch-page player response rejected", slog.String("error", wpErr.Error()))
			wpParsed = nil
		} else if wpParsed != nil {
			collectFormats(&formatPool, wpParsed.Formats, "watch_page", AuthLevelWatchPageAuth)
			stampManifestSources(wpParsed, "watch_page")
		}
	}

	// Try TV client first — yt-dlp's lead authenticated client, for a
	// Premium session too (_DEFAULT_AUTHED_CLIENTS and
	// _DEFAULT_PREMIUM_CLIENTS = tv_downgraded, web since 7912b5ffb, #18187;
	// tv_samsung led both before). It is answered only on the `tcl` variant
	// family, so its call goes out on that player and its eight-digit STS
	// whatever the page's own (playerForClient), and its formats are solved
	// by that player (Format.PlayerURL).
	result, err := tally.note(p.fetchWithClient(ctx, videoID, constants.TVDowngradedClient, ytcfg, sts))
	tvFailed := err != nil // read by the age-gate retry below (ageGateRetryWitness)
	if err != nil {
		// HTTP error (not a playability error) — log warning and continue to try
		// WEB_CREATOR / VISIONOS / ANDROID_VR instead of returning immediately.
		p.logger.Warn("[PlayerApi] TV client failed, will try other clients", slog.String("error", err.Error()))
		result = &VideoInfo{}
	} else {
		collectFormats(&formatPool, result.Formats, "tv_auth", AuthLevelTVAuth)
		stampManifestSources(result, "tv_auth")
		// The TV client is the playability/status AUTHORITY on this path, so
		// its verdict is the one every downstream error string is derived
		// from — name the client AND the verdict together, or a log reader
		// cannot tell which of five clients produced "members_only".
		p.logger.Debug("[PlayerApi] TV client result",
			"client", constants.TVDowngradedClient.ClientName,
			"formats", len(result.Formats),
			// A client YouTube forced onto SABR reports "formats 0" and so
			// does an empty streamingData; these two fields are what tells
			// them apart in the log (row YOUTUBE-8).
			"urllessFormats", result.FormatDiag.URLlessFormats,
			"sabrForced", result.FormatDiag.SabrForced,
			"dashManifestUrl", result.DashManifestURL != "",
			"hlsManifestUrl", result.HlsManifestURL != "",
			"streamStatus", result.StreamStatus,
			"playability", string(result.PlayabilityError))
	}

	// No web_embedded here: it was a contributor on every signed-in
	// extraction until upstream took it out of its signed-in defaults
	// (7912b5ffb, #18187: _DEFAULT_AUTHED_CLIENTS = tv_downgraded, web). It
	// is asked where upstream appends it — the age gate and the sign-in gate
	// below.

	// Owner decision O-I, read once here so every gate below agrees. It is
	// derived from the TV result because TV is this path's playability/status
	// AUTHORITY — the same result the "TV client result" log line names.
	waitingRoom := tvSaysWaitingRoom(result)

	// The web client. Upstream's signed-in default is `web` (7912b5ffb), and
	// its web answer is the watch page's own player response: `pr =
	// initial_pr` for the webpage client, with a player call made only when
	// the page carried none (`pr = pr or self._extract_player_response(...)`).
	// So the page's parse (wpParsed, pooled above) is the web answer here,
	// and the web client is asked by API only for an extraction whose page
	// failed, carried no response, or answered about another video. Moombox
	// used to make a web_safari player call on every signed-in extraction
	// besides; web_safari is in none of upstream's default tuples.
	webResult, webLabel := wpParsed, "watch_page"
	var webErr error
	if webResult == nil {
		webLabel = "web"
		webResult, webErr = tally.note(p.fetchWithClient(ctx, videoID, constants.WebClient, ytcfg, sts))
		if webErr != nil {
			p.logger.Warn("[PlayerApi] web client failed", slog.String("error", webErr.Error()))
		} else {
			collectFormats(&formatPool, webResult.Formats, webLabel, AuthLevelWeb)
			stampManifestSources(webResult, webLabel)
		}
	}
	if webErr == nil {
		p.logger.Debug("[PlayerApi] Web client result",
			"client", webLabel,
			"formats", len(webResult.Formats),
			"urllessFormats", webResult.FormatDiag.URLlessFormats,
			"sabrForced", webResult.FormatDiag.SabrForced,
			"dashManifestUrl", webResult.DashManifestURL != "",
			"hlsManifestUrl", webResult.HlsManifestURL != "",
			"streamStatus", webResult.StreamStatus,
			"playability", string(webResult.PlayabilityError))
		if webResult.DashManifestURL != "" && result.DashManifestURL == "" {
			p.logger.Info("[PlayerApi] Got DASH manifest URL from web client", "videoID", videoID, "source", webLabel)
			result.DashManifestURL, result.DashManifestSource, result.DashManifestAvailableAt = webResult.DashManifestURL, webLabel, webResult.DashManifestAvailableAt
			result.DashManifestPlayerURL = webResult.DashManifestPlayerURL
		}
		// Its HLS master too, where TV returned none, so an extraction that
		// ends on another client's answer keeps it (carryHLSManifest).
		if webResult.PlayabilityError == PlayabilityOK && webResult.HlsManifestURL != "" && result.HlsManifestURL == "" {
			p.logger.Info("[PlayerApi] Got HLS manifest URL from web client", "videoID", videoID, "source", webLabel)
			carryHLSManifest(result, webResult)
		}
	}

	// No web_creator for a Premium session either: upstream led one with it
	// until 7912b5ffb (#18187: _DEFAULT_PREMIUM_CLIENTS = tv_downgraded, web),
	// and Moombox asked it as a contributor (owner decision D11) until it
	// followed. web_creator is asked below where upstream still appends it:
	// when the lead clients leave the extraction without formats.

	// ANDROID_VR DASH workaround for the YouTube account experiment that
	// strips dashManifestUrl from cookied clients (yt-dlp issue #15274).
	// Symptom: TV+WEB return formats and HLS but no DASH; users on the
	// affected account experiment see this consistently. ANDROID_VR is
	// cookieless and unaffected by the experiment, so it serves as a
	// DASH-only enrichment source.
	//
	// ANDROID_VR stays here even though yt-dlp dropped it from its defaults
	// (2026.08.19: "ALL formats 403'd since 2026.08.17"): that enforcement is
	// selective, not universal — verified 2026-08-24 from this vantage that
	// its live DASH manifest AND segment fetches still return 200 — and no
	// replacement exists: VISIONOS serves HLS only for live (verified same
	// day), and anonymous TV / WEB / WEB_EMBEDDED all refuse to serve live
	// streams without a fuller session. If live DASH downloads sourced here
	// start 403-storming, this fallback is the suspect: there is currently
	// nothing to swap in, so it would have to be dropped (losing
	// --live-from-start addressability for experiment-affected accounts).
	//
	// Live/upcoming only — DASH on those streams unlocks --live-from-start
	// segment addressability, which HLS in YouTube live cannot do. VOD
	// already works fine via the format pool. Skip on members-only and
	// age-restricted (anonymous android_vr would 401; age-restricted has
	// its own web_embedded path below).
	// webErr is set when the page carried no response and the web call
	// failed too — "no DASH from web", so the fallback applies a fortiori
	// (and webResult is nil then).
	//
	// vrPrefetch survives this block so the cookieless chain below reuses
	// whatever this fetch produced rather than asking android_vr the same
	// question twice in one extraction (owner decision O-I).
	var vrPrefetch *cookielessPrefetch
	if !waitingRoom &&
		result.DashManifestURL == "" &&
		(webErr != nil || webResult.DashManifestURL == "") &&
		(result.StreamStatus == StreamLive || result.StreamStatus == StreamUpcoming) &&
		result.PlayabilityError != PlayabilityMembersOnly &&
		result.PlayabilityError != PlayabilityAgeRestricted &&
		result.PlayabilityError != PlayabilityLoginRequired {

		vrResult, vrErr := tally.note(p.fetchWithAndroidVR(ctx, videoID, ytcfg.VisitorData))
		vrPrefetch = &cookielessPrefetch{clientName: constants.AndroidVRClient.ClientName, result: vrResult, err: vrErr}
		if vrErr != nil {
			p.logger.Debug("[PlayerApi] ANDROID_VR DASH fallback failed",
				slog.String("error", vrErr.Error()))
		} else if vrResult.PlayabilityError == PlayabilityOK && vrResult.DashManifestURL != "" {
			p.logger.Info("[PlayerApi] DASH manifest sourced via ANDROID_VR fallback",
				"videoID", videoID, "vrFormats", len(vrResult.Formats))
			result.DashManifestURL, result.DashManifestSource, result.DashManifestAvailableAt = vrResult.DashManifestURL, "android_vr_dash_fallback", vrResult.DashManifestAvailableAt
			result.DashManifestPlayerURL = vrResult.DashManifestPlayerURL
			// Merge ANDROID_VR formats with auth-level dedup. TV/WEB formats
			// win same-itag ties via deduplicateFormats — this comment
			// claimed that from the start, but until 2026-08-15 the ranking
			// said the opposite (AuthLevelAndroidVR was 0, the most
			// preferred), so android_vr silently displaced every WEB format
			// it shared an itag with. It is now the last-resort tier, per
			// yt-dlp's client priority; see the AuthLevel block in types.go.
			// Its formats still fill genuine gaps, they just no longer
			// evict a matching WEB/TV entry.
			collectFormats(&formatPool, vrResult.Formats, "android_vr_dash_fallback", AuthLevelAndroidVR)
			vrPrefetch.pooled = true
		}
	}

	// Try web_embedded for age-restricted content, with the embed page's
	// encryptedHostFlags as upstream sends them on every web_embedded call
	// (f2bd3202c). What says "age-restricted" is TV's verdict, or, when TV
	// failed at the HTTP level, the watch page's or the web client's
	// (ageGateRetryWitness).
	//
	// And for a video behind the bare sign-in request ("Please sign in",
	// signInGateWitness): web_embedded works around that one on some videos
	// that are not age-gated (yt-dlp 29fd6035d, #18188; _is_gated_community,
	// which upstream evaluates for a signed-in session as for any other).
	// The always-asked web_embedded this cascade had until it followed
	// 7912b5ffb covered both without being named.
	var webAnswer *VideoInfo
	if webErr == nil {
		webAnswer = webResult
	}
	embWitness, embWhy := ageGateRetryWitness(result, tvFailed,
		ageGateWitness{"watch_page", wpParsed}, ageGateWitness{webLabel, webAnswer}), "age-restricted"
	if embWitness == "" {
		embWitness, embWhy = signInGateWitness(result, tvFailed,
			ageGateWitness{"watch_page", wpParsed}, ageGateWitness{webLabel, webAnswer}), "sign-in required"
	}
	if embWitness != "" {
		if embWhy == "age-restricted" {
			p.logger.Info("[PlayerApi] Age-restricted content detected, trying web_embedded", "videoID", videoID, "by", embWitness)
		} else {
			p.logger.Info("[PlayerApi] A player client is being asked to sign in on a signed-in session; some or all formats may be missing — trying web_embedded",
				"videoID", videoID, "by", embWitness)
		}
		embResult, embErr := tally.note(p.fetchWithEmbedded(ctx, videoID, ytcfg, sts, true))
		if embErr != nil {
			p.logger.Warn("[PlayerApi] web_embedded failed", slog.String("error", embErr.Error()))
		} else if embeddedUsable(embResult) {
			p.logger.Info("[PlayerApi] web_embedded succeeded for "+embWhy+" content", "videoID", videoID)
			collectFormats(&formatPool, embResult.Formats, "web_embedded", AuthLevelWebEmbedded)
			mergeWatchPageMetadata(embResult, wpParsed)
			embResult.Formats = deduplicateFormats(ctx, formatPool)
			return p.finishExtraction(ctx, embResult, wp, videoID, tally, wpParsed)
		} else {
			collectFormats(&formatPool, embResult.Formats, "web_embedded", AuthLevelWebEmbedded)
		}
	}

	// If TV fails, try WEB_CREATOR. Skipped outright on a waiting-room verdict
	// (owner decision O-I): len(result.Formats) == 0 is TRUE for every
	// upcoming stream, which is what used to drag the whole fallback chain
	// into every 30 s poll.
	if !waitingRoom && (result.PlayabilityError == PlayabilityMembersOnly ||
		result.PlayabilityError == PlayabilityLoginRequired ||
		len(result.Formats) == 0) {

		wcResult, wcErr := tally.note(p.fetchWithClient(ctx, videoID, constants.WebCreatorClient, ytcfg, sts))
		if wcErr == nil {
			collectFormats(&formatPool, wcResult.Formats, "web_creator", AuthLevelWebCreator)
			stampManifestSources(wcResult, "web_creator")
		}
		if wcErr != nil {
			p.logger.Warn("[PlayerApi] WEB_CREATOR failed, will try other clients", slog.String("error", wcErr.Error()))
			// Fall through to ANDROID_VR / watch page below
			wcResult = &VideoInfo{}
		}
		p.logger.Debug("[PlayerApi] WEB_CREATOR result",
			"client", constants.WebCreatorClient.ClientName,
			"formats", len(wcResult.Formats),
			"urllessFormats", wcResult.FormatDiag.URLlessFormats,
			"sabrForced", wcResult.FormatDiag.SabrForced,
			"streamStatus", wcResult.StreamStatus,
			"playability", string(wcResult.PlayabilityError))

		// Try the cookieless fallback clients if WEB_CREATOR also fails or has
		// inadequate formats. VISIONOS first (in yt-dlp's cookieless defaults
		// since 2026.08.19: second in _DEFAULT_CLIENTS behind tv_samsung, and
		// the whole of _DEFAULT_JSLESS_CLIENTS; see the AuthLevel block in
		// types.go), then ANDROID_VR — retained behind it because upstream's
		// all-formats-403 enforcement on android_vr is selective (verified
		// still fully working from here 2026-08-24), and because it is the
		// only cookieless source of a live dashManifestUrl. NOT because it
		// covers "Made for kids": upstream marks BOTH clients as unable to
		// serve those (_base.py repeats the same note above each), so
		// android_vr adds nothing there. Upstream's made-for-kids fallback is
		// ios_producer, then web_embedded (7940e14e3); the chain asks the
		// first itself (tryIOSProducer), and the public cascade the second.
		if wcResult.PlayabilityError == PlayabilityLoginRequired ||
			wcResult.StreamStatus == StreamNotAStream ||
			len(wcResult.Formats) == 0 ||
			!hasAdequateFormats(wcResult) {

			if wcResult.PlayabilityError != PlayabilityMembersOnly {
				if cfResult := p.tryCookielessFallbacks(ctx, videoID, ytcfg.VisitorData, &formatPool, tally, vrPrefetch); cfResult != nil {
					mergeWatchPageMetadata(cfResult, wpParsed)
					carryHLSManifest(cfResult, result)
					cfResult.Formats = deduplicateFormats(ctx, formatPool)
					return p.finishExtraction(ctx, cfResult, wp, videoID, tally, wpParsed)
				}
			}

			// Fall back to watch page if all clients failed.
			//
			// This is the return that supplies the verdict on the
			// authenticated members-only path — TV says members_only,
			// WEB_CREATOR agrees with zero formats, the cookieless chain is
			// skipped because members-only content cannot come from an
			// anonymous client — so the error string the operator reads is
			// built from THIS result. Name its source or that string has no
			// traceable origin in the log.
			if wpParsed != nil {
				wpParsed.Formats = deduplicateFormats(ctx, formatPool)
				p.logger.Debug("[PlayerApi] returning watch-page parse (all clients exhausted)",
					"client", "watch_page",
					"videoID", videoID,
					"formats", len(wpParsed.Formats),
					// The page's embedded player response carries streamingData
					// like any client's, and can be SABR-forced like any
					// client's — and this is the line the authenticated
					// members-only verdict is read from.
					"urllessFormats", wpParsed.FormatDiag.URLlessFormats,
					"sabrForced", wpParsed.FormatDiag.SabrForced,
					"streamStatus", wpParsed.StreamStatus,
					"playability", string(wpParsed.PlayabilityError))
				return p.finishExtraction(ctx, wpParsed, wp, videoID, tally, wpParsed)
			}
		}

		if wpParsed != nil {
			mergeWatchPageMetadata(wcResult, wpParsed)
		}
		carryHLSManifest(wcResult, result)
		wcResult.Formats = deduplicateFormats(ctx, formatPool)
		return p.finishExtraction(ctx, wcResult, wp, videoID, tally, wpParsed)
	}

	return p.finishExtraction(ctx, finalizeVideoInfo(ctx, result, wpParsed, formatPool), wp, videoID, tally, wpParsed)
}

// fallbackYtcfg is the ytcfg an extraction runs on when its watch page could
// not be had at all. It used to be DefaultYtcfg — empty — so every client
// call of the extraction went out with no visitor data (and no PLAYER PO
// token, which the WEB-family calls mint only with one) and, on the
// authenticated path, with no session: a brand-account member's calls were
// judged as the primary account and refused as members-only, and the job
// parked in COOKIES? over cookies that were fine (audit G13, yt-auth-net-5).
//
// The visitor data is the Service's cached one (cachedVisitorData), and the
// session the one the probe-only calls carry (probeYtcfg): what the last page
// fetched under the jar's current account stated. The session only on the
// authenticated path, since the public path's own page is fetched without
// cookies and never states one. Both halves go BEYOND upstream, whose
// identity never outlives the extraction. yt-dlp loses SESSION_INDEX and
// DELEGATED_SESSION_ID when the page finally fails — webpage_ytcfg is then
// the client's default and there is no initial player response to read them
// from (_video.py:3913-3915, 2914-2927) — and reads visitor data only off
// this extraction's own ytcfgs and responses (_extract_visitor_data,
// _base.py:941-950), the per-client config pages it fetches standing in for
// the page; Moombox keeps those pages for an hour (clientConfig), and the
// cache stands in where the page that failed is the watch page itself.
//
// The cascades do not capture it back (captureVisitorData): it holds what
// the caches already do, and storing the visitor data again would only
// restart its TTL. No player URL either — resolvePlayerURL supplies that for
// a page that failed and a page that named none alike.
func (p *PlayerAPI) fallbackYtcfg(withSession bool) *YtcfgData {
	vd := ""
	if p.cachedVisitorData != nil {
		vd = p.cachedVisitorData()
	}
	if withSession {
		return p.probeYtcfg(vd)
	}
	ytcfg := DefaultYtcfg()
	ytcfg.VisitorData = vd
	return ytcfg
}

// GetVideoInfoPublic fetches video info for a jar with no complete logged-in
// session. Only the watch page is fetched without the jar's cookies: the
// Innertube calls build their headers through Auth.GenerateAPIHeaders, which
// attaches whatever YouTube cookies the jar still holds (a half-cleared jar
// keeps SAPISID), and only the cookieless chain is credential-free. The page
// carries the consent and language cookies alone (Auth.ConsentCookieHeader):
// SOCS, without which an EU, EEA or UK address is sent to the consent
// interstitial and the extraction loses the page's player URL, STS and
// visitor data — yt-dlp's _initialize_consent, which sets SOCS=CAI for
// every session that is not signed in — and an English PREF. Neither is a
// credential, so the page is as anonymous as it was.
func (p *PlayerAPI) GetVideoInfoPublic(ctx context.Context, videoID string) (*VideoInfo, error) {
	// One extraction's scratch state — see GetVideoInfoAuthenticated.
	ctx = withExtractionState(ctx)

	wp, err := fetchWatchPage(ctx, videoID, p.auth.ConsentCookieHeader())
	pageFetched := err == nil
	if err != nil {
		// Not fatal (the Innertube clients below carry the extraction), but
		// silence here previously hid consent-wall and network failures on
		// the anonymous path entirely — the authenticated path has always
		// logged this.
		p.logger.Warn("[PlayerApi] Could not fetch watch page (public)", slog.String("error", err.Error()))
		wp = &WatchPageResult{Ytcfg: p.fallbackYtcfg(false)}
	}

	if wp.AttestationChallenge == "" {
		p.logger.Debug("[PlayerApi] no attestation challenge from watch page", "videoID", videoID, "reason", wp.AttestationReason)
	}

	// Capture visitor data for future probe calls (parity with the
	// authenticated path). Load-bearing for anonymous users: after a 403
	// credential refresh clears the service cache, this is the only refill.
	// The page was fetched without the jar's session (account "": the
	// consent and language pair alone), so it keeps no session. Only off a
	// page, as on the authenticated path.
	if pageFetched {
		p.captureVisitorData(wp.Ytcfg, "")
	}
	// The cookies the page set go with this extraction's embed page fetch,
	// so both pages are one visitor's (embedPageCookieHeader). Held for this
	// extraction only: never in the jar, never on disk.
	extractionStateFrom(ctx).noteWatchPageCookies(wp.setCookies)

	formatPool := []Format{}
	tally := &mismatchTally{}

	// The player URL and STS for the public path too (see the
	// authenticated path).
	wp.Ytcfg.PlayerURL = p.resolvePlayerURL(ctx, videoID, wp.Ytcfg.PlayerURL)
	extractionStateFrom(ctx).markJSLess(p.jsLess(wp.Ytcfg.PlayerURL))
	extractionStateFrom(ctx).madeForKids.Store(wp.MadeForKids)
	stsPublic := p.extractSTS(ctx, wp.Ytcfg)

	var wpParsed *VideoInfo
	if wp.PlayerResponse != nil {
		var wpErr error
		wpParsed, wpErr = p.parsePlayerResponse(withPlayerClient(ctx, "watch_page"), wp.PlayerResponse, wp.Ytcfg.PlayerURL, wp.Ytcfg, videoID)
		if wpErr != nil {
			// Today the only error this can be is a video-ID mismatch: the page
			// itself was served for another video, which upstream also drops
			// (_video.py:3038). Nothing downstream may use it.
			p.logger.Warn("[PlayerApi] watch-page player response rejected", slog.String("error", wpErr.Error()))
			wpParsed = nil
		} else if wpParsed != nil {
			collectFormats(&formatPool, wpParsed.Formats, "watch_page", AuthLevelWatchPagePublic)
			stampManifestSources(wpParsed, "watch_page")
		}
	}

	result, err := tally.note(p.fetchWithClient(ctx, videoID, constants.TVSamsungClient, wp.Ytcfg, stsPublic))
	tvFailed := err != nil // read by the age-gate retry below (ageGateRetryWitness)
	if err != nil {
		// Every TV failure is now a SKIP, not the end of the extraction —
		// the shape GetVideoInfoAuthenticated's own TV arm has always had:
		// log, take an empty result, carry on into the chain. Returning the
		// error, or the watch-page parse, denied VISIONOS and ANDROID_VR their
		// chance to answer at all; the watch-page fallback below still applies
		// when nothing else produces anything.
		if mm, ok := errors.AsType[*VideoIDMismatchError](err); ok {
			// A substitution has its own line because it names the video
			// YouTube served instead — upstream's own warning does
			// (_video.py:3122-3123, :3182-3184), and the generic line below
			// cannot say it.
			p.logger.Warn("[PlayerApi] TV client (public) answered about a different video, skipping it",
				"videoID", videoID, "got", capSubstituteID(mm.Got))
		} else {
			p.logger.Warn("[PlayerApi] TV client failed (public), will try other clients", slog.String("error", err.Error()))
		}
		result = &VideoInfo{}
	} else {
		collectFormats(&formatPool, result.Formats, "tv_public", AuthLevelTVPublic)
		stampManifestSources(result, "tv_public")
		p.logger.Debug("[PlayerApi] TV client result (public)",
			"client", constants.TVSamsungClient.ClientName,
			"formats", len(result.Formats),
			"urllessFormats", result.FormatDiag.URLlessFormats,
			"sabrForced", result.FormatDiag.SabrForced,
			"streamStatus", result.StreamStatus,
			"playability", string(result.PlayabilityError))
	}

	// The same waiting-room verdict the authenticated cascade reads (owner
	// decision O-I), from the same authority: TV.
	waitingRoom := tvSaysWaitingRoom(result)

	// visionos beside TV on every signed-out extraction, as upstream's
	// _DEFAULT_CLIENTS (tv_samsung, visionos, web) asks it, and not only
	// when TV came back short (owner decision, 2026-12-17: match upstream
	// now, while nothing fails for the lack of it). Its copies stay in the
	// last-resort tier (the AuthLevel block in types.go), so it supplies
	// only the streams no other client listed. The chain below reads this
	// answer instead of asking again. Not on a waiting-room verdict, like
	// the chain (owner decision O-I). To stop asking, delete this block:
	// the chain then asks visionos itself, as it did before.
	vosPrefetch := &cookielessPrefetch{clientName: constants.VisionOSClient.ClientName}
	if !waitingRoom {
		vos, vosErr := tally.note(p.fetchWithCookielessClient(ctx, videoID, wp.Ytcfg.VisitorData, constants.VisionOSClient))
		level := extractionStateFrom(ctx).noteVisionOS(vos, vosErr)
		vosPrefetch.result, vosPrefetch.err = vos, vosErr
		if vosErr != nil {
			p.logger.Debug("[PlayerApi] visionos failed (public)", slog.String("error", vosErr.Error()))
		} else if vos != nil {
			stampManifestSources(vos, "visionos")
			collectFormats(&formatPool, vos.Formats, "visionos", level)
			vosPrefetch.pooled = true
			p.logger.Debug("[PlayerApi] visionos result (public)",
				"client", constants.VisionOSClient.ClientName,
				"formats", len(vos.Formats),
				"urllessFormats", vos.FormatDiag.URLlessFormats,
				"sabrForced", vos.FormatDiag.SabrForced,
				"streamStatus", vos.StreamStatus,
				"playability", string(vos.PlayabilityError))
		}
	}

	// Try web_embedded for age-restricted content (public path): on TV's
	// verdict, or the watch page's when TV failed at the HTTP level
	// (ageGateRetryWitness). Before, a TV refused with a 403 or a 5xx left
	// result empty, the cookieless chain below — which cannot serve an
	// age-gated video — ran, and the watch page's age-restricted parse was
	// returned with web_embedded never asked.
	//
	// And for a video behind the bare sign-in request ("Please sign in",
	// signInGateWitness): web_embedded serves some of those signed out too
	// (yt-dlp 29fd6035d, #18188). The line is upstream's notice, kept as
	// vague as upstream keeps it: other cases lead to that refusal.
	embWitness, embWhy := ageGateRetryWitness(result, tvFailed, ageGateWitness{"watch_page", wpParsed}), "age-restricted"
	if embWitness == "" {
		embWitness, embWhy = signInGateWitness(result, tvFailed, ageGateWitness{"watch_page", wpParsed}), "sign-in required"
	}
	if witness := embWitness; witness != "" {
		if embWhy == "age-restricted" {
			p.logger.Info("[PlayerApi] Age-restricted content detected (public), trying web_embedded", "videoID", videoID, "by", witness)
		} else {
			p.logger.Info("[PlayerApi] A player client is being asked to sign in; some or all formats may be missing without cookies — trying web_embedded",
				"videoID", videoID, "by", witness)
		}
		embResult, embErr := tally.note(p.fetchWithEmbedded(ctx, videoID, wp.Ytcfg, stsPublic, true))
		if embErr != nil {
			p.logger.Warn("[PlayerApi] web_embedded failed", slog.String("error", embErr.Error()))
		} else if embeddedUsable(embResult) {
			p.logger.Info("[PlayerApi] web_embedded succeeded for "+embWhy+" content", "videoID", videoID)
			collectFormats(&formatPool, embResult.Formats, "web_embedded", AuthLevelWebEmbedded)
			mergeWatchPageMetadata(embResult, wpParsed)
			embResult.Formats = deduplicateFormats(ctx, formatPool)
			return p.finishExtraction(ctx, embResult, wp, videoID, tally, wpParsed)
		} else {
			collectFormats(&formatPool, embResult.Formats, "web_embedded", AuthLevelWebEmbedded)
		}
	}

	// vrPrefetch is the EMPTY half of the shared slot: this path's ANDROID_VR
	// DASH enrichment runs AFTER the chain rather than before it, so there is
	// nothing to hand in — the chain fills this record with whatever it
	// fetched and the enrichment below reads it instead of asking android_vr
	// the same question twice (owner decision O-I; close-review Finding 6).
	vrPrefetch := &cookielessPrefetch{clientName: constants.AndroidVRClient.ClientName}

	// Skipped whole on a waiting-room verdict (owner decision O-I): all three
	// of these conditions hold for every upcoming stream, and none of the
	// clients below can find formats that do not exist yet.
	if !waitingRoom && (result.PlayabilityError == PlayabilityLoginRequired || len(result.Formats) == 0 || !hasAdequateFormats(result)) {
		// VISIONOS first, ANDROID_VR second — same rationale as the
		// authenticated path's cookieless fallback chain. VISIONOS's answer
		// is the one taken above.
		if cfResult := p.tryCookielessFallbacks(ctx, videoID, wp.Ytcfg.VisitorData, &formatPool, tally, vrPrefetch, vosPrefetch); cfResult != nil {
			mergeWatchPageMetadata(cfResult, wpParsed)
			cfResult.Formats = deduplicateFormats(ctx, formatPool)
			return p.finishExtraction(ctx, cfResult, wp, videoID, tally, wpParsed)
		}

		// A made-for-kids video ios_producer could not serve either:
		// upstream's second client for it is web_embedded, where a JS runtime
		// can solve its formats (7940e14e3). Not asked twice: the age and
		// sign-in gates above ask the same client.
		if st := extractionStateFrom(ctx); st.kidsFallback.Load() && embWitness == "" && !st.jsLess() {
			p.logger.Info("[PlayerApi] made-for-kids video: trying web_embedded", "videoID", videoID)
			embResult, embErr := tally.note(p.fetchWithEmbedded(ctx, videoID, wp.Ytcfg, stsPublic, true))
			if embErr != nil {
				p.logger.Warn("[PlayerApi] web_embedded failed", slog.String("error", embErr.Error()))
			} else {
				collectFormats(&formatPool, embResult.Formats, "web_embedded", AuthLevelWebEmbedded)
				if embeddedUsable(embResult) {
					mergeWatchPageMetadata(embResult, wpParsed)
					embResult.Formats = deduplicateFormats(ctx, formatPool)
					return p.finishExtraction(ctx, embResult, wp, videoID, tally, wpParsed)
				}
			}
		}

		if wpParsed != nil {
			wpParsed.Formats = deduplicateFormats(ctx, formatPool)
			return p.finishExtraction(ctx, wpParsed, wp, videoID, tally, wpParsed)
		}
	}

	// DASH-only enrichment via ANDROID_VR — mirrors the authenticated path
	// (see the comment there for why android_vr is retained despite yt-dlp
	// dropping it: selective enforcement, no cookieless live-DASH substitute).
	// Public live streams hit by the YouTube account-based experiment that
	// strips dashManifestUrl from the cookied/TV path also land here.
	// Skipped on the same waiting-room verdict as the chain above: an upcoming
	// stream has no manifest to source either (owner decision O-I).
	if !waitingRoom &&
		result.DashManifestURL == "" &&
		(result.StreamStatus == StreamLive || result.StreamStatus == StreamUpcoming) &&
		result.PlayabilityError != PlayabilityMembersOnly &&
		result.PlayabilityError != PlayabilityAgeRestricted &&
		result.PlayabilityError != PlayabilityLoginRequired {
		// The chain above may already have asked android_vr in this same
		// extraction; when it did, its answer is in vrPrefetch and this costs
		// no round trip at all (close-review Finding 6).
		vrResult, vrErr, vrPooled := vrPrefetch.result, vrPrefetch.err, vrPrefetch.pooled
		if vrResult == nil && vrErr == nil {
			vrResult, vrErr = tally.note(p.fetchWithAndroidVR(ctx, videoID, wp.Ytcfg.VisitorData))
		}
		if vrErr != nil {
			p.logger.Debug("[PlayerApi] ANDROID_VR DASH fallback (public) failed",
				slog.String("error", vrErr.Error()))
		} else if vrResult != nil && vrResult.PlayabilityError == PlayabilityOK && vrResult.DashManifestURL != "" {
			p.logger.Info("[PlayerApi] DASH manifest sourced via ANDROID_VR fallback (public)",
				"videoID", videoID, "vrFormats", len(vrResult.Formats))
			result.DashManifestURL, result.DashManifestSource, result.DashManifestAvailableAt = vrResult.DashManifestURL, "android_vr_dash_fallback", vrResult.DashManifestAvailableAt
			result.DashManifestPlayerURL = vrResult.DashManifestPlayerURL
			if !vrPooled {
				collectFormats(&formatPool, vrResult.Formats, "android_vr_dash_fallback", AuthLevelAndroidVR)
			}
		}
	}

	return p.finishExtraction(ctx, finalizeVideoInfo(ctx, result, wpParsed, formatPool), wp, videoID, tally, wpParsed)
}

// finalizeVideoInfo applies the not_a_stream override + merge + dedup tail
// shared by GetVideoInfoAuthenticated and GetVideoInfoPublic. When the TV
// client classified the video as not_a_stream but the watch page disagreed,
// the watch page's classification wins; if TV still produced adequate
// formats they are kept, otherwise the watch-page parse is returned wholesale
// (audit D3).
func finalizeVideoInfo(ctx context.Context, result, wpParsed *VideoInfo, formatPool []Format) *VideoInfo {
	if result.StreamStatus == StreamNotAStream && wpParsed != nil && wpParsed.StreamStatus != StreamNotAStream {
		if hasAdequateFormats(result) {
			result.SetStatus(wpParsed.StreamStatus)
			mergeWatchPageMetadata(result, wpParsed)
			result.Formats = deduplicateFormats(ctx, formatPool)
			return result
		}
		wpParsed.Formats = deduplicateFormats(ctx, formatPool)
		return wpParsed
	}

	mergeWatchPageMetadata(result, wpParsed)
	result.Formats = deduplicateFormats(ctx, formatPool)
	return result
}

// extractSTS is the signatureTimestamp a player call carries for the player
// ytcfg names: the one ytcfg states, else the one read out of that player's
// JS. 0 when there is no player URL, or neither source has it (no players
// set, an extraction error).
//
// yt-dlp's order (_extract_signature_timestamp): ytcfg's "STS" first, the
// player only when ytcfg has none — which spares the extraction a ~3 MB
// player fetch the page already answered. And like upstream (`if player_url
// else None`) no player URL means no STS at all: one would only ask for
// signatures nothing here can solve.
//
// The STS is sent as stated, all its digits (yt-dlp 129be0853, #18135, which
// reverted the five-digit cut of b2e6bb0dd): a page on a `tcl` variant states
// an eight-digit one, and YouTube answers it with challenges the `tcl` player
// solves, which is the player such a page's URL now stays on
// (cipher.CanonicalPlayerURL). What ytcfg states is used only when it is of
// the player's family (stsOfFamily). Upstream reads both off one config and
// never checks; here the two can come apart — a client moved onto the other
// family (playerForClient), a player URL from a fallback source
// (resolvePlayerURL) under a page's STS — and a timestamp of the other family
// asks for challenges the player cannot solve, so it is read from the player
// instead.
func (p *PlayerAPI) extractSTS(ctx context.Context, ytcfg *YtcfgData) int {
	if ytcfg == nil || ytcfg.PlayerURL == "" {
		return 0
	}
	if stsOfFamily(ytcfg.STS, ytcfg.PlayerURL) {
		p.logger.Debug("[PlayerApi] Got signature timestamp from ytcfg", "sts", ytcfg.STS)
		return ytcfg.STS
	}
	playerURL := ytcfg.PlayerURL
	if p.players == nil {
		return 0
	}
	stsStr, err := p.players.GetSts(ctx, playerURL)
	if err != nil || stsStr == "" {
		return 0
	}
	n, err := strconv.Atoi(stsStr)
	if err != nil {
		return 0
	}
	p.logger.Debug("[PlayerApi] Got signature timestamp", "sts", n, "page_sts", ytcfg.STS)
	if suffix := cipher.STSSuffix(n); !cipher.KnownSTSSuffix(suffix) {
		// yt-dlp's "Unknown STS suffix ... detected" (4a30f99a1, #18247): a
		// third variant family, whose challenges nothing here is known to
		// solve. Every extraction on that player says so.
		p.logger.Warn("[PlayerApi] unknown STS suffix: this player belongs to a variant family Moombox does not know, and its formats may be refused",
			"playerURL", playerURL, "sts", n, "suffix", suffix)
	}
	return n
}

// regularSTSMax is the largest signature timestamp a regular player variant
// states: five digits (20797). A `tcl` variant states the same five with
// three more behind them (20797001); yt-dlp names the two families
// _PLAYER_JS_VARIANT_MAP_STS_V5 and _STS_V8.
const regularSTSMax = 99999

// stsOfFamily reports whether sts is a timestamp the player at playerURL
// states: more than five digits exactly when the URL is on a `tcl` variant.
// False for 0.
func stsOfFamily(sts int, playerURL string) bool {
	return sts > 0 && (sts > regularSTSMax) == cipher.IsTCLPlayerURL(playerURL)
}

// fetchWithClientProbe is fetchWithClient for PROBE-ONLY calls — the monitor's
// date probes and the waiting-room status probes. Owner decision O-R: no
// PLAYER PO token is minted.
//
// yt-dlp's WEB PLAYER_PO_TOKEN_POLICY is required=False, recommended=False
// (_base.py:90), so upstream mints none for these at all. Moombox minted one
// per probed VIDEO ID and parked a 6 h sessionCache entry that every later
// mint sweeps O(n) — pure waste for a video that is never downloaded. Real
// download player calls keep their token.
//
// The probe marking also silences the DRM report down in parseFormats: a
// waiting-room poll runs one of these every 30 s, and the Warn the extraction
// path prints once would be a permanent wall here.
func (p *PlayerAPI) fetchWithClientProbe(ctx context.Context, videoID string, client constants.YouTubeClientConfig, ytcfg *YtcfgData, sts int) (*VideoInfo, error) {
	return p.fetchWithClientOpts(ctx, videoID, client, ytcfg, sts, true)
}

func (p *PlayerAPI) fetchWithClient(ctx context.Context, videoID string, client constants.YouTubeClientConfig, ytcfg *YtcfgData, sts int) (*VideoInfo, error) {
	return p.fetchWithClientOpts(ctx, videoID, client, ytcfg, sts, false)
}

func (p *PlayerAPI) fetchWithClientOpts(ctx context.Context, videoID string, client constants.YouTubeClientConfig, ytcfg *YtcfgData, sts int, probeOnly bool) (*VideoInfo, error) {
	ctx = withPlayerClient(ctx, client.ClientName)
	if probeOnly {
		ctx = withProbeOnlyCall(ctx)
	}
	// The client's own config page (clientConfig): its player and STS, and
	// — unless the client discards it — its context and version. The
	// response is then parsed against that player.
	cfg := p.configFor(ctx, client, ytcfg)
	ytcfg, sts = p.playerForClient(ctx, client, ytcfg, sts, cfg)
	apiURL := innertubeURL(constants.YouTubeURLs.API+"/player", p.APIKey())
	headers := p.auth.GenerateAPIHeaders(client, ytcfg)

	visitorData := ""
	if ytcfg != nil {
		visitorData = ytcfg.VisitorData
	}
	innertubeContext, fromPage := clientContext(client, cfg, visitorData)
	if fromPage {
		applyPageClientHeaders(headers, cfg, innertubeContext)
	}

	postData := map[string]any{
		"context":        innertubeContext,
		"videoId":        videoID,
		"contentCheckOk": true,
		"racyCheckOk":    true,
	}

	// Always include playbackContext with STS when available
	pbCtx := map[string]any{
		"html5Preference": "HTML5_PREF_WANTS",
	}
	if sts > 0 {
		pbCtx["signatureTimestamp"] = sts
	}
	postData["playbackContext"] = map[string]any{
		"contentPlaybackContext": pbCtx,
	}

	// Inject PO token (serviceIntegrityDimensions.poToken) for WEB-family clients.
	//
	// Bound to the VIDEO ID: yt-dlp binds PoTokenContext.PLAYER to the video
	// ID unconditionally (pot/utils.py get_webpo_content_binding), and it is
	// the golden standard here. Re-activated 2026-08-16 — the 10c2efd revert's
	// suspicion of this binding was exonerated when the stall reproduced on
	// baseline (root cause: ANDROID_VR client ranking, fixed in e9d1388).
	// Minted via the sidecar's cached minter, which since 2026-08-24 the
	// sidecar builds from its homepage (ytcfg, ytAtN) pair with /att/get as
	// fallback (upstream provider parity, 495a47f); the visitorData gate
	// stays as the "session established" precondition it always was, not as
	// the binding.
	//
	// Failure is non-fatal: the request still runs without a token.
	//
	// probeOnly is owner decision O-R (see fetchWithClientProbe): upstream's
	// WEB policy is required=False, and a probed video may never be
	// downloaded at all.
	if !probeOnly && p.potProvider != nil && clientAcceptsPlayerPoToken(client) && ytcfg != nil && ytcfg.VisitorData != "" {
		if poToken, err := p.potProvider.GeneratePoTokenString(ctx, videoID, false); err == nil && poToken != "" {
			postData["serviceIntegrityDimensions"] = map[string]any{"poToken": poToken}
		} else if err != nil {
			p.logger.Debug("[PlayerApi] PO token generation failed, continuing without", slog.String("client", client.ClientName), slog.String("error", err.Error()))
		}
	}

	body, err := json.Marshal(postData)
	if err != nil {
		return nil, fmt.Errorf("marshal request body: %w", err)
	}

	// The client's own name, not a generic label: this error is what lands in
	// the job's error column, and "Innertube API error: HTTP 403" could not
	// say which of the cascade's clients was refused.
	return p.doRetryRequest(ctx, apiURL, body, headers, ytcfg, client.ClientName, videoID)
}

// fetchWithCookielessClient performs a bare player request for the cookieless
// fallback clients (ANDROID_VR, VISIONOS): no auth headers, no STS, no PO
// token — just the client context plus visitor data when available.
func (p *PlayerAPI) fetchWithCookielessClient(ctx context.Context, videoID, visitorData string, client constants.YouTubeClientConfig) (*VideoInfo, error) {
	ctx = withPlayerClient(ctx, client.ClientName)
	apiURL := innertubeURL(constants.YouTubeURLs.API+"/player", p.APIKey())

	clientCtx := make(map[string]any, len(client.Context))
	maps.Copy(clientCtx, client.Context)
	if visitorData != "" {
		clientCtx["visitorData"] = visitorData
	}

	postData := map[string]any{
		"context": map[string]any{
			"client": clientCtx,
		},
		"videoId":        videoID,
		"contentCheckOk": true,
		"racyCheckOk":    true,
		"playbackContext": map[string]any{
			"contentPlaybackContext": map[string]any{
				"html5Preference": "HTML5_PREF_WANTS",
			},
		},
	}

	body, err := json.Marshal(postData)
	if err != nil {
		return nil, fmt.Errorf("marshal request body: %w", err)
	}

	headers := map[string]string{
		"Content-Type":             "application/json",
		"User-Agent":               client.UserAgent,
		"X-YouTube-Client-Name":    client.ClientID,
		"X-YouTube-Client-Version": client.ClientVersion,
		"Origin":                   "https://www.youtube.com",
	}
	if visitorData != "" {
		headers["X-Goog-Visitor-Id"] = visitorData
	}

	return p.doRetryRequest(ctx, apiURL, body, headers, nil, client.ClientName, videoID)
}

func (p *PlayerAPI) fetchWithAndroidVR(ctx context.Context, videoID string, visitorData string) (*VideoInfo, error) {
	return p.fetchWithCookielessClient(ctx, videoID, visitorData, constants.AndroidVRClient)
}

// cookielessPrefetch is the ONE round trip a caller and the cookieless chain
// share for a given client in a given extraction. Owner decision O-I's
// no-behaviour-change half: the ANDROID_VR DASH fallback already fetched
// android_vr, and on an upcoming stream VISIONOS fails hasAdequateFormats, so
// the chain never broke before reaching android_vr a second time.
//
// It works in BOTH directions, because the two paths fetch in opposite orders:
//
//   - HAND-IN (the authenticated path): result and/or err are set, and the
//     chain reuses them instead of paying a second round trip. A FAILED
//     prefetch is reused too — the caller's attempt and this chain's would be
//     the same request in the same extraction, so retrying only buys a second
//     copy of the same error.
//   - WRITE-BACK (the public path): the caller hands in an EMPTY record naming
//     the client it will want, and the chain fills result/err/pooled with what
//     it fetched. The public path's ANDROID_VR enrichment runs AFTER the chain,
//     so without this it asked android_vr the same question twice on the
//     degraded shape (close-review Finding 6, measured calls [7 101 28 28]).
//
// Both nil therefore means "not attempted", never "skip this client"
// (close-review Finding 7).
//
// pooled says the caller ALREADY collected result.Formats into the pool. The
// chain must not collect them again: dedup would keep one either way, but a
// pool that carries known duplicates makes every later count a lie.
type cookielessPrefetch struct {
	clientName string
	result     *VideoInfo
	err        error
	pooled     bool
}

// tryCookielessFallbacks runs the cookieless fallback chain — VISIONOS, then
// ANDROID_VR — collecting every fetched format into the pool at its tier.
// Returns the first result with OK playability and adequate formats, or nil
// when neither client produced one (the pool still holds whatever partial
// formats were fetched). Shared by the authenticated and public paths.
//
// One wrinkle concerns live streams. VISIONOS never returns a
// dashManifestUrl for live (verified 2026-08-24) while ANDROID_VR does, so
// the chain will consult the next client for a manifest to adopt into the
// already-chosen result — but ONLY when the result cannot already be
// segment-addressed without one.
//
// That qualifier is the whole point, and getting it wrong cost a needless
// round trip on every anonymous live extraction. A live response carrying
// split video+audio adaptive URLs routes to the manifest-free path
// (worker.HasManifestlessDashFormats → HasSplitAdaptiveFormats), which the
// strategy switch selects AHEAD of the dashManifestUrl case and which is the
// primary live path since yt-dlp 8c1f07d81 — upstream now skips the live
// DASH manifest entirely. VISIONOS supplies exactly those formats, so a
// VISIONOS-only live result already has full --live-from-start
// addressability and needs no manifest. The DASH manifest survives only as
// the fallback for pools WITHOUT usable split adaptive URLs, and that is the
// single case worth another request.
//
// tally counts the video-ID mismatches this chain contributes, so a
// cascade in which EVERY client was served a substitute can be reported
// as the IP block it is rather than as "no formats". prefetched supplies a
// client's result instead of fetching it, one record per client (a nil one
// is ignored) — its attempt was already counted in the tally by the caller
// that made it.
func (p *PlayerAPI) tryCookielessFallbacks(ctx context.Context, videoID, visitorData string, formatPool *[]Format, tally *mismatchTally, prefetched ...*cookielessPrefetch) *VideoInfo {
	var chosen *VideoInfo
	// kidsRefused: one of the two answered UNPLAYABLE or ERROR, upstream's
	// _is_unplayable / _is_error_response, the refusal a made-for-kids video
	// gets from both (see the ios_producer step below the loop).
	kidsRefused := false
	for _, fb := range []struct {
		client constants.YouTubeClientConfig
		label  string
		level  int
	}{
		{constants.VisionOSClient, "visionos", AuthLevelVisionOS},
		{constants.AndroidVRClient, "android_vr", AuthLevelAndroidVR},
	} {
		var fbResult *VideoInfo
		var fbErr error
		alreadyPooled := false
		// slot is the caller's prefetch for THIS client, in either direction:
		// an answer to reuse, or an empty record to fill.
		var slot *cookielessPrefetch
		for _, pf := range prefetched {
			if pf != nil && pf.clientName == fb.client.ClientName {
				slot = pf
				break
			}
		}
		if slot != nil && (slot.result != nil || slot.err != nil) {
			fbResult, fbErr, alreadyPooled = slot.result, slot.err, slot.pooled
		} else {
			// Either no prefetch for this client, or an EMPTY one — nil result
			// AND nil error, which is "not attempted", never a veto. Reading it
			// as a veto silently dropped the last-resort client from the chain
			// (close-review Finding 7).
			fbResult, fbErr = tally.note(p.fetchWithCookielessClient(ctx, videoID, visitorData, fb.client))
			if slot != nil {
				// Write back, so the caller reads this answer instead of
				// asking the same client the same question again in the same
				// extraction (close-review Finding 6).
				slot.result, slot.err = fbResult, fbErr
			}
		}
		level := fb.level
		if fb.client.ClientName == constants.VisionOSClient.ClientName {
			// Asked, whatever it answered, and ranked first while no player
			// JS challenge can be solved (jslessState).
			level = extractionStateFrom(ctx).noteVisionOS(fbResult, fbErr)
		}
		if fbErr != nil {
			p.logger.Debug("[PlayerApi] cookieless fallback failed",
				slog.String("client", fb.label), slog.String("error", fbErr.Error()))
			continue
		}
		if fbResult == nil {
			// Defensive: every fetch path above returns a result or an error,
			// and an empty prefetch is now fetched rather than skipped.
			continue
		}
		if fbResult.PlayabilityStatus == "UNPLAYABLE" || fbResult.PlayabilityStatus == "ERROR" {
			kidsRefused = true
		}
		stampManifestSources(fbResult, fb.label)
		if !alreadyPooled {
			collectFormats(formatPool, fbResult.Formats, fb.label, level)
			if slot != nil {
				slot.pooled = true
			}
		}
		p.logger.Debug("[PlayerApi] cookieless fallback result",
			"client", fb.label,
			"formats", len(fbResult.Formats),
			"urllessFormats", fbResult.FormatDiag.URLlessFormats,
			"sabrForced", fbResult.FormatDiag.SabrForced,
			"streamStatus", fbResult.StreamStatus,
			"playability", string(fbResult.PlayabilityError))

		if chosen != nil {
			// Already have a usable result; this client is only still being
			// consulted for a DASH manifest it might carry. Keep going until
			// one actually supplies it — an unconditional break here would
			// silently make a third entry in the list unreachable and falsify
			// the "chain keeps going" contract documented above.
			if fbResult.PlayabilityError == PlayabilityOK && fbResult.DashManifestURL != "" {
				p.logger.Info("[PlayerApi] DASH manifest sourced from cookieless fallback",
					"videoID", videoID, "client", fb.label)
				chosen.DashManifestURL, chosen.DashManifestSource, chosen.DashManifestAvailableAt = fbResult.DashManifestURL, fb.label, fbResult.DashManifestAvailableAt
				chosen.DashManifestPlayerURL = fbResult.DashManifestPlayerURL
				break
			}
			continue
		}

		if fbResult.PlayabilityError == PlayabilityOK && hasAdequateFormats(fbResult) {
			chosen = fbResult
			// Consult the next client for a manifest only when this live
			// result has neither a DASH manifest NOR the split adaptive
			// formats that make one unnecessary. Checked against the whole
			// pool, since the strategy switch sees the deduplicated pool
			// rather than this one client's slice.
			needsDash := (fbResult.StreamStatus == StreamLive || fbResult.StreamStatus == StreamUpcoming) &&
				fbResult.DashManifestURL == "" &&
				!HasSplitAdaptiveFormats(*formatPool)
			if !needsDash {
				break
			}
		}
	}
	if chosen == nil && kidsRefused {
		chosen = p.tryIOSProducer(ctx, videoID, visitorData, formatPool, tally)
	}
	return chosen
}

// tryIOSProducer is yt-dlp's made-for-kids fallback (7940e14e3, #17866; the
// signed-out check dropped in 29fd6035d, #18188): visionos or android_vr
// answered UNPLAYABLE or ERROR and the watch page says "made for kids" — a
// video neither serves — so ios_producer is asked, the one cookieless client
// that does. Only on an extraction that read a watch page saying so
// (extractionState.madeForKids): the chain's page-less callers
// (CookielessFormats, the challenge-free HLS master) have no page to read it
// off, as upstream has none without a webpage. Its formats are pooled like
// any chain client's, and its answer is the chain's result when it is
// playable with adequate formats; nil otherwise. That it was asked is kept
// (kidsFallback), for the public cascade's web_embedded step, upstream's
// second client for the same case.
func (p *PlayerAPI) tryIOSProducer(ctx context.Context, videoID, visitorData string, formatPool *[]Format, tally *mismatchTally) *VideoInfo {
	st := extractionStateFrom(ctx)
	if st == nil || !st.madeForKids.Load() {
		return nil
	}
	st.kidsFallback.Store(true)
	p.logger.Info("[PlayerApi] made-for-kids video refused by the cookieless clients, trying ios_producer", "videoID", videoID)
	info, err := tally.note(p.fetchWithCookielessClient(ctx, videoID, visitorData, constants.IOSProducerClient))
	if err != nil {
		p.logger.Debug("[PlayerApi] cookieless fallback failed",
			slog.String("client", "ios_producer"), slog.String("error", err.Error()))
		return nil
	}
	if info == nil {
		return nil
	}
	stampManifestSources(info, "ios_producer")
	collectFormats(formatPool, info.Formats, "ios_producer", AuthLevelIOSProducer)
	p.logger.Debug("[PlayerApi] cookieless fallback result",
		"client", "ios_producer",
		"formats", len(info.Formats),
		"urllessFormats", info.FormatDiag.URLlessFormats,
		"sabrForced", info.FormatDiag.SabrForced,
		"streamStatus", info.StreamStatus,
		"playability", string(info.PlayabilityError))
	if info.PlayabilityError == PlayabilityOK && hasAdequateFormats(info) {
		return info
	}
	return nil
}

// fetchWithEmbedded performs a WEB_EMBEDDED_PLAYER request. fetchEmbedPage
// controls the extra embed-page round trip that sources encryptedHostFlags.
//
// This is a DELIBERATE DIVERGENCE from yt-dlp, not parity with it. Upstream
// attaches encryptedHostFlags to every web_embedded player request
// (_video.py: "there is no harm in including encryptedHostFlags with all
// web_embedded player requests"), sourcing it from the embed-page ytcfg it
// fetches anyway, and names the enforcement experiment
// embeds_enable_encrypted_host_flags_enforcement. Moombox skips that fetch
// on the authed-cascade call because the call is already a second round trip
// on a path that includes mid-download 403 credential recovery, and a third
// would be worse: that recovery runs under min(45s, MaxTimeout/3), as little
// as 10s at the configured floor.
//
// Known failure mode of the trade-off: for an account enrolled in the
// enforcement experiment, the cascade call returns nothing usable, so its
// round trip buys nothing. It is still not harmful — web_embedded only
// contributes to the format pool and never drives classification — but if
// authenticated extractions ever come back short a client, pass true here
// first. The age-restriction bypass already passes true, so that path (where
// web_embedded is load-bearing rather than supplementary) is unaffected.
//
// A call whose context is marked probe-only (withProbeOnlyCall — the status
// probe's signed-out escalation, probeVideoStatusEmbedded) mints no PLAYER PO
// token, as no probe does (owner decision O-R), and carries the remembered
// player's STS like every probe (probePlayer), unless the embed page it
// fetches names another player, which is then the call's.
func (p *PlayerAPI) fetchWithEmbedded(ctx context.Context, videoID string, ytcfg *YtcfgData, sts int, fetchEmbedPage bool) (*VideoInfo, error) {
	ctx = withPlayerClient(ctx, constants.WebEmbeddedClient.ClientName)
	probeOnly := playerCallScopeFrom(ctx).probeOnly
	apiURL := innertubeURL(constants.YouTubeURLs.API+"/player", p.APIKey())

	// Fetch embed page for encryptedHostFlags
	var embedResult *EmbedPageResult
	if fetchEmbedPage {
		var err error
		embedResult, err = FetchEmbedPage(ctx, videoID, p.embedPageCookieHeader(ctx))
		if err == nil {
			// Kept only when the page was fetched with the jar's session
			// (embedPageCookieHeader): the store reads that off the request.
			p.auth.OfferReply(embedResult.reply)
		}
		if err != nil {
			p.logger.Warn("[PlayerApi] Failed to fetch embed page", slog.String("error", err.Error()))
			// Continue without encryptedHostFlags — it may still work
		}
	}
	// The embed page is this client's config page (yt-dlp's _download_ytcfg
	// reads web_embedded's ytcfg off it): the call goes out on the player it
	// names, ahead of the extraction's, with its STS, and sends its context
	// and client version (playerForClient, clientContext). The player is
	// remembered for later extractions too (resolvePlayerURL).
	var embedCfg *YtcfgData
	if embedResult != nil {
		embedCfg = embedResult.Ytcfg
		if embedResult.PlayerURL != "" {
			p.rememberPlayerURL(embedResult.PlayerURL, "embed page")
		}
	}
	ytcfg, sts = p.playerForClient(ctx, constants.WebEmbeddedClient, ytcfg, sts, embedCfg)

	// The call goes out as the visitor the embed page was served to, in
	// X-Goog-Visitor-Id and in the context alike: the page's
	// encryptedHostFlags are issued to that visitor, and beside another's
	// YouTube refuses every video ("This video is unavailable. Error code:
	// 152 - 18", measured 2026-12-17 with the watch page's id in either
	// place). Upstream never meets the case: its cookie jar carries the
	// watch page's cookies to the embed page, so the two pages state one
	// visitor. So does a signed-out cascade here (embedPageCookieHeader),
	// and this is then no change at all; it decides where the pages still
	// disagree: a watch page that set no cookies or was not fetched, the
	// status probe's escalation, which reads no watch page. The copy keeps
	// the extraction's ytcfg as it was.
	if v := embedPageVisitor(embedCfg); v != "" && (ytcfg == nil || ytcfg.VisitorData != v) {
		own := YtcfgData{}
		if ytcfg != nil {
			own = *ytcfg
		}
		own.VisitorData = v
		ytcfg = &own
	}

	// No Referer on the player call. It used to carry
	// https://www.youtube.com/embed/<id> while its context claimed reddit as
	// the embedding page — two hosts in one request. Upstream's player call
	// sends none (generate_api_headers, _base.py:980-999): the Referer
	// belongs to the embed page fetch, where it is the embedUrl
	// (FetchEmbedPage, f2bd3202c).
	headers := p.auth.GenerateAPIHeaders(constants.WebEmbeddedClient, ytcfg)

	// The context: the embed page's own where it stated one, the pinned
	// table's otherwise, with the embedding page beside it either way —
	// yt-dlp's _fix_embedded_ytcfg ("can be any valid non-YouTube URL").
	visitorData := ""
	if ytcfg != nil {
		visitorData = ytcfg.VisitorData
	}
	innertubeContext, fromPage := clientContext(constants.WebEmbeddedClient, embedCfg, visitorData)
	if fromPage {
		applyPageClientHeaders(headers, embedCfg, innertubeContext)
	}
	thirdParty := map[string]any{}
	if tp, ok := innertubeContext["thirdParty"].(map[string]any); ok {
		thirdParty = maps.Clone(tp)
	}
	thirdParty["embedUrl"] = embedThirdPartyURL
	innertubeContext["thirdParty"] = thirdParty

	postData := map[string]any{
		"context":        innertubeContext,
		"videoId":        videoID,
		"contentCheckOk": true,
		"racyCheckOk":    true,
	}

	// Build playback context with encryptedHostFlags
	pbCtx := map[string]any{
		"html5Preference": "HTML5_PREF_WANTS",
	}
	if sts > 0 {
		pbCtx["signatureTimestamp"] = sts
	}
	if embedResult != nil && embedResult.EncryptedHostFlags != "" {
		pbCtx["encryptedHostFlags"] = embedResult.EncryptedHostFlags
	}
	postData["playbackContext"] = map[string]any{
		"contentPlaybackContext": pbCtx,
	}

	// Inject PO token for WEB_EMBEDDED (same rationale as fetchWithClient):
	// bound to the video ID per upstream's PLAYER-context rule, minted via
	// the sidecar's cached minter (homepage pair, /att/get fallback).
	if !probeOnly && p.potProvider != nil && ytcfg != nil && ytcfg.VisitorData != "" {
		if poToken, err := p.potProvider.GeneratePoTokenString(ctx, videoID, false); err == nil && poToken != "" {
			postData["serviceIntegrityDimensions"] = map[string]any{"poToken": poToken}
		} else if err != nil {
			p.logger.Debug("[PlayerApi] PO token generation failed for WEB_EMBEDDED, continuing without", slog.String("error", err.Error()))
		}
	}

	body, err := json.Marshal(postData)
	if err != nil {
		return nil, fmt.Errorf("marshal request body: %w", err)
	}

	// Stamped here rather than at each of the three cascade sites that take a
	// web_embedded result in: this client has one label wherever it is asked.
	info, err := p.doRetryRequest(ctx, apiURL, body, headers, ytcfg, "WEB_EMBEDDED", videoID)
	stampManifestSources(info, "web_embedded")
	return info, err
}

// embedPageVisitor is the visitor id an embed page states: its Innertube
// context's, else its ytcfg's VISITOR_DATA; "" for no page or a page that
// states none.
func embedPageVisitor(cfg *YtcfgData) string {
	if cfg == nil {
		return ""
	}
	if c, ok := cfg.InnertubeContext["client"].(map[string]any); ok {
		if v, _ := c["visitorData"].(string); v != "" {
			return v
		}
	}
	return cfg.VisitorData
}

// embedPageCookieHeader is the Cookie header the embed page is fetched with
// (owner decision D24, 2026-10-31): the page cookies when the jar is signed
// in — its session, with an English PREF, as yt-dlp's cookiejar sends the
// session on this page as on every other request (_download_ytcfg goes out
// through the same jar) — and otherwise the consent and language pair, with
// the cookies the extraction's own watch page set behind it (ctx's
// extractionState, noted by the public cascade): YouTube then serves the
// embed page to the watch page's visitor, as it does to yt-dlp, whose jar
// holds them, and the page's encryptedHostFlags are issued to the visitor
// the call and its tokens name. Measured 2026-12-17: with every cookie the
// watch page set the embed page states that page's visitor; with the consent
// pair alone, or with VISITOR_INFO1_LIVE alone, a new one. Outside a cascade
// (the status probe's escalation, a client's config page) it is the pair
// alone, and the call goes out as the embed page's own visitor
// (embedPageVisitor).
// Signed in is HasAuthCookies, the predicate that sends an extraction down
// the authenticated cascade (Service.GetVideoInfo) and the status probe's
// escalation to the authenticated TV probe, so the age-gate retry of the
// authenticated cascade fetches the page signed in and that of the public
// cascade, like the probe's signed-out escalation, fetches it as anonymously
// as the public watch page (GetVideoInfoPublic): a half-cleared jar's
// leftover SAPISID stays off it. It used to be the consent pair on every
// path, so an account's embed page was read signed out — flags for a viewer
// the player call, which carries the jar's cookies (GenerateAPIHeaders), is
// not.
func (p *PlayerAPI) embedPageCookieHeader(ctx context.Context) string {
	if p.auth.HasAuthCookies() {
		return p.auth.PageCookieHeader()
	}
	h := p.auth.ConsentCookieHeader()
	if c := extractionStateFrom(ctx).watchPageCookieFragment(); c != "" {
		h += "; " + c
	}
	return h
}

// noteWatchPageCookies records the cookies the signed-out cascade's watch
// page set, for the embed page fetch of the same extraction. Safe on a nil
// state.
func (s *extractionState) noteWatchPageCookies(fragment string) {
	if s != nil && fragment != "" {
		s.watchPageCookies.Store(&fragment)
	}
}

// watchPageCookieFragment is what noteWatchPageCookies recorded; "" outside
// a cascade and where the page set none.
func (s *extractionState) watchPageCookieFragment() string {
	if s == nil {
		return ""
	}
	if c := s.watchPageCookies.Load(); c != nil {
		return *c
	}
	return ""
}

// innertubeErrorDetailMax bounds what a failure message may quote back from
// YouTube's body. yt-dlp peeks 512 bytes for the same purpose.
const innertubeErrorDetailMax = 512

// innertubeErrorDetail extracts YouTube's own explanation of a non-200
// Innertube response — `{"error":{"message":"…","status":"…"}}`, e.g.
// "Precondition check failed." / "FAILED_PRECONDITION", or "Request is missing
// required authentication credential". Returns "" for any body that is not
// that shape, so a CDN's HTML error page is never quoted into a log line.
//
// The body is DECODED rather than truncated first: chopping at 512 bytes would
// break the JSON and lose the message this exists to surface. The bound is
// applied to the OUTPUT instead, on a rune boundary — YouTube localises
// error.message, and a string slice is a BYTE operation.
func innertubeErrorDetail(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	detail := sanitizeErrorDetail(e.Error.Status + ": " + e.Error.Message)
	detail = strings.TrimSpace(strings.TrimPrefix(detail, ": "))
	detail = strings.TrimSuffix(detail, ":")
	if detail == "" {
		return ""
	}
	if len(detail) > innertubeErrorDetailMax {
		detail = detail[:innertubeErrorDetailMax]
		// Walk back off a rune the cut split. sanitizeErrorDetail left the
		// string valid UTF-8, so this runs at most three times.
		for len(detail) > 0 && !utf8.ValidString(detail) {
			detail = detail[:len(detail)-1]
		}
	}
	return detail
}

// sanitizeErrorDetail makes YouTube's own text safe to put in a one-line log
// record and in the job's error column. That text is attacker-adjacent — it
// comes back from a remote service and is not ours to trust — so every control
// character becomes a space: a newline would split the log line, and an ESC is
// the lead byte of an ANSI sequence a terminal would obey. strings.Map decodes
// runes, so invalid UTF-8 in the message is replaced with U+FFFD on the same
// pass and the result is always a valid string.
//
// C0 is not the whole set (close-review Finding 3). The C1 block carries NEL
// (U+0085), which several log viewers break a line on exactly as they do "\n";
// U+2028/U+2029 are LINE and PARAGRAPH SEPARATOR and do the same; and the bidi
// overrides (U+202A-202E) and isolates (U+2066-2069) reverse the VISUAL order
// of everything after them in a terminal or the dashboard's job row, so a
// substitute video id or an HTTP code can be made to read as something else.
//
// Deliberately NOT all of unicode.Cf: U+200D (ZERO WIDTH JOINER) holds
// multi-person emoji together and appears in ordinary localised text.
func sanitizeErrorDetail(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r < 0x20, r >= 0x7f && r <= 0x9f:
			return ' '
		case r == 0x2028, r == 0x2029:
			return ' '
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return ' '
		}
		return r
	}, s)
}

// innertubeHTTPError formats a non-200 Innertube failure. The "<label> API
// error: HTTP <code>" prefix is load-bearing: worker/probe_classify.go matches
// on the "HTTP <code>" substring to decide whether a probe error is transient,
// so YouTube's own text is APPENDED to it, never substituted for it.
func innertubeHTTPError(clientLabel string, status int, body []byte) error {
	if detail := innertubeErrorDetail(body); detail != "" {
		return fmt.Errorf("%s API error: HTTP %d — %s", clientLabel, status, detail)
	}
	return fmt.Errorf("%s API error: HTTP %d", clientLabel, status)
}

// HTTPRateLimitError is an Innertube 429: YouTube saying "too many requests"
// to this client's call, which doRetryRequest returns at once rather than
// retrying. It reads as innertubeHTTPError's text — the "HTTP 429" that
// worker/probe_classify.go calls transient stays at its head — with the
// Retry-After YouTube asked for, when it asked, after it. Unwrap gives that
// text; the worker reads RetryAfter off the chain (errors.As) as the least
// it waits before a backlog VOD it requeues for the failure is fetched again.
type HTTPRateLimitError struct {
	Err        error
	RetryAfter time.Duration // zero: the response named no wait
}

func (e *HTTPRateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("%s (Retry-After %s)", e.Err.Error(), e.RetryAfter)
	}
	return e.Err.Error()
}

func (e *HTTPRateLimitError) Unwrap() error { return e.Err }

// retryAfter reads a Retry-After header — delta-seconds, or an HTTP-date
// measured from now (RFC 9110 §10.2.3). Zero for none, for one that cannot be
// read, and for a date already past.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return max(time.Duration(secs)*time.Second, 0)
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

// unknownErrorAlert returns the message of the alert a 200 response is
// retried for, or "": upstream's _extract_and_report_alerts raises the LAST
// alert of type ERROR (_base.py:1104-1127), and _extract_response retries it
// when its message says "unknown error" (_base.py:1348-1356, yt-dlp #839,
// "YouTube's servers may return errors we want to retry on in a 200 OK
// response"). Each alert is an object of one renderer, whose `type` and
// `text` (simpleText or runs) upstream reads off every value it holds.
func unknownErrorAlert(data map[string]any) string {
	alerts, _ := data["alerts"].([]any)
	last := ""
	for _, a := range alerts {
		am, ok := a.(map[string]any)
		if !ok {
			continue
		}
		for _, r := range am {
			rm, ok := r.(map[string]any)
			if !ok || !strings.EqualFold(getStr(rm, "type"), "error") {
				continue
			}
			if msg := innertubeText(rm["text"]); msg != "" {
				last = msg
			}
		}
	}
	if !strings.Contains(strings.ToLower(last), "unknown error") {
		return ""
	}
	return last
}

// playerRetryBackoffBase is the first retry delay; attempt n waits
// base<<(n-1), i.e. 1 s, 2 s, 4 s. A var rather than a const purely so tests
// can scale the ladder down instead of sleeping for real seconds; production
// never writes it.
var playerRetryBackoffBase = time.Second

// doRetryRequest performs an HTTP POST with retry logic (up to 4 attempts with
// exponential backoff). It retries what yt-dlp's _extract_response retries
// (_base.py:1322-1356 at b77c9304e): a transport error, a partial body read,
// a 5xx or a 404 (the intermittent one of ytdl-org #28289), a 200 whose body
// does not parse, and a 200 carrying an ERROR alert that says "unknown error"
// (yt-dlp #839) — all transient on YouTube's side, and each would otherwise
// push the caller on through its whole fallback chain.
//
// A 429 is returned at once (HTTPRateLimitError), as upstream returns a 403
// or a 429 at once and moves on to its next client: YouTube has just said too
// many requests, and the four attempts this used to make into it, on each of
// the five to seven clients a cascade asks, sent twenty-odd calls in seconds
// into a limit every job on the account or address shares. The job layer
// owns the backoff a rate limit wants. Every other status — a 400, a 401, a
// 403 — is returned at once, as before; upstream retries a 400 and a 401
// too, which are deterministic here.
//
// Any other ERROR alert on a 200 is left where it was before the alert
// check came: the response is parsed and its playabilityStatus decides —
// where upstream raises that alert as the client's failure
// (_extract_and_report_alerts, _base.py:1104-1127, fatal on a player call)
// and moves on to its next client (_video.py:3118-3120). Deliberately: a
// player response states its refusal in playabilityStatus, and the parse is
// what classifies one (a members-only wall, a sign-in, a rate limit); taken
// as the client's error instead, a refusal whose response also carried an
// alert would reach the worker as an unclassified "YouTube said: …", which
// it can only call transient.
//
// The backoff is bounded by the CALLER's deadline. Mid-download 403 credential
// recovery runs under min(45 s, MaxTimeout/3) — as little as 10 s at the
// configured floor — and the ladder alone is 7 s, so an unconditional sleep
// could spend the whole budget and then report context.DeadlineExceeded,
// throwing away the HTTP status that is the actual reason the caller is being
// told no. A sleep that would not leave the deadline room for the attempt it
// precedes is not taken at all; the last real error is returned instead. The
// guard reserves a full playerRetryBackoffBase beyond the sleep itself for
// that attempt's HTTP round trip — a bare "does the sleep fit" check would
// still let the *request* race the deadline in the narrow window right after
// a sleep that just barely fit. The one window the guard cannot see — the
// deadline lapsing during the attempt itself — is covered by retryExitErr.
//
// videoID is the video that was ASKED for; parsePlayerResponse rejects a
// response about any other one (yt-dlp's _invalid_player_response).
func (p *PlayerAPI) doRetryRequest(ctx context.Context, apiURL string, body []byte, headers map[string]string, ytcfg *YtcfgData, clientLabel string, videoID string) (*VideoInfo, error) {
	var playerURL string
	if ytcfg != nil {
		playerURL = ytcfg.PlayerURL
	}

	var lastErr error
	for attempt := range 4 {
		if err := ctx.Err(); err != nil {
			return nil, retryExitErr(err, lastErr)
		}
		if attempt > 0 {
			// Exponential backoff: 1s, 2s, 4s (matching p-retry default factor=2, minTimeout=1000)
			delay := playerRetryBackoffBase << (attempt - 1)
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay+playerRetryBackoffBase {
				// Every retry branch below sets lastErr before continuing, so
				// attempt > 0 always has one to return.
				p.logger.Debug("[PlayerApi] retry budget exhausted, returning the last error",
					slog.String("client", clientLabel),
					slog.Int("attempt", attempt+1),
					slog.Duration("wouldSleep", delay))
				return nil, lastErr
			}
			if err := utils.Sleep(ctx, delay); err != nil {
				return nil, retryExitErr(err, lastErr)
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := apiClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		// The player reply states no session verdict of its own. A client
		// whose request carried no cookies offers nothing the store keeps.
		p.auth.OfferReply(cookies.ReplyOf(resp).From("player", clientLabel, cookies.ReplyNoVerdict))

		respBody, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		resp.Body.Close()
		if err != nil {
			// Partial body read (truncated CDN response, transient network
			// hiccup). Retry rather than fall through to the next client.
			lastErr = fmt.Errorf("%s read body: %w", clientLabel, err)
			p.logger.Debug("[PlayerApi] Body read failed, retrying",
				slog.String("client", clientLabel),
				slog.Int("attempt", attempt+1),
				slog.String("error", err.Error()))
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, &HTTPRateLimitError{
				Err:        innertubeHTTPError(clientLabel, resp.StatusCode, respBody),
				RetryAfter: retryAfter(resp.Header, time.Now()),
			}
		}
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusNotFound {
			lastErr = innertubeHTTPError(clientLabel, resp.StatusCode, respBody)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, innertubeHTTPError(clientLabel, resp.StatusCode, respBody)
		}

		var data map[string]any
		if err := json.Unmarshal(respBody, &data); err != nil {
			// A 200 with unparseable JSON usually means a truncated or
			// HTML-wrapped edge response; retry so a one-off CDN glitch
			// does not knock us off to the next client for good.
			lastErr = fmt.Errorf("%s parse response: %w", clientLabel, err)
			p.logger.Debug("[PlayerApi] JSON unmarshal failed, retrying",
				slog.String("client", clientLabel),
				slog.Int("attempt", attempt+1),
				slog.Int("bodyLen", len(respBody)),
				slog.String("error", err.Error()))
			continue
		}
		if msg := unknownErrorAlert(data); msg != "" {
			// Upstream's text for the alert it raises, "YouTube said: …", and
			// YouTube's own words made safe for a log line as an error body's
			// are (innertubeErrorDetail). No "HTTP <code>" in it: what
			// probe_classify cannot place it calls transient, as this is.
			lastErr = fmt.Errorf("%s API error: YouTube said: %s", clientLabel, sanitizeErrorDetail(msg))
			p.logger.Debug("[PlayerApi] 200 carried an unknown-error alert, retrying",
				slog.String("client", clientLabel),
				slog.Int("attempt", attempt+1))
			continue
		}
		return p.parsePlayerResponse(ctx, data, playerURL, ytcfg, videoID)
	}
	return nil, lastErr
}

// retryExitErr is what doRetryRequest reports when ctx ends between attempts.
// A lapsed DEADLINE keeps the last attempt's own error: the "HTTP <code>"
// text worker/probe_classify.go keys on is the actual reason the caller is
// being told no, and the budget merely ran out while it was being retried —
// the same rule the deadline guard applies, here for a deadline that lapsed
// during the attempt itself. CANCELLATION still wins over any HTTP error: a
// cancelled context is the user's or the shutdown's verdict (engine's
// cancelErr reports it as context.Canceled, probe_classify's classCancelled
// abandons on it), and a stale 503 must not turn that abort into a counted
// failure. With no attempt made yet there is nothing to prefer.
func retryExitErr(ctxErr, lastErr error) error {
	if lastErr != nil && !errors.Is(ctxErr, context.Canceled) {
		return lastErr
	}
	return ctxErr
}

// embeddedUsable reports whether a web_embedded answer is one a gate's retry
// returns: playable, with adequate formats or an HLS master. The master
// counts since yt-dlp c7fb478d2 (#17684): a session YouTube answers
// web_embedded with SABR alone — no URL on any format but the muxed 360p
// itag 18 — still gets the pre-merged HLS formats (91-96) under the Safari
// identity the client now carries, and upstream downloads those. The worker
// routes such a result to the HLS strategy (selectDownloadStrategy).
func embeddedUsable(info *VideoInfo) bool {
	return info != nil && info.PlayabilityError == PlayabilityOK && (hasAdequateFormats(info) || info.HlsManifestURL != "")
}

// carryHLSManifest gives target the HLS master an earlier client of the same
// extraction returned, where target has none of its own. The master a
// Safari-identity web client returns is what that identity is asked for
// (yt-dlp's web_safari note: "Safari UA returns pre-merged video+audio ...
// HLS formats"), and an extraction that ends on another client's answer —
// the lead having no formats — must not lose it.
func carryHLSManifest(target, from *VideoInfo) {
	if target == nil || from == nil || target == from || target.HlsManifestURL != "" || from.HlsManifestURL == "" {
		return
	}
	target.HlsManifestURL, target.HlsManifestSource, target.HlsManifestAvailableAt = from.HlsManifestURL, from.HlsManifestSource, from.HlsManifestAvailableAt
	target.HlsManifestPlayerURL = from.HlsManifestPlayerURL
}

func hasAdequateFormats(info *VideoInfo) bool {
	hasVideo := false
	hasAudio := false
	for _, f := range info.Formats {
		if f.IsVideo() {
			hasVideo = true
		}
		if f.IsAudio() {
			hasAudio = true
		}
	}
	return hasVideo && hasAudio
}

func mergeWatchPageMetadata(target *VideoInfo, source *VideoInfo) {
	if source == nil {
		return
	}
	// Always prefer watch page's ScheduledStartTime — its microformat
	// liveBroadcastDetails.startTimestamp is the authoritative source that
	// YouTube updates for rescheduled streams. Other clients may only have
	// liveStreamability.scheduledStartTime (epoch) which YouTube does not
	// always update on reschedule.
	if source.ScheduledStartTime != "" {
		target.ScheduledStartTime = source.ScheduledStartTime
	}
	if target.Description == "" {
		target.Description = source.Description
	}
	if target.ThumbnailURL == "" {
		target.ThumbnailURL = source.ThumbnailURL
	}
	if target.Title == UnknownTitleSentinel && source.Title != UnknownTitleSentinel {
		target.Title = source.Title
	}
	if target.ChannelName == UnknownChannelSentinel && source.ChannelName != UnknownChannelSentinel {
		target.ChannelName = source.ChannelName
	}
	if target.ChannelID == "" {
		target.ChannelID = source.ChannelID
	}
	if target.DashManifestURL == "" {
		target.DashManifestURL = source.DashManifestURL
		target.DashManifestSource = source.DashManifestSource
		target.DashManifestAvailableAt = source.DashManifestAvailableAt
		target.DashManifestPlayerURL = source.DashManifestPlayerURL
	}
	if target.HlsManifestURL == "" {
		target.HlsManifestURL = source.HlsManifestURL
		target.HlsManifestSource = source.HlsManifestSource
		target.HlsManifestAvailableAt = source.HlsManifestAvailableAt
		target.HlsManifestPlayerURL = source.HlsManifestPlayerURL
	}
	if target.PlayerURL == "" {
		target.PlayerURL = source.PlayerURL
	}
	if target.LengthSeconds == nil && source.LengthSeconds != nil {
		target.LengthSeconds = source.LengthSeconds
	}
	if target.EndTimestamp == "" {
		target.EndTimestamp = source.EndTimestamp
	}
	// The premiere signal needs the microformat, which a non-web client's
	// response may not carry; the watch page's does.
	if source.IsPremiere {
		target.IsPremiere = true
	}
	if target.UploadDate == "" {
		target.UploadDate = source.UploadDate
	}
}

// stampManifestSources records label — the client's Format.Source label — as
// the source of each manifest URL info carries. The cascade calls it where
// each client result enters it (fetchWithEmbedded stamps its own, since that
// client has one label everywhere), so every later hand-off — a DASH
// adoption into another result, the watch-page merge, the return itself —
// moves a URL together with its client. The live strategies read the source
// to decide whether a manifest takes a GVS PO token (GvsTokenRequired): a
// WEB-family manifest is tokenised, a tv, web_embedded, visionos or
// android_vr manifest rides bare, and an unrecorded one is treated as bare
// too — safe, but it would strip the token from a WEB-family manifest that
// requires it, which is why no site may skip this.
func stampManifestSources(info *VideoInfo, label string) {
	if info == nil {
		return
	}
	if info.DashManifestURL != "" {
		info.DashManifestSource = label
	}
	if info.HlsManifestURL != "" {
		info.HlsManifestSource = label
	}
}

// CookielessFormats runs the cookieless chain alone (visionos, then
// android_vr — tryCookielessFallbacks) and returns every format it pooled,
// each labelled with its client and AuthLevel. It is the VOD missing_pot
// re-extract's fetch: when no GVS token can be minted and the extraction's
// pool holds no token-free copy of the chosen streams (the cascade skips this
// chain whenever web_creator was adequate), the worker merges these into a
// copy of its pool (MergeFormatPool) so the dedup shadow can supply them.
//
// The pool is what matters, not the chain's chosen result: an inadequate
// client's formats are pooled before the adequacy check, and one stream is
// all a degrade may need. Each client's own failure is Debug-logged inside
// the chain; an empty pool is the one error, wrapping the last client
// failure (a timeout, a cancel, an HTTP status) when there was one.
func (p *PlayerAPI) CookielessFormats(ctx context.Context, videoID, visitorData string) ([]Format, error) {
	ctx = withExtractionState(ctx)
	extractionStateFrom(ctx).markJSLess(p.jsLess(p.rememberedPlayerURL()))
	formatPool := []Format{}
	tally := &mismatchTally{}
	p.tryCookielessFallbacks(ctx, videoID, visitorData, &formatPool, tally, nil)
	if len(formatPool) == 0 {
		if tally.lastErr != nil {
			return nil, fmt.Errorf("cookieless clients returned no formats: %w", tally.lastErr)
		}
		return nil, errors.New("cookieless clients returned no formats")
	}
	return formatPool, nil
}
