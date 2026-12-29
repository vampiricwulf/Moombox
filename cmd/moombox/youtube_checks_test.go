package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/ythelper"
)

// Two players, each with the address at which Moombox gets it in either family.
const (
	checkedMain = "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js"
	checkedTCL  = "https://www.youtube.com/s/player/abcdef12/player_ias_tcl.vflset/en_US/base.js"
	anotherMain = "https://www.youtube.com/s/player/0a1b2c3d/player_ias.vflset/en_US/base.js"
	anotherTCL  = "https://www.youtube.com/s/player/0a1b2c3d/player_ias_tcl.vflset/en_US/base.js"
)

// noPlayerThere is an address without a player.
const noPlayerThere = "https://www.youtube.com/s/desktop/0a1b2c3d/jsbin/desktop.js"

var (
	errCheckHomepage = errors.New("YouTube's homepage could not be read: status 500")
	errCheckToken    = errors.New("no integrity token by GenerateIT: status 403")
	errCheckPlayer   = errors.New("nobody can solve this player")
	errCheckWorker   = fmt.Errorf("%w: access is denied", jshost.ErrUnavailable)
)

// checksTrial is a youtubeChecks in a synctest bubble, with all that it has around it: the
// token maker, the solver, the alerts, and what tells of a pause. It notes what they are
// asked and told, with the time since the beginning. The watch is the real one, and it runs.
type checksTrial struct {
	*youtubeChecks
	ctx   context.Context // ends with the program
	begun time.Time
	end   func() // ends the program, and returns when the watch has ended

	mu       sync.Mutex
	notes    []string
	logged   []string                    // what is above Debug
	homepage string                      // the player that it names; "" if it cannot be read
	token    func(context.Context) error // what comes of making one; nil: it works
	fails    map[string]error            // the players that cannot be solved, by their addresses
	pause    bool
}

// inChecksTrial runs a test in which the homepage names checkedMain and everything works,
// until the test says otherwise.
func inChecksTrial(t *testing.T, test func(t *testing.T, x *checksTrial)) {
	synctest.Test(t, func(t *testing.T) {
		x := &checksTrial{begun: time.Now(), homepage: checkedMain, fails: map[string]error{}}
		x.youtubeChecks = newYouTubeChecks(checksMaker{x}, checksSolver{x}, checksAlerts{x}, x.isPaused, checksLog{x})
		ctx, cancel := context.WithCancel(context.Background())
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("the watch panics: %v", r)
				}
			}()
			x.watch.Run(ctx)
		}()
		x.ctx, x.end = ctx, func() { cancel(); <-ended }
		t.Cleanup(x.end)
		test(t, x)
	})
}

type (
	checksMaker  struct{ x *checksTrial }
	checksSolver struct{ x *checksTrial }
	checksAlerts struct{ x *checksTrial }
	checksLog    struct{ x *checksTrial }
)

// Mint takes a second. A check needs some binding, whatever it is. It has no reason to ask for
// a fresh token, which would cost others the page that theirs come from.
func (m checksMaker) Mint(ctx context.Context, binding string, fresh bool) (string, error) {
	m.x.note("token")
	if binding == "" || fresh {
		m.x.note(fmt.Sprintf("for %q, fresh %v", binding, fresh))
	}
	m.x.mu.Lock()
	do := m.x.token
	m.x.mu.Unlock()
	if do != nil {
		if err := do(ctx); err != nil {
			return "", err
		}
	}
	return "a token", checksSleep(ctx, time.Second)
}

func (m checksMaker) PlayerURL(context.Context) (string, error) {
	m.x.note("homepage")
	m.x.mu.Lock()
	defer m.x.mu.Unlock()
	if m.x.homepage == "" {
		return "", errCheckHomepage
	}
	return m.x.homepage, nil
}

// Check takes two seconds.
func (s checksSolver) Check(ctx context.Context, playerURL string) error {
	s.x.note(playerURL)
	if err := checksSleep(ctx, 2*time.Second); err != nil {
		return err
	}
	s.x.mu.Lock()
	defer s.x.mu.Unlock()
	return s.x.fails[playerURL]
}

func (a checksAlerts) succeeded(c ythelper.Capability) { a.x.note(string(c) + " work") }

func (l checksLog) Debug(string, ...any)       {}
func (l checksLog) Info(msg string, _ ...any)  { l.above("info", msg) }
func (l checksLog) Warn(msg string, _ ...any)  { l.above("warn", msg) }
func (l checksLog) Error(msg string, _ ...any) { l.above("error", msg) }

