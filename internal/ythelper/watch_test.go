package ythelper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// TestMain runs the package's tests through treeguard.Run, which fails the
// run when they leave a file in this directory.
func TestMain(m *testing.M) { os.Exit(treeguard.Run(m)) }

var (
	errNoAnswer = errors.New("no answer")
	errNoWorker = fmt.Errorf("%w: access is denied", jshost.ErrUnavailable)
	noWorker    = errNoWorker.Error()
)

// bothFail is the text of a status in which no worker can be started since 0s.
func bothFail(next string) string {
	return "tokens since 0s, next " + next + ": " + noWorker + "; signatures since 0s, next " + next + ": " + noWorker
}

// trial is a watch in a synctest bubble. The test decides what its checks come to,
// and all that others can see of it is noted, with the time since the beginning.
type trial struct {
	*Watch
	t     *testing.T
	begun time.Time
	end   func() // ends Run and returns when it has ended
	moved *atomic.Int64

	mu     sync.Mutex
	does   map[Capability]func(context.Context) error // what a check does; nil: it succeeds
	paused bool
	checks []string
	told   []string
	logged []string // what is above Debug
}

func newTrial(t *testing.T) *trial {
	x := &trial{t: t, begun: time.Now(), does: map[Capability]func(context.Context) error{}}
	x.Watch = New(Options{Check: x.try, Paused: x.isPaused, Logger: trialLog{x}})
	x.OnChange(func(s Status) { x.note(&x.told, x.text(s)) })
	return x
}

// run starts the watch. It ends with the test, or when the test calls end.
func (x *trial) run() *trial {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				x.t.Errorf("Run panics: %v", r)
			}
		}()
		x.Run(ctx)
	}()
	x.end = func() { cancel(); <-done }
	x.t.Cleanup(x.end)
	return x
}

func (x *trial) try(ctx context.Context, c Capability, key string) error {
	x.note(&x.checks, strings.TrimSpace(string(c)+" "+key))
	x.mu.Lock()
	do := x.does[c]
	x.mu.Unlock()
	if do == nil {
		return nil
	}
	return do(ctx)
}

// do says what a check of c does from now on.
func (x *trial) do(c Capability, f func(context.Context) error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.does[c] = f
}

// finds says what the checks of c come to from now on, and how long they take.
func (x *trial) finds(c Capability, err error, takes time.Duration) {
	x.do(c, func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(takes):
			return err
		}
	})
}

// moveClock moves the clock on the wall by d. The timers do not notice, as when a PC
// has slept, or when its clock was wrong. To be called before run for the first time.
func (x *trial) moveClock(d time.Duration) {
	if x.moved == nil {
		x.moved = new(atomic.Int64)
		clock := x.now
		x.now = func() time.Time { return clock().Add(time.Duration(x.moved.Load())) }
	}
	x.moved.Add(int64(d))
}

func (x *trial) isPaused() bool {
	x.Status()
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.paused
}

func (x *trial) pause(on bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.paused = on
}

// note adds a line to one of the lists. Like isPaused it also asks the watch
// something, which would never end if the watch called it with its lock held.
func (x *trial) note(list *[]string, text string) {
	x.Status()
	x.mu.Lock()
	defer x.mu.Unlock()
	*list = append(*list, fmt.Sprintf("%v %s", time.Since(x.begun), text))
}

// text is a status in words, with times since the beginning.
func (x *trial) text(s Status) string {
	var all []string
	for _, c := range []struct {
		name Capability
		State
	}{{Tokens, s.Tokens}, {Signatures, s.Signatures}} {
		switch {
		case c.Failing:
			all = append(all, fmt.Sprintf("%s since %v, next %v: %s",
				c.name, c.Since.Sub(x.begun), c.NextCheck.Sub(x.begun), c.Reason))
		case c.State != State{}:
			all = append(all, fmt.Sprintf("%s does not fail, but shows %+v", c.name, c.State))
		}
	}
	if all == nil {
		return "all is well"
	}
	return strings.Join(all, "; ")
}

func (x *trial) want(what string, list *[]string, lines []string) {
	x.t.Helper()
	x.mu.Lock()
	defer x.mu.Unlock()
	if !slices.Equal(*list, lines) {
		x.t.Errorf("%s:\n\t%s\nwant:\n\t%s", what, strings.Join(*list, "\n\t"), strings.Join(lines, "\n\t"))
	}
}

// wantChecks compares all checks since the beginning.
func (x *trial) wantChecks(lines ...string) {
	x.t.Helper()
	x.want("checks", &x.checks, lines)
}

// wantTold compares all that a function of OnChange has got since the beginning.
func (x *trial) wantTold(lines ...string) {
	x.t.Helper()
	x.want("OnChange", &x.told, lines)
}

func (x *trial) wantStatus(want string) {
	x.t.Helper()
	if got := x.text(x.Status()); got != want {
		x.t.Errorf("Status is %q, want %q", got, want)
	}
}

type trialLog struct{ x *trial }

func (l trialLog) line(level, msg string, args []any) {
	l.x.note(&l.x.logged, strings.TrimSpace(level+" "+msg+" "+fmt.Sprint(args...)))
}
func (l trialLog) Debug(string, ...any)          { l.x.Status() }
func (l trialLog) Info(msg string, args ...any)  { l.line("info", msg, args) }
func (l trialLog) Warn(msg string, args ...any)  { l.line("warn", msg, args) }
func (l trialLog) Error(msg string, args ...any) { l.line("error", msg, args) }

func TestThreeFailures(t *testing.T) {
	for asked, c := range map[string]struct {
		Capability
		key string
	}{"tokens": {Tokens, ""}, "signatures A": {Signatures, "A"}} {
		t.Run(asked, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(c.Capability, errors.New("the first check"), 0)
				x.Report(c.Capability, c.key, errors.New("an attempt"))
				synctest.Sleep(time.Minute)
				x.finds(c.Capability, errors.New("the second check"), 0)
				synctest.Sleep(30*time.Second - 1)
				x.wantChecks("30s " + asked)
				x.wantStatus("all is well")
				x.wantTold()
				synctest.Sleep(1)
				x.wantChecks("30s "+asked, "1m30s "+asked)
				failing := string(c.Capability) + " since 0s, next 6m30s: the second check"
				x.wantStatus(failing)
				x.wantTold("1m30s " + failing)
			})
		})
	}
}

