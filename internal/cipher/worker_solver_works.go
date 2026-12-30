package cipher

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// solverWork is something that is done for a player, once for all who need it. It
// belongs to none of them: it goes on when they leave, and what comes out is kept.
type solverWork struct {
	began time.Time
	done  chan struct{}

	// err is there when done is closed: why those who wait for the work have to stop. That
	// a way has failed is no such reason. They see it in the player, unless it is the fault
	// of an outage, which the player does not remember. Then err is a *wayFailed.
	err error

	// What a preparation has led to: the script, without JS, and the code of its player.
	// If it has failed because the worker ended, outage says that none could be started
	// anyway when it began.
	body   PlayerBody
	code   []byte
	outage bool
}

// join returns the work that goes by a name, and begins it if it is not under way. The
// caller holds s.mu.
func (s *WorkerSolver) join(p *solverPlayer, name string, do func(work *solverWork) error) *solverWork {
	if work := p.works[name]; work != nil {
		return work
	}
	work := &solverWork{began: time.Now(), done: make(chan struct{})}
	p.works[name] = work
	go func() {
		defer func() {
			if r := recover(); r != nil {
				work.err = fmt.Errorf("cipher: panic during %q for player %s: %v", name, p.id, r)
				s.logger.Error("cipher: panic while solving", "playerID", p.id, "work", name, "panic", r)
			}
			s.mu.Lock()
			delete(p.works, name)
			s.mu.Unlock()
			close(work.done)
		}()
		work.err = do(work)
	}()
	return work
}

// joinWay is the work that gets a way ready. file is what the folder has for it, nil if
// nobody has looked yet.
func (s *WorkerSolver) joinWay(p *solverPlayer, w solveWay, file *CompiledPlayer) *solverWork {
	return s.join(p, w.String(), func(*solverWork) error { return s.loadOrPrepare(p, w, file) })
}

// joinRecheck is the question to YouTube whether it still has the script that c is made
// of. Each of a player's two scripts has its own.
func (s *WorkerSolver) joinRecheck(p *solverPlayer, c *loadedPlayer) *solverWork {
	return s.join(p, "recheck "+c.way.variant(), func(*solverWork) error { return s.recheck(p, c) })
}

// joinPreparation is the work that has a script prepared, by the port or by ejs. What
// comes out is in the work, and belongs to whoever waits for it: a way that needs it, or
// a second opinion.
func (s *WorkerSolver) joinPreparation(p *solverPlayer, w solveWay, body PlayerBody) *solverWork {
	return s.join(p, "prepare "+w.String(), func(work *solverWork) (err error) {
		raw := []byte(body.JS)
		body.JS = "" // 3 MB, and nobody needs it any more
		couldStart := s.run.CanStart()
		work.body = body
		work.code, err = s.run.PreparePlayer(context.Background(), w.by(), raw)
		work.outage = errors.Is(err, jshost.ErrGone) && !couldStart
		return err
	})
}

