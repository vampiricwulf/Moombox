package cipher

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// When YouTube refuses a link, something that the link was made with is not right. It can
// be the player's script, if YouTube has another one by now, and it can be an answer. The
// port of ejs is Moombox's own: an answer of its version of a player can be wrong and
// still look like one. So ejs is asked for a second opinion.

const (
	// opinionDelay is how long after a refused link that begins. Somebody renews the link
	// first, and has 45 seconds for that at most. ejs takes ten seconds of the processor,
	// and minutes on a small board.
	opinionDelay = time.Minute

	// opinionRest is how long after one that came to nothing there is no other one. When
	// YouTube refuses one link after the other, ejs must not keep a small board busy.
	opinionRest = time.Hour

	// opinionAnswers is how many answers of the port are compared with ejs's.
	opinionAnswers = 4

	// opinionWork is the name of a second opinion among the works of a player.
	opinionWork = "second opinion"
)

// portAnswers is what the port's version of a script has answered lately. It ends with
// that version: when YouTube has another script, or ejs's version takes its place.
type portAnswers struct {
	script string        // the digest
	last   []givenAnswer // of the kinds that ejs has not confirmed
	agreed map[bool]bool // the kinds that it has confirmed: n (true), signatures (false)

	failed time.Time // when a second opinion last came to nothing
	final  bool      // it was ejs that failed, so there is none any more
}

type givenAnswer struct {
	challenge, answer string
	isN               bool // else it is a signature
}

// remember keeps an answer of the port's version, if ejs has not confirmed that kind. A
// challenge that comes again counts once.
func (slot *playerSlot) remember(c *loadedPlayer, given givenAnswer) {
	if slot.isOld(c.body) || slot.now != nil && slot.now.way > c.way {
		return // something else has taken its place meanwhile
	}
	if slot.port == nil {
		slot.port = &portAnswers{script: c.body.SHA256, agreed: map[bool]bool{}}
	}
	port := slot.port
	if port.agreed[given.isN] {
		return
	}
	last := slices.DeleteFunc(port.last, func(g givenAnswer) bool { return g.challenge == given.challenge })
	last = append(last, given)
	port.last = last[max(0, len(last)-opinionAnswers):]
}

// agree notes that ejs has confirmed a kind of answers. Those that there are would only
// take the place of the other kind's.
func (port *portAnswers) agree(isN bool) {
	port.agreed[isN] = true
	port.last = slices.DeleteFunc(port.last, func(g givenAnswer) bool { return g.isN == isN })
}

// LinkRefused tells the solver that YouTube has refused a link that was made with this
// player (a 403). The player stays. But before it is used again, YouTube has to say that
// its script is still the current one. And if it is the port's version that is in use,
// ejs is asked for a second opinion a minute later, about the answers that it has not
// confirmed yet. There is none for an hour after one that came to nothing, and none any
// more if ejs cannot do this script.
//
// The solver only takes note here. The learned patterns are the caller's to drop, after
// this call: from now on none is learned from an answer that is in question.
func (s *WorkerSolver) LinkRefused(playerURL string) {
	if PlayerIDOf(playerURL) == "" {
		return
	}
	p := s.player(PlayerIDFromURL(playerURL))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, slot := range p.slots {
		slot.doubt()
		slot.linkRefused = slot.doubted
	}
	clear(p.noPattern)

	variant := p.first.variant()
	port := p.slots[variant].port
	if port == nil || len(port.last) == 0 || port.final || recently(port.failed, opinionRest) {
		return
	}
	given := slices.Clone(port.last)
	s.join(p, opinionWork, func(*solverWork) error {
		time.Sleep(opinionDelay)
		final, err := false, errBrokeOff
		defer func() { // also when it ends with a panic
			if err != nil {
				s.logger.Debug("cipher: no second opinion on a player", "playerID", p.id, "final", final, "err", err)
				s.mu.Lock()
				defer s.mu.Unlock()
				port.failed, port.final = wallClock(), final
			}
		}()
		final, err = s.secondOpinion(p, variant, port, given)
		return nil
	})
}

var (
	errNoScript      = errors.New("its script could not be fetched")
	errAnotherScript = errors.New("YouTube has another script by now")
	errNotThePorts   = errors.New("the port's version is not in use any more")
	errBrokeOff      = errors.New("it broke off")
)

