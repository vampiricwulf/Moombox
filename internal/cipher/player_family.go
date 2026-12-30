package cipher

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/vampiricwulf/Moombox/internal/httpx"
)

// The player JS variants yt-dlp knows by name, by the family they belong to
// (_PLAYER_JS_VARIANT_MAP_BY_STS_SUFFIX, _video.py, since 4a30f99a1 /
// #18247): each a path below /s/player/<id>/. A family is named by what its
// players put behind the five digits of their signature timestamp — nothing
// for the regular variants, "001" for the `tcl` ones.
var (
	regularVariantPaths = []string{
		"player_ias.vflset/en_US/base.js",
		"player_ias_tcc.vflset/en_US/base.js",
		"player_ias_tce.vflset/en_US/base.js",
		"player_es6.vflset/en_US/base.js",
		"player_es6_tcc.vflset/en_US/base.js",
		"player_es6_tce.vflset/en_US/base.js",
		"tv-player-ias.vflset/tv-player-ias.js",
		"tv-player-ias-tcc.vflset/tv-player-ias-tcc.js",
		"tv-player-ias-tce.vflset/tv-player-ias-tce.js",
		"tv-player-es6.vflset/tv-player-es6.js",
		"tv-player-es6-tcc.vflset/tv-player-es6-tcc.js",
		"tv-player-es6-tce.vflset/tv-player-es6-tce.js",
		"player-plasma-ias-phone-en_US.vflset/base.js",
		"player-plasma-ias-phone-tcc-en_US.vflset/base.js",
		"player-plasma-ias-phone-tce-en_US.vflset/base.js",
		"player-plasma-es6-en_US.vflset/base.js",
		"player-plasma-es6-tcc-en_US.vflset/base.js",
		"player-plasma-es6-tce-en_US.vflset/base.js",
		"player_embed.vflset/en_US/base.js",
		"player_embed_tcc.vflset/en_US/base.js",
		"player_embed_tce.vflset/en_US/base.js",
		"player_embed_es6.vflset/en_US/base.js",
		"player_embed_es6_tcc.vflset/en_US/base.js",
		"player_embed_es6_tce.vflset/en_US/base.js",
		"house_brand_player.vflset/en_US/base.js",
		"house_brand_player_es6.vflset/en_US/base.js",
	}
	tclVariantPaths = []string{
		tclVariantPath,
		"player_es6_tcl.vflset/en_US/base.js",
		tvTCLVariantPath,
		"tv-player-es6-tcl.vflset/tv-player-es6-tcl.js",
		"player-plasma-ias-phone-tcl-en_US.vflset/base.js",
		"player-plasma-es6-tcl-en_US.vflset/base.js",
		"player_embed_tcl.vflset/en_US/base.js",
		"player_embed_es6_tcl.vflset/en_US/base.js",
	}
)

// STSSuffixTCL is what a `tcl` player puts behind the five digits of its
// signature timestamp (20798001): yt-dlp's FORCE_STS_SUFFIX and the key of
// the `tcl` half of its variant table.
const STSSuffixTCL = "001"

// variantPathRe matches the paths of one family's table, any locale standing
// where a path names en_US — yt-dlp's own match
// (_get_player_id_variant_and_path: re.escape(k).replace('en_US',
// r'[a-zA-Z0-9_]+')).
func variantPathRe(paths []string) *regexp.Regexp {
	alts := make([]string, len(paths))
	for i, p := range paths {
		alts[i] = strings.ReplaceAll(regexp.QuoteMeta(p), "en_US", `[a-zA-Z0-9_]+`)
	}
	return regexp.MustCompile(`^(?:` + strings.Join(alts, "|") + `)$`)
}

var (
	regularVariantRe = variantPathRe(regularVariantPaths)
	tclVariantRe     = variantPathRe(tclVariantPaths)
)

