package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/cookies"
)

// configPageReads records the config pages a test's clients read.
type configPageReads struct {
	mu    sync.Mutex
	reads []string // "<url> | <user agent>"
}

func (r *configPageReads) of(pageURL string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, read := range r.reads {
		if strings.HasPrefix(read, pageURL+" | ") {
			n++
		}
	}
	return n
}

// stubClientConfigPages serves the per-client config pages from pages, by
// URL; a URL it does not hold fails as an unreachable page does.
func stubClientConfigPages(t *testing.T, pages map[string]string) *configPageReads {
	t.Helper()
	rec := &configPageReads{}
	orig := fetchClientConfigPage
	fetchClientConfigPage = func(_ context.Context, pageURL, userAgent, _ string) ([]byte, cookies.YouTubeReply, error) {
		rec.mu.Lock()
		rec.reads = append(rec.reads, pageURL+" | "+userAgent)
		rec.mu.Unlock()
		body, ok := pages[pageURL]
		if !ok {
			return nil, cookies.YouTubeReply{}, errors.New("no such page")
		}
		return []byte(body), cookies.YouTubeReply{}, nil
	}
	t.Cleanup(func() { fetchClientConfigPage = orig })
	return rec
}

// configPage is a config page whose ytcfg names a player and states a
// context, a client version and an STS.
func configPage(playerPath, clientName, version string, sts int) string {
	return `<script>ytcfg.set({"INNERTUBE_CLIENT_VERSION":"` + version + `","INNERTUBE_CONTEXT_CLIENT_NAME":1,` +
		`"INNERTUBE_CONTEXT":{"client":{"hl":"ja","gl":"JP","clientName":"` + clientName + `","clientVersion":"` + version + `",` +
		`"userAgent":"UA-of-the-page,gzip(gfe)","timeZone":"Asia/Tokyo","utcOffsetMinutes":540,"deviceExperimentId":"dex","rolloutToken":"rt",` +
		`"screenDensityFloat":1.25,"bigNumber":12345678901234567890},"user":{"lockedSafetyMode":false},"request":{"useSsl":true}},` +
		`"PLAYER_JS_URL":"` + strings.ReplaceAll(playerPath, "/", `\/`) + `","STS":` + itoa(sts) + `});</script>`
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// TestExtractInnertubeContext: the page's INNERTUBE_CONTEXT is read whole,
// its numbers as stated, with the version and client id beside it.
//
// Mutants: numbers decoded as float64 (the big one comes back in exponent
// form); a ytcfg with no context yielding an empty map rather than nil; the
// client version read from nowhere when INNERTUBE_CLIENT_VERSION is absent.
func TestExtractInnertubeContext(t *testing.T) {
	ytcfg, _ := extractYtcfgAndPlayerResponse([]byte(configPage("/s/player/7f7f7f7f/player_es6.vflset/en_US/base.js", "WEB", "2.20270101.01.00", 20795)))
	if ytcfg.InnertubeContext == nil {
		t.Fatal("no INNERTUBE_CONTEXT read")
	}
	out, err := json.Marshal(ytcfg.InnertubeContext)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"bigNumber":12345678901234567890`, `"screenDensityFloat":1.25`, `"user":{"lockedSafetyMode":false}`, `"deviceExperimentId":"dex"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("context %s lacks %s", out, want)
		}
	}
	if ytcfg.ClientVersion != "2.20270101.01.00" || ytcfg.ClientNameID != "1" || ytcfg.STS != 20795 {
		t.Errorf("version %q, client id %q, STS %d; want the page's", ytcfg.ClientVersion, ytcfg.ClientNameID, ytcfg.STS)
	}
	if want := "https://www.youtube.com/s/player/7f7f7f7f/player_ias.vflset/en_US/base.js"; ytcfg.PlayerURL != want {
		t.Errorf("PlayerURL = %q, want %q", ytcfg.PlayerURL, want)
	}

	bare, _ := extractYtcfgAndPlayerResponse([]byte(`<script>ytcfg.set({"INNERTUBE_CONTEXT":{"client":{"clientVersion":"9.9"}}});</script>`))
	if bare.ClientVersion != "9.9" {
		t.Errorf("ClientVersion = %q, want the context's own when the page states no INNERTUBE_CLIENT_VERSION", bare.ClientVersion)
	}
	none, _ := extractYtcfgAndPlayerResponse([]byte(`<script>ytcfg.set({"INNERTUBE_CONTEXT":"not an object"});</script>`))
	if none.InnertubeContext != nil || none.ClientVersion != "" {
		t.Errorf("a page with no context object: context %v, version %q; want none", none.InnertubeContext, none.ClientVersion)
	}
}

