package youtube

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/cookies"
)

// The players these tests name, each on the main variant extraction builds.
const (
	iframePlayerURL   = "https://www.youtube.com/s/player/9f3c2b1a/player_ias.vflset/en_US/base.js"
	homepagePlayerURL = "https://www.youtube.com/s/player/0c0ffee0/player_ias.vflset/en_US/base.js"
	pagePlayer        = "https://www.youtube.com/s/player/0a1b2c3d/player_ias.vflset/en_US/base.js"
	embedPlayer       = "https://www.youtube.com/s/player/e0e0e0e0/player_ias.vflset/en_US/base.js"
)

// servedFromBase is u as a page served from constants.YouTubeURLs.Base names
// it: a relative player path is joined to the base the page came from, which
// the homepage tests point at their own server.
func servedFromBase(u string) string {
	return strings.Replace(u, "https://www.youtube.com", constants.YouTubeURLs.Base, 1)
}

// stubWatchPageYtcfg serves the cascades a watch page whose ytcfg is ytcfg
// (copied per call) and which carries no player response.
func stubWatchPageYtcfg(t *testing.T, ytcfg YtcfgData) {
	t.Helper()
	orig := fetchWatchPage
	fetchWatchPage = func(context.Context, string, string) (*WatchPageResult, error) {
		c := ytcfg
		return &WatchPageResult{Ytcfg: &c}, nil
	}
	t.Cleanup(func() { fetchWatchPage = orig })
}

// clientBodyTransport answers every player call with the body its client's entry
// names (adequateOKBody when none does) and records each request's body per
// X-YouTube-Client-Name.
type clientBodyTransport struct {
	mu        sync.Mutex
	responses map[string]string
	bodies    map[string][]string
}

func (tr *clientBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	client := req.Header.Get("X-YouTube-Client-Name")
	b, _ := io.ReadAll(req.Body)
	tr.mu.Lock()
	if tr.bodies == nil {
		tr.bodies = map[string][]string{}
	}
	tr.bodies[client] = append(tr.bodies[client], string(b))
	body, ok := tr.responses[client]
	tr.mu.Unlock()
	if !ok {
		body = adequateOKBody
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}, nil
}

func (tr *clientBodyTransport) of(client string) []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return append([]string(nil), tr.bodies[client]...)
}

func serveBodies(t *testing.T, responses map[string]string) *clientBodyTransport {
	t.Helper()
	tr := &clientBodyTransport{responses: responses}
	orig := apiClient
	apiClient = &http.Client{Transport: tr}
	t.Cleanup(func() { apiClient = orig })
	return tr
}

// TestClientConfigPageSeamIsTheHTTPFetch pins what TestMain stubs: in
// production a client's config page is read by fetchClientConfigPageHTTP.
//
// Mutant: fetchClientConfigPage initialised to anything else.
func TestClientConfigPageSeamIsTheHTTPFetch(t *testing.T) {
	prod := productionClientConfigPage
	if prod == nil { // the live suite never stubbed it
		prod = fetchClientConfigPage
	}
	if reflect.ValueOf(prod).Pointer() != reflect.ValueOf(fetchClientConfigPageHTTP).Pointer() {
		t.Error("fetchClientConfigPage is not fetchClientConfigPageHTTP in production")
	}
}

// TestResolvePlayerURLFallbackOrder pins the extraction's own player for a
// watch page that names none: the last player any page named, whatever its
// age — and the page's own URL, when it names one, ahead of it and
// remembered for the next. There is no iframe API read behind them any more
// (yt-dlp 129be0853 dropped it; the per-client config pages stand in).
//
// Mutants: an age limit on the remembered URL (the old row gets ""); the
// page's URL not remembered; the remembered URL preferred to the page's.
func TestResolvePlayerURLFallbackOrder(t *testing.T) {
	for _, tc := range []struct {
		name       string
		page       string
		known      string
		knownAge   time.Duration
		want       string
		wantMemory string
	}{
		{name: "the page names one", page: pagePlayer, known: homepagePlayerURL, want: pagePlayer, wantMemory: pagePlayer},
		{name: "a recent homepage read", known: homepagePlayerURL, knownAge: time.Hour, want: homepagePlayerURL, wantMemory: homepagePlayerURL},
		{name: "an old one still stands", known: homepagePlayerURL, knownAge: 72 * time.Hour, want: homepagePlayerURL, wantMemory: homepagePlayerURL},
		{name: "nothing known", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRetryTestAPI()
			if tc.known != "" {
				p.rememberPlayerURL(tc.known, "homepage")
				p.playerURLAt = time.Now().Add(-tc.knownAge)
			}
			if got := p.resolvePlayerURL(context.Background(), "test1234567", tc.page); got != tc.want {
				t.Errorf("resolvePlayerURL = %q, want %q", got, tc.want)
			}
			if p.playerURL != tc.wantMemory {
				t.Errorf("remembered %q, want %q", p.playerURL, tc.wantMemory)
			}
		})
	}
}

