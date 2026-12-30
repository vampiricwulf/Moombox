package jshost

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// How long things take at most. For a request wire.Limit says it.
const (
	helloTime  = 30 * time.Second       // from the start of a worker until it says hello
	graceTime  = 5 * time.Second        // from the end of a request's limit until its worker is killed
	leaveTime  = 5 * time.Second        // from when a worker is let go until it is killed, and then until it counts as stuck
	outageTime = time.Minute            // from the beginning of an outage, while callers wait for its end; see await
	holdTime   = 2 * time.Minute        // while requests wait for the restart after an update
	firstPause = 500 * time.Millisecond // before a start in an outage; it doubles each time
	lastPause  = 30 * time.Second       // but does not get longer than this
)

// logger is the anonymous interface that every struct in Moombox repeats, under a name
// for this package.
type logger = interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// Options say which program the workers are, and how long one stays.
type Options struct {
	Exe    func() (string, error) // the path of the program, asked before each start: SelfPath
	Args   []string               // wire.Arg and wire.Protocol
	Idle   time.Duration          // how long a worker stays when it has nothing to do
	Logger logger
}

// Host has script workers do what callers ask for. It starts one when there is none, and
// lets it go when it has been idle for a while. There is never more than one.
//
// The callers, the goroutines of the worker and the timer all do the same: they note
// what has happened, and settle decides what follows from it (see change). So no rule is
// spread over several goroutines.
//
// What a caller hands over must stay as it is, also when its context has ended: the work
// can go on without the caller.
type Host struct {
	o     Options
	start func(stderr io.Writer) (*process, error)

	mu      sync.Mutex // nobody waits for anything while holding it
	closed  bool
	waiting []*call // what has not been sent yet, in the order in which it came
	worker  *worker // from its start until its process has ended; nil if there is none
	workers int     // how many there have been, which is the number of the last one
	trouble trouble
	timer   *time.Timer // calls settle when the next thing is due
}

// New returns a Host. No worker is started before something is asked of it.
func New(o Options) *Host {
	h := &Host{o: o, start: o.start}
	h.timer = time.AfterFunc(time.Hour, func() {
		defer func() {
			if r := recover(); r != nil {
				h.panicked(r)
			}
		}()
		h.change(func() {})
	})
	h.timer.Stop()
	return h
}

// panicked logs a panic in a goroutine of this package.
func (h *Host) panicked(r any) {
	h.o.Logger.Error("[YouTubeHelper] panic", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
}

// OpenPage opens a page for BotGuard. The page stays until somebody closes it or its
// worker ends, whichever comes first.
func (h *Host) OpenPage(ctx context.Context) (PageID, error) {
	o := h.ask(ctx, &call{op: wire.OpOpenPage}, nil)
	var page int
	if err := o.body(&page); err != nil {
		return PageID{}, err
	}
	return PageID{Worker: o.worker, Page: page}, nil
}

// BotGuard has BotGuard answer a challenge on a page. in.Page need not be set.
func (h *Host) BotGuard(ctx context.Context, p PageID, in wire.BotGuardIn, interpreter []byte) (string, error) {
	in.Page = p.Page
	answer, err := h.ask(ctx, &call{op: wire.OpBotGuard, page: p}, in, interpreter, in.Ytcfg).file()
	return string(answer), err
}

// MakeToken makes a token on a page where BotGuard has answered.
func (h *Host) MakeToken(ctx context.Context, p PageID, integrityToken, binding string) (string, error) {
	var token string
	in := wire.TokenIn{Page: p.Page, IntegrityToken: integrityToken, Binding: binding}
	err := h.ask(ctx, &call{op: wire.OpToken, page: p}, in).body(&token)
	return token, err
}

// ClosePage closes a page if its worker is still there. It does not wait for that, and
// the worker's idle time goes on: a page that is closed is no reason to stay.
func (h *Host) ClosePage(p PageID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.has(p) {
		h.worker.closePage(p.Page)
	}
}

// PreparePlayer turns a player as YouTube sends it into the one for LoadPlayer.
func (h *Host) PreparePlayer(ctx context.Context, by wire.Preparer, raw []byte) ([]byte, error) {
	return h.ask(ctx, &call{op: wire.OpPrepare, by: by}, wire.PrepareIn{By: by}, raw).file()
}

// LoadPlayer makes a player ready for SolvePlayer, until its worker ends.
func (h *Host) LoadPlayer(ctx context.Context, player string, compiled []byte) error {
	return h.ask(ctx, &call{op: wire.OpLoad}, wire.LoadIn{Player: player}, compiled).err
}

// SolvePlayer has a loaded player answer challenges. If it is not loaded, also because
// the worker is a new one, the error is of wire.KindNotLoaded.
func (h *Host) SolvePlayer(ctx context.Context, player string, sigs, ns []string) (wire.SolveOut, error) {
	var out wire.SolveOut
	err := h.ask(ctx, &call{op: wire.OpSolve}, wire.SolveIn{Player: player, Sigs: sigs, Ns: ns}).body(&out)
	return out, err
}

// CanStart reports whether a request finds a worker, as far as anybody knows. It is
// false exactly while a caller without the time to wait would get ErrUnavailable: during
// an outage, unless a worker is there that takes requests. So it is true when no worker
// runs because none is needed.
func (h *Host) CanStart() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.worker.serves() || !h.trouble.outage(time.Now())
}

