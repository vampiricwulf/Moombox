package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// TestLivePortVerify is the live check of the player-client cascade against
// YouTube, on the owner's session and signed out: which clients each kind of
// extraction asks, on which player, context and signature timestamp, and
// whether what they answer is usable. It exists because a port of yt-dlp's
// client roster can be unit-tested green and still be wrong live — a client
// asked on the wrong page context answers a well-formed refusal.
//
// It records every /youtubei/v1/player call the package sends (client name
// and version, User-Agent, signature timestamp, whether cookies went with
// it) and every "[PlayerApi]" log line, and prints them per scenario. No
// URL with a query, cookie, token or visitor id is printed.
//
// Enable with MOOMBOX_LIVE_YT_PORT=1 and MOOMBOX_LIVE_YT_COOKIES (the
// runner's `port-verify` group sets both). It is outside `all`: it makes a
// few dozen player calls.
func TestLivePortVerify(t *testing.T) {
	if os.Getenv("MOOMBOX_LIVE_YT_PORT") != "1" {
		t.Skip("set MOOMBOX_LIVE_YT_PORT=1 (the runner's port-verify group) to verify the client cascade live")
	}
	path := liveCookieFile(t, "MOOMBOX_LIVE_YT_COOKIES")
	if path == "" {
		t.Skip("set MOOMBOX_LIVE_YT_COOKIES=<path to a signed-in Netscape cookie file>")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()
	_, goja, _, routed := liveSolvers(t, ctx)

	oneSignedOutVisitor(t)
	rec := &portRecorder{base: apiClient.Transport}
	if rec.base == nil {
		rec.base = http.DefaultTransport
	}
	apiClient.Transport = rec
	t.Cleanup(func() { apiClient.Transport = rec.base })
	log := &portLogger{}

	jar := cookies.NewCookieJar()
	if err := jar.Load(path); err != nil {
		t.Fatalf("load cookie file: %v", err)
	}
	in := NewService(jar, log)
	if !in.HasAnyAuthCookie() {
		t.Fatal("that cookie file carries no YouTube auth cookie")
	}
	in.PlayerAPI.SetCipherSolver(goja)
	out := NewService(cookies.NewCookieJar(), log)
	out.PlayerAPI.SetCipherSolver(goja)

	// report prints what a scenario sent and logged, then clears both.
	report := func(t *testing.T) []portCall {
		t.Helper()
		calls := rec.take()
		for _, c := range calls {
			t.Logf("CALL %s", c)
		}
		for _, l := range log.take() {
			t.Logf("LOG  %s", l)
		}
		return calls
	}
	describe := func(t *testing.T, info *VideoInfo) {
		t.Helper()
		if info == nil {
			t.Log("RESULT nil")
			return
		}
		type key struct{ src, player string }
		n := map[key]int{}
		for i := range info.Formats {
			f := &info.Formats[i]
			n[key{f.Source, playerLabel(f.SolverPlayerURL(info.PlayerURL))}]++
		}
		var parts []string
		for k, c := range n {
			parts = append(parts, fmt.Sprintf("%s@%s=%d", k.src, k.player, c))
		}
		sort.Strings(parts)
		t.Logf("RESULT status=%s playability=%q formats=%d [%s] extractionPlayer=%s dash=%t(%s) hls=%t(%s on %s)",
			info.StreamStatus, string(info.PlayabilityError), len(info.Formats), strings.Join(parts, " "),
			playerLabel(info.PlayerURL), info.DashManifestURL != "", info.DashManifestSource,
			info.HlsManifestURL != "", info.HlsManifestSource, playerLabel(info.HlsPlayerURL()))
	}
	// serve resolves one audio format of each source that needs no GVS
	// token and asks YouTube for its first KiB.
	serve := func(t *testing.T, info *VideoInfo) {
		t.Helper()
		seen := map[string]bool{}
		for i := range info.Formats {
			f := &info.Formats[i]
			if seen[f.Source] || !f.IsAudio() || f.IsVideo() || GvsTokenRequired(f.Source) || (f.URL == "" && f.EncryptedSig == "") {
				continue
			}
			seen[f.Source] = true
			// A response with a pre-roll ad serves no media until the ad may
			// be skipped (playbackAvailableAt); asked sooner, YouTube
			// answers 403.
			if wait := time.Until(f.AvailableAt); wait > 0 {
				t.Logf("SERVE itag %d (%s): waiting %s for the pre-roll ad", f.Itag, f.Source, wait.Round(time.Second))
				select {
				case <-time.After(wait + time.Second):
				case <-ctx.Done():
				}
			}
			u, err := cipher.ResolveFormatURL(ctx, routed, goja, f.SolverPlayerURL(info.PlayerURL), cipher.ResolveFormatRequest{
				URL: f.URL, EncryptedSig: f.EncryptedSig, SigKey: f.SigKey,
			})
			if err != nil {
				t.Errorf("SERVE itag %d (%s): resolve failed: %.200v", f.Itag, f.Source, scrub(err.Error()))
				continue
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			req.Header.Set("User-Agent", constants.UserAgents.Web)
			req.Header.Set("Range", "bytes=0-1023")
			resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
			if err != nil {
				t.Errorf("SERVE itag %d (%s): GET failed (URL not shown)", f.Itag, f.Source)
				continue
			}
			resp.Body.Close()
			t.Logf("SERVE itag %d (%s, needs player JS %t): status %d", f.Itag, f.Source, f.NeedsPlayerJS(), resp.StatusCode)
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
				t.Errorf("SERVE itag %d (%s): YouTube answered %d", f.Itag, f.Source, resp.StatusCode)
			}
		}
	}
	master := func(t *testing.T, label string, info *VideoInfo) {
		t.Helper()
		if info == nil || info.HlsManifestURL == "" {
			t.Logf("MASTER %s: none", label)
			return
		}
		t.Logf("MASTER %s: client=%s %s", label, info.HlsManifestSource, describeMaster(ctx, info.HlsManifestURL))
	}
	asked := func(calls []portCall, name string) int {
		n := 0
		for _, c := range calls {
			if c.Client == name {
				n++
			}
		}
		return n
	}

	const plainVOD = "aqz-KE-bpKQ" // Big Buck Bunny
	const ageVOD = "HtVdAasjOgU"   // yt-dlp's age-restricted test video
	const kidsVOD = "XqZsoesa55w"  // a made-for-kids upload

	t.Run("signed_in_vod", func(t *testing.T) {
		info, err := in.PlayerAPI.GetVideoInfoAuthenticated(ctx, plainVOD)
		calls := report(t)
		if err != nil {
			t.Fatalf("GetVideoInfoAuthenticated: %.300v", scrub(err.Error()))
		}
		describe(t, info)
		serve(t, info)
		tv := 0
		for _, c := range calls {
			if c.Client == "TVHTML5" {
				tv++
				if c.STS < 10000000 || c.STS > 99999999 {
					t.Errorf("tv call STS = %d, want eight digits (the tcl family's)", c.STS)
				}
			}
			if c.Client == "WEB" && strings.Contains(c.UA, "Safari") && !strings.Contains(c.UA, "Chrome") {
				t.Errorf("the signed-in cascade made a web_safari player call")
			}
		}
		if tv == 0 {
			t.Error("the signed-in cascade asked no TV client")
		}
		for _, name := range []string{"WEB_EMBEDDED_PLAYER", "WEB_CREATOR", "MWEB"} {
			if n := asked(calls, name); n != 0 {
				t.Errorf("a plain VOD asked %s %d time(s); want none", name, n)
			}
		}
		t.Logf("VERDICT plain signed-in VOD: TV calls %d, WEB calls %d", tv, asked(calls, "WEB"))
	})

	t.Run("signed_in_age_restricted", func(t *testing.T) {
		info, err := in.PlayerAPI.GetVideoInfoAuthenticated(ctx, ageVOD)
		calls := report(t)
		if err != nil {
			t.Logf("GetVideoInfoAuthenticated: %.300v", scrub(err.Error()))
		}
		describe(t, info)
		if info != nil {
			serve(t, info)
		}
		t.Logf("VERDICT age-restricted signed in: WEB_EMBEDDED_PLAYER calls %d", asked(calls, "WEB_EMBEDDED_PLAYER"))
	})

	t.Run("signed_out_age_restricted", func(t *testing.T) {
		info, err := out.PlayerAPI.GetVideoInfoPublic(ctx, ageVOD)
		calls := report(t)
		if err != nil {
			t.Logf("GetVideoInfoPublic: %.300v", scrub(err.Error()))
		}
		describe(t, info)
		for _, c := range calls {
			if c.Client == "WEB_EMBEDDED_PLAYER" && (!strings.Contains(c.UA, "Safari") || strings.Contains(c.UA, "Chrome")) {
				t.Errorf("web_embedded went out under %q, want Safari's User-Agent", c.UA)
			}
		}
		if info != nil {
			serve(t, info)
			master(t, "age-restricted signed out", info)
		}
		t.Logf("VERDICT age-restricted signed out: WEB_EMBEDDED_PLAYER calls %d", asked(calls, "WEB_EMBEDDED_PLAYER"))
	})

	t.Run("signed_out_vod", func(t *testing.T) {
		info, err := out.PlayerAPI.GetVideoInfoPublic(ctx, plainVOD)
		calls := report(t)
		if err != nil {
			t.Fatalf("GetVideoInfoPublic: %.300v", scrub(err.Error()))
		}
		describe(t, info)
		for _, name := range []string{"WEB_EMBEDDED_PLAYER", "IOS_PRODUCER", "ANDROID"} {
			if n := asked(calls, name); n != 0 {
				t.Errorf("a plain signed-out VOD asked %s %d time(s); want none", name, n)
			}
		}
	})

	t.Run("embedded_direct", func(t *testing.T) {
		// web_embedded asked directly, as the gate would ask it, on a plain
		// video and the age-restricted one: what it answers under Safari's
		// UA, and whether any answer is the itag-18-plus-master shape.
		for _, id := range []string{plainVOD, ageVOD} {
			wp, err := FetchWatchPage(ctx, id, constants.SignedOutYouTubePageCookie)
			if err != nil || wp == nil || wp.Ytcfg == nil {
				t.Logf("%s: watch page not read: %v", id, err)
				continue
			}
			info, err := out.PlayerAPI.fetchWithEmbedded(ctx, id, wp.Ytcfg, out.PlayerAPI.extractSTS(ctx, wp.Ytcfg), true)
			report(t)
			if err != nil {
				t.Logf("%s: web_embedded: %.300v", id, scrub(err.Error()))
				continue
			}
			var itags []string
			for i := range info.Formats {
				itags = append(itags, fmt.Sprint(info.Formats[i].Itag))
			}
			t.Logf("EMBEDDED %s: playability=%q reason=%q formats=%d itags=[%s] hls=%t usable=%t", id,
				string(info.PlayabilityError), scrub(info.PlayabilityReason), len(info.Formats), strings.Join(itags, ","), info.HlsManifestURL != "", embeddedUsable(info))
			master(t, "web_embedded "+id, info)
			serve(t, info)
		}
		// Signed in: the embed page is read with the session's cookies.
		if wp, err := in.PlayerAPI.authWatchPageForTest(ctx, ageVOD); err == nil && wp != nil && wp.Ytcfg != nil {
			info, err := in.PlayerAPI.fetchWithEmbedded(ctx, ageVOD, wp.Ytcfg, in.PlayerAPI.extractSTS(ctx, wp.Ytcfg), true)
			report(t)
			if err != nil {
				t.Logf("signed in %s: web_embedded: %.300v", ageVOD, scrub(err.Error()))
			} else {
				t.Logf("EMBEDDED signed in %s: playability=%q reason=%q formats=%d hls=%t usable=%t", ageVOD,
					string(info.PlayabilityError), scrub(info.PlayabilityReason), len(info.Formats), info.HlsManifestURL != "", embeddedUsable(info))
				master(t, "web_embedded signed in "+ageVOD, info)
			}
		}
	})

	t.Run("web_creator_direct", func(t *testing.T) {
		wp, err := in.PlayerAPI.authWatchPageForTest(ctx, plainVOD)
		if err != nil || wp == nil || wp.Ytcfg == nil {
			t.Skipf("signed-in watch page not read: %v", err)
		}
		info, err := in.PlayerAPI.fetchWithClient(ctx, plainVOD, constants.WebCreatorClient, wp.Ytcfg, in.PlayerAPI.extractSTS(ctx, wp.Ytcfg))
		report(t)
		if err != nil {
			t.Errorf("web_creator: %.300v", scrub(err.Error()))
			return
		}
		t.Logf("WEB_CREATOR playability=%q formats=%d", string(info.PlayabilityError), len(info.Formats))
		if len(info.Formats) == 0 {
			t.Errorf("web_creator answered no formats on the studio page's context")
		}
	})

	live := resolveLiveVideoIDs(ctx, t)
	for _, id := range live {
		t.Run("live_"+id, func(t *testing.T) {
			info, err := in.PlayerAPI.GetVideoInfoAuthenticated(ctx, id)
			calls := report(t)
			if err != nil {
				t.Errorf("signed in: %.300v", scrub(err.Error()))
			} else {
				describe(t, info)
				master(t, "signed in, as extracted", info)
				t.Logf("VERDICT live signed in: MWEB calls %d, master from %q", asked(calls, "MWEB"), info.HlsManifestSource)
			}
			pub, err := out.PlayerAPI.GetVideoInfoPublic(ctx, id)
			calls = report(t)
			if err != nil {
				t.Errorf("signed out: %.300v", scrub(err.Error()))
			} else {
				describe(t, pub)
				master(t, "signed out, as extracted", pub)
				t.Logf("VERDICT live signed out: ANDROID calls %d, master from %q", asked(calls, "ANDROID"), pub.HlsManifestSource)
			}
			// What the live HLS clients would give, asked directly (task 2).
			if a, err := out.PlayerAPI.fetchWithCookielessClient(ctx, id, "", constants.AndroidClient); err != nil {
				t.Logf("android direct: %.300v", scrub(err.Error()))
			} else {
				stampManifestSources(a, "android")
				t.Logf("ANDROID direct: playability=%q formats=%d", string(a.PlayabilityError), len(a.Formats))
				master(t, "android direct", a)
			}
			if wp, err := in.PlayerAPI.authWatchPageForTest(ctx, id); err == nil && wp != nil && wp.Ytcfg != nil {
				if m, err := in.PlayerAPI.fetchWithClient(ctx, id, constants.MWebClient, wp.Ytcfg, in.PlayerAPI.extractSTS(ctx, wp.Ytcfg)); err != nil {
					t.Logf("mweb direct: %.300v", scrub(err.Error()))
				} else {
					stampManifestSources(m, "mweb")
					t.Logf("MWEB direct: playability=%q formats=%d", string(m.PlayabilityError), len(m.Formats))
					master(t, "mweb direct", m)
				}
			}
			report(t)
		})
	}

	t.Run("signed_out_made_for_kids", func(t *testing.T) {
		wp, err := FetchWatchPage(ctx, kidsVOD, constants.SignedOutYouTubePageCookie)
		if err == nil && wp != nil {
			t.Logf("watch page says made for kids: %t", wp.MadeForKids)
		}
		info, err := out.PlayerAPI.GetVideoInfoPublic(ctx, kidsVOD)
		calls := report(t)
		if err != nil {
			t.Errorf("GetVideoInfoPublic: %.300v", scrub(err.Error()))
			return
		}
		describe(t, info)
		serve(t, info)
		t.Logf("VERDICT made for kids signed out: IOS_PRODUCER calls %d, WEB_EMBEDDED_PLAYER calls %d, VISIONOS %d, ANDROID_VR %d",
			asked(calls, "IOS_PRODUCER"), asked(calls, "WEB_EMBEDDED_PLAYER"), asked(calls, "VISIONOS"), asked(calls, "ANDROID_VR"))
		// The cascade never reaches the cookieless chain for this video (TV
		// serves it), so the chain is run here as the cascade would run it
		// had TV not answered: visionos and android_vr refuse, and the
		// made-for-kids rule must then ask ios_producer and take its answer.
		{
			kctx := withExtractionState(ctx)
			extractionStateFrom(kctx).madeForKids.Store(wp != nil && wp.MadeForKids)
			var pool []Format
			v := ""
			if wp != nil && wp.Ytcfg != nil {
				v = wp.Ytcfg.VisitorData
			}
			chosen := out.PlayerAPI.tryCookielessFallbacks(kctx, kidsVOD, v, &pool, &mismatchTally{},
				&cookielessPrefetch{clientName: constants.AndroidVRClient.ClientName})
			chain := report(t)
			switch {
			case asked(chain, "IOS_PRODUCER") != 1:
				t.Errorf("KIDS chain: ios_producer asked %d times, want once (visionos %d, android_vr %d)",
					asked(chain, "IOS_PRODUCER"), asked(chain, "VISIONOS"), asked(chain, "ANDROID_VR"))
			case chosen == nil || len(chosen.Formats) == 0:
				t.Errorf("KIDS chain: ios_producer was asked and its answer not taken")
			default:
				t.Logf("VERDICT made-for-kids chain: visionos %d, android_vr %d, then ios_producer %d; its answer taken, %d formats pooled, kidsFallback=%t",
					asked(chain, "VISIONOS"), asked(chain, "ANDROID_VR"), asked(chain, "IOS_PRODUCER"), len(pool), extractionStateFrom(kctx).kidsFallback.Load())
			}
		}
		// The clients upstream's made-for-kids rule turns on, asked one by
		// one: visionos and android_vr are expected to refuse the video,
		// ios_producer to serve it.
		visitor := ""
		if wp != nil && wp.Ytcfg != nil {
			visitor = wp.Ytcfg.VisitorData
		}
		for _, c := range []constants.YouTubeClientConfig{constants.VisionOSClient, constants.AndroidVRClient, constants.IOSProducerClient} {
			direct, err := out.PlayerAPI.fetchWithCookielessClient(ctx, kidsVOD, visitor, c)
			report(t)
			if err != nil {
				t.Logf("KIDS %s asked directly: %.200v", c.ClientName, scrub(err.Error()))
				continue
			}
			t.Logf("KIDS %s asked directly: playability=%q reason=%q formats=%d", c.ClientName,
				string(direct.PlayabilityError), scrub(direct.PlayabilityReason), len(direct.Formats))
			if c.ClientName == constants.IOSProducerClient.ClientName {
				stampManifestSources(direct, "ios_producer")
				for i := range direct.Formats {
					direct.Formats[i].Source = "ios_producer"
				}
				serve(t, direct)
			}
		}
	})

	t.Run("probes", func(t *testing.T) {
		check := func(name string, err error) {
			calls := report(t)
			if err != nil {
				t.Errorf("%s: %.300v", name, scrub(err.Error()))
			}
			if len(calls) == 0 {
				t.Errorf("%s sent no player call", name)
			}
			for _, c := range calls {
				// The cookieless app clients need no player JS and state no
				// timestamp.
				if c.STS == 0 && c.Client != "ANDROID_VR" && c.Client != "VISIONOS" {
					t.Errorf("%s: the %s call carried no signatureTimestamp", name, c.Client)
				}
			}
		}
		info, err := out.ProbeVideoStatus(ctx, plainVOD)
		if info != nil {
			t.Logf("PROBE status (signed out): %s", info.StreamStatus)
		}
		check("ProbeVideoStatus signed out", err)
		info, err = in.ProbeVideoStatus(ctx, plainVOD)
		if info != nil {
			t.Logf("PROBE status (signed in service): %s", info.StreamStatus)
		}
		check("ProbeVideoStatus", err)
		info, err = in.ProbeVideoStatusAuthenticated(ctx, plainVOD)
		if info != nil {
			t.Logf("PROBE status authenticated: %s", info.StreamStatus)
		}
		check("ProbeVideoStatusAuthenticated", err)
		at, precision, err := in.ProbeVideoDate(ctx, plainVOD)
		t.Logf("PROBE date: %q (%s)", at, precision)
		check("ProbeVideoDate", err)
		if at == "" {
			t.Error("ProbeVideoDate read no date")
		}
		if len(live) > 0 {
			info, err = in.ProbeVideoSchedule(ctx, live[0])
			if info != nil {
				t.Logf("PROBE schedule: status=%s", info.StreamStatus)
			}
			check("ProbeVideoSchedule", err)
		}
	})
}

// authWatchPageForTest fetches videoID's watch page with the session's page
// cookies, as GetVideoInfoAuthenticated does before its first client.
func (p *PlayerAPI) authWatchPageForTest(ctx context.Context, videoID string) (*WatchPageResult, error) {
	return FetchWatchPage(ctx, videoID, p.auth.PageCookieHeader())
}

// resolveLiveVideoIDs finds streams that are live now on a few long-running
// channels' /live pages.
func resolveLiveVideoIDs(ctx context.Context, t *testing.T) []string {
	t.Helper()
	var ids []string
	for _, handle := range []string{"@LofiGirl", "@SkyNews", "@NASA"} {
		body, err := utils.FetchBody(ctx, "https://www.youtube.com/"+handle+"/live", 30*time.Second, map[string]string{
			"User-Agent":      constants.UserAgents.Web,
			"Accept-Language": "en-US,en;q=0.5",
			"Cookie":          constants.SignedOutYouTubePageCookie,
		})
		if err != nil {
			t.Logf("%s/live not read: %v", handle, err)
			continue
		}
		if !bytes.Contains(body, []byte(`"isLiveNow":true`)) {
			t.Logf("%s is not live now", handle)
			continue
		}
		m := canonicalWatchRe.FindSubmatch(body)
		if m == nil {
			t.Logf("%s/live names no video", handle)
			continue
		}
		t.Logf("live now: %s on %s", m[1], handle)
		ids = append(ids, string(m[1]))
	}
	return ids
}

var canonicalWatchRe = regexp.MustCompile(`<link rel="canonical" href="https://www\.youtube\.com/watch\?v=([\w-]{11})"`)

// describeMaster fetches an HLS master and says, without its URLs, whether
// its variants carry their own audio (muxed) or name an audio group
// (demuxed), and the best height.
func describeMaster(ctx context.Context, masterURL string) string {
	body, err := utils.FetchBody(ctx, masterURL, 30*time.Second, map[string]string{"User-Agent": constants.UserAgents.Web})
	if err != nil {
		return "master not read (URL not shown)"
	}
	variants, withGroup, renditions, best := 0, 0, 0, 0
	for _, line := range strings.Split(string(body), "\n") {
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA:") && strings.Contains(line, "TYPE=AUDIO"):
			renditions++
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			variants++
			if strings.Contains(line, "AUDIO=\"") {
				withGroup++
			}
			if m := masterResRe.FindStringSubmatch(line); m != nil {
				var h int
				fmt.Sscan(m[1], &h)
				best = max(best, h)
			}
		}
	}
	kind := "muxed"
	if withGroup > 0 {
		kind = "demuxed"
	}
	return fmt.Sprintf("%s: %d variants (%d naming an audio group), %d audio renditions, best height %d", kind, variants, withGroup, renditions, best)
}