func TestASuccessInBetween(t *testing.T) {
	for name, c := range map[string]struct {
		succeed func(x *trial)
		checks  []string
	}{
		"reported before the first check": {func(x *trial) {
			synctest.Sleep(10 * time.Second)
			x.Report(Tokens, "", nil)
		}, nil},
		"by the first check": {func(x *trial) {
			x.finds(Tokens, nil, 0)
			synctest.Sleep(30 * time.Second)
		}, []string{"30s tokens"}},
		"reported after the first check": {func(x *trial) {
			synctest.Sleep(40 * time.Second)
			x.Report(Tokens, "", nil)
		}, []string{"30s tokens"}},
		"by the second check": {func(x *trial) {
			synctest.Sleep(40 * time.Second)
			x.finds(Tokens, nil, 0)
			synctest.Sleep(50 * time.Second)
		}, []string{"30s tokens", "1m30s tokens"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Tokens, errNoAnswer, 0)
				x.Report(Tokens, "", errNoAnswer)
				c.succeed(x)
				synctest.Sleep(24*time.Hour - time.Since(x.begun))
				x.wantChecks(c.checks...)
				x.wantTold()
				x.want("log above Debug", &x.logged, nil)

				// What failed before does not count for the next time.
				x.finds(Tokens, errNoAnswer, 0)
				x.Report(Tokens, "", errNoAnswer)
				synctest.Sleep(2 * time.Minute)
				x.wantChecks(append(c.checks, "24h0m30s tokens", "24h1m30s tokens")...)
				x.wantTold("24h1m30s tokens since 24h0m0s, next 24h6m30s: no answer")
			})
		})
	}
}

// Ten formats of one video fail within a second, and that is no reason for an alarm.
// Between the checks a failure changes the reason, and nothing else.
func TestOtherFailuresInBetween(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoAnswer, 0)
		for i := range 10 {
			x.Report(Tokens, "", fmt.Errorf("format %d", i))
			synctest.Sleep(50 * time.Millisecond)
		}
		synctest.Sleep(time.Minute)
		x.Report(Tokens, "", errors.New("another video"))
		synctest.Wait()
		x.wantChecks("30s tokens")
		x.wantTold()

		synctest.Sleep(time.Minute)
		x.Report(Tokens, "", errors.New("one more"))
		x.Report(Tokens, "", errors.New("one more"))
		synctest.Sleep(5 * time.Minute)
		x.wantChecks("30s tokens", "1m30s tokens", "6m30s tokens")
		x.wantTold(
			"1m30s tokens since 0s, next 6m30s: no answer",
			"2m0.5s tokens since 0s, next 6m30s: one more",
			"6m30s tokens since 0s, next 11m30s: no answer")
	})
}

func TestWhileFailing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(3 * time.Hour)

		failing := []string{"1m30s", "6m30s", "11m30s", "16m30s", "21m30s", "26m30s", "31m30s", "36m30s",
			"41m30s", "46m30s", "51m30s", "56m30s", "1h1m30s", "1h31m30s", "2h1m30s", "2h31m30s"}
		checks, told := []string{"30s tokens"}, []string(nil)
		for i, at := range failing {
			checks = append(checks, at+" tokens")
			next := append(failing, "3h1m30s")[i+1]
			told = append(told, at+" tokens since 0s, next "+next+": no answer")
		}
		x.wantChecks(checks...)
		x.wantTold(told...)

		x.finds(Tokens, nil, 0)
		synctest.Sleep(24 * time.Hour)
		x.wantChecks(append(checks, "3h1m30s tokens")...)
		x.wantTold(append(told, "3h1m30s all is well")...)
		x.wantStatus("all is well")
	})
}

func TestWhichPlayerProvesIt(t *testing.T) {
	for name, c := range map[string]struct {
		report func(x *trial)
		proves bool
	}{
		"the player that failed": {func(x *trial) {
			x.Report(Signatures, "A", nil)
		}, true},
		"one known before": {func(x *trial) {
			x.Report(Signatures, "B", nil)
		}, false},
		"one known before, which has failed too": {func(x *trial) {
			x.Report(Signatures, "B", errNoAnswer)
			x.Report(Signatures, "B", nil)
		}, false},
		"one that came after it": {func(x *trial) {
			x.Report(Signatures, "C", nil)
		}, true},
		"one that came after it, and failed at first": {func(x *trial) {
			x.Report(Signatures, "C", errNoAnswer)
			x.Report(Signatures, "C", nil)
		}, true},
		"one known before, from a pause": {func(x *trial) {
			x.Report(Signatures, "P", nil)
		}, false},
		"one that nobody names": {func(x *trial) {
			x.Report(Signatures, "", nil)
		}, false},
	} {
		for phase, at := range map[string]time.Duration{"suspected": 10 * time.Second, "failing": 2 * time.Minute} {
			t.Run(name+", "+phase, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					x := newTrial(t).run()
					x.finds(Signatures, errNoAnswer, 0)
					x.Report(Signatures, "B", nil)
					x.pause(true)
					x.Report(Signatures, "P", nil)
					x.pause(false)
					x.Report(Signatures, "A", errNoAnswer)
					synctest.Sleep(at)
					c.report(x)
					synctest.Sleep(10*time.Minute - at)
					switch {
					case !c.proves:
						x.wantChecks("30s signatures A", "1m30s signatures A", "6m30s signatures A")
						x.wantStatus("signatures since 0s, next 11m30s: no answer")
					case phase == "suspected":
						x.wantChecks()
						x.wantTold()
					default:
						x.wantChecks("30s signatures A", "1m30s signatures A")
						x.wantStatus("all is well")
					}
				})
			})
		}
	}
}

