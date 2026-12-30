package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// recordingMaker is a token maker that records what it was told, in order. The tests
// about refused links put it behind a real provider, whose finished tokens a report lets
// go.
type recordingMaker struct {
	numbered bool                            // every token ends with its number among those for its binding
	trouble  func(ctx context.Context) error // if set, what a numbered mint ends with, but for a binding's first

	mu     sync.Mutex
	calls  []string
	ages   []linkAges     // of the links that it heard of
	minted map[string]int // how many tokens for each binding
}

// linkAges is how long a refused link had had its token, and how long there had been it.
type linkAges struct{ token, link time.Duration }

// atOnce stands for the age of a link when the maker does not hear when that began, because
// YouTube judges its token at once.
const atOnce = time.Duration(-1)

func (m *recordingMaker) note(call string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, call)
}

func (m *recordingMaker) told() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

func (m *recordingMaker) Mint(ctx context.Context, binding string, fresh bool) (string, error) {
	call := "mint " + binding
	if fresh {
		call += " fresh"
	}
	m.note(call)
	if !m.numbered {
		return "token-for-" + binding, nil
	}
	m.mu.Lock()
	if m.minted == nil {
		m.minted = map[string]int{}
	}
	m.minted[binding]++
	n := m.minted[binding]
	m.mu.Unlock()
	if n > 1 && m.trouble != nil {
		return "", m.trouble(ctx)
	}
	return fmt.Sprintf("token-for-%s-%d", binding, n), nil
}
func (m *recordingMaker) LinkRefused(token string, since, linkSince time.Time) {
	m.note("link refused " + token)
	m.mu.Lock()
	defer m.mu.Unlock()
	ages := linkAges{linkNow().Sub(since), atOnce}
	if !linkSince.IsZero() {
		ages.link = linkNow().Sub(linkSince)
	}
	m.ages = append(m.ages, ages)
}
func (m *recordingMaker) Drop()             { m.note("drop") }
func (m *recordingMaker) HoldsMinter() bool { return false }
func (m *recordingMaker) CanStart() bool    { return true }

// heard checks what the maker was told since the last time, and the ages of the last link
// that it heard of.
func (m *recordingMaker) heard(t *testing.T, when string, last linkAges, want ...string) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Equal(m.calls, want) {
		t.Errorf("%s: the maker was told %q, want %q", when, m.calls, want)
	}
	if n := len(m.ages); n > 0 && m.ages[n-1] != last {
		t.Errorf("%s: the link had had its token for %v, and there had been it for %v; want %v and %v", when, m.ages[n-1].token, m.ages[n-1].link, last.token, last.link)
	}
	m.calls, m.ages = nil, nil
}

// refreshesMintNothing gives the whole-file refreshes of a test a minter that takes the
// reports of refused links and must not be asked for a token: the streams under test
// carry none.
func refreshesMintNothing(t *testing.T) {
	t.Helper()
	orig := vodRefreshMinter
	vodRefreshMinter = func(*bgutils.PotProvider) gvsTokenMinter {
		return &fakePotProvider{generate: func(context.Context, string, bool) (string, error) {
			t.Error("the refresh of a stream that carries no token asked for one")
			return "", nil
		}}
	}
	t.Cleanup(func() { vodRefreshMinter = orig })
}

// A link that has come to its end is refused for its age. That is nobody's fault, so nobody
// hears of it. But no link is old within its first minutes, whatever the clock of the PC
// makes of it.
func TestRefusedForAge(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		age  time.Duration
		left time.Duration // until its URL expires, by the PC's clock; 0 if the URL says nothing
		want bool
	}{
		"after its end":                     {6*time.Hour + time.Minute, -time.Minute, true},
		"shortly before it":                 {5*time.Hour + 50*time.Minute, 10 * time.Minute, true},
		"in the middle":                     {3 * time.Hour, 3 * time.Hour, false},
		"new, and the PC is 5.5 h ahead":    {45 * time.Second, 29 * time.Minute, false},
		"it does not say when it ends":      {50 * time.Minute, 0, false},
		"an old one does not say it either": {2 * time.Hour, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			link := mediaLink{url: "https://r1.googlevideo.com/videoplayback" + saying(tc.left) + "/id/1", since: now.Add(-tc.age)}
			if got := refusedForAge(link, now); got != tc.want {
				t.Errorf("refusedForAge = %v, want %v", got, tc.want)
			}
		})
	}
}