var masterResRe = regexp.MustCompile(`RESOLUTION=\d+x(\d+)`)

// playerLabel is a player URL as "<id>/<variant file>", "" for none.
func playerLabel(u string) string {
	if u == "" {
		return "-"
	}
	id := cipher.PlayerIDOf(u)
	file := u
	if i := strings.LastIndex(u, "/player"); i >= 0 {
		file = u[i+1:]
	}
	if i := strings.Index(file, "/"); i >= 0 {
		file = file[:i]
	}
	return id + "/" + file
}

// portCall is one /youtubei/v1/player request as sent.
type portCall struct {
	Client, Version, UA string
	STS                 int
	Cookies, Auth       bool
	EmbedURL            bool
	Status              int
}

func (c portCall) String() string {
	return fmt.Sprintf("client=%s version=%s sts=%d cookies=%t auth=%t thirdParty=%t status=%d ua=%q",
		c.Client, c.Version, c.STS, c.Cookies, c.Auth, c.EmbedURL, c.Status, c.UA)
}

// portRecorder records the player calls passing through apiClient.
type portRecorder struct {
	base  http.RoundTripper
	mu    sync.Mutex
	calls []portCall
}

func (r *portRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || !strings.Contains(req.URL.Path, "/youtubei/v1/player") || req.Body == nil {
		return r.base.RoundTrip(req)
	}
	body, _ := io.ReadAll(req.Body)
	req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(body))
	var sent struct {
		Context struct {
			Client struct {
				ClientName    string `json:"clientName"`
				ClientVersion string `json:"clientVersion"`
			} `json:"client"`
			ThirdParty map[string]any `json:"thirdParty"`
		} `json:"context"`
		PlaybackContext struct {
			Content struct {
				STS int `json:"signatureTimestamp"`
			} `json:"contentPlaybackContext"`
		} `json:"playbackContext"`
	}
	_ = json.Unmarshal(body, &sent)
	call := portCall{
		Client:   sent.Context.Client.ClientName,
		Version:  sent.Context.Client.ClientVersion,
		UA:       req.Header.Get("User-Agent"),
		STS:      sent.PlaybackContext.Content.STS,
		Cookies:  req.Header.Get("Cookie") != "",
		Auth:     req.Header.Get("Authorization") != "",
		EmbedURL: sent.Context.ThirdParty != nil,
	}
	resp, err := r.base.RoundTrip(req)
	if resp != nil {
		call.Status = resp.StatusCode
	}
	r.mu.Lock()
	r.calls = append(r.calls, call)
	r.mu.Unlock()
	return resp, err
}

