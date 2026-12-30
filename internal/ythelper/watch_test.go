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
	quiet bool // see look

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

// look asks the watch something, which would never end if the watch called us with its lock
// held. But then all that the watch does around a call is in order, and the race detector
// does not see where it lacks the lock. So the test for that is quiet.
func (x *trial) look() {
	if !x.quiet {
		x.Status()
	}
}

func (x *trial) isPaused() bool {
	x.look()
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.paused
}

func (x *trial) pause(on bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.paused = on
}

// note adds a line to one of the lists.
func (x *trial) note(list *[]string, text string) {
	x.look()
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
func (l trialLog) Debug(string, ...any)          { l.x.look() }
func (l trialLog) Info(msg string, args ...any)  { l.line("info", msg, args) }
func (l trialLog) Warn(msg string, args ...any)  { l.line("warn", msg, args) }
func (l trialLog) Error(msg string, args ...any) { l.line("error", msg, args) }

func TestThreeFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errors.New("the first check"), 0)
		x.Report(Tokens, "", errors.New("an attempt"))
		synctest.Sleep(time.Minute)
		x.finds(Tokens, errors.New("the second check"), 0)
		synctest.Sleep(30*time.Second - 1)
		x.wantChecks("30s tokens")
		x.wantStatus("all is well")
		x.wantTold()
		synctest.Sleep(1)
		x.wantChecks("30s tokens", "1m30s tokens")
		x.wantTold("1m30s tokens since 0s, next 6m30s: the second check")
	})
}

func TestASuccessInBetween(t *testing.T) {
	for name, c := range map[string]struct {
		succeed func(x *trial)
		checks  []string
	}{
		"reported":            {func(x *trial) { x.Report(Tokens, "", nil) }, []string{"30s tokens"}},
		"by the second check": {func(x *trial) { x.finds(Tokens, nil, 0) }, []string{"30s tokens", "1m30s tokens"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Tokens, errNoAnswer, 0)
				x.Report(Tokens, "", errNoAnswer)
				synctest.Sleep(40 * time.Second)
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
		if len(x.logged) != 2 || !strings.HasPrefix(x.logged[0], "1m30s warn ") || !strings.Contains(x.logged[0], errNoAnswer.Error()) ||
			!strings.HasPrefix(x.logged[1], "3h1m30s info ") {
			t.Errorf("the log has\n\t%s\nwant a line for the beginning, with the reason, and one for the end", strings.Join(x.logged, "\n\t"))
		}
	})
}

func TestWhichPlayerProvesIt(t *testing.T) {
	for name, c := range map[string]struct {
		player string
		proves bool
	}{
		"the player that failed": {"A", true},
		"one known before":       {"B", false},
		"one that came after it": {"C", true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.finds(Signatures, errNoAnswer, 0)
				x.Report(Signatures, "B", nil)
				x.Report(Signatures, "A", errNoAnswer)
				synctest.Sleep(2 * time.Minute)
				x.Report(Signatures, c.player, nil)
				synctest.Sleep(8 * time.Minute)
				if c.proves {
					x.wantChecks("30s signatures A", "1m30s signatures A")
					x.wantStatus("all is well")
				} else {
					x.wantChecks("30s signatures A", "1m30s signatures A", "6m30s signatures A")
					x.wantStatus("signatures since 0s, next 11m30s: no answer")
				}
			})
		})
	}
}

func TestWhatDoesNotCount(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		paused bool
	}{
		"a caller that has gone":    {fmt.Errorf("solving: %w", context.Canceled), false},
		"a caller out of time":      {fmt.Errorf("solving: %w", context.DeadlineExceeded), false},
		"a host that is shut down":  {fmt.Errorf("solving: %w", jshost.ErrClosed), false},
		"whatever comes in a pause": {errNoAnswer, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newTrial(t).run()
				x.pause(c.paused)
				x.Report(Tokens, "", c.err)
				x.pause(false)
				synctest.Sleep(24 * time.Hour)
				x.wantChecks()
			})
		})
	}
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
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoWorker, 0)
		x.finds(Signatures, errNoWorker, 0)
		x.Report(Tokens, "", errNoWorker)
		synctest.Sleep(2 * time.Minute)
		x.Report(Signatures, "B", nil)
		synctest.Sleep(24 * time.Hour)
		x.wantChecks("30s tokens", "30s signatures", "1m30s tokens", "1m30s signatures")
		x.wantTold("1m30s "+bothFail("6m30s"), "2m0s all is well")
	})
}