func TestWhatDoesNotCount(t *testing.T) {
	for name, err := range map[string]error{
		"a caller that has gone":   fmt.Errorf("solving: %w", context.Canceled),
		"a caller out of time":     fmt.Errorf("solving: %w", context.DeadlineExceeded),
		"a host that is shut down": fmt.Errorf("solving: %w", jshost.ErrClosed),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.Report(Tokens, "", err)
				synctest.Sleep(24 * time.Hour)
				x.wantChecks()

				x.finds(Tokens, errNoAnswer, 0)
				x.Report(Tokens, "", errNoAnswer)
				synctest.Sleep(2 * time.Minute)
				x.Report(Tokens, "", err)
				synctest.Wait()
				x.wantStatus("tokens since 24h0m0s, next 24h6m30s: no answer")
			})
		})
	}
	t.Run("whatever comes in a pause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			x := newTrial(t).run()
			inAPause := func(c Capability, err error) {
				x.pause(true)
				x.Report(c, "", err)
				x.pause(false)
			}
			inAPause(Tokens, errNoAnswer)
			inAPause(Signatures, errNoWorker)
			synctest.Sleep(24 * time.Hour)
			x.wantChecks()

			x.finds(Tokens, errNoAnswer, 0)
			x.Report(Tokens, "", errNoAnswer)
			synctest.Sleep(2 * time.Minute)
			inAPause(Tokens, errors.New("offline"))
			inAPause(Tokens, nil)
			synctest.Wait()
			x.wantStatus("tokens since 24h0m0s, next 24h6m30s: no answer")
		})
	})
}

// The reason for an outage can be that something took too long. That is not the
// deadline of a caller.
func TestAnOutageWithADeadlineInIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.Report(Tokens, "", fmt.Errorf("%w: no hello: %w", jshost.ErrUnavailable, context.DeadlineExceeded))
		synctest.Sleep(time.Minute)
		x.wantChecks("30s tokens", "30s signatures")
	})
}

func TestChecksWaitForTheEndOfAPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(20 * time.Second)
		x.pause(true)
		synctest.Sleep(80 * time.Second)
		x.wantChecks()
		x.pause(false)
		synctest.Sleep(2 * time.Minute)
		// The first was due after 30 s. The pause has not begun the cycle anew: there
		// are two checks, as without it.
		x.wantChecks("1m45s tokens", "2m45s tokens")
		x.wantTold("2m45s tokens since 0s, next 7m45s: no answer")
	})
}

// The hour after which the checks come less often begins when the state fails. The
// hour of a rate limit before that is no part of it, whenever it begins.
func TestAPauseIsNoPartOfTheFirstHour(t *testing.T) {
	for name, c := range map[string]struct {
		pause time.Duration
		told  []string
	}{
		"before the first check": {0, []string{
			"1h1m15s tokens since 0s, next 1h6m15s: no answer",
			"1h6m15s tokens since 0s, next 1h11m15s: no answer"}},
		"between the two": {40 * time.Second, []string{
			"1h0m45s tokens since 0s, next 1h5m45s: no answer",
			"1h5m45s tokens since 0s, next 1h10m45s: no answer"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Tokens, errNoAnswer, 0)
				x.Report(Tokens, "", errNoAnswer)
				synctest.Sleep(c.pause)
				x.pause(true)
				synctest.Sleep(time.Hour)
				x.pause(false)
				synctest.Sleep(9 * time.Minute)
				x.wantTold(c.told...)
			})
		})
	}
}

// What a check finds in a pause says nothing, as with every other attempt. Both are
// made again after it, and together.
func TestAPauseThatBeginsDuringACheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoWorker, 10*time.Second)
		x.finds(Signatures, errNoWorker, 0)
		x.Report(Tokens, "", errNoWorker)
		synctest.Sleep(35 * time.Second)
		x.pause(true)
		synctest.Sleep(85 * time.Second)
		x.wantChecks("30s tokens")
		x.pause(false)
		synctest.Sleep(2 * time.Minute)
		x.wantChecks("30s tokens", "2m10s tokens", "2m20s signatures", "3m20s tokens", "3m30s signatures")
		x.wantTold("3m30s " + bothFail("8m30s"))
	})
}

// Neither works without a worker, whoever finds out, and any success shows that one
// is there again.
func TestNoWorkerMeansBoth(t *testing.T) {
	report := map[string]func(x *trial, err error){
		"tokens":     func(x *trial, err error) { x.Report(Tokens, "", err) },
		"signatures": func(x *trial, err error) { x.Report(Signatures, "B", err) },
	}
	for who, begins := range report {
		signatures := "signatures"
		if who == signatures {
			signatures = "signatures B"
		}
		for whose, ends := range report {
			t.Run("found by "+who+", ended by "+whose, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					x := newTrial(t).run()
					x.Report(Signatures, "B", nil)
					x.finds(Tokens, errNoWorker, 0)
					x.finds(Signatures, errNoWorker, 0)
					begins(x, errNoWorker)
					synctest.Sleep(2 * time.Minute)
					checks := []string{"30s tokens", "30s " + signatures, "1m30s tokens", "1m30s " + signatures}
					x.wantChecks(checks...)
					ends(x, nil)
					synctest.Sleep(24 * time.Hour)
					x.wantChecks(checks...)
					x.wantTold("1m30s "+bothFail("6m30s"), "2m0s all is well")
				})
			})
		}
	}
}

