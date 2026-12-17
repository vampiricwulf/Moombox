package youtube

import (
	"context"
	"time"

	"github.com/vampiricwulf/Moombox/internal/cipher"
)

// The player JS URL is what every signature and n solve, and the STS every
// player call carries, are keyed on. The watch page used to be its only
// source (jsURLRegex), so one failed or player-less page left the whole
// extraction without one: STS 0, the DASH and HLS strategies skipping n, and
// every VOD and manifest-free resolve failing (audit G2). yt-dlp reads it off
// each client's own config page, else the watch page's, and until 129be0853
// (#18135) fetched the iframe API when none named one (_download_player_url,
// b6de707d1 / #860). Upstream dropped that fetch with the rework, its
// per-client config pages standing in for it, and so has Moombox, now that
// it reads those pages too (clientConfig).
//
// A client's call goes out on the player its own config page names
// (playerForClient). The extraction's own player — the one the watch page's
// formats, the page-less clients' STS and the JS-less ranking are decided on
// — is, in resolvePlayerURL's order: the watch page's; else the last player
// any page named (the homepage Service.Init and the account-session read
// fetch anyway, a client config page, an embed page, an earlier watch page),
// whatever its age. An older URL is not wrong: YouTube serves a superseded
// player, and answers its STS, for a good while after a rotation.

// pagePlayerURL reads the player URL off a page — the homepage, an embed
// page, and the watch page through watchPagePlayerURL — as yt-dlp's
// _extract_player_url reads one off any client's ytcfg: the first jsUrl /
// PLAYER_JS_URL / scriptSrc that names a player (cipher.PlayerIDOf), on its
// family's one variant (normalizePlayerJSURL). "" when none does. A URL from any of
// these is remembered and handed to extractions that never saw the page, so
// one that names no player — a leading desktop_polymer scriptSrc — must not
// get that far; nor can it serve the page's own extraction, whose solver
// would fetch it as a player. Upstream never takes one either: it reads only
// PLAYER_JS_URL and jsUrl, and _extract_player_info raises on a URL with no
// /s/player/<id>/ (_video.py:2149-2155, 2194-2198).
func pagePlayerURL(page string) string {
	for _, m := range jsURLRegex.FindAllStringSubmatch(page, -1) {
		if u := normalizePlayerJSURL(m[1]); cipher.PlayerIDOf(u) != "" {
			return u
		}
	}
	return ""
}

// watchPagePlayerURL is pagePlayerURL over the watch page's bytes. It walks
// the matches one at a time rather than collecting them, and never turns the
// ~5 MB page into a string: on a page whose first match names the player it
// costs what the first-match read it replaced did. That read took the first
// match whatever it named, so a page
// leading with a non-player scriptSrc ran its extraction on that script and
// had it remembered for six hours as the fallback (resolvePlayerURL), over
// the homepage's real player.
func watchPagePlayerURL(page []byte) string {
	for rest := page; ; {
		loc := jsURLRegex.FindSubmatchIndex(rest)
		if loc == nil {
			return ""
		}
		if u := normalizePlayerJSURL(string(rest[loc[2]:loc[3]])); cipher.PlayerIDOf(u) != "" {
			return u
		}
		rest = rest[loc[1]:]
	}
}

// rememberPlayerURL records u as the player the latest source named — source
// says which, for the line that adopts it. A no-op for "".
func (p *PlayerAPI) rememberPlayerURL(u, source string) {
	if u == "" {
		return
	}
	p.playerURLMu.Lock()
	p.playerURL, p.playerURLAt, p.playerURLSource = u, time.Now(), source
	p.playerURLMu.Unlock()
}

// resolvePlayerURL is the player URL an extraction runs on: fromPage, the
// watch page's own (remembered for later extractions), or — when the page
// named none or could not be had — the last player any page named. "" only
// when no source has ever named one. The URL comes back on its family's
// variant (settlePlayerFamily).
//
// Called before extractSTS, so STS, the watch page's own parse and every
// client call of the extraction that has no config page of its own carry the
// URL it finds, as upstream's webpage player does.
func (p *PlayerAPI) resolvePlayerURL(ctx context.Context, videoID, fromPage string) string {
	return p.settlePlayerFamily(ctx, p.sourcePlayerURL(ctx, videoID, fromPage))
}

