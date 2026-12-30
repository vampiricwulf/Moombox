package potoken

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// TestMain runs the package's tests through treeguard.Run, which fails the run when they
// leave a file in this directory. For the live test the program is also the script worker.
func TestMain(m *testing.M) {
	if jsworker.Requested(os.Args) {
		os.Exit(jsworker.Main("live test", os.Args))
	}
	os.Exit(treeguard.Run(m))
}

// From nothing to a token. The page and the homepage are waited for side by side, and
// BotGuard gets what the homepage has.
func TestAToken(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.host.takes["open"], w.web.takes["homepage"] = 5*time.Second, 5*time.Second
		start := time.Now()
		w.wantToken(t, "a mint", "video", false)
		if took := time.Since(start); took > 6*time.Second {
			t.Errorf("it took %v, want less than 6 s: the page and the homepage take 5 s each", took)
		}
		w.wantHost(t, "a mint", "open 1.1", "run 1.1 homepage 1", "token 1.1")
		w.wantWeb(t, "a mint", "homepage", "interpreter", "GenerateIT")
		if _, page := w.host.open(t); page.in.GlobalName != "trayride" || string(page.in.Ytcfg) != settingsOf(1) {
			t.Errorf("BotGuard gets %+v, want the name and the settings that homepage 1 has", page.in)
		}
	})
}

// Ten recordings that begin together, as after a restart, share one homepage and one
// BotGuard run.
func TestManyBindings(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		var all []chan struct{}
		for i := range 10 {
			all = append(all, beside(t, func() { w.wantToken(t, "at once", fmt.Sprintf("video%d", i), false) }))
		}
		w.maker.HoldsMinter() // the race detector sees whether it looks without the lock
		for _, done := range all {
			<-done
		}
		want := []string{"open 1.1", "run 1.1 homepage 1"}
		for range 10 {
			want = append(want, "token 1.1")
		}
		w.wantHost(t, "ten at once", want...)
		w.wantWeb(t, "ten at once", "homepage", "interpreter", "GenerateIT")
	})
}

// The worker leaves when it has nothing to do, and its page with it. The maker finds that out
// with the next mint, so nearly every one begins like that. It still has both of its
// attempts with new pages, and the homepage is not loaded again for them.
func TestAHeldPageIsNoAttempt(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(h *fakeHost)
		want []string
	}{
		"the worker has left": {func(h *fakeHost) {
			h.workerEnds()
			h.fails["run 2.1"] = errWorkerGone
		}, []string{"open 2.1", "run 2.1 homepage 1", "open 3.1", "run 3.1 homepage 1", "token 3.1"}},
		"it takes too long": {func(h *fakeHost) { // on a new page that would end the mint
			h.fails["token 1.1"] = wire.NewError(wire.KindTime, "making the token did not finish")
			h.fails["run 1.2"] = errNoFunction
		}, []string{"token 1.1", "open 1.2", "run 1.2 homepage 1", "open 1.3", "run 1.3 homepage 1", "token 1.3"}},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.wantToken(t, "the first mint", "video", false)
				w.host.did, w.web.did = nil, nil
				c.set(w.host)
				w.wantToken(t, "the next mint", "video", false)
				w.wantHost(t, "the next mint", c.want...)
				w.wantWeb(t, "the next mint", "GenerateIT")
			})
		})
	}
}