// The refresh of a whole file answers a refusal. It says so before it asks for a token, with
// the token that the link carried, and no finished token stays, not even that of another
// video. What it hands the engine is the link of the next report. When it finds no new URL,
// that has a new token on the old one, and YouTube judges it at once.
//
// Three links are not reported: one at its end, one inside its own pre-roll ad, and one
// without a token, for which the fallback asks.
func TestARefusedVideoLinkIsReported(t *testing.T) {
	const web, tv = "web_creator", "tv_auth"
	const other, renewal = "mint another-video", "mint datasync-0123 fresh"
	begin := func(t *testing.T, source string, ad time.Duration) (*fallbackRig, *recordingMaker, func()) {
		r := newFallbackRig(t)
		maker := &recordingMaker{numbered: true}
		pot := bgutils.NewPotProvider(maker, discardLogger{})
		r.minter, r.source = pot, source
		r.start(fallbackURL("old", 0, r.now.Add(6*time.Hour)), r.now.Add(ad), false)
		if source == web {
			r.link.renew(mediaLink{token: "the-first", tokenSince: r.now})
		}
		askForAnother := func() {
			if _, err := pot.GeneratePoTokenString(t.Context(), "another-video", false); err != nil {
				t.Fatal(err)
			}
		}
		askForAnother()
		return r, maker, askForAnother
	}
	for name, tc := range map[string]struct {
		source string
		ad     time.Duration
		after  time.Duration
	}{
		"at its end":              {web, 0, 350 * time.Minute},
		"before its ad was over":  {web, 15 * time.Second, 5 * time.Second},
		"it has carried no token": {tv, 0, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			r, maker, askForAnother := begin(t, tc.source, tc.ad)
			r.now = r.now.Add(tc.after)
			if got, _ := r.refresh(); got == "" {
				t.Error("the link is not renewed")
			}
			askForAnother()
			maker.heard(t, name, linkAges{}, other, renewal)
		})
	}
	t.Run("one after the other", func(t *testing.T) {
		r, maker, askForAnother := begin(t, web, 0)
		r.now = r.now.Add(time.Minute)
		r.refresh()
		askForAnother()
		maker.heard(t, "the first link", linkAges{time.Minute, time.Minute}, other, "link refused the-first", renewal, other)

		r.now, r.failFetch = r.now.Add(45*time.Second), true
		if got, _ := r.refresh(); got != "" {
			t.Errorf("the refresh gives %q although it has found no new URL", got)
		}
		maker.heard(t, "the second", linkAges{45 * time.Second, 45 * time.Second}, "link refused token-for-datasync-0123-1", renewal)
		r.now = r.now.Add(time.Second)
		r.refresh()
		maker.heard(t, "its new token", linkAges{time.Second, 46 * time.Second}, "link refused token-for-datasync-0123-2", renewal)

		// There is a new URL, but no token could be made. The one that there is goes on it.
		r.failFetch, maker.trouble = false, func(context.Context) error { return errors.New("no script worker") }
		if got, token := r.refresh(); got == "" || token != "" {
			t.Errorf("the refresh gives %q and the token %q, want a URL alone", got, token)
		}
		r.now = r.now.Add(45 * time.Second)
		r.refresh()
		maker.heard(t, "a new link with an old token", linkAges{45 * time.Second, 45 * time.Second},
			"link refused token-for-datasync-0123-3", renewal, "link refused token-for-datasync-0123-3", renewal)
	})
}

// The engine gives a whole file up after two refreshes of a piece. The token that was refused
// last is a finished one, so if nobody says that it was refused, the next job gets it.
func TestTheLastRefusalOfAVideoIsReported(t *testing.T) {
	srv := newVodTokenServer(t, func(*http.Request) bool { return false })
	maker := &recordingMaker{numbered: true}
	pot := bgutils.NewPotProvider(maker, discardLogger{})
	info := func() *youtube.VideoInfo {
		pool := srv.pool(0, time.Now())
		return &youtube.VideoInfo{PlayerURL: fallbackPlayer, StreamStatus: youtube.StreamVOD, GvsBinding: "ACCOUNT", GvsBindingKind: youtube.BindingDataSyncID,
			Formats: []youtube.Format{*pool[0].TokenAlternate}}
	}
	stubRefreshVideoInfo(t, info)
	job, _ := vodPotJob(t)
	job.YT = youtube.NewService(nil, &discardLogger{})
	res, err := DownloadVod(t.Context(), job, info(), stubCipherSolver{}, nil, pot, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	o := &DownloadOrchestrator{logger: discardLogger{}, potProvider: pot}
	if _, err := o.runVodDownloadWithRefresh(t.Context(), job, res, nil); err == nil {
		t.Fatal("a file that is always refused was downloaded")
	}
	if _, err := pot.GeneratePoTokenString(t.Context(), "ACCOUNT", false); err != nil {
		t.Fatal(err)
	}
	want := []string{"mint ACCOUNT", "link refused token-for-ACCOUNT-1", "mint ACCOUNT fresh", "link refused token-for-ACCOUNT-2",
		"mint ACCOUNT fresh", "link refused token-for-ACCOUNT-3", "mint ACCOUNT"}
	if got := maker.told(); !slices.Equal(got, want) {
		t.Errorf("the maker was told %q, want %q", got, want)
	}
}

// TestATokenThatWaitedForAnAdIsAskedForAgain: a pre-roll ad holds a whole-file download
// back when its token is already there. A link of any job can be refused in that time, and
// this token may then be refused for the same reason: a new one goes into the links that
// carry one. If nothing was refused, the provider still has the token, and none is made.
// The old one stays when there is no new one, or not in time: it is all there is.
//
// Mutants: DownloadVod not asking again (the refused rows keep the first token); asking
// although it has none (the row without a token); asking with bypassCache (the first row
// mints twice); a mint that fails emptying the token or failing the setup; the mint not
// bounded (the last row never returns); the new token left out of one of the two streams,
// or put on the one that carries none.
func TestATokenThatWaitedForAnAdIsAskedForAgain(t *testing.T) {
	const web, tv = "web_creator", "tv_auth"
	const ad = 15 * time.Second
	fails := func(context.Context) error { return errors.New("no script worker") }
	hangs := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	again := []string{"mint vodpot", "link refused of another job", "mint vodpot"}
	for _, tc := range []struct {
		name                 string
		video, audio         string // the clients that the two streams come from
		refused              bool
		trouble              func(context.Context) error
		videoToken, audioTok string
		told                 []string
		late                 time.Duration // how long after the ad the download can begin
	}{
		{"nothing was refused", web, web, false, nil, "token-for-vodpot-1", "token-for-vodpot-1", []string{"mint vodpot"}, 0},
		{"a link was refused", web, web, true, nil, "token-for-vodpot-2", "token-for-vodpot-2", again, 0},
		{"only the picture carries a token", web, tv, true, nil, "token-for-vodpot-2", "", again, 0},
		{"only the sound carries one", tv, web, true, nil, "", "token-for-vodpot-2", again, 0},
		{"neither does", tv, tv, true, nil, "", "", []string{"link refused of another job"}, 0},
		{"no new one can be made", web, web, true, fails, "token-for-vodpot-1", "token-for-vodpot-1", again, 0},
		{"none comes in time", web, web, true, hangs, "token-for-vodpot-1", "token-for-vodpot-1", again, credentialRefreshTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				maker := &recordingMaker{numbered: true, trouble: tc.trouble}
				pot := bgutils.NewPotProvider(maker, discardLogger{})
				job, _ := vodPotJob(t)
				info := adStamped(vodPotInfo(tc.video, tc.audio), time.Now().Add(ad))
				info.StreamStatus = youtube.StreamVOD
				r := startStrategy(t, func() (*DownloadResult, error) {
					return DownloadVod(context.Background(), job, info, stubCipherSolver{}, nil, pot, nil)
				})
				synctest.Wait()
				if tc.refused {
					pot.LinkRefused("of another job", time.Now(), time.Now())
				}
				assertWaitsExactly(t, job, r, ad+tc.late)
				if got, held := r.res.VideoDownloader.PoToken(), r.res.VideoLink.get().token; got != tc.videoToken || held != got {
					t.Errorf("the picture's token = %q, and that of its link %q, want %q", got, held, tc.videoToken)
				}
				if got, held := r.res.AudioDownloader.PoToken(), r.res.AudioLink.get().token; got != tc.audioTok || held != got {
					t.Errorf("the sound's token = %q, and that of its link %q, want %q", got, held, tc.audioTok)
				}
				if got := maker.told(); !slices.Equal(got, tc.told) {
					t.Errorf("the maker was told %q, want %q", got, tc.told)
				}
			})
		})
	}
}

