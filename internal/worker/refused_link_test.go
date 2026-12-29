package worker

import (
	"cmp"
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
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// recordingMaker is a token maker that records what it was told, in order. The tests
// about refused links put it behind a real provider: the recovery reaches the caches
// only through that (asPotProvider), never through a fake minter.
type recordingMaker struct {
	numbered bool                            // every token ends with its number among those for its binding
	trouble  func(ctx context.Context) error // if set, what a numbered mint ends with, but for a binding's first

	mu    sync.Mutex
	calls []string
}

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
	n := 0
	for _, c := range m.told() {
		if strings.HasPrefix(c, "mint "+binding) {
			n++
		}
	}
	if n > 1 && m.trouble != nil {
		return "", m.trouble(ctx)
	}
	return fmt.Sprintf("token-for-%s-%d", binding, n), nil
}
func (m *recordingMaker) LinkRefused(time.Time) { m.note("link refused") }
func (m *recordingMaker) Drop()                 { m.note("drop") }
func (m *recordingMaker) HoldsMinter() bool     { return false }
func (m *recordingMaker) CanStart() bool        { return true }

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

// askForAnotherVideo asks for the token of a recording that is not the one refused.
func askForAnotherVideo(t *testing.T, pot *bgutils.PotProvider) {
	t.Helper()
	if tok, err := pot.GeneratePoTokenString(context.Background(), "another-video", false); err != nil || tok != "token-for-another-video" {
		t.Fatalf("the other video's token = %q, %v", tok, err)
	}
}

// TestARefusedVideoLinkIsReported: the whole-file refresh answers a chunk that the
// origin refused, so it says so to the token maker, and before it asks for a token: that
// one is then made from scratch. It says so also for a stream that carries no token (the
// fallback asks for one then), because what is used up is what every token is made from.
// So no finished token is left afterwards either, not even that of another video.
//
// A link that has come to its end is refused for its age, and one whose own pre-roll ad is
// not over for that. No token is at fault, so the maker does not hear of it, and the other
// video's token stays. The link is renewed all the same, with a new token if it carries one.
//
// Mutants: the report dropped from refreshVodURL; made after the mint; made only for a
// stream that carries a token; made for a link at its end too, or for that alone; made for
// one inside its ad; a link at its end not renewed, or renewed with the token that is held.
func TestARefusedVideoLinkIsReported(t *testing.T) {
	const web, tv = "web_creator", "tv_auth"
	reported := []string{"mint another-video", "link refused", "mint datasync-0123 fresh", "mint another-video"}
	renewed := []string{"mint another-video", "mint datasync-0123 fresh"}
	for _, tc := range []struct {
		name, source string
		lives        time.Duration // the link, by its own word; 0 if it gives none
		ad           time.Duration // which the link has to wait for
		refused      time.Duration // so long after it was handed out
		want         []string
	}{
		{"long before its end", web, 6 * time.Hour, 15 * time.Second, time.Minute, reported},
		{"long before its end, without a token", tv, 6 * time.Hour, 0, time.Minute, reported},
		{"before its ad was over", web, 6 * time.Hour, 15 * time.Second, 5 * time.Second, renewed},
		{"ten minutes before its end", web, 6 * time.Hour, 0, 350 * time.Minute, renewed},
		{"after its end", web, 6 * time.Hour, 0, 7 * time.Hour, renewed},
		{"after its end, without a token", tv, 6 * time.Hour, 0, 7 * time.Hour, []string{"mint another-video"}},
		{"at once, and it does not say when it ends", web, 0, 0, time.Minute, reported},
		{"two hours on, and it does not say when it ends", web, 0, 0, 2 * time.Hour, renewed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFallbackRig(t)
			maker := &recordingMaker{}
			pot := bgutils.NewPotProvider(maker, discardLogger{})
			r.minter, r.source = pot, tc.source
			var end time.Time
			if tc.lives > 0 {
				end = r.now.Add(tc.lives)
			}
			r.start(fallbackURL("old", 0, end), r.now.Add(tc.ad), false)
			askForAnotherVideo(t, pot)

			r.now = r.now.Add(tc.refused)
			copyOf := map[string]string{web: "web", tv: "tv"}[tc.source]
			if got, _ := r.refresh(); got != fallbackURL(copyOf, 1, r.now.Add(r.freshLife)) {
				t.Errorf("the refresh gives %q, want the renewed link", got)
			}
			askForAnotherVideo(t, pot)
			if got := maker.told(); !slices.Equal(got, tc.want) {
				t.Errorf("the maker was told %q, want %q", got, tc.want)
			}
		})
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
	again := []string{"mint vodpot", "link refused", "mint vodpot"}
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
		{"neither does", tv, tv, true, nil, "", "", []string{"link refused"}, 0},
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
					return DownloadVod(context.Background(), job, info, stubCipherSolver{}, pot, nil)
				})
				synctest.Wait()
				if tc.refused {
					pot.LinkRefused()
				}
				assertWaitsExactly(t, job, r, ad+tc.late)
				if got := r.res.VideoDownloader.PoToken(); got != tc.videoToken {
					t.Errorf("the picture's token = %q, want %q", got, tc.videoToken)
				}
				if got := r.res.AudioDownloader.PoToken(); got != tc.audioTok {
					t.Errorf("the sound's token = %q, want %q", got, tc.audioTok)
				}
				if got := maker.told(); !slices.Equal(got, tc.told) {
					t.Errorf("the maker was told %q, want %q", got, tc.told)
				}
			})
		})
	}
}