// A fresh token comes from a BotGuard run that began after its caller had asked. Who had to
// wait for others can use what they have brought about in that time.
func TestFreshTokens(t *testing.T) {
	// ask asks for a fresh token beside the test, a while from now, for somebody who has 45 s.
	// If there is a refused one, the link that carried it is reported before that.
	ask := func(t *testing.T, w *world, after time.Duration, binding, refused string) (done chan struct{}) {
		return beside(t, func() {
			time.Sleep(after)
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			if refused != "" {
				w.refused(refused, 2*time.Minute)
			}
			if _, err := w.maker.Mint(ctx, binding, true); err != nil {
				t.Errorf("%s: Mint gives %v, want a token", binding, err)
			}
		})
	}
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"asked after the run began": func(t *testing.T, w *world) {
			first := ask(t, w, 0, "first", "") // whose run begins when the homepage has come, after 0.4 s
			second := ask(t, w, 500*time.Millisecond, "second", "")
			third := ask(t, w, 510*time.Millisecond, "third", "")
			<-first
			<-second
			<-third
			w.wantHost(t, "all", "open 1.1", "run 1.1 homepage 1", "token 1.1",
				"close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2", "token 1.2")
		},
		"ten links refused at once": func(t *testing.T, w *world) {
			refused := w.wantToken(t, "the token that YouTube will refuse", "video", false)
			time.Sleep(2 * time.Minute)
			w.host.did, w.web.did = nil, nil
			w.host.takes["run"] = 5 * time.Second
			var all []chan struct{}
			for i := range 10 {
				all = append(all, ask(t, w, time.Duration(i)*90*time.Millisecond, fmt.Sprint("recording ", i), refused))
			}
			for _, done := range all {
				<-done
			}
			// The run of the first is not kept, because the others report their links during it.
			// That of the second is for all who are left. Both come by the other route than the
			// one whose tokens were refused.
			want := []string{"close 1.1", "open 1.2", "run 1.2 homepage 2", "token 1.2", "close 1.2", "open 1.3", "run 1.3 homepage 2"}
			for range 9 {
				want = append(want, "token 1.3")
			}
			w.wantHost(t, "all ten", want...)
			w.wantWeb(t, "all ten", "homepage", "att/log", "att/log")
		},
	})
}

// An integrity token is good for as long as the answer says, by the clock on the wall, and
// for an hour if the answer says nothing that can be right.
func TestTheIntegrityTokensLife(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(web *fakeWeb)
		want time.Duration
	}{
		"half an hour by GenerateIT": {func(web *fakeWeb) { web.life = "1800" }, 30 * time.Minute},
		"half an hour by att/log": {func(web *fakeWeb) {
			web.life = "1800"
			web.instead["GenerateIT"] = status(500)
		}, 30 * time.Minute},
		"nothing": {func(web *fakeWeb) {
			web.instead["GenerateIT"] = text(`["SECRET integrity token by GenerateIT for 1.1"]`)
		}, time.Hour},
		"zero": {func(web *fakeWeb) { web.life = "0" }, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				c.set(w.web)
				w.wantToken(t, "the first mint", "video", false)
				w.host.did = nil
				page, _ := w.host.open(t)

				w.sleep(c.want - time.Second) // the few milliseconds that the tokens take come to that
				w.wantToken(t, "just before the end", "video", false)
				w.wantHost(t, "just before the end", "token "+page)
				w.sleep(time.Second)
				if w.maker.HoldsMinter() {
					t.Error("after the end the maker holds a minter")
				}
			})
		})
	}
}

