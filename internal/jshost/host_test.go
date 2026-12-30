package jshost_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// bench is a host on the clock of a synctest bubble, with the times of the real program.
// Its workers are stand-ins in this process.
type bench struct {
	*jshost.Host
	t     *testing.T
	log   recorder
	begun time.Time
	turn  func(n int) behaviour // how the n-th worker behaves, from 1

	mu      sync.Mutex
	workers []*standIn
	starts  []time.Duration // when each of them was started
	alive   bool            // the last one has not ended yet
}

// newBench returns a host whose first worker behaves like the first of turns, and so on.
// From then on each behaves like the last.
func newBench(t *testing.T, turns ...behaviour) *bench {
	b := &bench{t: t, begun: time.Now()}
	b.turn = func(n int) behaviour { return turns[min(n, len(turns))-1] }
	b.Host = jshost.NewWith(jshost.Options{Idle: 30 * time.Second, Logger: &b.log}, b.start)
	t.Cleanup(func() {
		b.Close()
		for n, s := range b.workers {
			if len(s.crowded) != 0 {
				t.Errorf("worker %d gets %q while something else has their slot", n+1, s.crowded)
			}
		}
	})
	return b
}

func (b *bench) start(stderr io.Writer) (*jshost.Process, error) {
	b.mu.Lock()
	s := &standIn{behaviour: b.turn(len(b.workers) + 1)}
	b.workers = append(b.workers, s)
	b.starts = append(b.starts, b.now())
	if b.alive {
		b.t.Error("a worker is started before the last one has ended")
	}
	b.alive = s.Missing == "" && !s.Panics
	b.mu.Unlock()
	time.Sleep(s.Starts)
	switch {
	case s.Missing != "":
		return nil, errors.New(s.Missing)
	case s.Panics:
		panic("out of order")
	}
	p := s.start(b.t, stderr)
	wait := p.Wait
	p.Wait = func() jshost.Exit {
		e := wait()
		b.mu.Lock()
		defer b.mu.Unlock()
		b.alive = false
		return e
	}
	return p, nil
}

// now is the time since the test began.
func (b *bench) now() time.Duration { return time.Since(b.begun) }

// started returns how many workers there have been.
func (b *bench) started() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.workers)
}

// worker returns the n-th worker, from 1.
func (b *bench) worker(n int) *standIn {
	b.t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > len(b.workers) {
		b.t.Fatalf("there have been %d workers, want %d", len(b.workers), n)
	}
	return b.workers[n-1]
}

// request is something to ask a host for.
type request struct {
	op, by string
	page   jshost.PageID // for what needs one
}

var (
	openPage = request{op: wire.OpOpenPage}
	byPort   = request{op: wire.OpPrepare, by: wire.ByPort}
	byEjs    = request{op: wire.OpPrepare, by: wire.ByEjs}
	load     = request{op: wire.OpLoad}
	solve    = request{op: wire.OpSolve}
)

func botGuard(p jshost.PageID) request { return request{op: wire.OpBotGuard, page: p} }
func token(p jshost.PageID) request    { return request{op: wire.OpToken, page: p} }

func ask(ctx context.Context, h *jshost.Host, r request) (err error) {
	switch r.op {
	case wire.OpOpenPage:
		_, err = h.OpenPage(ctx)
	case wire.OpBotGuard:
		_, err = h.BotGuard(ctx, r.page, wire.BotGuardIn{}, nil)
	case wire.OpToken:
		_, err = h.MakeToken(ctx, r.page, "integrity", "video")
	case wire.OpPrepare:
		_, err = h.PreparePlayer(ctx, r.by, []byte("raw"))
	case wire.OpLoad:
		err = h.LoadPlayer(ctx, "player", []byte("compiled"))
	case wire.OpSolve:
		_, err = h.SolvePlayer(ctx, "player", nil, []string{"n"})
	default:
		panic("no such request: " + r.op)
	}
	return err
}

// call is a request whose caller waits in a goroutine of its own.
type call struct {
	b    *bench
	over chan struct{} // closed when the caller has its answer; the rest is good then
	err  error
	at   time.Duration
}

// call has somebody ask for r, and returns when time has to go on for the answer. So
// the callers of a test come in the order in which it calls this.
func (b *bench) call(ctx context.Context, r request) *call {
	c := &call{b: b, over: make(chan struct{})}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				b.t.Errorf("panic: %v", r)
			}
		}()
		defer close(c.over)
		c.err = ask(ctx, b.Host, r)
		c.at = b.now()
	}()
	synctest.Wait()
	return c
}

func (c *call) isOver() bool {
	select {
	case <-c.over:
		return true
	default:
		return false
	}
}

// mustEnd waits until the caller has its answer and checks what it is, and when it came.
func (c *call) mustEnd(what string, at time.Duration, want error) {
	c.b.t.Helper()
	<-c.over
	if c.at != at || !is(c.err, want) {
		c.b.t.Errorf("%s ends after %v with the error %v, want %v and %v", what, c.at, c.err, at, describe(want))
	}
}

// is is errors.Is, except that every *wire.Error of the same kind will do.
func is(err, want error) bool {
	if kind := kindOf(want); kind != "" {
		return kindOf(err) == kind
	}
	return errors.Is(err, want)
}

func kindOf(err error) string {
	var e *wire.Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}

func ofKind(kind string) error { return &wire.Error{Kind: kind} }

func describe(want error) string {
	if kind := kindOf(want); kind != "" {
		return "one of kind " + kind
	}
	return fmt.Sprint(want)
}

// mustAsk asks for r and wants an answer at once.
func (b *bench) mustAsk(r request) {
	b.t.Helper()
	b.call(b.t.Context(), r).mustEnd(r.op, b.now(), nil)
}

func (b *bench) mustOpenPage() jshost.PageID {
	b.t.Helper()
	page, err := b.OpenPage(b.t.Context())
	if err != nil {
		b.t.Fatal(err)
	}
	return page
}

// mustGoAt checks that the worker is there until then, and no longer.
func (b *bench) mustGoAt(at time.Duration) {
	b.t.Helper()
	synctest.Sleep(at - b.now() - 1)
	if !b.Running() {
		b.t.Errorf("the worker is gone before %v", at)
	}
	synctest.Sleep(1)
	if b.Running() {
		b.t.Errorf("the worker is still there after %v", at)
	}
}

// mustHaveStarted checks when workers have been started until now.
func (b *bench) mustHaveStarted(want ...time.Duration) {
	b.t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if !slices.Equal(b.starts, want) {
		b.t.Errorf("workers were started after %v, want %v", b.starts, want)
	}
}

// mustBeCalm checks that nothing was logged that anybody has to look at.
func mustBeCalm(t *testing.T, log *recorder, allowed ...string) {
	t.Helper()
	levels := slices.DeleteFunc([]string{"INFO", "WARN", "ERROR"}, func(level string) bool { return slices.Contains(allowed, level) })
	if lines := log.at(levels...); len(lines) != 0 {
		t.Errorf("the log has %q, want nothing of that kind", lines)
	}
}

// within returns the context of a caller that has so much time left.
func within(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

const second = time.Second

// A worker has no queue: whatever it gets, it does at once. What must not run side by
// side is for the host to see to.
func TestWhatRunsSideBySide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Takes: 10 * second})
		page, other := b.mustOpenPage(), b.mustOpenPage()
		begun := b.now()
		cases := []struct {
			what  string
			r     request
			after time.Duration
		}{
			{"a page", openPage, 10 * second},
			{"a second page", openPage, 20 * second},
			{"a player with the port", byPort, 10 * second},
			{"a second player with the port", byPort, 20 * second},
			{"a player with ejs", byEjs, 10 * second},
			{"a second player with ejs", byEjs, 20 * second},
			{"loading", load, 10 * second},
			{"solving", solve, 20 * second},
			{"loading again", load, 30 * second},
			{"BotGuard", botGuard(page), 10 * second},
			{"BotGuard on another page", botGuard(other), 10 * second},
			{"a token", token(page), 10 * second},
			{"a second token", token(page), 10 * second},
		}
		var calls []*call
		for _, c := range cases {
			calls = append(calls, b.call(t.Context(), c.r))
		}
		for i, c := range cases {
			calls[i].mustEnd(c.what, begun+c.after, nil)
		}
		b.mustHaveStarted(0)
	})
}

func TestACallerThatLeavesTheQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Takes: 10 * second})
		first := b.call(t.Context(), openPage)
		leaves := b.call(within(t, 5*second), openPage)
		third := b.call(t.Context(), openPage)
		leaves.mustEnd("the caller that has 5 s", 5*second, context.DeadlineExceeded)
		first.mustEnd("the first page", 10*second, nil)
		third.mustEnd("the third page", 20*second, nil)
		if got := b.worker(1).requests(); len(got) != 2 {
			t.Errorf("the worker gets %q, want nothing for the caller that left", got)
		}
	})
}

// The work goes on in the worker, whoever has left.
func TestARequestKeepsItsSlotWithoutItsCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Takes: 10 * second})
		leaves := b.call(within(t, 5*second), byPort)
		waits := b.call(t.Context(), byPort)
		leaves.mustEnd("the caller that has 5 s", 5*second, context.DeadlineExceeded)
		waits.mustEnd("the player after that", 20*second, nil)
	})
}