// A manifest-free capture renews its link in place, every five hours at the latest. What is
// refused afterwards is the new one: its token, its age, and the player that has solved
// something in it, of which the solver hears unless the answer names the token. The two
// downloads can come from two clients, and each of these has its player. The renewal itself
// reports nothing.
//
// When the response cannot be read, only the token is new, on a URL that is hours old. The one
// from the setup is even older, and does not come back. And at the end of the link nobody
// hears of the refusal, and the visitor session stays: with another one the new URL could not
// be used, because the token belongs to the old session.
func TestAManifestFreeCaptureReportsTheLinkThatItHas(t *testing.T) {
	for which, download := range []string{"the picture", "the sound"} {
		t.Run(download, func(t *testing.T) {
			refused := refusedDownload(t)
			synctest.Test(t, func(t *testing.T) { captureReportsTheLinkThatItHas(t, which, refused) })
		})
	}
}

// captureReportsTheLinkThatItHas is that test for one of a capture's two downloads, 0 for the
// picture and 1 for the sound. Nothing happens to the other one, which keeps the setup's link.
// refused is a download whose answer names the token.
func captureReportsTheLinkThatItHas(t *testing.T, which int, refused *engine.SegmentDownloader) {
	const visitor, renewal, newPlayer = "vd-setup", "mint vd-setup fresh", "https://www.youtube.com/s/player/00000002/player_ias.vflset/en_US/base.js"
	responses := func(player, host string) *youtube.VideoInfo {
		info := manifestlessPotInfo("web_creator", "web_creator")
		for i := range info.Formats {
			info.Formats[i].URL = strings.Replace(info.Formats[i].URL, "127.0.0.1:1", host+saying(6*time.Hour), 1) + "&n=" + nChal
		}
		info.Formats[which].PlayerURL = player // the other one has the extraction's
		info.PlaybackWaitExempt, info.ExtractedAt = true, time.Now()
		info.GvsBinding, info.GvsBindingKind = visitor, youtube.BindingVisitorData
		return info
	}
	fresh := func() *youtube.VideoInfo { return responses(newPlayer, "fresh.invalid") }
	stubRefreshVideoInfo(t, func() *youtube.VideoInfo { return fresh() })
	built := recordDownloaders(t)
	solver, solved := nSolver(solvedAs, nil)
	maker := &recordingMaker{numbered: true}
	players, blamed := playersThatHear(t)
	job, _ := vodPotJob(t)
	job.YT = youtube.NewService(cookies.NewCookieJar(), discardLogger{})
	job.YT.SetVisitorData(visitor)
	res, err := DownloadManifestlessDash(t.Context(), job, responses(nPlayer, "setup.invalid"), solver, players, bgutils.NewPotProvider(maker, discardLogger{}), nil)
	if err != nil {
		t.Fatal(err)
	}
	asks := (*built)[which]
	download := []**engine.SegmentDownloader{&res.VideoDownloader, &res.AudioDownloader}[which]
	hook := (*download).OnCipherFailure
	check := func(when string, visitorStays bool, player ...string) {
		t.Helper()
		if got := blamed(); !slices.Equal(got, player) {
			t.Errorf("%s: the solver has heard of %q, want %q", when, got, player)
		}
		if stays := job.YT.GetVisitorData() != ""; stays != visitorStays {
			t.Errorf("%s: the visitor session stays: %v, want %v", when, stays, visitorStays)
		}
	}
	time.Sleep(45 * time.Second)
	if url := hook(); !strings.HasPrefix(url, "http://setup.invalid/") {
		t.Errorf("the hook gives %q, want the setup's URL solved again: the link is still that one", url)
	}
	maker.heard(t, "the setup's link", linkAges{45 * time.Second, 45 * time.Second}, "mint vd-setup", "link refused token-for-vd-setup-1")
	check("the setup's link", false, nPlayer)

	job.YT.SetVisitorData(visitor)
	time.Sleep(5 * time.Hour)
	if url, _ := asks.OnProactiveRefresh(); !strings.HasPrefix(url, "http://fresh.invalid/") {
		t.Errorf("the renewal gives %q", url)
	}
	maker.heard(t, "the renewal", linkAges{}, renewal)
	check("the renewal", true)

	time.Sleep(5*time.Hour + 50*time.Minute)
	if url, _ := asks.OnCredentialRefresh(); !strings.HasPrefix(url, "http://fresh.invalid/") {
		t.Errorf("at the end of the link the recovery gives %q", url)
	}
	maker.heard(t, "a refusal at the end of the link", linkAges{}, renewal)
	check("a refusal at the end of the link", true)

	time.Sleep(45 * time.Second)
	solved.Store(0)
	if url := hook(); url != "" || solved.Load() != 0 {
		t.Errorf("the hook gives %q, want nothing: the setup's URL was replaced long ago", url)
	}
	maker.heard(t, "the hook", linkAges{45 * time.Second, 45 * time.Second}, "link refused token-for-vd-setup-3")
	check("the hook", false, newPlayer)

	fresh = func() *youtube.VideoInfo { return nil }
	time.Sleep(3 * time.Hour)
	if url, token := asks.OnCredentialRefresh(); url != "" || token != "token-for-vd-setup-4" {
		t.Errorf("without a response the recovery gives %q and %q, want a token alone", url, token)
	}
	time.Sleep(time.Second)
	*download = refused // for its token
	asks.OnCredentialRefresh()
	maker.heard(t, "two recoveries without a new URL", linkAges{time.Second, 3*time.Hour + 46*time.Second},
		"link refused token-for-vd-setup-3", renewal, "link refused token-for-vd-setup-4", renewal)
	check("two recoveries, the second for the token", false, newPlayer)
}