func (r *portRecorder) take() []portCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls
	r.calls = nil
	return out
}

// portLogger keeps the "[PlayerApi]" lines, scrubbed of anything that looks
// like a URL with a query or a long opaque value.
type portLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *portLogger) add(level, msg string, args []any) {
	if !strings.HasPrefix(msg, "[PlayerApi]") {
		return
	}
	var b strings.Builder
	b.WriteString(level + " " + msg)
	for i := 0; i < len(args); i++ {
		switch a := args[i].(type) {
		case slog.Attr:
			fmt.Fprintf(&b, " %s=%s", a.Key, scrub(a.Value.String()))
		default:
			if i+1 < len(args) {
				fmt.Fprintf(&b, " %v=%s", a, scrub(fmt.Sprint(args[i+1])))
				i++
			}
		}
	}
	l.mu.Lock()
	l.lines = append(l.lines, b.String())
	l.mu.Unlock()
}

func (l *portLogger) Debug(msg string, args ...any) { l.add("DEBUG", msg, args) }
func (l *portLogger) Info(msg string, args ...any)  { l.add("INFO", msg, args) }
func (l *portLogger) Warn(msg string, args ...any)  { l.add("WARN", msg, args) }
func (l *portLogger) Error(msg string, args ...any) { l.add("ERROR", msg, args) }