func (l checksLog) above(level, msg string) {
	l.x.mu.Lock()
	defer l.x.mu.Unlock()
	l.x.logged = append(l.x.logged, level+" "+msg)
}

func checksSleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (x *checksTrial) note(what string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.notes = append(x.notes, fmt.Sprintf("%v %s", time.Since(x.begun), what))
}

// set changes what the others do from now on.
func (x *checksTrial) set(change func()) {
	x.mu.Lock()
	defer x.mu.Unlock()
	change()
}

func (x *checksTrial) isPaused() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.pause
}

// want compares what was asked and told since the last time.
func (x *checksTrial) want(t *testing.T, when string, notes ...string) {
	t.Helper()
	synctest.Wait()
	x.mu.Lock()
	defer x.mu.Unlock()
	if !slices.Equal(x.notes, notes) {
		t.Errorf("%s:\n\t%s\nwant:\n\t%s", when, strings.Join(x.notes, "\n\t"), strings.Join(notes, "\n\t"))
	}
	x.notes = nil
}

// wantFailing compares the reasons that the interfaces show, "" for what does not fail.
func (x *checksTrial) wantFailing(t *testing.T, tokens, signatures string) {
	t.Helper()
	synctest.Wait()
	if s := x.watch.Status(); s.Tokens.Reason != tokens || s.Signatures.Reason != signatures {
		t.Errorf("the reasons are %q for tokens and %q for signatures, want %q and %q",
			s.Tokens.Reason, s.Signatures.Reason, tokens, signatures)
	}
}

func TestYouTubeCheck(t *testing.T) {
	const tokens, signatures = ythelper.Tokens, ythelper.Signatures
	for name, c := range map[string]struct {
		what     ythelper.Capability
		key      string
		reported string // the player of a download before that, "" for none
		homepage string // what it names
		fails    error  // what comes of it
		asked    []string
		err      error
	}{
		"tokens":                  {what: tokens, homepage: checkedMain, asked: []string{"0s token", "1s tokens work"}},
		"tokens fail":             {what: tokens, homepage: checkedMain, fails: errCheckToken, asked: []string{"0s token"}, err: errCheckToken},
		"a player":                {what: signatures, key: "0a1b2c3d", homepage: checkedMain, asked: []string{"0s " + anotherMain, "2s signatures work"}},
		"one of the other family": {what: signatures, key: "0a1b2c3d-tcl", homepage: checkedMain, asked: []string{"0s " + anotherTCL, "2s signatures work"}},
		"a player fails":          {what: signatures, key: "abcdef12", homepage: checkedMain, fails: errCheckPlayer, asked: []string{"0s " + checkedMain}, err: errCheckPlayer},
		"nobody has named one": {what: signatures, homepage: "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/de_DE/base.js",
			asked: []string{"0s homepage", "0s " + checkedMain, "2s signatures work"}},
		"the homepage has one of the other family": {what: signatures, homepage: "https://www.youtube.com/s/player/abcdef12/player_es6_tcl.vflset/en_US/base.js",
			asked: []string{"0s homepage", "0s " + checkedTCL, "2s signatures work"}},
		"the homepage comes before the last download": {what: signatures, reported: "0a1b2c3d", homepage: checkedMain,
			asked: []string{"0s homepage", "0s " + checkedMain, "2s signatures work"}},
		"the homepage cannot be read": {what: signatures, reported: "0a1b2c3d-tcl",
			asked: []string{"0s homepage", "0s " + anotherTCL, "2s signatures work"}},
		"the homepage names something else": {what: signatures, reported: "0a1b2c3d", homepage: noPlayerThere,
			asked: []string{"0s homepage", "0s " + anotherMain, "2s signatures work"}},
		"nobody knows a player": {what: signatures, asked: []string{"0s homepage"}, err: errCheckHomepage},
	} {
		t.Run(name, func(t *testing.T) {
			inChecksTrial(t, func(t *testing.T, x *checksTrial) {
				if c.reported != "" {
					x.solved("0a1b2c3d", errCheckPlayer)
					x.solved(c.reported, context.Canceled)
				}
				x.want(t, "the reports")
				x.set(func() {
					x.homepage = c.homepage
					x.token = func(context.Context) error { return c.fails }
					x.fails[checkedMain] = c.fails
				})
				if err := x.check(x.ctx, c.what, c.key); err != c.err {
					t.Errorf("the check gives %v, want %v", err, c.err)
				}
				x.want(t, "the check", c.asked...)
			})
		})
	}
}