// When no new token can be made, the old one rides the URL that a recovery gets. In the link
// of another response it is new. When there is no response either, the recovery solves the
// setup's URL again: to YouTube that is the same link, which has had its token all the time.
// The next refusal must not take the token for a new one then: a link that has had its token
// for only a few minutes speaks against the token's route (potoken.Maker.LinkRefused).
func TestATokenIsNewOnlyInANewLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		response := func() *youtube.VideoInfo {
			info := manifestlessPotInfo("web_creator", "web_creator")
			info.ExtractedAt, info.GvsBinding, info.GvsBindingKind = time.Now(), "ACCOUNT", youtube.BindingDataSyncID
			return info
		}
		fresh := func() *youtube.VideoInfo { return nil }
		stubRefreshVideoInfo(t, func() *youtube.VideoInfo { return fresh() })
		built := recordDownloaders(t)
		solver, _ := nSolver(solvedAs, nil)
		maker := &recordingMaker{numbered: true, trouble: func(context.Context) error { return errors.New("no script worker") }}
		job, _ := vodPotJob(t)
		job.YT = youtube.NewService(nil, discardLogger{})
		if _, err := DownloadManifestlessDash(t.Context(), job, response(), solver, nil, bgutils.NewPotProvider(maker, discardLogger{}), nil); err != nil {
			t.Fatal(err)
		}
		maker.heard(t, "the setup", linkAges{}, "mint ACCOUNT")
		refused := func(link string, age time.Duration) {
			t.Helper()
			time.Sleep(15 * time.Minute)
			if url, token := (*built)[0].OnCredentialRefresh(); url == "" || token != "" {
				t.Errorf("%s: the recovery gives %q and the token %q, want a URL alone", link, url, token)
			}
			maker.heard(t, link, linkAges{age, age}, "link refused token-for-ACCOUNT-1", "mint ACCOUNT fresh")
		}
		refused("the setup's link", 15*time.Minute)
		refused("the same, solved again", 30*time.Minute)
		fresh = response
		refused("the same, solved once more", 45*time.Minute)
		refused("the link of another response", 15*time.Minute)
	})
}

// saying is the piece of a live link's path that says when the link ends: so long from now.
// For 0 the link says nothing.
func saying(left time.Duration) string {
	if left == 0 {
		return ""
	}
	return "/expire/" + strconv.FormatInt(time.Now().Add(left).Unix(), 10)
}

// HLS and DASH-manifest captures do not renew their link in place. Their 403 hooks report the
// one of the setup, and drop the visitor session. At the end of the link they do nothing, and
// no n is solved in a link that is over: the rebuild gets another one.
//
// The solver hears of the player that solved something in the link. That is the one of the
// client which the playlist or the manifest came from. If nothing had to be solved, or if the
// answer names the token, it hears of none.
func TestTheHooksOfACaptureReportItsLink(t *testing.T) {
	for _, tc := range []struct {
		name    string
		hls     bool
		n       string // the challenge in the link
		named   bool   // the token, by the answer
		after   time.Duration
		over    bool
		players []string // that the solver hears of by each hook
	}{
		{"HLS", true, "/n/" + nChal, false, 71 * time.Second, false, []string{nPlayer}},
		{"HLS, without a challenge", true, "", false, 71 * time.Second, false, nil},
		{"HLS, refused for its token", true, "/n/" + nChal, true, 71 * time.Second, false, nil},
		{"HLS, at its end", true, "/n/" + nChal, false, 350 * time.Minute, true, nil},
		{"DASH", false, "", false, 45 * time.Second, false, []string{nPlayer}},
		{"DASH, refused for its token", false, "", true, 45 * time.Second, false, nil},
		{"DASH, at its end", false, "", false, 350 * time.Minute, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.named {
				refused := []*engine.SegmentDownloader{refusedDownload(t), refusedDownload(t)}
				prev := newSegmentDownloader
				newSegmentDownloader = func(engine.DownloaderOptions) (d *engine.SegmentDownloader) {
					d, refused = refused[0], refused[1:]
					return d
				}
				t.Cleanup(func() { newSegmentDownloader = prev })
			}
			synctest.Test(t, func(t *testing.T) {
				solver, solved := nSolver(solvedAs, nil)
				maker := &recordingMaker{}
				pot := bgutils.NewPotProvider(maker, discardLogger{})
				players, blamed := playersThatHear(t)
				job, _ := vodPotJob(t)
				job.YT = youtube.NewService(cookies.NewCookieJar(), discardLogger{})
				job.YT.SetVisitorData("vd")
				info := &youtube.VideoInfo{StreamStatus: youtube.StreamLive, PlaybackWaitExempt: true, ExtractedAt: time.Now(),
					PlayerURL: fallbackPlayer, HlsManifestPlayerURL: nPlayer, DashManifestPlayerURL: nPlayer,
					GvsBinding: "ACCOUNT", GvsBindingKind: youtube.BindingDataSyncID}
				setUp, body, hooks := DownloadDash, strings.ReplaceAll(nMPD, "/id/abc.1", saying(6*time.Hour)+"/id/abc.1"), 2
				info.DashManifestURL, info.DashManifestSource = "http://m.invalid/api/manifest/dash/id/abc", "web_safari"
				if tc.hls {
					setUp, body, hooks = DownloadHls, potTestMaster, 1
					info.HlsManifestURL, info.HlsManifestSource = "http://m.invalid/api/manifest/hls_variant"+saying(6*time.Hour)+"/id/abc"+tc.n+"/file/index.m3u8", "web_safari"
				}
				serveInBubble(t, &manifestHandler{body: body})
				res, err := setUp(t.Context(), job, info, solver, players, pot, nil)
				if err != nil {
					t.Fatal(err)
				}
				maker.heard(t, "the setup", linkAges{}, "mint ACCOUNT")
				if !tc.hls { // so that one can tell which of the two links a hook reports
					res.AudioLink.renew(mediaLink{token: "the-sound's", tokenSince: time.Now()})
				}
				time.Sleep(tc.after)
				solved.Store(0)
				var links []string
				for _, d := range []*engine.SegmentDownloader{res.VideoDownloader, res.AudioDownloader}[:hooks] {
					links = append(links, d.OnCipherFailure())
				}
				var told []string
				if !tc.over {
					told = []string{"link refused token-for-ACCOUNT", "link refused the-sound's"}[:hooks]
				}
				maker.heard(t, "the hooks", linkAges{tc.after, tc.after}, told...)
				if got, want := blamed(), slices.Repeat(tc.players, hooks); !slices.Equal(got, want) {
					t.Errorf("the solver has heard of %q, want %q", got, want)
				}
				if dropped := job.YT.GetVisitorData() == ""; dropped == tc.over {
					t.Errorf("the visitor session dropped: %v", dropped)
				}
				if again := solved.Load() > 0; again != (!tc.hls && !tc.over) {
					t.Errorf("the n solved again: %v (the hooks give %q)", again, links)
				}
			})
		})
	}
}