// Running reports whether there is a worker, from its start until its process has ended.
func (h *Host) Running() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.worker != nil
}

// Close kills the worker, which has nothing to save, and returns when its process has
// ended. Whoever waits for something gets ErrClosed, and so does whoever asks later.
func (h *Host) Close() {
	var gone chan struct{}
	h.change(func() {
		h.closed = true
		if h.worker != nil {
			gone = h.worker.gone
		}
	})
	if gone != nil {
		<-gone
	}
}

// call is a request on its way: first it waits for a worker that can take it, then for
// the answer.
type call struct {
	ctx   context.Context
	op    wire.Op
	by    wire.Preparer // for wire.OpPrepare
	page  PageID        // for what happens on one
	in    json.RawMessage
	files [][]byte
	over  chan outcome // gets one outcome; a second one would block whoever holds the lock

	mayWait  bool      // the caller has the time to wait for the end of an outage
	id       int64     // the number that it was sent with
	deadline time.Time // when its worker is killed if there is no answer
	late     bool      // there was none
	tried    bool      // a worker has ended before it could answer this
	left     bool      // the caller has gone
}

// outcome is how a call ends.
type outcome struct {
	worker int // which one has answered
	answer wire.Message
	err    error
}

// body reads the body of the answer into v.
func (o outcome) body(v any) error {
	if o.err == nil && json.Unmarshal(o.answer.Body, v) != nil {
		return errNoAnswer
	}
	return o.err
}

// file returns the attachment of the answer.
func (o outcome) file() ([]byte, error) {
	if o.err == nil && len(o.answer.Files) != 1 {
		return nil, errNoAnswer
	}
	if o.err != nil {
		return nil, o.err
	}
	return o.answer.Files[0], nil
}

var errNoAnswer = wire.NewError(wire.KindScript, "the answer is not what was asked for")

// onPage reports whether only the worker with the page can do this.
func (c *call) onPage() bool { return c.op == wire.OpBotGuard || c.op == wire.OpToken }

// repeats reports whether a new worker can do this as well as the one that has ended.
// The others need a page or a player that went with it, so their callers have to start
// again from the top.
func (c *call) repeats() bool { return c.op == wire.OpOpenPage || c.op == wire.OpPrepare }

