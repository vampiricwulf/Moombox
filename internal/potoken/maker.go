// Package potoken makes PO tokens. YouTube wants one with many requests: the proof that
// BotGuard, a script by Google, has run on a page that looks like YouTube's own.
//
// The script worker has the pages and runs the scripts. Everything around that is done
// here. The maker reads YouTube's homepage, which has a challenge for BotGuard, has
// BotGuard answer it on a page, exchanges the answer for an integrity token, and has the
// page make tokens with that. It runs no script itself, and the worker makes no request.
//
// Visitor data, challenges, answers, integrity tokens and tokens are secret. None of them
// may get into a log line, nor into an error, because others log those.
package potoken

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// ScriptHost has the script worker open pages and run BotGuard on them. *jshost.Host is the
// one that Moombox uses.
type ScriptHost interface {
	OpenPage(ctx context.Context) (jshost.PageID, error)
	// BotGuard can run once on each page.
	BotGuard(ctx context.Context, p jshost.PageID, in wire.BotGuardIn, interpreter []byte) (string, error)
	MakeToken(ctx context.Context, p jshost.PageID, integrityToken, binding string) (string, error)
	ClosePage(p jshost.PageID) // waits for nothing, and starts no worker
	CanStart() bool            // false while no worker can be started
}

const (
	// refusedSoon is how long after a token a refused link is a reason to doubt the route
	// by which the token's integrity token came.
	refusedSoon = 10 * time.Minute

	// lookAgain is how often a caller that waits for its turn looks whether it still should.
	lookAgain = 100 * time.Millisecond
)

// Maker makes tokens. One BotGuard run is enough for many of them: it leaves a minter, which
// the maker holds for the next ones.
//
// All methods can be called from any goroutine. Only Mint and PlayerURL take time.
type Maker struct {
	host   ScriptHost
	client *http.Client
	logger interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}
	now  func() time.Time // the clock on the wall, because things grow old while a PC sleeps, too
	turn chan struct{}    // full while a mint is at work

	mu sync.Mutex // for all that follows. Nobody waits for anything while holding it.

	minter    *minter   // nil if there is none
	gen       int       // how often others had it let go: Drop and LinkRefused
	handedOut time.Time // when the last token was made
	lastRoute route     // by which the last integrity token came
	refused   int       // the gen of a refused link after which the route has yet to change; 0 for none

	data      *homepage     // what the maker knows of the homepage; nil until a load has gone well
	usedUp    bool          // a link was refused since the data came
	loading   chan struct{} // closed when the load under way is over; nil if there is none
	loadBegan time.Time     // the last load
	loadErr   error         // what the last load failed with; nil if it went well
	captcha   time.Time     // when a load was last answered with one, or with a rate limit
}

// minter is what one good BotGuard run leaves: an open page, and the integrity token that
// belongs to it. With another page that one is worth nothing.
type minter struct {
	page           jshost.PageID
	integrityToken string
	made           time.Time
	life           time.Duration // of the integrity token
	gen            int           // Maker.gen at the beginning of the mint that made it
}

// New returns a Maker. It asks for nothing before somebody needs something. Of client it
// uses the transport only, which knows Moombox's proxy.
func New(host ScriptHost, client *http.Client, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) *Maker {
	return &Maker{
		host:   host,
		client: ownClient(client),
		logger: logger,
		now:    func() time.Time { return time.Now().Round(0) }, // Round takes off the reading for timers
		turn:   make(chan struct{}, 1),
	}
}

// Mint makes a token that is good for binding, a video or a visitor. It uses the minter
// that is held, unless fresh asks for a new BotGuard run.
//
// If ctx has ended, the error is that of ctx. errors.Is finds jshost.ErrUnavailable and
// jshost.ErrClosed. A time limit of the maker's own never looks like the end of a context.
func (m *Maker) Mint(ctx context.Context, binding string, fresh bool) (string, error) {
	if err := m.takeTurn(ctx); err != nil {
		return "", err
	}
	defer func() { <-m.turn }()

	m.mu.Lock()
	from := source{gen: m.gen}
	m.mu.Unlock()

	// Two things are worth another page, each of them once: a page that was of no use, and
	// a route that gave no integrity token. So a mint opens three pages at most.
	lost := false
	var noRoute error // how the first route has failed
	for {
		token, err := m.attempt(ctx, binding, fresh, &from)
		if err == nil {
			return token, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		no, _ := errors.AsType[*routeError](err)
		switch {
		case isLost(err) && !lost:
			lost = true
		case no != nil && noRoute == nil && m.canTake(no.route.other(), from.data):
			noRoute, from.route = err, no.route.other()
		case noRoute != nil:
			return "", fmt.Errorf("%w; %w", noRoute, err)
		default:
			return "", err
		}
		m.logger.Debug("[POT] starting over on a new page", "err", err)
	}
}

// isLost reports whether an attempt failed because its page was gone, or gave no function
// that makes tokens. Another page can do better.
func isLost(err error) bool {
	if e, ok := errors.AsType[*wire.Error](err); ok {
		return e.Kind == wire.KindNotLoaded || e.Kind == wire.KindScript
	}
	return errors.Is(err, jshost.ErrGone)
}

// takeTurn waits until no other mint is at work. Callers get their turn in the order in
// which they came.
//
// When the host cannot start a worker, it turns those callers away that have no time to wait
// for one (jshost.MayWait). It does not know of those who wait here, so the same goes for
// them here. They are asked once, when they meet the outage: by then a caller can have less
// time than when it came, and one that may wait does so until its own time is over.
func (m *Maker) takeTurn(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	select {
	case m.turn <- struct{}{}:
		return nil
	default:
	}
	over, noWorker := make(chan struct{}), make(chan struct{})
	defer close(over)
	if _, ok := ctx.Deadline(); ok {
		// Beside the wait and not between two of them: each one begins at the end of the queue.
		go func() {
			defer func() {
				if r := recover(); r != nil {
					m.logger.Error("[POT] panic while waiting for a mint", "panic", r)
				}
			}()
			for m.host.CanStart() {
				select {
				case <-over:
					return
				case <-time.After(lookAgain):
				}
			}
			if !jshost.MayWait(ctx) {
				close(noWorker)
			}
		}()
	}
	select {
	case m.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-noWorker:
		return jshost.ErrUnavailable
	}
}

// source is what a mint makes new minters from. It stays the same when it starts over.
type source struct {
	gen   int       // Maker.gen when the mint began
	data  *homepage // nil until it is needed
	route route     // the one to take; "" for the one whose turn it is
}

// attempt makes a token with the minter that is held, or with a new one.
func (m *Maker) attempt(ctx context.Context, binding string, fresh bool, from *source) (string, error) {
	mt := m.held()
	if fresh || mt == nil {
		var err error
		if mt, err = m.newMinter(ctx, from); err != nil {
			return "", err
		}
	}
	token, err := m.host.MakeToken(ctx, mt.page, mt.integrityToken, binding)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		m.handedOut = m.now()
	}
	good := err == nil || ctx.Err() != nil // that a caller has left is no fault of the page
	switch {
	case good && mt.gen == m.gen:
		m.minter = mt
	case mt == m.minter:
		m.letGo()
	default: // it is new and of no use, or others have had the minter let go meanwhile
		m.host.ClosePage(mt.page)
	}
	if err != nil {
		return "", fmt.Errorf("making the token: %w", err)
	}
	return token, nil
}