// A worker that is there again does not help against what fails for another reason.
func TestAFailureOfItsOwnOutlivesTheOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errUnsolved := errors.New("no solver answers for player A")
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
		// The reason of another outage ends with it. The next check can be half an hour away.
		x.Report(Tokens, "", errNoWorker)
		x.Report(Tokens, "", nil)
		x.wantStatus("signatures since 0s, next 11m30s: " + errUnsolved.Error())
		x.Report(Signatures, "A", nil)
		synctest.Wait()
		x.wantStatus("all is well")
	})
}

// Whoever is turned away while they wait behind another caller only hears that there is no
// worker. The reason that is there can be what tells the operator what to do, so it stays
// until somebody hears another one.
func TestAReasonThatSaysLess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoWorker, 0)
		x.finds(Signatures, errNoWorker, 0)
		x.Report(Tokens, "", errNoWorker)
		synctest.Sleep(2 * time.Minute)
		x.Report(Signatures, "B", fmt.Errorf("no solver: %w", jshost.ErrUnavailable))
		x.wantStatus(bothFail("6m30s"))
		restart := fmt.Errorf("%w: Moombox has to be restarted", jshost.ErrUnavailable)
		x.Report(Tokens, "", restart)
		x.wantStatus("tokens since 0s, next 6m30s: " + restart.Error() + "; signatures since 0s, next 6m30s: " + restart.Error())
	})
}

// A player that ends every worker looks like an outage: nobody finds a worker that could
// solve it. But if a token was made just before, it is the player. Then no token ends the
// failure, nor a player from before it.
func TestAPlayerThatEndsTheWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Signatures, errNoWorker, 0)
		x.Report(Signatures, "A", nil)
		x.Report(Signatures, "B", errNoWorker)
		synctest.Sleep(2 * time.Minute)
		// No token was made just before the second check of B. So it can be the worker that is
		// missing, and tokens are checked once more.
		x.wantChecks("30s tokens", "30s signatures B", "1m30s signatures B", "2m0s tokens")
		x.Report(Signatures, "A", nil)
		synctest.Wait()
		x.wantTold("1m30s signatures since 0s, next 6m30s: " + noWorker)
		x.Report(Signatures, "B", nil)
		synctest.Wait()
		x.wantStatus("all is well")

		// YouTube brings C while B is only suspected. When B then fails for a reason of its own, C
		// is still the newer one. So it is over when C works, or a warning would stay for a day.
		x.Report(Signatures, "B", errNoWorker)
		x.Report(Signatures, "C", errNoWorker)
		x.Report(Signatures, "B", errNoAnswer)
		x.Report(Signatures, "C", nil)
		synctest.Sleep(time.Hour)
		x.wantChecks("30s tokens", "30s signatures B", "1m30s signatures B", "2m0s tokens")
	})
}

// A player that ends the workers is seldom alone: others find none over it, and what works
// in the meantime says nothing about it. So the watch looks at everybody who has found no
// worker, one after the other, and nobody hears of those that work. T was only turned away.
func TestEverySuspectIsLookedAt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.Report(Signatures, "K", nil)
		x.Report(Signatures, "T", jshost.ErrUnavailable)
		x.Report(Signatures, "A", errNoWorker)
		x.Report(Signatures, "B", errNoWorker)
		othersWork := func(times int) {
			for range times {
				synctest.Sleep(7 * time.Second)
				x.Report(Tokens, "", nil)
				x.Report(Signatures, "K", nil)
			}
		}
		othersWork(6)
		x.finds(Signatures, errNoWorker, 0) // A has been asked by now, and it works
		othersWork(14)
		x.wantChecks("37s signatures A", "1m7s signatures B", "2m7s signatures B")
		x.wantTold("2m7s signatures since 37s, next 7m7s: " + noWorker)
	})
}

// When only tokens have found that there is no worker, the check chooses the player, and
// nobody can say which one fails. It can be any, so the next one that works ends the failure.
func TestAFailureThatNamesNoPlayer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Signatures, errNoAnswer, 0)
		x.Report(Signatures, "B", nil)
		x.Report(Tokens, "", errNoWorker)
		for range 100 { // more than an hour in which signatures work
			synctest.Sleep(40 * time.Second)
			x.Report(Signatures, "B", nil)
		}
		synctest.Wait()
		x.wantTold()
	})
}

