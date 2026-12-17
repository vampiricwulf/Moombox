package youtube

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/constants"
)

const (
	variantMainURL = "https://www.youtube.com/s/player/b485e332/player_ias.vflset/en_US/base.js"
	variantTCLURL  = "https://www.youtube.com/s/player/b485e332/player_ias_tcl.vflset/en_US/base.js"
)

// TestExtractSTSSendsThePageSTSAsStated: the STS a page's ytcfg states goes
// out with all its digits (yt-dlp 129be0853, #18135, which reverted the
// five-digit cut of b2e6bb0dd), when it is of the family of the player the
// call goes out on: eight digits with a `tcl` player, five with a regular
// one. One of the other family is not sent: the player would be asked for it,
// and with no solver here to read it the call carries none.
//
// Mutants: the cut restored (the tcl row reads 20779); stsOfFamily dropped
// (the two mismatched rows send the page's STS).
func TestExtractSTSSendsThePageSTSAsStated(t *testing.T) {
	p := newRetryTestAPI()
	for _, tc := range []struct {
		name      string
		playerURL string
		sts, want int
	}{
		{"tcl player, eight digits", variantTCLURL, 20779001, 20779001},
		{"regular player, five digits", variantMainURL, 20779, 20779},
		{"regular player under a tcl page's STS", variantMainURL, 20779001, 0},
		{"tcl player under a regular page's STS", variantTCLURL, 20779, 0},
		{"no STS stated", variantTCLURL, 0, 0},
	} {
		if got := p.extractSTS(context.Background(), &YtcfgData{PlayerURL: tc.playerURL, STS: tc.sts}); got != tc.want {
			t.Errorf("%s: extractSTS = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// variantPageBody is a watch page's own player response: formats and both
// manifests, each of which only the page's own player can solve.
const variantPageBody = `{
	"playabilityStatus": {"status": "OK"},
	"videoDetails": {"videoId": "test1234567", "title": "the page's title", "author": "a"},
	"streamingData": {
		"dashManifestUrl": "https://example.com/page.mpd",
		"hlsManifestUrl": "https://example.com/page.m3u8",
		"adaptiveFormats": [
			{"itag": 313, "url": "https://example.com/page-v", "mimeType": "video/webm; codecs=\"vp9\"", "width": 3840, "height": 2160},
			{"itag": 251, "url": "https://example.com/page-a", "mimeType": "audio/webm; codecs=\"opus\""}
		]
	}
}`

// stubWatchPageOnPlayer serves a watch page that names playerURL, whose ytcfg
// states sts (0: none) and whose own player response is variantPageBody.
func stubWatchPageOnPlayer(t *testing.T, playerURL string, sts int) {
	t.Helper()
	var pr map[string]any
	if err := json.Unmarshal([]byte(variantPageBody), &pr); err != nil {
		t.Fatalf("watch-page player response: %v", err)
	}
	orig := fetchWatchPage
	fetchWatchPage = func(context.Context, string, string) (*WatchPageResult, error) {
		ytcfg := DefaultYtcfg()
		ytcfg.STS = sts
		ytcfg.PlayerURL = playerURL
		return &WatchPageResult{Ytcfg: ytcfg, PlayerResponse: pr}, nil
	}
	t.Cleanup(func() { fetchWatchPage = orig })
}

// hasSTS reports whether a player request body states exactly sts.
func hasSTS(body string, sts string) bool {
	return strings.Contains(body, `"signatureTimestamp":`+sts+`,`) || strings.Contains(body, `"signatureTimestamp":`+sts+`}`)
}

// TestCascadesFollowThePagesVariantFamily: an extraction runs on the player
// family of the page it read (yt-dlp 129be0853, #18135). On a `tcl` page
// every client is sent the page's eight-digit STS, and the page's own player
// response keeps its formats and manifests, which the `tcl` player solves —
// the media Moombox used to drop while it solved with the main variant alone.
// On a regular page the signed-out cascade sends the five digits. Every
// format and manifest names the player that solves it.
//
// Mutants: the STS cut back to five digits; the page's media dropped on a
// `tcl` page; Format.PlayerURL left unset by parsePlayerResponse.
func TestCascadesFollowThePagesVariantFamily(t *testing.T) {
	for _, tc := range []struct {
		name, path, playerURL string
		pageSTS               int
		wantTVSTS             string
	}{
		{"tcl page", "public", variantTCLURL, 20779001, "20779001"},
		{"tcl page", "authenticated", variantTCLURL, 20779001, "20779001"},
		{"regular page", "public", variantMainURL, 20779, "20779"},
	} {
		t.Run(tc.path+"/"+tc.name, func(t *testing.T) {
			stubWatchPageOnPlayer(t, tc.playerURL, tc.pageSTS)
			tr := serveBodies(t, nil)
			p := newRetryTestAPI()
			get := p.GetVideoInfoPublic
			if tc.path == "authenticated" {
				get = p.GetVideoInfoAuthenticated
			}
			info, err := get(context.Background(), "test1234567")
			if err != nil {
				t.Fatalf("extraction: %v", err)
			}
			tv := tr.of("7")
			if len(tv) == 0 || !hasSTS(tv[0], tc.wantTVSTS) {
				t.Errorf("TV request bodies %q, want signatureTimestamp %s", tv, tc.wantTVSTS)
			}
			pageFormat := false
			for _, f := range info.Formats {
				if strings.HasPrefix(f.URL, "https://example.com/page-") {
					pageFormat = true
				}
				if f.PlayerURL != tc.playerURL {
					t.Errorf("format %d (%s) names player %q, want the page's %q", f.Itag, f.Source, f.PlayerURL, tc.playerURL)
				}
			}
			pageManifest := strings.Contains(info.DashManifestURL, "page.mpd") || strings.Contains(info.HlsManifestURL, "page.m3u8")
			if !pageFormat || !pageManifest {
				t.Errorf("page media in the result: formats %v, manifests %v, want both; DASH %q HLS %q",
					pageFormat, pageManifest, info.DashManifestURL, info.HlsManifestURL)
			}
			if got := info.DashPlayerURL(); info.DashManifestURL != "" && got != tc.playerURL {
				t.Errorf("DASH manifest names player %q, want %q", got, tc.playerURL)
			}
			if got := info.HlsPlayerURL(); info.HlsManifestURL != "" && got != tc.playerURL {
				t.Errorf("HLS manifest names player %q, want %q", got, tc.playerURL)
			}
		})
	}
}

// TestSignedInLeadClientIsAskedOnTheTCLPlayer: the signed-in cascade leads
// with tv_downgraded (yt-dlp 7912b5ffb, #18187), which YouTube answers only
// on the `tcl` family (ForceSTSV8; 2dac3f3f7, #18199). On a page that runs a
// regular player its call goes out on the `tcl` variant of the same player
// id: never with the page's five-digit STS, which that client is refused on,
// and its formats name the `tcl` player while the page's and the web
// client's keep the page's. One extraction, two players.
//
// No solver is wired here, so the `tcl` player's own STS cannot be read and
// the call states none; that it is read from the player is extractSTS's
// (TestExtractSTSSendsThePageSTSAsStated) and the cipher package's.
//
// Mutants: the lead left on tv_samsung (the device fields are in the body);
// playerForClient skipped (the body states 20779, and tv_auth formats name
// the main player); every format stamped with the extraction's one player.
func TestSignedInLeadClientIsAskedOnTheTCLPlayer(t *testing.T) {
	stubWatchPageOnPlayer(t, variantMainURL, 20779)
	// Only the tv client returns 299 and 140; the web family returns
	// nothing, so those two streams are tv's in the result.
	empty := `{"playabilityStatus": {"status": "OK"}, "videoDetails": {"videoId": "test1234567", "title": "t", "author": "a"}}`
	tr := serveBodies(t, map[string]string{"1": empty, "56": empty, "62": empty})
	p := newRetryTestAPI()
	info, err := p.GetVideoInfoAuthenticated(context.Background(), "test1234567")
	if err != nil {
		t.Fatalf("extraction: %v", err)
	}
	tv := tr.of(constants.TVDowngradedClient.ClientID)
	if len(tv) == 0 {
		t.Fatal("no TV request was made")
	}
	if hasSTS(tv[0], "20779") {
		t.Errorf("TV request states the page's five-digit STS, which tv_downgraded is refused on: %s", tv[0])
	}
	if strings.Contains(tv[0], "Samsung") || !strings.Contains(tv[0], constants.UserAgents.TV) {
		t.Errorf("TV request is not tv_downgraded's (bare Cobalt identity): %s", tv[0])
	}
	seen := map[string]string{}
	for _, f := range info.Formats {
		seen[f.Source] = f.PlayerURL
	}
	if got := seen["tv_auth"]; got != variantTCLURL {
		t.Errorf("tv_auth formats name player %q, want the tcl variant %q (sources %v)", got, variantTCLURL, seen)
	}
	if got, ok := seen["watch_page"]; !ok || got != variantMainURL {
		t.Errorf("watch_page formats name player %q (present %v), want the page's own %q (sources %v)", got, ok, variantMainURL, seen)
	}
}

// TestPlayerForClient: only a ForceSTSV8 client is moved, only off a regular
// player, and only its player and STS change.
//
// Mutants: every client moved; a `tcl` page's STS discarded for the forced
// client (a player read where the page already answered).
func TestPlayerForClient(t *testing.T) {
	p := newRetryTestAPI()
	ctx := context.Background()
	regular := &YtcfgData{PlayerURL: variantMainURL, STS: 20779, VisitorData: "vd"}
	if got, sts := p.playerForClient(ctx, constants.TVSamsungClient, regular, 20779, nil); got != regular || sts != 20779 {
		t.Errorf("tv_samsung on a regular page: moved to %q with STS %d, want the page's own", got.PlayerURL, sts)
	}
	if got, sts := p.playerForClient(ctx, constants.WebClient, regular, 20779, nil); got != regular || sts != 20779 {
		t.Errorf("web on a regular page: moved to %q with STS %d, want the page's own", got.PlayerURL, sts)
	}
	got, sts := p.playerForClient(ctx, constants.TVDowngradedClient, regular, 20779, nil)
	if got.PlayerURL != variantTCLURL || sts == 20779 || got.VisitorData != "vd" {
		t.Errorf("tv_downgraded on a regular page: player %q, STS %d, visitor data %q; want the tcl variant, not the page's STS, the page's visitor data",
			got.PlayerURL, sts, got.VisitorData)
	}
	if regular.PlayerURL != variantMainURL || regular.STS != 20779 {
		t.Errorf("the extraction's ytcfg was changed: %+v", regular)
	}
	tcl := &YtcfgData{PlayerURL: variantTCLURL, STS: 20779001}
	if got, sts := p.playerForClient(ctx, constants.TVDowngradedClient, tcl, 20779001, nil); got != tcl || sts != 20779001 {
		t.Errorf("tv_downgraded on a tcl page: player %q, STS %d, want the page's own", got.PlayerURL, sts)
	}
	if !constants.TVDowngradedClient.ForceSTSV8 || constants.TVSamsungClient.ForceSTSV8 {
		t.Error("ForceSTSV8 must be set on tv_downgraded and not on tv_samsung, as upstream's FORCE_STS_V8")
	}
	// A client's own config page names its player (yt-dlp's
	// `_extract_player_url(player_ytcfg, webpage_ytcfg)`): the call goes out
	// on it, with the STS that page stated — unless the client discards its
	// fetched config, when the player alone is taken — and a `tcl`-only
	// client on the `tcl` variant of that id.
	const tvPagePlayer = "https://www.youtube.com/s/player/7f7f7f7f/tv-player-ias.vflset/tv-player-ias.js"
	const tvPageMain = "https://www.youtube.com/s/player/7f7f7f7f/player_ias.vflset/en_US/base.js"
	const tvPageTCL = "https://www.youtube.com/s/player/7f7f7f7f/player_ias_tcl.vflset/en_US/base.js"
	page := &YtcfgData{PlayerURL: tvPagePlayer, STS: 20795}
	kept := constants.WebSafariClient
	if got, sts := p.playerForClient(ctx, kept, regular, 20779, page); got.PlayerURL != tvPageMain || sts != 20795 || got.VisitorData != "vd" {
		t.Errorf("a client with its own page: player %q, STS %d, visitor data %q; want the page's player, its STS 20795, the extraction's visitor data",
			got.PlayerURL, sts, got.VisitorData)
	}
	if got, sts := p.playerForClient(ctx, constants.TVSamsungClient, regular, 20779, page); got.PlayerURL != tvPageMain || sts != 0 {
		t.Errorf("tv_samsung with its own page: player %q, STS %d; want the page's player and no STS but the player's own (none readable here)", got.PlayerURL, sts)
	}
	if got, _ := p.playerForClient(ctx, constants.TVDowngradedClient, regular, 20779, page); got.PlayerURL != tvPageTCL {
		t.Errorf("tv_downgraded with its own page: player %q, want the tcl variant of the page's id", got.PlayerURL)
	}
	if got, sts := p.playerForClient(ctx, kept, nil, 0, page); got == nil || got.PlayerURL != tvPageMain || sts != 20795 {
		t.Errorf("an extraction with no ytcfg still takes the client page's player: %+v, STS %d", got, sts)
	}
	same := &YtcfgData{PlayerURL: variantMainURL, STS: 1}
	if got, sts := p.playerForClient(ctx, kept, regular, 20779, same); got != regular || sts != 20779 {
		t.Errorf("a client page naming the extraction's own player moved the call: %+v, STS %d", got, sts)
	}
	if got, sts := p.playerForClient(ctx, constants.WebClient, regular, 20779, regular); got != regular || sts != 20779 {
		t.Errorf("the webpage client moved off the page's own player: %+v, STS %d", got, sts)
	}
}

// TestWatchPagePlayerKeepsItsVariantFamily: the page's player URL is
// rewritten to the one variant of its family Moombox fetches: player_ias_tcl
// for any `tcl` variant, the main variant for any other. Only the `tcl`
// family is apart: tce and tcc are regular variants, whose STS and answers
// are main's.
//
// Mutants: every URL rewritten to main (the family lost); the pattern
// loosened to any `_tc` variant (tce and tcc moved to tcl).
func TestWatchPagePlayerKeepsItsVariantFamily(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`\/s\/player\/b485e332\/player_ias_tcl.vflset\/en_US\/base.js`, variantTCLURL},
		{`/s/player/b485e332/player_es6_tcl.vflset/en_US/base.js`, variantTCLURL},
		{`\/s\/player\/b485e332\/player_embed_es6_tcl.vflset\/en_US\/base.js`, variantTCLURL},
		{`\/s\/player\/b485e332\/tv-player-ias-tcl.vflset\/tv-player-ias-tcl.js`, variantTCLURL},
		{`\/s\/player\/b485e332\/player-plasma-ias-phone-tcl-en_US.vflset\/base.js`, variantTCLURL},
		{`\/s\/player\/b485e332\/player_ias.vflset\/en_US\/base.js`, variantMainURL},
		{`\/s\/player\/b485e332\/player_es6.vflset\/en_US\/base.js`, variantMainURL},
		{`\/s\/player\/b485e332\/player_ias_tce.vflset\/en_US\/base.js`, variantMainURL},
		{`\/s\/player\/b485e332\/player_es6_tcc.vflset\/en_US\/base.js`, variantMainURL},
		{`\/s\/player\/b485e332\/tv-player-ias.vflset\/tv-player-ias.js`, variantMainURL},
	} {
		page := `<script>ytcfg.set({"PLAYER_JS_URL":"` + tc.raw + `"});</script>`
		ytcfg, _ := extractYtcfgAndPlayerResponse([]byte(page))
		if ytcfg.PlayerURL != tc.want {
			t.Errorf("page naming %s: PlayerURL %q, want %q", tc.raw, ytcfg.PlayerURL, tc.want)
		}
	}
}

// signInGateBody is the refusal yt-dlp's _is_gated_community reads.
const signInGateBody = `{
	"playabilityStatus": {"status": "LOGIN_REQUIRED", "reason": "Please sign in"},
	"videoDetails": {"videoId": "test1234567", "title": "t", "author": "a"}
}`

// TestSignInGateAsksWebEmbedded: a signed-out extraction whose TV client is
// refused with the bare sign-in request asks web_embedded, which serves some
// such videos without a session (yt-dlp 29fd6035d, #18188), and returns its
// formats. The bot check ("Sign in to confirm you're not a bot") is another
// refusal and asks nothing of web_embedded.
//
// Mutants: signInGateWitness never answering (web_embedded is not asked);
// isSignInGate matching any LOGIN_REQUIRED (the bot row asks it).
func TestSignInGateAsksWebEmbedded(t *testing.T) {
	for _, tc := range []struct {
		name, tvBody string
		wantEmbedded bool
	}{
		{"please sign in", signInGateBody, true},
		{"bot check", `{"playabilityStatus": {"status": "LOGIN_REQUIRED", "reason": "Sign in to confirm you’re not a bot"}, "videoDetails": {"videoId": "test1234567", "title": "t", "author": "a"}}`, false},
		{"an answer with formats", adequateOKBody, false},
	} {
		for _, path := range []string{"public", "authenticated"} {
			tc, path := tc, path
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				signInGateCase(t, path == "authenticated", tc.tvBody, tc.wantEmbedded)
			})
		}
	}
}