// A page stays open for as long as the worker lives, unless somebody closes it.
func TestAPageThatNobodyWaitsForIsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Takes: 10 * second})
		b.call(within(t, 5*second), openPage).mustEnd("the caller", 5*second, context.DeadlineExceeded)
		synctest.Sleep(5 * second)
		if got, want := b.worker(1).requests(), []string{"page.open", "page.close 1"}; !slices.Equal(got, want) {
			t.Errorf("the worker gets %q, want %q", got, want)
		}

		// Here the page is there at the very moment when the caller leaves.
		for page := 2; page < 200; page++ {
			_, err := b.OpenPage(within(t, 10*second))
			synctest.Wait()
			closed := slices.Contains(b.worker(1).requests(), fmt.Sprint("page.close ", page))
			if has := err == nil; has == closed {
				t.Fatalf("page %d: the caller has it: %v, it was closed: %v, want one of the two", page, has, closed)
			}
		}
	})
}

func TestAWorkerGoesWhenItIsIdle(t *testing.T) {
	for _, c := range []struct {
		name  string
		takes time.Duration // each request
		use   func(t *testing.T, b *bench)
		goes  time.Duration
	}{
		{"after the last answer", 10 * second, func(t *testing.T, b *bench) {
			b.call(t.Context(), openPage)
			b.call(t.Context(), openPage).mustEnd("the second page", 20*second, nil)
		}, 50 * second},
		{"asked again in time", 10 * second, func(t *testing.T, b *bench) {
			b.mustOpenPage()
			synctest.Sleep(29 * second)
			b.call(t.Context(), solve).mustEnd("solving", 49*second, nil)
		}, 79 * second},
		{"the caller has left, but the work goes on", 40 * second, func(t *testing.T, b *bench) {
			b.call(within(t, second), byPort).mustEnd("the caller", second, context.DeadlineExceeded)
		}, 70 * second},
		{"a page is closed", 10 * second, func(t *testing.T, b *bench) {
			page := b.mustOpenPage()
			synctest.Sleep(20 * second)
			b.ClosePage(page)
		}, 40 * second},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, behaviour{Takes: c.takes})
				c.use(t, b)
				b.mustGoAt(c.goes)
				b.mustHaveStarted(0)
				mustBeCalm(t, &b.log)
			})
		})
	}
}

// There is never more than one worker, and none waits for a page that has gone with
// the last one.
func TestAWorkerThatDoesNotGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Stays: true}, behaviour{})
		page := b.mustOpenPage()
		synctest.Sleep(31 * second)
		waits := b.call(t.Context(), openPage)
		b.call(t.Context(), token(page)).mustEnd("a token on its page", 31*second, jshost.ErrGone)
		waits.mustEnd("a page in the next worker", 35*second, nil)
		b.mustHaveStarted(0, 35*second)
		if got := b.worker(1).requests(); len(got) != 1 {
			t.Errorf("the worker that was to go gets %q, want no more than the first page", got)
		}
		mustBeCalm(t, &b.log)
	})
}

// Whoever waits for a slot of a worker that ends has not been tried yet.
func TestAWorkerThatEndsTakesItsSlotsAlong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dies := behaviour{Takes: second, Dies: wire.OpPrepare}
		b := newBench(t, dies, dies, dies, behaviour{Takes: second})
		first := b.call(t.Context(), byPort)
		waits := b.call(t.Context(), byPort)
		first.mustEnd("the first player", 2*second, jshost.ErrGone)
		// The outage has begun by then: the starts wait for 0.5 s and 1 s.
		waits.mustEnd("the second player", 5500*time.Millisecond, nil)
		b.mustHaveStarted(0, second, 2500*time.Millisecond, 4500*time.Millisecond)
	})
}

func TestADeathIsTriedOnceMore(t *testing.T) {
	const crash = "opening what it needs\npanic: out of order\n\ngoroutine 1 [running]:\nmain.main()\n"
	for _, r := range []request{openPage, byPort, byEjs} {
		t.Run(r.op+r.by, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dies := behaviour{Dies: r.op, Stderr: crash, Code: 2}
				b := newBench(t, dies, behaviour{})
				b.mustAsk(r)
				b.mustHaveStarted(0, 0)
				if !b.CanStart() {
					t.Error("one death counts as an outage")
				}
				if lines := b.log.at("INFO", "WARN", "ERROR"); len(lines) != 1 || !strings.HasPrefix(lines[0], "WARN ") || !strings.HasSuffix(lines[0], "=panic: out of order") {
					t.Errorf("the log has %q, want one warning with the reason", lines)
				}
				said := strings.Join(b.log.at("DEBUG"), "\n")
				for _, line := range []string{"=opening what it needs", "=goroutine 1 [running]:", "=main.main()"} {
					if !strings.Contains(said, line) {
						t.Errorf("for debugging the log has\n%s\nwant %s in it", said, line)
					}
				}

				b = newBench(t, dies)
				err := ask(t.Context(), b.Host, r)
				if !errors.Is(err, jshost.ErrGone) || !strings.HasSuffix(err.Error(), ": panic: out of order") {
					t.Errorf("a worker that always dies gives the error %v, want %v with the reason", err, jshost.ErrGone)
				}
				b.mustHaveStarted(0, 0)
				if lines := b.log.at("WARN"); len(lines) != 1 {
					t.Errorf("the log has the warnings %q, want one for both deaths", lines)
				}
			})
		})
	}
}

// The caller has left, and so nobody needs another worker.
func TestADeathThatNobodyWaitsFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Takes: 10 * second, Dies: wire.OpPrepare})
		b.call(within(t, 5*second), byPort).mustEnd("the caller", 5*second, context.DeadlineExceeded)
		b.mustGoAt(10 * second)
		b.mustHaveStarted(0)
	})
}

// The next worker has neither the page nor the player.
func TestWhatIsNotTriedOnceMore(t *testing.T) {
	for _, r := range []request{{op: wire.OpBotGuard}, {op: wire.OpToken}, load, solve} {
		t.Run(r.op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, behaviour{Dies: r.op, Code: 2}, behaviour{})
				r.page = b.mustOpenPage()
				b.call(t.Context(), r).mustEnd("the request", 0, jshost.ErrGone)
				b.mustHaveStarted(0)
			})
		})
	}
}

func TestAPageDiesWithItsWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Dies: wire.OpSolve}, behaviour{})
		page := b.mustOpenPage()
		b.call(t.Context(), solve).mustEnd("solving", 0, jshost.ErrGone)
		b.call(t.Context(), botGuard(page)).mustEnd("BotGuard when there is no worker", 0, jshost.ErrGone)
		b.call(t.Context(), token(page)).mustEnd("a token when there is no worker", 0, jshost.ErrGone)
		b.ClosePage(page)
		b.mustHaveStarted(0)

		next := b.mustOpenPage()
		if next.Page != page.Page || next == page {
			t.Fatalf("the pages are %v and %v, want the same number in two workers", page, next)
		}
		b.call(t.Context(), botGuard(page)).mustEnd("BotGuard in the next worker", 0, jshost.ErrGone)
		b.call(t.Context(), token(page)).mustEnd("a token in the next worker", 0, jshost.ErrGone)
		b.ClosePage(page)
		synctest.Wait()
		if got := b.worker(2).requests(); len(got) != 1 {
			t.Errorf("the next worker gets %q, want nothing for a page that it does not have", got)
		}
		b.mustAsk(botGuard(next))
	})
}

func TestARequestPastItsLimit(t *testing.T) {
	for _, r := range []request{openPage, {op: wire.OpBotGuard}, {op: wire.OpToken}, byPort, byEjs, load, solve} {
		t.Run(r.op+r.by, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Whatever it says, the host knows why it is no more.
				b := newBench(t, behaviour{Silent: []string{r.op}, Says: "panic: that sounds like a reason"}, behaviour{})
				if r.op != wire.OpOpenPage {
					r.page = b.mustOpenPage()
				}
				synctest.Sleep(10 * second) // the time counts from here
				end := 10*second + wire.Limit(r.op, r.by) + 5*second
				b.call(t.Context(), r).mustEnd("the request", end, ofKind(wire.KindTime))
				if lines := b.log.at("INFO", "WARN", "ERROR"); len(lines) != 1 || !strings.Contains(lines[0], r.op) {
					t.Errorf("the log has %q, want one warning that names the request", lines)
				}
				b.mustAsk(openPage)
				if n := b.started(); n != 2 {
					t.Errorf("there have been %d workers, want another one for the next request", n)
				}
			})
		})
	}
}

// The worker that is killed for one request had others.
func TestBesideARequestPastItsLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Silent: []string{wire.OpToken, wire.OpBotGuard, wire.OpPrepare}}, behaviour{})
		page := b.mustOpenPage()
		late := b.call(t.Context(), token(page))
		synctest.Sleep(second)
		onPage := b.call(t.Context(), botGuard(page))
		player := b.call(t.Context(), byPort)
		late.mustEnd("the token", 15*second, ofKind(wire.KindTime))
		onPage.mustEnd("BotGuard", 15*second, jshost.ErrGone)
		if !strings.Contains(onPage.err.Error(), wire.OpToken) {
			t.Errorf("BotGuard's error is %v, want it to name the request that took too long", onPage.err)
		}
		player.mustEnd("the player", 15*second, nil)
	})
}

