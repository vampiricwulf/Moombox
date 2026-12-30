package ythelper

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
)

const (
	// checksToFail is how many checks have to fail after a first failure before the
	// state does. cycle.wait says when they come.
	checksToFail = 2

	// checkLimit is how long a check may take.
	checkLimit = 5 * time.Minute

	// longestWait is the most that a check is put off.
	longestWait = 30 * time.Minute

	// lookAgain is how often Run looks whether a pause is over, or a check due. A
	// single timer for the next check would not do: it can stand still while a PC
	// sleeps, and what became due in the meantime would come late.
	lookAgain = 15 * time.Second

	// outOfUse is the time without anybody asking for a player after which it counts
	// as one that YouTube does not use any more.
	outOfUse = 24 * time.Hour

	maxPlayers = 64  // that are remembered
	maxReason  = 300 // characters
)

var (
	errTooLong = fmt.Errorf("the check did not end within %d minutes", checkLimit/time.Minute)
	errNotMade = errors.New("not made, because the check of the other has not ended")
)

// Options is what a Watch needs.
type Options struct {
	// Check tries for real whether c works. key is the player to ask, as it was
	// reported, and "" for tokens. It is also "" for signatures while nobody knows
	// which player would fail, or when nobody needs that one any more; Check chooses
	// one then. It should end soon after ctx does, and must not call Report, because
	// the watch has its result.
	Check func(ctx context.Context, c Capability, key string) error

	// Paused says that nothing can be learned at the moment, because Moombox is
	// offline, waits out a rate limit, or is asked for a captcha. Run and everybody who
	// reports wait for its answer, and several may ask at the same time.
	Paused func() bool

	Logger interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}
}

// Watch notices when tokens or signatures cannot be made any more. Whoever makes
// them reports how it went. A first failure begins a cycle: the watch checks by
// itself, and only when two checks have failed as well does the state fail, so that
// one bad moment alarms nobody. It goes on checking until a success ends the cycle.
//
// Neither works without a worker. So jshost.ErrUnavailable is a failure of both,
// whoever reports it, and any success ends that for both. The method conclude has the
// one exception, a player that ends every worker.
//
// Reports and checks come from many goroutines, but the state changes in one place,
// the method change. Run makes the checks, and tells others what has changed.
type Watch struct {
	o    Options
	now  func() time.Time // the clock on the wall
	news chan struct{}    // wakes Run; holds one
	busy chan struct{}    // is full while Check runs
	told Status           // what Run has told last
	last Capability       // what Check was called for last; for the goroutine of start only

	mu       sync.Mutex // for all that follows; no function from outside is called with it
	cycles   map[Capability]*cycle
	noWorker bool // that is the last that was heard of the worker
	players  map[string]player
	reports  int // about players, so far
	status   Status
	untold   []Status        // the changes that Run has yet to tell
	funcs    []*func(Status) // of OnChange; what is in the slice never changes
	ended    bool            // Run has, and nothing changes any more
}

// cycle is what goes on between a first failure and the success that ends it. A
// capability without one is well.
type cycle struct {
	since   time.Time // the first failure
	reason  string    // of the last one
	failed  int       // the checks that have failed
	failing time.Time // when enough of them had, and the state began to fail
	next    time.Time // when the next check is due

	// own is what fails for a reason of its own, and would do so with a worker. If
	// nothing does, the cycle ends as soon as there is a worker again.
	own *failure

	// suspects are the players whose solves have found no worker, and heard why, in the
	// order in which they came. Each can be what ends the workers. So the checks ask for the
	// first. If it fails although there is a worker, it becomes own. Those that are left when
	// the cycle ends get one of their own, one after the other (Watch.over).
	suspects []*failure
}

// failure is a reason that only the right success removes (Watch.disproves).
type failure struct {
	player string // the first that was named; "" for tokens, or if none was
	at     int    // Watch.reports when it did: players with a later first one are newer
	reason string // the last
}

