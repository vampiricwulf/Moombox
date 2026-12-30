package potoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/httpx/httpxtest"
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

// From nothing to a token. The page and the homepage are asked for at the same moment, and
// each step gets what the ones before it gave.
func TestAToken(t *testing.T) {
	for name, c := range map[string]struct{ page, homepage, both time.Duration }{
		"the page takes longer":     {5 * time.Second, time.Second, 5 * time.Second},
		"the homepage takes longer": {time.Second, 3 * time.Second, 4 * time.Second}, // and Google's script one more
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.host.takes = map[string]time.Duration{"open": c.page, "run": time.Second, "token": time.Second}
				w.web.takes = map[string]time.Duration{"homepage": c.homepage, "interpreter": time.Second, "GenerateIT": time.Second}
				start := time.Now()
				token, err := w.maker.Mint(t.Context(), "video", false)
				if want := "SECRET token for video with SECRET integrity token by GenerateIT for 1.1"; err != nil || token != want {
					t.Errorf("Mint gives %q, %v, want %q", token, err, want)
				}
				if took, want := time.Since(start), c.both+3*time.Second; took != want {
					t.Errorf("it took %v, want %v", took, want)
				}
				w.wantHost(t, "a token", "open 1.1", "run 1.1 homepage 1", "token 1.1")
				w.wantWeb(t, "a token", "homepage", "interpreter", "GenerateIT")

				_, page := w.host.open(t)
				in := page.in
				if in.Program != "SECRET program 1" || in.GlobalName != "trayride" || in.Binding != nil || string(in.Ytcfg) != settingsOf(1) {
					t.Errorf("BotGuard gets %+v, want what homepage 1 has, and no binding", in)
				}
				if page.interpreter != "SECRET script a" {
					t.Errorf("BotGuard gets the script %q, want the one that the homepage names", page.interpreter)
				}
				var body []string
				if err := json.Unmarshal(w.web.last["GenerateIT"].body, &body); err != nil || !slices.Equal(body, []string{"O43z0dpjhgX20SCx4KAo", page.answer}) {
					t.Errorf("GenerateIT gets %q, want the request key and BotGuard's answer", body)
				}
				if !w.log.has("route=GenerateIT", "lifetime=12h0m0s", "dataAge="+(c.both+2*time.Second).String(),
					"page="+c.page.String(), "botguard=1s", "exchange=1s") || !w.log.has("homepage", "took="+(c.homepage+time.Second).String()) {
					t.Errorf("the log lacks the route, or how long something took: %q", w.log.lines)
				}
			})
		})
	}
}

// Ten recordings that begin together, as after a restart, share one homepage and one
// BotGuard run. So does whoever comes later.
func TestManyBindings(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		var all []chan struct{}
		for i := range 10 {
			all = append(all, beside(t, func() { w.wantToken(t, "at once", fmt.Sprintf("video%d", i), false) }))
		}
		for _, done := range all {
			<-done
		}
		want := []string{"open 1.1", "run 1.1 homepage 1"}
		for range 10 {
			want = append(want, "token 1.1")
		}
		w.wantHost(t, "ten at once", want...)
		w.wantWeb(t, "ten at once", "homepage", "interpreter", "GenerateIT")

		time.Sleep(time.Hour)
		w.wantToken(t, "an hour later", "visitor", false)
		w.wantHost(t, "an hour later", "token 1.1")
		w.wantWeb(t, "an hour later")
	})
}

