package worker

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// playersThatHear returns players with an empty folder. heard gives the refused links that
// the solver has heard of since the last call, by the address of their player.
func playersThatHear(t *testing.T) (players *cipher.Players, heard func() []string) {
	t.Helper()
	players, err := cipher.NewPlayers(t.TempDir(), discardLogger{})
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

// A rebuild reports the player of the link that was refused, and no other. The picture and
// the sound of a capture can come from two clients, whose players are not the same. When the
// answer names the token, no player is at fault.
//
// Mutants: both reported when one was refused; the picture's link reported for the sound; the
// player reported although the token was named.
func TestARebuildReportsThePlayerOfTheRefusedLink(t *testing.T) {
	const own = "https://www.youtube.com/s/player/0fd1ce12/player_ias_tcl.vflset/en_US/base.js" // of the client that the picture comes from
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
	forItsToken := refusedDownload(t)
	job, _ := vodPotJob(t)
	players, heard := playersThatHear(t)
	o := &DownloadOrchestrator{logger: discardLogger{}, players: players}
	for _, end := range []struct {
		name         string
		video, sound *engine.SegmentDownloader
		want         []string
	}{
		{"the picture's link refused", refused, good, []string{own}},
		{"the sound's", good, refused, []string{nPlayer}},
		{"both", refused, refused, []string{own, nPlayer}},
		{"both, the picture's for its token", forItsToken, refused, []string{nPlayer}},
		{"none", good, good, nil},
		{"the picture's, and there is no sound", refused, nil, []string{own}},
	} {
		o.reportRefusedLinks(job, &DownloadResult{
			VideoDownloader: end.video, VideoLink: holdLink(mediaLink{since: time.Now(), player: own}),
			AudioDownloader: end.sound, AudioLink: holdLink(mediaLink{since: time.Now(), player: nPlayer}),
		})
		if got := heard(); !slices.Equal(got, end.want) {
			t.Errorf("%s: the solver has heard of %q, want %q", end.name, got, end.want)
		}
	}
}

// The refresh of a whole file answers a refusal. So the solver hears of the player that has
// solved something in the refused link: at first that of the client which the stream came from,
// and after a renewal that of the new response. It hears of none when nothing had to be solved,
// nor when the link has come to its end.
func TestARefusedVideoLinkReachesTheSolver(t *testing.T) {
	const first, second = "https://www.youtube.com/s/player/00000001/player_ias.vflset/en_US/base.js", "https://www.youtube.com/s/player/00000002/player_ias.vflset/en_US/base.js"
	for which, download := range []string{"the picture", "the sound"} {
		t.Run(download, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				response := func(player string) *youtube.VideoInfo {
					info := vodPotInfo("tv_auth", "tv_auth")
					info.StreamStatus, info.ExtractedAt = youtube.StreamVOD, time.Now()
					for i := range info.Formats {
						info.Formats[i].URL += fmt.Sprintf("&expire=%d", time.Now().Add(6*time.Hour).Unix())
					}
					info.Formats[which].URL += "&n=" + nChal
					info.Formats[which].PlayerURL = player
					return info
				}
				stubRefreshVideoInfo(t, func() *youtube.VideoInfo { return response(second) })
				built := recordDownloaders(t)
				solver, _ := nSolver(solvedAs, nil)
				players, heard := playersThatHear(t)
				job, _ := vodPotJob(t)
				job.YT = youtube.NewService(nil, &discardLogger{})
				if _, err := VodStrategy.Download(t.Context(), job, response(first), &StrategyDeps{Solver: solver, Players: players}); err != nil {
					t.Fatal(err)
				}
				for _, c := range []struct {
					link   string
					stream int
					after  time.Duration
					want   []string
				}{
					{"the first link", which, time.Minute, []string{first}},
					{"the one after it", which, time.Minute, []string{second}},
					{"the other stream's, which has no challenge", 1 - which, time.Minute, nil},
					{"one at its end", which, 6 * time.Hour, nil},
				} {
					time.Sleep(c.after)
					if url, _ := (*built)[c.stream].OnCredentialRefresh(); url == "" {
						t.Errorf("%s: it is not renewed", c.link)
					}
					if got := heard(); !slices.Equal(got, c.want) {
						t.Errorf("%s: the solver has heard of %q, want %q", c.link, got, c.want)
					}
				}
			})
		})
	}
}