// TestARoutineRenewalIsNot: a live capture renews its link before that expires. Nothing
// was refused, so the maker is told nothing but to make the new token, and no finished
// token goes. The recovery from a 403 runs the same code: it reports the refused link
// first, once, and no finished token stays.
//
// Mutants: renewGvsCredentials calling invalidate403Caches whatever recovering says (the
// first row); invalidate403Caches not reporting the link, or dropping the caches in place
// of that or besides (the second).
func TestARoutineRenewalIsNot(t *testing.T) {
	for _, tc := range []struct {
		name       string
		recovering bool
		want       []string
	}{
		{"a routine renewal", false, []string{"mint another-video", "mint vd-123 fresh"}},
		{"the recovery from a 403", true, []string{"mint another-video", "link refused", "mint vd-123 fresh", "mint another-video"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maker := &recordingMaker{}
			pot := bgutils.NewPotProvider(maker, discardLogger{})
			askForAnotherVideo(t, pot)
			job := &JobContext{Job: &database.Job{ID: "test-job", VideoID: "vid1"}, YT: youtube.NewService(nil, &discardLogger{}), Logger: discardLogger{}}
			info := &youtube.VideoInfo{Formats: []youtube.Format{{Itag: 140, URL: "https://setup.invalid/videoplayback?id=1", Source: "web_creator"}}}

			if _, tok := renewGvsCredentials(context.Background(), job, info, 140, nil, nil, pot, "vd-123", "test", tc.recovering); tok != "token-for-vd-123" {
				t.Errorf("token = %q, want the new one", tok)
			}
			askForAnotherVideo(t, pot)
			if got := maker.told(); !slices.Equal(got, tc.want) {
				t.Errorf("the maker was told %q, want %q", got, tc.want)
			}
		})
	}
}

// saying is the piece of a live link's path that says when the link ends: so long from now.
// For 0 the link says nothing.
func saying(left time.Duration) string {
	if left == 0 {
		return ""
	}
	return "/expire/" + strconv.FormatInt(time.Now().Add(left).Unix(), 10)
}