// A page that is lost, or that gives no function for tokens, says nothing about the next
// one. So a mint starts over once, from the same homepage.
func TestALostWorker(t *testing.T) {
	noFunction := wire.NewError(wire.KindScript, "no token function")
	notOpen := wire.NewError(wire.KindNotLoaded, "the page is not open")
	first := []string{"open 1.1", "run 1.1 homepage 1"}
	for name, c := range map[string]struct {
		fails map[string]error
		then  []string // what the host is asked for after first
		want  error    // nil: there is a token
	}{
		"the worker ends while BotGuard runs": {
			map[string]error{"run 1.1": errWorkerGone},
			[]string{"open 2.1", "run 2.1 homepage 1", "token 2.1"}, nil},
		"the worker ends while it makes the token": {
			map[string]error{"token 1.1": errWorkerGone},
			[]string{"token 1.1", "open 2.1", "run 2.1 homepage 1", "token 2.1"}, nil},
		"BotGuard gives no function": {
			map[string]error{"run 1.1": noFunction},
			[]string{"open 1.2", "run 1.2 homepage 1", "token 1.2"}, nil},
		"the function gives no token": {
			map[string]error{"token 1.1": noFunction},
			[]string{"token 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2"}, nil},
		"the page is closed when BotGuard is to run": {
			map[string]error{"run 1.1": notOpen},
			[]string{"open 1.2", "run 1.2 homepage 1", "token 1.2"}, nil},
		"the page is closed when it is to make the token": {
			map[string]error{"token 1.1": notOpen},
			[]string{"token 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2"}, nil},

		"the worker ends twice": {
			map[string]error{"run 1.1": errWorkerGone, "run 2.1": errWorkerGone},
			[]string{"open 2.1", "run 2.1 homepage 1"}, jshost.ErrGone},
		"two different troubles": {
			map[string]error{"token 1.1": errWorkerGone, "run 2.1": noFunction},
			[]string{"token 1.1", "open 2.1", "run 2.1 homepage 1"}, noFunction},
		"BotGuard takes too long": {
			map[string]error{"run 1.1": wire.NewError(wire.KindTime, "asking BotGuard did not finish")}, nil, &wire.Error{}},
		"BotGuard takes too much memory": {
			map[string]error{"run 1.1": wire.NewError(wire.KindMemory, "asking BotGuard took too much memory")}, nil, &wire.Error{}},
		"the token takes too long": {
			map[string]error{"token 1.1": wire.NewError(wire.KindTime, "making the token did not finish")}, []string{"token 1.1"}, &wire.Error{}},
		"Moombox closes": {
			map[string]error{"run 1.1": jshost.ErrClosed}, nil, jshost.ErrClosed},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.host.fails = c.fails
				if c.want == nil {
					w.wantToken(t, "a mint", "video", false)
				} else if err := w.wantNoToken(t, "a mint", false); !isLike(err, c.want) {
					t.Errorf("the error is %v, want %v in it", err, c.want)
				} else if w.maker.HoldsMinter() {
					t.Error("the maker holds a minter whose page has failed")
				}
				w.wantHost(t, "a mint", append(slices.Clone(first), c.then...)...)

				// Whatever it was, the next one finds a page that works.
				w.wantToken(t, "the next mint", "video", false)
				if w.web.count("homepage") != 1 {
					t.Errorf("%d requests for the homepage, want one", w.web.count("homepage"))
				}
			})
		})
	}
}

// isLike reports whether want is in err, or for a *wire.Error whether there is any.
func isLike(err, want error) bool {
	if _, ok := errors.AsType[*wire.Error](want); ok {
		_, ok = errors.AsType[*wire.Error](err)
		return ok
	}
	return errors.Is(err, want)
}

// A page that does not even open is another matter: it is the host that tries that again
// when its worker ends, and all pages are opened in the same way.
func TestAPageThatDoesNotOpen(t *testing.T) {
	for name, c := range map[string]struct {
		fails map[string]error
		want  error
		host  []string
	}{
		"the page's scripts fail": {
			map[string]error{"open 1.1": wire.NewError(wire.KindScript, "TypeError: no")}, nil, []string{"open 1.1"}},
		"it takes too long": {
			map[string]error{"open 1.1": wire.NewError(wire.KindTime, "opening the page did not finish")}, nil, []string{"open 1.1"}},
		"no worker can be started": {
			map[string]error{"open 1.1": fmt.Errorf("%w: exit status 1", jshost.ErrUnavailable)}, jshost.ErrUnavailable, []string{"open 1.1"}},
		"Moombox closes": {
			map[string]error{"open 1.1": jshost.ErrClosed}, jshost.ErrClosed, []string{"open 1.1"}},
		"the workers end": {
			map[string]error{"open 1.1": errWorkerGone, "open 2.1": errWorkerGone}, jshost.ErrGone, []string{"open 1.1", "open 2.1"}},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.host.fails = c.fails
				err := w.wantNoToken(t, "a mint", false)
				if c.want != nil && !errors.Is(err, c.want) {
					t.Errorf("the error is %v, want %v in it", err, c.want)
				}
				w.wantHost(t, "a mint", c.host...)
			})
		})
	}
}