// TestCascadesCarryTheResolvedPlayerURL: a watch page that names no player
// no longer leaves the extraction without one. Both cascades resolve it
// before STS, so the page's ytcfg STS goes out on every player call and the
// winner carries the remembered player's URL — where both used to be empty, every
// signature and n solve failing behind them. The signed-in cascade's lead,
// tv_downgraded, is asked on the `tcl` variant of that player
// (playerForClient), so its answer carries that one and its call never the
// page's five-digit STS; the web client's call carries it.
//
// Mutants: either cascade's resolvePlayerURL call dropped, or moved after
// extractSTS (no STS on the call; PlayerURL empty).
func TestCascadesCarryTheResolvedPlayerURL(t *testing.T) {
	for _, path := range []string{"public", "authenticated"} {
		t.Run(path, func(t *testing.T) {
			stubWatchPageYtcfg(t, YtcfgData{STS: 20381, VisitorData: "vd-page"})
			tr := serveBodies(t, nil)
			p := newRetryTestAPI()
			p.rememberPlayerURL(iframePlayerURL, "homepage")
			get := p.GetVideoInfoPublic
			if path == "authenticated" {
				get = p.GetVideoInfoAuthenticated
			}
			info, err := get(context.Background(), "test1234567")
			if err != nil {
				t.Fatalf("extraction: %v", err)
			}
			want, stsClient := iframePlayerURL, "7"
			if path == "authenticated" {
				want, stsClient = cipher.TCLPlayerURL(iframePlayerURL), constants.WebClient.ClientID
				if tv := tr.of("7"); len(tv) == 0 || strings.Contains(tv[0], `"signatureTimestamp":20381`) {
					t.Errorf("TV request bodies %q, want a tv_downgraded call without the page's five-digit STS", tv)
				}
			}
			if info.PlayerURL != want {
				t.Errorf("PlayerURL = %q, want %q (the remembered player)", info.PlayerURL, want)
			}
			calls := tr.of(stsClient)
			if len(calls) == 0 || !strings.Contains(calls[0], `"signatureTimestamp":20381`) {
				t.Errorf("client %s request bodies %q, want the ytcfg STS on the call", stsClient, calls)
			}
		})
	}
}