// recordLive runs the live loop over a capture of the stream that info describes, with a
// real token provider in front of maker. The stream's tokens are bound to ACCOUNT, and as
// for a members-only stream, each read of the player response takes one of its own, for
// VIDEO. begin sets up the first downloads, from info. run runs them and whatever the loop
// sets up after them, with links that are new, and the stream is over once it has done so as
// often as runs says. The quality monitor always finds seen; when that is nil, there is no
// monitor. It returns the staging directory.
func recordLive(t *testing.T, maker *recordingMaker, info *youtube.VideoInfo, seen *QualityInfo, runs int32,
	begin func(*DownloadOrchestrator, *JobContext) (*DownloadResult, error),
	run func(*DownloadOrchestrator, context.Context, *DownloadResult) error) string {
	t.Helper()
	w, db := testWorkerSetup(t)
	job := &database.Job{ID: "refused1", VideoID: "VIDEO", URL: "u", Platform: "youtube", Status: database.StatusDownloading}
	if seen == nil {
		pin := 299 // the loop has no monitor for a pinned quality
		job.SelectedVideoItag = &pin
	}
	if _, err := db.AddJob(job); err != nil {
		t.Fatal(err)
	}
	o := w.orchestrator
	o.solver, o.potProvider = stubCipherSolver{}, bgutils.NewPotProvider(maker, discardLogger{})
	o.SetFfmpegPath(filepath.Join(t.TempDir(), "no-ffmpeg"))
	jobCtx := &JobContext{Job: job, DB: db, Config: &JobConfig{MaximumTimeout: 600}, YT: youtube.NewService(cookies.NewCookieJar(), discardLogger{}),
		StagingDir: t.TempDir(), OutputDir: t.TempDir(), Filename: "refused1", Logger: discardLogger{},
		Interruption: &interruptionSignal{}, Run: &runRecord{}}
	info.StreamStatus, info.GvsBinding, info.GvsBindingKind = youtube.StreamLive, "ACCOUNT", youtube.BindingDataSyncID

	var ended atomic.Int32
	origInfo, origRun, origProbe := liveVideoInfo, runLiveDownloaders, liveQualityProbe
	t.Cleanup(func() { liveVideoInfo, runLiveDownloaders, liveQualityProbe = origInfo, origRun, origProbe })
	liveVideoInfo = func(_ *youtube.Service, ctx context.Context, videoID string) (*youtube.VideoInfo, error) {
		if ended.Load() >= runs {
			return &youtube.VideoInfo{StreamStatus: youtube.StreamPostLive}, nil
		}
		if _, err := o.potProvider.GeneratePoTokenString(ctx, videoID, false); err != nil {
			t.Errorf("the token for the player response: %v", err)
		}
		fresh := *info
		fresh.ExtractedAt = time.Now()
		return &fresh, nil
	}
	liveQualityProbe = func(*DownloadOrchestrator, *JobContext, bool) func(context.Context) (*QualityInfo, error) {
		return func(context.Context) (*QualityInfo, error) { return seen, nil }
	}
	runLiveDownloaders = func(o *DownloadOrchestrator, ctx context.Context, res *DownloadResult) error {
		defer ended.Add(1)
		return run(o, ctx, res)
	}

	first, err := begin(o, jobCtx)
	if err != nil {
		t.Fatalf("the first setup: %v", err)
	}
	tracker := NewProgressTracker(db, job.ID, discardLogger{}, 0)
	defer tracker.Close()
	var lastSeg atomicTimeValue
	if _, _, err := o.runLiveStreamDownload(t.Context(), jobCtx, jobCtx, 0, false, info, first, tracker,
		func() bool { return false }, &lastSeg); err != nil {
		t.Fatalf("runLiveStreamDownload = %v", err)
	}
	if got := ended.Load(); got != runs {
		t.Fatalf("the loop ran %d downloads, want %d: the refused ones and the one after them", got, runs)
	}
	return jobCtx.StagingDir
}