// The worker leaves when it has nothing to do, and its page with it. The maker finds that out
// with the next mint, so nearly every one begins like that. It still has both of its
// attempts with new pages.
func TestAHeldPageIsNoAttempt(t *testing.T) {
	noFunction := wire.NewError(wire.KindScript, "no token function")
	for name, c := range map[string]struct {
		set   func(h *fakeHost)
		held  []string // what the host is asked for with the page that is held
		pages []string // that are opened after that
	}{
		"the worker has left": {
			func(h *fakeHost) { h.workerEnds() }, nil, []string{"2.1", "2.2"}},
		"it gives no token any more": {
			func(h *fakeHost) { h.fails["token 1.1"] = noFunction }, []string{"token 1.1"}, []string{"1.2", "1.3"}},
		"it takes too long": {
			func(h *fakeHost) {
				h.fails["token 1.1"] = wire.NewError(wire.KindTime, "making the token did not finish")
			},
			[]string{"token 1.1"}, []string{"1.2", "1.3"}},
	} {
		first, second := c.pages[0], c.pages[1]
		for _, works := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, and the second new page works: %v", name, works), func(t *testing.T) {
				inWorld(t, func(t *testing.T, w *world) {
					w.wantToken(t, "the first mint", "video", false)
					w.host.did = nil
					c.set(w.host)
					if !w.maker.HoldsMinter() {
						t.Error("the maker knows what has become of the page, but nobody has told it")
					}
					want := append(slices.Clone(c.held), "open "+first, "run "+first+" homepage 1", "open "+second, "run "+second+" homepage 1")
					w.host.fails["run "+first] = noFunction
					if works {
						want = append(want, "token "+second)
						w.wantToken(t, "the next mint", "video", false)
					} else {
						w.host.fails["run "+second] = noFunction
						w.wantNoToken(t, "the next mint", false)
						if w.maker.HoldsMinter() {
							t.Error("the maker holds a minter whose page has failed")
						}
					}
					w.wantHost(t, "the next mint", want...)
				})
			})
		}
	}
	t.Run("Moombox closes", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.host.did = nil
			w.host.fails["token 1.1"] = jshost.ErrClosed
			if err := w.wantNoToken(t, "the next mint", false); !errors.Is(err, jshost.ErrClosed) {
				t.Errorf("the error is %v, want jshost.ErrClosed in it", err)
			}
			w.wantHost(t, "the next mint", "token 1.1") // and no new page
		})
	})
}