// YouTube has another player by now, and nobody asks any more for the one that has failed. If
// nobody downloads anything either, there is no success that could end the failure. So after a
// day the checks ask for the player that YouTube has now, and that one proves it.
func TestAPlayerThatNobodyAsksForAnyMore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Signatures, errNoAnswer, 0)
		x.Report(Signatures, "A", errNoAnswer)
		synctest.Sleep(24 * time.Hour)
		x.finds(Signatures, nil, 0)
		synctest.Sleep(time.Hour)
		if last := x.checks[len(x.checks)-1]; last != "24h1m30s signatures" {
			t.Errorf("the last check is %q, want 24h1m30s signatures", last)
		}
		x.wantStatus("all is well")
	})
}

// When both are due, what others see changes once, after both have been asked. Otherwise they
// would hear that signatures work again as soon as there is a token, and that is not so here.
func TestBothChecksAreOneChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		x.finds(Tokens, errNoWorker, 10*time.Second)
		x.finds(Signatures, errNoWorker, 20*time.Second)
		x.Report(Tokens, "", errNoWorker)
		synctest.Sleep(3 * time.Minute)
		x.finds(Tokens, nil, 10*time.Second)
		x.finds(Signatures, errNoAnswer, 20*time.Second)
		synctest.Sleep(5*time.Minute + 10*time.Second)
		x.wantChecks("30s tokens", "40s signatures", "2m0s tokens", "2m10s signatures", "7m30s tokens", "7m40s signatures")
		x.wantTold("2m30s "+bothFail("7m30s"), "8m0s signatures since 0s, next 13m0s: no answer")
	})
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

// The state fails all the same, but there is never a second check beside it.
func TestACheckThatDoesNotEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const failing = "11m30s tokens since 0s, next 16m30s: the check did not end within 5 minutes"
		x := newTrial(t).run()
		release := make(chan struct{})
		x.do(Tokens, func(context.Context) error { <-release; return nil })
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(12 * time.Minute)
		x.wantChecks("30s tokens")
		x.wantTold(failing)
		close(release)
		synctest.Sleep(5 * time.Minute)
		x.wantChecks("30s tokens", "16m30s tokens")
		x.wantTold(failing, "16m30s all is well") // and not before: it came too late to count
	})
}

// A mistake of Moombox's own in a check is a failure like any other, and one in a function
// that is told of a change does not keep it from the others.
func TestPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t)
		x.OnChange(func(Status) { panic("no") })
		var after []string
		x.OnChange(func(s Status) { x.note(&after, x.text(s)) })
		x.run()
		x.do(Tokens, func(context.Context) error { panic("no such page") })
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(2 * time.Minute)
		x.want("the function after it", &after, []string{"1m30s tokens since 0s, next 6m30s: the check panicked: no such page"})
	})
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

// Every function gets every change, in order and with the status that it led to. However slow
// one is, reporting goes on.
func TestSlowFunctions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t).run()
		var slow []string
		x.OnChange(func(s Status) {
			time.Sleep(time.Second)
			x.note(&slow, x.text(s))
		})
		x.finds(Tokens, errNoAnswer, 0)
		x.Report(Tokens, "", errNoAnswer)
		synctest.Sleep(90*time.Second + time.Millisecond)
		x.Report(Tokens, "", errors.New("another"))
		x.Report(Tokens, "", nil)
		if took := time.Since(x.begun) - 90*time.Second; took != time.Millisecond {
			t.Errorf("Report has waited, until %v", took)
		}
		x.wantStatus("all is well")
		synctest.Sleep(time.Minute)
		x.want("the slow function", &slow, []string{
			"1m31s tokens since 0s, next 6m30s: no answer",
			"1m32s tokens since 0s, next 6m30s: another",
			"1m33s all is well"})
	})
}

func TestTheReasonIsShort(t *testing.T) {
	long := strings.Repeat("ü", 400)
	for text, want := range map[string]string{
		"panic: no\ngoroutine 1 [running]:": "panic: no",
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

func TestManyAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newTrial(t)
		x.quiet = true
		x.run()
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