// A worker that is there again does not help against what fails for another reason.
func TestAFailureOfItsOwnOutlivesTheOutage(t *testing.T) {
	errUnsolved := errors.New("no solver answers for player A")
	t.Run("found during it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			x := newTrial(t).run()
			x.finds(Tokens, errNoWorker, 0)
			x.finds(Signatures, errNoWorker, 0)
			x.Report(Signatures, "B", errNoWorker)
			synctest.Sleep(2 * time.Minute)
			x.Report(Signatures, "A", errUnsolved)
			x.finds(Signatures, errUnsolved, 0)
			x.Report(Signatures, "B", nil)
			synctest.Sleep(5 * time.Minute)
			x.wantChecks("30s tokens", "30s signatures B", "1m30s tokens", "1m30s signatures B", "6m30s signatures A")
			x.wantTold(
				"1m30s "+bothFail("6m30s"),
				"2m0s tokens since 0s, next 6m30s: "+noWorker+"; signatures since 0s, next 6m30s: "+errUnsolved.Error(),
				"2m0s signatures since 0s, next 6m30s: "+errUnsolved.Error(),
				"6m30s signatures since 0s, next 11m30s: "+errUnsolved.Error())
			x.Report(Signatures, "A", nil)
			synctest.Wait()
			x.wantStatus("all is well")
		})
	})
	t.Run("there before it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			x := newTrial(t).run()
			x.finds(Signatures, errUnsolved, 0)
			x.Report(Signatures, "A", errUnsolved)
			synctest.Sleep(2 * time.Minute)
			x.Report(Tokens, "", errNoWorker)
			synctest.Wait()
			x.wantStatus("signatures since 0s, next 6m30s: " + noWorker)
			x.Report(Tokens, "", nil)
			synctest.Sleep(5 * time.Minute)
			// The reason is its own again, and the checks still ask for A.
			x.wantTold(
				"1m30s signatures since 0s, next 6m30s: "+errUnsolved.Error(),
				"2m0s signatures since 0s, next 6m30s: "+noWorker,
				"2m0s signatures since 0s, next 6m30s: "+errUnsolved.Error(),
				"6m30s signatures since 0s, next 11m30s: "+errUnsolved.Error())
			x.wantChecks("30s signatures A", "1m30s signatures A", "6m30s signatures A")
		})
	})
}

// Whoever is turned away while they wait behind another caller only hears that there is no
// worker. What that other one was told can be what tells the operator what to do, so it
// stays.
func TestAReasonThatSaysLess(t *testing.T) {
	errTurnedAway := jshost.ErrUnavailable
	turnedAway := errTurnedAway.Error()
	errRestart := fmt.Errorf("%w: it is another release, so Moombox has to be restarted", jshost.ErrUnavailable)
	tokens := func(err error) func(x *trial) { return func(x *trial) { x.Report(Tokens, "", err) } }
	signatures := func(err error) func(x *trial) { return func(x *trial) { x.Report(Signatures, "B", err) } }
	for name, c := range map[string]struct {
		found   error // by the checks
		reports []func(x *trial)
		// what is shown for each in the end
		tokens, signatures string
	}{
		"after one that says more": {errNoWorker,
			[]func(x *trial){tokens(errTurnedAway)}, noWorker, noWorker},
		"after it, passed on by a solver": {errNoWorker,
			[]func(x *trial){signatures(fmt.Errorf("no solver: %w", errTurnedAway))}, noWorker, noWorker},
		"before one that says more": {errTurnedAway,
			[]func(x *trial){signatures(errNoWorker)}, noWorker, noWorker},
		"with nothing better": {errTurnedAway,
			[]func(x *trial){tokens(errTurnedAway)}, turnedAway, turnedAway},
		"another reason": {errNoWorker,
			[]func(x *trial){tokens(errRestart)}, errRestart.Error(), errRestart.Error()},
		"after a failure of its own": {errNoWorker,
			[]func(x *trial){tokens(errNoAnswer), tokens(errTurnedAway)}, turnedAway, noWorker},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Tokens, c.found, 0)
				x.finds(Signatures, c.found, 0)
				x.Report(Tokens, "", c.found)
				synctest.Sleep(2 * time.Minute)
				for _, report := range c.reports {
					report(x)
				}
				x.wantStatus("tokens since 0s, next 6m30s: " + c.tokens + "; signatures since 0s, next 6m30s: " + c.signatures)

				// The next outage has reasons of its own.
				x.Report(Tokens, "", nil)
				x.finds(Tokens, errTurnedAway, 0)
				x.finds(Signatures, errTurnedAway, 0)
				x.Report(Tokens, "", errTurnedAway)
				synctest.Sleep(2 * time.Minute)
				x.wantStatus("tokens since 2m0s, next 8m30s: " + turnedAway + "; signatures since 2m0s, next 8m30s: " + turnedAway)
			})
		})
	}
}

// A player that ends every worker looks like an outage: nobody finds a worker that could
// solve it. But if a token was made just before, it is the player. Then it is like any other
// that fails: no token ends that, nor a player from before it.
func TestAPlayerThatEndsTheWorker(t *testing.T) {
	for name, proof := range map[string]string{"works again": "B", "is out of date": "C"} {
		t.Run("until it "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Tokens, nil, time.Second)
				x.finds(Signatures, errNoWorker, 0)
				x.Report(Signatures, "A", nil)
				x.Report(Signatures, "B", errNoWorker)
				synctest.Sleep(10 * time.Second)
				x.Report(Signatures, "C", jshost.ErrUnavailable) // a new one, which has asked no worker
				synctest.Sleep(70 * time.Second)
				x.wantChecks("30s tokens", "31s signatures B") // nothing is wrong with tokens
				x.Report(Tokens, "", nil)
				synctest.Sleep(50 * time.Second)
				// No token was made just before the last check of signatures. So it can be
				// the worker that is missing, and tokens are checked once more.
				x.wantChecks("30s tokens", "31s signatures B", "1m31s signatures B", "2m1s tokens")
				failing := "signatures since 0s, next 6m31s: " + noWorker
				x.wantTold("1m31s " + failing)
				x.Report(Tokens, "", nil)
				x.Report(Signatures, "A", nil)
				synctest.Wait()
				x.wantStatus(failing)
				x.Report(Signatures, proof, nil)
				synctest.Wait()
				x.wantStatus("all is well")
			})
		})
	}
}

