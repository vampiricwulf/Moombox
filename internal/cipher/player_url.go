package cipher

import (
	"regexp"
	"strings"
)

// mainVariantPath is the player JS path below /s/player/<id>/ of yt-dlp's
// 'main' variant, _PLAYER_JS_VARIANT_MAP['main'] in
// extractor/youtube/_video.py. Upstream's default variant became 'main' with
// df0553153 (#14079; b7b7910d9, #14430, only named the constant
// _DEFAULT_PLAYER_JS_VARIANT), was 'tv' from 1a895c18a (#15818) and 'main'
// again from 04d6974f5 (#16269), which is what b77c9304e runs. fa9a87158
// (#18124) made it 'tv' once more, because the ejs release yt-dlp ships
// (0.8.0) throws on the main variant of the players from 05a4ffc0 on; the ejs
// vendored here since 2026-11-26 (c47fb1b, with 40b7a7d's prototype helpers)
// solves it, so Moombox stays on main (owner ruling RV-11). 129be0853
// (#18135) made upstream's default 'recommended': 'tv' for a page on a
// regular variant, 'tcl' for a page on a `tcl` one (tclVariantPath). The main
// variant is the body every fetch of a regular player takes but the
// sidecar's retry (tvVariantPath): the sidecar's first (playerURLForID), and
// since a page's URL is rewritten to it (CanonicalPlayerURL), STS's and the
// goja fallback's too.
const mainVariantPath = "player_ias.vflset/en_US/base.js"

// tvVariantPath is yt-dlp's 'tv' variant of the same player
// (_PLAYER_JS_VARIANT_MAP['tv']): the body the sidecar solver has ejs solve
// with when ejs cannot solve with the main one (sidecarSolver.solve, owner
// ruling RV-11). The regular variants of one player id state one STS and give
// one answer to a challenge, so a solver can use either; what differs is the
// code ejs has to parse, and each ejs breakage so far took one of the two and
// left the other. The path has no locale. Only fetchTVPlayerJS fetches it,
// and never through PlayerCache, whose entries are keyed by player id alone.
const tvVariantPath = "tv-player-ias.vflset/tv-player-ias.js"

// tclVariantPath and tvTCLVariantPath are the same two variants in the `tcl`
// family: yt-dlp's 'tcl' (its _DEFAULT_PLAYER_JS_VARIANT_STS_V8) and
// 'tv_tcl'. A player id is published in two families. The regular variants
// (main, tv, es6, tce, ...) state a five-digit signature timestamp and give
// one answer to a challenge; the `tcl` ones (_PLAYER_JS_VARIANT_MAP_STS_V8)
// state that timestamp with three more digits behind it and give another.
// YouTube builds a response's challenges for the family whose timestamp the
// request stated, so a response is solved on a body of that family and no
// other (yt-dlp 129be0853, #18135; checked against YouTube 2026-12-10: an n
// solved on the other family's body is refused with a 403).
const (
	tclVariantPath   = "player_ias_tcl.vflset/en_US/base.js"
	tvTCLVariantPath = "tv-player-ias-tcl.vflset/tv-player-ias-tcl.js"
)

// variantOverrides are the players whose family is fetched on another
// variant than its usual one: yt-dlp's _DEFAULT_PLAYER_JS_VARIANT_OVERRIDES
// ('75013312.001>tv_tcl', 4a30f99a1 / #18247). ejs ends "no solutions" on
// player 75013312's player_ias_tcl body, for an n and a signature alike, and
// solves both with its tv-player-ias-tcl one (run 2026-12-17 on the vendored
// c47fb1b), so that body is the `tcl` family's one variant for that player:
// what the disk cache holds under its key, what STS is read from, and what
// the sidecar and the goja port — which has no tv retry of its own — are
// both handed. Keyed as every player is, the `tcl` family by tclIDSuffix.
var variantOverrides = map[string]string{
	"75013312" + tclIDSuffix: tvTCLVariantPath,
}

// familyVariantPath is the path below /s/player/<id>/ this package fetches
// for one family of a player: the main variant, the `tcl` one, or the
// player's override.
func familyVariantPath(bareID string, tcl bool) string {
	key := bareID
	if tcl {
		key += tclIDSuffix
	}
	if path, ok := variantOverrides[key]; ok {
		return path
	}
	if tcl {
		return tclVariantPath
	}
	return mainVariantPath
}

// familyVariantURL rewrites a player URL to its player's fetched variant of
// the given family, keeping scheme and host. A URL with no /s/player/<id>/
// segment comes back unchanged.
func familyVariantURL(playerURL string, tcl bool) string {
	m := playerPathIDRe.FindStringSubmatchIndex(playerURL)
	if m == nil {
		return playerURL
	}
	return playerURL[:m[1]] + familyVariantPath(playerURL[m[2]:m[3]], tcl)
}

// tclIDSuffix marks the player id of a `tcl`-family player wherever this
// package knows a player by its id: "<id>-tcl". The Solver interface, the
// disk and solver caches (CacheKey), the STS cache, the sig spec store, the
// player memory and the sidecar's own player key all take that one string, so
// the two families of one player are two players to every one of them and
// never stand in for each other. PlayerIDFromURL reads it off a URL and
// playerURLForID turns it back into one; a URL never carries it.
const tclIDSuffix = "-tcl"