// signInGateCase runs one cascade whose TV client answers tvBody and checks
// whether web_embedded was asked. Both TV identities share a client id, so
// one entry answers either cascade's lead.
func signInGateCase(t *testing.T, authenticated bool, tvBody string, wantEmbedded bool) {
	t.Helper()
	tc := struct {
		tvBody       string
		wantEmbedded bool
	}{tvBody, wantEmbedded}
	{
		{
			orig := fetchWatchPage
			fetchWatchPage = func(context.Context, string, string) (*WatchPageResult, error) {
				ytcfg := DefaultYtcfg()
				ytcfg.PlayerURL = variantMainURL
				return &WatchPageResult{Ytcfg: ytcfg}, nil
			}
			t.Cleanup(func() { fetchWatchPage = orig })
			stubEmbedPage(t)
			tr := serveBodies(t, map[string]string{constants.TVSamsungClient.ClientID: tc.tvBody})
			p := newRetryTestAPI()
			get := p.GetVideoInfoPublic
			if authenticated {
				get = p.GetVideoInfoAuthenticated
			}
			info, err := get(context.Background(), "test1234567")
			if err != nil {
				t.Fatalf("extraction: %v", err)
			}
			asked := len(tr.of(constants.WebEmbeddedClient.ClientID)) > 0
			if asked != tc.wantEmbedded {
				t.Errorf("web_embedded asked = %v, want %v", asked, tc.wantEmbedded)
			}
			if tc.wantEmbedded {
				embedded := false
				for _, f := range info.Formats {
					embedded = embedded || f.Source == "web_embedded"
				}
				if !embedded || info.PlayabilityError != PlayabilityOK {
					t.Errorf("result: playability %q, web_embedded formats %v; want web_embedded's playable answer", info.PlayabilityError, embedded)
				}
			}
		}
	}
}
