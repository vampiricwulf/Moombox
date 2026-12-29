package cipher

import (
	"context"
	"errors"
	"slices"
	"time"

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

	// opinionAnswers is how many answers of the port are compared with ejs's.
	opinionAnswers = 4

	// opinionWork is the name of a second opinion among the works of a player.
	opinionWork = "second opinion"
)

// portAnswers is what the port's version of a script has answered lately. It ends with
// that version: when YouTube has another script, or ejs's version takes its place.
type portAnswers struct {
	script string // the digest
	last   []givenAnswer
	agreed bool // ejs has given the same ones, so it is not asked again
}

type givenAnswer struct {
	challenge, answer string
	isN               bool // else it is a signature
}

// remember keeps an answer of the port's version. A challenge that comes again counts
// once.
func (slot *playerSlot) remember(c *loadedPlayer, given givenAnswer) {
	if slot.isOld(c.body) || slot.now != nil && slot.now.way > c.way {
		return // something else has taken its place meanwhile
	}
	if slot.port == nil {
		slot.port = &portAnswers{script: c.body.SHA256}
	}
	last := slices.DeleteFunc(slot.port.last, func(g givenAnswer) bool { return g.challenge == given.challenge })
	last = append(last, given)
	slot.port.last = last[max(0, len(last)-opinionAnswers):]
}

// LinkRefused tells the solver that YouTube has refused a link that was made with this
// player (a 403). The player stays. But before it is used again, YouTube has to say that
// its script is still the current one. And if it is the port's version that is in use,
// ejs is asked for a second opinion a minute later.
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
	now := wallClock()
	for _, slot := range p.slots {
		slot.doubted = now
	}
	clear(p.noPattern)

	variant := p.first.variant()
	if port := p.slots[variant].port; port != nil && !port.agreed {
		given := slices.Clone(port.last)
		s.join(p, opinionWork, func(*solverWork) error {
			time.Sleep(opinionDelay)
			if err := s.secondOpinion(p, variant, port, given); err != nil {
				s.logger.Debug("cipher: no second opinion on a player", "playerID", p.id, "err", err)
			}
			return nil
		})
	}
}

var (
	errNoScript      = errors.New("its script could not be fetched")
	errAnotherScript = errors.New("YouTube has another script by now")
	errNotThePorts   = errors.New("the port's version is not in use any more")
)

// secondOpinion has ejs answer what the port's version of a script has answered. If one
// of the answers is another, ejs's version takes its place.
//
// That can take minutes, and nobody waits for it. An error says why it could not be done.
// Nothing has changed then, and the next refused link can lead to another try.
func (s *WorkerSolver) secondOpinion(p *solverPlayer, variant string, port *portAnswers, given []givenAnswer) error {
	s.opinions <- struct{}{} // one at a time, for all players
	defer func() { <-s.opinions }()

	w := solveWayOf(wire.ByEjs, variant)
	slot := p.slots[variant]
	s.mu.Lock()
	inUse, refusal := slot.port == port, p.refusal(w)
	s.mu.Unlock()
	switch {
	case !inUse:
		return errNotThePorts
	case refusal != nil:
		return refusal
	}

	body, err := s.files.PlayerBody(context.Background(), p.id, variant)
	if err != nil {
		return errNoScript // what err says can hold an address
	}
	checked := wallClock()
	if body.SHA256 != port.script {
		return errAnotherScript
	}
	s.mu.Lock()
	work := s.joinPreparation(p, w, body)
	s.mu.Unlock()
	<-work.done
	if work.err != nil {
		return work.err
	}
	if work.body.SHA256 != port.script { // it was under way already
		return errAnotherScript
	}
	c := newLoadedPlayer(p.id, w, work.body)
	if _, err := s.loadCode(c, work.code); err != nil {
		return err
	}
	differs, err := s.answersDiffer(c, given)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if slot.port != port {
		s.mu.Unlock()
		return errNotThePorts
	}
	if !differs {
		port.agreed = true
		s.mu.Unlock()
		s.logger.Debug("cipher: ejs agrees with the port about a player", "playerID", p.id, "answers", len(given))
		return nil
	}
	other := p.stayWith(w)
	slot.take(c, checked)
	p.toldEjs = true
	s.mu.Unlock()
	s.store.Remove(p.id, other)
	s.store.Put(p.id, variant, &CompiledPlayer{By: wire.ByEjs, Body: c.body, Checked: checked, Code: work.code})
	s.logger.Warn("cipher: YouTube refused a link that was made with this player, and yt-dlp's solver answers differently from Moombox's own. So yt-dlp's is used for this player from now on, and there is nothing to do",
		"playerID", p.id)
	return nil
}

// answersDiffer reports whether a player gives another answer to one of these challenges.
// Each is a request of its own, because one that fails would take the others with it. An
// error says that one has failed and the others are the same.
func (s *WorkerSolver) answersDiffer(c *loadedPlayer, given []givenAnswer) (differs bool, err error) {
	for _, g := range given {
		answer, failed := s.askWorker(context.Background(), c, g.challenge, g.isN)
		switch {
		case failed != nil:
			err = failed
		case answer != g.answer:
			return true, nil
		}
	}
	return false, err
}