// Whatever comes at the moment in which a worker is killed goes to the next one.
func TestARequestThatComesWithTheKill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Silent: []string{wire.OpOpenPage}})
		for range 50 {
			late := b.call(t.Context(), openPage)
			kill := b.now() + 20*second
			time.Sleep(20 * second) // the host wakes up at the same time
			if err := ask(t.Context(), b.Host, load); err != nil {
				t.Fatalf("a request at the time of the kill gives the error %v", err)
			}
			late.mustEnd("the page", kill, ofKind(wire.KindTime))
		}
	})
}

// Neither the port nor the compiler can be stopped inside a worker. A player that keeps
// one of them busy for ever goes with the worker, also when nobody waits for it.
func TestAPreparationThatRunsAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Silent: []string{wire.OpPrepare}}, behaviour{})
		leaves := b.call(within(t, 10*second), byPort)
		waits := b.call(t.Context(), byPort)
		leaves.mustEnd("the caller", 10*second, context.DeadlineExceeded)
		b.mustAsk(openPage)
		waits.mustEnd("the player after it", 65*second, nil)
		b.mustHaveStarted(0, 65*second)
	})
}

func TestAWorkerThatDoesNotRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Deaf: true}, behaviour{})
		leaves := b.call(within(t, second), openPage)
		solving := b.call(t.Context(), solve)
		b.ClosePage(jshost.PageID{Worker: 1, Page: 1})
		player := b.call(t.Context(), byPort)
		leaves.mustEnd("a caller that has 1 s", second, context.DeadlineExceeded)
		solving.mustEnd("solving", 20*second, jshost.ErrGone)
		player.mustEnd("a player", 20*second, nil)
	})
}

func TestAWorkerThatClosesItsInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Closes: true, Stays: true}, behaviour{})
		b.call(t.Context(), openPage).mustEnd("a page", 0, nil)
		b.mustHaveStarted(0, 0)
	})
}

// What cannot be sent fails alone. The worker has seen nothing of it.
func TestWhatCannotBeSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{})
		in := wire.BotGuardIn{Binding: json.RawMessage(`{"e":`)}
		if _, err := b.BotGuard(t.Context(), b.mustOpenPage(), in, nil); kindOf(err) != wire.KindRequest {
			t.Errorf("a binding that is no JSON gives %v, want an error of kind %s", err, wire.KindRequest)
		}
		if _, err := b.PreparePlayer(t.Context(), wire.ByPort, make([]byte, wire.MaxFile+1)); kindOf(err) != wire.KindRequest {
			t.Errorf("a player that is too large gives %v, want an error of kind %s", err, wire.KindRequest)
		}
		if _, err := b.SolvePlayer(t.Context(), "player", nil, []string{strings.Repeat("n", wire.MaxLine)}); kindOf(err) != wire.KindRequest {
			t.Errorf("a challenge that is too large gives %v, want an error of kind %s", err, wire.KindRequest)
		}
		b.mustAsk(byPort)
		b.mustAsk(solve)
		b.mustGoAt(30 * second)
		b.mustHaveStarted(0)
		mustBeCalm(t, &b.log)
	})
}

// No worker of this release does that. If one did, its callers must not take it for what
// they have asked for.
func TestAnAnswerThatDoesNotFit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Wrong: true})
		page := jshost.PageID{Worker: 1, Page: 1}
		for _, r := range []request{openPage, botGuard(page), token(page), byPort, solve} {
			b.call(t.Context(), r).mustEnd(r.op, 0, ofKind(wire.KindScript))
		}
	})
}

// A script can have taken the worker over. Then the worker's own care for what goes into
// the log is worth nothing.
func TestTheErrorsOfAWorkerAreCleaned(t *testing.T) {
	const token = "MnRoaXMvaXMrbWFkZS91cCthbmQvb25seS9hL3Rlc3Q" // made up
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t,
			behaviour{Fails: &wire.Error{Kind: wire.KindScript, Text: "\x1b[2Jno " + token + "\nin the page " + strings.Repeat("ü", 1000)}},
			behaviour{Fails: &wire.Error{Kind: "\x1b[" + token, Text: "no"}},
		)
		for _, want := range []wire.Error{
			{Kind: wire.KindScript, Text: "[2Jno … in the page " + strings.Repeat("ü", 300-len("[2Jno . in the page "))},
			{Kind: "[…", Text: "no"},
		} {
			got := wire.Error{Kind: "none"}
			if e := new(wire.Error); errors.As(ask(t.Context(), b.Host, openPage), &e) {
				got = *e
			}
			if got != want {
				t.Errorf("the error is %q, want %q", got, want)
			}
			synctest.Sleep(time.Minute) // the next one has another error
		}
	})
}

func TestTheLinesOfAWorkerAreCleaned(t *testing.T) {
	const token = "MnRoaXMvaXMrbWFkZS91cCthbmQvb25seS9hL3Rlc3Q" // made up
	const file = "github.com/vampiricwulf/Moombox/internal/jsworker/page.go:12 +0x1d"
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Dies: wire.OpSolve, Stderr: "a token " + token + "\n\x1b[2Jgone\npanic: out of order\n\n" +
			"goroutine 1 [running]:\nmain.main()\n\t" + file + "\n\x1b[2Jgone\n"})
		ask(t.Context(), b.Host, solve)
		want := []string{"a token …", "[2Jgone", "panic: out of order",
			// The filter for secrets would take the names of the files for some.
			"goroutine 1 [running]:", "main.main()", " " + file, " [2Jgone"}
		var got []string
		for _, line := range b.log.at("DEBUG") {
			if _, said, ok := strings.Cut(line, " stderr="); ok {
				got = append(got, said)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("the log has the lines\n%q, want\n%q", got, want)
		}
	})
}

// The program ends at once, each time.
func TestAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Exits: true, Stderr: "it does not work here\n", Code: 1})
		if !b.CanStart() {
			t.Error("before the first start none can be made")
		}
		hurried := b.call(within(t, 5*second), openPage)
		waits := b.call(t.Context(), openPage)
		hurried.mustEnd("the caller that has 5 s", 0, jshost.ErrUnavailable)
		if !strings.HasSuffix(hurried.err.Error(), ": it does not work here") {
			t.Errorf("its error is %v, want the reason in it", hurried.err)
		}
		synctest.Sleep(30 * second)
		late := b.call(within(t, 100*second), solve)
		b.call(within(t, 59*second), solve).mustEnd("a caller that has 59 s", 30*second, jshost.ErrUnavailable)
		// Both have waited for as long as the outage allows, not for as long as each could.
		waits.mustEnd("the caller without a deadline", 60*second, jshost.ErrUnavailable)
		late.mustEnd("the caller that came later", 60*second, jshost.ErrUnavailable)
		b.call(t.Context(), openPage).mustEnd("the next caller", 60*second, jshost.ErrUnavailable)
		if b.CanStart() {
			t.Error("during the outage a worker can be started")
		}
		// The first death is followed by a start at once, each other by a longer wait.
		half := 500 * time.Millisecond
		b.mustHaveStarted(0, 0, half, 3*half, 7*half, 15*half, 31*half, 63*half)
	})
}

// The wait before a start does not grow for ever.
func TestALongOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Exits: true})
		for b.now() < 10*time.Minute {
			b.call(within(t, second), openPage).mustEnd("a caller", b.now(), jshost.ErrUnavailable)
			synctest.Sleep(second)
		}
		b.worker(2)
		last := len(b.starts) - 1
		if longest := b.starts[last] - b.starts[last-1]; longest != 30*second {
			t.Errorf("after ten minutes the starts are %v apart, want 30 s", longest)
		}
	})
}

// Whoever has no time to wait still asks. If nothing came of that, an outage in which only
// such callers come would never end. It must not matter how far apart they come: a worker
// that one of them has caused can be gone again when the next one asks.
func TestAnOutageDoesNotLockItselfIn(t *testing.T) {
	for _, apart := range []time.Duration{3 * second, time.Minute, time.Hour} {
		t.Run(apart.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t)
				b.turn = func(int) behaviour { return behaviour{Exits: b.now() < 10*second} }
				for b.now() < 10*second {
					b.call(within(t, 5*second), solve).mustEnd("a caller", b.now(), jshost.ErrUnavailable)
					synctest.Sleep(3 * second)
				}
				if b.CanStart() {
					t.Fatal("there is no outage")
				}
				// The program works again. The next one who asks gets nothing of that, but
				// causes a start.
				synctest.Sleep(time.Minute)
				b.call(within(t, 5*second), solve).mustEnd("the caller that causes the start", b.now(), jshost.ErrUnavailable)
				synctest.Sleep(apart)
				b.call(within(t, 5*second), solve).mustEnd("the caller after that", b.now(), nil)
			})
		})
	}
}

// newLongOutage returns a bench with an outage that began an hour ago. Nobody has asked for
// anything since, so nobody knows whether it goes on. The next worker behaves like the
// first of turns, and so on.
func newLongOutage(t *testing.T, turns ...behaviour) *bench {
	t.Helper()
	broken := behaviour{Exits: true, Stderr: "that was an hour ago\n"}
	b := newBench(t, append([]behaviour{broken, broken}, turns...)...)
	b.call(within(t, second), solve).mustEnd("the caller that met it first", 0, jshost.ErrUnavailable)
	synctest.Sleep(time.Hour)
	return b
}