// A fresh token comes from a BotGuard run that began after its caller had asked. Who had to
// wait for others can use what they have brought about in that time.
func TestFreshTokens(t *testing.T) {
	// ask asks for a fresh token beside the test, a while from now, and checks its run. If
	// there is a refused one, the link that carried it is reported before that.
	ask := func(t *testing.T, w *world, after time.Duration, binding, refused string) (done chan struct{}) {
		return beside(t, func() {
			time.Sleep(after)
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			if refused != "" {
				w.refused(refused, 2*time.Minute)
			}
			asked := time.Now()
			token, err := w.maker.Mint(ctx, binding, true)
			if err != nil || !strings.HasPrefix(token, "SECRET token for "+binding+" ") {
				t.Errorf("%s: Mint gives %q, %v, after %v, want a token for it", binding, token, err, time.Since(asked))
				return
			}
			page := token[strings.LastIndex(token, " ")+1:]
			w.host.mu.Lock()
			defer w.host.mu.Unlock()
			if began := w.host.began[page]; began.Before(asked) {
				t.Errorf("%s: the token comes from page %s, whose run began %v before anybody asked for the token", binding, page, asked.Sub(began))
			}
		})
	}
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"one after the other": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", true)
			w.wantHost(t, "the first mint", "open 1.1", "run 1.1 homepage 1", "token 1.1")
			w.wantToken(t, "a fresh one", "video", true)
			w.wantHost(t, "a fresh one", "close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2")
			w.wantToken(t, "an ordinary one", "video", false)
			w.wantHost(t, "an ordinary one", "token 1.2")
			w.wantWeb(t, "all", "homepage", "interpreter", "GenerateIT", "GenerateIT")
		},
		"asked before the run began": func(t *testing.T, w *world) {
			first := ask(t, w, 0, "first", "") // whose run begins when the homepage has come, after 0.4 s
			second := ask(t, w, 200*time.Millisecond, "second", "")
			<-first
			<-second
			w.wantHost(t, "both", "open 1.1", "run 1.1 homepage 1", "token 1.1", "token 1.1")
		},
		"asked after the run began": func(t *testing.T, w *world) {
			first := ask(t, w, 0, "first", "")
			second := ask(t, w, 500*time.Millisecond, "second", "")
			third := ask(t, w, 510*time.Millisecond, "third", "")
			<-first
			<-second
			<-third
			w.wantHost(t, "all", "open 1.1", "run 1.1 homepage 1", "token 1.1",
				"close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2", "token 1.2")
		},
		"behind an ordinary one": func(t *testing.T, w *world) {
			// It makes a token with the minter that was there, and brings about no run.
			w.wantToken(t, "the first mint", "video", false)
			w.host.did = nil
			w.host.takes["token"] = time.Second
			ordinary := beside(t, func() { w.wantToken(t, "an ordinary one", "ordinary", false) })
			<-ask(t, w, 500*time.Millisecond, "fresh", "")
			<-ordinary
			w.wantHost(t, "both", "token 1.1", "close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2")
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

// An integrity token is good for as long as the answer says, by the clock on the wall.
func TestTheIntegrityTokensLife(t *testing.T) {
	for name, c := range map[string]struct {
		life string // as JSON
		want time.Duration
	}{
		"half an hour":             {"1800", 30 * time.Minute},
		"half an hour, as text":    {`"1800"`, 30 * time.Minute},
		"half a second more":       {"1800.5", 30*time.Minute + 500*time.Millisecond},
		"nothing":                  {"null", time.Hour},
		"zero":                     {"0", time.Hour},
		"less than zero":           {"-5", time.Hour},
		"something else":           {`{"SECRET":1}`, time.Hour},
		"longer than time can say": {"1000000000000000000000", time.Hour},
	} {
		for _, by := range []route{generateIT, attLog} {
			t.Run(fmt.Sprintf("%s by %s", name, by), func(t *testing.T) {
				inWorld(t, func(t *testing.T, w *world) {
					w.web.life = c.life
					if by == attLog {
						w.web.instead["GenerateIT"] = status(500)
					}
					w.wantToken(t, "the first mint", "video", false)
					w.host.did = nil
					page, _ := w.host.open(t)

					w.sleep(c.want - time.Second) // the few milliseconds that the tokens take come to that
					w.wantToken(t, "just before the end", "video", false)
					w.wantHost(t, "just before the end", "token "+page)
					if !w.maker.HoldsMinter() {
						t.Error("just before the end the maker holds no minter")
					}
					w.sleep(time.Second)
					if w.maker.HoldsMinter() {
						t.Error("after the end the maker holds a minter")
					}
					w.wantToken(t, "after the end", "video", false)
					if got := w.host.did; len(got) < 2 || got[0] != "close "+page || !strings.HasPrefix(got[1], "open ") {
						t.Errorf("after the end the host was asked for %q, want a new page in the place of the old one", got)
					}
				})
			})
		}
	}
	t.Run("an answer without a lifetime", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.web.instead["GenerateIT"] = text(`["SECRET integrity token by GenerateIT for 1.1"]`)
			w.wantToken(t, "a mint", "video", false)
			w.sleep(time.Hour - time.Second)
			if !w.maker.HoldsMinter() {
				t.Error("after less than an hour the maker holds no minter")
			}
			w.sleep(time.Second)
			if w.maker.HoldsMinter() {
				t.Error("after an hour the maker holds a minter")
			}
		})
	})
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
			start := time.Now()
			w.host.outageBegins()
			all := map[string]<-chan outcome{"the one that works": mint(t, w, start, 0)}
			all["one without a deadline"] = mint(t, w, start, 0)
			hurried := mint(t, w, start, 45*time.Second)
			all["one with 70 s"] = mint(t, w, start, 70*time.Second) // which is asked once whether it may wait
			if o := <-hurried; !errors.Is(o.err, jshost.ErrUnavailable) || o.at > 200*time.Millisecond {
				t.Errorf("one with 45 s gets %v after %v, want ErrUnavailable at once", o.err, o.at)
			}
			time.Sleep(40 * time.Second)
			w.host.outageEnds()
			for who, over := range all {
				if o := <-over; o.err != nil {
					t.Errorf("%s gets %v after %v, want a token when the outage is over", who, o.err, o.at)
				}
			}
		},
		"an outage that begins later": func(t *testing.T, w *world) {
			w.host.takes["run"] = 30 * time.Second
			start := time.Now()
			all := map[string]<-chan outcome{"the one that works": mint(t, w, start, 0)}
			all["one that had 90 s"] = mint(t, w, start, 90*time.Second)
			short := mint(t, w, start, 70*time.Second) // enough when it comes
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
		"the maker passes CanStart on": func(t *testing.T, w *world) {
			w.host.outageBegins()
			if w.maker.CanStart() {
				t.Error("in an outage CanStart is true")
			}
			w.host.outageEnds()
			if !w.maker.CanStart() {
				t.Error("after the outage CanStart is false")
			}
		},
		"little time, but there is a worker": func(t *testing.T, w *world) {
			w.host.takes["run"] = 8 * time.Second
			start := time.Now()
			first := mint(t, w, start, 0)
			hurried := mint(t, w, start, 20*time.Second)
			if o := <-hurried; o.err != nil {
				t.Errorf("a caller with 20 s left gets %v after %v, want a token", o.err, o.at)
			}
			<-first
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
			w.wantHost(t, "both", "open 1.1", "run 1.1 homepage 1", "token 1.1")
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
		"the one that works leaves": func(t *testing.T, w *world) {
			w.host.takes["run"] = 5 * time.Second
			start := time.Now()
			first := mint(t, w, start, 2*time.Second)
			second := mint(t, w, start, 0)
			if o := <-first; o.err != context.DeadlineExceeded {
				t.Errorf("the first one gets %v, want its context's error", o.err)
			}
			if o := <-second; o.err != nil {
				t.Errorf("the second one gets %v, want a token", o.err)
			}
			w.wantHost(t, "both", "open 1.1", "run 1.1 homepage 1", "close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2")
			w.wantWeb(t, "both", "homepage", "interpreter", "GenerateIT")
		},
		"a caller that has gone already": func(t *testing.T, w *world) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			for range 20 { // a select would choose at random
				if _, err := w.maker.Mint(ctx, "video", false); err != context.Canceled {
					t.Fatalf("it gets %v, want its context's error", err)
				}
			}
			w.wantHost(t, "it")
			w.wantWeb(t, "it")
		},
	})
}

