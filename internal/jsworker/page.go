// Package jsworker is the script worker: the part of Moombox that runs YouTube's
// scripts, in a process of its own. It has pages, in which Google's BotGuard runs
// and makes tokens, and players, which solve signatures and n.
//
// It opens no file and no connection. Everything comes with a request, and only
// the answer goes back.
package jsworker

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsassets"
	"github.com/vampiricwulf/Moombox/internal/jsengine"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// The page's own scripts, in the order in which they run. jsdom comes after the
// first. BotGuard can read them, so they are never compiled without their text.
var (
	//go:embed page/host.js
	hostJS string
	//go:embed page/page.js
	pageJS string
	//go:embed page/run.js
	runJS string
)

// driver is the object of those scripts that the worker calls.
const driver = `globalThis[Symbol.for("mb")]`

// page is an empty page of YouTube, on which BotGuard answers one challenge and
// then makes tokens. One goroutine may use it at a time.
type page struct {
	engine *jsengine.Engine
	ran    bool // BotGuard has been started
	closed bool
}

// openPage returns a page that has finished loading. BotGuard gives up on one that
// has not.
func openPage(ctx context.Context) (*page, error) {
	const doing = "opening the page"
	ctx, cancel := context.WithTimeout(ctx, wire.Limit(wire.OpOpenPage, ""))
	defer cancel()
	e, err := newEngine(engineMemory)
	if err != nil {
		return nil, failure(doing, err)
	}
	p := &page{engine: e}
	if err := p.open(ctx); err != nil {
		p.close()
		return nil, failure(doing, err)
	}
	return p, nil
}

func (p *page) open(ctx context.Context) error {
	opened := time.Now()
	now := func(string) string {
		return strconv.FormatFloat(float64(time.Since(opened).Microseconds())/1000, 'f', -1, 64)
	}
	if err := p.engine.Define("__now", now); err != nil {
		return err
	}
	if err := p.engine.Define("__randomHex", randomHex); err != nil {
		return err
	}
	if _, err := eval(ctx, p.engine, hostJS); err != nil {
		return err
	}
	if err := call(ctx, p.engine, func() error { return p.engine.RunCompiled(jsassets.Page()) }); err != nil {
		return err
	}
	if _, err := eval(ctx, p.engine, pageJS); err != nil {
		return err
	}
	return p.runUntil(ctx, `document.readyState==="complete"`)
}

// randomHex returns count random bytes for a script.
func randomHex(count string) string {
	n, _ := strconv.Atoi(count)
	bytes := make([]byte, max(n, 0))
	rand.Read(bytes) // never fails
	return hex.EncodeToString(bytes)
}

// close frees the page's memory. What its scripts still had to do is never done.
func (p *page) close() {
	p.closed = true
	p.engine.Close()
}

// botGuard has BotGuard answer a challenge.
func (p *page) botGuard(ctx context.Context, in wire.BotGuardIn, interpreter string) (string, error) {
	switch {
	case p.closed:
		return "", errClosed()
	case p.ran:
		return "", wire.NewError(wire.KindRequest, "BotGuard has already run on this page")
	}
	challenge, err := json.Marshal(map[string]any{
		"interpreter": interpreter,
		"globalName":  in.GlobalName,
		"program":     in.Program,
		"ytcfg":       in.Ytcfg,
		"binding":     in.Binding,
	})
	if err != nil {
		return "", wire.NewError(wire.KindRequest, "ytcfg or the binding is not JSON")
	}
	p.ran = true
	limit := wire.Limit(wire.OpBotGuard, "") / 2
	handOver := fmt.Sprintf("%s.challenge=JSON.parse(%s)", driver, quote(string(challenge)))
	if _, err := p.step(ctx, limit, "starting BotGuard", handOver, runJS); err != nil {
		return "", err
	}
	return p.step(ctx, limit, "asking BotGuard", driver+".answer()")
}

// token makes a token for binding with the integrity token that Google gave for
// BotGuard's answer.
func (p *page) token(ctx context.Context, integrityToken, binding string) (string, error) {
	switch {
	case p.closed:
		return "", errClosed()
	case !p.ran:
		return "", wire.NewError(wire.KindRequest, "BotGuard has not run on this page")
	case integrityToken == "": // BotGuard would make a token all the same
		return "", wire.NewError(wire.KindRequest, "the integrity token is empty")
	}
	return p.step(ctx, wire.Limit(wire.OpToken, ""), "making the token",
		fmt.Sprintf("%s.token(%s,%s)", driver, quote(integrityToken), quote(binding)))
}

func errClosed() error { return wire.NewError(wire.KindNotLoaded, "the page is closed") }

// step evaluates scripts, the last of which begins a step of run.js, and returns
// what the step results in. Whatever fell due on the page since the step before
// comes first. If anything fails, the page closes: its scripts may have been ended
// anywhere, and must not go on from there.
func (p *page) step(ctx context.Context, limit time.Duration, doing string, scripts ...string) (result string, err error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	done := false
	defer func() {
		if !done {
			p.close()
		}
	}()
	if _, err := p.round(ctx); err != nil {
		return "", failure(doing, err)
	}
	for _, script := range scripts {
		if _, err := eval(ctx, p.engine, script); err != nil {
			return "", failure(doing, err)
		}
	}
	if err := p.runUntil(ctx, driver+".over"); err != nil {
		return "", failure(doing, err)
	}
	if result, err = eval(ctx, p.engine, driver+".result()"); err != nil {
		return "", failure(doing, err)
	}
	done = true
	return result, nil
}

// runUntil lets the page's scripts go on until the script over says true.
func (p *page) runUntil(ctx context.Context, over string) error {
	for {
		idle, err := p.round(ctx)
		if err != nil {
			return err
		}
		if is, err := eval(ctx, p.engine, over); err != nil || is == "true" {
			return err
		}
		if idle == forever {
			return jsengine.ErrStopped // it never will
		}
		select {
		case <-time.After(idle):
		case <-ctx.Done():
			return jsengine.ErrStopped
		}
	}
}

// forever is for how long a page without timers has nothing to do.
const forever time.Duration = math.MaxInt64

// round runs the promise jobs that wait and the timers that are due, and returns
// for how long the page has nothing to do after that. An exception that nothing on
// the page catches is an error.
func (p *page) round(ctx context.Context) (idle time.Duration, err error) {
	if err := call(ctx, p.engine, p.engine.RunJobs); err != nil {
		return 0, err
	}
	next, err := eval(ctx, p.engine, driver+".runTimers()")
	if err != nil {
		return 0, err
	}
	idle = forever
	if ms, err := strconv.ParseInt(next, 10, 32); err == nil { // else it is Infinity, or weeks
		idle = time.Duration(ms) * time.Millisecond
	}
	return idle, call(ctx, p.engine, p.engine.RunJobs)
}