// While no worker can be started, the checks ask for the player that can be to blame. That
// is none whose solve was only turned away, because it has asked no worker.
func TestWhomTheChecksOfAnOutageAskFor(t *testing.T) {
	tokens := func(err error) func(x *trial) { return func(x *trial) { x.Report(Tokens, "", err) } }
	signatures := func(key string, err error) func(x *trial) {
		return func(x *trial) { x.Report(Signatures, key, err) }
	}
	for name, c := range map[string]struct {
		reports []func(x *trial)
		asked   string
	}{
		"the player that found it":        {[]func(x *trial){signatures("B", errNoWorker)}, "signatures B"},
		"the first of two":                {[]func(x *trial){signatures("B", errNoWorker), signatures("A", errNoWorker)}, "signatures B"},
		"not one that was turned away":    {[]func(x *trial){signatures("A", jshost.ErrUnavailable), signatures("B", errNoWorker)}, "signatures B"},
		"any, if all were turned away":    {[]func(x *trial){signatures("A", jshost.ErrUnavailable)}, "signatures"},
		"any, if only tokens found it":    {[]func(x *trial){tokens(errNoWorker)}, "signatures"},
		"a player that comes after them":  {[]func(x *trial){tokens(errNoWorker), signatures("B", errNoWorker)}, "signatures B"},
		"one that fails by itself first":  {[]func(x *trial){signatures("B", errNoWorker), signatures("A", errNoAnswer)}, "signatures A"},
		"before a failure without a name": {[]func(x *trial){signatures("", errNoAnswer), signatures("B", errNoWorker)}, "signatures B"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Tokens, errNoWorker, 0)
				for _, report := range c.reports {
					report(x)
				}
				synctest.Sleep(time.Minute)
				x.wantChecks("30s tokens", "30s "+c.asked)
			})
		})
	}
}

// When only tokens have found that there is no worker, the check chooses the player, and
// nobody can say which one fails. It can be any, so the next one that works ends the failure.
func TestAFailureThatNamesNoPlayer(t *testing.T) {
	for name, begin := range map[string]func(x *trial){
		"found by the check": func(x *trial) { x.Report(Tokens, "", errNoWorker) },
		"reported":           func(x *trial) { x.Report(Signatures, "", errNoAnswer) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Signatures, errNoAnswer, 0)
				x.Report(Signatures, "B", nil)
				begin(x)
				for range 100 { // more than an hour in which signatures work
					synctest.Sleep(40 * time.Second)
					x.Report(Signatures, "B", nil)
				}
				synctest.Wait()
				x.wantTold()

				begin(x)
				synctest.Sleep(5 * time.Minute)
				x.Report(Tokens, "", nil) // says nothing about signatures
				synctest.Wait()
				x.wantStatus("signatures since 1h6m40s, next 1h13m10s: no answer")
				x.Report(Signatures, "B", nil)
				synctest.Wait()
				x.wantStatus("all is well")
			})
		})
	}
}

// Once a player is named, the checks ask for that one, and only that one ends it.
func TestANamedFailureTakesThePlaceOfAnUnnamedOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Signatures, errNoAnswer, 0)
		x.Report(Signatures, "B", nil)
		x.Report(Signatures, "", errNoAnswer)
		synctest.Sleep(2 * time.Minute)
		x.Report(Signatures, "A", errNoAnswer)
		x.Report(Signatures, "B", nil)
		synctest.Sleep(5 * time.Minute)
		x.wantChecks("30s signatures", "1m30s signatures", "6m30s signatures A")
		x.wantStatus("signatures since 0s, next 11m30s: no answer")
		x.Report(Signatures, "A", nil)
		synctest.Wait()
		x.wantStatus("all is well")
	})
}

// YouTube takes players back, too. Then nobody asks any more for the one that fails,
// except for the checks, and it is no reason to warn.
func TestAPlayerThatNobodyAsksForAnyMore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Signatures, errNoAnswer, 0)
		x.Report(Signatures, "B", nil)
		x.Report(Signatures, "A", errNoAnswer)
		// worksUntil lets an hour pass at a time, with a success of B after each.
		worksUntil := func(end time.Duration) {
			for time.Since(x.begun) < end {
				synctest.Sleep(time.Hour)
				x.Report(Signatures, "B", nil)
			}
			synctest.Wait()
		}
		worksUntil(20 * time.Hour)
		x.Report(Signatures, "A", context.Canceled) // somebody has asked for it, though
		worksUntil(43 * time.Hour)
		if !x.Status().Signatures.Failing {
			t.Error("signatures do not fail any more 23 hours after somebody has asked for the player")
		}
		worksUntil(44 * time.Hour)
		x.wantStatus("all is well")
	})
}

// A check that works shows that there is a worker. But it has asked for another
// player than the one that has failed in the meantime.
func TestACheckThatWorksAndEndsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Signatures, nil, 10*time.Second)
		x.Report(Tokens, "", errNoWorker)
		synctest.Sleep(35 * time.Second)
		x.Report(Signatures, "A", errNoAnswer)
		synctest.Sleep(10 * time.Second)
		x.finds(Signatures, errNoAnswer, 0)
		synctest.Sleep(2 * time.Minute)
		x.wantChecks("30s tokens", "30s signatures", "1m10s signatures A", "2m10s signatures A")
		x.wantTold("2m10s signatures since 0s, next 7m10s: no answer")
	})
}

// When both are due, what others see changes once, after both have been asked.
func TestBothChecksAreOneChange(t *testing.T) {
	errUnsolved := errors.New("no solver answers")
	for name, c := range map[string]struct {
		tokens, signatures error
		want               string
	}{
		"both work":                       {nil, nil, "all is well"},
		"signatures have their own fault": {nil, errUnsolved, "signatures since 0s, next 13m0s: no solver answers"},
		"signatures find no worker":       {nil, errNoWorker, "signatures since 0s, next 13m0s: " + noWorker},
		"tokens have their own fault":     {errNoAnswer, nil, "tokens since 0s, next 13m0s: no answer"},
		"tokens still found no worker":    {errNoWorker, nil, "all is well"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Tokens, errNoWorker, 10*time.Second)
				x.finds(Signatures, errNoWorker, 20*time.Second)
				x.Report(Tokens, "", errNoWorker)
				synctest.Sleep(3 * time.Minute)
				x.finds(Tokens, c.tokens, 10*time.Second)
				x.finds(Signatures, c.signatures, 20*time.Second)
				synctest.Sleep(5*time.Minute + 10*time.Second)
				x.wantChecks("30s tokens", "40s signatures", "2m0s tokens", "2m10s signatures", "7m30s tokens", "7m40s signatures")
				x.wantTold("2m30s "+bothFail("7m30s"), "8m0s "+c.want)
			})
		})
	}
}