// A caller can leave at any moment. It gets its context's error at once and leaves no page
// open (inWorld looks for one). What does not depend on it goes on. (One whose time is only
// running out is another matter for the routes: TestTheTimeOfTheFirstRoute.)
func TestACallerThatLeaves(t *testing.T) {
	for name, c := range map[string]struct {
		slow string   // the step in which it leaves
		next []string // what the host is asked for by the next mint
	}{
		"while the page opens":            {"open", []string{"open 1.2", "run 1.2 homepage 1", "token 1.2"}},
		"while the homepage loads":        {"homepage", []string{"open 1.2", "run 1.2 homepage 1", "token 1.2"}},
		"while BotGuard runs":             {"run", []string{"open 1.2", "run 1.2 homepage 1", "token 1.2"}},
		"while Google gives its token":    {"GenerateIT", []string{"open 1.2", "run 1.2 homepage 1", "token 1.2"}},
		"while the page makes its token":  {"token", []string{"token 1.1"}}, // which is no fault of the page
		"while Google sends a long token": {"GenerateIT, the end", []string{"open 1.2", "run 1.2 homepage 1", "token 1.2"}},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.web.takes["homepage"], w.host.takes["open"] = time.Millisecond, time.Millisecond
				switch c.slow {
				case "open", "run", "token":
					w.host.takes[c.slow] = 5 * time.Second
				case "homepage", "GenerateIT":
					w.web.takes[c.slow] = 5 * time.Second
				default:
					w.web.instead["GenerateIT"] = func(rw http.ResponseWriter, r *http.Request) {
						rw.Write([]byte("["))
						<-r.Context().Done()
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(3*time.Second, cancel)
				start := time.Now()
				if _, err := w.maker.Mint(ctx, "video", false); err != context.Canceled || time.Since(start) != 3*time.Second {
					t.Errorf("Mint gives %v after %v, want the context's error after 3 s", err, time.Since(start))
				}
				w.settle(10 * time.Second)
				w.wantNoPageLeft(t)
				w.host.did = nil
				clear(w.web.instead)
				w.wantToken(t, "the next mint", "video", false)
				w.wantHost(t, "the next mint", c.next...)
				if n := w.web.count("homepage"); n != 1 {
					t.Errorf("%d requests for the homepage, want one, because a load goes on without its caller", n)
				}
			})
		})
	}
}