func (l *portLogger) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.lines
	l.lines = nil
	return out
}

var (
	scrubQueryRe  = regexp.MustCompile(`\?[^\s"']*`)
	scrubOpaqueRe = regexp.MustCompile(`[A-Za-z0-9_%\-]{40,}`)
)

// scrub cuts a value to 240 bytes and removes URL queries and long opaque
// runs (signatures, tokens, visitor ids).
func scrub(s string) string {
	s = scrubQueryRe.ReplaceAllString(s, "?<query>")
	s = scrubOpaqueRe.ReplaceAllString(s, "<opaque>")
	if len(s) > 240 {
		s = s[:240] + "…"
	}
	return s
}

// oneSignedOutVisitor makes every signed-out page fetch of a live test the
// same YouTube visitor's: the cookies the first such page sets go out with
// every later one, as one install's would. Without it each scenario arrives
// as a brand-new visitor, and a few runs of a dozen scenarios look like
// dozens of throwaway clients on one address, which YouTube answered with
// its bot check on 2026-12-17. Fetches that carry a session are left alone.
func oneSignedOutVisitor(t *testing.T) {
	t.Helper()
	orig := pageGet
	var mu sync.Mutex
	kept := ""
	pageGet = func(ctx context.Context, url string, timeout time.Duration, headers map[string]string) (*http.Response, context.CancelFunc, error) {
		c := headers["Cookie"]
		signedOut := !strings.Contains(c, "SAPISID") && !strings.Contains(c, "LOGIN_INFO")
		if signedOut {
			mu.Lock()
			merged := mergeCookieHeader(c, kept)
			mu.Unlock()
			if merged != c {
				headers = maps.Clone(headers)
				headers["Cookie"] = merged
			}
		}
		resp, cancel, err := orig(ctx, url, timeout, headers)
		if err == nil && signedOut {
			mu.Lock()
			if kept == "" {
				kept = replySetCookies(resp)
			}
			mu.Unlock()
		}
		return resp, cancel, err
	}
	t.Cleanup(func() { pageGet = orig })
}

// mergeCookieHeader is header with each cookie of kept it does not already
// name added behind it.
func mergeCookieHeader(header, kept string) string {
	named := map[string]bool{}
	for _, pair := range strings.Split(header, "; ") {
		name, _, _ := strings.Cut(pair, "=")
		named[name] = true
	}
	for _, pair := range strings.Split(kept, "; ") {
		name, _, _ := strings.Cut(pair, "=")
		if pair == "" || named[name] {
			continue
		}
		if header != "" {
			header += "; "
		}
		header += pair
	}
	return header
}