// slot says what a worker does one of at a time: two requests with the same slot run one
// after the other. The worker itself runs everything at once, and a page or a player
// takes much memory while it is made. BotGuard and tokens have no slot. ejs has one of
// its own, because it takes so long: a player that is needed soon must not wait for it.
func (c *call) slot() string {
	switch c.op {
	case wire.OpOpenPage:
		return string(c.op)
	case wire.OpPrepare:
		return fmt.Sprint(c.op, " ", c.by)
	case wire.OpLoad, wire.OpSolve:
		return "the loaded players"
	}
	return ""
}

// patience is how long the host waits for the answer. A worker that is all right gives
// one when its own limit is over, at the latest.
func (c *call) patience() time.Duration { return wire.Limit(c.op, c.by) + graceTime }

// ask has a worker do what c is for, and waits for that as long as ctx allows.
func (h *Host) ask(ctx context.Context, c *call, in any, files ...[]byte) outcome {
	c.ctx, c.files, c.over = ctx, files, make(chan outcome, 1)
	if in != nil {
		text, err := json.Marshal(in)
		if err != nil { // what json says can hold a part of it
			return outcome{err: wire.NewError(wire.KindRequest, fmt.Sprintf("what %s is to work with is no JSON", c.op))}
		}
		c.in = text
	}
	if ctx.Err() != nil {
		return outcome{err: ctx.Err()}
	}
	h.change(func() { h.waiting = append(h.waiting, c) })
	select {
	case o := <-c.over:
		return o
	case <-ctx.Done():
	}
	o := outcome{err: ctx.Err()}
	h.change(func() {
		select {
		case o = <-c.over: // it came just in time, and nobody else would close a page
		default:
			c.left = true
			h.waiting = slices.DeleteFunc(h.waiting, func(w *call) bool { return w == c })
		}
	})
	return o
}

// change is how anything happens to a Host: note says what it is, and settle decides
// what follows.
func (h *Host) change(note func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	note()
	h.settle()
}

// settle does everything that is due: it sends requests, starts a worker, lets it go or
// kills it, and turns callers away. Nothing else does any of that. What it finds depends
// only on what was noted and on the time, so it does no harm to call it once too often.
func (h *Host) settle() {
	now := time.Now()
	var next time.Time
	// due reports whether t has come. If not, the timer is set for the first such time.
	due := func(t time.Time) bool {
		if !now.Before(t) {
			return true
		}
		if next.IsZero() || t.Before(next) {
			next = t
		}
		return false
	}

	if h.closed {
		h.turnAway(func(*call) error { return ErrClosed })
		if w := h.worker; w != nil {
			for _, c := range w.requests {
				c.over <- outcome{err: ErrClosed}
			}
			w.requests = nil
			w.kill("")
		}
	}
	if w := h.worker; w != nil { // before it gets anything new, and before anybody waits on for it
		for _, c := range w.requests {
			if due(c.deadline) {
				c.late = true
				w.kill(fmt.Sprintf("no answer to %s in %v", c.op, c.patience()))
			}
		}
		if !w.hello && due(w.deadline) {
			w.kill(fmt.Sprintf("no hello in %v", helloTime))
		}
		if !w.leaves.IsZero() && due(w.leaves.Add(leaveTime)) {
			w.kill("")
		}
		if !w.killed.IsZero() && w.stuck == "" && due(w.killed.Add(leaveTime)) {
			h.giveUp(w, now)
		}
	}
	h.turnAway(func(c *call) error {
		if c.onPage() && !h.has(c.page) {
			return because(ErrGone, "the page was in an earlier one")
		}
		return nil
	})
	if h.worker.serves() {
		h.handOut(now, due)
	} else if len(h.waiting) > 0 {
		h.await(now, due)
	}
	if w := h.worker; w.serves() && len(w.requests) == 0 && due(w.idle.Add(h.o.Idle)) {
		w.letGo(now)
		due(now.Add(leaveTime)) // to kill it then
		// It has lived until now, so workers can be started. If only an answer counted,
		// an outage would never end for callers without the time to wait when they come
		// so far apart that each finds the worker gone that the one before it has caused.
		h.trouble = trouble{}
	}

	if next.IsZero() {
		h.timer.Stop()
	} else {
		h.timer.Reset(next.Sub(now))
	}
}