// TestPagesNamingAPlayerFeedTheFallback: the homepage Service.Init and the
// account-session read fetch anyway, and the embed page the age-gate bypass
// fetches, each name the current player; each is remembered, and an
// extraction whose watch page names none takes it. The embed page is
// web_embedded's own config page: the call it was fetched for goes out on the
// player it names, whatever the watch page named (yt-dlp's
// `_extract_player_url(player_ytcfg, webpage_ytcfg)`).
//
// Mutants: either homepage read not remembering its player; the embed
// page's player not extracted, not remembered, or not adopted for its own
// call (the age-gated winner carries no PlayerURL); the watch page's STS
// sent with the embed page's player (it is another player's); the watch
// page's player kept over the embed page's (the second embed row's winner
// carries the page's); pagePlayerURL accepting a URL that names no player (the homepage's leading
// scriptSrc wins).
func TestPagesNamingAPlayerFeedTheFallback(t *testing.T) {
	// The homepage leads with a script that is not a player, as a page may.
	const homepage = `<script>ytcfg.set({"scriptSrc":"https:\/\/www.youtube.com\/s\/desktop\/abc\/jsbin\/desktop_polymer.vflset\/desktop_polymer.js",` +
		`"INNERTUBE_API_KEY":"k","visitorData":"vd-home","PLAYER_JS_URL":"\/s\/player\/0c0ffee0\/player_ias.vflset\/en_US\/base.js"});</script>`
	serveHomepage := func(t *testing.T) *atomic.Int32 {
		t.Helper()
		var fetches atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetches.Add(1)
			_, _ = io.WriteString(w, homepage)
		}))
		t.Cleanup(srv.Close)
		orig := constants.YouTubeURLs.Base
		constants.YouTubeURLs.Base = srv.URL
		t.Cleanup(func() { constants.YouTubeURLs.Base = orig })
		return &fetches
	}

	t.Run("Service.Init's homepage", func(t *testing.T) {
		serveHomepage(t)
		svc := NewService(cookies.NewCookieJar(), noopLogger{})
		svc.Init(context.Background())
		stubWatchPage(t)
		serveBodies(t, nil)
		info, err := svc.PlayerAPI.GetVideoInfoPublic(context.Background(), "test1234567")
		if err != nil {
			t.Fatalf("GetVideoInfoPublic: %v", err)
		}
		if want := servedFromBase(homepagePlayerURL); info.PlayerURL != want {
			t.Errorf("PlayerURL = %q, want the homepage's %q", info.PlayerURL, want)
		}
	})

	t.Run("the account-session read's homepage", func(t *testing.T) {
		fetches := serveHomepage(t)
		jar, _ := loadAccountJar(t, accountCookies("a"))
		svc := NewService(jar, noopLogger{})
		recordPlayerCalls(t)
		if _, err := svc.ProbeVideoStatusAuthenticated(context.Background(), "test1234567"); err != nil {
			t.Fatalf("probe: %v", err)
		}
		if fetches.Load() != 1 {
			t.Fatalf("homepage fetched %d times, want the one session read", fetches.Load())
		}
		if want := servedFromBase(homepagePlayerURL); svc.PlayerAPI.playerURL != want {
			t.Errorf("remembered %q, want the homepage's %q", svc.PlayerAPI.playerURL, want)
		}
	})

	// The embed page the age-gate bypass fetches. Nothing earlier in the
	// first row's extraction names a player — the watch page states an STS
	// but no player and nothing is remembered — so TV goes out without one,
	// and the web_embedded call goes out on the embed page's. In the second
	// the watch page names its own, which TV's call carries with the page's
	// STS; web_embedded's still goes out on its own page's player. That
	// player's STS is its own to state: the embed page here states none and
	// no solver reads the player, so the call carries none — never the
	// watch page's, which is another player's.
	for _, tc := range []struct {
		name       string
		page       YtcfgData
		wantPlayer string
	}{
		{name: "the age-gate bypass's embed page", page: YtcfgData{STS: 20381}, wantPlayer: embedPlayer},
		{name: "the embed page behind a page that named its own", page: YtcfgData{STS: 20381, PlayerURL: pagePlayer}, wantPlayer: embedPlayer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			embed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `<script>ytcfg.set({"WEB_PLAYER_CONTEXT_CONFIGS":{"WEB_PLAYER_CONTEXT_CONFIG_ID_EMBEDDED_PLAYER":`+
					`{"jsUrl":"\/s\/player\/e0e0e0e0\/player_ias.vflset\/en_US\/base.js","encryptedHostFlags":"ehf"}}});</script>`)
			}))
			t.Cleanup(embed.Close)
			orig := constants.YouTubeURLs.Embed
			constants.YouTubeURLs.Embed = embed.URL
			t.Cleanup(func() { constants.YouTubeURLs.Embed = orig })
			stubWatchPageYtcfg(t, tc.page)
			tr := serveBodies(t, map[string]string{
				"7": `{"playabilityStatus":{"status":"AGE_VERIFICATION_REQUIRED","reason":"Sign in to confirm your age"},"videoDetails":{"videoId":"test1234567"}}`,
			})
			p := newRetryTestAPI()
			info, err := p.GetVideoInfoPublic(context.Background(), "test1234567")
			if err != nil {
				t.Fatalf("GetVideoInfoPublic: %v", err)
			}
			if info.PlayerURL != tc.wantPlayer {
				t.Errorf("PlayerURL = %q, want %q", info.PlayerURL, tc.wantPlayer)
			}
			tvSTS := tc.page.PlayerURL != ""
			if tv := tr.of("7"); len(tv) == 0 || strings.Contains(tv[0], `"signatureTimestamp"`) != tvSTS {
				t.Errorf("TV bodies %q, want a signatureTimestamp only when the page named a player", tv)
			}
			emb := tr.of("56")
			if len(emb) != 1 || !strings.Contains(emb[0], `"encryptedHostFlags":"ehf"`) {
				t.Fatalf("web_embedded bodies %q, want the one age-gate call", emb)
			}
			if strings.Contains(emb[0], `"signatureTimestamp"`) {
				t.Errorf("web_embedded body %q, want no STS: the watch page's is another player's", emb[0])
			}
			if p.playerURL != embedPlayer || p.playerURLSource != "embed page" {
				t.Errorf("remembered %q from %q, want the embed page's", p.playerURL, p.playerURLSource)
			}
		})
	}
}