func TestTheTwoAreSeparate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		errGone := fmt.Errorf("%w: exit code 2", jshost.ErrGone) // it was there
		x.finds(Tokens, errGone, 0)
		x.finds(Signatures, errNoAnswer, 0)
		x.Report(Tokens, "", errGone)
		x.Report(Signatures, "A", nil)
		synctest.Sleep(2 * time.Minute)
		x.wantChecks("30s tokens", "1m30s tokens")
		x.Report(Signatures, "A", errNoAnswer)
		synctest.Sleep(2 * time.Minute)
		x.Report(Tokens, "", nil)
		synctest.Sleep(time.Minute)
		x.Report(Signatures, "A", nil)
		synctest.Wait()
		const tokens = "tokens since 0s, next 6m30s: the script worker ended: exit code 2"
		const signatures = "signatures since 2m0s, next 8m30s: no answer"
		x.wantTold("1m30s "+tokens, "3m30s "+tokens+"; "+signatures, "4m0s "+signatures, "5m0s all is well")
	})
}

// What a check needs time for must not look like the end of its caller's time: the
// watch is the caller, and it has not gone.
func TestATimeoutInsideACheckIsAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, fmt.Errorf("the homepage: %w", context.DeadlineExceeded), 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(2 * time.Minute)
		x.wantTold("1m30s tokens since 0s, next 6m30s: the homepage: context deadline exceeded")
	})
}

func TestACheckThatDoesNotEnd(t *testing.T) {
	const failing = "11m30s tokens since 0s, next 16m30s: the check did not end within 5 minutes"
	t.Run("at its deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			x := newTrial(t).run()
			x.do(Tokens, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
			x.Report(Tokens, "", errNoAnswer)
			synctest.Sleep(12 * time.Minute)
			x.wantChecks("30s tokens", "6m30s tokens")
			x.wantTold(failing)
		})
	})
	// The state fails all the same, but there is never a second check beside it.
	t.Run("nor at its deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			x := newTrial(t).run()
			release := make(chan struct{})
			x.do(Tokens, func(context.Context) error { <-release; return nil })
			x.Report(Tokens, "", errNoAnswer)
			synctest.Sleep(12 * time.Minute)
			x.wantChecks("30s tokens")
			x.wantTold(failing)
			close(release)
			synctest.Sleep(4 * time.Minute)
			x.wantTold(failing) // it came too late to count
			synctest.Sleep(time.Minute)
			x.wantChecks("30s tokens", "16m30s tokens")
			x.wantTold(failing, "16m30s all is well")
		})
	})
}

// While a check of tokens hangs, signatures cannot be asked. That is no failure of
// theirs, and they are asked as soon as they can be.
func TestACheckThatHangsSaysNothingAboutTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		release := make(chan struct{})
		x.do(Tokens, func(context.Context) error { <-release; return nil })
		x.finds(Signatures, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		x.Report(Signatures, "A", errNoAnswer)
		synctest.Sleep(20 * time.Minute)
		x.wantChecks("30s tokens")
		close(release)
		synctest.Sleep(2 * time.Minute)
		x.wantChecks("30s tokens", "20m0s tokens", "20m0s signatures A", "21m0s signatures A")
		x.wantTold(
			"11m45s tokens since 0s, next 16m45s: the check did not end within 5 minutes",
			"20m0s all is well",
			"21m0s signatures since 0s, next 26m0s: no answer")
	})
}

func TestACheckThatPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.do(Tokens, func(context.Context) error { panic("no such page") })
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(2 * time.Minute)
		x.wantChecks("30s tokens", "1m30s tokens")
		x.wantTold("1m30s tokens since 0s, next 6m30s: the check panicked: no such page")
	})
}

// It says nothing, so the check is made again, but not at once and for ever.
func TestAHostThatIsShutDownDuringTheChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, jshost.ErrClosed, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(80 * time.Second)
		x.wantChecks("30s tokens", "45s tokens", "1m0s tokens", "1m15s tokens")
		x.wantTold()
	})
}

// Three in a row are a failure and two checks that come after it.
func TestACheckThatBeganBeforeTheFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoAnswer, time.Minute)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(40 * time.Second) // the check runs until 1m30s
		x.Report(Tokens, "", nil)
		x.finds(Tokens, errNoAnswer, 0)
		synctest.Sleep(10 * time.Second)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(2 * time.Minute)
		x.wantChecks("30s tokens", "1m30s tokens", "2m30s tokens")
		x.wantTold("2m30s tokens since 50s, next 7m30s: no answer")
	})
}

// The second of two checks asks what there is to ask when its turn comes.
func TestAReportBetweenTwoChecks(t *testing.T) {
	for name, c := range map[string]struct {
		report func(x *trial)
		checks []string
	}{
		"nothing is wrong any more": {func(x *trial) { x.Report(Tokens, "", nil) }, []string{"30s tokens"}},
		"a player has failed": {func(x *trial) { x.Report(Signatures, "A", errNoAnswer) },
			[]string{"30s tokens", "40s signatures A"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Tokens, nil, 10*time.Second)
				x.Report(Tokens, "", errNoWorker)
				synctest.Sleep(35 * time.Second)
				c.report(x)
				synctest.Sleep(24 * time.Hour)
				x.wantChecks(c.checks...)
			})
		})
	}
}

func TestRunEndsInTheMiddleOfACheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		release := make(chan struct{})
		defer close(release)
		x.do(Tokens, func(context.Context) error { <-release; return nil })
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(time.Minute)
		x.wantChecks("30s tokens")
		x.end()
		if took := time.Since(x.begun) - time.Minute; took != 0 {
			t.Errorf("Run returned %v after the end of its context", took)
		}
	})
}

