package worker

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// playersThatHear returns players with an empty folder. heard gives the refused links that
// the solver has heard of since the last call, by the address of their player.
func playersThatHear(t *testing.T) (players *cipher.GojaResolver, heard func() []string) {
	t.Helper()
	players, err := cipher.NewGojaResolver(t.TempDir(), discardLogger{})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var told []string
	players.OnLinkRefused(func(playerURL string) {
		mu.Lock()
		defer mu.Unlock()
		told = append(told, playerURL)
	})
	return players, func() []string {
		mu.Lock()
		defer mu.Unlock()
		defer func() { told = nil }()
		return told
	}
}

// After a refused link of a live capture or a manifest everything goes that it was made with:
// the token and what the next ones would be made from, the visitor data, and what was learned
// from the player. The player's script stays. A recovery has 10 to 45 s, and downloading and
// preparing the player again would take a good part of them each time. The solver hears of
// the link, and asks YouTube whether the script is still the current one.
//
// Mutants: the raw script dropped; the solver not told, or told after the pattern has gone;
// the pattern, the timestamp or the visitor data left; the token provider not told.
func TestARefusedLinkKeepsTheRawPlayer(t *testing.T) {
	const script = "var player = {signatureTimestamp:20001};"
	var asked atomic.Int32
	yt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.Header().Set("Last-Modified", "Mon, 23 Nov 2026 05:32:19 GMT")
		if r.Header.Get("If-Modified-Since") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = io.WriteString(w, script)
	}))
	defer yt.Close()
	playerURL := yt.URL + "/s/player/cafef00d/player_ias.vflset/en_US/base.js"
	dir := t.TempDir()
	players, err := cipher.NewGojaResolver(dir, discardLogger{})
	if err != nil {
		t.Fatal(err)
	}
	timestamp := func() {
		t.Helper()
		if got, err := players.GetSts(t.Context(), playerURL); err != nil || got != "20001" {
			t.Errorf("the timestamp is %q, %v, want 20001", got, err)
		}
	}
	timestamp()
	timestamp() // the first one came with a new script, and is not kept
	kept := filepath.Join(dir, "player_cache", cipher.CacheKey(playerURL))
	pattern := kept + ".sigspec.json"
	if err := os.WriteFile(pattern, []byte(`{"3":[2,0,1]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var heard []string
	players.OnLinkRefused(func(playerURL string) {
		heard = append(heard, playerURL)
		if !fileExists(pattern) {
			t.Error("the pattern was gone before the solver has heard of the link")
		}
	})
	maker := &recordingMaker{}
	pot := bgutils.NewPotProvider(maker, discardLogger{})
	askForAnotherVideo(t, pot)
	job, _ := vodPotJob(t)
	job.YT = youtube.NewService(cookies.NewCookieJar(), discardLogger{})
	job.YT.SetVisitorData("visitor")

	invalidate403Caches(job, playerURL, players, pot, "test")

	if raw, err := os.ReadFile(kept + ".js"); string(raw) != script {
		t.Errorf("the raw script is %q, %v, want it as it was", raw, err)
	}
	if want := []string{playerURL}; !slices.Equal(heard, want) {
		t.Errorf("the solver has heard of the players %q, want %q", heard, want)
	}
	if fileExists(pattern) {
		t.Error("the learned pattern is still there")
	}
	before := asked.Load()
	timestamp()
	if asked.Load() == before {
		t.Error("the timestamp is still the one from before")
	}
	if got := job.YT.GetVisitorData(); got != "" {
		t.Errorf("the visitor data is %q, want none", got)
	}
	askForAnotherVideo(t, pot)
	told := maker.told()
	if n := len(told) - len(slices.DeleteFunc(slices.Clone(told), func(s string) bool { return s == "mint another-video" })); n != 2 || !slices.Contains(told, "link refused") {
		t.Errorf("the token maker was told %q, want it to hear of the link and to make the other video's token again", told)
	}
}

// A rebuild reports the player of the link that was refused, and no other. The picture and
// the sound of a capture can come from two clients, whose players are not the same.
//
// Mutants: the player of the extraction taken for a link that came from another client; both
// reported when one was refused; the picture's reported for the sound.
func TestARebuildReportsThePlayerOfTheRefusedLink(t *testing.T) {
	const own = "https://www.youtube.com/s/player/0fd1ce12/player_ias_tcl.vflset/en_US/base.js" // of the client that a link came from
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer srv.Close()
	download := func() *engine.SegmentDownloader {
		return engine.NewSegmentDownloader(engine.DownloaderOptions{BaseURL: srv.URL + "/index.m3u8",
			OutputFile: filepath.Join(t.TempDir(), "video_stream"), IsHls: true, StartSeq: -1})
	}
	good, refused := download(), download()
	refused.SetFastDelaysForTests(500)
	if err := refused.Start(t.Context()); err == nil || !refused.StoppedOnRefusal() {
		t.Fatalf("Start = %v, StoppedOnRefusal = %v; want a run that stopped on a refusal", err, refused.StoppedOnRefusal())
	}
	manifestFree := manifestlessPotInfo("tv_auth", "tv_auth")
	manifestFree.PlayerURL = nPlayer
	manifestFree.Formats[0].PlayerURL = own
	dash, hls := newManifestServer(t, potTestMPD).URL+"/manifest", newManifestServer(t, potTestMaster).URL+"/master"

	for _, c := range []struct {
		name         string
		info         *youtube.VideoInfo
		hls          bool
		video, sound string
	}{
		{"HLS", &youtube.VideoInfo{PlayerURL: nPlayer, HlsManifestURL: hls, HlsManifestSource: "tv_auth", HlsManifestPlayerURL: own}, true, own, own},
		{"HLS from the extraction's client", &youtube.VideoInfo{PlayerURL: nPlayer, HlsManifestURL: hls, HlsManifestSource: "tv_auth"}, true, nPlayer, nPlayer},
		{"DASH", &youtube.VideoInfo{PlayerURL: nPlayer, DashManifestURL: dash, DashManifestSource: "tv_auth", DashManifestPlayerURL: own}, false, own, own},
		{"no manifest", manifestFree, false, own, nPlayer},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, _ := testWorkerSetup(t)
			o := w.orchestrator
			job, _ := vodPotJob(t)
			players, heard := playersThatHear(t)
			o.solver, o.players = stubCipherSolver{}, players
			c.info.StreamStatus = youtube.StreamLive
			res, err := o.refreshDownload(t.Context(), job, c.info, c.hls)
			if err != nil {
				t.Fatal(err)
			}
			for _, end := range []struct {
				name         string
				video, sound *engine.SegmentDownloader
				want         []string
			}{
				{"the picture's link refused", refused, good, []string{c.video}},
				{"the sound's", good, refused, []string{c.sound}},
				{"both", refused, refused, []string{c.video, c.sound}},
				{"none", good, good, nil},
				{"the picture's, and there is no sound", refused, nil, []string{c.video}},
			} {
				stopped := *res
				stopped.VideoDownloader, stopped.AudioDownloader = end.video, end.sound
				o.renewRefusedLink(job, &stopped)
				if got := heard(); !slices.Equal(got, end.want) {
					t.Errorf("%s: the solver has heard of %q, want %q", end.name, got, end.want)
				}
			}
		})
	}
}

// A setup whose own master playlist or manifest is refused reports the player as well: that
// address can hold an n, and then the player has had a part in it. What is only missing is
// no refusal.
//
// Mutants: the player not named by DownloadHls or DownloadDash, or the extraction's named in
// place of the manifest's; reported without a token provider only.
func TestARefusedSetupReportsItsPlayer(t *testing.T) {
	const own = "https://www.youtube.com/s/player/0fd1ce12/player_ias_tcl.vflset/en_US/base.js"
	for _, c := range []struct {
		name   string
		setup  string
		status int
		want   []string
	}{
		{"HLS, refused", "HLS", http.StatusForbidden, []string{own}},
		{"HLS, gone", "HLS", http.StatusGone, []string{own}},
		{"HLS, not found", "HLS", http.StatusNotFound, nil},
		{"DASH, refused", "DASH", http.StatusForbidden, []string{own}},
		{"DASH, gone", "DASH", http.StatusGone, nil},
	} {
		for _, pot := range []*bgutils.PotProvider{nil, bgutils.NewPotProvider(&recordingMaker{}, discardLogger{})} {
			name := c.name
			if pot == nil {
				name += ", without a token provider"
			}
			t.Run(name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(c.status) }))
				defer srv.Close()
				job, _ := vodPotJob(t)
				players, heard := playersThatHear(t)
				info := &youtube.VideoInfo{StreamStatus: youtube.StreamLive, PlayerURL: nPlayer}
				setup := DownloadDash
				if strings.HasPrefix(c.setup, "HLS") {
					setup = DownloadHls
					info.HlsManifestURL, info.HlsManifestSource, info.HlsManifestPlayerURL = srv.URL+"/m", "tv_auth", own
				} else {
					info.DashManifestURL, info.DashManifestSource, info.DashManifestPlayerURL = srv.URL+"/m", "tv_auth", own
				}
				if res, err := setup(t.Context(), job, info, nil, players, pot, nil); err == nil {
					t.Fatalf("the setup = %+v, want it to fail", res)
				}
				if got := heard(); !slices.Equal(got, c.want) {
					t.Errorf("the solver has heard of %q, want %q", got, c.want)
				}
			})
		}
	}
}
