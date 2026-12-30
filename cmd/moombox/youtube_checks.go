package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/potoken"
	"github.com/vampiricwulf/Moombox/internal/utils"
	"github.com/vampiricwulf/Moombox/internal/ythelper"
)

const (
	// startCheckDelay is how long after the start of Moombox both are checked.
	startCheckDelay = time.Minute

	// pausePoll is how often the check after the start looks whether a pause is over.
	pausePoll = 15 * time.Second

	// checkBinding is what the token of a check is good for. That is no video and no
	// visitor, and nobody gets the token.
	checkBinding = "a check by Moombox"
)

// What the checks need of others.
type (
	youtubeTokenMaker interface {
		Mint(ctx context.Context, binding string, fresh bool) (string, error)
		PlayerURL(ctx context.Context) (string, error) // of the player that YouTube's homepage names
	}
	youtubePlayerChecker interface {
		Check(ctx context.Context, playerURL string) error
	}
	youtubeSuccessListener interface {
		succeeded(c ythelper.Capability)
	}
)

var (
	_ youtubeTokenMaker      = (*potoken.Maker)(nil)
	_ youtubePlayerChecker   = (*cipher.WorkerSolver)(nil)
	_ youtubeSuccessListener = (*helperAlerts)(nil)
)

// youtubeChecks finds out whether YouTube tokens and signatures can be made, by making some.
// The watch has it do that when something has failed, and it does so by itself once, soon
// after the start of Moombox. The watch also hears through it how downloads fare.
type youtubeChecks struct {
	watch  *ythelper.Watch // somebody has to call its Run
	maker  youtubeTokenMaker
	solver youtubePlayerChecker
	alerts youtubeSuccessListener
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
func newYouTubeChecks(maker youtubeTokenMaker, solver youtubePlayerChecker, alerts youtubeSuccessListener, paused func() bool, logger interface {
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
func (c *youtubeChecks) checkAfterStart(ctx context.Context) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				c.logger.Error("panic in the check of the YouTube helper after the start", "panic", r)
			}
		}()
		if utils.Sleep(ctx, startCheckDelay) != nil {
			return
		}
		if c.checkOnce(ctx, ythelper.Tokens, "") {
			c.alerts.succeeded(ythelper.Tokens)
		}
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
		both := true
		for _, tcl := range []bool{false, true} {
			address := cipher.PlayerURLOfFamily(cipher.PlayerURLForID(player), tcl)
			both = c.checkOnce(ctx, ythelper.Signatures, cipher.PlayerIDFromURL(address)) && both
		}
		if both {
			c.alerts.succeeded(ythelper.Signatures)
		}
	}()
}

// checkOnce makes a check when nothing is paused, tells the watch what has come of it, and
// returns whether it works. A failure says nothing if a pause has begun meanwhile. Then it
// is made again after that.
func (c *youtubeChecks) checkOnce(ctx context.Context, what ythelper.Capability, key string) (works bool) {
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
		c.watch.Report(what, key, err)
		return err == nil
	}
	return false
}

// outwaitPause waits until nothing is paused. It returns false when ctx has ended: then, as
// in a pause, YouTube is asked for nothing.
func (c *youtubeChecks) outwaitPause(ctx context.Context) bool {
	for ctx.Err() == nil && c.paused() {
		utils.Sleep(ctx, pausePoll)
	}
	return ctx.Err() == nil
}