// What the end of Run does to a check is not a failure of it.
func TestTheEndOfRunIsNoFailure(t *testing.T) {
	for range 20 { // it would be up to chance
		synctest.Test(t, func(t *testing.T) {
			x := newTrial(t).run()
			x.finds(Tokens, errNoWorker, 0)
			x.finds(Signatures, errNoWorker, 0)
			x.Report(Tokens, "", errNoWorker)
			synctest.Sleep(2 * time.Minute)
			x.finds(Tokens, nil, time.Hour)
			synctest.Sleep(5 * time.Minute)
			// This holds up Run, which then finds both at once: that its context has
			// ended, and the check that has failed because of it.
			x.OnChange(func(Status) { time.Sleep(time.Second) })
			x.Report(Tokens, "", errNoAnswer)
			synctest.Wait()
			x.end()
			x.wantChecks("30s tokens", "30s signatures", "1m30s tokens", "1m30s signatures", "6m30s tokens")
			x.wantTold("1m30s "+bothFail("6m30s"),
				"7m0s tokens since 0s, next 6m30s: no answer; signatures since 0s, next 6m30s: "+noWorker)
		})
	}
}

func TestReportsBeforeAndAfterRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t)
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		time.Sleep(10 * time.Second)
		x.run()
		synctest.Sleep(2 * time.Minute)
		x.wantChecks("30s tokens", "1m30s tokens")
		const failing = "tokens since 0s, next 6m30s: no answer"
		x.wantTold("1m30s " + failing)
		x.end()
		// Nobody is there to tell of a change, so there is none.
		x.Report(Tokens, "", nil)
		synctest.Wait()
		x.wantStatus(failing)
		x.wantTold("1m30s " + failing)
	})
}

// A busy Moombox reports many successes, and there is nothing to do about them.
func TestSuccessesDoNotWakeRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t) // Run would take what is in news
		x.Report(Tokens, "", nil)
		x.Report(Signatures, "A", nil)
		if len(x.news) != 0 {
			t.Error("a success wakes Run although all is well")
		}
		x.Report(Tokens, "", errNoAnswer)
		if len(x.news) != 1 {
			t.Error("a first failure does not wake Run")
		}
	})
}

// What has changed is told, also when Run is about to end.
func TestTheLastChangeIsTold(t *testing.T) {
	for range 20 { // the change and the end of the context race
		synctest.Test(t, func(t *testing.T) {
			x := newTrial(t).run()
			x.finds(Tokens, errNoAnswer, 0)
			x.Report(Tokens, "", errNoAnswer)
			synctest.Sleep(2 * time.Minute)
			x.Report(Tokens, "", nil)
			x.end()
			x.wantTold("1m30s tokens since 0s, next 6m30s: no answer", "2m0s all is well")
		})
	}
}

// Every function gets every change, in order, with the status that it led to, and
// one call at a time. However slow one is, reporting goes on.
func TestSlowFunctions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		var running atomic.Int32
		var first, second []string
		for _, list := range []*[]string{&first, &second} {
			x.OnChange(func(s Status) {
				if running.Add(1) > 1 {
					t.Error("two functions run at once")
				}
				time.Sleep(time.Second)
				running.Add(-1)
				x.note(list, x.text(s))
			})
		}
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(90*time.Second + time.Millisecond)
		for _, err := range []error{errors.New("one"), errors.New("two"), nil} {
			x.Report(Tokens, "", err)
		}
		if took := time.Since(x.begun) - 90*time.Second; took != time.Millisecond {
			t.Errorf("Report has waited, until %v", took)
		}
		x.wantStatus("all is well")
		synctest.Sleep(time.Minute)
		x.want("the first function", &first, []string{
			"1m31s tokens since 0s, next 6m30s: no answer",
			"1m33s tokens since 0s, next 6m30s: one",
			"1m35s tokens since 0s, next 6m30s: two",
			"1m37s all is well"})
		x.want("the second function", &second, []string{
			"1m32s tokens since 0s, next 6m30s: no answer",
			"1m34s tokens since 0s, next 6m30s: one",
			"1m36s tokens since 0s, next 6m30s: two",
			"1m38s all is well"})
	})
}

// A change is told while a check still runs.
func TestAChangeDuringACheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(2 * time.Minute)
		x.finds(Tokens, nil, time.Minute)
		synctest.Sleep(5 * time.Minute) // the check runs from 6m30s to 7m30s
		x.Report(Tokens, "", nil)
		synctest.Wait()
		x.wantTold("1m30s tokens since 0s, next 6m30s: no answer", "7m0s all is well")
	})
}

func TestAFunctionCallsTheWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		var once, never, last, later []string
		var remove, removeOther func()
		remove = x.OnChange(func(s Status) {
			x.note(&once, x.text(s))
			remove()
			removeOther()
			if x.Status() != s {
				t.Error("Status is not what the function got")
			}
			x.OnChange(func(s Status) { x.note(&later, x.text(s)) })
			x.Report(Tokens, "", nil)
		})
		removeOther = x.OnChange(func(s Status) { x.note(&never, x.text(s)) })
		x.OnChange(func(s Status) { x.note(&last, x.text(s)) })
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(2 * time.Minute)
		remove() // it is gone already
		const failing = "1m30s tokens since 0s, next 6m30s: no answer"
		x.wantTold(failing, "1m30s all is well")
		x.want("the function that removes itself", &once, []string{failing})
		x.want("the one that it removes", &never, nil)
		x.want("the one after both", &last, []string{failing, "1m30s all is well"})
		x.want("the one that it adds", &later, []string{"1m30s all is well"})
	})
}

func TestAFunctionThatPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t)
		x.OnChange(func(Status) { panic("no") })
		var after []string
		x.OnChange(func(s Status) { x.note(&after, x.text(s)) })
		x.run()
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(2 * time.Minute)
		x.Report(Tokens, "", nil)
		synctest.Wait()
		x.want("the function after it", &after, []string{"1m30s tokens since 0s, next 6m30s: no answer", "2m0s all is well"})
	})
}

func TestTheLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoWorker, 0)
		x.finds(Signatures, errNoWorker, 0)
		x.Report(Tokens, "", errNoWorker)
		synctest.Sleep(10 * time.Minute) // three checks have failed
		x.Report(Tokens, "", nil)
		synctest.Wait()
		x.mu.Lock()
		defer x.mu.Unlock()
		if len(x.logged) != 4 {
			t.Fatalf("the log has\n\t%s\nwant a line for each state that begins or ends", strings.Join(x.logged, "\n\t"))
		}
		for i, want := range [][]string{
			{"1m30s warn", "tokens", noWorker}, {"1m30s warn", "signatures", noWorker},
			{"10m0s info", "tokens"}, {"10m0s info", "signatures"},
		} {
			for _, part := range want {
				if !strings.Contains(x.logged[i], part) {
					t.Errorf("line %d is %q, want %q in it", i, x.logged[i], part)
				}
			}
		}
	})
}