// The address on the homepage can be one in which nobody finds a player. If there is no
// other to ask, the operator reads why, without that address.
func TestAHomepageWithoutAPlayer(t *testing.T) {
	inChecksTrial(t, func(t *testing.T, x *checksTrial) {
		x.set(func() { x.homepage = noPlayerThere })
		err := x.check(x.ctx, ythelper.Signatures, "")
		if err == nil || !strings.Contains(err.Error(), "homepage") || strings.Contains(err.Error(), "/s/") {
			t.Errorf("the check gives %v, want an error about the homepage", err)
		}
		x.want(t, "the check", "0s homepage")
	})
}

// What downloads make goes to the watch, and what works to the alerts, too.
func TestWhatDownloadsReport(t *testing.T) {
	inChecksTrial(t, func(t *testing.T, x *checksTrial) {
		x.minted(nil)
		x.solved("0a1b2c3d", nil)
		x.want(t, "what works", "0s tokens work", "0s signatures work")

		x.minted(errCheckToken)
		x.solved("abcdef12-tcl", errCheckPlayer)
		x.set(func() {
			x.token = func(context.Context) error { return errCheckToken }
			x.fails[checkedTCL] = errCheckPlayer
		})
		synctest.Sleep(2 * time.Minute)
		x.want(t, "what fails", "30s token", "30s "+checkedTCL, "1m32s token", "1m32s "+checkedTCL)
		x.wantFailing(t, errCheckToken.Error(), errCheckPlayer.Error())

		x.minted(nil)
		x.solved("0a1b2c3d", nil) // says nothing about the player that fails
		x.wantFailing(t, "", errCheckPlayer.Error())
		x.solved("abcdef12-tcl", nil)
		x.wantFailing(t, "", "")
	})
}

// What fails in a pause is no reason for the watch to check anything.
func TestWhatDownloadsReportInAPause(t *testing.T) {
	inChecksTrial(t, func(t *testing.T, x *checksTrial) {
		x.set(func() { x.pause = true })
		x.minted(errCheckToken)
		x.solved("abcdef12", errCheckPlayer)
		x.set(func() { x.pause = false })
		synctest.Sleep(24 * time.Hour)
		x.want(t, "the checks")
	})
}