// has reports whether the worker with that page is there and takes requests.
func (h *Host) has(p PageID) bool { return h.worker.serves() && h.worker.number == p.Worker }

// wanted reports whether the worker ends because it was to: it was idle, or Moombox
// closes.
func (h *Host) wanted(w *worker) bool { return h.closed || !w.leaves.IsZero() }

// turnAway ends the calls that wait and for which why has an error.
func (h *Host) turnAway(why func(*call) error) {
	var stay []*call
	for _, c := range h.waiting {
		if err := why(c); err != nil {
			c.over <- outcome{err: err}
		} else {
			stay = append(stay, c)
		}
	}
	h.waiting = stay
}

// because puts the reason behind one of the errors that callers look for.
func because(err error, reason string) error { return fmt.Errorf("%w: %s", err, reason) }

// handOut gives the worker what it can begin with. The rest waits for a slot.
func (h *Host) handOut(now time.Time, due func(time.Time) bool) {
	var stay []*call
	for _, c := range h.waiting {
		c.mayWait = false // if it has to wait for a worker again, that is another wait
		if h.worker.busyWith(c.slot()) {
			stay = append(stay, c)
			continue
		}
		h.worker.send(c)
		c.deadline = now.Add(c.patience())
		due(c.deadline)
	}
	h.waiting = stay
}

// await is for when somebody waits and no worker takes requests. It starts one if it is
// time for that, whoever it is that waits: if callers without much time could cause no
// start, an outage in which only such callers come would never end.
//
// During an outage, whoever has no time is turned away at once. The others wait for its
// end, for a minute from its beginning at most. After that they only wait until it is
// known what becomes of a worker that was started: whatever was wrong can be long over,
// and only a start shows it.
func (h *Host) await(now time.Time, due func(time.Time) bool) {
	t := &h.trouble
	if t.holds(now) {
		due(t.since.Add(holdTime))
		return
	}
	if h.worker == nil && due(t.next) {
		h.launch(now)
		due(h.worker.deadline)
	}
	if !t.outage(now) {
		return // an ordinary start is always waited for
	}
	enough := due(t.since.Add(outageTime)) && !h.worker.undecided(now)
	reason := t.reason
	if w := h.worker; w != nil && !w.killed.IsZero() { // so t.reason is an old one
		reason = cmp.Or(w.stuck, w.reason, "the last one has failed, and the reason is not known yet")
	}
	h.turnAway(func(c *call) error {
		c.mayWait = c.mayWait || MayWait(c.ctx)
		if enough || !c.mayWait {
			return because(ErrUnavailable, reason)
		}
		return nil
	})
}

// trouble is why there is no worker, although somebody waits for one. The zero value
// says that nothing is wrong.
type trouble struct {
	deaths       int       // how many workers in a row have died without an answer
	otherRelease bool      // the program file belongs to one
	since        time.Time // when the outage began, or when the other release was found
	reason       string    // of the last failure, for whoever is turned away
	pause        time.Duration
	next         time.Time // when the next start is due, after the pause
}

// died notes that a worker has died without an answer. That can happen once, so the next
// one is started at once. From the second in a row on it is an outage.
func (t *trouble) died(now time.Time, reason string) {
	t.deaths++
	t.reason = reason
	if t.deaths > 1 && t.since.IsZero() {
		t.since = now
	}
	if !t.since.IsZero() {
		t.wait(now)
	}
}

// foundOtherRelease notes that the program file belongs to one. An update has put it
// there, and Moombox restarts soon.
func (t *trouble) foundOtherRelease(now time.Time, reason string) {
	if t.otherRelease {
		t.wait(now)
	} else {
		*t = trouble{otherRelease: true, since: now}
	}
	t.reason = reason
}

