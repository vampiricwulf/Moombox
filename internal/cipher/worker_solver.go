package cipher

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// PlayerRunner has the script worker prepare, load and ask players. *jshost.Host is the
// one that Moombox uses.
type PlayerRunner interface {
	PreparePlayer(ctx context.Context, by wire.Preparer, raw []byte) ([]byte, error)
	LoadPlayer(ctx context.Context, player string, compiled []byte) error
	SolvePlayer(ctx context.Context, player string, sigs, ns []string) (wire.SolveOut, error)
	CanStart() bool // false while no worker can be started
}

// playerFiles is what the solver needs of *Players: the scripts as YouTube sends them, and
// the learned signature patterns.
type playerFiles interface {
	PlayerBody(ctx context.Context, playerID, variant string) (PlayerBody, error)
	Recheck(ctx context.Context, playerID, variant string, b PlayerBody) (changed bool, err error)
	sigSpec(playerID string, length int) ([]int, bool)
	putSigSpec(playerID string, length int, spec []int) // an empty one is none
}

const (
	// solverRest is how long something that has failed is left alone: a way to solve a
	// player, or asking YouTube about its scripts. It is also how long a script counts as
	// the current one when its player fails.
	solverRest = 10 * time.Minute

	// solverDaily is how long a script counts as the current one while its player works.
	solverDaily = 24 * time.Hour

	// solverPatience is how long a solve waits in all to hear from YouTube whether the
	// scripts on its way are still the current ones. Somebody who renews a refused link has
	// 10 to 45 seconds for everything.
	solverPatience = 5 * time.Second

	// solverOneEvent is how long before a doubt YouTube's word still counts. Ten links that
	// are refused within a second are one event.
	solverOneEvent = time.Minute

	// solverWhole is how long after YouTube had to send a script no other refused link makes
	// it do so again. It has 3 MB.
	solverWhole = time.Hour

	// solverPlayers is how many players are remembered. YouTube uses a handful at a time.
	solverPlayers = 32

	// solverReloads is how often one solve has a player loaded again that the worker does
	// not have any more. The worker has room for a few only, so when more are in use, one
	// can be gone again before it is asked. That is no failure of the player, and trying
	// another way would only bring in one more. So the limit is a high one: it is only
	// there so that every solve ends.
	solverReloads = 20

	// solverPoll is how often a caller that waits looks whether it still should.
	solverPoll = 100 * time.Millisecond
)

// WorkerSolver answers YouTube's two challenges, the signature and n, with YouTube's own
// player, which runs in the script worker. There are four ways to an answer, and a solve
// takes the first that leads to one:
//
//	port/main   the Go port of yt-dlp's ejs prepares the player's main script
//	port/tv     it prepares the tv script, which gives the same answers
//	            for a signature: the learned pattern, which needs no script at all
//	ejs/main    ejs itself prepares the main script
//	ejs/tv      it prepares the tv script
//
// The port is done in less than a second. ejs needs ten, and minutes on a small board. It
// is the safety net for what the port cannot do yet.
//
// A challenge that fails says little about the player: it can be the odd one, and all
// others must go on being answered. So it only sends this one solve on to the next way. A
// way is left alone for a while (solverRest) when trying it again would cost much and
// change nothing: its preparation failed, it took too long or too much memory, or the
// worker ended over it twice in a row. But while no worker can be started, one that ends
// says nothing about the way.
//
// When a way answers what those before it could not, the player stays with it. The folder
// then has no file of the others, so that a new start of Moombox begins there as well.
//
// A player can have lost the one of its two functions and not the other. A download needs
// both. So an answer to a signature does not hide that no n is answered, or the other way
// round.
type WorkerSolver struct {
	run    PlayerRunner
	files  playerFiles
	store  *CompiledStore
	logger interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}

	opinions chan struct{} // holds one second opinion while it is under way

	// mu guards what follows and everything in a solverPlayer. While it is held, nobody
	// else is asked for anything: not the worker, YouTube, the folder or onResult.
	mu       sync.Mutex
	players  map[string]*solverPlayer
	order    []string // their IDs, the oldest first
	onResult func(playerID string, err error)
}