// Whoever tells the maker something, or asks it something, is not held up by a mint, which
// can take a minute. The mint goes on. But what it makes is not kept when somebody has had
// the minter let go meanwhile.
func TestNobodyWaitsForAMint(t *testing.T) {
	for name, c := range map[string]struct {
		call func(m *Maker)
		kept bool
	}{
		"Drop":        {(*Maker).Drop, false},
		"LinkRefused": {func(m *Maker) { m.LinkRefused("", time.Time{}, time.Time{}) }, false},
		"HoldsMinter": {func(m *Maker) { m.HoldsMinter() }, true},
		"CanStart":    {func(m *Maker) { m.CanStart() }, true},
	} {
		for _, step := range []string{"open", "homepage", "interpreter", "run", "GenerateIT", "token"} {
			t.Run(name+" during "+step, func(t *testing.T) {
				inWorld(t, func(t *testing.T, w *world) {
					w.host.takes[step], w.web.takes[step] = 5*time.Second, 5*time.Second
					done := beside(t, func() { w.wantToken(t, "the mint", "video", false) })
					time.Sleep(3 * time.Second)
					start := time.Now()
					c.call(w.maker)
					if took := time.Since(start); took != 0 {
						t.Errorf("%s takes %v", name, took)
					}
					select {
					case <-done:
						t.Error("the mint was over before that")
					default:
					}
					<-done
					if held := w.maker.HoldsMinter(); held != c.kept {
						t.Errorf("after the mint HoldsMinter gives %v, want %v", held, c.kept)
					}
				})
			})
		}
	}
}

// Drop and LinkRefused close the page at once.
func TestWhatIsLetGo(t *testing.T) {
	for name, letGo := range map[string]func(m *Maker){"Drop": (*Maker).Drop, "LinkRefused": func(m *Maker) { m.LinkRefused("", time.Time{}, time.Time{}) }} {
		t.Run(name, func(t *testing.T) {
			eachInWorld(t, map[string]func(t *testing.T, w *world){
				"when nobody mints": func(t *testing.T, w *world) {
					letGo(w.maker) // with nothing there
					if w.maker.HoldsMinter() {
						t.Error("before the first mint the maker holds a minter")
					}
					w.wantToken(t, "the first mint", "video", false)
					if !w.maker.HoldsMinter() {
						t.Error("after a mint the maker holds no minter")
					}
					w.host.did = nil
					letGo(w.maker)
					w.wantHost(t, name, "close 1.1")
					if w.maker.HoldsMinter() {
						t.Errorf("after %s the maker holds a minter", name)
					}
					w.wantToken(t, "the next mint", "video", false)
					w.wantHost(t, "the next mint", "open 1.2", "run 1.2 homepage 1", "token 1.2")
				},
				"while the held page makes a token": func(t *testing.T, w *world) {
					w.wantToken(t, "the first mint", "video", false)
					w.host.did = nil
					w.host.takes["token"] = 2 * time.Second
					done := beside(t, func() { w.wantToken(t, "the mint", "video", false) })
					time.Sleep(time.Second)
					letGo(w.maker)
					<-done
					w.wantHost(t, "the mint", "token 1.1", "close 1.1")
					if w.maker.HoldsMinter() {
						t.Errorf("a minter from before %s is held", name)
					}
				},
			})
		})
	}
}