// refusingYouTube serves one live stream of nine segments as an HLS master or a DASH
// manifest. Each of the first links gets three more of them than the one before it, and is
// then refused with status and body. The link after those, which begins with another master
// or manifest as each does, gets all.
type refusingYouTube struct {
	*httptest.Server
	status  int
	body    string
	refused int         // how many links are refused
	over    atomic.Bool // the last segment was served

	mu     sync.Mutex
	links  int
	lists  int      // of the present link
	tokens []string // those in the links for playlists and segments, each once
	with   []string // the token of each link
}

const refusingYouTubeLast = 8

func newRefusingYouTube(t *testing.T, status int, body string, refused int) *refusingYouTube {
	t.Helper()
	y := &refusingYouTube{status: status, body: body, refused: refused}
	y.Server = httptest.NewServer(y)
	t.Cleanup(y.Close)
	return y
}

func (y *refusingYouTube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	y.mu.Lock()
	defer y.mu.Unlock()
	origin := "http://" + r.Host
	if token := r.URL.Query().Get("pot"); token != "" && !slices.Contains(y.tokens, token) {
		y.tokens = append(y.tokens, token)
	}
	begins := func() {
		y.links, y.lists = y.links+1, 0
		_, token, _ := strings.Cut(r.URL.Path, "/pot/")
		y.with = append(y.with, token)
	}
	switch p := r.URL.Path; {
	case strings.HasPrefix(p, "/master"):
		begins()
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1280x720,FRAME-RATE=30\n%s/variant/index.m3u8\n", origin)
	case strings.HasPrefix(p, "/manifest"):
		begins()
		_, _ = io.WriteString(w, strings.ReplaceAll(potTestMPD, "https://r4---sn.googlevideo.com", origin))
	case strings.HasPrefix(p, "/variant"):
		y.lists++
		last, end := refusingYouTubeLast, "#EXT-X-ENDLIST\n"
		if y.links <= y.refused {
			if y.lists > 1 {
				y.refuse(w)
				return
			}
			last, end = 3*y.links-1, ""
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n")
		for seq := range last + 1 {
			fmt.Fprintf(w, "#EXTINF:1.0,\n%s/segment/%d\n", origin, seq)
		}
		_, _ = io.WriteString(w, end)
	default: // a segment; its number is the end of the path
		seq, _ := strconv.Atoi(path.Base(p))
		w.Header().Set("X-Head-Seqnum", strconv.Itoa(refusingYouTubeLast))
		switch {
		case seq > refusingYouTubeLast:
			w.WriteHeader(http.StatusGone) // the stream is over
		case y.links <= y.refused && seq > 3*y.links-1:
			y.refuse(w)
		default:
			fmt.Fprintf(w, "[%d]", seq)
			if seq == refusingYouTubeLast {
				y.over.Store(true)
			}
		}
	}
}

// seen are the tokens that playlists and segments were asked for with, each once, and the
// one that each link was begun with.
func (y *refusingYouTube) seen() (tokens, with []string) {
	y.mu.Lock()
	defer y.mu.Unlock()
	return slices.Clone(y.tokens), slices.Clone(y.with)
}

func (y *refusingYouTube) refuse(w http.ResponseWriter) {
	w.WriteHeader(y.status)
	_, _ = io.WriteString(w, y.body)
}

// A live capture whose link is refused goes on with a new link, and that one gets a new
// token: the finished one is in the refused link. The token maker hears of it before
// anything else asks for a token, also before the player response is read again: a token
// made for that in between would come from what is used up, and go with the others. In the
// HLS captures here nobody else tells the maker, because the hook that does is only for a
// refused segment. In the DASH ones each hook has told it before. The playlist
// of a quality that was taken away is no refusal: nobody is told, and the new link takes
// the finished token. Nor is the 410 past the last segment, with which the DASH stream
// ends: there it is the segment that is missing.
//
// An old link is refused for its age. Nobody is told then either, and the new link takes the
// finished token. If it was the token that was refused, that is wrong once: the new link is
// young, so its refusal is reported, and the third one gets a new token.
func TestARebuildAfterARefusalGetsANewToken(t *testing.T) {
	const first, second = "token-for-ACCOUNT-1", "token-for-ACCOUNT-2"
	const old = 350 * time.Minute
	anew := []string{"mint ACCOUNT", "link refused " + first, "mint VIDEO", "mint ACCOUNT"}
	unchanged := []string{"mint ACCOUNT", "mint VIDEO"}
	later := []string{"mint ACCOUNT", "mint VIDEO", "link refused " + first, "mint VIDEO", "mint ACCOUNT"}
	both := func(told []string) []string { // a DASH capture has a link for the picture and one for the sound, each reported twice
		i := slices.Index(told, "link refused "+first)
		return slices.Insert(slices.Clone(told), i, told[i], told[i], told[i])
	}
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		hls     bool
		age     time.Duration // of the first link
		told    []string
		refused []string // the tokens of the links that are refused
		good    string   // the token of the one after them
	}{
		{"HLS, the playlist refused", http.StatusForbidden, "", true, 0, anew, []string{first}, second},
		{"HLS, the playlist gone", http.StatusGone, "", true, 0, anew, []string{first}, second},
		{"DASH, refused for its token", http.StatusForbidden, "missing_pot", false, 0, both(anew), []string{first}, second},
		{"HLS, the quality taken away", http.StatusNotFound, "", true, 0, unchanged, []string{first}, first},
		{"HLS, at the end of the link", http.StatusForbidden, "", true, old, unchanged, []string{first}, first},
		{"DASH, at the end of the link", http.StatusForbidden, "", false, old, unchanged, []string{first}, first},
		{"HLS, the token refused at the end of the link", http.StatusForbidden, "", true, old, later, []string{first, first}, second},
		{"DASH, the token refused at the end of the link", http.StatusForbidden, "missing_pot", false, old, both(later), []string{first, first}, second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yt := newRefusingYouTube(t, tc.status, tc.body, len(tc.refused))
			prev := newSegmentDownloader
			newSegmentDownloader = func(opts engine.DownloaderOptions) *engine.SegmentDownloader {
				opts.CheckStreamStatus = func(context.Context) (bool, error) { return yt.over.Load(), nil }
				d := engine.NewSegmentDownloader(opts)
				d.SetFastDelaysForTests(100)
				return d
			}
			t.Cleanup(func() { newSegmentDownloader = prev })

			info := &youtube.VideoInfo{DashManifestURL: yt.URL + "/manifest", DashManifestSource: "web_safari"}
			if tc.hls {
				info = &youtube.VideoInfo{HlsManifestURL: yt.URL + "/master", HlsManifestSource: "web_safari"}
			}
			info.ExtractedAt = time.Now().Add(-tc.age)
			maker := &recordingMaker{numbered: true}
			staging := recordLive(t, maker, info, nil, int32(len(tc.refused))+1, func(o *DownloadOrchestrator, job *JobContext) (*DownloadResult, error) {
				return o.refreshDownload(t.Context(), job, info, tc.hls)
			}, (*DownloadOrchestrator).runDownloaders)

			if got := maker.told(); !slices.Equal(got, tc.told) {
				t.Errorf("the maker was told %q, want %q", got, tc.told)
			}
			links := append(slices.Clone(tc.refused), tc.good)
			tokens, with := yt.seen()
			if !slices.Equal(with, links) {
				t.Errorf("the links were begun with the tokens %q, want %q", with, links)
			}
			if want := slices.Compact(links); !slices.Equal(tokens, want) {
				t.Errorf("the links had the tokens %q, want %q", tokens, want)
			}
			file := "video_stream"
			if tc.hls {
				file = "video.ts"
			}
			if got := readStaged(t, filepath.Join(staging, file)); got != "[0][1][2][3][4][5][6][7][8]" {
				t.Errorf("%s = %q, want every segment once", file, got)
			}
		})
	}
}

