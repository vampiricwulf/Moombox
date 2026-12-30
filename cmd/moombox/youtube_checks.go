package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/potoken"
	"github.com/vampiricwulf/Moombox/internal/utils"
	"github.com/vampiricwulf/Moombox/internal/ythelper"
)

const (
	// startCheckDelay is how long after the start of Moombox both are checked.
	startCheckDelay = time.Minute

	// pausePoll is how often the check after the start looks whether a pause is over.
	pausePoll = 15 * time.Second

	// outagePoll is how often tellOfOutages looks whether a worker can be started.
	outagePoll = time.Minute

	// checkBinding is what the token of a check is good for. That is no video and no
	// visitor, and nobody gets the token.
	checkBinding = "a check by Moombox"
)

// What the checks need of others.
type (
	youtubeTokenMaker interface {
		bgutils.TokenMaker                             // the PotProvider has the same one
		PlayerURL(ctx context.Context) (string, error) // of the player that YouTube's homepage names
	}
	youtubePlayerChecker interface {
		Check(ctx context.Context, playerURL string) error
	}
	youtubeAlerts interface {
		succeeded(c ythelper.Capability)
		dropEarlier() // what an earlier run has left open
	}
)

var (
	_ youtubeTokenMaker    = (*potoken.Maker)(nil)
	_ youtubePlayerChecker = (*cipher.WorkerSolver)(nil)
	_ youtubeAlerts        = (*helperAlerts)(nil)
)

// youtubeChecks finds out whether YouTube tokens and signatures can be made, by making some.
// The watch has it do that when something has failed, and it does so by itself once, soon
// after the start of Moombox. The watch also hears through it how downloads fare, and of
// outages that nobody else reports.
type youtubeChecks struct {
	watch  *ythelper.Watch // somebody has to call its Run
	maker  youtubeTokenMaker
	solver youtubePlayerChecker
	alerts youtubeAlerts
	paused func() bool
	logger interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}

	mu   sync.Mutex
	last string // the ID of the player that a download has needed last; "" if none has
}

// newYouTubeChecks returns the checks, with a watch that uses them. paused is
// ythelper.Options.Paused.
func newYouTubeChecks(maker youtubeTokenMaker, solver youtubePlayerChecker, alerts youtubeAlerts, paused func() bool, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) *youtubeChecks {
	c := &youtubeChecks{maker: maker, solver: solver, alerts: alerts, paused: paused, logger: logger}
	c.watch = ythelper.New(ythelper.Options{Check: c.check, Paused: paused, Logger: logger})
	return c
}

// minted hears how the making of a token has ended that somebody needed
// (bgutils.PotProvider.OnMint).
func (c *youtubeChecks) minted(err error) { c.hear(ythelper.Tokens, "", err) }

// solved hears how the solving of a signature or an n has ended that a download needed
// (cipher.WorkerSolver.OnResult).
func (c *youtubeChecks) solved(playerID string, err error) {
	c.mu.Lock()
	c.last = playerID
	c.mu.Unlock()
	c.hear(ythelper.Signatures, playerID, err)
}

func (c *youtubeChecks) hear(what ythelper.Capability, key string, err error) {
	if err == nil {
		c.alerts.succeeded(what)
	}
	c.watch.Report(what, key, err)
}

// check is ythelper.Options.Check, and key is what that says. It tells the alerts of what
// works, because nobody else hears of it (see try).
func (c *youtubeChecks) check(ctx context.Context, what ythelper.Capability, key string) error {
	err := c.try(ctx, what, key)
	if err == nil {
		c.alerts.succeeded(what)
	}
	return err
}

// try makes a token, or has a player solve something. The token comes from the token maker
// itself. A bgutils.PotProvider would report it to the watch, and in an outage that would
// end the alarm for signatures too, before they were checked.
func (c *youtubeChecks) try(ctx context.Context, what ythelper.Capability, key string) (err error) {
	if what == ythelper.Tokens {
		_, err = c.maker.Mint(ctx, checkBinding, false)
		return err
	}
	if key == "" {
		if key, err = c.currentPlayer(ctx); err != nil {
			return err
		}
	}
	return c.solver.Check(ctx, cipher.PlayerURLForID(key))
}