// player is when one was reported.
type player struct {
	first, last int       // as numbers of reports
	asked       time.Time // the last one
}

// New returns a watch that knows of no failure. It needs Run to notice one.
func New(o Options) *Watch {
	return &Watch{
		o: o,
		// Round takes away the reading of the clock that timers use.
		now:     func() time.Time { return time.Now().Round(0) },
		news:    make(chan struct{}, 1),
		busy:    make(chan struct{}, 1),
		cycles:  map[Capability]*cycle{},
		players: map[string]player{},
	}
}

// Report says how an attempt at c went: err is nil if it worked. key is the player
// for a signature, and "" for tokens. It never blocks and may be called at any time,
// also before Run.
//
// These count for nothing, neither as a failure nor as a success: what comes in a pause
// or after the end of Run, and an err in which errors.Is finds context.Canceled,
// context.DeadlineExceeded or jshost.ErrClosed, because then the caller has gone or
// Moombox ends. (jshost.ErrUnavailable counts, whatever else is in the error.) The
// timeouts of net/http and of other contexts look the same. So an attempt that ran into
// a limit of its own, while its caller was still there, has to be reported without them
// in its error, or nobody ever hears of it.
func (w *Watch) Report(c Capability, key string, err error) {
	paused := w.o.Paused()
	w.change(func(now time.Time) {
		if c == Signatures && key != "" {
			w.meet(key, now)
		}
		if !paused && !saysNothing(err) {
			w.learn(c, key, err, now)
		}
	})
}

// saysNothing reports whether err only means that the caller has gone or has no time
// left, or that Moombox ends. The lack of a worker always says something, also when
// its reason is that something took too long.
func saysNothing(err error) bool {
	if errors.Is(err, jshost.ErrUnavailable) {
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, jshost.ErrClosed)
}

// Status returns how both are doing.
func (w *Watch) Status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status
}

// OnChange has fn called after every change of what Status returns, with the status
// that it led to. The calls come from Run, one at a time and in the order of the
// changes, so a slow one holds up the others and the next check. remove ends that for
// fn; a call that has begun is not waited for.
func (w *Watch) OnChange(fn func(Status)) (remove func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.funcs = append(w.funcs, &fn)
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.funcs = slices.DeleteFunc(slices.Clone(w.funcs), func(f *func(Status)) bool { return f == &fn })
	}
}

// Run makes the checks and calls the functions of OnChange. It is called once and
// returns soon after ctx has ended, also in the middle of a check.
func (w *Watch) Run(ctx context.Context) {
	var running <-chan []check // gets the checks that are being made; nil if none are
	for ctx.Err() == nil {
		w.tell()
		var timer <-chan time.Time
		if running == nil {
			due, wait := w.due()
			switch {
			case len(due) > 0 && !w.o.Paused():
				running = w.start(ctx, due)
			case wait > 0:
				timer = time.After(wait)
			}
		}
		select {
		case <-ctx.Done():
		case <-w.news:
		case <-timer:
		case made := <-running:
			running = nil
			w.conclude(made)
		}
	}
	w.change(func(time.Time) { w.ended = true })
	w.tell()
}

// change is the only way in which the state changes: f changes it, with the lock held.
// What comes of it is judged when f is done with everything, so that both can begin
// to fail, or stop, in one change.
func (w *Watch) change(f func(now time.Time)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended {
		return
	}
	now := w.now()
	f(now)
	if !w.noWorker {
		for c, cy := range w.cycles {
			if cy.own == nil {
				w.over(c, now)
			} else {
				cy.reason = cy.own.reason
			}
		}
	}
	s := Status{Tokens: w.cycles[Tokens].state(), Signatures: w.cycles[Signatures].state()}
	if s != w.status {
		w.status = s
		w.untold = append(w.untold, s)
	}
	if len(w.untold) == 0 && len(w.cycles) == 0 {
		return // nothing for Run to do
	}
	select {
	case w.news <- struct{}{}:
	default: // Run is about to look anyway
	}
}