// A run can also just give up on a refused link, because nobody could tell whether the
// stream was still live: a members-only stream is hidden from the check. The loop reads the
// player response then to find out, and only if the stream is live does a new link follow,
// with a new token. Two ends are no refusal of the link, although the last answer was one.
// One segment stays refused while later ones are served: the recording goes on behind it.
// And the monitor saw the quality change, which is why the old link has nothing more: the
// downloads can still say that they lost it, because they end what they are doing first.
//
// The maker hears of the refusal as soon as the stream is known to be live: before the loop
// waits, or it would be too late to count (potoken.Maker.LinkRefused).
func TestHowARunEndsDecidesWhetherItsLinkIsReported(t *testing.T) {
	gaveUp := errors.New("HLS playlist fetch failed after 6 consecutive errors: HTTP 403")
	anew := []string{"mint ACCOUNT", "mint VIDEO", "link refused token-for-ACCOUNT", "mint ACCOUNT"}
	unchanged := []string{"mint ACCOUNT", "mint VIDEO"}
	for _, tc := range []struct {
		name  string
		end   error        // of the first run
		audio bool         // the sound's download was refused, not the video's
		seen  *QualityInfo // by the monitor, while the first run is on
		told  []string
	}{
		{"the link given up", gaveUp, false, nil, anew},
		{"the link of the sound given up", gaveUp, true, nil, anew},
		{"one segment refused", &engine.SegmentRefusedError{Seq: 42}, false, nil, unchanged},
		{"the quality changed", engine.ErrQualityLost, false, &QualityInfo{Width: 640, Height: 360, Label: "360p"}, unchanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := refusedDownload(t)
			synctest.Test(t, func(t *testing.T) {
				serveInBubble(t, &manifestHandler{body: potTestMPD})
				maker := &recordingMaker{}
				runs := 0
				info := &youtube.VideoInfo{DashManifestURL: "http://m.invalid/manifest", DashManifestSource: "web_safari"}
				recordLive(t, maker, info, tc.seen, 2, func(o *DownloadOrchestrator, job *JobContext) (*DownloadResult, error) {
					res, err := o.refreshDownload(t.Context(), job, info, false)
					switch {
					case err != nil:
					case tc.audio:
						res.AudioDownloader = refused
					default:
						res.VideoDownloader = refused
					}
					return res, err
				}, func(*DownloadOrchestrator, context.Context, *DownloadResult) error {
					if runs++; runs > 1 {
						return nil
					}
					if tc.seen != nil {
						time.Sleep(qualityMonitorInterval + 10*time.Second) // the monitor looks meanwhile
					}
					return tc.end
				})
				time.Sleep(2 * activityUpdateInterval) // the progress line's ticker ends
				maker.heard(t, "after both runs", linkAges{}, tc.told...)
			})
		})
	}
}

// refusedDownload is a download that has stopped on a refusal, for real, whose answer names the
// token. A test makes it before its bubble with a clock of its own begins.
func refusedDownload(t *testing.T) *engine.SegmentDownloader {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "missing_pot")
	}))
	defer srv.Close()
	d := engine.NewSegmentDownloader(engine.DownloaderOptions{BaseURL: srv.URL + "/index.m3u8",
		OutputFile: filepath.Join(t.TempDir(), "video_stream"), IsHls: true, StartSeq: -1})
	d.SetFastDelaysForTests(500)
	if err := d.Start(t.Context()); err == nil || !d.StoppedOnRefusal() {
		t.Fatalf("Start = %v, StoppedOnRefusal = %v; want a run that stopped on a refusal", err, d.StoppedOnRefusal())
	}
	return d
}