// currentPlayer returns the ID of the player to ask when nobody has named one. That is the
// player on YouTube's homepage, in the family that the page uses. If that cannot be had, it
// is the one that a download has needed last.
func (c *youtubeChecks) currentPlayer(ctx context.Context) (string, error) {
	address, err := c.maker.PlayerURL(ctx)
	if err == nil && cipher.PlayerIDOf(address) != "" {
		return cipher.PlayerIDFromURL(address), nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.last != "":
		return c.last, nil
	case err == nil:
		err = errors.New("YouTube's homepage names its player in a way that Moombox does not know")
	}
	return "", err
}

// checkAfterStart checks both once, when Moombox has run for a minute. If they do not work
// on this computer, the operator hears of it then and not when the next stream begins. And
// the current player is ready for the first download. It returns at once; the check ends
// with ctx.
//
// needed says, when the minute is over, whether anybody has a use for that. Where YouTube is
// blocked, whoever records from Twitch alone would get a warning that they can neither clear
// nor turn off. An alert that an earlier run has left open goes then as well, because nothing
// would ever close it. When YouTube comes into use later, the first job tells the watch.
func (c *youtubeChecks) checkAfterStart(ctx context.Context, needed func() bool) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				c.logger.Error("panic in the check of the YouTube helper after the start", "panic", r)
			}
		}()
		if utils.Sleep(ctx, startCheckDelay) != nil {
			return
		}
		if !needed() {
			c.logger.Debug("YouTube tokens and signatures not checked after the start, because nothing is recorded from YouTube")
			c.alerts.dropEarlier()
			return
		}
		c.hear(ythelper.Tokens, "", c.checkOnce(ctx, ythelper.Tokens, ""))
		if !c.outwaitPause(ctx) {
			return
		}
		player, err := c.currentPlayer(ctx)
		if err != nil {
			c.logger.Debug("YouTube signatures not checked after the start, because no player is known", "err", err)
			return
		}
		// Each player comes in two families, whose answers differ, and a download can need
		// either. So an alert that an earlier run has left open is over when both work.
		//
		// What fails is reported last. If the other one worked after that, the watch, which has
		// met neither before, would take it for a newer player and the failure for over.
		type failure struct {
			key string
			err error
		}
		var failed []failure
		for _, tcl := range []bool{false, true} {
			key := cipher.PlayerIDFromURL(cipher.PlayerURLOfFamily(cipher.PlayerURLForID(player), tcl))
			if err := c.checkOnce(ctx, ythelper.Signatures, key); err != nil {
				failed = append(failed, failure{key, err})
				continue
			}
			c.watch.Report(ythelper.Signatures, key, nil)
		}
		for _, f := range failed {
			c.watch.Report(ythelper.Signatures, f.key, f.err)
		}
		if len(failed) == 0 {
			c.alerts.succeeded(ythelper.Signatures)
		}
	}()
}

// checkOnce makes a check when nothing is paused, and returns what has come of it, or the
// error of ctx if that ends first. A failure says nothing if a pause has begun meanwhile.
// Then it is made again after that.
func (c *youtubeChecks) checkOnce(ctx context.Context, what ythelper.Capability, key string) error {
	for c.outwaitPause(ctx) {
		err := c.try(ctx, what, key)
		if err != nil && c.paused() {
			continue
		}
		result := "it works"
		if err != nil {
			result = err.Error()
		}
		c.logger.Debug("YouTube "+string(what)+" checked after the start", "player", key, "result", result)
		return err
	}
	return ctx.Err()
}