// TestClientContext is yt-dlp's _extract_context: the page's own context
// where the client's config page stated one, the pinned table's otherwise,
// and for a client that discards its fetched config always the table's —
// with the language and zone forced and the extraction's visitor data either
// way, and neither source written.
//
// Mutants: the page's context ignored; taken for a discarding client; hl or
// the zone left as the page stated them; the page's map written (a second
// call sees the first's visitor data).
func TestClientContext(t *testing.T) {
	page, _ := extractYtcfgAndPlayerResponse([]byte(configPage("/s/player/7f7f7f7f/player_es6.vflset/en_US/base.js", "WEB", "2.20270101.01.00", 20795)))
	ctx1, fromPage := clientContext(constants.WebSafariClient, page, "vd-1")
	if !fromPage {
		t.Fatal("the page's context was not taken")
	}
	out, _ := json.Marshal(ctx1)
	for _, want := range []string{`"clientVersion":"2.20270101.01.00"`, `"hl":"en"`, `"timeZone":"UTC"`, `"utcOffsetMinutes":0`,
		`"visitorData":"vd-1"`, `"deviceExperimentId":"dex"`, `"gl":"JP"`, `"user":{"lockedSafetyMode":false}`, `"request":{"useSsl":true}`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("context %s lacks %s", out, want)
		}
	}
	ctx2, _ := clientContext(constants.WebSafariClient, page, "")
	if out2, _ := json.Marshal(ctx2); strings.Contains(string(out2), "vd-1") || !strings.Contains(string(out2), `"hl":"en"`) {
		t.Errorf("a second call's context %s carries the first's visitor data, or lost the forced language", out2)
	}
	if c := page.InnertubeContext["client"].(map[string]any); c["hl"] != "ja" || c["visitorData"] != nil {
		t.Errorf("the page's own context was written: %v", c)
	}

	for name, tc := range map[string]struct {
		client constants.YouTubeClientConfig
		cfg    *YtcfgData
	}{
		"a discarding client":       {constants.TVDowngradedClient, page},
		"no page":                   {constants.WebSafariClient, nil},
		"a page stating no context": {constants.WebSafariClient, &YtcfgData{PlayerURL: "x"}},
	} {
		got, fromPage := clientContext(tc.client, tc.cfg, "vd")
		out, _ := json.Marshal(got)
		if fromPage || !strings.Contains(string(out), `"clientVersion":"`+tc.client.ClientVersion+`"`) || strings.Contains(string(out), "dex") {
			t.Errorf("%s: context %s (from page %v), want the pinned table's", name, out, fromPage)
		}
		if !strings.Contains(string(out), `"visitorData":"vd"`) {
			t.Errorf("%s: context %s lacks the extraction's visitor data", name, out)
		}
	}
	if _, has := constants.WebSafariClient.Context["visitorData"]; has {
		t.Error("the pinned table was written")
	}
}

// TestClientConfigIsReadOncePerHourAndAccount: the page is fetched under the
// client's own User-Agent, kept for clientConfigFreshFor, a failed read for
// clientConfigRetryAfter, and never for a client that has none or that needs
// a session the jar does not hold.
//
// Mutants: no cache (every call reads); the failure kept as long as a page;
// the failure not kept at all; web_creator's page read signed out; the page
// read under another client's UA.
func TestClientConfigIsReadOncePerHourAndAccount(t *testing.T) {
	rec := stubClientConfigPages(t, map[string]string{
		constants.ConfigPageTV: configPage("/s/player/7f7f7f7f/tv-player-ias.vflset/tv-player-ias.js", "TVHTML5", "7.1", 20795),
	})
	p := newRetryTestAPI()
	now := time.Now()
	p.sessionClock = func() time.Time { return now }
	ctx := context.Background()

	for range 3 {
		cfg := p.clientConfig(ctx, constants.TVSamsungClient)
		if cfg == nil || cfg.PlayerURL != "https://www.youtube.com/s/player/7f7f7f7f/player_ias.vflset/en_US/base.js" {
			t.Fatalf("clientConfig = %+v, want the /tv page's player", cfg)
		}
	}
	if n := rec.of(constants.ConfigPageTV); n != 1 {
		t.Errorf("/tv read %d times for three calls, want once", n)
	}
	// tv_downgraded reads the same page under its own User-Agent.
	p.clientConfig(ctx, constants.TVDowngradedClient)
	rec.mu.Lock()
	last := rec.reads[len(rec.reads)-1]
	rec.mu.Unlock()
	if want := constants.ConfigPageTV + " | " + constants.TVDowngradedClient.UserAgent; last != want {
		t.Errorf("tv_downgraded's read was %q, want %q", last, want)
	}
	now = now.Add(clientConfigFreshFor + time.Second)
	p.clientConfig(ctx, constants.TVSamsungClient)
	if n := rec.of(constants.ConfigPageTV); n != 3 {
		t.Errorf("/tv read %d times, want a third read once the hour has passed", n)
	}

	// A page that cannot be read: asked again only after the retry wait.
	if cfg := p.clientConfig(ctx, constants.WebSafariClient); cfg != nil {
		t.Errorf("an unreadable page yielded %+v", cfg)
	}
	p.clientConfig(ctx, constants.WebSafariClient)
	if n := rec.of(constants.ConfigPageWeb); n != 1 {
		t.Errorf("the failing page was read %d times, want once within the retry wait", n)
	}
	now = now.Add(clientConfigRetryAfter + time.Second)
	p.clientConfig(ctx, constants.WebSafariClient)
	if n := rec.of(constants.ConfigPageWeb); n != 2 {
		t.Errorf("the failing page was read %d times, want again after the retry wait", n)
	}

	// No page, or a page that needs a session.
	if p.clientConfig(ctx, constants.VisionOSClient) != nil || p.clientConfig(ctx, constants.WebEmbeddedClient) != nil {
		t.Error("a client with no config page yielded one")
	}
	if p.clientConfig(ctx, constants.WebCreatorClient) != nil || rec.of(constants.ConfigPageWebCreator) != 0 {
		t.Error("web_creator's page was read without a session")
	}
}