// state is what others see of a cycle: nothing before the state fails.
func (cy *cycle) state() State {
	if cy == nil || cy.failed < checksToFail {
		return State{}
	}
	return State{Failing: true, Reason: cy.reason, Since: cy.since, NextCheck: cy.next}
}

// wait returns how long it is until the next check, from the first failure or from
// the end of a check.
func (cy *cycle) wait(now time.Time) time.Duration {
	switch {
	case cy.failed == 0:
		return 30 * time.Second
	case cy.failed < checksToFail:
		return time.Minute
	case now.Sub(cy.failing) < time.Hour:
		return 5 * time.Minute
	}
	return longestWait
}

// meet remembers a player, and forgets the one whose last report is the longest ago
// if there are too many. The one that fails stays.
func (w *Watch) meet(key string, now time.Time) {
	w.reports++
	p := w.players[key]
	if p.first == 0 {
		p.first = w.reports
	}
	p.last, p.asked = w.reports, now
	w.players[key] = p
	if len(w.players) <= maxPlayers {
		return
	}
	var failing string
	if cy := w.cycles[Signatures]; cy != nil && cy.own != nil {
		failing = cy.own.player
	}
	oldest := key
	for k, p := range w.players {
		if k != failing && p.last < w.players[oldest].last {
			oldest = k
		}
	}
	delete(w.players, oldest)
}

// learn draws the conclusions from one attempt.
func (w *Watch) learn(c Capability, key string, err error, now time.Time) {
	switch {
	case err == nil:
		w.noWorker = false
		cy := w.cycles[c]
		if cy == nil {
			return
		}
		cy.suspects = slices.DeleteFunc(cy.suspects, func(f *failure) bool { return w.disproves(key, f, now) })
		if cy.own == nil || w.disproves(key, cy.own, now) {
			w.over(c, now)
		}
	case errors.Is(err, jshost.ErrUnavailable):
		w.noWorker = true
		w.fail(Tokens, err, now)
		cy, reason := w.fail(Signatures, err, now), reasonOf(err)
		if key != "" && saysWhy(reason) && !cy.knows(key) {
			cy.suspects = append(cy.suspects, &failure{player: key, at: w.reports, reason: reason})
		}
	default:
		w.failAlone(c, key, err, now)
	}
}

// failAlone notes a failure that says nothing about the other of the two.
func (w *Watch) failAlone(c Capability, key string, err error, now time.Time) {
	cy := w.fail(c, err, now)
	if cy.own == nil || cy.own.player == "" && key != "" {
		cy.own = &failure{player: key, at: w.reports}
		if i := slices.IndexFunc(cy.suspects, func(f *failure) bool { return f.player == key }); i >= 0 {
			cy.own = cy.suspects[i]
			cy.suspects = slices.Delete(cy.suspects, i, i+1)
		}
	}
	cy.own.reason = cy.reason
}

// knows reports whether a player is the one that fails, or a suspect.
func (cy *cycle) knows(key string) bool {
	return cy.own != nil && cy.own.player == key ||
		slices.ContainsFunc(cy.suspects, func(f *failure) bool { return f.player == key })
}

// over ends the cycle of c. What has ended it says nothing about the suspects that are
// left. So the first of them is looked at in a cycle of its own, of which nobody hears
// unless the player fails.
func (w *Watch) over(c Capability, now time.Time) {
	left := w.cycles[c].suspects
	delete(w.cycles, c)
	if len(left) > 0 {
		cy := &cycle{since: now, reason: left[0].reason, own: left[0], suspects: left[1:]}
		cy.next = now.Add(cy.wait(now))
		w.cycles[c] = cy
	}
}