// One mint works at a time. The others wait as long as their own contexts allow, and only
// a caller with little time gives up when no worker can be started.
func TestWaitingForTheTurn(t *testing.T) {
	// mint asks for a token beside the test, for a caller with this much time, or with no
	// deadline if that is 0. It returns where the outcome goes.
	type outcome struct {
		at  time.Duration
		err error
	}
	mint := func(t *testing.T, w *world, start time.Time, limit time.Duration) <-chan outcome {
		over := make(chan outcome, 1)
		beside(t, func() {
			ctx := t.Context()
			if limit > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, limit)
				defer cancel()
			}
			_, err := w.maker.Mint(ctx, "video", false)
			over <- outcome{time.Since(start), err}
		})
		synctest.Wait()
		return over
	}
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"an outage": func(t *testing.T, w *world) {
			w.host.takes["run"] = 30 * time.Second
			start := time.Now()
			all := map[string]<-chan outcome{"the one that works": mint(t, w, start, 0)}
			all["one that had 90 s"] = mint(t, w, start, 90*time.Second) // which is asked once whether it may wait
			short := mint(t, w, start, 70*time.Second)                   // enough when it comes
			time.Sleep(15 * time.Second)
			w.host.outageBegins()
			if o := <-short; !errors.Is(o.err, jshost.ErrUnavailable) || o.at < 15*time.Second || o.at > 15*time.Second+200*time.Millisecond {
				t.Errorf("one that had 70 s gets %v after %v, want ErrUnavailable when the outage begins", o.err, o.at)
			}
			time.Sleep(20 * time.Second)
			w.host.outageEnds()
			for who, over := range all {
				if o := <-over; o.err != nil {
					t.Errorf("%s gets %v after %v, want a token when the outage is over", who, o.err, o.at)
				}
			}
		},
		"the time of one that waits is over": func(t *testing.T, w *world) {
			w.host.takes["run"] = 8 * time.Second
			start := time.Now()
			first := mint(t, w, start, 0)
			waiting := mint(t, w, start, 3*time.Second)
			if o := <-waiting; o.err != context.DeadlineExceeded || o.at != 3*time.Second {
				t.Errorf("a caller with 3 s left gets %v after %v, want its context's error after 3 s", o.err, o.at)
			}
			if o := <-first; o.err != nil {
				t.Errorf("the one that works gets %v, want a token", o.err)
			}
		},
		"in the order in which they came": func(t *testing.T, w *world) {
			w.host.takes["run"] = 5 * time.Second
			start := time.Now()
			first := mint(t, w, start, 0)
			hurried := mint(t, w, start, 30*time.Second) // looks again and again whether it still should wait
			time.Sleep(50 * time.Millisecond)
			second := mint(t, w, start, 0)
			third := mint(t, w, start, 30*time.Second)
			var last time.Duration
			for i, over := range []<-chan outcome{first, hurried, second, third} {
				o := <-over
				if o.err != nil || o.at <= last {
					t.Errorf("caller %d gets %v after %v, want a token after the one before it (%v)", i, o.err, o.at, last)
				}
				last = o.at
			}
		},
	})
}

// A caller can leave at any moment. It gets its context's error at once and leaves no page
// open. What it has brought about stays, and the other route is not tried for it. (One whose
// time is only running out is another matter for the routes: TestTheTimeOfTheFirstRoute.)
func TestACallerThatLeaves(t *testing.T) {
	for name, c := range map[string]struct {
		slow string   // the step in which it leaves
		next []string // what the host is asked for by the next mint
	}{
		"while BotGuard runs":            {"run", []string{"open 1.2", "run 1.2 homepage 1", "token 1.2"}},
		"while Google gives its token":   {"GenerateIT", []string{"open 1.2", "run 1.2 homepage 1", "token 1.2"}},
		"while the page makes its token": {"token", []string{"token 1.1"}}, // which is no fault of the page
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.host.takes[c.slow], w.web.takes[c.slow] = 5*time.Second, 5*time.Second
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(3*time.Second, cancel)
				start := time.Now()
				if _, err := w.maker.Mint(ctx, "video", false); err != context.Canceled || time.Since(start) != 3*time.Second {
					t.Errorf("Mint gives %v after %v, want the context's error after 3 s", err, time.Since(start))
				}
				w.wantNoPageLeft(t)
				w.host.did = nil
				w.wantToken(t, "the next mint", "video", false)
				w.wantHost(t, "the next mint", c.next...)
				if w.web.count("homepage") != 1 || w.web.count("att/log") != 0 {
					t.Errorf("requests for %q, want one for the homepage and none for att/log", w.web.did)
				}
			})
		})
	}
}

// A mistake of Moombox's own in a mint goes on to its caller, who catches it. So the page has
// to be closed, and the next mint has to get its turn, or one mistake would cost all tokens.
func TestAPanicInAMint(t *testing.T) {
	for name, c := range map[string]struct {
		panics string
		held   bool     // whether there is a minter already
		host   []string // what the host was asked for when it is over
	}{
		"while BotGuard runs":           {"run 1.1", false, []string{"open 1.1", "run 1.1 homepage 1", "close 1.1"}},
		"while the held page makes one": {"token 1.1", true, []string{"token 1.1", "close 1.1"}},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				if c.held {
					w.wantToken(t, "the first mint", "video", false)
					w.host.did = nil
				}
				w.host.panics = c.panics
				func() {
					defer func() {
						if recover() == nil {
							t.Error("the caller does not hear of the panic")
						}
					}()
					w.maker.Mint(t.Context(), "video", false)
				}()
				w.wantHost(t, "the mint", c.host...)
				w.wantToken(t, "the next mint", "video", false)
			})
		})
	}
}