// NewWorkerSolver returns a solver that keeps what it has prepared in store.
func NewWorkerSolver(run PlayerRunner, files playerFiles, store *CompiledStore, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) *WorkerSolver {
	return &WorkerSolver{
		run:      run,
		files:    files,
		store:    store,
		logger:   logger,
		opinions: make(chan struct{}, 1),
		players:  map[string]*solverPlayer{},
	}
}

// Sig answers an encrypted signature. Its errors are those of N.
func (s *WorkerSolver) Sig(ctx context.Context, playerID, encryptedSig string) (string, error) {
	one := &oneSolve{challenge: encryptedSig, pattern: true}
	answer, err := s.solve(ctx, playerID, one)
	s.report(ctx, one, err)
	if err == nil && one.by != nil {
		s.learn(ctx, one, answer)
	}
	return answer, err
}

// N answers an encrypted n. An error wraps one of these:
//
//   - ErrNoSolverAnswers: no way leads to an answer
//   - ErrPlayerJSFetch: the player's script could not be fetched
//   - ErrSolverUnavailable, with jshost.ErrUnavailable: no worker can be started
//
// or it is, as it came, the error of ctx or jshost.ErrClosed. Only when ctx has ended
// does errors.Is find context.DeadlineExceeded or context.Canceled in it. No error holds
// the challenge or an answer.
//
// Why no worker can be started stands behind the text of jshost.ErrUnavailable, if the
// solve knows it: from the host, or because workers have ended over this player.
func (s *WorkerSolver) N(ctx context.Context, playerID, encryptedN string) (string, error) {
	one := &oneSolve{challenge: encryptedN, isN: true}
	answer, err := s.solve(ctx, playerID, one)
	s.report(ctx, one, err)
	return answer, err
}

// Check has a player answer one signature and one n, as a solve does, and leaves it
// ready for the next one. The learned pattern does not count, because it would answer
// without a worker, too. The caller has the result, so OnResult's function does not
// hear of it.
func (s *WorkerSolver) Check(ctx context.Context, playerURL string) error {
	if PlayerIDOf(playerURL) == "" {
		return fmt.Errorf("the address of a player: %w", ErrInputRequired)
	}
	playerID := PlayerIDFromURL(playerURL)
	if _, err := s.solve(ctx, playerID, &oneSolve{challenge: syntheticSigChallenge(100)}); err != nil {
		return err
	}
	_, err := s.solve(ctx, playerID, &oneSolve{challenge: "abcdefghijklmnop", isN: true})
	return err
}

