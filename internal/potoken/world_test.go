package potoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// world is what a Maker has around it: the script worker's host, and YouTube and Google on
// the network. They behave as the real ones do and note what they are asked for.
//
// Whatever must not get into the log has the word SECRET in it.
type world struct {
	maker *Maker
	host  *fakeHost
	web   *fakeWeb
	log   *fakeLog
	slept atomic.Int64 // for how long the clock on the wall has gone on without the timers
}

// inWorld runs a test in a bubble, where time passes only when everybody waits. What every
// test has to leave behind is checked here.
func inWorld(t *testing.T, test func(t *testing.T, w *world)) {
	synctest.Test(t, func(t *testing.T) {
		w := &world{host: newFakeHost(t), web: newFakeWeb(t), log: &fakeLog{t: t, route: generateIT}}
		w.host.asked = func() { w.wantUnlocked(t) }
		w.web.asked, w.log.asked = w.host.asked, w.host.asked
		w.maker = New(w.host, &http.Client{Transport: w.web}, w.log)
		clock := w.maker.now
		w.maker.now = func() time.Time { return clock().Add(time.Duration(w.slept.Load())) }
		defer func() {
			w.settle(time.Minute)
			w.wantNoPageLeft(t)
			w.wantRouteInLog(t)
		}()
		test(t, w)
	})
}

// eachInWorld runs each of these tests in a world of its own.
func eachInWorld(t *testing.T, tests map[string]func(t *testing.T, w *world)) {
	for name, test := range tests {
		t.Run(name, func(t *testing.T) { inWorld(t, test) })
	}
}

// settle lets time pass for what goes on when its callers have gone.
func (w *world) settle(d time.Duration) {
	time.Sleep(d)
	synctest.Wait() // which the race detector knows about, unlike a sleep
}

// sleep puts the PC to sleep: the clock on the wall goes on, and no timer does.
func (w *world) sleep(d time.Duration) { w.slept.Add(int64(d)) }

// wantUnlocked fails the test if the maker holds its lock while it waits for somebody.
// Drop, LinkRefused and HoldsMinter would hang as long.
func (w *world) wantUnlocked(t *testing.T) {
	for range 1_000_000 {
		if w.maker.mu.TryLock() {
			w.maker.mu.Unlock()
			return
		}
		runtime.Gosched() // somebody else has it, for a moment
	}
	t.Error("the maker holds its lock while it waits for somebody")
}

// wantNoPageLeft fails the test if a page is open that the maker does not know of. It would
// stay as long as the worker does.
func (w *world) wantNoPageLeft(t *testing.T) {
	w.maker.mu.Lock()
	defer w.maker.mu.Unlock()
	w.host.mu.Lock()
	defer w.host.mu.Unlock()
	for p := range w.host.pages {
		if w.maker.minter == nil || w.maker.minter.page != p {
			t.Errorf("page %s is still open, and nobody has it", pageName(p))
		}
	}
}

// wantRouteInLog fails the test if somebody who reads the log would take another route for
// the current one. When links are refused, that is the first question.
func (w *world) wantRouteInLog(t *testing.T) {
	w.maker.mu.Lock()
	defer w.maker.mu.Unlock()
	w.log.mu.Lock()
	defer w.log.mu.Unlock()
	if w.log.route != w.maker.route {
		t.Errorf("by the log the current route is %s, and it is %s", w.log.route, w.maker.route)
	}
}

// wantToken makes a token.
func (w *world) wantToken(t *testing.T, when, binding string, fresh bool) (token string) {
	t.Helper()
	token, err := w.maker.Mint(t.Context(), binding, fresh)
	if err != nil || !strings.HasPrefix(token, "SECRET token for "+binding+" ") {
		t.Errorf("%s: Mint gives %q, %v, want a token for %s", when, token, err, binding)
	}
	return token
}

// judged is how old a link is when YouTube looks at its token, as far as we know. From then
// on it looks at every request.
const judged = 45 * time.Second

// refused tells the maker of a refused link that is so old. It has had its token from the
// beginning.
func (w *world) refused(token string, age time.Duration) {
	began := w.maker.now().Add(-age)
	w.maker.LinkRefused(token, began, began)
}

// anyLinkRefused tells the maker of a refused link with a token that it does not know, for
// the tests in which it does not matter which one it was.
func (w *world) anyLinkRefused() { w.refused("SECRET token from before the start", judged) }

// wantNoToken asks for a token that cannot be made, and returns the error.
func (w *world) wantNoToken(t *testing.T, when string, fresh bool) error {
	t.Helper()
	token, err := w.maker.Mint(t.Context(), "video", fresh)
	if err == nil || token != "" {
		t.Fatalf("%s: Mint gives %q, %v, want an error", when, token, err)
	}
	wantHarmless(t, err.Error())
	return err
}

// wantHost checks what the host was asked for since the last time.
func (w *world) wantHost(t *testing.T, when string, want ...string) {
	t.Helper()
	w.host.mu.Lock()
	defer w.host.mu.Unlock()
	if !slices.Equal(w.host.did, want) {
		t.Errorf("%s: the host was asked for %q, want %q", when, w.host.did, want)
	}
	w.host.did = nil
}

