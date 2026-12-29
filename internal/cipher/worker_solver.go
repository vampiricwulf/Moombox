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
	PreparePlayer(ctx context.Context, by string, raw []byte) ([]byte, error)
	LoadPlayer(ctx context.Context, player string, compiled []byte) error
	SolvePlayer(ctx context.Context, player string, sigs, ns []string) (wire.SolveOut, error)
	CanStart() bool // false while no worker can be started
}

// playerFiles is what the solver needs of *GojaResolver: the scripts as YouTube sends
// them, and the learned signature patterns.
type playerFiles interface {
	PlayerBody(ctx context.Context, playerID, variant string) (PlayerBody, error)
	Recheck(ctx context.Context, playerID, variant string, b PlayerBody) (changed bool, err error)
	sigSpec(playerID string, length int) ([]int, bool)
	putSigSpec(playerID string, length int, spec []int)
}

const (
	// solverRest is how long something that has failed is left alone: a way to solve a
	// player, or asking YouTube about its scripts. It is also how long a script counts as
	// the current one when its player fails.
	solverRest = 10 * time.Minute

	// solverDaily is how long a script counts as the current one while its player works.
	solverDaily = 24 * time.Hour

	// solverPatience is how long a solve waits at most to hear whether a script in doubt is
	// still the current one. It has been right so far, and somebody who renews a refused
	// link has 10 to 45 seconds for everything.
	solverPatience = 5 * time.Second

	// solverOneEvent is how long before a doubt YouTube's word still counts. Ten links that
	// are refused within a second are one event.
	solverOneEvent = time.Minute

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
// worker ended over it twice in a row.
//
// When a way answers what those before it could not, the player stays with it. The folder
// then has no file of the others, so that a new start of Moombox begins there as well.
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
		run:     run,
		files:   files,
		store:   store,
		logger:  logger,
		players: map[string]*solverPlayer{},
	}
}

// Sig answers an encrypted signature. Its errors are those of N.
func (s *WorkerSolver) Sig(ctx context.Context, playerID, encryptedSig string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Whoever asks the host now may have to wait a minute, and the pattern is at hand.
	if !s.run.CanStart() {
		if answer, ok := s.fromPattern(playerID, encryptedSig); ok {
			return answer, nil
		}
	}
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
//   - ErrPlayerJSStale: no way leads to an answer
//   - ErrPlayerJSFetch: the player's script could not be fetched
//   - ErrSidecarUnavailable, with jshost.ErrUnavailable: no worker can be started
//
// or it is, as it came, the error of ctx or jshost.ErrClosed. Only when ctx has ended
// does errors.Is find context.DeadlineExceeded or context.Canceled in it. No error holds
// the challenge or an answer.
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
// makes no sense for a player that all ways have failed on a short time ago, unless one
// has led to an answer since.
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
	return p == nil || !recently(p.nobody, solverRest)
}