// headerRecorder answers every player call adequately and records each
// request's headers and body by X-YouTube-Client-Name, in order.
type headerRecorder struct {
	mu    sync.Mutex
	calls []recordedCall
}

type recordedCall struct {
	client, version, userAgent, body string
}

func (r *headerRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{req.Header.Get("X-YouTube-Client-Name"), req.Header.Get("X-YouTube-Client-Version"), req.Header.Get("User-Agent"), string(b)})
	r.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(adequateOKBody)), Header: make(http.Header), Request: req}, nil
}

// byUA is the first call whose User-Agent contains ua.
func (r *headerRecorder) byUA(ua string) (recordedCall, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if strings.Contains(c.userAgent, ua) {
			return c, true
		}
	}
	return recordedCall{}, false
}

// TestCallsFollowTheirConfigPages is the port of yt-dlp's per-client config
// (_download_ytcfg, _extract_context, _extract_client_version): a client
// that keeps its page's config — web_safari here, on the schedule probe —
// states the context, the client version and the User-Agent its own page
// stated, on the player that page named with the page's STS; tv_downgraded,
// the signed-in cascade's lead, takes its page's player alone — the `tcl`
// variant of it — and keeps its pinned identity.
//
// Mutants: the page's context not sent, or sent by tv_downgraded; the
// version header left on the pinned one; the page's STS not sent; the
// tv page's player ignored (TV's formats name the watch page's player).
func TestCallsFollowTheirConfigPages(t *testing.T) {
	stubClientConfigPages(t, map[string]string{
		constants.ConfigPageTV:  configPage("/s/player/7f7f7f7f/tv-player-ias.vflset/tv-player-ias.js", "TVHTML5", "7.20270101", 20795),
		constants.ConfigPageWeb: configPage("/s/player/5a5a5a5a/player_es6.vflset/en_US/base.js", "WEB", "2.20270101.01.00", 20799),
	})
	stubWatchPageYtcfg(t, YtcfgData{PlayerURL: variantMainURL, STS: 20779, VisitorData: "vd-page"})
	rec := &headerRecorder{}
	orig := apiClient
	apiClient = &http.Client{Transport: rec}
	t.Cleanup(func() { apiClient = orig })

	p := newRetryTestAPI()
	info, err := p.GetVideoInfoAuthenticated(context.Background(), "test1234567")
	if err != nil {
		t.Fatalf("GetVideoInfoAuthenticated: %v", err)
	}
	if _, asked := rec.byUA("UA-of-the-page"); asked {
		t.Errorf("the signed-in cascade made a web_safari call; upstream's web answer is the watch page's own")
	}
	if _, err := p.ProbeVideoSchedule(context.Background(), "test1234567", "vd-probe"); err != nil {
		t.Fatalf("ProbeVideoSchedule: %v", err)
	}

	web, ok := rec.byUA("UA-of-the-page")
	if !ok {
		t.Fatalf("no call under the page's User-Agent; calls %+v", rec.calls)
	}
	if web.client != "1" || web.version != "2.20270101.01.00" {
		t.Errorf("web_safari headers: client %q, version %q; want the page's 1 and 2.20270101.01.00", web.client, web.version)
	}
	for _, want := range []string{`"clientVersion":"2.20270101.01.00"`, `"deviceExperimentId":"dex"`, `"hl":"en"`, `"timeZone":"UTC"`,
		`"visitorData":"vd-probe"`, `"signatureTimestamp":20799`, `"user":{"lockedSafetyMode":false}`} {
		if !strings.Contains(web.body, want) {
			t.Errorf("web_safari body %s lacks %s", web.body, want)
		}
	}

	tv, ok := rec.byUA(constants.TVDowngradedClient.UserAgent)
	if !ok {
		t.Fatalf("no tv_downgraded call; calls %+v", rec.calls)
	}
	if tv.version != constants.TVDowngradedClient.ClientVersion || strings.Contains(tv.body, "dex") ||
		!strings.Contains(tv.body, `"clientVersion":"`+constants.TVDowngradedClient.ClientVersion+`"`) {
		t.Errorf("tv_downgraded took its page's config (version %q, body %s); it discards all but the player", tv.version, tv.body)
	}
	const tvTCL = "https://www.youtube.com/s/player/7f7f7f7f/player_ias_tcl.vflset/en_US/base.js"
	sources := map[string]string{}
	for _, f := range info.Formats {
		sources[f.Source] = f.PlayerURL
	}
	if sources["tv_auth"] != tvTCL {
		t.Errorf("tv_auth formats are solved on %q, want the tcl variant of the /tv page's player %q (all: %v)", sources["tv_auth"], tvTCL, sources)
	}
}

