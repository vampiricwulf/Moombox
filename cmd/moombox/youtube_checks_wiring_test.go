package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/connectivity"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
	"github.com/vampiricwulf/Moombox/internal/logger"
	"github.com/vampiricwulf/Moombox/internal/notifications/notificationtest"
	"github.com/vampiricwulf/Moombox/internal/web"
	"github.com/vampiricwulf/Moombox/internal/worker"
)

// recordsYouTube is the configuration of somebody who records a channel on YouTube.
func recordsYouTube() *config.MoomboxConfig {
	return &config.MoomboxConfig{Channels: []config.ChannelConfig{{ID: "UC0123456789012345678901"}}}
}

// wiredHelper is Moombox as far as its YouTube helper reaches, wired by startYouTubeChecks.
// The workers are processes that o starts, and the rest is what the program has, too. Only
// two things would need YouTube: the scripts of the player lie in its folder as if they had
// been fetched before, and workerTokens makes the tokens. alerts is the file with the
// alerts that an earlier run has left open.
func wiredHelper(t *testing.T, hub *web.WebSocketHub, cfg *config.MoomboxConfig, alerts string, o jshost.Options) (*runState, *notificationtest.Recorder) {
	t.Helper()
	dir := t.TempDir()
	write := func(path string, content []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile(filepath.Join("..", "..", "internal", "jsworker", "testdata", "synth_player.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{checkedMain, checkedTCL} {
		write(filepath.Join(dir, "player_cache", cipher.CacheKey(address)+".js"), script)
	}
	write(filepath.Join(dir, openAlertsFileName), []byte(alerts))

	log, err := logger.New(filepath.Join(dir, "moombox.log"), "debug", 1<<20, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(log.Close)
	log.SuppressStdout()
	db, err := database.Open(filepath.Join(dir, "moombox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	players, err := cipher.NewPlayers(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	o.Args, o.Logger = []string{wire.Arg, wire.Protocol}, log
	host, store := jshost.New(o), cipher.NewCompiledStore(dir, log)
	helper := &youtubeHelper{
		host: host, maker: workerTokens{host: host}, players: players, store: store,
		solver: cipher.NewWorkerSolver(host, players, store, log),
	}

	ctx, cancel := context.WithCancel(t.Context())
	sent := notificationtest.New()
	s := &runState{
		ctx: ctx, log: log, wsHub: hub, notifyMgr: sent, db: db, configStore: config.NewStore(cfg, ""),
		openAlerts:  loadOpenAlerts(filepath.Join(dir, openAlertsFileName), log),
		connMon:     connectivity.NewMonitor(log), // which says that Moombox is online until it is started
		dlWorker:    worker.NewDownloadWorker(nil, nil, cfg, log, nil),
		helper:      helper,
		potProvider: bgutils.NewPotProvider(helper.maker, log),
	}
	s.startYouTubeChecks()
	t.Cleanup(func() {
		cancel()
		s.stopYouTubeChecks()
		host.Close()
	})
	return s, sent
}

// workerTokens makes tokens that are good for nothing. As with the real maker, there is no
// token without a worker.
type workerTokens struct {
	youtubeTokenMaker // for what nobody asks of it here
	host              *jshost.Host
}

func (m workerTokens) Mint(ctx context.Context, binding string, _ bool) (string, error) {
	_, err := m.host.SolvePlayer(ctx, "a player that no worker has", nil, nil)
	if e, ok := errors.AsType[*wire.Error](err); ok && e.Kind == wire.KindNotLoaded { // a worker says so
		return "a token for " + binding, nil
	}
	return "", err
}

func (workerTokens) PlayerURL(context.Context) (string, error) { return checkedMain, nil }
func (m workerTokens) CanStart() bool                          { return m.host.CanStart() }

// The life of a worker is no news. A download has one started, it makes a token and answers
// an n, and it leaves when nobody needs it any more. The operator hears of that only if an
// earlier run of Moombox has told them that tokens or signatures fail.
func TestAnIdleWorkerIsSilent(t *testing.T) {
	for name, c := range map[string]struct {
		alerts string   // that the earlier run has left open
		sent   []string // the webhooks
		logged []string // above Debug
	}{
		"all was well": {`{}`, nil, []string{"[POT] mint"}},
		"both failed": {`{"sidecarDown":true,"signaturesDown":true}`,
			[]string{"YouTube Tokens Working Again", "YouTube Signatures Working Again"},
			[]string{"[POT] mint", "YouTube tokens working again", "YouTube signatures working again"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			hub := web.NewWebSocketHub(&nopLogger{})
			nextFrame := connectDashboard(t, hub)
			s, sent := wiredHelper(t, hub, recordsYouTube(), c.alerts, jshost.Options{Exe: jshost.SelfPath, Idle: 500 * time.Millisecond})

			if _, err := s.potProvider.GeneratePoTokenString(t.Context(), "a video", false); err != nil {
				t.Errorf("a token: %v", err)
			}
			if _, err := s.helper.solver.N(t.Context(), "abcdef12", "abcdefgh"); err != nil {
				t.Errorf("an n: %v", err)
			}
			for end := time.Now().Add(20 * time.Second); s.helper.host.Running(); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the worker stays, although it has nothing to do")
				}
			}

			wantTitles(t, sent, c.sent...)
			hub.Broadcast("the end", nil)
			if f := nextFrame(); f.Type != "the end" {
				t.Errorf("the dashboards were sent %q, want nothing", f.Type)
			}
			lines := slices.DeleteFunc(s.log.GetRecentLines(), func(line string) bool { return strings.Contains(line, " DEBUG ") })
			if !slices.EqualFunc(lines, c.logged, strings.Contains) {
				t.Errorf("the log has, above Debug:\n%s\nwant lines about %q", strings.Join(lines, "\n"), c.logged)
			}
		})
	}
}

// No worker can be started, because a virus scanner has the program file, for example. One
// request meets that. After it none asks for a worker, as downloads then do without
// signatures where they can. It is over within a minute all the same when the cause is
// gone, and the operator hears of both. In a rate limit they do not, because failures say
// nothing then.
func TestAnOutageEndsAlthoughNoJobAsks(t *testing.T) {
	for name, c := range map[string]struct {
		ask   func(ctx context.Context, s *runState) error
		heard bool
	}{
		"a download needs an n": {func(ctx context.Context, s *runState) error {
			_, err := s.helper.solver.N(ctx, "abcdef12", "abcdefgh")
			return err
		}, true},
		// The solver's second opinion makes such requests.
		"nobody reports it, in a rate limit": {func(ctx context.Context, s *runState) error {
			s.dlWorker.Scheduler().RestoreRateLimitHold(time.Now().Add(time.Hour))
			_, err := s.helper.host.OpenPage(ctx)
			return err
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			hub := web.NewWebSocketHub(&nopLogger{})
			nextFrame := connectDashboard(t, hub)
			realTime := time.NewTicker(10 * time.Millisecond)
			defer realTime.Stop()
			synctest.Test(t, func(t *testing.T) {
				var blocked atomic.Bool
				blocked.Store(true)
				started := make(chan struct{})
				start := sync.OnceFunc(func() { close(started) })
				exe := func() (string, error) {
					if blocked.Load() {
						return "", errors.New("Access is denied.")
					}
					start()
					return jshost.SelfPath()
				}
				s, sent := wiredHelper(t, hub, recordsYouTube(), `{}`, jshost.Options{Exe: exe, Idle: helperIdle})
				wantSent := func(titles ...string) {
					t.Helper()
					if !c.heard {
						titles = nil
					}
					wantTitles(t, sent, titles...)
				}
				solvable := func() bool { return s.helper.solver.ChallengesSolvable(checkedMain) }

				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				if err := c.ask(ctx, s); !errors.Is(err, jshost.ErrUnavailable) {
					t.Fatalf("the request ends with %v, want that no worker can be started", err)
				}
				// If a download were not reported, the check after the start would be the first that
				// is, and the operator would hear of it 15 seconds later than now.
				synctest.Sleep(2*time.Minute + 15*time.Second)
				wantSent("YouTube Helper Failing")
				if solvable() {
					t.Error("signatures count as solvable without a worker")
				}

				// Once a worker runs, the clock of the bubble stands still. So the cause goes away a
				// second before the watch checks again, or that check would never come.
				synctest.Sleep(4*time.Minute + 44*time.Second)
				blocked.Store(false)
				select {
				case <-started:
				case <-time.After(time.Minute):
					t.Fatal("nobody asks for a worker again")
				}
				for n := 0; !solvable() || c.heard && len(sent.Calls()) < 2; n++ {
					if n == 2000 {
						t.Fatal("the outage goes on, although a worker can be started")
					}
					<-realTime.C
				}
				wantSent("YouTube Helper Failing", "YouTube Helper Working Again")
			})
			if !c.heard {
				return
			}
			for _, what := range []string{"fails", "works again"} {
				if f := nextFrame(); f.Type != statusChangedFrame {
					t.Errorf("when it %s, the dashboards are sent %q, want %q", what, f.Type, statusChangedFrame)
				}
			}
		})
	}
}

// Whoever records nothing from YouTube can be where it is blocked. A check would fail there
// and end in a warning that nobody can clear or turn off. For the same reason an alert goes
// that an earlier run has left open: nothing there would ever close it. What counts is what is
// recorded, not the logins: public channels need none, and one stays when its channels have
// gone.
func TestWhoGetsTheCheckAfterTheStart(t *testing.T) {
	onYouTube, onTwitch, off := config.ChannelConfig{ID: "UC0123456789012345678901"}, config.ChannelConfig{ID: "somebody", Platform: "twitch"}, false
	switchedOff := onYouTube
	switchedOff.Enabled = &off
	for name, c := range map[string]struct {
		channels []config.ChannelConfig
		logins   []string
		jobs     map[string]database.JobStatus // by their platforms
		alerts   bool                          // an earlier run has left both open
		checked  bool                          // else these go
	}{
		"a channel on YouTube, and a login at Twitch":        {channels: []config.ChannelConfig{onYouTube}, logins: []string{"twitch"}, alerts: true, checked: true},
		"a login at YouTube, and a channel on Twitch":        {channels: []config.ChannelConfig{onTwitch}, logins: []string{"youtube", "twitch"}, alerts: true},
		"a channel on YouTube that is switched off":          {channels: []config.ChannelConfig{switchedOff}},
		"a video that waits":                                 {jobs: map[string]database.JobStatus{"youtube": database.StatusQueued}, checked: true},
		"a finished video, and a stream on Twitch that runs": {jobs: map[string]database.JobStatus{"youtube": database.StatusFinished, "twitch": database.StatusLive}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var checked atomic.Bool
				exe := func() (string, error) {
					checked.Store(true)
					return "", errors.New("no worker is needed here")
				}
				cfg := &config.MoomboxConfig{Channels: c.channels, Cookies: config.CookiesConfig{Platforms: c.logins}}
				alerts := `{}`
				if c.alerts {
					alerts = `{"sidecarDown":true,"signaturesDown":true}`
				}
				s, sent := wiredHelper(t, nil, cfg, alerts, jshost.Options{Exe: exe, Idle: helperIdle})
				for platform, status := range c.jobs { // they come after the start, and before the check
					if _, err := s.db.AddJob(&database.Job{ID: platform, VideoID: platform, URL: "https://example.invalid/" + platform, Platform: platform, Status: status}); err != nil {
						t.Fatal(err)
					}
				}
				synctest.Sleep(2 * time.Minute)
				if checked.Load() != c.checked {
					t.Errorf("tokens are checked: %v, want %v", checked.Load(), c.checked)
				}
				d, stays := s.openAlerts.snapshot(), c.alerts && c.checked
				if d.SidecarDown != stays || d.SignaturesDown != stays {
					t.Errorf("the alerts are open: %v for tokens, %v for signatures, want %v", d.SidecarDown, d.SignaturesDown, stays)
				}
				wantTitles(t, sent)
			})
		})
	}
}