// ChallengesSolvable reports whether it makes sense to ask for the answers of the player
// at an address. That no worker runs does not matter, as long as one can be started. It
// makes no sense for a player that all ways have failed on a short time ago, be it with a
// signature or with an n, unless one has led to such an answer since.
func (s *WorkerSolver) ChallengesSolvable(playerURL string) bool {
	if !s.run.CanStart() {
		return false
	}
	if PlayerIDOf(playerURL) == "" {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.players[PlayerIDFromURL(playerURL)]
	return p == nil || !recently(p.nobody[true], solverRest) && !recently(p.nobody[false], solverRest)
}

// OnResult sets the function that hears of every solve: nil when a way has led to an
// answer, and the error when none has. It does not hear of
//
//   - an answer from the learned pattern, which proves nothing about the ways
//   - an answer to a signature while no n of the player is answered, or the other way
//     round: no download works then
//   - a caller whose time was over
func (s *WorkerSolver) OnResult(fn func(playerID string, err error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onResult = fn
}

// ScriptChanged tells the solver which main script YouTube has now, by its digest. The
// player files call it for each one that is another than the last, and for the first one
// after a start. What was made from another script is not used any more. The tv script
// has probably changed along with it, so its player is not used before YouTube has been
// asked.
//
// The files call it in the middle of a fetch, which can be the solver's own. So it only
// takes note.
func (s *WorkerSolver) ScriptChanged(playerID, sha256 string) {
	p := s.player(playerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.slots[VariantMain].script == sha256 {
		return
	}
	now := wallClock()
	p.scriptIs(VariantMain, sha256, now)
	p.slots[VariantTV].doubt()
}

func (s *WorkerSolver) report(ctx context.Context, one *oneSolve, err error) {
	if err != nil && ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	fn := s.onResult
	if err == nil && (one.by == nil || one.p.failsOn(!one.isN)) {
		fn = nil
	}
	s.mu.Unlock()
	if fn != nil {
		fn(one.p.id, err)
	}
}

// oneSolve is a challenge on its way to an answer.
type oneSolve struct {
	challenge string
	isN       bool // else it is a signature

	pattern bool   // the learned pattern may answer it, and has not been asked yet
	known   string // the pattern's answer

	p        *solverPlayer
	at       solveWay            // the way that it has come to
	tried    map[string]bool     // the loaded players that have failed on it, by name
	gaveUp   map[solveWay]string // the ways that have failed for a reason of their own, each with the script that it had
	patience time.Duration       // what is left of solverPatience
	by       *loadedPlayer       // who has answered it, nil for the pattern
}

// errPatternKnows ends a solve whose answer is in oneSolve.known.
var errPatternKnows = errors.New("the learned pattern knows the answer")

// solve finds an answer. That the caller's time is over comes before everything else
// that could be said.
//
// For a signature the learned pattern is asked once, before anything that takes long: the
// end of an outage, or a preparation by ejs. At the latest it is asked before the solve
// fails.
func (s *WorkerSolver) solve(ctx context.Context, playerID string, one *oneSolve) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	one.p, one.patience = s.player(playerID), solverPatience
	one.tried, one.gaveUp = map[string]bool{}, map[solveWay]string{}
	if !s.run.CanStart() && s.patternKnows(one) {
		return one.known, nil
	}
	answer, err := s.tryWays(ctx, one)
	switch {
	case err == nil:
		return answer, nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, jshost.ErrClosed):
		return "", err
	case s.patternKnows(one):
		return one.known, nil
	}
	if errors.Is(err, jshost.ErrUnavailable) {
		err = fmt.Errorf("%w: %w", ErrSolverUnavailable, err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		err = notTheCallers{err}
	}
	return "", err
}

// patternKnows asks the learned pattern, if that has not been done in this solve, and
// reports whether the answer is there.
func (s *WorkerSolver) patternKnows(one *oneSolve) bool {
	if one.pattern {
		one.pattern = false
		one.known = s.fromPattern(one.p.id, one.challenge)
	}
	return one.known != ""
}

// notTheCallers is an error that comes from the end of somebody else's time: the HTTP
// client has limits of its own, for example. They end with the same errors as a caller's
// context, and whoever asks for these wants to know whether the caller has given up. So
// they cannot be found in it, but everything else can.
type notTheCallers struct{ error }

func (e notTheCallers) Is(target error) bool {
	return target != context.DeadlineExceeded && target != context.Canceled && errors.Is(e.error, target)
}

func (e notTheCallers) As(target any) bool { return errors.As(e.error, target) }

// tryWays takes one way after the other, from the one with which the player's solves
// begin, until one leads to an answer.
func (s *WorkerSolver) tryWays(ctx context.Context, one *oneSolve) (string, error) {
	p := one.p
	var failed []*wayFailed
	for one.at < solveWays {
		if p.oneScript && one.at.variant() == VariantTV {
			one.at++
			continue
		}
		c, err := s.playerFor(ctx, one)
		if err == nil {
			if one.tried[c.name] {
				one.at++
				continue
			}
			changed, end := s.changed(ctx, one, c, false)
			if end != nil {
				return "", end
			}
			if changed {
				one.at = solveWayOf(wire.ByPort, c.way.variant()) // which has the first try with a new script
				continue
			}
			var answer string
			if answer, c, err = s.ask(ctx, one, c); err == nil {
				one.by = c
				s.answered(one, answer)
				return answer, nil
			}
		}
		var f *wayFailed
		if !errors.As(err, &f) {
			if err == jshost.ErrUnavailable { // it does not wait for a worker (see wait)
				err = turnedAway(failed)
			}
			return "", err
		}
		failed = append(failed, f)
		if !f.outage {
			s.noteFailure(one, f)
		}
		if c == nil { // it is left alone, or could not be got ready
			one.at++
			continue
		}

		one.tried[c.name] = true
		if !f.outage {
			changed, err := s.changed(ctx, one, c, true)
			if err != nil {
				return "", err
			}
			if changed {
				one.at = solveWayOf(wire.ByPort, c.way.variant())
				continue
			}
		}
		// When the port's player was in ejs's place, because it was new, ejs has its turn yet.
		if c.way >= one.at {
			one.at++
		}
	}
	if s.patternKnows(one) {
		return "", errPatternKnows
	}
	for _, f := range failed {
		if f.outage { // so not all of them have had a try
			return "", fmt.Errorf("%w: %v", jshost.ErrUnavailable, f.why)
		}
	}
	return "", s.nobodyAnswers(one, failed)
}

// turnedAway is the error of a solve that does not wait for a worker. If a way of its player
// has failed because workers ended over it, or had to be killed, that can be why there is
// none, and perhaps nobody else knows. Then the error says so. It mentions no other failure,
// and none in an outage that was there before, because whoever looks for the player that is
// to blame goes by whether there is a reason.
func turnedAway(failed []*wayFailed) error {
	for _, f := range slices.Backward(failed) {
		if !f.outage && (errors.Is(f, jshost.ErrGone) || workerKind(f) == wire.KindTime) {
			return fmt.Errorf("%w: %v", jshost.ErrUnavailable, f.why)
		}
	}
	return jshost.ErrUnavailable
}

// playerFor returns the loaded player whose turn it is (solverPlayer.turn), and has it
// loaded or prepared first if need be. A *wayFailed says that the way is left alone, or
// that an outage kept it from being got ready.
func (s *WorkerSolver) playerFor(ctx context.Context, one *oneSolve) (*loadedPlayer, error) {
	p := one.p
	for looked := false; ; {
		var work *solverWork
		s.mu.Lock()
		// Another solve may have found out meanwhile that the player's solves have to begin
		// further on. What comes before that is given up, and must not be prepared again.
		one.at = max(one.at, p.first)
		c, refusal := p.turn(one.at, one.tried)
		look := one.pattern && !looked && p.begun && one.at.by() == wire.ByEjs
		if c == nil && refusal == nil {
			switch {
			case !p.begun:
				work = s.join(p, "begin", func(*solverWork) error { return s.meet(p) })
			case !look:
				work = s.joinWay(p, one.at, nil)
			}
		}
		s.mu.Unlock()
		switch {
		case refusal != nil:
			return nil, refusal
		case c != nil:
			return c, nil
		case work == nil:
			// ejs only has to prepare what the folder does not have.
			if s.fromFolder(p, one.at) == nil && s.patternKnows(one) {
				return nil, errPatternKnows
			}
			looked = true
			continue
		}
		if err := s.wait(ctx, one, work); err != nil {
			s.mu.Lock()
			one.at = max(one.at, p.first) // the way that err is about, if the solve has just begun
			s.mu.Unlock()
			return nil, err
		}
	}
}

// ask has a loaded player answer the challenge. When the worker does not have it any
// more, it is loaded again first. It returns the player that was asked last, or nil if
// there was none to load any more.
func (s *WorkerSolver) ask(ctx context.Context, one *oneSolve, c *loadedPlayer) (string, *loadedPlayer, error) {
	var ended [solveWays]struct { // the workers that have ended over a way's player
		times  int
		outage bool // none could be started anyway, at one of these times
	}
	for losses := 0; ; {
		couldStart := s.run.CanStart()
		answer, err := s.askUnlessKnown(ctx, one, c)
		if err == nil {
			return answer, c, nil
		}
		switch {
		case ctx.Err() != nil:
			return "", c, ctx.Err()
		case errors.Is(err, errPatternKnows), noWorker(err):
			return "", c, err
		}
		f := &wayFailed{way: c.way, at: wallClock(), why: err}
		refused := false
		switch kind := workerKind(err); {
		case errors.Is(err, jshost.ErrGone):
			e := &ended[c.way]
			e.times++
			e.outage = e.outage || !couldStart
			refused, f.outage = e.times == 2, e.outage
		case kind == wire.KindTime, kind == wire.KindMemory:
			refused = true
		case kind == wire.KindNotLoaded && losses < solverReloads:
			losses++
		default:
			return "", c, f
		}

		s.mu.Lock()
		one.p.slots[c.way.variant()].lose(c)
		s.mu.Unlock()
		if refused {
			_ = s.refuse(one.p, f, c.body)
			return "", c, f
		}
		if c, err = s.playerFor(ctx, one); err != nil {
			return "", nil, err
		}
	}
}

// askUnlessKnown asks the worker. The host lets a request wait for the end of an outage,
// also of one that begins meanwhile. A signature does not have to wait if its pattern
// knows the answer.
func (s *WorkerSolver) askUnlessKnown(ctx context.Context, one *oneSolve, c *loadedPlayer) (answer string, err error) {
	if !one.pattern {
		return s.askWorker(ctx, c, one.challenge, one.isN)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var got string
	s.mu.Lock()
	work := s.join(one.p, fmt.Sprintf("ask %p", one), func(*solverWork) (err error) {
		got, err = s.askWorker(ctx, c, one.challenge, one.isN)
		return err
	})
	s.mu.Unlock()
	if err := s.wait(ctx, one, work); err != nil {
		return "", err
	}
	return got, nil
}

// askWorker asks the worker once. An answer that is none is a failure of the script.
func (s *WorkerSolver) askWorker(ctx context.Context, c *loadedPlayer, challenge string, isN bool) (string, error) {
	var sigs, ns []string
	if isN {
		ns = []string{challenge}
	} else {
		sigs = []string{challenge}
	}
	out, err := s.run.SolvePlayer(ctx, c.name, sigs, ns)
	if err != nil {
		return "", withoutSecrets(err, challenge)
	}
	if isN {
		answer := out.Ns[challenge]
		if err := checkNResult(challenge, answer); err != nil {
			return "", wire.NewError(wire.KindScript, err.Error())
		}
		return answer, nil
	}
	answer := out.Sigs[challenge]
	if answer == "" {
		return "", wire.NewError(wire.KindScript, "empty signature result")
	}
	return answer, nil
}

// changed reports whether YouTube has another script by now than the one that c is made
// of. When c is about to be asked, YouTube only has to say something if the script is in
// doubt. When c has just failed, it also has to if its last word is a while ago.
//
// A solve waits for no more than solverPatience in all, whatever comes up on its way. Then
// it goes on with what it has, and YouTube's word counts for the next ones. The time counts
// from the question, too, so that whoever comes later does not wait for it once more.
func (s *WorkerSolver) changed(ctx context.Context, one *oneSolve, c *loadedPlayer, failed bool) (bool, error) {
	p := one.p
	slot := p.slots[c.way.variant()]
	var work *solverWork
	s.mu.Lock()
	ask := slot.doubted || failed && !recently(slot.checked, solverRest)
	if ask && !recently(p.unreachable, solverRest) {
		work = s.joinRecheck(p, c)
	}
	s.mu.Unlock()
	if work != nil {
		start := time.Now()
		select {
		case <-work.done:
		case <-ctx.Done():
		case <-time.After(min(one.patience, solverPatience-time.Since(work.began))):
		}
		one.patience -= time.Since(start)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slot.isOld(c.body), ctx.Err()
}

// answered remembers who has answered a challenge, and with what. It is also the moment
// to ask YouTube the daily question about the script: nobody waits for it.
func (s *WorkerSolver) answered(one *oneSolve, answer string) {
	p, c := one.p, one.by
	var other string // the script whose file has failed
	var main, port *wayFailed
	s.mu.Lock()
	delete(p.nobody, one.isN)
	if w := min(one.at, c.way); w > p.first && one.allFailedBefore(w) {
		other = p.stayWith(w)
	}
	if !p.failsOn(!one.isN) { // else downloads do not work
		if c.way.variant() == VariantTV && !p.toldTV && p.mainFailed != nil {
			p.toldTV, main = true, p.mainFailed
		}
		if c.way.by() == wire.ByEjs && !p.toldEjs && p.portFailed != nil {
			p.toldEjs, port = true, p.portFailed
		}
	}
	slot := p.slots[c.way.variant()]
	if c.way.by() == wire.ByPort {
		slot.remember(c, givenAnswer{one.challenge, answer, one.isN})
	}
	if !recently(slot.checked, solverDaily) && !recently(p.unreachable, solverRest) {
		s.joinRecheck(p, c)
	}
	s.mu.Unlock()

	if other != "" {
		s.store.Remove(p.id, other)
	}
	if main != nil {
		s.logger.Warn("cipher: this player's main script did not work, so its tv script is used from now on. Downloads work, and there is nothing to do",
			"playerID", p.id, "err", main)
	}
	if port != nil {
		s.logger.Warn("cipher: Moombox's own solver could not do this player, so yt-dlp's is used. Downloads work, and there is nothing to do. The first one with a new player can take longer to begin",
			"playerID", p.id, "err", port)
	}
}

// allFailedBefore reports whether every way before w has failed for a reason of its own,
// or was left alone because it had. An outage is no such reason, nor is a script that
// YouTube has replaced since. The caller holds WorkerSolver.mu.
func (one *oneSolve) allFailedBefore(w solveWay) bool {
	p := one.p
	for v := p.first; v < w; v++ {
		if p.oneScript && v.variant() == VariantTV {
			continue
		}
		if script, failed := one.gaveUp[v]; !failed || script != p.slots[v.variant()].script {
			return false
		}
	}
	return true
}

// noteFailure remembers what a way has failed with. If ejs's version of the script was in
// the port's place, the port's way is done with, too.
func (s *WorkerSolver) noteFailure(one *oneSolve, f *wayFailed) {
	p := one.p
	s.mu.Lock()
	script := p.slots[f.way.variant()].script
	one.gaveUp[f.way] = script
	if f.way > one.at {
		one.gaveUp[one.at] = script
	}
	if f.way.variant() == VariantMain {
		p.mainFailed = f
	}
	if f.way.by() == wire.ByPort {
		p.portFailed = f
	}
	s.mu.Unlock()
	s.logger.Debug("cipher: a way to solve this player failed", "playerID", p.id, "err", f)
}

// nobodyAnswers is the end of a solve for which all ways have failed.
func (s *WorkerSolver) nobodyAnswers(one *oneSolve, failed []*wayFailed) error {
	p := one.p
	first, last := failed[0], failed[len(failed)-1]
	err := fmt.Errorf("%w: %w", ErrNoSolverAnswers, first)
	if last != first {
		err = fmt.Errorf("%w; %w", err, last)
	}
	if !slices.ContainsFunc(failed, func(f *wayFailed) bool { return !errors.Is(f, ErrPlayerJSFetch) }) {
		err = fmt.Errorf("player %s: %w", p.id, first.why) // nobody had anything to try with
	}

	s.mu.Lock()
	// If YouTube has another script by now, nobody has tried that one yet.
	nobody := one.allFailedBefore(solveWays)
	for _, f := range failed { // those that are left alone have failed earlier
		if nobody && f.at.After(p.nobody[one.isN]) {
			p.nobody[one.isN] = f.at
		}
	}
	tell := nobody && !recently(p.toldNobody, solverRest)
	if tell {
		p.toldNobody = wallClock()
	}
	s.mu.Unlock()
	if tell {
		s.logger.Warn("cipher: nobody can solve this player. Most YouTube downloads that need it fail or have a lower quality until that changes",
			"playerID", p.id, "err", err)
	}
	return err
}

// fromPattern answers a signature from the pattern that was learned for its length, or
// with nothing if there is none.
func (s *WorkerSolver) fromPattern(playerID, encryptedSig string) string {
	in := []rune(encryptedSig)
	spec, ok := s.files.sigSpec(playerID, len(in))
	if !ok {
		return ""
	}
	answer, ok := applySigSpec(in, spec)
	if !ok {
		return ""
	}
	return answer
}

// learn learns the pattern for signatures as long as the one that was just answered, if
// there is none. All that a player does to a signature is to move characters around and
// to leave some out. So its answer to one in which every character is another one says
// what it does to all of that length.
//
// This is a request of its own. Its characters are no real signature's, and a player
// that fails on them would fail the real one along with them. Whatever goes wrong says
// nothing about the player.
func (s *WorkerSolver) learn(ctx context.Context, one *oneSolve, answer string) {
	p, in := one.p, []rune(one.challenge)
	if len(in) > maxSigSpecLength {
		return
	}
	if _, ok := s.files.sigSpec(p.id, len(in)); ok {
		return
	}
	s.mu.Lock()
	hopeless := p.noPattern[len(in)] // or somebody else is learning it
	p.noPattern[len(in)] = true
	s.mu.Unlock()
	if hopeless {
		return
	}

	again := false // the next signature can try it again
	synthetic, err := s.askWorker(ctx, one.by, syntheticSigChallenge(len(in)), false)
	switch {
	case err == nil:
		var spec []int
		for _, r := range synthetic {
			spec = append(spec, int(r))
		}
		if got, ok := applySigSpec(in, spec); ok && got == answer {
			// A pattern does not say where it is from. One of an old script would stay
			// beside the new one, and one of a player that answers wrongly would outlive it.
			slot := p.slots[one.by.way.variant()]
			trusted := func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return !slot.isOld(one.by.body) && !slot.doubted && p.works[opinionWork] == nil && one.by.way >= p.first
			}
			if trusted() {
				s.files.putSigSpec(p.id, len(in), spec)
				if !trusted() { // the patterns may have been dropped before this one came
					s.files.putSigSpec(p.id, len(in), nil)
				}
			}
			again = true // when it is dropped
		}
	case ctx.Err() != nil, noWorker(err), workerKind(err) == wire.KindNotLoaded:
		again = true
	}
	if again {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(p.noPattern, len(in))
		return
	}
	s.logger.Debug("cipher: no pattern for this player's signatures", "playerID", p.id, "length", len(in), "err", err)
}

// maxSigSpecLength is the longest signature that a pattern is learned for. Real ones have
// about a hundred characters.
const maxSigSpecLength = 1024

// applySigSpec is yt-dlp's solve_sig: "".join(s[i] for i in spec). An index
// outside in (a spec stored for another length, a damaged file) is no answer.
func applySigSpec(in []rune, spec []int) (string, bool) {
	out := make([]rune, len(spec))
	for i, idx := range spec {
		if idx < 0 || idx >= len(in) {
			return "", false
		}
		out[i] = in[idx]
	}
	return string(out), true
}

// syntheticSigChallenge is yt-dlp's "".join(map(chr, range(L))): position i
// holds the character whose code is i, so the answer names, character by
// character, the input position it came from.
func syntheticSigChallenge(length int) string {
	r := make([]rune, length)
	for i := range r {
		r[i] = rune(i)
	}
	return string(r)
}

// noWorker reports whether err is not about a player: no worker can be started, or
// Moombox closes.
func noWorker(err error) bool {
	return errors.Is(err, jshost.ErrUnavailable) || errors.Is(err, jshost.ErrClosed)
}

// workerKind is how the worker says that a request has failed, "" if err is not from it.
func workerKind(err error) wire.Kind {
	var e *wire.Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}

// quotedText is what stands in quotation marks. The end may be cut off.
var quotedText = regexp.MustCompile(`"(\\.|[^"\\])*"?`)

// withoutSecrets takes the challenge and all answers out of what the worker says, because
// it can end up in the log. The text is the script's, which can put its challenge there.
// Answers stand there when ejs and the port find two that differ: they quote both. The last
// words of a worker that has ended are treated in the same way.
func withoutSecrets(err error, challenge string) error {
	clean := func(text string) string {
		return strings.ReplaceAll(quotedText.ReplaceAllString(text, "…"), challenge, "…")
	}
	var e *wire.Error
	if errors.As(err, &e) {
		return &wire.Error{Kind: e.Kind, Text: clean(e.Text)}
	}
	if errors.Is(err, jshost.ErrGone) {
		return fmt.Errorf("%w%s", jshost.ErrGone, clean(strings.TrimPrefix(err.Error(), jshost.ErrGone.Error())))
	}
	return err
}

// wallClock is the time without Go's own clock, which can stand still while the computer
// sleeps: what has rested over night has rested long enough.
func wallClock() time.Time { return time.Now().Round(0) }

// recently reports whether at is less than d ago. A time that has yet to come was made
// with a wrong clock and is not recent.
func recently(at time.Time, d time.Duration) bool {
	ago := wallClock().Sub(at)
	return ago >= 0 && ago < d
}