// TestWatchPageYtcfgNamesTheMainVariantAndSTS: the watch page's player URL
// is rewritten to its main variant (G50, yt-dlp's _construct_player_url),
// and the page's ytcfg STS is read (yt-dlp's _extract_signature_timestamp
// reads ytcfg first). A description quoting `"STS":1` is JSON-escaped on
// the page, so it cannot pass for the real one. The URL is the first that
// names a player, as on every other page (pagePlayerURL): a leading script
// that is not one is passed over, and a page naming none has none — so the
// fallbacks supply one and the script is never remembered.
//
// Mutants: normalizePlayerJSURL not canonicalising (the es6 and locale rows
// keep their variant); the STS regex dropped or unanchored to a bare quote;
// the first-match read restored, or watchPagePlayerURL not asking
// cipher.PlayerIDOf (the two non-player rows read desktop_polymer.js).
func TestWatchPageYtcfgNamesTheMainVariantAndSTS(t *testing.T) {
	for _, tc := range []struct {
		name, page, wantURL string
		wantSTS             int
	}{
		{"es6, escaped, relative", `ytcfg.set({"STS":20381,"PLAYER_JS_URL":"\/s\/player\/0a1b2c3d\/player_es6.vflset\/en_US\/base.js"})`, pagePlayer, 20381},
		{"another locale, absolute", `{"jsUrl":"https://www.youtube.com/s/player/0a1b2c3d/player_ias.vflset/fr_FR/base.js"}`, pagePlayer, 0},
		{"a quoted STS in a description", `{"shortDescription":"set \"STS\":12345 here","jsUrl":"/s/player/0a1b2c3d/player_ias.vflset/en_US/base.js"}`, pagePlayer, 0},
		{"a leading script that is not a player", `{"scriptSrc":"https:\/\/www.youtube.com\/s\/desktop\/abc\/jsbin\/desktop_polymer.vflset\/desktop_polymer.js",` +
			`"PLAYER_JS_URL":"\/s\/player\/0a1b2c3d\/player_es6.vflset\/en_US\/base.js"}`, pagePlayer, 0},
		{"no script that is a player", `{"scriptSrc":"https:\/\/www.youtube.com\/s\/desktop\/abc\/jsbin\/desktop_polymer.vflset\/desktop_polymer.js"}`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ytcfg, _ := extractYtcfgAndPlayerResponse([]byte(tc.page))
			if ytcfg.PlayerURL != tc.wantURL {
				t.Errorf("PlayerURL = %q, want %q", ytcfg.PlayerURL, tc.wantURL)
			}
			if ytcfg.STS != tc.wantSTS {
				t.Errorf("STS = %d, want %d", ytcfg.STS, tc.wantSTS)
			}
		})
	}
}

// TestExtractSTSPrefersYtcfg: ytcfg's STS is taken without opening the
// player — no cipher solver is wired here at all — and no player URL means
// no STS, as upstream sends none without one.
//
// Mutants: extractSTS ignoring ytcfg.STS (the first row reads 0 with no
// solver); the player-URL gate dropped (the second row sends the STS).
func TestExtractSTSPrefersYtcfg(t *testing.T) {
	p := newRetryTestAPI()
	if got := p.extractSTS(context.Background(), &YtcfgData{PlayerURL: pagePlayer, STS: 20381}); got != 20381 {
		t.Errorf("extractSTS = %d, want ytcfg's 20381", got)
	}
	if got := p.extractSTS(context.Background(), &YtcfgData{STS: 20381}); got != 0 {
		t.Errorf("extractSTS with no player URL = %d, want 0", got)
	}
	if got := p.extractSTS(context.Background(), nil); got != 0 {
		t.Errorf("extractSTS(nil) = %d, want 0", got)
	}
}