// If every link is refused while YouTube calls the stream live, the loop gives up in the end and
// sets up nothing more. The last link is reported all the same, or the next job would get its
// token.
func TestTheLastLinkBeforeTheLoopGivesUpIsReported(t *testing.T) {
	refused := refusedDownload(t)
	synctest.Test(t, func(t *testing.T) {
		serveInBubble(t, &manifestHandler{body: potTestMPD})
		live := &youtube.VideoInfo{StreamStatus: youtube.StreamLive, DashManifestURL: "http://m.invalid/manifest", DashManifestSource: "web_safari",
			GvsBinding: "ACCOUNT", GvsBindingKind: youtube.BindingDataSyncID}
		o, db, job := liveEndHarness(t, func() (*youtube.VideoInfo, error) { return live, nil })
		maker := &recordingMaker{numbered: true}
		o.solver, o.potProvider = stubCipherSolver{}, bgutils.NewPotProvider(maker, discardLogger{})
		orig := newSegmentDownloader
		newSegmentDownloader = func(engine.DownloaderOptions) *engine.SegmentDownloader { return refused }
		t.Cleanup(func() { newSegmentDownloader = orig })
		first, err := o.refreshDownload(t.Context(), job, live, false)
		if err != nil {
			t.Fatal(err)
		}
		tracker := NewProgressTracker(db, job.Job.ID, discardLogger{}, 0)
		var lastSeg atomicTimeValue
		_, _, err = o.runLiveStreamDownload(t.Context(), job, job, 0, false, live, first, tracker, func() bool { return false }, &lastSeg)
		tracker.Close()
		time.Sleep(2 * activityUpdateInterval) // the progress line's ticker ends
		if err != nil {
			t.Fatal(err)
		}
		last := fmt.Sprintf("token-for-ACCOUNT-%d", maker.minted["ACCOUNT"])
		if token, err := o.potProvider.GeneratePoTokenString(t.Context(), "ACCOUNT", false); err != nil || token == last {
			t.Errorf("the next job gets %q (%v), want another token than that of the last refused link", token, err)
		}
	})
}

// A setup can be refused itself, when it asks for its master playlist or its manifest. It
// fails then, and whoever sets the capture up again some minutes later must not take the
// same token: if this is the only recording, nothing else would let it go for hours. So
// the setup reports the link. It asks only once itself. One without a token says nothing
// about tokens. A manifest that is gone and a playlist that does not exist are no
// refusals, and the next setup takes the finished token.
//
// YouTube judges the token at once here, however new the link is. So the maker does not hear
// when that began. But with a token for a guessed binding the guess is to blame, and the refusal
// must not count. So the maker hears of a link that has only just begun, even if the setup had
// to wait first, as these have.
//
// The solver hears of the player that solved the n in the master playlist's address, also
// without a token. A manifest is asked for with its n as YouTube has sent it, so no player has
// had a part in that.
func TestARefusedSetupReportsItsLink(t *testing.T) {
	const first, second = "/pot/token-for-ACCOUNT-1", "/pot/token-for-ACCOUNT-2"
	anew := []string{"mint ACCOUNT", "link refused token-for-ACCOUNT-1", "mint ACCOUNT", "link refused token-for-ACCOUNT-2"}
	twice := []string{nPlayer, nPlayer}
	for _, tc := range []struct {
		name    string
		hls     bool
		source  string
		guessed bool // the binding of the token
		status  int
		told    []string // by two setups
		players []string // that the solver hears of by them
		links   []string // what the two links end with
	}{
		{"HLS, refused", true, "web_safari", false, http.StatusForbidden, anew, twice, []string{first, second}},
		{"HLS, gone", true, "web_safari", false, http.StatusGone, anew, twice, []string{first, second}},
		{"HLS, refused without a token", true, "visionos", false, http.StatusForbidden, nil, twice, []string{"", ""}},
		{"HLS, not found", true, "web_safari", false, http.StatusNotFound, []string{"mint ACCOUNT"}, nil, []string{first, first}},
		{"DASH, refused", false, "web_safari", false, http.StatusForbidden, anew, nil, []string{first, second}},
		{"DASH, refused for the guess", false, "web_safari", true, http.StatusForbidden, anew, nil, []string{first, second}},
		{"DASH, gone", false, "web_safari", false, http.StatusGone, []string{"mint ACCOUNT"}, nil, []string{first, first}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var links []string
				serveInBubble(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, end, _ := strings.Cut(r.URL.Path, "/m")
					links = append(links, end)
					w.WriteHeader(tc.status)
				}))
				maker := &recordingMaker{numbered: true}
				pot := bgutils.NewPotProvider(maker, discardLogger{})
				solver, _ := nSolver(solvedAs, nil)
				players, blamed := playersThatHear(t)
				job, _ := vodPotJob(t)
				info := &youtube.VideoInfo{StreamStatus: youtube.StreamLive, GvsBinding: "ACCOUNT", GvsBindingKind: youtube.BindingDataSyncID, GvsBindingGuessed: tc.guessed,
					PlayerURL: fallbackPlayer, HlsManifestPlayerURL: nPlayer, ExtractedAt: time.Now().Add(-streamEndVerifyInterval)}
				setup, address := DownloadDash, "http://m.invalid/n/"+nChal+"/m"
				if tc.hls {
					setup = DownloadHls
					info.HlsManifestURL, info.HlsManifestSource = address, tc.source
				} else {
					info.DashManifestURL, info.DashManifestSource = address, tc.source
				}
				for range 2 {
					if res, err := setup(t.Context(), job, info, solver, players, pot, nil); err == nil {
						t.Fatalf("the setup = %+v, want it to fail", res)
					}
				}
				age := atOnce
				if tc.guessed {
					age = 0
				}
				maker.heard(t, "two setups", linkAges{0, age}, tc.told...)
				if !slices.Equal(links, tc.links) {
					t.Errorf("the links ended with %q, want %q: one request for each setup", links, tc.links)
				}
				if got := blamed(); !slices.Equal(got, tc.players) {
					t.Errorf("the solver has heard of %q, want %q", got, tc.players)
				}
			})
		})
	}
}