// Whatever was wrong can be long over. Whoever has the time waits for the start that shows
// it.
func TestALoneCallerAfterAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newLongOutage(t, behaviour{Hello: 3 * second})
		b.call(t.Context(), solve).mustEnd("the caller", time.Hour+3*second, nil)
		b.mustHaveStarted(0, 0, time.Hour)
	})
}

// It is not over. The caller waits until its start has failed, and no longer, whatever
// becomes of the process. And it is told why this one has failed, not the one before.
func TestALoneCallerDuringALongOutage(t *testing.T) {
	for _, c := range []struct {
		name   string
		worker behaviour
		fails  time.Duration // after the start
		reason string
	}{
		{"the worker ends", behaviour{Starts: 3 * second, Exits: true, Stderr: "that is now\n"}, 3 * second, "that is now"},
		{"it says something else than hello", behaviour{Hello: 3 * second, Before: "no message\n"}, 3 * second, "reading its messages: a line is no message"},
		{"it says nothing", behaviour{Mute: true}, 30 * second, "no hello in 30s"},
		{"it says nothing and is hard to end", behaviour{Mute: true, Survives: time.Minute}, 30 * second, "no hello in 30s"},
		{"it ends, but something else has its pipes", behaviour{Exits: true, Held: true}, 30 * second, "no hello in 30s"},
		{"the system does not get it started", behaviour{Starts: time.Minute}, 30 * second, "no hello in 30s"},
		{"it ends, but not its process", behaviour{Exits: true, Lingers: time.Minute}, 30 * second, "the last one has failed, and the reason is not known yet"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newLongOutage(t, c.worker)
				waits := b.call(t.Context(), openPage)
				waits.mustEnd("the caller", time.Hour+c.fails, jshost.ErrUnavailable)
				if want := jshost.ErrUnavailable.Error() + ": " + c.reason; waits.err == nil || waits.err.Error() != want {
					t.Errorf("its error is %v, want %s", waits.err, want)
				}
				// The next start is not due yet, so there is nothing to wait for.
				b.call(t.Context(), openPage).mustEnd("the next caller", time.Hour+c.fails, jshost.ErrUnavailable)
				b.mustHaveStarted(0, 0, time.Hour)
			})
		})
	}
}

// The start is all right, but then the worker does not answer and is hard to end. That is
// no start any more, so nobody waits on for it.
func TestAWorkerThatFailsDuringALongOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newLongOutage(t, behaviour{Silent: []string{wire.OpOpenPage}, Survives: time.Minute, Stays: true})
		b.call(t.Context(), openPage)
		queued := b.call(t.Context(), openPage)
		queued.mustEnd("the caller in the queue", time.Hour+20*second, jshost.ErrUnavailable)
		if want := jshost.ErrUnavailable.Error() + ": no answer to page.open in 20s"; queued.err == nil || queued.err.Error() != want {
			t.Errorf("its error is %v, want %s", queued.err, want)
		}
		if b.CanStart() {
			t.Error("CanStart gives true with a worker that was killed and has not ended")
		}
	})
}

// The worker dies of its first request. Whoever is in the queue then is told why, too. If
// that takes too long, or there is no time to wait for it, nobody is told instead what was
// wrong an hour ago.
func TestAWorkerThatDiesDuringALongOutage(t *testing.T) {
	const unknown = "the last one has failed, and the reason is not known yet"
	for _, c := range []struct {
		name    string
		lingers time.Duration
		told    time.Duration // when those in the queue are, after the death
		why     string
	}{
		{"its process ends as well", 0, 0, "that is now"},
		{"its process stays for a while", 10 * second, 5 * second, unknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newLongOutage(t, behaviour{Takes: second, Dies: wire.OpOpenPage, Stderr: "that is now\n", Lingers: c.lingers})
				first := b.call(t.Context(), openPage)
				queued := []*call{b.call(t.Context(), openPage), b.call(within(t, 61*second), openPage)}
				hurried := b.call(within(t, 59*second), openPage)
				check := func(who string, w *call, at time.Duration, why string) {
					t.Helper()
					w.mustEnd(who, time.Hour+second+at, jshost.ErrUnavailable)
					if want := jshost.ErrUnavailable.Error() + ": " + why; w.err == nil || w.err.Error() != want {
						t.Errorf("%s gets the error %v, want %s", who, w.err, want)
					}
				}
				check("a caller in the queue that has no time", hurried, 0, unknown)
				for _, w := range queued {
					check("a caller in the queue", w, c.told, c.why)
				}
				check("the caller that it worked for", first, c.lingers, "that is now")
			})
		})
	}
}

// All of them wait for the same start, also those who come while it is under way. Whoever
// has no time does not.
func TestManyCallersDuringALongOutage(t *testing.T) {
	for _, c := range []struct {
		name   string
		worker behaviour
		want   error
	}{
		{"it is over", behaviour{Hello: 3 * second}, nil},
		{"it is not over", behaviour{Starts: 3 * second, Exits: true}, jshost.ErrUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newLongOutage(t, c.worker)
				var wait []*call
				for i := range 20 {
					b.call(within(t, 59*second), solve).mustEnd("a caller that has 59 s", b.now(), jshost.ErrUnavailable)
					wait = append(wait, b.call(within(t, 61*second), solve), b.call(t.Context(), openPage))
					if b.CanStart() {
						t.Error("CanStart gives true, and whoever has no time is turned away")
					}
					if i >= 10 { // the first ten come at once
						synctest.Sleep(second / 4)
					}
				}
				for _, w := range wait {
					w.mustEnd("a caller that has the time", time.Hour+3*second, c.want)
				}
				b.mustHaveStarted(0, 0, time.Hour)
			})
		})
	}
}

// Callers have waited for a minute, and a start is under way. It may be the one that they
// have waited for.
func TestTheMinuteIsOverDuringAStart(t *testing.T) {
	fails := behaviour{Hello: 5 * second, Before: "no message\n"}
	for _, c := range []struct {
		name   string
		worker behaviour // the one that is on its way then
		want   error
	}{
		{"it works", behaviour{Hello: 5 * second}, nil},
		{"it fails", fails, jshost.ErrUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, fails, fails, fails, fails, fails, fails, fails, c.worker)
				// The second death is after 10 s, so the minute is over after 70.
				half := second / 2
				b.call(t.Context(), openPage).mustEnd("the caller", 143*half, c.want)
				b.mustHaveStarted(0, 10*half, 21*half, 33*half, 47*half, 65*half, 91*half, 133*half)
			})
		})
	}
}

// CanStart is false exactly while the host turns away whoever has no time to wait. Others
// ask it for callers that the host does not see: those who wait for the work of another.
func TestCanStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exits := behaviour{Exits: true}
		b := newBench(t, exits, exits, behaviour{Hello: second, Takes: 5 * second, Dies: wire.OpOpenPage}, exits)
		check := func(when string, want bool) {
			t.Helper()
			if got := b.CanStart(); got != want {
				t.Errorf("%s CanStart gives %v, want %v", when, got, want)
			}
			if stays := !b.call(within(t, 59*second), solve).isOver(); stays != want {
				t.Errorf("%s a caller that has 59 s is not turned away: %v, want %v", when, stays, want)
			}
		}
		if !b.CanStart() {
			t.Error("before the first start CanStart gives false")
		}
		waits := b.call(t.Context(), openPage)
		check("between two starts", false)
		synctest.Sleep(second)
		check("before the worker says hello", false)
		synctest.Sleep(second)
		check("when it has not answered yet", true)
		synctest.Sleep(5 * second)
		check("when it has ended without an answer", false)

		// To the outage that worker was one of the others.
		waits.mustEnd("the caller without a deadline", 60*second, jshost.ErrUnavailable)
		half := second / 2
		b.mustHaveStarted(0, 0, half, 15*half, 19*half, 27*half, 43*half, 75*half)
	})
}

// Nobody has asked it for anything, and it is let go like any other. But it has lived
// until then, so workers can be started again. That is known at once, and not only when
// its process has ended.
func TestAWorkerThatWasStartedForNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exits := behaviour{Exits: true}
		b := newBench(t, exits, exits, behaviour{Hello: second, Stays: true}, exits, behaviour{})
		b.call(within(t, 5*second), openPage).mustEnd("the first caller", 0, jshost.ErrUnavailable)
		synctest.Sleep(second)
		b.call(within(t, 5*second), openPage).mustEnd("the second caller", second, jshost.ErrUnavailable)
		synctest.Sleep(30 * second)
		if !b.CanStart() {
			t.Error("CanStart gives false while a worker is there")
		}
		synctest.Sleep(2 * second)
		if !b.CanStart() {
			t.Error("the outage goes on after a worker that has lived until it was let go")
		}
		// It does not go by itself, and is killed after 5 s. The next death is the first
		// of a row again.
		b.call(within(t, 5*second), openPage).mustEnd("a caller that has 5 s", 37*second, nil)
		b.mustHaveStarted(0, 0, second, 37*second, 37*second)
	})
}

func TestAnAnswerEndsAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Exits: true}, behaviour{Exits: true}, behaviour{Dies: wire.OpSolve}, behaviour{Exits: true}, behaviour{})
		b.call(t.Context(), openPage).mustEnd("a page", second/2, nil)
		// This worker has answered, and the next death is the first of a row again. So
		// neither of them has anybody wait.
		b.call(t.Context(), solve).mustEnd("solving", second/2, jshost.ErrGone)
		if !b.CanStart() {
			t.Error("the outage goes on after an answer")
		}
		b.call(within(t, 5*second), openPage).mustEnd("a page after two deaths", second/2, nil)
		if !b.CanStart() {
			t.Error("two deaths with an answer between them count as an outage")
		}
		b.mustHaveStarted(0, 0, second/2, second/2, second/2)
	})
}

// Whether a caller has the time to wait is decided when its wait begins, and once. If it
// were asked again and again, the end of its wait would depend on what else happens.
func TestWhoMayWait(t *testing.T) {
	t.Run("when the outage begins", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			b := newBench(t, behaviour{Hello: 4 * second, Before: "no message\n"})
			has67 := b.call(within(t, 67*second), openPage) // the second death is after 8 s
			has69 := b.call(within(t, 69*second), openPage)
			has67.mustEnd("the caller that has 59 s left", 8*second, jshost.ErrUnavailable)
			has69.mustEnd("the caller that has 61 s left", 68*second, jshost.ErrUnavailable)
		})
	})
	t.Run("when its worker ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			b := newBench(t, behaviour{Exits: true}, behaviour{Exits: true}, behaviour{Takes: 2 * second, Dies: wire.OpOpenPage})
			b.call(within(t, 61*second), openPage).mustEnd("the caller that has 58.5 s left", 2500*time.Millisecond, jshost.ErrUnavailable)
		})
	})
}

func TestASlowStartIsWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Hello: 3 * second})
		b.call(within(t, 10*second), openPage).mustEnd("a caller that has 10 s", 3*second, nil)
		mustBeCalm(t, &b.log)
	})
}

// The start belongs to nobody. Whoever comes after a caller that has left finds it under
// way.
func TestAStartGoesOnWithoutItsCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Hello: 3 * second})
		b.call(within(t, second), openPage).mustEnd("the caller", second, context.DeadlineExceeded)
		synctest.Sleep(second)
		b.call(within(t, 5*second), openPage).mustEnd("the next caller", 3*second, nil)
		b.mustHaveStarted(0)
	})
}

func TestAWorkerThatSaysNoHello(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Mute: true}, behaviour{})
		b.call(t.Context(), openPage).mustEnd("a page", 30*second, nil)
		if lines := b.log.at("WARN"); len(lines) != 1 || !strings.HasSuffix(lines[0], "no hello in 30s") {
			t.Errorf("the log has the warnings %q, want one with the reason", lines)
		}
	})
}

// Something else can have the pipes of a worker, or the system does not end it. Nothing
// here waits for a pipe without an end, and the log says that the worker is still there.
func TestAWorkerThatIsHardToEnd(t *testing.T) {
	for _, c := range []struct {
		name   string
		worker behaviour
		ends   time.Duration
	}{
		{"something else has its pipes", behaviour{Held: true, Deaf: true}, 25 * second},
		{"the kill takes half a minute", behaviour{Survives: 30 * second, Stays: true, Silent: []string{wire.OpOpenPage}}, 50 * second},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, c.worker, behaviour{})
				late := b.call(t.Context(), openPage) // which has the worker killed after 20 s
				synctest.Sleep(24 * second)
				mustBeCalm(t, &b.log)
				synctest.Sleep(second)
				if lines := b.log.at("WARN"); len(lines) == 0 || !strings.Contains(lines[0], "still there") {
					t.Errorf("5 s after the kill the log has the warnings %q, want one that the worker is still there", lines)
				}
				late.mustEnd("the page", c.ends, ofKind(wire.KindTime))
				b.mustAsk(openPage)
				b.mustHaveStarted(0, c.ends)
				synctest.Sleep(time.Hour)
				if lines := b.log.at("WARN"); len(lines) != 2 {
					t.Errorf("the log has the warnings %q, want one that the worker is still there, and one for its end", lines)
				}
			})
		})
	}
}

// The process can come when nobody wants it any more. It must not stay.
func TestAStartThatTakesTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Starts: 40 * second, Stays: true, Held: true}, behaviour{})
		b.call(t.Context(), openPage).mustEnd("a page in the second worker", 45*second, nil)
		// It is told after 5 s that the start goes on, and once more when the process has
		// come, was killed, and something else still has its pipes 5 s later.
		var told []string
		for _, line := range b.log.at("WARN", "ERROR") {
			told = append(told, strings.TrimPrefix(line, "WARN [YouTubeHelper] the script worker "))
		}
		const still = "is still there 5s after it was killed"
		if want := []string{still, still, "ended reason=no hello in 30s"}; !slices.Equal(told, want) {
			t.Errorf("the log says %q, want %q", told, want)
		}

		b = newBench(t, behaviour{Starts: 10 * second, Stays: true})
		begun := b.now()
		waits := b.call(t.Context(), openPage)
		synctest.Sleep(3 * second)
		b.Close()
		waits.mustEnd("a page when Moombox closes", begun+3*second, jshost.ErrClosed)
		if took := b.now() - begun; took != 10*second || b.Running() {
			t.Errorf("Close returns after %v, and the worker runs: %v, want it to wait for the end of the worker", took, b.Running())
		}
	})
}

// A mistake in the code must not leave everybody waiting for ever.
func TestAStartThatPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Panics: true})
		b.call(within(t, 5*second), openPage).mustEnd("a caller", 0, jshost.ErrUnavailable)
		if lines := b.log.at("ERROR"); len(lines) != 2 || !strings.Contains(lines[0], "out of order") {
			t.Errorf("the log has the errors %q, want one with the panic for each start", lines)
		}
	})
}

// A caller that has left starts nothing any more.
func TestACallerWithoutTimeStartsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		b.call(ctx, openPage).mustEnd("the caller", 0, context.Canceled)
		b.mustHaveStarted()
	})
}

// An update has put the program of the next release there. Moombox restarts soon, and
// its jobs go on after that.
func TestAnotherReleaseHoldsTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Protocol: "2"})
		b.call(within(t, 10*second), openPage).mustEnd("a caller that has 10 s", 10*second, context.DeadlineExceeded)
		waits := b.call(t.Context(), openPage)
		synctest.Sleep(100 * second)
		late := b.call(t.Context(), solve)
		if !b.CanStart() {
			t.Error("an update that waits for its restart counts as an outage")
		}
		b.mustHaveStarted(0)
		waits.mustEnd("a caller that waits", 120*second, jshost.ErrUnavailable)
		late.mustEnd("one that came later", 120*second, jshost.ErrUnavailable)
		for _, word := range []string{"another release", "restart"} {
			if !strings.Contains(waits.err.Error(), word) {
				t.Errorf("the error is %v, want %q in it", waits.err, word)
			}
		}
		mustBeCalm(t, &b.log, "INFO")
		if lines := b.log.at("INFO"); len(lines) == 0 || !strings.HasSuffix(lines[0], "=9.9.9") {
			t.Errorf("the log has %q, want a line with the version of the other release", lines)
		}
	})
}

// The restart has not come. From here on this is an outage, and starts look whether
// Moombox's own program is back. The hello of one is enough to end it.
func TestAfterTheHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.turn = func(n int) behaviour {
			switch {
			case b.now() < 200*second:
				return behaviour{Protocol: "2"}
			case n == 9: // the first one after that
				return behaviour{Dies: wire.OpOpenPage}
			}
			return behaviour{}
		}
		b.call(within(t, second), openPage)
		synctest.Sleep(150 * second)
		if b.CanStart() {
			t.Error("after two minutes this is not an outage")
		}
		for b.now() < 200*second {
			b.call(t.Context(), openPage).mustEnd("a caller", b.now(), jshost.ErrUnavailable)
			synctest.Sleep(second)
		}
		// Waits of 0.5, 1, 2, 4, 8, 16 and 30 s, and somebody asks each second.
		b.mustHaveStarted(0, 150*second, 151*second, 152*second, 154*second, 158*second, 166*second, 182*second)
		synctest.Sleep(20 * second)
		b.call(within(t, 5*second), openPage).mustEnd("the caller that starts the right one", b.now(), jshost.ErrUnavailable)
		mustBeCalm(t, &b.log, "INFO")
		if lines := b.log.at("INFO"); len(lines) != 1 {
			t.Errorf("the log has %q, want one line for all starts of the other release", lines)
		}
		// Its death is the first of a row, so the next one is started at once.
		b.call(within(t, 5*second), openPage).mustEnd("the caller after that", b.now(), nil)
		if n := b.started(); n != 10 {
			t.Errorf("there have been %d workers, want 8 of the other release, one that dies and one that answers", n)
		}
	})
}

func TestTheReasonIsTheLatestOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Protocol: "2"}, behaviour{Exits: true, Stderr: "cut off\n"}, behaviour{Protocol: "2"})
		for _, c := range []struct {
			time time.Duration
			want string
		}{
			{time.Hour, "cut off"}, // the hold is over, and the second worker is no better
			{second, "cut off"},    // this one does not wait for the third
			{time.Hour, "another release"},
		} {
			if err := ask(within(t, c.time), b.Host, openPage); !errors.Is(err, jshost.ErrUnavailable) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("after %d workers the error is %v, want %q in it", b.started(), err, c.want)
			}
			synctest.Sleep(2 * second) // then the next start is due
		}
	})
}

// The program that did not work has been replaced. That is no reason to turn callers
// away: the restart that follows helps them.
func TestAnotherReleaseDuringAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, behaviour{Exits: true}, behaviour{Exits: true}, behaviour{Protocol: "2"})
		waits := b.call(t.Context(), openPage)
		synctest.Sleep(second)
		if !b.CanStart() {
			t.Error("an update that waits for its restart counts as an outage")
		}
		b.call(within(t, 5*second), openPage).mustEnd("a caller that has 5 s", 6*second, context.DeadlineExceeded)
		waits.mustEnd("a caller that waits", second/2+120*second, jshost.ErrUnavailable)
	})
}

func TestWhyAWorkerEnded(t *testing.T) {
	const token = "MnRoaXMvaXMrbWFkZS91cCthbmQvb25seS9hL3Rlc3Q" // made up
	for _, c := range []struct {
		name   string
		worker behaviour
		want   string
	}{
		{"a panic", behaviour{Stderr: "page.open panicked: this one lives on\ngoroutine 7 [running]:\n\npanic: out of order\n\ngoroutine 1 [running]:\n"}, "panic: out of order"},
		{"a fatal error", behaviour{Stderr: "a line\nfatal error: all goroutines are asleep - deadlock!\n"}, "fatal error: all goroutines are asleep - deadlock!"},
		{"no memory", behaviour{Stderr: "runtime: out of memory: cannot allocate 8192-byte block\nfatal error: out of memory\n"}, "runtime: out of memory: cannot allocate 8192-byte block"},
		{"a panic after a signal", behaviour{Stderr: "panic: out of order\n", Signal: "signal: aborted"}, "panic: out of order"},
		{"a signal", behaviour{Stderr: "a line\n", Signal: "signal: killed"}, "signal: killed"},
		{"an old release", behaviour{Stderr: "flag provided but not defined: -js-worker\nUsage of moombox:\n  -config string\n", Code: 2}, "flag provided but not defined: -js-worker"},
		{"an empty line first", behaviour{Stderr: "\r\n\n  reading the requests: a line is no message\r\n", Code: 1}, "reading the requests: a line is no message"},
		{"a line without an end", behaviour{Stderr: "no end", Code: 1}, "no end"},
		{"nothing said", behaviour{Code: 3}, "exit status 3"},
		{"a long line", behaviour{Stderr: strings.Repeat("ü", 100_000) + "\npanic: after it\n"}, "panic: after it"},
		{"a long line that does not begin like that", behaviour{Stderr: strings.Repeat("ü", 2<<10) + "panic: in 4 kB\n"}, strings.Repeat("ü", 300)},
		{"a very long reason", behaviour{Stderr: strings.Repeat("ü", 100_000)}, strings.Repeat("ü", 300)},
		{"a secret", behaviour{Stderr: "panic: no " + token + " here\n"}, "panic: no … here"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c.worker.Dies = wire.OpOpenPage
				b := newBench(t, c.worker)
				err := ask(t.Context(), b.Host, openPage)
				if want := jshost.ErrGone.Error() + ": " + c.want; err == nil || err.Error() != want {
					t.Errorf("the error is %v, want %s", err, want)
				}
				if lines := b.log.at("WARN"); len(lines) != 1 || !strings.HasSuffix(lines[0], "="+c.want) {
					t.Errorf("the log has the warnings %q, want one with %q", lines, c.want)
				}
			})
		})
	}
	t.Run("no program", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			b := newBench(t, behaviour{Missing: "fork/exec moombox: no such file"})
			err := ask(within(t, second), b.Host, openPage)
			if want := jshost.ErrUnavailable.Error() + ": fork/exec moombox: no such file"; err == nil || err.Error() != want {
				t.Errorf("the error is %v, want %s", err, want)
			}
			if lines := b.log.at("WARN"); len(lines) != 1 || !strings.HasSuffix(lines[0], "no such file") {
				t.Errorf("the log has the warnings %q, want one with the reason", lines)
			}
		})
	})
}

// Moombox asks for a worker every minute while an outage lasts, and that can be days. So the
// log warns when it begins and when its reason changes. The next outage is news again, also
// if it has the old reason.
func TestAnOutageWarnsOnceForEachReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blocked, gone := behaviour{Missing: "access is denied"}, behaviour{Missing: "no such file"}
		b := newBench(t, blocked, blocked, blocked, behaviour{}, blocked, blocked, blocked, gone, gone)
		b.mustOpenPage() // and with that the first outage is over
		synctest.Sleep(time.Hour)
		for range 4 {
			b.call(within(t, second), openPage).mustEnd("a caller", b.now(), jshost.ErrUnavailable)
			synctest.Sleep(time.Minute)
		}
		if n := b.started(); n != 9 {
			t.Errorf("there have been %d starts, want 9", n)
		}
		const warning = "WARN [YouTubeHelper] the script worker cannot be started reason="
		want := []string{warning + "access is denied", warning + "access is denied", warning + "no such file"}
		if lines := b.log.at("WARN"); !slices.Equal(lines, want) {
			t.Errorf("the log warns\n\t%s\nwant\n\t%s", strings.Join(lines, "\n\t"), strings.Join(want, "\n\t"))
		}
	})
}

// What writes that is no worker, or not one that is all right. It would stay, so it has
// to be ended.
func TestWhatIsNoMessage(t *testing.T) {
	for _, c := range []struct {
		name         string
		worker       behaviour
		inTheWarning string
	}{
		{"another program", behaviour{Before: "Welcome!\n"}, "no message"},
		{"an answer before hello", behaviour{Before: `{"ID":1}` + "\n"}, "hello"},
		{"after hello", behaviour{After: "out of order\n"}, "no message"},
		{"an endless line", behaviour{After: strings.Repeat(" ", 2*wire.MaxLine)}, "too large"},
		{"a huge attachment", behaviour{After: `{"ID":1,"Sizes":[99999999]}` + "\n"}, "too large"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c.worker.Silent = []string{wire.OpOpenPage}
				c.worker.Stays = true
				b := newBench(t, c.worker, behaviour{})
				b.call(t.Context(), openPage).mustEnd("a page", 0, nil)
				b.mustHaveStarted(0, 0)
				if lines := b.log.at("WARN"); len(lines) != 1 || !strings.Contains(lines[0], c.inTheWarning) {
					t.Errorf("the log has the warnings %q, want one that says %q", lines, c.inTheWarning)
				}
			})
		})
	}
}

func TestClose(t *testing.T) {
	for _, c := range []struct {
		name     string
		worker   behaviour
		requests []request
		starts   int
	}{
		{"requests under way and in the queue", behaviour{Takes: 10 * second}, []request{openPage, openPage, byPort, solve, load}, 1},
		{"a start under way", behaviour{Hello: 10 * second}, []request{openPage, solve}, 1},
		{"an outage", behaviour{Exits: true}, []request{openPage}, 4},
		{"an update", behaviour{Protocol: "2"}, []request{openPage}, 1},
		{"a worker that does not read", behaviour{Deaf: true}, []request{openPage, solve}, 1},
		{"nothing", behaviour{}, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t, c.worker)
				var calls []*call
				for _, r := range c.requests {
					calls = append(calls, b.call(t.Context(), r))
				}
				synctest.Sleep(3 * second)
				warnings := len(b.log.at("WARN"))
				b.Close()
				if b.Running() || b.now() != 3*second {
					t.Errorf("after Close, which took %v, a worker runs: %v, want none at once", b.now()-3*second, b.Running())
				}
				for i, r := range c.requests {
					calls[i].mustEnd(r.op, 3*second, jshost.ErrClosed)
				}
				b.call(t.Context(), openPage).mustEnd("a later call", 3*second, jshost.ErrClosed)
				b.Close()
				synctest.Sleep(time.Hour)
				if n := b.started(); n != c.starts {
					t.Errorf("%d workers were started, want %d and none after Close", n, c.starts)
				}
				if n := len(b.log.at("WARN")); n != warnings {
					t.Errorf("Close brings %d warnings, want none", n-warnings)
				}
			})
		})
	}
}