// A live link lives for about six hours, and many recordings take longer. What YouTube
// refuses at its end is the link's age, and nothing else is stale then: the player, the
// finished tokens and what they were made from are good for the next link and for all other
// jobs. So is the visitor session. With a new one the manifest-free recovery could not even
// install the new link, because the token that the download has belongs to the old session.
// And the hook for a 403 solves no n in a link that is over: the rebuild gets another one.
//
// What counts is the link that the download has now. A manifest-free one renews its link on
// the way, and a refusal of the new one is a refusal, however old the first one is. A link
// that does not say when it ends counts as refused.
//
// Mutants: any of the seven not asking whether the link is over; asking the link of the
// setup instead of the present one, or that of the other stream (the two renewed rows); the
// visitor session dropped, or an n solved, for a link that is over; the recovery bringing the
// other stream's link; no margin before the end (the first row); a link that says nothing
// taken for one that is over.
func TestALiveLinkAtItsEndTakesNothingWithIt(t *testing.T) {
	const visitor = "vd-setup"
	type capture struct {
		job     *JobContext
		solver  cipher.Solver
		players *cipher.GojaResolver
		pot     *bgutils.PotProvider
	}
	live := func(info youtube.VideoInfo) *youtube.VideoInfo {
		info.StreamStatus, info.PlaybackWaitExempt, info.PlayerURL = youtube.StreamLive, true, nPlayer
		info.GvsBinding, info.GvsBindingKind = visitor, youtube.BindingVisitorData
		return &info
	}
	kinds := map[string]func(t *testing.T, c capture, says string) (*DownloadResult, error){
		"HLS": func(t *testing.T, c capture, says string) (*DownloadResult, error) {
			srv := newManifestServer(t, strings.ReplaceAll(potTestMaster, "/id/abc", says+"/id/abc"))
			return DownloadHls(t.Context(), c.job, live(youtube.VideoInfo{HlsManifestSource: "tv_auth",
				HlsManifestURL: srv.URL + "/api/manifest/hls_variant/id/abc/n/" + nChal + "/file/index.m3u8"}), c.solver, c.players, c.pot, nil)
		},
		"DASH": func(t *testing.T, c capture, says string) (*DownloadResult, error) {
			srv := newManifestServer(t, strings.ReplaceAll(nMPD, "/id/abc.1", says+"/id/abc.1"))
			return DownloadDash(t.Context(), c.job, live(youtube.VideoInfo{DashManifestSource: "tv_auth",
				DashManifestURL: srv.URL + "/api/manifest/dash/id/abc"}), c.solver, c.players, c.pot, nil)
		},
		"manifest-free": func(t *testing.T, c capture, says string) (*DownloadResult, error) {
			info := manifestlessPotInfo("web_creator", "web_creator")
			for i := range info.Formats {
				info.Formats[i].URL = strings.Replace(info.Formats[i].URL, "/videoplayback", says+"/videoplayback", 1) + "&n=" + nChal
			}
			return DownloadManifestlessDash(t.Context(), c.job, live(*info), c.solver, c.players, c.pot, nil)
		},
	}
	// The player response that a recovery reads belongs to the visitor session that there is.
	orig := refreshVideoInfo
	t.Cleanup(func() { refreshVideoInfo = orig })
	refreshVideoInfo = func(yt *youtube.Service, _ context.Context, _ string) (*youtube.VideoInfo, error) {
		fresh := manifestlessPotInfo("web_creator", "web_creator")
		for i := range fresh.Formats {
			fresh.Formats[i].URL = strings.Replace(fresh.Formats[i].URL, "127.0.0.1:1", "fresh.invalid"+saying(6*time.Hour), 1)
		}
		fresh.GvsBinding, fresh.GvsBindingKind = cmp.Or(yt.GetVisitorData(), "vd-new"), youtube.BindingVisitorData
		return fresh, nil
	}
	for _, tc := range []struct {
		name    string
		left    time.Duration // that the links of the setup say they have
		renewed time.Duration // that the one in place of the video's says it has; 0 if there is none
		over    map[string]bool
	}{
		{"ten minutes before its end", 10 * time.Minute, 0, map[string]bool{"video": true, "audio": true}},
		{"after its end", -time.Minute, 0, map[string]bool{"video": true, "audio": true}},
		{"long before its end", 5 * time.Hour, 0, nil},
		{"it does not say when it ends", 0, 0, nil},
		{"the video's renewed, and long before the end of the new one", 10 * time.Minute, 5 * time.Hour, map[string]bool{"audio": true}},
		{"the video's renewed, and at the end of the new one", 5 * time.Hour, 10 * time.Minute, map[string]bool{"video": true}},
	} {
		for kind, setUp := range kinds {
			t.Run(kind+", "+tc.name, func(t *testing.T) {
				built := recordDownloaders(t)
				playerLogs := &captureLogger{}
				players, err := cipher.NewGojaResolver(t.TempDir(), playerLogs)
				if err != nil {
					t.Fatalf("NewGojaResolver: %v", err)
				}
				solver, solved := nSolver(solvedAs, nil)
				maker := &recordingMaker{}
				job, _ := vodPotJob(t)
				job.YT = youtube.NewService(cookies.NewCookieJar(), discardLogger{})
				res, err := setUp(t, capture{job, solver, players, bgutils.NewPotProvider(maker, discardLogger{})}, saying(tc.left))
				if err != nil {
					t.Fatalf("the setup: %v", err)
				}

				type answer struct {
					stream, by string
					to403      func() string
				}
				var answers []answer
				for i, d := range []*engine.SegmentDownloader{res.VideoDownloader, res.AudioDownloader} {
					if d == nil {
						continue
					}
					if i == 0 && tc.renewed != 0 {
						d.SetBaseURL("http://renewed.invalid" + saying(tc.renewed) + "/videoplayback/sq/1")
					}
					stream := []string{"video", "audio"}[i]
					answers = append(answers, answer{stream, "the hook", d.OnCipherFailure})
					if refresh := (*built)[i].OnCredentialRefresh; refresh != nil {
						answers = append(answers, answer{stream, "the recovery", func() string { link, _ := refresh(); return link }})
					}
				}
				if want := map[string]int{"HLS": 1, "DASH": 2, "manifest-free": 4}[kind]; len(answers) != want {
					t.Fatalf("%d answers to a 403, want %d", len(answers), want)
				}
				for _, a := range answers {
					name, over := a.stream+", "+a.by, tc.over[a.stream]
					job.YT.SetVisitorData(visitor)
					playerLogs.reset()
					solved.Store(0)
					told := len(maker.told())
					link := a.to403()

					player, _ := playerLogs.field("cipher: invalidated solver", "playerID")
					if dropped := player != nil; dropped == over {
						t.Errorf("%s: the player dropped: %v", name, dropped)
					}
					if reported := slices.Contains(maker.told()[told:], "link refused"); reported == over {
						t.Errorf("%s: the link reported as refused: %v", name, reported)
					}
					if dropped := job.YT.GetVisitorData() == ""; dropped == over {
						t.Errorf("%s: the visitor session dropped: %v", name, dropped)
					}
					itag := map[string]string{"video": "itag=299", "audio": "itag=140"}[a.stream]
					switch n := solved.Load(); {
					case a.by == "the recovery":
						if installed := strings.HasPrefix(link, "http://fresh.invalid/") && strings.Contains(link, itag); installed != over {
							t.Errorf("%s gives the link %q; want a new one for its stream, and only within the same visitor session", name, link)
						}
					case over && (link != "" || n != 0):
						t.Errorf("%s gives the link %q and solves %d n, want nothing for a link that is over", name, link, n)
					}
				}
			})
		}
	}
}