// While Moombox is offline or YouTube holds it off, a check would find out nothing, and
// would only ask YouTube for more. So the one after the start waits until that is over.
func TestTheChecksWaitWhileYouTubeIsLeftAlone(t *testing.T) {
	for name, begin := range map[string]func(s *runState) (end func()){
		"offline": func(s *runState) func() {
			for i := 0; s.connMon.IsOnline() && i < 100; i++ {
				s.connMon.ReportFailure([]string{"downloads", "monitors", "chat"}[i%3])
			}
			return func() {
				for i := 0; !s.connMon.IsOnline() && i < 100; i++ {
					s.connMon.ReportSuccess([]string{"downloads", "monitors", "chat"}[i%3])
				}
			}
		},
		"a rate limit": func(s *runState) func() {
			s.dlWorker.Scheduler().RestoreRateLimitHold(time.Now().Add(time.Hour))
			return func() {} // it runs out
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var starts atomic.Int32
				exe := func() (string, error) {
					starts.Add(1)
					return "", errors.New("no worker is needed here")
				}
				s, _ := wiredHelper(t, nil, recordsYouTube(), `{}`, jshost.Options{Exe: exe, Idle: helperIdle})
				end := begin(s)
				synctest.Sleep(time.Hour - time.Second)
				if n := starts.Load(); n != 0 {
					t.Errorf("a worker was asked for %d times, want none", n)
				}
				end()
				synctest.Sleep(time.Minute)
				if starts.Load() == 0 {
					t.Error("nothing is checked when it is over")
				}
			})
		})
	}
}
