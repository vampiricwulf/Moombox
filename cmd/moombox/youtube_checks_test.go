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

	"github.com/vampiricwulf/Moombox/internal/ythelper"
)

// Two players, with the addresses at which Moombox gets them in either family.
const (
	checkedMain = "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js"
	checkedTCL  = "https://www.youtube.com/s/player/abcdef12/player_ias_tcl.vflset/en_US/base.js"
	anotherTCL  = "https://www.youtube.com/s/player/0a1b2c3d/player_ias_tcl.vflset/en_US/base.js"
)

var (
	errCheckHomepage = errors.New("YouTube's homepage could not be read: status 500")
	errCheckPlayer   = errors.New("nobody can solve this player")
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
	homepage string                      // the player that it names; "" if it cannot be read
	token    func(context.Context) error // what comes of making one; nil: it works
	fails    map[string]error            // the players that cannot be solved, by their addresses
	outage   bool                        // no worker can be started
	pause    bool
}

// inChecksTrial runs a test in which the homepage names checkedMain and everything works,
// until the test says otherwise.
func inChecksTrial(t *testing.T, test func(t *testing.T, x *checksTrial)) {
	synctest.Test(t, func(t *testing.T) {
		x := &checksTrial{begun: time.Now(), homepage: checkedMain, fails: map[string]error{}}
		x.youtubeChecks = newYouTubeChecks(checksMaker{x: x}, checksSolver{x}, checksAlerts{x}, x.isPaused, &nopLogger{})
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
	checksMaker struct {
		youtubeTokenMaker // for what the checks do not use
		x                 *checksTrial
	}
	checksSolver struct{ x *checksTrial }
	checksAlerts struct{ x *checksTrial }
)

// Mint takes a second. A check has no reason to ask for a fresh token, which would cost
// others the page that theirs come from.
func (m checksMaker) Mint(ctx context.Context, binding string, fresh bool) (string, error) {
	if m.x.note("token"); fresh {
		m.x.note("a fresh one")
	}
	m.x.mu.Lock()
	do := m.x.token
	m.x.mu.Unlock()
	if do != nil {
		if err := do(ctx); err != nil {
			return "", err
		}
	}
	return "a token for " + binding, checksSleep(ctx, time.Second)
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

func (m checksMaker) CanStart() bool {
	m.x.mu.Lock()
	defer m.x.mu.Unlock()
	return !m.x.outage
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
	if s := x.watch.Status(); s.Tokens.Reason != tokens || s.Signatures.Reason != signatures {
		t.Errorf("the reasons are %q for tokens and %q for signatures, want %q and %q",
			s.Tokens.Reason, s.Signatures.Reason, tokens, signatures)
	}
}

func TestWhichPlayerIsChecked(t *testing.T) {
	for name, c := range map[string]struct {
		key      string
		homepage string // the player that it names
		reported string // the one that a download has needed
		asked    []string
		err      error
	}{
		"the one that is named": {"0a1b2c3d-tcl", checkedMain, "",
			[]string{"0s " + anotherTCL, "2s signatures work"}, nil},
		// The page has the player at an address that Moombox does not use.
		"else the homepage's": {"", "https://www.youtube.com/s/player/abcdef12/player_es6_tcl.vflset/en_US/base.js", "0a1b2c3d",
			[]string{"0s homepage", "0s " + checkedTCL, "2s signatures work"}, nil},
		"else the last one that a download has needed": {"", "https://www.youtube.com/s/desktop/abcdef12/desktop.js", "0a1b2c3d-tcl",
			[]string{"0s homepage", "0s " + anotherTCL, "2s signatures work"}, nil},
		"else none": {"", "", "", []string{"0s homepage"}, errCheckHomepage},
	} {
		t.Run(name, func(t *testing.T) {
			inChecksTrial(t, func(t *testing.T, x *checksTrial) {
				x.set(func() { x.homepage = c.homepage })
				if c.reported != "" {
					x.solved(c.reported, errCheckPlayer)
				}
				if err := x.check(x.ctx, ythelper.Signatures, c.key); err != c.err {
					t.Errorf("the check gives %v, want %v", err, c.err)
				}
				x.want(t, "the check", c.asked...)
			})
		})
	}
}

// What downloads make goes to the watch, and what works to the alerts, too. So does what
// the watch finds out by itself.
func TestWhatDownloadsReport(t *testing.T) {
	inChecksTrial(t, func(t *testing.T, x *checksTrial) {
		x.minted(nil)
		x.solved("0a1b2c3d", nil)
		x.want(t, "what works", "0s tokens work", "0s signatures work")
		x.minted(errCheckHomepage)
		x.solved("abcdef12-tcl", errCheckPlayer)
		synctest.Sleep(time.Minute)
		x.want(t, "what has failed", "30s token", "31s tokens work", "31s "+checkedTCL, "33s signatures work")
	})
}

// An outage ends when somebody asks for a worker again. But it can begin with a request of
// which nobody reports how it went, and then no download may have a reason to ask.
func TestAnOutageThatNobodyReports(t *testing.T) {
	inChecksTrial(t, func(t *testing.T, x *checksTrial) {
		x.tellOfOutages(x.ctx)
		synctest.Sleep(time.Hour + 30*time.Second)
		x.want(t, "while all is well")
		x.set(func() {
			x.outage = true
			x.token = func(context.Context) error {
				x.set(func() { x.outage = false })
				return nil
			}
		})
		synctest.Sleep(time.Hour)
		x.want(t, "the outage", "1h1m30s token", "1h1m31s tokens work", "1h1m31s homepage",
			"1h1m31s "+checkedMain, "1h1m33s signatures work")
	})
}

func TestTheStartCheck(t *testing.T) {
	for name, test := range map[string]func(t *testing.T, x *checksTrial){
		"once, a minute after the start": func(t *testing.T, x *checksTrial) {
			synctest.Sleep(24 * time.Hour)
			x.want(t, "the first day", "1m0s token", "1m1s tokens work", "1m1s homepage",
				"1m1s "+checkedMain, "1m3s "+checkedTCL, "1m5s signatures work")
		},
		// The other one works, and the watch meets it later. That does not make it a newer player,
		// for which YouTube has given up the one that fails. An alert that an earlier run has left
		// open can be about either, so nobody is told that signatures work.
		"the first family fails": func(t *testing.T, x *checksTrial) {
			x.set(func() { x.fails[checkedMain] = errCheckPlayer })
			synctest.Sleep(3 * time.Minute)
			x.want(t, "the checks", "1m0s token", "1m1s tokens work", "1m1s homepage",
				"1m1s "+checkedMain, "1m3s "+checkedTCL, "1m35s "+checkedMain, "2m37s "+checkedMain)
			x.wantFailing(t, "", errCheckPlayer.Error())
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
		"a pause between two checks": func(t *testing.T, x *checksTrial) {
			synctest.Sleep(time.Minute + 500*time.Millisecond)
			x.set(func() { x.pause = true })
			synctest.Sleep(10 * time.Minute)
			x.want(t, "until the pause is over", "1m0s token", "1m1s tokens work")
			x.set(func() { x.pause = false })
			synctest.Sleep(20 * time.Second)
			x.want(t, "after it", "11m1s homepage", "11m1s "+checkedMain, "11m3s "+checkedTCL, "11m5s signatures work")
		},
		// What fails then says nothing, so it is asked for once more.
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
				"11m11s "+checkedMain, "11m13s "+checkedTCL, "11m15s signatures work")
		},
		// The bubble has to be empty then, so nothing may sleep on.
		"the end during a pause": func(t *testing.T, x *checksTrial) {
			x.set(func() { x.pause = true })
			synctest.Sleep(time.Hour)
			x.end()
			x.want(t, "until the end")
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