// wantWeb checks which requests were made since the last time.
func (w *world) wantWeb(t *testing.T, when string, want ...string) {
	t.Helper()
	w.web.mu.Lock()
	defer w.web.mu.Unlock()
	if !slices.Equal(w.web.did, want) {
		t.Errorf("%s: requests for %q, want %q", when, w.web.did, want)
	}
	w.web.did = nil
}

// beside runs f beside the test. The channel is closed when f is done.
func beside(t *testing.T, f func()) (done chan struct{}) {
	done = make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		f()
	}()
	return done
}

// harmful is what may be in no log line and in no error: a secret, or an address.
var harmful = regexp.MustCompile(`SECRET|://|/js/|\.js|\d+\.\d+\.\d+\.\d+|:443`)

func wantHarmless(t *testing.T, text string) {
	t.Helper()
	if harmful.MatchString(text) {
		t.Errorf("a secret or an address is in %q", text)
	}
}

// fakeLog fails the test when there is a secret or an address in a line, and when a line is
// above Debug, unless the test expects it or it says that the current route has changed.
type fakeLog struct {
	t     *testing.T
	asked func() // called for every line: a terminal can take its time

	mu     sync.Mutex
	errors int   // how many lines at Error the test still expects
	route  route // the current one, by what the log has said
}

func (l *fakeLog) Debug(msg string, args ...any) {
	l.asked()
	for _, arg := range args {
		msg += fmt.Sprintf(" %+v", arg)
	}
	wantHarmless(l.t, msg)
}

func (l *fakeLog) Info(msg string, args ...any) {
	if len(args) != 6 || args[0] != "was" || args[2] != "now" {
		l.tooLoud(msg, args)
		return
	}
	l.Debug(msg, args...)
	l.mu.Lock()
	defer l.mu.Unlock()
	if args[1] != l.route || args[3] == l.route {
		l.t.Errorf("the log says %s %v, when the current route is %s", msg, args, l.route)
	}
	l.route, _ = args[3].(route)
}

func (l *fakeLog) Warn(msg string, args ...any) { l.tooLoud(msg, args) }

func (l *fakeLog) Error(msg string, args ...any) {
	l.mu.Lock()
	l.errors--
	expected := l.errors >= 0
	l.mu.Unlock()
	if !expected {
		l.tooLoud(msg, args)
	}
}

func (l *fakeLog) tooLoud(msg string, args []any) {
	l.t.Errorf("a line above Debug: %s %v", msg, args)
}

// fakeHost is the host of the script worker. What it does for the maker is noted with the
// page: "run 2.1" is for BotGuard on the first page of the second worker.
type fakeHost struct {
	t     *testing.T
	asked func() // called whenever somebody asks for something that takes time

	mu     sync.Mutex
	worker int
	gone   chan struct{} // closed when this worker ends
	opened int           // how many pages this worker has opened
	pages  map[jshost.PageID]*fakePage
	did    []string
	takes  map[string]time.Duration // how long "open", "run" and "token" take
	fails  map[string]error         // what goes wrong, by its note
	panics string                   // the note of what has a mistake of Moombox's own in it
	outage chan struct{}            // nil while workers can be started; closed when they can be again
	since  time.Time                // when the outage began
}

// fakePage is an open page.
type fakePage struct {
	in          wire.BotGuardIn // what BotGuard was given
	interpreter string
	ran         bool
	answer      string
}

// fakeAnswer is what BotGuard's answer has in it here. From the real one nobody can tell.
type fakeAnswer struct {
	Page    jshost.PageID
	Program string
	Binding json.RawMessage `json:",omitempty"`
}

const answerMark = "SECRET answer "

var (
	errWorkerGone = fmt.Errorf("%w: exit status 2", jshost.ErrGone)
	errNoStart    = fmt.Errorf("%w: exit status 1", jshost.ErrUnavailable)
	errNoFunction = wire.NewError(wire.KindScript, "no token function")
	errTooLong    = wire.NewError(wire.KindTime, "asking BotGuard did not finish")
)

func newFakeHost(t *testing.T) *fakeHost {
	return &fakeHost{
		t:      t,
		worker: 1,
		gone:   make(chan struct{}),
		pages:  map[jshost.PageID]*fakePage{},
		takes:  map[string]time.Duration{"open": 100 * time.Millisecond, "run": 200 * time.Millisecond, "token": 10 * time.Millisecond},
		fails:  map[string]error{},
	}
}

func pageName(p jshost.PageID) string { return fmt.Sprintf("%d.%d", p.Worker, p.Page) }

// open returns the page that is open, with its name. There is never more than one.
func (h *fakeHost) open(t *testing.T) (string, *fakePage) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for p, page := range h.pages {
		return pageName(p), page
	}
	t.Fatal("no page is open")
	return "", nil
}