// disproves reports whether f is over when an attempt with this player works. Another
// player that works says nothing about the one that failed, unless YouTube has moved on:
// to a newer one, or back to an older one, and then nobody asks any more for the one
// that failed. If f names no player, it can be any.
func (w *Watch) disproves(key string, f *failure, now time.Time) bool {
	return f.player == "" || key == f.player || w.players[key].first > f.at || w.unused(f.player, now)
}

// unused reports whether nobody but the checks asks for a player any more.
func (w *Watch) unused(key string, now time.Time) bool {
	return now.Sub(w.players[key].asked) >= outOfUse
}

// fail begins the cycle of c. If one goes on already, only its reason changes: what
// counts are the checks, or ten formats of one video would raise the alarm.
func (w *Watch) fail(c Capability, err error, now time.Time) *cycle {
	cy := w.cycles[c]
	if cy == nil {
		cy = &cycle{since: now}
		cy.next = now.Add(cy.wait(now))
		w.cycles[c] = cy
	}
	// Whoever is turned away while they wait behind another caller does not hear why there
	// is no worker. If the reason that is there says it, it stays: it can be what tells the
	// operator what to do.
	reason := reasonOf(err)
	if !errors.Is(err, jshost.ErrUnavailable) || saysWhy(reason) || !saysWhy(cy.reason) {
		cy.reason = reason
	}
	return cy
}

// saysWhy reports whether a reason tells why there is no worker. That stands behind the
// text of jshost.ErrUnavailable.
func saysWhy(reason string) bool {
	_, why, _ := strings.Cut(reason, jshost.ErrUnavailable.Error())
	return why != ""
}

// reasonOf returns the first line of an error, cut to maxReason characters.
func reasonOf(err error) string {
	line, _, _ := strings.Cut(strings.TrimSpace(err.Error()), "\n")
	if r := []rune(line); len(r) > maxReason {
		line = string(r[:maxReason])
	}
	return strings.TrimSpace(line)
}

// check is one that is due, and then what it came to.
type check struct {
	of    Capability
	cycle *cycle
	key   string
	err   error
}

// due returns the checks that are due, and how long to wait before looking again: 0
// if all is well.
func (w *Watch) due() (due []check, wait time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	for _, c := range []Capability{Tokens, Signatures} {
		cy := w.cycles[c]
		if cy == nil {
			continue
		}
		if wait == 0 {
			wait = lookAgain
		}
		// If more is left than any check is put off, the clock has been set back.
		if left := cy.next.Sub(now); left > 0 && left <= longestWait {
			wait = min(wait, left)
		} else {
			due = append(due, check{of: c, cycle: cy})
		}
	}
	return due, wait
}

// start makes the checks, one after the other, and sends those that it has made.
func (w *Watch) start(ctx context.Context, due []check) <-chan []check {
	done := make(chan []check, 1) // Run may be gone by then
	go func() {
		var made []check
		defer func() {
			if r := recover(); r != nil {
				w.o.Logger.Error("panic while checking the YouTube helper", "panic", r)
			}
			done <- made
		}()
		for _, c := range due {
			if w.o.Paused() {
				break
			}
			if !w.stillNeeded(&c) {
				continue
			}
			c.err = w.ask(ctx, c.of, c.key)
			if ctx.Err() != nil {
				break // the end of Run has cut it off
			}
			result := "it works"
			if c.err != nil {
				result = reasonOf(c.err)
			}
			w.o.Logger.Debug("YouTube "+string(c.of)+" checked", "player", c.key, "result", result)
			made = append(made, c)
		}
	}()
	return done
}

// stillNeeded reports whether the cycle of a check goes on, and sets the player to
// ask. Both can have changed while another check was made. If nobody else asks for that
// player any more, the check chooses one: where nothing is downloaded, no other success
// would ever end the failure.
func (w *Watch) stillNeeded(c *check) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch cy := c.cycle; {
	case cy.own != nil && cy.own.player != "":
		c.key = cy.own.player
	case len(cy.suspects) > 0:
		c.key = cy.suspects[0].player
	}
	if w.unused(c.key, w.now()) {
		c.key = ""
	}
	return w.cycles[c.of] == c.cycle
}

