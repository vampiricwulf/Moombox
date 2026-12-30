package cipher

import (
	"fmt"
	"slices"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// solveWay is one of the ways to an answer: who prepares the player, and which of its
// scripts. A smaller one is tried first.
type solveWay int

const (
	portMain solveWay = iota
	portTV
	ejsMain
	ejsTV
	solveWays // how many there are
)

func solveWayOf(by wire.Preparer, variant string) solveWay {
	w := portMain
	if by == wire.ByEjs {
		w = ejsMain
	}
	if variant == VariantTV {
		w++
	}
	return w
}

func (w solveWay) by() wire.Preparer {
	if w >= ejsMain {
		return wire.ByEjs
	}
	return wire.ByPort
}

func (w solveWay) variant() string {
	if w == portTV || w == ejsTV {
		return VariantTV
	}
	return VariantMain
}

func (w solveWay) String() string { return string(w.by()) + "/" + w.variant() }

// wayFailed is the error of one way. The next one may do better.
type wayFailed struct {
	way    solveWay
	at     time.Time
	why    error
	outage bool // the worker has ended, but none could be started anyway: that says nothing about the way
}

func (f *wayFailed) Error() string { return f.way.String() + ": " + f.why.Error() }

func (f *wayFailed) Unwrap() error { return f.why }

// solverPlayer is what the solver remembers of a player. WorkerSolver.mu guards all of
// it but id, oneScript and the slots map, which never change. The compiled code is not
// here: the folder has it, and the worker.
type solverPlayer struct {
	id        string
	oneScript bool                   // both scripts have the same address, so there is no tv
	slots     map[string]*playerSlot // for each script
	works     map[string]*solverWork // what is under way, by its name

	first solveWay // with which its solves begin
	begun bool     // that is known

	refused     [solveWays]*wayFailed // the last time that each way was refused, which counts for a while
	nobody      map[bool]time.Time    // when all ways had failed on an n (true) or a signature (false), until one is answered
	unreachable time.Time             // when YouTube could not be asked about it
	noPattern   map[int]bool          // the lengths of signatures whose pattern is being learned or cannot be

	// For the warnings, each of which is worth one line: what main and what the port failed
	// with last, and what the operator knows already.
	mainFailed, portFailed *wayFailed
	toldTV, toldEjs        bool
	toldNobody             time.Time
}

func newSolverPlayer(playerID string) *solverPlayer {
	return &solverPlayer{
		id:        playerID,
		oneScript: variantURL(playerID, VariantMain) == variantURL(playerID, VariantTV),
		slots:     map[string]*playerSlot{VariantMain: {}, VariantTV: {}},
		works:     map[string]*solverWork{},
		nobody:    map[bool]time.Time{},
		noPattern: map[int]bool{},
	}
}

// player returns what is remembered of a player. When there are too many, the oldest one
// goes for which nothing is being done.
func (s *WorkerSolver) player(playerID string) *solverPlayer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.players[playerID]; p != nil {
		return p
	}
	for len(s.order) >= solverPlayers {
		i := slices.IndexFunc(s.order, func(id string) bool { return len(s.players[id].works) == 0 })
		if i < 0 {
			break
		}
		delete(s.players, s.order[i])
		s.order = slices.Delete(s.order, i, i+1)
	}
	p := newSolverPlayer(playerID)
	s.players[playerID] = p
	s.order = append(s.order, playerID)
	return p
}

// failsOn reports whether the last n, or the last signature, was one that nobody could
// answer.
func (p *solverPlayer) failsOn(n bool) bool { return !p.nobody[n].IsZero() }

// refusal says why a way is left alone, nil if it is not.
func (p *solverPlayer) refusal(w solveWay) *wayFailed {
	if f := p.refused[w]; f != nil && recently(f.at, solverRest) {
		return f
	}
	return nil
}

// turn says whose turn it is at way w of a solve that has tried some already. There can be
// a loaded player for that script which it has not tried. That is the one then, whoever
// prepared it: ejs may have taken the port's place, or a new script may have come while
// the solve waited for ejs. Otherwise w is left alone, or its own player comes back, tried
// as it is, or w has to be got ready: then turn returns nothing.
func (p *solverPlayer) turn(w solveWay, tried map[string]bool) (*loadedPlayer, *wayFailed) {
	now := p.slots[w.variant()].now
	if now != nil {
		if !tried[now.name] && p.refusal(now.way) == nil {
			return now, nil
		}
		w = max(w, now.way)
	}
	if refusal := p.refusal(w); refusal != nil {
		return nil, refusal
	}
	if now != nil && now.way == w {
		return now, nil
	}
	return nil, nil
}