// tclPathRe matches a player URL whose file is one of the `tcl` variants:
// player_ias_tcl.vflset/..., player_es6_tcl.vflset/...,
// tv-player-ias-tcl.vflset/..., player-plasma-ias-phone-tcl-en_US.vflset/...
// (yt-dlp's _PLAYER_JS_VARIANT_MAP_STS_V8). The variant is named in the first
// path segment below the player id.
var tclPathRe = regexp.MustCompile(`/s/player/[a-fA-F0-9]{8,}/[^/]*[_-]tcl\b`)

// IsTCLPlayerURL reports whether a player URL names a `tcl`-family variant.
func IsTCLPlayerURL(playerURL string) bool {
	return tclPathRe.MatchString(playerURL)
}

// splitPlayerID takes a family-qualified player id apart: the id YouTube
// publishes the player under, and whether it is the `tcl` family's.
func splitPlayerID(playerID string) (bare string, tcl bool) {
	if b, ok := strings.CutSuffix(playerID, tclIDSuffix); ok {
		return b, true
	}
	return playerID, false
}

// playerVariantURL is the URL of one variant of a player on YouTube's host.
func playerVariantURL(playerID, variantPath string) string {
	return "https://www.youtube.com/s/player/" + playerID + "/" + variantPath
}

// playerPathIDRe is yt-dlp's _extract_player_info, `/s/player/(?P<id>[a-fA-F0-9]{8,})/`:
// the player id, read only out of a /s/player/<hex>/ path segment. It is
// stricter than extractPlayerIDFromURL's split on purpose: a URL this cannot
// read is not rewritten at all, rather than rewritten around an id that may
// not be one.
var playerPathIDRe = regexp.MustCompile(`/s/player/([a-fA-F0-9]{8,})/`)

// PlayerIDOf is yt-dlp's _extract_player_info: the id of the player a URL
// names, read only out of a /s/player/<hex>/ segment, or "" when it names
// none. Unlike PlayerIDFromURL it has no fallback and logs nothing, so a
// caller can ask whether a URL names a player at all.
func PlayerIDOf(playerURL string) string {
	m := playerPathIDRe.FindStringSubmatch(playerURL)
	if m == nil {
		return ""
	}
	return m[1]
}

// PlayerURLForID is the player JS URL for a player id: the main variant, or
// the `tcl` one for a `tcl`-family id (tclIDSuffix) — the URL yt-dlp's
// _construct_player_url(player_id=..., variant=...) builds, and the one a
// source that names only the id is turned into.
func PlayerURLForID(playerID string) string {
	return playerURLForID(playerID)
}

// TCLPlayerURL is the `tcl` variant of the player a URL names, whatever
// variant the URL is on, keeping its scheme and host: what yt-dlp builds for
// a client it forces onto the eight-digit signature timestamp (FORCE_STS_SUFFIX,
// _construct_player_url(player_id=..., variant='tcl'); 2dac3f3f7, #18199). A
// URL with no /s/player/<id>/ segment comes back unchanged.
func TCLPlayerURL(playerURL string) string {
	return familyVariantURL(playerURL, true)
}

// CanonicalPlayerURL rewrites a player JS URL to the one variant of its
// family this package fetches, keeping its scheme and host:
// .../s/player/<id>/<a regular variant> becomes
// .../s/player/<id>/player_ias.vflset/en_US/base.js, and
// .../s/player/<id>/<a tcl variant> becomes
// .../s/player/<id>/player_ias_tcl.vflset/en_US/base.js. A URL with no
// /s/player/<id>/ segment comes back unchanged.
//
// yt-dlp rewrites every player URL it reads off a page the same way
// (_construct_player_url with the default 'recommended' variant, 129be0853 /
// #18135): the family is the page's and is kept, because the page's
// timestamp and challenges belong to it; the build within the family is
// substituted. Upstream's regular substitute is 'tv'; Moombox's is 'main',
// with 'tv' as the sidecar's retry (owner ruling RV-11). Upstream's `tcl`
// substitute is 'tcl' (player_ias_tcl), and so is Moombox's, with 'tv_tcl'
// as the retry.
//
// One variant per family means one body under each cache key. Moombox once
// fetched the page's variant as given for STS and the goja fallback while
// the sidecar fetched the main one, and the disk cache keys a player by its
// id: the two overwrote each other's ~3 MB file in turn, each body-length
// change read as a rotation that dropped the preprocessed copy and the
// compiled solver, and a main fetch replayed the other variant's
// If-Modified-Since / ETag, so a 304 handed the sidecar the other variant's
// body (audit G50). The two families do not meet that way: a `tcl` player's
// id carries tclIDSuffix into every key.
//
// The locale goes BEYOND upstream: yt-dlp reads player_ias.vflset/de_DE as
// the main variant already (its variant match takes any locale in place of
// en_US, _get_player_id_variant_and_path) and fetches it as the page gave
// it. Here it becomes en_US too, because the id-keyed entry must hold the
// body the sidecar fetches, and playerURLForID asks for en_US.
//
// The host is kept here: the URL a page stated is put on www.youtube.com
// where it is read off the page (youtube's normalizePlayerJSURL, yt-dlp
// 78bf75243), so every URL an extraction hands this package is already on
// it, and the test servers that stand in for YouTube are not.
func CanonicalPlayerURL(playerURL string) string {
	return familyVariantURL(playerURL, IsTCLPlayerURL(playerURL))
}