// fetchPlayerSTS is cipher.FetchPlayerSTS behind a package var, so the tests
// of settlePlayerFamily reach no network. Production never writes it.
var fetchPlayerSTS = cipher.FetchPlayerSTS

// settlePlayerFamily is the URL an extraction runs on for the player u
// names: the one variant of its family this install fetches
// (cipher.CanonicalPlayerURL). For a variant yt-dlp's tables name the family
// is read off the name, and that is every URL but a new build's. For one
// they do not name, the family is what the player's own body states — the
// digits behind the fifth of its signature timestamp (yt-dlp's
// _construct_player_url since 4a30f99a1, #18247): none is a regular player,
// "001" a `tcl` one. The name alone would send a `tcl`-family build under a
// new name to the main variant and a five-digit timestamp, and YouTube
// answers a client's call only for the family it stated.
//
// The body is fetched as the page named it and not kept (the caches hold one
// variant per family), once per URL: the verdict is remembered. A read that
// fails, or states a suffix no family here has, leaves the name to decide,
// and the suffix is warned of once, as upstream warns ("Unknown STS suffix").
func (p *PlayerAPI) settlePlayerFamily(ctx context.Context, u string) string {
	if u == "" || cipher.PlayerIDOf(u) == "" {
		return u
	}
	if _, known := cipher.KnownPlayerVariant(u); known {
		return cipher.CanonicalPlayerURL(u)
	}
	p.playerURLMu.Lock()
	settled, ok := p.playerFamilies[u]
	p.playerURLMu.Unlock()
	if ok {
		return settled
	}
	sts, err := fetchPlayerSTS(ctx, u)
	if err != nil {
		p.logger.Debug("[PlayerApi] player variant is not one yt-dlp names and its STS could not be read; its name decides its family",
			"playerURL", u, "error", err.Error())
		return cipher.CanonicalPlayerURL(u)
	}
	suffix := cipher.STSSuffix(sts)
	if cipher.KnownSTSSuffix(suffix) {
		settled = cipher.PlayerURLOfFamily(u, suffix == cipher.STSSuffixTCL)
		p.logger.Info("[PlayerApi] player variant is not one yt-dlp names; its family read off its signature timestamp",
			"playerURL", u, "sts", sts, "using", settled)
	} else {
		settled = cipher.CanonicalPlayerURL(u)
		p.logger.Warn("[PlayerApi] unknown STS suffix: this player belongs to a variant family Moombox does not know, and its formats may be refused",
			"playerURL", u, "sts", sts, "suffix", suffix)
	}
	p.playerURLMu.Lock()
	if p.playerFamilies == nil || len(p.playerFamilies) >= playerFamiliesMax {
		p.playerFamilies = make(map[string]string)
	}
	p.playerFamilies[u] = settled
	p.playerURLMu.Unlock()
	return settled
}

// playerFamiliesMax bounds settlePlayerFamily's memory: a player rotates
// every day or two and a page names one URL, so a handful is a long run's.
const playerFamiliesMax = 32

// sourcePlayerURL is resolvePlayerURL's choice of source, before the URL is
// settled on its family's variant.
func (p *PlayerAPI) sourcePlayerURL(ctx context.Context, videoID, fromPage string) string {
	if fromPage != "" {
		p.rememberPlayerURL(fromPage, "watch page")
		return fromPage
	}
	p.playerURLMu.Lock()
	known, source, at := p.playerURL, p.playerURLSource, p.playerURLAt
	p.playerURLMu.Unlock()
	if known != "" {
		p.logger.Debug("[PlayerApi] watch page named no player; using the last one a page named",
			"videoID", videoID, "source", source, "age", time.Since(at).Round(time.Second), "playerURL", known)
		return known
	}
	logMiss := p.logger.Warn
	if ctx.Err() != nil {
		// The job's cancel or the caller's deadline, not a missing player.
		logMiss = p.logger.Debug
	}
	logMiss("[PlayerApi] no player URL: the watch page named none and no page has named one yet — signature and n solving are off for every client whose own config page names none",
		"videoID", videoID)
	return ""
}