// held returns the minter that is held, or nil if there is none or its integrity token is
// not good any more.
func (m *Maker) held() *minter {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.minter == nil || m.age(m.minter.made) >= m.minter.life {
		return nil
	}
	return m.minter
}

// newMinter makes a minter in the place of the one that is held. The page and the homepage
// are asked for at the same time.
func (m *Maker) newMinter(ctx context.Context, from *source) (mt *minter, err error) {
	var loading <-chan struct{}
	if from.data == nil {
		if loading, err = m.wantHomepage(true); err != nil {
			return nil, err // and no page is opened for nothing
		}
	}
	began := time.Now()
	page, err := m.openPage(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			m.host.ClosePage(page)
		}
	}()
	pageTook := time.Since(began)
	if from.data == nil {
		if from.data, err = m.awaitHomepage(ctx, loading); err != nil {
			return nil, err
		}
	}
	d, r := from.data, from.route
	if r == "" {
		r = m.nextRoute(d)
	}

	began = time.Now()
	in := wire.BotGuardIn{Program: d.Program, GlobalName: d.GlobalName, Binding: r.binding(d), Ytcfg: d.Ytcfg}
	answer, err := m.host.BotGuard(ctx, page, in, d.interpreter)
	if err != nil {
		return nil, fmt.Errorf("BotGuard: %w", err)
	}
	botGuardTook := time.Since(began)

	began = time.Now()
	integrityToken, life, err := m.exchange(ctx, r, d, answer)
	if err != nil {
		return nil, err
	}
	m.logger.Debug("[POT] new integrity token", "route", r, "lifetime", life, "dataAge", m.age(d.loaded).Round(time.Second),
		"page", pageTook.Round(time.Millisecond), "botguard", botGuardTook.Round(time.Millisecond),
		"exchange", time.Since(began).Round(time.Millisecond))

	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastRoute = r
	if m.refused <= from.gen { // a later refusal is for the next one
		m.refused = 0
	}
	return &minter{page, integrityToken, m.now(), life, from.gen}, nil
}

// openPage opens a page when that of the minter is closed. Two at once would take 60 MB
// more.
func (m *Maker) openPage(ctx context.Context) (jshost.PageID, error) {
	m.mu.Lock()
	m.letGo()
	m.mu.Unlock()
	page, err := m.host.OpenPage(ctx)
	if e, ok := errors.AsType[*wire.Error](err); ok {
		// It is none for isLost: every page is opened in the same way.
		err = errors.New("opening a page: " + e.Text)
	}
	return page, err
}

// letGo closes the page of the minter, if there is one. The caller holds m.mu, so nobody
// opens another page before that.
func (m *Maker) letGo() {
	if m.minter != nil {
		m.host.ClosePage(m.minter.page)
		m.minter = nil
	}
}

// Drop lets the minter go, so that the next token comes from a new BotGuard run. One that is
// being made serves the mint that makes it, and nobody after that.
func (m *Maker) Drop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	m.letGo()
}

// LinkRefused tells the maker that YouTube has refused a link. What its token was made from
// counts as used up: the minter goes, as with Drop, and the homepage is loaded again for the
// next one. If a token was made a short time ago (refusedSoon), the next integrity token
// comes by the other route.
func (m *Maker) LinkRefused() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	m.letGo()
	m.usedUp = true
	if m.age(m.handedOut) <= refusedSoon {
		m.refused = m.gen
	}
}

// HoldsMinter reports whether the next token needs no new BotGuard run, as far as the maker
// knows. The worker may have left, and the page with it; the next mint finds that out.
func (m *Maker) HoldsMinter() bool { return m.held() != nil }

// CanStart reports whether script workers can be started, as the host's CanStart does.
func (m *Maker) CanStart() bool { return m.host.CanStart() }

// age is how long ago t was, by the clock on the wall. A time that is yet to come counts as
// long ago: somebody has set the clock back since, and nothing may wait until it has caught
// up.
func (m *Maker) age(t time.Time) time.Duration {
	if age := m.now().Sub(t); age >= 0 {
		return age
	}
	return math.MaxInt64
}