// ask calls Check and returns what it says, or that it has not ended in time. One that
// goes on after that is not waited for, but no other begins beside it. When the next
// call is for the same capability, it has not ended in time either. When it is for the
// other, nothing is known about that: errNotMade.
func (w *Watch) ask(ctx context.Context, c Capability, key string) error {
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	var other <-chan time.Time
	if c != w.last {
		other = time.After(lookAgain) // time for one that keeps to its limit to clean up
	}
	select {
	case w.busy <- struct{}{}:
		w.last = c
	case <-other:
		return errNotMade
	case <-ctx.Done():
		return errTooLong
	}
	answer := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				w.o.Logger.Error("panic in a check of the YouTube helper", "panic", r)
				answer <- fmt.Errorf("the check panicked: %v", r)
			}
			<-w.busy
		}()
		answer <- w.o.Check(ctx, c, key)
	}()
	select {
	case err := <-answer:
		return err
	case <-ctx.Done():
		return errTooLong
	}
}

// conclude learns from the checks that were made, in one change. A deadline in their
// errors says something, unlike in a report: the caller is the watch, and as it is
// still there, the deadline was one within the check.
func (w *Watch) conclude(made []check) {
	paused := w.o.Paused()
	w.change(func(now time.Time) {
		tokenMade := false // just now, by the check before
		for _, c := range made {
			if paused || c.err == errNotMade || errors.Is(c.err, jshost.ErrClosed) {
				c.cycle.next = now.Add(lookAgain) // it says nothing, so once more
				continue
			}
			if tokenMade && errors.Is(c.err, jshost.ErrUnavailable) {
				// So there was a worker, and it is the player that ends each one. As an
				// outage this would be over with the next token, and nobody would hear of it.
				w.failAlone(c.of, c.key, c.err, now)
			} else {
				w.learn(c.of, c.key, c.err, now)
			}
			tokenMade = c.of == Tokens && c.err == nil
			if w.cycles[c.of] != c.cycle {
				continue // that has ended, and this is not one of the checks of a later one
			}
			if c.err != nil {
				c.cycle.failed++
				if c.cycle.failed == checksToFail {
					c.cycle.failing = now
				}
			}
			c.cycle.next = now.Add(c.cycle.wait(now))
		}
	})
}

// tell logs what has changed since the last time, and calls the functions of OnChange.
func (w *Watch) tell() {
	for {
		w.mu.Lock()
		if len(w.untold) == 0 {
			w.mu.Unlock()
			return
		}
		s, funcs := w.untold[0], w.funcs
		w.untold = w.untold[1:]
		w.mu.Unlock()

		w.log(Tokens, w.told.Tokens, s.Tokens)
		w.log(Signatures, w.told.Signatures, s.Signatures)
		w.told = s
		for _, fn := range funcs {
			w.call(fn, s)
		}
	}
}

// log writes the lines for a state that begins to fail and for one that stops.
func (w *Watch) log(c Capability, was, is State) {
	switch {
	case is.Failing && !was.Failing:
		w.o.Logger.Warn("YouTube "+string(c)+" failing", "reason", is.Reason, "since", is.Since.Format(time.DateTime))
	case was.Failing && !is.Failing:
		w.o.Logger.Info("YouTube "+string(c)+" working again", "failed_since", was.Since.Format(time.DateTime))
	}
}

// call calls a function of OnChange, unless it has been removed.
func (w *Watch) call(fn *func(Status), s Status) {
	defer func() {
		if r := recover(); r != nil {
			w.o.Logger.Error("panic in a function that is told about the YouTube helper", "panic", r)
		}
	}()
	w.mu.Lock()
	there := slices.Contains(w.funcs, fn)
	w.mu.Unlock()
	if there {
		(*fn)(s)
	}
}