// workerEnds ends the worker, and with it all of its pages.
func (h *fakeHost) workerEnds() {
	h.mu.Lock()
	defer h.mu.Unlock()
	close(h.gone)
	h.gone = make(chan struct{})
	h.worker++
	h.opened = 0
	clear(h.pages)
}

// outageBegins ends the worker, and none can be started until outageEnds.
func (h *fakeHost) outageBegins() {
	h.workerEnds()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.outage, h.since = make(chan struct{}), time.Now()
}

func (h *fakeHost) outageEnds() {
	h.mu.Lock()
	defer h.mu.Unlock()
	close(h.outage)
	h.outage = nil
}

func (h *fakeHost) CanStart() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.outage == nil
}

// awaitStart waits for a worker as the real host does: a caller without the time for it is
// turned away at once, and any other a minute after the beginning of the outage.
func (h *fakeHost) awaitStart(ctx context.Context) error {
	h.mu.Lock()
	outage, since := h.outage, h.since
	h.mu.Unlock()
	if outage == nil {
		return nil
	}
	if jshost.MayWait(ctx) {
		select {
		case <-outage:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(since.Add(time.Minute))):
		}
	}
	return errNoStart
}

// work notes what the worker does on a page, and lets the time pass that it takes.
func (h *fakeHost) work(ctx context.Context, doing string, p jshost.PageID, detail string) error {
	what := doing + " " + pageName(p)
	h.mu.Lock()
	h.did = append(h.did, what+detail)
	takes, gone, err, panics := h.takes[doing], h.gone, h.fails[what], h.panics == what
	h.mu.Unlock()
	if panics {
		panic("a mistake in " + what)
	}
	select {
	case <-time.After(takes):
	case <-gone:
		return errWorkerGone
	case <-ctx.Done():
		return ctx.Err()
	}
	if errors.Is(err, jshost.ErrGone) {
		h.workerEnds()
	} else if err != nil { // the worker closes a page on which something has failed
		h.mu.Lock()
		delete(h.pages, p)
		h.mu.Unlock()
	}
	return err
}

func (h *fakeHost) OpenPage(ctx context.Context) (jshost.PageID, error) {
	h.asked()
	if err := h.awaitStart(ctx); err != nil {
		return jshost.PageID{}, err
	}
	h.mu.Lock()
	h.opened++
	p := jshost.PageID{Worker: h.worker, Page: h.opened}
	for open := range h.pages {
		h.t.Errorf("page %s is opened while %s is still open", pageName(p), pageName(open))
	}
	h.mu.Unlock()
	if err := h.work(ctx, "open", p, ""); err != nil {
		return jshost.PageID{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pages[p] = &fakePage{}
	return p, nil
}

// page returns an open page, or what the real host says to one that is not.
func (h *fakeHost) page(p jshost.PageID) (*fakePage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p.Worker != h.worker {
		return nil, fmt.Errorf("%w: the page was in an earlier one", jshost.ErrGone)
	}
	if page := h.pages[p]; page != nil {
		return page, nil
	}
	return nil, wire.NewError(wire.KindNotLoaded, "the page is not open")
}

func (h *fakeHost) BotGuard(ctx context.Context, p jshost.PageID, in wire.BotGuardIn, interpreter []byte) (string, error) {
	h.asked()
	page, err := h.page(p)
	if err != nil {
		return "", err
	}
	if page.ran {
		return "", wire.NewError(wire.KindRequest, "BotGuard has already run on this page")
	}
	page.ran, page.in, page.interpreter = true, in, string(interpreter)
	number := in.Program[strings.LastIndex(in.Program, " ")+1:]
	if err := h.work(ctx, "run", p, " homepage "+number); err != nil {
		return "", err
	}
	if !strings.HasPrefix(page.interpreter, "SECRET script ") { // but the page of a filter, say
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.pages, p)
		return "", wire.NewError(wire.KindScript, "SyntaxError: unexpected token in expression: '<'")
	}
	answer, err := json.Marshal(fakeAnswer{p, in.Program, in.Binding})
	if err != nil {
		h.t.Errorf("the binding %s is no JSON", in.Binding)
	}
	page.answer = answerMark + string(answer)
	return page.answer, nil
}

func (h *fakeHost) MakeToken(ctx context.Context, p jshost.PageID, integrityToken, binding string) (string, error) {
	h.asked()
	page, err := h.page(p)
	if err != nil {
		return "", err
	}
	if page.answer == "" || integrityToken == "" {
		return "", wire.NewError(wire.KindRequest, "BotGuard has not run on this page, or the integrity token is empty")
	}
	if !strings.HasSuffix(integrityToken, " for "+pageName(p)) {
		h.t.Errorf("page %s gets the integrity token of another: %s", pageName(p), integrityToken)
	}
	if err := h.work(ctx, "token", p, ""); err != nil {
		return "", err
	}
	return fmt.Sprintf("SECRET token for %s with %s", binding, integrityToken), nil
}

func (h *fakeHost) ClosePage(p jshost.PageID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pages[p] != nil {
		h.did = append(h.did, "close "+pageName(p))
		delete(h.pages, p)
	}
}