// recordLive runs the live loop over a capture of the stream that info describes, with a
// real token provider in front of maker. The stream's tokens are bound to ACCOUNT, and as
// for a members-only stream, each read of the player response takes one of its own, for
// VIDEO. begin sets up the first downloads, run runs them and whatever the loop sets up
// after them, and the stream is over once it has done so as often as runs says. The quality
// monitor always finds seen; when that is nil, there is no monitor. It returns the staging
// directory.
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
	refused int           // how many links are refused
	left    time.Duration // that the first link says it has; the others say six hours, or nothing if it is 0
	over    atomic.Bool   // the last segment was served

	mu     sync.Mutex
	links  int
	lists  int      // of the present link
	tokens []string // those in the links for playlists and segments, each once
	with   []string // the token of each link
}

const refusingYouTubeLast = 8

func newRefusingYouTube(t *testing.T, status int, body string, refused int, left time.Duration) *refusingYouTube {
	t.Helper()
	y := &refusingYouTube{status: status, body: body, refused: refused, left: left}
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
	begins := func() (says string) {
		y.links, y.lists = y.links+1, 0
		_, token, _ := strings.Cut(r.URL.Path, "/pot/")
		y.with = append(y.with, token)
		if y.left != 0 && y.links > 1 {
			return saying(6 * time.Hour)
		}
		return saying(y.left)
	}
	switch p := r.URL.Path; {
	case strings.HasPrefix(p, "/master"):
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1280x720,FRAME-RATE=30\n%s/variant%s/index.m3u8\n", origin, begins())
	case strings.HasPrefix(p, "/manifest"):
		_, _ = io.WriteString(w, strings.ReplaceAll(potTestMPD, "https://r4---sn.googlevideo.com", origin+begins()))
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
// captures here nobody else tells the maker, because the hook that does is only for a
// refused segment, and for DASH only if the answer does not name the token. The playlist
// of a quality that was taken away is no refusal: nobody is told, and the new link takes
// the finished token. Nor is the 410 past the last segment, with which the DASH stream
// ends: there it is the segment that is missing.
//
// A link that says that it ends is refused for its age. Nobody is told then either, and the
// new link takes the finished token. That is wrong if the token was refused in the last half
// hour of the link, but only once: the new link says that it has six hours, so its refusal
// is reported, and the third one gets a new token.
//
// Mutants: renewRefusedLink not called after ErrQualityLost, or after the player response is
// read; reporting nothing (the second link has the first token), or dropping the caches in
// place of that or besides (what the maker was told); called for every rebuild (the row of
// the quality); a link at its end reported, by renewRefusedLink or by a hook; the end of a
// link read off the first one for good (the last two rows are never reported).
func TestARebuildAfterARefusalGetsANewToken(t *testing.T) {
	const first, second = "token-for-ACCOUNT-1", "token-for-ACCOUNT-2"
	const atItsEnd = 10 * time.Minute
	anew := []string{"mint ACCOUNT", "link refused", "mint VIDEO", "mint ACCOUNT"}
	unchanged := []string{"mint ACCOUNT", "mint VIDEO"}
	later := []string{"mint ACCOUNT", "mint VIDEO", "link refused", "mint VIDEO", "mint ACCOUNT"}
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		hls     bool
		left    time.Duration // that the first link says it has; 0 if it says nothing
		told    []string
		refused []string // the tokens of the links that are refused
		good    string   // the token of the one after them
	}{
		{"HLS, the playlist refused", http.StatusForbidden, "", true, 0, anew, []string{first}, second},
		{"HLS, the playlist gone", http.StatusGone, "", true, 0, anew, []string{first}, second},
		{"DASH, refused for its token", http.StatusForbidden, "missing_pot", false, 0, anew, []string{first}, second},
		{"HLS, the quality taken away", http.StatusNotFound, "", true, 0, unchanged, []string{first}, first},
		{"HLS, long before the end of the link", http.StatusForbidden, "", true, 5 * time.Hour, anew, []string{first}, second},
		{"HLS, at the end of the link", http.StatusForbidden, "", true, atItsEnd, unchanged, []string{first}, first},
		{"DASH, at the end of the link", http.StatusForbidden, "", false, atItsEnd, unchanged, []string{first}, first},
		{"HLS, the token refused at the end of the link", http.StatusForbidden, "", true, atItsEnd, later, []string{first, first}, second},
		{"DASH, the token refused at the end of the link", http.StatusForbidden, "missing_pot", false, atItsEnd, later, []string{first, first}, second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yt := newRefusingYouTube(t, tc.status, tc.body, len(tc.refused), tc.left)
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
// Mutants: renewRefusedLink not called before the refresh of a stream that is still live
// (the first two rows); looking at the video alone (the second); called for a refused
// segment, or for a change that the monitor saw; not asking whether the link is over (the
// last).
func TestHowARunEndsDecidesWhetherItsLinkIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	gaveUp := errors.New("HLS playlist fetch failed after 6 consecutive errors: HTTP 403")
	anew := []string{"mint ACCOUNT", "mint VIDEO", "link refused", "mint ACCOUNT"}
	unchanged := []string{"mint ACCOUNT", "mint VIDEO"}
	for _, tc := range []struct {
		name  string
		end   error        // of the first run
		audio bool         // the sound's download was refused, not the video's
		seen  *QualityInfo // by the monitor, while the first run is on
		says  string       // the link, of its end
		told  []string
	}{
		{"the link given up", gaveUp, false, nil, "", anew},
		{"the link of the sound given up", gaveUp, true, nil, "", anew},
		{"one segment refused", &engine.SegmentRefusedError{Seq: 42}, false, nil, "", unchanged},
		{"the quality changed", engine.ErrQualityLost, false, &QualityInfo{Width: 640, Height: 360, Label: "360p"}, "", unchanged},
		{"the link given up at its end", gaveUp, false, nil, "/expire/946685400", unchanged}, // ten minutes after the bubble begins
	} {
		t.Run(tc.name, func(t *testing.T) {
			// It stops on a refusal, for real, before the bubble with its own clock begins.
			refused := engine.NewSegmentDownloader(engine.DownloaderOptions{BaseURL: srv.URL + tc.says + "/index.m3u8",
				OutputFile: filepath.Join(t.TempDir(), "video_stream"), IsHls: true, StartSeq: -1})
			refused.SetFastDelaysForTests(500)
			if err := refused.Start(t.Context()); err == nil || !refused.StoppedOnRefusal() {
				t.Fatalf("Start = %v, StoppedOnRefusal = %v; want a run that stopped on a refusal", err, refused.StoppedOnRefusal())
			}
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
				if got := maker.told(); !slices.Equal(got, tc.told) {
					t.Errorf("the maker was told %q, want %q", got, tc.told)
				}
			})
		})
	}
}

// A setup can be refused itself, when it asks for its master playlist or its manifest. It
// fails then, and whoever sets the capture up again some minutes later must not take the
// same token: if this is the only recording, nothing else would let it go for hours. So
// the setup reports the link, also one that carried no token, as every refused link is
// reported. It asks only once itself. A manifest that is gone and a playlist that does
// not exist are no refusals, and the next setup takes the finished token.
//
// Mutants: the report dropped from DownloadHls or from DownloadDash; the 410 left out for
// HLS, or counted for DASH; every failure reported; only links with a token reported.
func TestARefusedSetupReportsItsLink(t *testing.T) {
	const first, second = "/pot/token-for-ACCOUNT-1", "/pot/token-for-ACCOUNT-2"
	anew := []string{"mint ACCOUNT", "link refused", "mint ACCOUNT", "link refused"}
	for _, tc := range []struct {
		name   string
		hls    bool
		source string
		status int
		told   []string // by two setups
		links  []string // what the two links end with
	}{
		{"HLS, refused", true, "web_safari", http.StatusForbidden, anew, []string{first, second}},
		{"HLS, gone", true, "web_safari", http.StatusGone, anew, []string{first, second}},
		{"HLS, refused without a token", true, "visionos", http.StatusForbidden,
			[]string{"link refused", "link refused"}, []string{"", ""}},
		{"HLS, not found", true, "web_safari", http.StatusNotFound, []string{"mint ACCOUNT"}, []string{first, first}},
		{"DASH, refused", false, "web_safari", http.StatusForbidden, anew, []string{first, second}},
		{"DASH, gone", false, "web_safari", http.StatusGone, []string{"mint ACCOUNT"}, []string{first, first}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var links []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				links = append(links, strings.TrimPrefix(r.URL.Path, "/m"))
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			maker := &recordingMaker{numbered: true}
			pot := bgutils.NewPotProvider(maker, discardLogger{})
			job, _ := vodPotJob(t)
			info := &youtube.VideoInfo{StreamStatus: youtube.StreamLive, GvsBinding: "ACCOUNT", GvsBindingKind: youtube.BindingDataSyncID}
			setup := DownloadDash
			if tc.hls {
				setup = DownloadHls
				info.HlsManifestURL, info.HlsManifestSource = srv.URL+"/m", tc.source
			} else {
				info.DashManifestURL, info.DashManifestSource = srv.URL+"/m", tc.source
			}
			for range 2 {
				if res, err := setup(t.Context(), job, info, nil, nil, pot, nil); err == nil {
					t.Fatalf("the setup = %+v, want it to fail", res)
				}
			}
			if got := maker.told(); !slices.Equal(got, tc.told) {
				t.Errorf("the maker was told %q, want %q", got, tc.told)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(links, tc.links) {
				t.Errorf("the links ended with %q, want %q: one request for each setup", links, tc.links)
			}
		})
	}
}