// secondOpinion has ejs answer what the port's version of a script has answered. If one
// of the answers is another, ejs's version takes its place.
//
// That can take minutes, and nobody waits for it. An error says why it could not be done,
// or not for all answers, and final that it makes no sense to try it again.
func (s *WorkerSolver) secondOpinion(p *solverPlayer, variant string, port *portAnswers, given []givenAnswer) (final bool, err error) {
	s.opinions <- struct{}{} // one at a time, for all players
	defer func() { <-s.opinions }()

	w := solveWayOf(wire.ByEjs, variant)
	slot := p.slots[variant]
	inUse := func() bool { return slot.port == port && p.first.variant() == variant } // for whoever holds s.mu
	s.mu.Lock()
	used, refusal := inUse(), p.refusal(w)
	s.mu.Unlock()
	switch {
	case !used:
		return false, errNotThePorts
	case refusal != nil:
		return ejsFailed(refusal, false), refusal
	}

	body, err := s.files.PlayerBody(context.Background(), p.id, variant)
	if err != nil {
		return false, errNoScript // what err says can hold an address
	}
	checked := wallClock()
	if body.SHA256 != port.script {
		s.mu.Lock()
		defer s.mu.Unlock()
		if slot.port == port { // nobody else has told of it, as nobody does for the tv script
			p.scriptIs(variant, body.SHA256, checked)
		}
		return false, errAnotherScript
	}
	s.mu.Lock()
	work := s.joinPreparation(p, w, body)
	s.mu.Unlock()
	<-work.done
	if work.body.SHA256 != port.script { // it was under way already
		return false, errAnotherScript
	}
	if work.err != nil {
		return ejsFailed(work.err, work.outage), work.err
	}
	c := newLoadedPlayer(p.id, w, work.body)
	if outage, err := s.loadCode(c, work.code); err != nil {
		return ejsFailed(err, outage), err
	}
	confirmed, differs, err := s.compare(c, given)
	// One challenge without an answer says little. The next time there can be others.
	kind := workerKind(err)
	final = kind == wire.KindTime || kind == wire.KindMemory

	s.mu.Lock()
	if !inUse() {
		s.mu.Unlock()
		return final, errNotThePorts
	}
	if !differs {
		for isN, all := range confirmed {
			if all {
				port.agree(isN)
			}
		}
		s.mu.Unlock()
		if err == nil {
			s.logger.Debug("cipher: ejs agrees with the port about a player", "playerID", p.id, "answers", len(given))
		}
		return final, err
	}
	other := p.stayWith(w)
	slot.take(c, checked)
	p.toldEjs = true
	s.mu.Unlock()
	s.store.Remove(p.id, other)
	s.store.Put(p.id, variant, &CompiledPlayer{By: wire.ByEjs, Body: c.body, Checked: checked, Code: work.code})
	s.logger.Warn("cipher: YouTube refused a link that was made with this player, and yt-dlp's solver answers differently from Moombox's own. So yt-dlp's is used for this player from now on, and there is nothing to do",
		"playerID", p.id)
	return false, nil
}

// ejsFailed reports whether it is ejs that has failed on a script, or on what it has made
// of it. Then it would fail again. A worker that has ended counts as for any way: not in an
// outage.
func ejsFailed(err error, outage bool) bool {
	return doesNotLoad(err) || errors.Is(err, jshost.ErrGone) && !outage
}

// compare has a player answer the challenges that the port has answered. differs says that
// one of its answers is another one. Otherwise confirmed says of each kind, n (true) or
// signatures (false), whether it has given them all, and err why not.
//
// Each challenge is a request of its own, because one that fails would take the others
// with it.
func (s *WorkerSolver) compare(c *loadedPlayer, given []givenAnswer) (confirmed map[bool]bool, differs bool, err error) {
	confirmed = map[bool]bool{}
	for _, g := range given {
		confirmed[g.isN] = true
	}
	for _, g := range given {
		answer, failed := s.askWorker(context.Background(), c, g.challenge, g.isN)
		switch {
		case failed == nil && answer != g.answer:
			return nil, true, nil
		case failed != nil && workerKind(failed) != wire.KindScript:
			return nil, false, failed // the player is not loaded any more, or there is no worker
		case failed != nil:
			confirmed[g.isN], err = false, failed
		}
	}
	return confirmed, false, err
}