// wait waits for a work until the caller's time is over. While no worker can be started,
// it keeps the host's rule for who may wait, because the host does not know of a caller
// that waits here. The rule is asked for once, when the caller meets the outage: by then
// it can have too little time, and one that has enough keeps on waiting. The work has
// begun before in any case, because only asking the host makes it try again.
//
// Nobody waits for the end of an outage if the learned pattern knows the answer.
func (s *WorkerSolver) wait(ctx context.Context, one *oneSolve, work *solverWork) error {
	poll := time.NewTicker(solverPoll)
	defer poll.Stop()
	for mayWait := false; ; {
		select {
		case <-work.done:
			return work.err
		default:
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !mayWait && !s.run.CanStart() {
			if s.patternKnows(one) {
				return errPatternKnows
			}
			if mayWait = jshost.MayWait(ctx); !mayWait {
				return jshost.ErrUnavailable
			}
		}
		select {
		case <-work.done:
		case <-ctx.Done():
		case <-poll.C:
		}
	}
}

// meet finds out where the solves of a player begin that the solver does not know yet:
// the folder has a file of the way that worked last. It also gets that way ready, because
// whoever asked may have left by then, and those who have not want to know how it went.
func (s *WorkerSolver) meet(p *solverPlayer) error {
	first := portMain
	file := s.fromFolder(p, portMain)
	if file != nil {
		first = solveWayOf(file.By, VariantMain)
	} else if !p.oneScript {
		if file = s.fromFolder(p, portTV); file != nil {
			first = solveWayOf(file.By, VariantTV)
		}
	}
	s.mu.Lock()
	p.begun, p.first = true, first
	work := s.joinWay(p, first, file)
	s.mu.Unlock()
	<-work.done
	return work.err
}

// loadOrPrepare has the worker load the player for a way: from the folder, or else
// prepared anew.
func (s *WorkerSolver) loadOrPrepare(p *solverPlayer, w solveWay, file *CompiledPlayer) error {
	variant := w.variant()
	if file == nil {
		file = s.fromFolder(p, w)
	}
	if file != nil {
		c := newLoadedPlayer(p.id, solveWayOf(file.By, variant), file.Body)
		outage, err := s.loadCode(c, file.Code)
		switch {
		case err == nil:
			s.mu.Lock()
			defer s.mu.Unlock()
			p.slots[variant].take(c, file.Checked)
			return nil
		case noWorker(err):
			return err
		case !doesNotLoad(err): // the worker ended over it, twice
			return s.refuse(p, &wayFailed{w, wallClock(), err, outage}, file.Body)
		}
		s.store.Remove(p.id, variant) // It is damaged. One that is made anew may do better.
	}
	return s.prepare(p, w)
}

// fromFolder returns a file that serves for a way, nil if there is none. What ejs has
// prepared serves for the port, too, but not the other way round.
func (s *WorkerSolver) fromFolder(p *solverPlayer, w solveWay) *CompiledPlayer {
	variant := w.variant()
	file, ok := s.store.Get(p.id, variant)
	if !ok || file.Body.URL != variantURL(p.id, variant) {
		return nil
	}
	s.mu.Lock()
	old := p.slots[variant].isOld(file.Body)
	s.mu.Unlock()
	if old {
		s.store.Remove(p.id, variant) // or a new start could begin with it
		return nil
	}
	if solveWayOf(file.By, variant) < w {
		return nil
	}
	return file
}

// prepare fetches a script, has it prepared, puts the result into the folder and loads
// it. Loading belongs to it because without a folder the worker is the only place that
// has the result.
func (s *WorkerSolver) prepare(p *solverPlayer, w solveWay) error {
	variant := w.variant()
	slot := p.slots[variant]
	body, checked, err := s.fetch(p, variant)
	if err != nil {
		return s.notFetched(p, variant, err)
	}
	s.mu.Lock()
	work := s.joinPreparation(p, w, body)
	s.mu.Unlock()
	<-work.done
	if noWorker(work.err) {
		return work.err
	}
	if work.err != nil {
		return s.refuse(p, &wayFailed{w, wallClock(), work.err, work.outage}, work.body)
	}

	c := newLoadedPlayer(p.id, w, work.body) // not body: the work can have begun with the script before
	s.mu.Lock()
	wanted := slot.wants(c)
	s.mu.Unlock()
	if !wanted {
		return nil
	}
	s.store.Put(p.id, variant, &CompiledPlayer{By: w.by(), Body: c.body, Checked: checked, Code: work.code})
	outage, err := s.loadCode(c, work.code)
	if noWorker(err) {
		return err
	}
	if err != nil {
		if doesNotLoad(err) {
			s.store.Remove(p.id, variant)
		}
		return s.refuse(p, &wayFailed{w, wallClock(), err, outage}, c.body)
	}
	s.logger.Debug("cipher: a player is prepared", "playerID", p.id, "way", w.String(), "took", wallClock().Sub(checked))

	s.mu.Lock()
	defer s.mu.Unlock()
	slot.take(c, checked)
	return nil
}

// fetch gets a script and notes that it is the one that YouTube has now.
//
// The main one can still be the script before that, although the files have told of
// another: a fetch that was under way ends with what it has begun with. So it is fetched
// once more then, and what comes is taken as it is. If the files tell of another one
// while this fetches, their word is the newer one, however often that happens.
func (s *WorkerSolver) fetch(p *solverPlayer, variant string) (body PlayerBody, checked time.Time, err error) {
	slot := p.slots[variant]
	for again := false; ; again = true {
		s.mu.Lock()
		before := slot.script
		s.mu.Unlock()
		if body, err = s.files.PlayerBody(context.Background(), p.id, variant); err != nil {
			return body, checked, err
		}
		checked = wallClock()
		s.mu.Lock()
		last := again || variant == VariantTV // nobody tells of that one
		if !slot.isOld(body) || last && slot.script == before {
			p.scriptIs(variant, body.SHA256, checked)
			s.mu.Unlock()
			return body, checked, nil
		}
		s.mu.Unlock()
	}
}

// loadCode loads a player, once more when the worker ends meanwhile. When it ends both
// times, outage says that none could be started anyway, at one of them.
func (s *WorkerSolver) loadCode(c *loadedPlayer, code []byte) (outage bool, err error) {
	for range 2 {
		outage = outage || !s.run.CanStart()
		if err = s.run.LoadPlayer(context.Background(), c.name, code); !errors.Is(err, jshost.ErrGone) {
			return false, err
		}
	}
	return outage, err
}

// doesNotLoad reports whether it is the code's fault that it was not loaded.
func doesNotLoad(err error) bool {
	switch workerKind(err) {
	case wire.KindScript, wire.KindTime, wire.KindMemory:
		return true
	}
	return false
}

// notFetched deals with a script that did not come, and says whether the solves have to
// stop. When YouTube has said that it is not there, neither the port nor ejs can do
// anything with it, but there is still the other script. When the connection broke, that
// one would not come either.
func (s *WorkerSolver) notFetched(p *solverPlayer, variant string, err error) error {
	if retryablePlayerFetch(err) {
		return err
	}
	if !errors.Is(err, ErrPlayerJSFetch) {
		err = fmt.Errorf("%w: %w", ErrPlayerJSFetch, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, by := range []wire.Preparer{wire.ByPort, wire.ByEjs} {
		w := solveWayOf(by, variant)
		p.refused[w] = &wayFailed{way: w, at: wallClock(), why: err}
	}
	return nil
}

// refuse leaves a way alone for a while, because it has failed with this script. If an
// outage is to blame, nothing is remembered, and those who wait have to hear of it: then
// refuse returns f. An old script is no reason to leave the new one alone.
func (s *WorkerSolver) refuse(p *solverPlayer, f *wayFailed, body PlayerBody) error {
	if f.outage {
		return f
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !p.slots[f.way.variant()].isOld(body) {
		p.refused[f.way] = f
	}
	return nil
}

// recheck asks YouTube whether the script that c is made of is still the current one. If
// it is not, the port gets the new one at once, whether or not somebody waits for it.
//
// The question carries the script's date, and YouTube's servers do not agree about those.
// An old script can have the date of the new one, and is confirmed by it for ever. So after
// a refused link YouTube has to send the script, and its bytes are compared.
func (s *WorkerSolver) recheck(p *solverPlayer, c *loadedPlayer) error {
	variant := c.way.variant()
	slot, body := p.slots[variant], c.body
	s.mu.Lock()
	if slot.linkRefused && !recently(slot.whole, solverWhole) {
		body.LastModified, slot.whole = "", wallClock()
	}
	slot.linkRefused = false
	s.mu.Unlock()
	answered := false
	defer func() { // also when the question ends with a panic
		if !answered {
			s.mu.Lock()
			defer s.mu.Unlock()
			p.unreachable = wallClock()
		}
	}()
	changed, err := s.files.Recheck(context.Background(), p.id, variant, body)
	now := wallClock()
	if err != nil {
		s.logger.Debug("cipher: YouTube could not be asked whether a player's script has changed", "playerID", p.id, "script", variant)
		return nil
	}
	answered = true
	s.logger.Debug("cipher: asked YouTube whether a player's script has changed", "playerID", p.id, "script", variant, "changed", changed)
	s.mu.Lock()
	old := slot.isOld(c.body) // somebody has told of another one meanwhile
	switch {
	case changed && !old:
		p.scriptIs(variant, anotherScript, now)
	case !old:
		slot.checked, slot.doubted = now, false
	}
	if changed {
		s.joinWay(p, solveWayOf(wire.ByPort, variant), nil)
	}
	s.mu.Unlock()
	if !changed && !old {
		s.confirm(p, c, now)
	}
	return nil
}

// confirm notes in the folder that YouTube still has the script, so that it is not asked
// again right after a new start.
func (s *WorkerSolver) confirm(p *solverPlayer, c *loadedPlayer, now time.Time) {
	variant := c.way.variant()
	file, ok := s.store.Get(p.id, variant)
	if !ok || file.Body != c.body {
		return // YouTube was not asked about this one
	}
	file.Checked = now
	s.store.Put(p.id, variant, file)
}