// A mistake of Moombox's own in a mint goes on to its caller, who catches it. So the page has
// to be closed, and the next mint has to get its turn, or one mistake would cost all tokens.
func TestAPanicInAMint(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(w *world)
		held bool     // whether there is a minter already
		host []string // what the host was asked for when it is over
	}{
		"while the page opens":                 {func(w *world) { w.host.panics = "open 1.1" }, false, []string{"open 1.1"}},
		"while BotGuard runs":                  {func(w *world) { w.host.panics = "run 1.1" }, false, []string{"open 1.1", "run 1.1 homepage 1", "close 1.1"}},
		"while the first token is made":        {func(w *world) { w.host.panics = "token 1.1" }, false, []string{"open 1.1", "run 1.1 homepage 1", "token 1.1", "close 1.1"}},
		"while the held page makes one":        {func(w *world) { w.host.panics = "token 1.1" }, true, []string{"token 1.1", "close 1.1"}},
		"while the integrity token is fetched": {func(w *world) { w.web.panics = "GenerateIT" }, false, []string{"open 1.1", "run 1.1 homepage 1", "close 1.1"}},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				if c.held {
					w.wantToken(t, "the first mint", "video", false)
					w.host.did = nil
				}
				c.set(w)
				func() {
					defer func() {
						if recover() == nil {
							t.Error("the caller does not hear of the panic")
						}
					}()
					w.maker.Mint(t.Context(), "video", false)
				}()
				w.wantHost(t, "the mint", c.host...)
				if w.maker.HoldsMinter() {
					t.Error("the maker holds a minter that a panic has left behind")
				}

				w.settle(time.Second) // the homepage may still be loading
				w.host.panics, w.web.panics = "", ""
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				if _, err := w.maker.Mint(ctx, "video", false); err != nil {
					t.Errorf("the next mint gives %v, want a token", err)
				}
			})
		})
	}
}

// Every test sees to it that no secret gets into the log (fakeLog) or into an error
// (wantNoToken). This one goes through whatever else can fail, with secrets and addresses
// in the texts that the maker is given.
func TestTheLogKeepsSecrets(t *testing.T) {
	for name, set := range map[string]func(w *world){
		"nothing goes wrong":           func(w *world) {},
		"the homepage is none":         func(w *world) { w.web.instead["homepage"] = text("SECRET ytcfg.set({SECRET}) window.ytAtN({SECRET})") },
		"the homepage fails":           func(w *world) { w.web.instead["homepage"] = fails(500, "SECRET") },
		"no connection for the script": func(w *world) { w.web.broken["interpreter"] = httpxtest.BrokenConnection() },
		"the script is refused":        func(w *world) { w.web.instead["interpreter"] = fails(403, "SECRET") },
		"no route connects": func(w *world) {
			w.web.broken["GenerateIT"], w.web.broken["att/log"] = httpxtest.BrokenConnection(), httpxtest.NoSuchName()
		},
		"the routes answer with errors": func(w *world) { w.web.noRoute(fails(400, "SECRET")) },
		"the routes answer nonsense":    func(w *world) { w.web.noRoute(text(`{"SECRET":["SECRET"`)) },
		"the routes answer other types": func(w *world) { w.web.noRoute(text(`{"integrityToken":"SECRET"}`)) },
		"the routes lead elsewhere":     func(w *world) { w.web.noRoute(redirect("https://SECRET:SECRET@example.com/SECRET?SECRET")) },
		"BotGuard fails": func(w *world) {
			w.host.fails["run 1.1"] = wire.NewError(wire.KindTime, "asking BotGuard did not finish")
		},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				set(w)
				for _, fresh := range []bool{false, true} {
					if token, err := w.maker.Mint(t.Context(), "video", fresh); err != nil {
						wantHarmless(t, err.Error())
						if token != "" {
							t.Errorf("there is an error and a token: %v, %s", err, token)
						}
					}
					w.anyLinkRefused()
					time.Sleep(time.Minute)
				}
				if url, err := w.maker.PlayerURL(t.Context()); err != nil {
					wantHarmless(t, err.Error())
				} else if url == "" {
					t.Error("PlayerURL gives neither an address nor an error")
				}
				if len(w.log.lines) == 0 {
					t.Error("nothing was logged")
				}
			})
		})
	}
}