// TestWebpageClientSendsTheWatchPagesContext: the web client's config page is
// the watch page itself (yt-dlp's webpage_client), so its call — the fallback
// behind a failed web_safari — states the context and version that page
// stated, and reads no page of its own.
//
// Mutant: WebClient not marked WebpageClient (the pinned version goes out).
func TestWebpageClientSendsTheWatchPagesContext(t *testing.T) {
	rec := stubClientConfigPages(t, nil)
	page, _ := extractYtcfgAndPlayerResponse([]byte(configPage("/s/player/b485e332/player_es6.vflset/en_US/base.js", "WEB", "2.20270202.00.00", 20779)))
	page.VisitorData = "vd-page"
	hr := &headerRecorder{}
	orig := apiClient
	apiClient = &http.Client{Transport: hr}
	t.Cleanup(func() { apiClient = orig })

	p := newRetryTestAPI()
	if _, err := p.fetchWithClient(context.Background(), "test1234567", constants.WebClient, page, 20779); err != nil {
		t.Fatalf("web call: %v", err)
	}
	if len(hr.calls) != 1 || hr.calls[0].version != "2.20270202.00.00" || !strings.Contains(hr.calls[0].body, `"clientVersion":"2.20270202.00.00"`) ||
		!strings.Contains(hr.calls[0].body, `"signatureTimestamp":20779`) {
		t.Errorf("web call %+v, want the watch page's version, context and STS", hr.calls)
	}
	if len(rec.reads) != 0 {
		t.Errorf("the webpage client read a config page: %v", rec.reads)
	}
	// A probe's ytcfg states no context: the pinned table goes out.
	hr.calls = nil
	if _, err := p.fetchWithClient(context.Background(), "test1234567", constants.WebClient, &YtcfgData{VisitorData: "vd"}, 0); err != nil {
		t.Fatalf("web call: %v", err)
	}
	if len(hr.calls) != 1 || hr.calls[0].version != constants.WebClient.ClientVersion {
		t.Errorf("web call with no page context %+v, want the pinned version", hr.calls)
	}
}

// TestSignedInWebAnswerIsTheWatchPagesOwn: upstream's signed-in default is
// tv_downgraded and web, and its web answer is the watch page's own player
// response — a player call is made for web only when the page carried none.
// Moombox made a web_safari call on every signed-in extraction besides.
//
// Mutants: the web call made beside a page that answered; no web call for a
// page with no response; web_safari asked again.
func TestSignedInWebAnswerIsTheWatchPagesOwn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pageBody string
		wantWeb  int
	}{
		{"the page carries its response", variantPageBody, 0},
		{"the page carries none", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pageBody != "" {
				stubWatchPageWithPlayerResponse(t, tc.pageBody)
			} else {
				stubWatchPage(t)
			}
			rec := &headerRecorder{}
			orig := apiClient
			apiClient = &http.Client{Transport: rec}
			t.Cleanup(func() { apiClient = orig })
			if _, err := newRetryTestAPI().GetVideoInfoAuthenticated(context.Background(), "test1234567"); err != nil {
				t.Fatalf("GetVideoInfoAuthenticated: %v", err)
			}
			web := 0
			for _, c := range rec.calls {
				if c.client == constants.WebClient.ClientID {
					web++
					if c.userAgent == constants.WebSafariClient.UserAgent {
						t.Errorf("a web_safari call was made")
					}
				}
			}
			if web != tc.wantWeb {
				t.Errorf("web asked %d times, want %d (calls %+v)", web, tc.wantWeb, rec.calls)
			}
		})
	}
}