// OnResult sets the function that hears of every solve that asked for a way: nil when
// one led to an answer, and the error when the solve failed. It does not hear of an
// answer from the learned pattern, which proves nothing about the ways, nor of a caller
// whose time was over.
func (s *WorkerSolver) OnResult(fn func(playerID string, err error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onResult = fn
}

func (s *WorkerSolver) report(ctx context.Context, one *oneSolve, err error) {
	switch {
	case err == nil && one.by == nil, // the pattern has answered
		err != nil && ctx.Err() != nil,
		err != nil && !one.asked:
		return
	}
	s.mu.Lock()
	fn := s.onResult
	s.mu.Unlock()
	if fn != nil {
		fn(one.p.id, err)
	}
}

// oneSolve is a challenge on its way to an answer.
type oneSolve struct {
	challenge string
	isN       bool // else it is a signature
	pattern   bool // the learned pattern may answer it

	p        *solverPlayer
	at       solveWay        // the way that it has come to
	tried    map[string]bool // the loaded players that have failed on it, by name
	patience time.Duration   // what is left of solverPatience
	asked    bool            // it did not only meet ways that are left alone
	by       *loadedPlayer   // who has answered it, nil for the pattern
}

// solve finds an answer. That the caller's time is over comes before everything else
// that could be said.
func (s *WorkerSolver) solve(ctx context.Context, playerID string, one *oneSolve) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	one.p, one.tried, one.patience = s.player(playerID), map[string]bool{}, solverPatience
	answer, err := s.tryWays(ctx, one)
	if err == nil {
		return answer, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	// Not every solve has come past the pattern when it fails.
	if one.pattern && !errors.Is(err, jshost.ErrClosed) {
		if answer, ok := s.fromPattern(playerID, one.challenge); ok {
			return answer, nil
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		err = notTheCallers{err}
	}
	return "", err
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
	first, err := s.begin(ctx, one)
	if err != nil {
		return "", err
	}
	var failed []*wayFailed
	for one.at = first; one.at < solveWays; {
		if p.oneScript && one.at.variant() == VariantTV {
			one.at++
			continue
		}
		// The pattern comes before ejs has to prepare anything. Where solves begin with
		// ejs, it has done that, and its answer is the better one.
		if one.pattern && one.at == max(ejsMain, first+1) {
			if answer, ok := s.fromPattern(p.id, one.challenge); ok {
				return answer, nil
			}
		}

		c, err := s.playerFor(ctx, one)
		if err == nil {
			if one.tried[c.name] {
				one.at++
				continue
			}
			changed, end := s.newsOfDoubt(ctx, one, c)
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
				s.answered(p, min(one.at, c.way), c)
				return answer, nil
			}
		}
		var f *wayFailed
		if !errors.As(err, &f) {
			return "", err
		}
		failed = append(failed, f)
		s.noteFailure(p, f)
		if c == nil { // it is left alone
			one.at++
			continue
		}

		one.tried[c.name] = true
		changed, err := s.scriptHasChanged(ctx, one, c)
		switch {
		case err != nil:
			return "", err
		case changed:
			one.at = solveWayOf(wire.ByPort, c.way.variant())
		case c.way >= one.at:
			one.at++
		default: // The port's player was in ejs's place, because it was new. ejs has its turn yet.
		}
	}
	return "", s.nobodyAnswers(p, failed)
}

// begin returns the way with which the solves of a player begin.
func (s *WorkerSolver) begin(ctx context.Context, one *oneSolve) (solveWay, error) {
	p := one.p
	s.mu.Lock()
	if p.begun {
		defer s.mu.Unlock()
		return p.first, nil
	}
	work := s.join(p, "begin", func() error { return s.meet(p) })
	s.mu.Unlock()
	if err := s.wait(ctx, one, work); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.first, nil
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

// playerFor returns the loaded player whose turn it is (solverPlayer.turn), and has it
// loaded or prepared first if need be. A *wayFailed says that the way is left alone.
func (s *WorkerSolver) playerFor(ctx context.Context, one *oneSolve) (*loadedPlayer, error) {
	p := one.p
	for {
		var work *solverWork
		s.mu.Lock()
		// Another solve may have found out meanwhile that the player's solves have to begin
		// further on. What comes before that is given up, and must not be prepared again.
		one.at = max(one.at, p.first)
		c, refusal := p.turn(one.at, one.tried)
		if c == nil && refusal == nil {
			work = s.joinWay(p, one.at, nil)
		}
		s.mu.Unlock()
		switch {
		case refusal != nil:
			return nil, refusal
		case c != nil:
			return c, nil
		}
		if err := s.wait(ctx, one, work); err != nil {
			return nil, err
		}
	}
}

// ask has a loaded player answer the challenge. When the worker does not have it any
// more, it is loaded again first. It returns the player that was asked last, or nil if
// there was none to load any more.
func (s *WorkerSolver) ask(ctx context.Context, one *oneSolve, c *loadedPlayer) (string, *loadedPlayer, error) {
	for deaths, losses := 0, 0; ; {
		one.asked = true
		answer, err := s.askWorker(ctx, c, one.challenge, one.isN)
		if err == nil {
			return answer, c, nil
		}
		if ctx.Err() != nil {
			return "", c, ctx.Err()
		}
		if end := noWorker(err); end != nil {
			return "", c, end
		}
		no := &wayFailed{c.way, wallClock(), err}
		refused := false
		switch kind := workerKind(err); {
		case errors.Is(err, jshost.ErrGone):
			deaths++
			refused = deaths == 2
		case kind == wire.KindTime, kind == wire.KindMemory:
			refused = true
		case kind == wire.KindNotLoaded && losses < solverReloads:
			losses++
		default:
			return "", c, no
		}

		s.mu.Lock()
		one.p.slots[c.way.variant()].lose(c)
		if refused {
			one.p.refused[c.way] = no
		}
		s.mu.Unlock()
		if refused {
			return "", c, no
		}
		if c, err = s.playerFor(ctx, one); err != nil {
			return "", nil, err
		}
	}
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

// newsOfDoubt reports whether YouTube has another script by now than the one that c is made
// of. c is about to be asked. YouTube only has to say something when the script is in
// doubt, and without an answer in time c is asked all the same. The time counts from the
// question, so whoever comes later does not wait for it once more.
func (s *WorkerSolver) newsOfDoubt(ctx context.Context, one *oneSolve, c *loadedPlayer) (changed bool, err error) {
	p := one.p
	slot := p.slots[c.way.variant()]
	for {
		s.mu.Lock()
		old := slot.isOld(c.body)
		if old || !slot.inDoubt() || recently(p.unreachable, solverRest) {
			s.mu.Unlock()
			return old, nil
		}
		work := s.joinRecheck(p, c)
		s.mu.Unlock()
		start := time.Now()
		select {
		case <-work.done:
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(min(one.patience, solverPatience-time.Since(work.began))):
			return false, nil
		}
		one.patience -= time.Since(start)
	}
}

// scriptHasChanged reports the same when c has just failed. Then YouTube is asked, unless
// it was a short time ago, and its answer is worth waiting for.
func (s *WorkerSolver) scriptHasChanged(ctx context.Context, one *oneSolve, c *loadedPlayer) (bool, error) {
	p := one.p
	slot := p.slots[c.way.variant()]
	for {
		s.mu.Lock()
		old := slot.isOld(c.body)
		current := recently(slot.checked, solverRest) && !slot.inDoubt()
		if old || current || recently(p.unreachable, solverRest) {
			s.mu.Unlock()
			return old, nil
		}
		work := s.joinRecheck(p, c)
		s.mu.Unlock()
		if err := s.wait(ctx, one, work); err != nil {
			return false, err
		}
	}
}

// answered remembers that c has answered a challenge, at way w of the solve. It is also
// the moment to ask YouTube the daily question about the script: nobody waits for it.
func (s *WorkerSolver) answered(p *solverPlayer, w solveWay, c *loadedPlayer) {
	var other string // the script whose file has failed
	var main, port *wayFailed
	s.mu.Lock()
	p.nobody = time.Time{}
	if w > p.first {
		other = p.stayWith(w)
	}
	if c.way.variant() == VariantTV && !p.toldTV && p.mainFailed != nil {
		p.toldTV, main = true, p.mainFailed
	}
	if c.way.by() == wire.ByEjs && !p.toldEjs && p.portFailed != nil {
		p.toldEjs, port = true, p.portFailed
	}
	slot := p.slots[c.way.variant()]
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

// noteFailure remembers what a way has failed with.
func (s *WorkerSolver) noteFailure(p *solverPlayer, f *wayFailed) {
	s.mu.Lock()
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
func (s *WorkerSolver) nobodyAnswers(p *solverPlayer, failed []*wayFailed) error {
	first, last := failed[0], failed[len(failed)-1]
	err := fmt.Errorf("%w: %w", ErrPlayerJSStale, first)
	if last != first {
		err = fmt.Errorf("%w; %w", err, last)
	}
	if !slices.ContainsFunc(failed, func(f *wayFailed) bool { return !errors.Is(f, ErrPlayerJSFetch) }) {
		err = fmt.Errorf("player %s: %w", p.id, first.why) // nobody had anything to try with
	}

	s.mu.Lock()
	for _, f := range failed { // those that are left alone have failed earlier
		if f.at.After(p.nobody) {
			p.nobody = f.at
		}
	}
	tell := !recently(p.toldNobody, solverRest)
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

// solverWork is something that is done for a player, once for all who need it. It
// belongs to none of them: it goes on when they leave, and what comes out is kept.
type solverWork struct {
	began time.Time
	done  chan struct{}

	// err is there when done is closed: why those who wait for the work have to stop. That
	// a way has failed is no such reason. They see it in the player.
	err error
}

// join returns the work that goes by a name, and begins it if it is not under way. The
// caller holds s.mu.
func (s *WorkerSolver) join(p *solverPlayer, name string, do func() error) *solverWork {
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
		work.err = do()
	}()
	return work
}

// joinWay is the work that gets a way ready. file is what the folder has for it, nil if
// nobody has looked yet.
func (s *WorkerSolver) joinWay(p *solverPlayer, w solveWay, file *CompiledPlayer) *solverWork {
	return s.join(p, w.String(), func() error { return s.loadOrPrepare(p, w, file) })
}

func (s *WorkerSolver) joinRecheck(p *solverPlayer, c *loadedPlayer) *solverWork {
	return s.join(p, "recheck", func() error { return s.recheck(p, c) })
}

// wait waits for a work until the caller's time is over. While no worker can be started,
// it keeps the host's rule for who may wait, because the host does not know of a caller
// that waits here. The rule is asked for once, when the caller meets the outage: by then
// it can have too little time, and one that has enough keeps on waiting. The work has
// begun before in any case, because only asking the host makes it try again.
func (s *WorkerSolver) wait(ctx context.Context, one *oneSolve, work *solverWork) error {
	one.asked = true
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
			if mayWait = jshost.MayWait(ctx); !mayWait {
				return noWorker(jshost.ErrUnavailable)
			}
		}
		select {
		case <-work.done:
		case <-ctx.Done():
		case <-poll.C:
		}
	}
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
		err := s.loadCode(c, file.Code)
		switch {
		case err == nil:
			s.mu.Lock()
			defer s.mu.Unlock()
			p.slots[variant].take(c, file.Checked)
			return nil
		case noWorker(err) != nil:
			return noWorker(err)
		case !doesNotLoad(err): // the worker ended over it, twice
			s.refuse(p, err, w)
			return nil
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
	ctx := context.Background()
	variant := w.variant()
	slot := p.slots[variant]
	s.mu.Lock()
	before := slot.script
	s.mu.Unlock()
	body, err := s.files.PlayerBody(ctx, p.id, variant)
	if err != nil {
		return s.notFetched(p, variant, err)
	}
	checked := wallClock()
	s.mu.Lock()
	if slot.script == before { // else somebody has heard of another one meanwhile
		p.scriptIs(variant, body.SHA256, checked)
	}
	s.mu.Unlock()
	raw := []byte(body.JS)
	body.JS = "" // 3 MB, and nobody needs it any more
	code, err := s.run.PreparePlayer(ctx, w.by(), raw)
	if end := noWorker(err); end != nil {
		return end
	}
	if err != nil {
		s.refuse(p, err, w)
		return nil
	}

	c := newLoadedPlayer(p.id, w, body)
	s.mu.Lock()
	wanted := slot.wants(c)
	s.mu.Unlock()
	if !wanted {
		return nil
	}
	s.store.Put(p.id, variant, &CompiledPlayer{By: w.by(), Body: body, Checked: checked, Code: code})
	err = s.loadCode(c, code)
	if end := noWorker(err); end != nil {
		return end
	}
	if err != nil {
		if doesNotLoad(err) {
			s.store.Remove(p.id, variant)
		}
		s.refuse(p, err, w)
		return nil
	}
	s.logger.Debug("cipher: a player is prepared", "playerID", p.id, "way", w.String(), "took", wallClock().Sub(checked))

	s.mu.Lock()
	defer s.mu.Unlock()
	slot.take(c, checked)
	return nil
}

// loadCode loads a player, once more when the worker ends meanwhile.
func (s *WorkerSolver) loadCode(c *loadedPlayer, code []byte) error {
	err := s.run.LoadPlayer(context.Background(), c.name, code)
	if errors.Is(err, jshost.ErrGone) {
		err = s.run.LoadPlayer(context.Background(), c.name, code)
	}
	return err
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
	s.refuse(p, err, solveWayOf(wire.ByPort, variant), solveWayOf(wire.ByEjs, variant))
	return nil
}

func (s *WorkerSolver) refuse(p *solverPlayer, why error, ways ...solveWay) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range ways {
		p.refused[w] = &wayFailed{w, wallClock(), why}
	}
}

// recheck asks YouTube whether the script that c is made of is still the current one. If
// it is not, the port gets the new one at once, whether or not somebody waits for it.
func (s *WorkerSolver) recheck(p *solverPlayer, c *loadedPlayer) error {
	variant := c.way.variant()
	changed, err := s.files.Recheck(context.Background(), p.id, variant, c.body)
	now := wallClock()
	if err != nil {
		s.logger.Debug("cipher: YouTube could not be asked whether a player's script has changed", "playerID", p.id, "script", variant)
		s.mu.Lock()
		defer s.mu.Unlock()
		p.unreachable = now
		return nil
	}
	s.logger.Debug("cipher: asked YouTube whether a player's script has changed", "playerID", p.id, "script", variant, "changed", changed)
	slot := p.slots[variant]
	s.mu.Lock()
	old := slot.isOld(c.body) // somebody has told of another one meanwhile
	switch {
	case changed && !old:
		p.scriptIs(variant, anotherScript, now)
	case !old:
		slot.checked = now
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
	p.slots[VariantTV].doubted = now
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

// fromPattern answers a signature from the pattern that was learned for its length.
func (s *WorkerSolver) fromPattern(playerID, encryptedSig string) (string, bool) {
	in := []rune(encryptedSig)
	spec, ok := s.files.sigSpec(playerID, len(in))
	if !ok {
		return "", false
	}
	answer, ok := applySigSpec(in, spec)
	return answer, ok && answer != ""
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
			// A pattern does not say which script it is from. One of an old script would
			// stay beside the new one.
			slot := p.slots[one.by.way.variant()]
			s.mu.Lock()
			current := !slot.isOld(one.by.body) && !slot.inDoubt()
			s.mu.Unlock()
			if current {
				s.files.putSigSpec(p.id, len(in), spec)
			}
			again = true // when it is dropped
		}
	case ctx.Err() != nil, noWorker(err) != nil, workerKind(err) == wire.KindNotLoaded:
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

func solveWayOf(by, variant string) solveWay {
	w := portMain
	if by == wire.ByEjs {
		w = ejsMain
	}
	if variant == VariantTV {
		w++
	}
	return w
}

func (w solveWay) by() string {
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

func (w solveWay) String() string { return w.by() + "/" + w.variant() }

// wayFailed is the error of one way. The next one may do better.
type wayFailed struct {
	way solveWay
	at  time.Time
	why error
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
	nobody      time.Time             // when all ways had failed, zero after an answer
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
		noPattern: map[int]bool{},
	}
}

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
// it could not. The other script is as if there had never been anything for it, and its
// file has to go, too: stayWith returns which one that is.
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
	slot.script, slot.checked = digest, now
	if before == "" || before == digest {
		return
	}
	port, ejs := solveWayOf(wire.ByPort, variant), solveWayOf(wire.ByEjs, variant)
	slot.now = nil
	p.refused[port], p.refused[ejs] = nil, nil
	p.first = min(p.first, port)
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
	doubted time.Time     // when something last spoke against it
}

// isOld reports whether a script is one that YouTube has replaced.
func (slot *playerSlot) isOld(body PlayerBody) bool {
	return slot.script != "" && slot.script != body.SHA256
}

// inDoubt reports whether YouTube has to say again that the script is the current one.
func (slot *playerSlot) inDoubt() bool {
	if slot.doubted.IsZero() {
		return false
	}
	return slot.checked.Before(slot.doubted.Add(-solverOneEvent)) || slot.checked.After(wallClock())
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

// noWorker returns what a solve ends with when it is not about the player: no worker can
// be started, or Moombox closes. Otherwise it returns nil.
func noWorker(err error) error {
	switch {
	case errors.Is(err, jshost.ErrUnavailable):
		return fmt.Errorf("%w: %w", ErrSidecarUnavailable, err)
	case errors.Is(err, jshost.ErrClosed):
		return err
	}
	return nil
}

// workerKind is how the worker says that a request has failed, "" if err is not from it.
func workerKind(err error) string {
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
// Answers stand there when ejs and the port find two that differ: they quote both.
func withoutSecrets(err error, challenge string) error {
	var e *wire.Error
	if !errors.As(err, &e) {
		return err
	}
	text := strings.ReplaceAll(quotedText.ReplaceAllString(e.Text, "…"), challenge, "…")
	return &wire.Error{Kind: e.Kind, Text: text}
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