// repeats reports whether a failure has the reason of the last one, and nothing has worked
// since. Then the log has said it already.
func (t *trouble) repeats(reason string) bool { return reason == t.reason }

// wait puts the next start off, for longer each time.
func (t *trouble) wait(now time.Time) {
	t.pause = min(max(2*t.pause, firstPause), lastPause)
	t.next = now.Add(t.pause)
}

// holds reports whether requests wait for Moombox's restart, whatever their time.
// Nothing is started meanwhile.
func (t *trouble) holds(now time.Time) bool {
	return t.otherRelease && now.Before(t.since.Add(holdTime))
}

// outage reports whether workers cannot be started. A restart that has not come in time
// makes one of an update.
func (t *trouble) outage(now time.Time) bool { return !t.since.IsZero() && !t.holds(now) }

// greeted notes the hello of a worker of this release. From then on it takes requests.
func (h *Host) greeted(w *worker) {
	h.change(func() {
		w.hello, w.idle = true, time.Now()
		if h.trouble.otherRelease {
			h.trouble = trouble{}
		}
	})
}

// answered passes an answer on. One that nobody waits for is dropped: a page was closed.
func (h *Host) answered(w *worker, m wire.Message) {
	h.change(func() {
		c := w.take(m.ID)
		if c == nil {
			return
		}
		w.answered = true
		h.trouble = trouble{}
		o := outcome{worker: w.number, answer: m}
		if m.Err != nil {
			o.err = wire.NewError(wire.Kind(oneLine(string(m.Err.Kind))), m.Err.Text)
		}
		var page int
		if c.left && c.op == wire.OpOpenPage && o.body(&page) == nil {
			w.closePage(page) // nobody else knows of it
		}
		c.over <- o
	})
}

// refused notes that a request was too large to be sent. The worker has seen nothing of
// it.
func (h *Host) refused(w *worker, id int64) {
	h.change(func() {
		if c := w.take(id); c != nil {
			c.over <- outcome{err: wire.NewError(wire.KindRequest, fmt.Sprintf("what %s is to work with is too large", c.op))}
		}
	})
}

// ended notes that the process of the worker is gone, or that there never was one.
func (h *Host) ended(w *worker, e ending) {
	h.change(func() {
		h.worker = nil
		switch now := time.Now(); {
		case e.otherRelease:
			h.trouble.foundOtherRelease(now, e.reason)
		case w.stuck != "", !w.answered && !h.wanted(w):
			// With a stuck one there is an outage already. That goes on, for this reason now.
			h.trouble.died(now, e.reason)
		}
		h.takeBack(w, e.reason)
	})
}

// giveUp is for a worker that is still there long after it was killed. No other is started
// beside it, and the system may never end it. So this is an outage, for which the same goes
// as for any other. If the worker does end one day, ended goes on from there.
func (h *Host) giveUp(w *worker, now time.Time) {
	w.stuck = "the system does not end the last script worker"
	if w.process == nil {
		w.stuck = "the system is still starting the last script worker"
	}
	if h.trouble.since.IsZero() {
		h.trouble.since = now
	}
	h.takeBack(w, cmp.Or(w.reason, w.stuck))
	h.cutOff(w.process)
}

// takeBack takes from a worker what it will not answer any more. The request that it was
// killed for has failed. Of the others the next worker gets those that it can do as well,
// but only once, and the rest is over.
func (h *Host) takeBack(w *worker, reason string) {
	var again []*call
	for _, c := range w.requests {
		switch {
		case c.late:
			c.over <- outcome{err: wire.NewError(wire.KindTime, reason)}
		case c.repeats() && !c.tried && !c.left:
			c.tried = true
			again = append(again, c)
		default:
			c.over <- outcome{err: because(ErrGone, reason)}
		}
	}
	w.requests = nil // a stuck worker comes here again when it ends, and each call gets one outcome
	h.waiting = append(again, h.waiting...)
}