func TestTheStartCheck(t *testing.T) {
	bothFamilies := []string{
		"1m0s token", "1m1s tokens work", "1m1s homepage",
		"1m1s " + checkedMain, "1m3s signatures work",
		"1m3s " + checkedTCL, "1m5s signatures work",
	}
	for name, test := range map[string]func(t *testing.T, x *checksTrial){
		"once, a minute after the start": func(t *testing.T, x *checksTrial) {
			synctest.Sleep(time.Minute - 1)
			x.want(t, "in the first minute")
			synctest.Sleep(24 * time.Hour)
			x.want(t, "in the first day", bothFamilies...)
			x.wantFailing(t, "", "")
		},
		"not during a pause, but after it": func(t *testing.T, x *checksTrial) {
			x.set(func() { x.pause = true })
			synctest.Sleep(time.Hour + 5*time.Second)
			x.want(t, "during the pause")
			x.set(func() { x.pause = false })
			synctest.Sleep(20 * time.Second)
			x.want(t, "after it", "1h0m15s token", "1h0m16s tokens work", "1h0m16s homepage",
				"1h0m16s "+checkedMain, "1h0m18s signatures work", "1h0m18s "+checkedTCL, "1h0m20s signatures work")
		},
		"a pause between two checks": func(t *testing.T, x *checksTrial) {
			synctest.Sleep(time.Minute + 500*time.Millisecond)
			x.set(func() { x.pause = true })
			synctest.Sleep(10 * time.Minute)
			x.want(t, "until the pause is over", "1m0s token", "1m1s tokens work")
			x.set(func() { x.pause = false })
			synctest.Sleep(20 * time.Second)
			x.want(t, "after it", "11m1s homepage",
				"11m1s "+checkedMain, "11m3s signatures work", "11m3s "+checkedTCL, "11m5s signatures work")
		},
		// What fails then says nothing, so it is asked for once more, and nobody hears of
		// the failure.
		"a pause that begins during a check": func(t *testing.T, x *checksTrial) {
			x.set(func() {
				x.token = func(ctx context.Context) error {
					checksSleep(ctx, 10*time.Second)
					return errCheckHomepage
				}
			})
			synctest.Sleep(65 * time.Second)
			x.set(func() { x.pause = true })
			synctest.Sleep(10 * time.Minute)
			x.want(t, "until the pause is over", "1m0s token")
			x.set(func() { x.pause, x.token = false, nil })
			synctest.Sleep(2 * time.Minute)
			x.want(t, "after it", "11m10s token", "11m11s tokens work", "11m11s homepage",
				"11m11s "+checkedMain, "11m13s signatures work", "11m13s "+checkedTCL, "11m15s signatures work")
		},
		// Nobody hears of signatures then, because nobody knows whether they can be solved.
		"no player is known": func(t *testing.T, x *checksTrial) {
			x.set(func() {
				x.homepage = ""
				x.token = func(context.Context) error { return errCheckHomepage }
			})
			synctest.Sleep(3 * time.Minute)
			x.want(t, "the checks", "1m0s token", "1m0s homepage", "1m30s token", "2m30s token")
			x.wantFailing(t, errCheckHomepage.Error(), "")
		},
		"the player of a download": func(t *testing.T, x *checksTrial) {
			x.set(func() { x.homepage = "" })
			synctest.Sleep(10 * time.Second)
			x.solved("0a1b2c3d-tcl", nil)
			synctest.Sleep(24 * time.Hour)
			x.want(t, "the checks", "10s signatures work", "1m0s token", "1m1s tokens work", "1m1s homepage",
				"1m1s "+anotherMain, "1m3s signatures work", "1m3s "+anotherTCL, "1m5s signatures work")
		},
		// The watch asks for the very player that has failed, and the operator is told.
		"what fails": func(t *testing.T, x *checksTrial) {
			x.set(func() { x.fails[checkedTCL] = errCheckPlayer })
			synctest.Sleep(3 * time.Minute)
			x.want(t, "the checks", append(slices.Clone(bothFamilies[:6]), "1m35s "+checkedTCL, "2m37s "+checkedTCL)...)
			x.wantFailing(t, "", errCheckPlayer.Error())
		},
		// It looks like an outage, but tokens can be made.
		"a player that ends the worker": func(t *testing.T, x *checksTrial) {
			x.set(func() { x.fails[checkedTCL] = errCheckWorker })
			synctest.Sleep(3 * time.Minute)
			x.want(t, "the checks", append(slices.Clone(bothFamilies[:6]),
				"1m35s token", "1m36s tokens work", "1m36s "+checkedTCL, "2m38s "+checkedTCL)...)
			x.wantFailing(t, "", errCheckWorker.Error())
		},
		"a computer on which no worker starts": func(t *testing.T, x *checksTrial) {
			x.set(func() {
				x.token = func(context.Context) error { return errCheckWorker }
				x.fails[checkedMain], x.fails[checkedTCL] = errCheckWorker, errCheckWorker
			})
			synctest.Sleep(4 * time.Minute)
			x.wantFailing(t, errCheckWorker.Error(), errCheckWorker.Error())
		},
		// Without these the watch would ask for both after 1m20s.
		"what works, too": func(t *testing.T, x *checksTrial) {
			synctest.Sleep(50 * time.Second)
			x.minted(errCheckToken)
			x.solved("abcdef12", errCheckPlayer)
			synctest.Sleep(24 * time.Hour)
			x.want(t, "the checks", bothFamilies...)
		},
		"a panic": func(t *testing.T, x *checksTrial) {
			x.set(func() { x.token = func(context.Context) error { panic("no such page") } })
			synctest.Sleep(24 * time.Hour)
			x.want(t, "the checks", "1m0s token")
			x.mu.Lock()
			defer x.mu.Unlock()
			if len(x.logged) != 1 || !strings.HasPrefix(x.logged[0], "error ") {
				t.Errorf("logged %q, want one error", x.logged)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			inChecksTrial(t, func(t *testing.T, x *checksTrial) {
				x.checkAfterStart(x.ctx)
				test(t, x)
			})
		})
	}
}

func TestTheStartCheckEndsWithTheProgram(t *testing.T) {
	for name, c := range map[string]struct {
		paused bool
		after  time.Duration
		asked  []string
	}{
		"in the first minute":   {after: 30 * time.Second},
		"during a pause":        {after: time.Hour, paused: true},
		"while a token is made": {after: time.Minute + 500*time.Millisecond, asked: []string{"1m0s token"}},
		"between the families": {after: 63*time.Second + 500*time.Millisecond, asked: []string{
			"1m0s token", "1m1s tokens work", "1m1s homepage", "1m1s " + checkedMain, "1m3s signatures work", "1m3s " + checkedTCL}},
	} {
		t.Run(name, func(t *testing.T) {
			inChecksTrial(t, func(t *testing.T, x *checksTrial) {
				x.set(func() { x.pause = c.paused })
				x.checkAfterStart(x.ctx)
				synctest.Sleep(c.after)
				x.end()
				x.want(t, "until the end", c.asked...)
				x.set(func() { x.pause = false })
				// The bubble has to be empty when the test is over: nothing sleeps on.
			})
		})
	}
}