// outwaitPause waits until nothing is paused. It returns false when ctx has ended: then, as
// in a pause, YouTube is asked for nothing.
func (c *youtubeChecks) outwaitPause(ctx context.Context) bool {
	if ctx.Err() == nil && c.paused() {
		c.logger.Debug("the check of YouTube tokens and signatures after the start waits, because Moombox is offline or YouTube holds it off")
	}
	for ctx.Err() == nil && c.paused() {
		utils.Sleep(ctx, pausePoll)
	}
	return ctx.Err() == nil
}

// tellOfOutages looks every minute whether a worker can be started, and asks for one if not:
// an outage ends only when somebody does. Downloads may have no reason to, because until
// then they do without signatures where they can (cipher.WorkerSolver.ChallengesSolvable).
// And the checks of the watch wait while YouTube holds Moombox off, although live streams
// begin then, too. Asking for a worker asks nothing of YouTube.
//
// If there is still none, the watch hears of it here. It would not know of an outage that
// has begun with a request of which nobody reports how it went, like the solver's second
// opinion or one whose caller had no time left.
//
// It returns at once, and goes on until ctx ends.
func (c *youtubeChecks) tellOfOutages(ctx context.Context, host *jshost.Host) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				c.logger.Error("panic while looking after the YouTube helper", "panic", r)
			}
		}()
		for utils.Sleep(ctx, outagePoll) == nil {
			if host.CanStart() {
				continue
			}
			// No request is smaller. A worker answers that it has no such player, and any
			// answer ends the outage.
			if _, err := host.SolvePlayer(ctx, "none", nil, nil); errors.Is(err, jshost.ErrUnavailable) {
				c.watch.Report(ythelper.Tokens, "", err)
			}
		}
	}()
}

// recordsFromYouTube reports whether YouTube is in use: one of its channels is switched on,
// or a job of it is not over. The logins say nothing about that. Public channels need none,
// and one stays in the configuration when its channels have gone.
func (s *runState) recordsFromYouTube() bool {
	channel := false
	s.configStore.Read(func(cfg *config.MoomboxConfig) {
		channel = slices.ContainsFunc(cfg.Channels, func(ch config.ChannelConfig) bool {
			return ch.IsEnabled() && ch.GetPlatform() == "youtube"
		})
	})
	if channel {
		return true
	}
	jobs, err := s.db.GetAllJobs()
	return err != nil || slices.ContainsFunc(jobs, func(j *database.Job) bool {
		return j.Platform != "twitch" && !j.IsTerminal()
	})
}

// startYouTubeChecks has Moombox notice when it cannot make YouTube tokens or solve
// signatures any more, and when it can again. The watch hears how that goes for the
// downloads, checks by itself, and tells the open dashboards and the webhooks. The terminal
// listens to it on its own (runTUI).
//
// run calls it once, after loading the alerts that an earlier run has left open. All of it
// goes on until s.ctx ends, and stopYouTubeChecks returns when nobody is told anything any
// more.
func (s *runState) startYouTubeChecks() {
	alerts := newHelperAlerts(s.notifyMgr, s.openAlerts, s.log)
	paused := func() bool { return !s.connMon.IsOnline() || s.dlWorker.YouTubeHeld() }
	c := newYouTubeChecks(s.helper.maker, s.helper.solver, alerts, paused, s.log)
	s.youtubeChecks = c

	s.potProvider.OnMint(c.minted)
	s.helper.solver.OnResult(c.solved)
	c.watch.OnChange(func(ythelper.Status) { s.nudgeDashboardStatus() })
	c.watch.OnChange(alerts.onChange)

	ended := make(chan struct{})
	go func() {
		defer close(ended)
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("panic in the watch over the YouTube helper", "panic", r)
			}
		}()
		c.watch.Run(s.ctx)
	}()
	c.checkAfterStart(s.ctx, s.recordsFromYouTube)
	c.tellOfOutages(s.ctx, s.helper.host)
	s.stopYouTubeChecks = func() {
		<-ended
		alerts.stop()
	}
}
