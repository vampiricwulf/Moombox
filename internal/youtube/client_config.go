package youtube

import (
	"context"
	"maps"
	"time"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// Per-client config pages: yt-dlp's _download_ytcfg (_base.py).
//
// Upstream reads each client's config off that client's own page before it
// asks the client anything: /tv for the tv clients, www.youtube.com under
// Safari's UA for web_safari, studio.youtube.com for web_creator,
// m.youtube.com for mweb, and the video's embed page for web_embedded (the
// app clients have none). The page's ytcfg gives the call its player JS URL,
// ahead of the watch page's — since 129be0853 (#18135) that is where each
// client's player comes from, which is why upstream could drop the iframe
// API fallback — and, unless the client discards it
// (constants.YouTubeClientConfig.DiscardFetchedConfig, the two downgraded tv
// identities), its whole INNERTUBE_CONTEXT, its client version and its
// signature timestamp: _extract_context and _extract_client_version read the
// fetched ytcfg first and the pinned table only as the fallback.
//
// yt-dlp fetches the page on every extraction. Moombox is a long-running
// process whose waiting rooms and live captures re-extract every 30 seconds
// to few minutes, so a page that does not depend on the video is kept for
// clientConfigFreshFor, per client and per account, and a read that failed
// is not tried again for clientConfigRetryAfter. Within that hour a call
// states the player and context the page stated when it was read; a player
// YouTube has rotated since is still served, and answered, for days.

// clientConfigFreshFor is how long a client's config page stands before it is
// read again.
const clientConfigFreshFor = time.Hour

// clientConfigRetryAfter is how long a failed read of a client's config page
// stands before the page is asked again. The client is asked on the pinned
// table meanwhile, as upstream asks it when the page cannot be had.
const clientConfigRetryAfter = 5 * time.Minute

// clientConfigEntry is one kept read: cfg is nil for a read that failed.
type clientConfigEntry struct {
	cfg *YtcfgData
	at  time.Time
}

// fetchClientConfigPage is fetchClientConfigPageHTTP behind a package var.
// The unit suite's TestMain points it at a stub that answers nothing, so a
// cascade test reaches no network for the pages its clients would read; the
// tests of the pages set it themselves. Production never writes it.
var fetchClientConfigPage = fetchClientConfigPageHTTP

// fetchClientConfigPageHTTP is _download_ytcfg's GET: the page under the
// client's own User-Agent, through the page retries the watch page has
// (_download_webpage_with_retries), carrying cookieHeader.
func fetchClientConfigPageHTTP(ctx context.Context, pageURL, userAgent, cookieHeader string) ([]byte, cookies.YouTubeReply, error) {
	headers := map[string]string{
		"User-Agent":      userAgent,
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "en-US,en;q=0.5",
	}
	if cookieHeader != "" {
		headers["Cookie"] = cookieHeader
	}
	return fetchYouTubePage(ctx, "client config page", pageURL, 30*time.Second, headers, utils.MaxFetchBodySize)
}

// clientConfig is the ytcfg of client's own config page, nil for a client
// that has none, for one that needs a session the jar does not hold
// (RequireAuth, upstream's `REQUIRE_AUTH and not self.is_authenticated`), and
// for a page that could not be read. Read at most once per
// clientConfigFreshFor for each client identity and account.
//
// The page is fetched as every other page of the session is: with the page
// cookies when the jar is signed in, the consent and language pair otherwise
// (embedPageCookieHeader), and what a signed-in read renewed is offered to
// the jar. The ytcfg returned is shared between calls and must not be
// written.
func (p *PlayerAPI) clientConfig(ctx context.Context, client constants.YouTubeClientConfig) *YtcfgData {
	if client.ConfigPage == "" {
		return nil
	}
	signedIn := p.auth != nil && p.auth.HasAuthCookies()
	if client.RequireAuth && !signedIn {
		return nil
	}
	account := ""
	if signedIn {
		account = p.auth.Identity()
	}
	key := client.ConfigPage + "\x00" + client.UserAgent + "\x00" + account
	now := p.sessionNow()
	p.configMu.Lock()
	if e, ok := p.configs[key]; ok {
		keep := clientConfigFreshFor
		if e.cfg == nil {
			keep = clientConfigRetryAfter
		}
		if now.Sub(e.at) < keep {
			p.configMu.Unlock()
			return e.cfg
		}
	}
	p.configMu.Unlock()

	cookieHeader := constants.SignedOutYouTubePageCookie
	if p.auth != nil {
		// Without an extraction's watch-page cookies: the page is kept
		// across extractions, so it is no one visitor's.
		cookieHeader = p.embedPageCookieHeader(context.Background())
	}
	body, reply, err := fetchClientConfigPage(ctx, client.ConfigPage, client.UserAgent, cookieHeader)
	var cfg *YtcfgData
	if err != nil {
		if ctx.Err() != nil {
			// The caller's stop, not the page's failure: nothing is kept, so
			// the next call reads it.
			return nil
		}
		p.logger.Debug("[PlayerApi] client config page could not be read; the client is asked on the pinned config",
			"client", client.ClientName, "page", client.ConfigPage, "error", err.Error())
	} else {
		if p.auth != nil {
			p.auth.OfferReply(reply.From("client config page", pageReplyClient, cookies.ReplyNoVerdict))
		}
		cfg, _ = extractYtcfgAndPlayerResponse(body)
		cfg.LoginState = watchPageSessionAuth(body)
		p.logger.Debug("[PlayerApi] client config page read",
			"client", client.ClientName, "page", client.ConfigPage,
			"playerURL", cfg.PlayerURL, "clientVersion", cfg.ClientVersion, "context", cfg.InnertubeContext != nil)
		// The web page's player is the one a later extraction falls back on
		// when its watch page names none; another page's stands in only
		// while nothing has named one.
		if cfg.PlayerURL != "" && (client.ConfigPage == constants.ConfigPageWeb || p.rememberedPlayerURL() == "") {
			p.rememberPlayerURL(cfg.PlayerURL, "client config page")
		}
	}
	p.configMu.Lock()
	if p.configs == nil {
		p.configs = make(map[string]clientConfigEntry)
	}
	p.configs[key] = clientConfigEntry{cfg: cfg, at: now}
	p.configMu.Unlock()
	return cfg
}

// configFor is the page ytcfg a call by client is built from: the
// extraction's own watch-page ytcfg for the client that page is the config
// of (WebpageClient, upstream's `if client == webpage_client: player_ytcfg =
// webpage_ytcfg`), the client's own config page otherwise (clientConfig).
func (p *PlayerAPI) configFor(ctx context.Context, client constants.YouTubeClientConfig, ytcfg *YtcfgData) *YtcfgData {
	if client.WebpageClient {
		return ytcfg
	}
	return p.clientConfig(ctx, client)
}

// clientContext is the Innertube `context` a call by client sends, and
// whether it is a page's own. cfg is the client's page ytcfg (configFor):
// where it states an INNERTUBE_CONTEXT, and the client does not discard its
// fetched config, that context goes out whole, as yt-dlp's _extract_context
// sends it; otherwise the pinned table's client object does. Either way
// hl, timeZone and utcOffsetMinutes are forced ("Enforce language and tz for
// extraction") and visitorData, when the extraction has one, is the
// extraction's — the one its X-Goog-Visitor-Id header and its PO tokens are
// bound to. The maps returned are the call's own.
func clientContext(client constants.YouTubeClientConfig, cfg *YtcfgData, visitorData string) (map[string]any, bool) {
	fromPage := false
	context := map[string]any{}
	var clientObj map[string]any
	if cfg != nil && !client.DiscardFetchedConfig && cfg.InnertubeContext != nil {
		if pageClient, ok := cfg.InnertubeContext["client"].(map[string]any); ok {
			maps.Copy(context, cfg.InnertubeContext)
			clientObj = maps.Clone(pageClient)
			fromPage = true
		}
	}
	if clientObj == nil {
		clientObj = maps.Clone(client.Context)
		if clientObj == nil {
			clientObj = map[string]any{}
		}
	}
	clientObj["hl"] = "en"
	clientObj["timeZone"] = "UTC"
	clientObj["utcOffsetMinutes"] = 0
	if visitorData != "" {
		clientObj["visitorData"] = visitorData
	}
	context["client"] = clientObj
	return context, fromPage
}

// applyPageClientHeaders moves a call's client headers onto the page config
// its context came from, as yt-dlp's generate_api_headers reads them off the
// ytcfg before the pinned table (_ytcfg_get_safe): the client version and
// client id the page states, and the User-Agent its context names.
func applyPageClientHeaders(headers map[string]string, cfg *YtcfgData, context map[string]any) {
	if cfg.ClientVersion != "" {
		headers["X-YouTube-Client-Version"] = cfg.ClientVersion
	}
	if cfg.ClientNameID != "" {
		headers["X-YouTube-Client-Name"] = cfg.ClientNameID
	}
	if c, ok := context["client"].(map[string]any); ok {
		if ua, _ := c["userAgent"].(string); ua != "" {
			headers["User-Agent"] = ua
		}
	}
}

// playerForClient is the player a client's call goes out on, and the STS it
// carries.
//
// The player is the one the client's own config page names (cfg, configFor),
// else the extraction's (ytcfg) — yt-dlp's
// `_extract_player_url(player_ytcfg, webpage_ytcfg)`. A client YouTube
// answers only on the `tcl` family (ForceSTSV8) gets the `tcl` variant of
// that player's id whatever variant was named — upstream's
// `_construct_player_url(player_id=..., variant='tcl')` for a
// FORCE_STS_SUFFIX client (2dac3f3f7, #18199; 4a30f99a1).
//
// The STS is the extraction's own while the player is; for another player it
// is the one the client's page stated, when the page's config is kept and
// the timestamp is of that player's family, else the one read out of the
// player (extractSTS) — _extract_signature_timestamp's order. The ytcfg
// returned is a copy whenever the player differs; everything in it but the
// player and its STS is the extraction's.
func (p *PlayerAPI) playerForClient(ctx context.Context, client constants.YouTubeClientConfig, ytcfg *YtcfgData, sts int, cfg *YtcfgData) (*YtcfgData, int) {
	playerURL, pageSTS, own := "", 0, false
	if ytcfg != nil {
		playerURL = ytcfg.PlayerURL
	}
	if cfg != nil && cfg != ytcfg && cfg.PlayerURL != "" {
		if u := p.settlePlayerFamily(ctx, cfg.PlayerURL); u != playerURL {
			playerURL, own = u, true
			if !client.DiscardFetchedConfig {
				pageSTS = cfg.STS
			}
		}
	}
	if client.ForceSTSV8 && playerURL != "" && !cipher.IsTCLPlayerURL(playerURL) {
		playerURL, pageSTS, own = cipher.TCLPlayerURL(playerURL), 0, true
	}
	if !own {
		return ytcfg, sts
	}
	forced := YtcfgData{}
	if ytcfg != nil {
		forced = *ytcfg
	}
	forced.PlayerURL = playerURL
	forced.STS = pageSTS
	return &forced, p.extractSTS(ctx, &forced)
}
