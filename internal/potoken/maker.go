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

// lookAgain is how often a caller that waits for its turn looks whether it still should.
const lookAgain = 100 * time.Millisecond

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

	minter *minter // nil if there is none
	gen    int     // how often others had it let go: Drop and LinkRefused
	runs   int     // how many BotGuard runs have begun

	// route is the current one, by which new integrity tokens come. It stays that until it
	// gives none itself, or a refused link speaks against it.
	route  route
	tokens map[string]origin // where each token of the last hours comes from

	data      *homepage     // what the maker knows of the homepage; nil until a load has gone well
	usedUp    bool          // since the data came, a link was refused, or a mint has failed with it
	badScript bool          // a mint has failed with it, and that may be the fault of Google's script
	loading   chan struct{} // closed when the load under way is over; nil if there is none
	loadBegan time.Time     // the last load
	loadErr   error         // what the last load failed with; nil if it went well
	pause     time.Duration // until the next load while there is no data, 0 before one has failed; see loaded
	captcha   time.Time     // when a load was last answered with one, or with a rate limit
}

// minter is what one good BotGuard run leaves: an open page, and the integrity token that
// belongs to it. With another page that one is worth nothing.
type minter struct {
	page           jshost.PageID
	integrityToken string
	route          route // by which that came
	made           time.Time
	life           time.Duration // of the integrity token
	gen            int           // Maker.gen at the beginning of the mint that made it
	run            int           // the number of its BotGuard run, from 1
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
		route:  generateIT,
		tokens: map[string]origin{},
	}
}

// Mint makes a token that is good for binding, a video or a visitor. It uses the minter
// that is held. If fresh is set, the token comes from a BotGuard run that began after the
// call, which can be one that another caller has brought about while this one waited.
//
// If ctx has ended, the error is that of ctx. errors.Is finds jshost.ErrUnavailable and
// jshost.ErrClosed. A time limit of the maker's own never looks like the end of a context.
func (m *Maker) Mint(ctx context.Context, binding string, fresh bool) (string, error) {
	after := 0 // any run will do
	if fresh {
		m.mu.Lock()
		after = m.runs
		m.mu.Unlock()
	}
	if err := m.takeTurn(ctx); err != nil {
		return "", err
	}
	defer func() { <-m.turn }()
	token, err := m.mint(ctx, binding, after)
	switch {
	case err == nil:
		return token, nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	default:
		return "", m.addNoHomepage(err)
	}
}