// Everything at once: many callers, of which some leave, and workers that end in every
// way there is. Each caller gets an answer. The bench sees to it that there is never more
// than one worker, and that none gets a request too early.
func TestManyCallersAndBadWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.turn = func(n int) behaviour {
			return []behaviour{
				{Takes: 3 * second},
				{Takes: 2 * second, Dies: wire.OpSolve},
				{Hello: second, Takes: 7 * second, Silent: []string{wire.OpPrepare}},
				{Exits: true},
				{Takes: 700 * time.Millisecond, Dies: wire.OpOpenPage},
				{Deaf: true},
				{After: "out of order\n"},
				{Takes: 11 * second, Stays: true},
				{Mute: true},
			}[n%9]
		}
		var callers sync.WaitGroup
		requests := []request{openPage, byPort, byEjs, load, solve}
		for i := range 400 {
			callers.Go(func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("panic: %v", r)
					}
				}()
				time.Sleep(time.Duration(i) * 977 * time.Millisecond)
				ctx := t.Context()
				if i%3 != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Duration(i%7+1)*17*second)
					defer cancel()
				}
				err := ask(ctx, b.Host, requests[i%len(requests)])
				switch {
				case err == nil, errors.Is(err, jshost.ErrGone), errors.Is(err, jshost.ErrUnavailable), kindOf(err) == wire.KindTime:
				case errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
				default:
					t.Errorf("caller %d gets the error %v", i, err)
				}
			})
		}
		callers.Wait()
		time.Sleep(time.Hour)
		synctest.Wait()
		if b.Running() {
			t.Error("a worker is left when all callers have gone")
		}
	})
}

// installed is a host as it is in the program: its workers are processes. They run this
// test program.
type installed struct {
	*jshost.Host
	processes
	log recorder
}

// newInstalled returns a host whose workers get these arguments.
func newInstalled(t *testing.T, args []string) *installed {
	t.Helper()
	return newInstalledWith(t, jshost.Options{Exe: jshost.SelfPath, Args: args, Idle: time.Minute})
}

func newInstalledWith(t *testing.T, o jshost.Options) *installed {
	t.Helper()
	i := &installed{processes: watchProcesses(t)}
	o.Logger = &i.log
	i.Host = jshost.New(o)
	t.Cleanup(i.Close)
	return i
}

// mustSay waits until the worker has written line to stderr.
func (i *installed) mustSay(line string) {
	i.t.Helper()
	for end := time.Now().Add(time.Minute); !slices.ContainsFunc(i.log.at("DEBUG"), func(l string) bool { return strings.HasSuffix(l, "="+line) }); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			i.t.Fatalf("the worker never says %q", line)
		}
	}
}

// inAHurry returns the context of a caller that does not wait if no worker can be
// started. So a test that is about something else says so at once.
func inAHurry(t *testing.T) context.Context { return within(t, 50*time.Second) }

// realWorker are the arguments of the real one.
var realWorker = []string{wire.Arg, wire.Protocol}

func TestAWorkerComesAndGoes(t *testing.T) {
	s := newInstalledWith(t, jshost.Options{Exe: jshost.SelfPath, Args: realWorker, Idle: 100 * time.Millisecond})
	if s.Running() || s.started() != 0 {
		t.Error("a worker runs before anybody has asked for anything")
	}
	for i := range 40 {
		// Nothing else that a real worker can be asked for takes so little.
		if _, err := s.SolvePlayer(inAHurry(t), "nobody has loaded it", nil, nil); kindOf(err) != wire.KindNotLoaded {
			t.Fatalf("call %d gives the error %v, want one of kind %s", i+1, err, wire.KindNotLoaded)
		}
		for end := time.Now().Add(time.Minute); s.Running(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the worker stays")
			}
		}
		if n, left := s.started(), s.left(); n != i+1 || len(left) != 0 {
			t.Fatalf("after call %d there have been %d workers, and %v still run", i+1, n, left)
		}
	}
	mustBeCalm(t, &s.log)
}

func TestManyCallersShareOneWorker(t *testing.T) {
	s := newInstalled(t, realWorker)
	var callers sync.WaitGroup
	for range 16 {
		callers.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panic: %v", r)
				}
			}()
			if _, err := s.SolvePlayer(inAHurry(t), "nobody has loaded it", nil, nil); kindOf(err) != wire.KindNotLoaded {
				t.Errorf("a call gives the error %v, want one of kind %s", err, wire.KindNotLoaded)
			}
		})
	}
	callers.Wait()
	if n := s.started(); n != 1 {
		t.Errorf("there have been %d workers, want one", n)
	}
}

// smallPlayer returns a player with the parts of YouTube's that count, and little else.
func smallPlayer(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "jsworker", "testdata", "synth_player.js"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// What the host sends is what the real worker takes, and the other way round.
func TestTheRealWorker(t *testing.T) {
	s := newInstalled(t, realWorker)
	ctx := inAHurry(t)
	raw := smallPlayer(t)
	for _, by := range []string{wire.ByPort, wire.ByEjs} {
		compiled, err := s.PreparePlayer(ctx, by, raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.LoadPlayer(ctx, by, compiled); err != nil {
			t.Fatal(err)
		}
		got, err := s.SolvePlayer(ctx, by, []string{"abcd"}, []string{"abcdef", "<&>"})
		want := wire.SolveOut{Sigs: map[string]string{"abcd": "dbca"}, Ns: map[string]string{"abcdef": "fedcba_n", "<&>": ">&<_n"}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("prepared by %s the player gives %v, %v, want %v", by, got, err, want)
		}
	}
	if raceEnabled {
		return // the page is too slow there
	}

	page, err := s.OpenPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in := wire.BotGuardIn{Program: "P", GlobalName: "standin", Binding: json.RawMessage(`{"e":"x"}`), Ytcfg: json.RawMessage(`{"EVENT_ID":"y"}`)}
	const script = `globalThis.standin={a:function(program,ready){ready(function(done,args){
		args[2].push(function(integrity){return function(b){return Uint8Array.from([integrity.length].concat(Array.from(b)))}});
		done(JSON.stringify([program,args[0],window.yt.config_.EVENT_ID]))
	})}}`
	answer, err := s.BotGuard(ctx, page, in, []byte(script))
	if want := `["P",{"e":"x"},"y"]`; err != nil || answer != want {
		t.Errorf("BotGuard answers %s, %v, want %s", answer, err, want)
	}
	made, err := s.MakeToken(ctx, page, base64.StdEncoding.EncodeToString([]byte("123")), "vid")
	if want := base64.URLEncoding.EncodeToString([]byte("\x03vid")); err != nil || made != want {
		t.Errorf("the token is %q, %v, want %q", made, err, want)
	}
	// Nobody waits until the page is closed, so what comes right after that may still
	// find it.
	s.ClosePage(page)
	for end := time.Now().Add(time.Minute); err == nil; _, err = s.MakeToken(ctx, page, "AAAA", "vid") {
		if time.Now().After(end) {
			t.Fatal("the page stays open")
		}
	}
	if kindOf(err) != wire.KindNotLoaded {
		t.Errorf("a token on the closed page gives the error %v, want one of kind %s", err, wire.KindNotLoaded)
	}
	mustBeCalm(t, &s.log)
}

// What Google's script does wrong costs its page and not the worker, unless it takes more
// memory than the whole worker may have.
func TestHostileScripts(t *testing.T) {
	if raceEnabled {
		t.Skip("the page is too slow under the race detector")
	}
	s := newInstalled(t, realWorker)
	for _, c := range []struct{ script, kind string }{
		{"(function f(){f()})()", wire.KindScript},
		{"var a=[];for(;;)a.push(new Array(1000).fill(1))", wire.KindMemory},
		{"for(;;){}", wire.KindTime},
		{"globalThis.standin={a:function(p,ready){ready(function(done,args){args[2].push(function(){});done('fine')})}}", ""},
	} {
		page, err := s.OpenPage(inAHurry(t))
		if err != nil {
			t.Fatal(err)
		}
		if page.Worker != 1 {
			t.Fatalf("before %s the worker was replaced", c.script)
		}
		_, err = s.BotGuard(inAHurry(t), page, wire.BotGuardIn{GlobalName: "standin", Ytcfg: json.RawMessage("{}")}, []byte(c.script))
		if kind := kindOf(err); kind != c.kind || kind == "" && err != nil {
			t.Errorf("%s gives the error %v, want one of kind %q", c.script, err, c.kind)
		}
	}
	mustBeCalm(t, &s.log)
}

// A worker that takes too much memory ends itself. Whoever has asked for the script that
// does it is told so after a second try, and nobody after that is worse off.
func TestAPlayerThatTakesTooMuchMemory(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector takes several times as much")
	}
	s := newInstalled(t, realWorker)
	// 10 KB of labels are enough. The port's parser keeps an error for each of them and
	// each around it, 1 GB in all.
	_, err := s.PreparePlayer(t.Context(), wire.ByPort, []byte(strings.Repeat("a:", 5000)))
	if want := jshost.ErrGone.Error() + ": fatal error: the script worker took "; !errors.Is(err, jshost.ErrGone) || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("the player gives the error %v, want %s…", err, want)
	}
	if n, left := s.started(), s.left(); n != 2 || len(left) != 0 {
		t.Errorf("there have been %d workers, and %v still run, want two and none", n, left)
	}
	// Two in a row have died without an answer, so the next one is started half a second
	// later. A caller that has the time does not notice.
	if _, err := s.PreparePlayer(t.Context(), wire.ByPort, smallPlayer(t)); err != nil {
		t.Errorf("the next player gives the error %v", err)
	}
	if n := s.started(); n != 3 {
		t.Errorf("there have been %d workers, want three", n)
	}
}