func TestTheReasonIsShort(t *testing.T) {
	long := strings.Repeat("ü", 400)
	for text, want := range map[string]string{
		"panic: no\ngoroutine 1 [running]:": "panic: no",
		"on Windows\r\nmore":                "on Windows",
		"\nafter an empty line":             "after an empty line",
		long:                                long[:2*300],
	} {
		synctest.Test(t, func(t *testing.T) {
			x := newTrial(t).run()
			x.finds(Tokens, errors.New(text), 0)
			x.Report(Tokens, "", errNoAnswer)
			synctest.Sleep(2 * time.Minute)
			x.wantStatus("tokens since 0s, next 6m30s: " + want)
		})
	}
}

func TestOnlySoManyPlayers(t *testing.T) {
	player := func(i int) string { return fmt.Sprintf("player %d", i) }
	// known is a trial that has heard of the players 1 to 64, in this order.
	known := func(t *testing.T) *trial {
		x := newTrial(t).run()
		x.finds(Signatures, errNoAnswer, 0)
		for i := range 64 {
			x.Report(Signatures, player(i+1), nil)
		}
		return x
	}
	// One that is known proves nothing, and the checks go on. One that is forgotten
	// looks like one that came after the failure.
	wantKnown := func(x *trial, name string, want bool) {
		x.t.Helper()
		x.Report(Signatures, name, nil)
		x.mu.Lock()
		before := len(x.checks)
		x.mu.Unlock()
		synctest.Sleep(time.Minute)
		x.mu.Lock()
		defer x.mu.Unlock()
		if got := len(x.checks) > before; got != want {
			x.t.Errorf("%s is known: %v, want %v", name, got, want)
		}
	}
	for name, test := range map[string]func(x *trial){
		"the 65th pushes out the first": func(x *trial) {
			x.Report(Signatures, "A", errNoAnswer)
			wantKnown(x, player(1), false)
		},
		"but not the second": func(x *trial) {
			x.Report(Signatures, "A", errNoAnswer)
			wantKnown(x, player(2), true)
		},
		"nor the first if it was asked again": func(x *trial) {
			x.Report(Signatures, player(1), nil)
			x.Report(Signatures, "A", errNoAnswer)
			wantKnown(x, player(1), true)
		},
		"never the one that fails": func(x *trial) {
			x.Report(Signatures, "A", errNoAnswer)
			for i := range 64 {
				x.Report(Signatures, player(100+i), errNoAnswer)
			}
			x.Report(Signatures, "new", nil) // ends the failure of A
			x.Report(Signatures, player(150), errNoAnswer)
			wantKnown(x, "A", true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(known(t)) })
		})
	}
}

// The timers of a PC stand still while it sleeps, and the clock on the wall does not.
func TestSleepCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t)
		x.moveClock(0)
		x.run()
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(100 * time.Second)
		x.wantStatus("tokens since 0s, next 6m30s: no answer")
		x.moveClock(8 * time.Hour)
		synctest.Sleep(15 * time.Second)
		x.mu.Lock()
		defer x.mu.Unlock()
		if len(x.checks) != 3 {
			t.Errorf("the checks are %q, want a third one within 15 s of waking up", x.checks)
		}
	})
	// A bubble's clock has no monotonic reading, so that has to be asked outside.
	if now := New(Options{}).now(); now != now.Round(0) {
		t.Errorf("the clock %v has a monotonic reading, which stands still while a PC sleeps", now)
	}
}

// A clock that is set back does not put the checks off for as long.
func TestAClockThatIsSetBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t)
		x.moveClock(0)
		x.run()
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(100 * time.Second)
		x.moveClock(-5 * time.Hour)
		synctest.Sleep(11 * time.Minute)
		x.wantChecks("30s tokens", "1m30s tokens", "1m45s tokens", "6m45s tokens", "11m45s tokens")
	})
}

func TestManyAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoWorker, time.Second)
		x.finds(Signatures, errNoAnswer, time.Second)
		reasons := []error{errNoAnswer, errNoWorker, nil, errors.New("another"), context.Canceled}
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Go(func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("panic: %v", r)
					}
				}()
				for j := range 100 {
					remove := x.OnChange(func(s Status) { x.Status() })
					x.Report(Tokens, "", reasons[(i+j)%5])
					x.Report(Signatures, fmt.Sprint("player ", i*j), reasons[(i+j/2)%5])
					time.Sleep(time.Duration(i+j) * 100 * time.Millisecond)
					remove()
				}
			})
		}
		wg.Wait()
		x.Report(Tokens, "", errNoWorker)
		synctest.Sleep(10 * time.Minute)
		want := x.text(x.Status())
		x.mu.Lock()
		defer x.mu.Unlock()
		if want == "all is well" || len(x.told) == 0 || !strings.HasSuffix(x.told[len(x.told)-1], " "+want) {
			t.Errorf("Status is %q in the end, after\n\t%s", want, strings.Join(x.told, "\n\t"))
		}
	})
}

// utils.js has the same rule, held to the same cases by web/tests.
func TestTheWarning(t *testing.T) {
	raw, err := os.ReadFile("../../web/tests/fixtures/youtube-helper-parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name    string
			Status  struct{ YoutubeHelper Status }
			Warning Warning
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	seen := map[Warning]bool{}
	for _, c := range fixture.Cases {
		seen[c.Warning] = true
		if got := c.Status.YoutubeHelper.Warning(); got != c.Warning {
			t.Errorf("%s: the warning is %q, want %q", c.Name, got, c.Warning)
		}
	}
	for _, w := range []Warning{WarnNone, WarnTokens, WarnSignatures, WarnBoth} {
		if !seen[w] {
			t.Errorf("no case has the warning %q", w)
		}
	}
}