// stayWith makes a way the one with which solves begin. It has answered what those before
// it could not. The other script has no player any more, and its file has to go, too:
// stayWith returns which one that is.
func (p *solverPlayer) stayWith(w solveWay) (other string) {
	other = VariantTV
	if w.variant() == VariantTV {
		other = VariantMain
	}
	p.first = w
	p.slots[other].now = nil
	return other
}

// scriptIs notes which script YouTube has now, by its digest. If it is another one than
// before, everything about that one is forgotten. The port has the first try with the new
// one, and patterns that could not be learned can be learned from it.
func (p *solverPlayer) scriptIs(variant, digest string, now time.Time) {
	slot := p.slots[variant]
	before := slot.script
	slot.script, slot.checked, slot.doubted = digest, now, false
	if before == "" || before == digest {
		return
	}
	port, ejs := solveWayOf(wire.ByPort, variant), solveWayOf(wire.ByEjs, variant)
	slot.now, slot.port = nil, nil
	p.refused[port], p.refused[ejs] = nil, nil
	p.first = min(p.first, port)
	clear(p.nobody)
	clear(p.noPattern)
}

// anotherScript is the digest of a script that YouTube has now and nobody has seen yet.
const anotherScript = "another"

// playerSlot is the place for the compiled form of one script. There is one of it at any
// time: what ejs prepared takes the place of what the port did.
type playerSlot struct {
	now     *loadedPlayer // what the worker has, as far as Moombox knows; nil for nothing
	script  string        // the digest of the script that YouTube has, "" while nobody knows
	checked time.Time     // when YouTube last said so
	doubted bool          // something has spoken against it since
	port    *portAnswers  // what the port's version of it has answered; nil for nothing, and when ejs's is there

	linkRefused bool      // that was a refused link, and YouTube has not been asked since
	whole       time.Time // when YouTube last had to send the script (see recheck)
}

// isOld reports whether a script is one that YouTube has replaced.
func (slot *playerSlot) isOld(body PlayerBody) bool {
	return slot.script != "" && slot.script != body.SHA256
}

// doubt notes that something speaks against the script. YouTube has to say again that it is
// the current one, unless it has just done so.
func (slot *playerSlot) doubt() {
	if !recently(slot.checked, solverOneEvent) {
		slot.doubted = true
	}
}

// wants reports whether c is of any use: not when its script is an old one, and not when
// it is the port's and ejs has been there meanwhile.
func (slot *playerSlot) wants(c *loadedPlayer) bool {
	return !slot.isOld(c.body) && (slot.now == nil || slot.now.way <= c.way)
}

// take puts c, which was just loaded, into the slot, if it is wanted there.
func (slot *playerSlot) take(c *loadedPlayer, checked time.Time) {
	if !slot.wants(c) {
		return
	}
	slot.now, slot.script = c, c.body.SHA256
	if c.way.by() == wire.ByEjs {
		slot.port = nil
	}
	if checked.After(slot.checked) {
		slot.checked = checked
	}
}

// lose notes that the worker does not have c any more. When there is something else in
// the slot, c has been loaded again or replaced since, and that is no news.
func (slot *playerSlot) lose(c *loadedPlayer) {
	if slot.now == c {
		slot.now = nil
	}
}

// loadedPlayer is a compiled player that the worker has loaded. It never changes, and
// loading it again makes a new one.
type loadedPlayer struct {
	name string // for the worker
	way  solveWay
	body PlayerBody // the script, without JS
}

// newLoadedPlayer gives a player a name that only fits its content. So one that was
// changed or replaced is never mistaken for the one that is loaded, and nothing has to
// be unloaded.
func newLoadedPlayer(playerID string, w solveWay, body PlayerBody) *loadedPlayer {
	return &loadedPlayer{fmt.Sprintf("%s/%v/%.12s", playerID, w, body.SHA256), w, body}
}