func TestCloseEndsTheProcess(t *testing.T) {
	s := newInstalled(t, standInArgs(behaviour{Stays: true, Says: "asked", Silent: []string{wire.OpSolve}}))
	under := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		under <- ask(inAHurry(t), s.Host, solve)
	}()
	s.mustSay("asked")
	if len(s.left()) != 1 {
		t.Fatal("no process runs")
	}
	s.Close()
	if left := s.left(); len(left) != 0 {
		t.Errorf("after Close the processes %v run", left)
	}
	if err := <-under; !errors.Is(err, jshost.ErrClosed) {
		t.Errorf("a request that runs ends with %v, want %v", err, jshost.ErrClosed)
	}
	if err := ask(inAHurry(t), s.Host, openPage); !errors.Is(err, jshost.ErrClosed) || s.started() != 1 {
		t.Errorf("a later call ends with %v after %d starts, want %v and no other start", err, s.started(), jshost.ErrClosed)
	}
	mustBeCalm(t, &s.log)
}

// The same as in TestWhyAWorkerEnded, but from a real process.
func TestWhyAProcessEnded(t *testing.T) {
	for _, c := range []struct {
		name   string
		worker behaviour
		want   string
	}{
		{"a panic", behaviour{Stderr: "a line\npanic: out of order\n\ngoroutine 1 [running]:\n", Code: 2}, "panic: out of order"},
		{"nothing said", behaviour{Code: 3}, "exit status 3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.worker.Dies = wire.OpSolve
			s := newInstalled(t, standInArgs(c.worker))
			err := ask(inAHurry(t), s.Host, solve)
			if want := jshost.ErrGone.Error() + ": " + c.want; err == nil || err.Error() != want {
				t.Errorf("the error is %v, want %s", err, want)
			}
		})
	}
	t.Run("killed from outside", func(t *testing.T) {
		s := newInstalled(t, standInArgs(behaviour{Says: "asked", Silent: []string{wire.OpSolve}}))
		gone := make(chan error, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panic: %v", r)
				}
			}()
			gone <- ask(inAHurry(t), s.Host, solve)
		}()
		s.mustSay("asked")
		process, err := os.FindProcess(s.left()[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := process.Kill(); err != nil {
			t.Fatal(err)
		}
		want := jshost.ErrGone.Error() + ": signal: killed"
		if runtime.GOOS == "windows" { // which has no signals, so this looks for what the worker has said
			want = jshost.ErrGone.Error() + ": asked"
		}
		if err := <-gone; err == nil || err.Error() != want {
			t.Errorf("the error is %v, want %s", err, want)
		}
	})
}

// The worker is gone, but a program that it has started still has one of its pipes. The
// real one starts none.
func TestSomethingElseHasThePipes(t *testing.T) {
	workers := watchProcesses(t)
	var hosts sync.WaitGroup
	begun := time.Now()
	for _, pipe := range []string{"stdout", "stderr"} {
		h := jshost.New(jshost.Options{Exe: jshost.SelfPath, Args: standInArgs(behaviour{Leaves: pipe}), Idle: time.Minute, Logger: &recorder{}})
		if err := ask(inAHurry(t), h, openPage); err != nil {
			t.Fatal(err)
		}
		hosts.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panic: %v", r)
				}
			}()
			h.Close()
		})
	}
	hosts.Wait()
	// Each of the two programs goes by itself a minute after its start.
	left := workers.left()
	if took := time.Since(begun); len(left) != 2 || took > 40*time.Second {
		t.Errorf("after %v two hosts are closed, and the processes %v run, want the two that were left behind", took, left)
	}
	for _, pid := range left {
		if process, err := os.FindProcess(pid); err == nil {
			process.Kill()
		}
	}
	for end := time.Now().Add(time.Minute); len(workers.left()) != 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTheEnvironment(t *testing.T) {
	kept := []string{"_MOOMBOX_CHILD", "_MOOMBOX_LAUNCHER_VERSION", "MOOMBOX_PPROF", "PATH"} // from the worker
	path := os.Getenv("PATH")
	for _, name := range kept {
		t.Setenv(name, path)
	}
	if runtime.GOOS == "windows" { // where it is the same variable under its usual name
		os.Unsetenv("PATH")
		kept[3] = "Path"
	}
	t.Setenv("Path", path) // elsewhere it is another one, which stays like everything else
	t.Setenv("MOOMBOX_NO_TUI", "1")
	t.Setenv("JSHOST_TEST_VALUE", "ü = \"x\"")
	s := newInstalled(t, standInArgs(behaviour{Tells: "environment"}))
	got, err := s.PreparePlayer(inAHurry(t), wire.ByPort, nil)
	if err != nil {
		t.Fatal(err)
	}
	seen, all := strings.Split(string(got), "\n"), os.Environ()
	for _, v := range all {
		name, _, _ := strings.Cut(v, "=")
		if sees := slices.Contains(seen, v); sees == slices.Contains(kept, name) {
			t.Errorf("the worker sees %s as it is: %v, want %v", name, sees, !sees)
		}
	}
	if len(seen) != len(all)-len(kept) {
		t.Errorf("of %d variables the worker sees %d, want all but %d", len(all), len(seen), len(kept))
	}
}

// On Linux the worker is started from /proc/self/exe, which would tell nobody what it is.
func TestTheNameInTheProcessList(t *testing.T) {
	s := newInstalled(t, standInArgs(behaviour{Tells: "name"}))
	got, err := s.PreparePlayer(inAHurry(t), wire.ByPort, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := os.Executable(); string(got) != want {
		t.Errorf("the worker's name is %s, want %s", got, want)
	}
}

// copyProgram puts a copy of this test program at path.
func copyProgram(t *testing.T, path string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(exe)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o755)
	}
	if err == nil {
		err = os.WriteFile(path, program, 0o755)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestAnOddInstallPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Jürgen's moom box", "Moombox.exe")
	copyProgram(t, path)
	s := newInstalledWith(t, jshost.Options{Exe: func() (string, error) { return path, nil }, Args: realWorker, Idle: time.Minute})
	if _, err := s.SolvePlayer(inAHurry(t), "nobody has loaded it", nil, nil); kindOf(err) != wire.KindNotLoaded {
		t.Errorf("a worker from %s gives the error %v, want one of kind %s", path, err, wire.KindNotLoaded)
	}
}

// moombox is a Moombox of its own, in a process that a test has started.
func moombox(what string) int {
	var log recorder
	h := jshost.New(jshost.Options{Exe: jshost.SelfPath, Args: standInArgs(behaviour{Stays: true, Tells: "terminal"}), Idle: time.Hour, Logger: &log})
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if what == "in a terminal" {
		if !sharesTerminal(os.Getpid()) {
			fmt.Println("this has no terminal")
			return 1
		}
		whose, err := h.PreparePlayer(ctx, wire.ByPort, nil)
		fmt.Println("the worker has", string(whose), err)
		return 0
	}
	if what == "updated" {
		// An update renames the program, and a moment later the new one is there. On
		// Linux the old one can even be gone.
		exe, err := os.Executable()
		if err == nil && runtime.GOOS == "windows" {
			err = os.Rename(exe, exe+".old")
			time.AfterFunc(20*time.Millisecond, func() { os.Rename(exe+".old", exe) })
		} else if err == nil {
			err = os.Remove(exe)
		}
		if err != nil {
			fmt.Println(err)
			return 1
		}
	}
	if _, err := h.OpenPage(ctx); err != nil {
		fmt.Println(err)
		return 1
	}
	if lines := log.at("INFO", "WARN", "ERROR"); len(lines) != 0 {
		fmt.Println(lines)
		return 1
	}
	fmt.Println("a worker runs")
	if what == "updated" {
		return 0
	}
	time.Sleep(time.Hour) // until somebody ends this
	return 0
}

func TestNoWorkerOutlivesMoombox(t *testing.T) {
	workers := watchProcesses(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Its worker does not end with its input. So it has to be ended.
	parent := exec.Command(exe, moomboxArg, "killed")
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	kill := sync.OnceFunc(func() {
		parent.Process.Kill()
		parent.Wait()
	})
	t.Cleanup(kill)
	if line, err := bufio.NewReader(stdout).ReadString('\n'); line != "a worker runs\n" {
		t.Fatalf("the other Moombox says %q, %v", line, err)
	}
	if len(workers.left()) != 1 {
		t.Fatal("its worker is not there")
	}
	kill()
	for end := time.Now().Add(3 * time.Second); len(workers.left()) != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("its worker is still there after 3 s")
		}
	}
}

// Moombox shuts down in order when somebody presses Ctrl+C. A worker that got it too
// would be gone at once, which looks like a crash.
func TestACtrlCDoesNotReachTheWorker(t *testing.T) {
	watchProcesses(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parent := exec.Command(exe, moomboxArg, "in a terminal")
	giveTerminal(parent)
	if said, err := parent.Output(); err != nil || string(said) != "the worker has its own <nil>\n" {
		t.Errorf("a Moombox in a terminal says %q, %v", said, err)
	}
}

func TestAnUpdateTakesTheProgramAway(t *testing.T) {
	watchProcesses(t)
	path := filepath.Join(t.TempDir(), "Moombox.exe")
	copyProgram(t, path)
	if said, err := exec.Command(path, moomboxArg, "updated").Output(); err != nil || string(said) != "a worker runs\n" {
		t.Errorf("a Moombox whose program was taken away says %q, %v", said, err)
	}
}