// mint is what Mint does when it is its turn. The token has to come from a BotGuard run with
// a higher number than after.
func (m *Maker) mint(ctx context.Context, binding string, after int) (string, error) {
	m.mu.Lock()
	from := source{gen: m.gen}
	m.mu.Unlock()

	// The worker leaves when it has nothing to do. So the page of the minter is gone more
	// often than not, and that it fails says nothing about the next one.
	if mt := m.held(after); mt != nil {
		token, err := m.makeToken(ctx, mt, binding)
		if !pageFailed(err) {
			return token, err
		}
		m.logger.Debug("[POT] the page that was held is of no use any more", "err", err)
	}

	// Two things are worth another page, each of them once: a page that was of no use, and
	// a route that gave no integrity token. So a mint opens three pages at most.
	var lost error // how the first page was lost
	for {
		token, err := m.attempt(ctx, binding, &from)
		if err == nil || ctx.Err() != nil {
			return token, err
		}
		no, _ := errors.AsType[*routeError](err)
		switch {
		case lost == nil && isLost(err):
			lost = err
		case no != nil && from.noRoute == nil && m.canTake(no.route.other(), from.data):
			from.noRoute, from.route = err, no.route.other()
		default:
			if dataInDoubt(lost, err) {
				m.useUp(from.data)
			}
			if from.noRoute != nil {
				err = fmt.Errorf("%w; %w", from.noRoute, err)
			}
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

// pageFailed reports whether there is an error about the page: it is gone, or something on
// it has failed.
func pageFailed(err error) bool {
	_, ok := errors.AsType[*wire.Error](err)
	return ok || errors.Is(err, jshost.ErrGone)
}

// dataInDoubt reports whether a mint may have failed because of the homepage: BotGuard could
// not cope with the challenge on it, or no route gave an integrity token for the answer. err
// is how the mint has ended, and lost how it has lost its first page, nil if it has not.
func dataInDoubt(lost, err error) bool {
	if e, ok := errors.AsType[*wire.Error](err); ok {
		return e.Kind != wire.KindNotLoaded // which only says that the page is gone
	}
	if errors.Is(err, jshost.ErrGone) {
		return errors.Is(lost, jshost.ErrGone) // one worker can end by chance, two hardly do
	}
	_, ok := errors.AsType[*routeError](err)
	return ok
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

// source is what a mint makes new minters from. When it starts over, only the route can
// change.
type source struct {
	gen     int       // Maker.gen when the mint began
	data    *homepage // nil until it is needed
	noRoute error     // how the first route gave no integrity token; nil if that has not happened
	route   route     // the other one, which is to be taken then
}

// attempt makes a token with a new minter.
func (m *Maker) attempt(ctx context.Context, binding string, from *source) (string, error) {
	mt, err := m.newMinter(ctx, from)
	if err != nil {
		return "", err
	}
	return m.makeToken(ctx, mt, binding)
}

// makeToken makes a token with a minter, and holds the minter for the next one if it can.
// Otherwise it closes the page.
func (m *Maker) makeToken(ctx context.Context, mt *minter, binding string) (string, error) {
	good := false
	defer func() { // also when MakeToken panics
		m.mu.Lock()
		defer m.mu.Unlock()
		switch {
		case good && mt.gen == m.gen:
			m.minter = mt
		case mt == m.minter:
			m.letGo()
		default: // it is new and of no use, or others have had the minter let go meanwhile
			m.host.ClosePage(mt.page)
		}
	}()
	token, err := m.host.MakeToken(ctx, mt.page, mt.integrityToken, binding)
	good = err == nil || ctx.Err() != nil // that a caller has left is no fault of the page
	if err != nil {
		return "", fmt.Errorf("making the token: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remember(token, mt.route)
	return token, nil
}

// held returns the minter that is held. It is nil if there is none, if its integrity token
// is not good any more, or if its BotGuard run has no higher number than after.
func (m *Maker) held(after int) *minter {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.minter == nil || m.age(m.minter.made) >= m.minter.life || m.minter.run <= after {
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
		if mt == nil { // also when something panics
			m.host.ClosePage(page)
		}
	}()
	pageTook := time.Since(began)
	if from.data == nil {
		if from.data, err = m.awaitHomepage(ctx, loading); err != nil {
			return nil, err
		}
	}

	// The current route is that of this moment: a link can have been refused since the mint
	// began.
	m.mu.Lock()
	d, r := from.data, m.route
	m.runs++
	run := m.runs
	m.mu.Unlock()
	if from.noRoute != nil {
		r = from.route
	}
	if !m.canTake(r, d) {
		r = generateIT // which only stands in for the current one
	}
	began = time.Now()
	in := wire.BotGuardIn{Program: d.Program, GlobalName: d.GlobalName, Binding: r.binding(d), Ytcfg: d.Ytcfg}
	answer, err := m.host.BotGuard(ctx, page, in, d.interpreter)
	if err != nil {
		return nil, fmt.Errorf("BotGuard: %w", err)
	}
	botGuardTook := time.Since(began)

	began = time.Now()
	integrityToken, life, err := m.exchange(ctx, r, from.noRoute == nil, d, answer)
	if err != nil {
		return nil, err
	}
	m.logger.Debug("[POT] new integrity token", "route", r, "lifetime", life, "dataAge", m.age(d.loaded).Round(time.Second),
		"page", pageTook.Round(time.Millisecond), "botguard", botGuardTook.Round(time.Millisecond),
		"exchange", time.Since(began).Round(time.Millisecond))

	m.mu.Lock()
	was := m.route
	if from.noRoute != nil { // the current route gave none, and this one did
		m.route = r
	}
	now := m.route
	mt = &minter{page, integrityToken, r, m.now(), life, from.gen, run}
	m.mu.Unlock()
	m.tellRoute(was, now, from.noRoute)
	return mt, nil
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
// next one. The current route changes if the refusal speaks against it.
//
// token is the one that the link carried, since when the link has had it, and linkSince when
// the link itself began: the zero time if YouTube judges its token at once.
func (m *Maker) LinkRefused(token string, since, linkSince time.Time) {
	m.mu.Lock()
	m.gen++
	m.letGo()
	m.usedUp = true
	was := m.route
	if m.speaksAgainstRoute(token, since, linkSince) {
		m.route = was.other()
	}
	now := m.route
	m.mu.Unlock()
	m.tellRoute(was, now, "YouTube refused a link that had a token by it")
}

// tellRoute puts a change of the current route into the log. When links are refused or no
// token can be made, that is the first question. why is what spoke against the old one.
func (m *Maker) tellRoute(was, now route, why any) {
	if was != now {
		m.logger.Info("[POT] the route to new tokens has changed", "was", was, "now", now, "why", why)
	}
}

// HoldsMinter reports whether the next token needs no new BotGuard run, as far as the maker
// knows. The worker may have left, and the page with it; the next mint finds that out.
func (m *Maker) HoldsMinter() bool { return m.held(0) != nil }

// CanStart reports whether script workers can be started, as the host's CanStart does.
func (m *Maker) CanStart() bool { return m.host.CanStart() }

// age is how long ago t was, by the clock on the wall. The zero time counts as long ago. So
// does a time that is yet to come: somebody has set the clock back since, and nothing may
// wait until it has caught up.
func (m *Maker) age(t time.Time) time.Duration {
	if age := m.now().Sub(t); age >= 0 {
		return age
	}
	return math.MaxInt64
}