// KnownPlayerVariant reports whether a player URL is on a variant the tables
// above name, and whether that variant is a `tcl` one. A URL with no
// /s/player/<id>/ segment, or on a path neither table has, is not known:
// its family is then what its body states (FetchPlayerSTS), as yt-dlp reads
// it since 4a30f99a1 (#18247) rather than guess from a name it has never
// seen.
func KnownPlayerVariant(playerURL string) (tcl, known bool) {
	loc := playerPathIDRe.FindStringIndex(playerURL)
	if loc == nil {
		return false, false
	}
	path := playerURL[loc[1]:]
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	switch {
	case tclVariantRe.MatchString(path):
		return true, true
	case regularVariantRe.MatchString(path):
		return false, true
	}
	return false, false
}

// PlayerURLOfFamily is the variant of the player a URL names that this
// package fetches for the given family, keeping the URL's scheme and host:
// the main variant, or the `tcl` one. A URL with no /s/player/<id>/ segment
// comes back unchanged.
func PlayerURLOfFamily(playerURL string, tcl bool) string {
	return familyVariantURL(playerURL, tcl)
}

// STSSuffix is what a signature timestamp carries behind its first five
// digits: "" for a regular player's, "001" for a `tcl` one's (yt-dlp's
// str(sts)[5:]).
func STSSuffix(sts int) string {
	s := strconv.Itoa(sts)
	if len(s) <= 5 {
		return ""
	}
	return s[5:]
}

// KnownSTSSuffix reports whether a suffix names a family the tables above
// hold. Any other is a family nothing here can place; yt-dlp warns of it
// ("Unknown STS suffix").
func KnownSTSSuffix(suffix string) bool {
	return suffix == "" || suffix == STSSuffixTCL
}

// fetchPlayerBody downloads one player file as its URL names it and hands it
// back, keeping nothing: one GET, bounded by ctx and the client's 30s. It never
// touches PlayerCache, which keys a player by its id and holds one variant per
// family (see fetchTVPlayerJS). A failure wraps ErrPlayerJSFetch, with the HTTP
// status when there was an answer. That is 304 when the file is still the one
// that the caller has, whose Last-Modified is since; "" asks for the file in
// any case.
func fetchPlayerBody(ctx context.Context, playerURL, since string) (PlayerBody, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, playerURL, nil)
	if err != nil {
		return PlayerBody{}, playerFetchFailed(err)
	}
	req.Header.Set("User-Agent", playerFetchUserAgent)
	if since != "" {
		req.Header.Set("If-Modified-Since", since)
	}
	resp, err := playerHTTPClient.Do(req)
	if err != nil {
		return PlayerBody{}, playerFetchFailed(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return PlayerBody{}, fmt.Errorf("%w: %w", ErrPlayerJSFetch, playerFetchStatus(resp.StatusCode))
	}
	return readPlayerBody(playerURL, resp)
}

// readPlayerBody reads the answer to a GET of playerURL, a 200. One that breaks
// off or is empty is no player, and wraps ErrPlayerJSFetch.
func readPlayerBody(playerURL string, resp *http.Response) (PlayerBody, error) {
	js, err := io.ReadAll(io.LimitReader(resp.Body, playerJSMaxBytes))
	if err != nil {
		return PlayerBody{}, fmt.Errorf("%w: read body: %w", ErrPlayerJSFetch, httpx.Plain(err))
	}
	if len(js) == 0 {
		return PlayerBody{}, fmt.Errorf("%w: empty body", ErrPlayerJSFetch)
	}
	return PlayerBody{
		JS:           string(js),
		URL:          playerURL,
		LastModified: resp.Header.Get("Last-Modified"),
		SHA256:       sha256Hex(js),
	}, nil
}

// FetchPlayerSTS reads the signature timestamp out of the player file a URL
// names, the file fetched as named and not kept. It is how the family of a
// variant no table names is decided (yt-dlp's _construct_player_url, which
// extracts the STS of such a player and takes the digits behind the fifth);
// every other STS read goes through GetSts and the caches.
func FetchPlayerSTS(ctx context.Context, playerURL string) (int, error) {
	body, err := fetchPlayerBody(ctx, playerURL, "")
	if err != nil {
		return 0, err
	}
	m := stsRegex.FindStringSubmatch(body.JS)
	if m == nil {
		return 0, fmt.Errorf("signatureTimestamp not found in player script")
	}
	return strconv.Atoi(m[1])
}
