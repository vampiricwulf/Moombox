package cipher

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

const (
	solverPlayerID = "abcd1234"
	solverN        = "nChallenge_16-xy"
	solverSigA     = "AOq0QJ8wRAIgXyZ-0123456789_abcdefghij"
	solverSigB     = "AOq0QJ8wRgIhAPq-9876543210_jihgfedcba" // as long as the other one
)

// solverWorld is what a WorkerSolver has around it: YouTube with the two scripts of a
// player, the host with its worker, and the learned patterns. It behaves as they do and
// notes what is asked of it, in order.
//
// A script reads "main#1": which of the two it is, and that YouTube has not changed it
// yet. Prepared it reads "port main#1". So the notes tell what was done with what, and
// the answer to an n tells who gave it.
type solverWorld struct {
	solver   *WorkerSolver
	log      *solverLog
	patterns solverPatterns
	turn     chan struct{} // holds one request while the worker loads a player or solves with one

	mu      sync.Mutex
	notes   []solverNote
	scripts map[string]int           // the numbers of YouTube's scripts, which begin with 1
	late    int                      // so many fetches of the main script have begun before its last change and end with the one before
	cached  map[string]string        // the digest of each player's main script in the files' cache
	told    map[string]string        // the one that the solver was told of since the start
	loaded  []string                 // the names of the players in the worker; the one used longest ago comes first
	names   map[string]string        // what each name has ever stood for
	fails   func(n solverNote) error // what goes wrong; nil for nothing

	// The host's rules. One worker that ends without having answered anything is followed
	// by the next at once. With the second in a row an outage begins. There is a pause
	// before each start then, and the first answer ends it.
	worker   int           // goes up when the worker ends
	gone     chan struct{} // closed when this worker dies
	serves   bool          // it has been started
	answered bool          // it has answered something
	deaths   int           // in a row
	outage   time.Time     // since when there is one
	pause    time.Duration
	next     time.Time     // when the next start is due
	starts   chan struct{} // nil while a worker can be started; closed when one can be again
}

// solverNote is one thing that was asked of a solverWorld.
type solverNote struct {
	// fetch and recheck are for YouTube; prepare, load and solve for the worker. A miss
	// is a solve with a player that is not loaded, a probe one with the synthetic
	// signature. A solve is sent before it is one of them, and heard afterwards. A script
	// arrives when it has been fetched and nobody has it yet.
	doing     string
	what      string
	challenge string
}

// solverAnswer is a failure that is none for the worker: it answers with this text.
type solverAnswer string

func (solverAnswer) Error() string { return "an answer" }

type solverPatterns interface {
	sigSpec(playerID string, length int) ([]int, bool)
	putSigSpec(playerID string, length int, spec []int)
	drop(playerID string)
}

// inSolverBubble runs a test in a bubble, where time only passes when everybody waits.
// Whatever is still asleep in the end gets the time to wake up, because the clock stands
// still as soon as the test has returned.
func inSolverBubble(t *testing.T, test func(t *testing.T)) {
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Hour)
		test(t)
	})
}

func inSolverWorld(t *testing.T, test func(t *testing.T, w *solverWorld)) {
	inSolverBubble(t, func(t *testing.T) {
		test(t, newSolverWorld(t.TempDir(), &solverSpecs{}))
	})
}

func runInSolverWorld(t *testing.T, name string, test func(t *testing.T, w *solverWorld)) {
	t.Run(name, func(t *testing.T) { inSolverWorld(t, test) })
}

func newSolverWorld(dir string, patterns solverPatterns) *solverWorld {
	w := &solverWorld{
		log:      &solverLog{},
		patterns: patterns,
		turn:     make(chan struct{}, 1),
		scripts:  map[string]int{VariantMain: 1, VariantTV: 1},
		cached:   map[string]string{},
		told:     map[string]string{},
		names:    map[string]string{},
		gone:     make(chan struct{}),
	}
	w.solver = NewWorkerSolver(w, w, NewCompiledStore(dir, w.log), w.log)
	return w
}

// restart is a new start of Moombox: a new solver with the same folder, and no worker.
func (w *solverWorld) restart() {
	synctest.Wait()
	w.solver = NewWorkerSolver(w, w, w.solver.store, w.log)
	clear(w.told)
	w.workerEnds()
}

// workerEnds has the worker leave because it is idle. What it is doing all the same comes
// to its end.
func (w *solverWorld) workerEnds() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ends()
}

// ends is for whoever holds w.mu.
func (w *solverWorld) ends() {
	w.worker++
	w.gone = make(chan struct{})
	w.serves, w.answered, w.loaded = false, false, nil
}

// dies ends a worker over a request, once for all whose requests were in it.
func (w *solverWorld) dies(worker int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.worker != worker {
		return
	}
	if !w.answered {
		w.deaths++
		if w.deaths == 2 && w.outage.IsZero() {
			w.outage = time.Now()
		}
		if !w.outage.IsZero() {
			w.pause = min(max(2*w.pause, 500*time.Millisecond), 30*time.Second)
			w.next = time.Now().Add(w.pause)
		}
	}
	close(w.gone)
	w.ends()
}

// answers notes that a worker has answered something.
func (w *solverWorld) answers(worker int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.worker == worker {
		w.answered = true
	}
	if w.starts == nil {
		w.deaths, w.outage, w.pause = 0, time.Time{}, 0
	}
}

// outageBegins ends the worker, and none can be started until outageEnds.
func (w *solverWorld) outageBegins() {
	w.workerEnds()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.starts, w.outage = make(chan struct{}), time.Now()
}

func (w *solverWorld) outageEnds() {
	w.mu.Lock()
	defer w.mu.Unlock()
	close(w.starts)
	w.starts, w.outage = nil, time.Time{}
}

// youTubeChanges gives a script another content at the same address.
func (w *solverWorld) youTubeChanges(variant string) { w.youTubeHas(variant, 2) }

// youTubeHas makes a script the first, or the second, that there ever was.
func (w *solverWorld) youTubeHas(variant string, number int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scripts[variant] = number
}

// clockGoesBack sets the computer's clock back. That of a bubble cannot be set. But for the
// solver it is the same when what it remembers of its scripts has happened later.
func (w *solverWorld) clockGoesBack(by time.Duration) {
	w.solver.mu.Lock()
	defer w.solver.mu.Unlock()
	for _, p := range w.solver.players {
		for _, slot := range p.slots {
			slot.checked = slot.checked.Add(by)
		}
	}
}

// failing says what goes wrong from now on.
func (w *solverWorld) failing(fails func(n solverNote) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fails = fails
}

// onlySolves makes the players of all others fail on every challenge.
func (w *solverWorld) onlySolves(who ...string) {
	w.failing(func(n solverNote) error {
		if (n.doing == "solve" || n.doing == "probe") && !slices.Contains(who, n.what) {
			return wire.NewError(wire.KindScript, "no solutions from "+n.what)
		}
		return nil
	})
}

// note notes what somebody asks for and returns what goes wrong with it.
func (w *solverWorld) note(doing, what, challenge string) error {
	w.solverIsUnlocked()
	n := solverNote{doing, what, challenge}
	w.mu.Lock()
	w.notes = append(w.notes, n)
	fails := w.fails
	w.mu.Unlock()
	if fails == nil {
		return nil
	}
	return fails(n)
}

// solverIsUnlocked never returns when the solver asks somebody while it holds its lock.
func (w *solverWorld) solverIsUnlocked() bool {
	w.solver.mu.Lock()
	defer w.solver.mu.Unlock()
	return true
}

// did returns what was done of one kind, in order, once everything has come to rest.
func (w *solverWorld) did(doing string) []string {
	synctest.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	var what []string
	for _, n := range w.notes {
		if n.doing == doing {
			what = append(what, n.what)
		}
	}
	return what
}

func (w *solverWorld) wantDid(t *testing.T, when, doing string, want ...string) {
	t.Helper()
	if got := w.did(doing); !slices.Equal(got, want) {
		t.Errorf("%s: %s %q, want %q", when, doing, got, want)
	}
}

// forget drops the notes that there are.
func (w *solverWorld) forget() {
	synctest.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.notes = nil
}

func (w *solverWorld) n(t *testing.T) (string, error) {
	return w.solver.N(t.Context(), solverPlayerID, solverN)
}

// wantN asks for one n and checks who answers.
func (w *solverWorld) wantN(t *testing.T, when, who string) {
	t.Helper()
	if got, err := w.n(t); err != nil || got != solverN+" by "+who {
		t.Errorf("%s: N = %q, %v, want the answer of %q", when, got, err, who)
	}
}

// wantSig asks for one signature and checks the answer.
func (w *solverWorld) wantSig(t *testing.T, when, sig string) {
	t.Helper()
	if got, err := w.solver.Sig(t.Context(), solverPlayerID, sig); err != nil || got != solverTurned(sig) {
		t.Errorf("%s: Sig = %q, %v, want %q", when, got, err, solverTurned(sig))
	}
}

// wantStale asks for one n that nobody can answer.
func (w *solverWorld) wantStale(t *testing.T, when string) {
	t.Helper()
	if got, err := w.n(t); !errors.Is(err, ErrPlayerJSStale) {
		t.Errorf("%s: N = %q, %v, want ErrPlayerJSStale", when, got, err)
	}
}

// file returns what the folder has for a script.
func (w *solverWorld) file(t *testing.T, variant string) *CompiledPlayer {
	t.Helper()
	file, ok := w.solver.store.Get(solverPlayerID, variant)
	if !ok {
		t.Fatalf("there is no file for the %s script", variant)
	}
	return file
}

// wantNoFile checks that the folder has nothing for a script.
func (w *solverWorld) wantNoFile(t *testing.T, when, variant string) {
	t.Helper()
	if _, ok := w.solver.store.Get(solverPlayerID, variant); ok {
		t.Errorf("%s: the folder has a file for the %s script", when, variant)
	}
}

// wantTook checks how much time has passed since start.
func wantTook(t *testing.T, what string, start time.Time, want time.Duration) {
	t.Helper()
	if took := time.Since(start); took < want || took > want+500*time.Millisecond {
		t.Errorf("%s took %v, want %v", what, took, want)
	}
}

// solverGo runs f beside the test and returns a channel that is closed when it is done.
func solverGo(t *testing.T, f func()) (done chan struct{}) {
	done = make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		f()
	}()
	return done
}

// burst has several callers ask for an n at once and checks who answers them.
func (w *solverWorld) burst(t *testing.T, callers int, who string) {
	t.Helper()
	var all []chan struct{}
	for i := range callers {
		all = append(all, solverGo(t, func() {
			n := fmt.Sprintf("nChallenge_number%d", i)
			if got, err := w.solver.N(t.Context(), solverPlayerID, n); err != nil || got != n+" by "+who {
				t.Errorf("caller %d of %d gets %q, %v, want the answer of %q", i, callers, got, err, who)
			}
		}))
	}
	for _, done := range all {
		<-done
	}
}

// solverTurned does to a signature what players do: it moves characters around and
// leaves some out.
func solverTurned(sig string) string {
	r := []rune(sig)
	slices.Reverse(r)
	r[1], r[4] = r[4], r[1]
	return string(r[1:])
}

// What a WorkerSolver asks of the files.

func (w *solverWorld) script(playerID, variant string) PlayerBody {
	w.mu.Lock()
	defer w.mu.Unlock()
	js := fmt.Sprintf("%s#%d", variant, w.scripts[variant])
	return PlayerBody{
		JS:           js,
		URL:          variantURL(playerID, variant),
		LastModified: "the day of " + js,
		SHA256:       fmt.Sprintf("%x", sha256.Sum256([]byte(js))),
	}
}

func (w *solverWorld) PlayerBody(_ context.Context, playerID, variant string) (PlayerBody, error) {
	if err := w.note("fetch", variant, ""); err != nil {
		return PlayerBody{}, err
	}
	b := w.script(playerID, variant)
	if variant == VariantMain {
		if old, late := w.isLate(playerID); late {
			return old, nil
		}
		w.filesGet(playerID, b)
	}
	return b, w.note("arrive", variant, "")
}

// isLate returns the main script from before its last change, if there is a fetch that was
// under way then. The files say nothing about that one.
func (w *solverWorld) isLate(playerID string) (old PlayerBody, late bool) {
	w.mu.Lock()
	late = w.late > 0
	if late {
		w.late--
		w.scripts[VariantMain]--
	}
	w.mu.Unlock()
	if !late {
		return old, false
	}
	old = w.script(playerID, VariantMain)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scripts[VariantMain]++
	return old, true
}

func (w *solverWorld) Recheck(_ context.Context, playerID, variant string, b PlayerBody) (bool, error) {
	if err := w.note("recheck", variant, ""); err != nil {
		return false, err
	}
	now := w.script(playerID, variant)
	if now.SHA256 == b.SHA256 {
		return false, nil
	}
	if variant == VariantMain {
		w.filesGet(playerID, now)
	}
	w.patterns.drop(playerID)
	return true, nil
}

// filesGet is what the files do with a main script that has come, before anybody sees it.
// Another one than the last ends what was learned from that. They tell the solver of it,
// and also of the first one after a start.
func (w *solverWorld) filesGet(playerID string, b PlayerBody) {
	w.mu.Lock()
	before := w.cached[playerID]
	news := w.told[playerID] != b.SHA256
	w.cached[playerID], w.told[playerID] = b.SHA256, b.SHA256
	w.mu.Unlock()
	if before != "" && before != b.SHA256 {
		w.patterns.drop(playerID)
	}
	if news {
		w.solverIsUnlocked()
		w.solver.ScriptChanged(playerID, b.SHA256)
	}
}

// somebodyFetches has the files fetch the main script for somebody else. That is what
// happens for the signature timestamp.
func (w *solverWorld) somebodyFetches() {
	w.filesGet(solverPlayerID, w.script(solverPlayerID, VariantMain))
}

func (w *solverWorld) sigSpec(playerID string, length int) ([]int, bool) {
	w.solverIsUnlocked()
	return w.patterns.sigSpec(playerID, length)
}

func (w *solverWorld) putSigSpec(playerID string, length int, spec []int) {
	w.solverIsUnlocked()
	w.patterns.putSigSpec(playerID, length, spec)
}

// solverSpecs keeps learned patterns in memory.
type solverSpecs struct{ m sync.Map }

func (s *solverSpecs) sigSpec(playerID string, length int) ([]int, bool) {
	spec, ok := s.m.Load(fmt.Sprint(playerID, length))
	if !ok {
		return nil, false
	}
	return spec.([]int), true
}

func (s *solverSpecs) putSigSpec(playerID string, length int, spec []int) {
	s.m.Store(fmt.Sprint(playerID, length), spec)
}

func (s *solverSpecs) drop(playerID string) {
	s.m.Range(func(key, _ any) bool {
		if strings.HasPrefix(key.(string), playerID) {
			s.m.Delete(key)
		}
		return true
	})
}

// knowsPattern gives the player a pattern for signatures as long as sig.
func (w *solverWorld) knowsPattern(sig string) {
	var spec []int
	for _, r := range solverTurned(syntheticSigChallenge(len(sig))) {
		spec = append(spec, int(r))
	}
	w.patterns.putSigSpec(solverPlayerID, len(sig), spec)
}

// What a WorkerSolver asks of the host.

func (w *solverWorld) CanStart() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.starts == nil && (w.outage.IsZero() || w.serves)
}

var (
	errSolverNoWorker = fmt.Errorf("%w: exit code 3", jshost.ErrUnavailable)
	errSolverGone     = fmt.Errorf("%w: exit code 3", jshost.ErrGone)
)

// aWorker waits until there is a worker, as the host lets a caller wait: not at all, or
// until a minute of the outage has passed. A start that is due is made for whoever asks,
// also when that one is turned away.
func (w *solverWorld) aWorker(ctx context.Context) error {
	for mayWait := false; ; {
		w.mu.Lock()
		starts, over := w.starts, w.outage.Add(time.Minute)
		if starts == nil && (w.outage.IsZero() || w.serves) {
			w.serves = true
			w.mu.Unlock()
			return nil
		}
		w.serves = starts == nil && !time.Now().Before(w.next)
		serves, next := w.serves, w.next
		w.mu.Unlock()
		if mayWait = mayWait || jshost.MayWait(ctx); !mayWait || !time.Now().Before(over) {
			return errSolverNoWorker
		}
		if serves {
			return nil
		}
		if starts != nil || over.Before(next) {
			next = over
		}
		select {
		case <-starts:
		case <-time.After(time.Until(next)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// inWorker does something in the worker. When that dies over another request, this one
// fails with it, or is repeated once. Loading and solving happen one at a time, and a
// caller that waits for its turn can leave. When it leaves later, the work goes on.
func (w *solverWorld) inWorker(ctx context.Context, repeats bool, do func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	oneAtATime := !repeats
	for {
		if err := w.aWorker(ctx); err != nil {
			return err
		}
		release := func() {}
		if oneAtATime {
			select {
			case w.turn <- struct{}{}:
				release = func() { <-w.turn }
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		w.mu.Lock()
		worker, gone, there := w.worker, w.gone, w.serves
		w.mu.Unlock()
		if !there { // it has ended while others had their turn
			release()
			continue
		}
		done := make(chan error, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					done <- fmt.Errorf("panic: %v", r)
				}
			}()
			defer release()
			err := do()
			switch {
			case errors.Is(err, jshost.ErrGone):
				w.dies(worker)
			case !errors.Is(err, jshost.ErrUnavailable) && !errors.Is(err, jshost.ErrClosed):
				w.answers(worker)
			}
			done <- err
		}()
		var err error
		select {
		case err = <-done:
		case <-gone:
			err = errSolverGone
		case <-ctx.Done():
			return ctx.Err()
		}
		if !errors.Is(err, jshost.ErrGone) || !repeats {
			return err
		}
		repeats = false
	}
}

func (w *solverWorld) PreparePlayer(ctx context.Context, by string, raw []byte) ([]byte, error) {
	what := by + " " + string(raw)
	if err := w.inWorker(ctx, true, func() error { return w.note("prepare", what, "") }); err != nil {
		return nil, err
	}
	return []byte(what), nil
}

func (w *solverWorld) LoadPlayer(ctx context.Context, name string, compiled []byte) error {
	what := string(compiled)
	return w.inWorker(ctx, false, func() error {
		if err := w.note("load", what, ""); err != nil {
			return err
		}
		if strings.HasPrefix(what, "damaged") {
			return wire.NewError(wire.KindScript, "this is no player")
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if before, ok := w.names[name]; ok && before != what {
			return wire.NewError(wire.KindRequest, fmt.Sprintf("%q is the name of %q and of %q", name, before, what))
		}
		w.names[name] = what
		w.use(name)
		return nil
	})
}

// use puts a loaded player behind the others. The caller holds w.mu.
func (w *solverWorld) use(name string) {
	w.loaded = append(slices.DeleteFunc(w.loaded, func(l string) bool { return l == name }), name)
	w.loaded = w.loaded[max(0, len(w.loaded)-4):] // the worker has room for four
}

func (w *solverWorld) SolvePlayer(ctx context.Context, name string, sigs, ns []string) (wire.SolveOut, error) {
	out := wire.SolveOut{Sigs: map[string]string{}, Ns: map[string]string{}}
	_ = w.note("send", "", strings.Join(append(sigs, ns...), " "))
	err := w.inWorker(ctx, false, func() error {
		w.mu.Lock()
		what, loaded := w.names[name], slices.Contains(w.loaded, name)
		if loaded {
			w.use(name)
		}
		w.mu.Unlock()
		if !loaded {
			if err := w.note("miss", what, ""); err != nil {
				return err
			}
			return wire.NewError(wire.KindNotLoaded, "the player is not loaded")
		}
		for _, sig := range sigs {
			doing := "solve"
			if strings.ContainsRune(sig, 0) {
				doing = "probe"
			}
			answer, err := w.answer(name, solverNote{doing, what, sig}, solverTurned(sig))
			if err != nil {
				return err
			}
			out.Sigs[sig] = answer
		}
		for _, n := range ns {
			answer, err := w.answer(name, solverNote{"solve", what, n}, n+" by "+what)
			if err != nil {
				return err
			}
			out.Ns[n] = answer
		}
		return nil
	})
	_ = w.note("heard", "", strings.Join(append(sigs, ns...), " "))
	if err != nil {
		return wire.SolveOut{}, err
	}
	return out, nil
}

// answer is what a loaded player makes of a challenge. One that had to be stopped is
// not loaded any more.
func (w *solverWorld) answer(name string, n solverNote, right string) (string, error) {
	err := w.note(n.doing, n.what, n.challenge)
	var other solverAnswer
	if errors.As(err, &other) {
		return string(other), nil
	}
	var e *wire.Error
	if errors.As(err, &e) && (e.Kind == wire.KindTime || e.Kind == wire.KindMemory) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.loaded = slices.DeleteFunc(w.loaded, func(l string) bool { return l == name })
	}
	return right, err
}

// solverLog keeps the lines that are logged.
type solverLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *solverLog) add(level, msg string, args []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintln(append([]any{level, msg}, args...)...))
}

func (l *solverLog) Debug(msg string, args ...any) { l.add("DEBUG", msg, args) }
func (l *solverLog) Info(msg string, args ...any)  { l.add("INFO", msg, args) }
func (l *solverLog) Warn(msg string, args ...any)  { l.add("WARN", msg, args) }
func (l *solverLog) Error(msg string, args ...any) { l.add("ERROR", msg, args) }

// aboveDebug returns the lines that an operator sees.
func (l *solverLog) aboveDebug() []string {
	synctest.Wait()
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(l.lines), func(line string) bool { return strings.HasPrefix(line, "DEBUG") })
}

// The four, in the order in which they are asked.
var solverFour = []string{"port main#1", "port tv#1", "ejs main#1", "ejs tv#1"}

func TestTheOrder(t *testing.T) {
	ask := map[string]func(t *testing.T, w *solverWorld) (string, error){
		"n": func(t *testing.T, w *solverWorld) (string, error) { return w.n(t) },
		"a signature": func(t *testing.T, w *solverWorld) (string, error) {
			return w.solver.Sig(t.Context(), solverPlayerID, solverSigA)
		},
	}
	for challenge, ask := range ask {
		for _, failing := range []string{"prepare", "solve"} {
			runInSolverWorld(t, challenge+", every "+failing+" fails", func(t *testing.T, w *solverWorld) {
				w.failing(func(n solverNote) error {
					if n.doing == failing {
						return wire.NewError(wire.KindScript, "no "+n.what)
					}
					return nil
				})
				got, err := ask(t, w)
				if !errors.Is(err, ErrPlayerJSStale) {
					t.Errorf("got %q, %v, want ErrPlayerJSStale", got, err)
				}
				w.wantDid(t, "in the end", "prepare", solverFour...)
			})
		}
	}
	runInSolverWorld(t, "a signature with a learned pattern", func(t *testing.T, w *solverWorld) {
		w.knowsPattern(solverSigA)
		w.onlySolves()
		w.wantSig(t, "with a pattern", solverSigA)
		w.wantDid(t, "before the pattern", "prepare", solverFour[:2]...)
	})
	runInSolverWorld(t, "n knows no pattern", func(t *testing.T, w *solverWorld) {
		w.knowsPattern(solverN)
		w.onlySolves()
		w.wantStale(t, "with a pattern for signatures of its length")
	})
	// Where solves begin with ejs, it has its player at hand. Only then does it come
	// before the pattern, and preparing the other script never does.
	runInSolverWorld(t, "a signature of a player that begins with ejs", func(t *testing.T, w *solverWorld) {
		w.onlySolves("ejs main#1")
		w.wantN(t, "at first", "ejs main#1")
		w.knowsPattern(solverSigA)
		w.onlySolves()
		w.forget()
		w.wantSig(t, "with a pattern", solverSigA)
		w.wantDid(t, "before the pattern", "solve", "ejs main#1")
		w.wantDid(t, "before the pattern", "prepare")
	})
	runInSolverWorld(t, "a signature of a player that begins with the last one", func(t *testing.T, w *solverWorld) {
		w.onlySolves("ejs tv#1")
		w.wantN(t, "at first", "ejs tv#1")
		w.knowsPattern(solverSigA)
		w.onlySolves()
		w.log.lines = nil
		w.wantSig(t, "with a pattern", solverSigA)
		if lines := w.log.aboveDebug(); len(lines) > 0 {
			t.Errorf("the log says %q, although the signature is answered", lines)
		}
		if !w.solver.ChallengesSolvable(PlayerURLForID(solverPlayerID)) {
			t.Error("the player counts as one that nobody can solve, although the signature is answered")
		}
	})
	runInSolverWorld(t, "a signature whose player moves on meanwhile", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.knowsPattern(solverSigA)
		sent := false
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "send" && n.challenge == solverSigA && !sent:
				sent = true
				time.Sleep(5 * time.Second)
			case n.doing == "solve" && (n.what != "ejs main#1" || n.challenge == solverSigA):
				return wire.NewError(wire.KindScript, "no solutions from "+n.what)
			}
			return nil
		})
		done := solverGo(t, func() { w.wantSig(t, "with a pattern", solverSigA) })
		synctest.Wait()
		w.wantN(t, "from the others", "ejs main#1")
		<-done
		w.wantDid(t, "in the end", "prepare", solverFour[:3]...) // and not the last one, for the signature
	})
	// Without a folder, ejs has to prepare its player again when the worker has left.
	t.Run("a signature of a player that ejs has to prepare again", func(t *testing.T) {
		inSolverBubble(t, func(t *testing.T) {
			w := newSolverWorld("", &solverSpecs{})
			w.onlySolves("ejs main#1")
			w.wantN(t, "at first", "ejs main#1")
			w.knowsPattern(solverSigA)
			w.workerEnds()
			w.forget()
			w.wantSig(t, "with a new worker", solverSigA)
			w.wantDid(t, "with a new worker", "prepare")
		})
	})
	// With one, it only has to be loaded.
	runInSolverWorld(t, "a signature of a player that ejs has prepared before", func(t *testing.T, w *solverWorld) {
		w.onlySolves("ejs main#1")
		w.wantN(t, "at first", "ejs main#1")
		w.knowsPattern(solverSigA)
		w.workerEnds()
		w.forget()
		w.wantSig(t, "with a new worker", solverSigA)
		w.wantDid(t, "with a new worker", "solve", "ejs main#1")
	})
}

func TestTheFirstAnswerWins(t *testing.T) {
	for i, who := range solverFour {
		t.Run(who, func(t *testing.T) {
			inSolverWorld(t, func(t *testing.T, w *solverWorld) {
				w.onlySolves(who)
				w.wantN(t, "at first", who)
				w.wantDid(t, "at first", "prepare", solverFour[:i+1]...)
				w.wantDid(t, "at first", "solve", solverFour[:i+1]...)

				w.forget()
				w.wantN(t, "later", who)
				w.wantDid(t, "later", "solve", who)

				// Those before it are given up.
				w.onlySolves()
				w.forget()
				w.wantStale(t, "with a challenge that nobody can answer")
				w.wantDid(t, "with a challenge that nobody can answer", "solve", solverFour[i:]...)
			})
			inSolverWorld(t, func(t *testing.T, w *solverWorld) {
				w.onlySolves(who)
				w.wantN(t, "at first", who)

				// What it knows is in the folder: the file of the one that answers, and no
				// other.
				w.restart()
				w.forget()
				w.wantN(t, "after a new start", who)
				w.wantDid(t, "after a new start", "solve", who)
				w.wantDid(t, "after a new start", "load", who)
				w.wantDid(t, "after a new start", "prepare")
				for _, variant := range []string{VariantMain, VariantTV} {
					_, kept := w.solver.store.Get(solverPlayerID, variant)
					if want := strings.Contains(who, variant); kept != want {
						t.Errorf("the folder has the %s script: %v, want %v", variant, kept, want)
					}
				}

				// Those before it are still given up.
				w.onlySolves()
				w.forget()
				w.wantStale(t, "after a new start, with a challenge that nobody can answer")
				w.wantDid(t, "after a new start, with a challenge that nobody can answer", "solve", solverFour[i:]...)
			})
		})
	}
}

func TestWhatCountsAsASolverFailing(t *testing.T) {
	gone := fmt.Errorf("%w: exit code 2", jshost.ErrGone)
	for _, c := range []struct {
		name    string
		err     error
		refused bool // for ten minutes, and not only for this challenge
	}{
		{"the script fails", wire.NewError(wire.KindScript, "no solutions"), false},
		{"no answer", solverAnswer(""), false},
		{"an answer that ends in its challenge", solverAnswer("x" + solverN), false},
		{"it takes too long", wire.NewError(wire.KindTime, "solving did not finish"), true},
		{"it takes too much memory", wire.NewError(wire.KindMemory, "solving took too much memory"), true},
		{"the worker ends, twice in a row", gone, true},
		{"the worker never has the player", wire.NewError(wire.KindNotLoaded, "the player is not loaded"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			inSolverWorld(t, func(t *testing.T, w *solverWorld) {
				w.failing(func(n solverNote) error {
					if n.doing == "solve" && n.what == "port main#1" {
						return c.err
					}
					return nil
				})
				w.wantN(t, "with a port that fails on main", "port tv#1")
			})
			inSolverWorld(t, func(t *testing.T, w *solverWorld) {
				w.failing(func(n solverNote) error {
					if n.doing == "solve" {
						return c.err
					}
					return nil
				})
				w.wantStale(t, "at first")
				w.forget()
				time.Sleep(10*time.Minute - time.Second)
				w.wantStale(t, "within ten minutes")
				if asked := len(w.did("solve")) > 0; asked == c.refused {
					t.Errorf("within ten minutes a player was asked: %v, want %v", asked, !c.refused)
				}
				time.Sleep(time.Second)
				w.failing(nil)
				if got, err := w.n(t); err != nil {
					t.Errorf("after ten minutes: N = %q, %v, want an answer", got, err)
				}
				w.wantDid(t, "after ten minutes", "prepare")
			})
		})
	}
	runInSolverWorld(t, "no answer to a signature", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.what == "port main#1" && (n.doing == "solve" || n.doing == "probe") {
				return solverAnswer("")
			}
			return nil
		})
		w.wantSig(t, "with a port that fails on main", solverSigA)
		w.wantDid(t, "with a port that fails on main", "solve", "port main#1", "port tv#1")
	})
	runInSolverWorld(t, "the worker ends once", func(t *testing.T, w *solverWorld) {
		died := false
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && !died {
				died = true
				return gone
			}
			return nil
		})
		w.wantN(t, "with a worker that ends once", "port main#1")
	})
}

// One that fails on a challenge can still be the right one for all others.
func TestABadChallengeOnAGoodPlayer(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		const bad = "aBadChallenge_16"
		w.wantN(t, "at first", "port main#1")
		ejs := make(chan struct{})
		w.failing(func(n solverNote) error {
			if n.challenge == bad {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			if n.doing == "prepare" && n.what == "ejs main#1" {
				<-ejs
			}
			return nil
		})
		askBad := func() {
			if got, err := w.solver.N(t.Context(), solverPlayerID, bad); !errors.Is(err, ErrPlayerJSStale) {
				t.Errorf("the bad challenge gives %q, %v, want ErrPlayerJSStale", got, err)
			}
		}
		done := solverGo(t, askBad)
		w.wantDid(t, "with the bad challenge", "prepare", solverFour[:3]...)

		// ejs takes ten seconds and more. Nobody waits for that with a good challenge,
		// also when the worker has to begin anew.
		w.forget()
		start := time.Now()
		w.wantN(t, "while ejs prepares", "port main#1")
		w.workerEnds()
		w.wantN(t, "while ejs prepares, with a new worker", "port main#1")
		wantTook(t, "a good challenge while ejs prepares", start, 0)
		w.wantDid(t, "while ejs prepares", "load", "port main#1")

		close(ejs)
		<-done
		w.wantN(t, "after the bad challenge", "ejs main#1") // ejs has taken its place
		w.forget()
		askBad()
		w.wantDid(t, "with the bad challenge again", "solve", "ejs main#1", "ejs tv#1")
		w.wantDid(t, "with the bad challenge again", "prepare")
		w.wantN(t, "after the bad challenge again", "ejs main#1")
	})
}

// Without a folder, a player that is lost while ejs prepares it has to be prepared by the
// port again. That one is done later than ejs, and must not take its place.
func TestThePortDoesNotUndoWhatEjsDid(t *testing.T) {
	inSolverBubble(t, func(t *testing.T) {
		const odd = "anOddChallenge16"
		w := newSolverWorld("", &solverSpecs{})
		w.wantN(t, "at first", "port main#1")
		w.failing(func(n solverNote) error {
			switch {
			case n.challenge == odd && n.what != "ejs main#1" && n.doing == "solve":
				return wire.NewError(wire.KindScript, "no solutions")
			case n.doing == "prepare" && n.what == "ejs main#1":
				time.Sleep(10 * time.Second)
			case n.doing == "prepare":
				time.Sleep(2 * time.Second)
			}
			return nil
		})
		askOdd := func() {
			if got, err := w.solver.N(t.Context(), solverPlayerID, odd); err != nil || got != odd+" by ejs main#1" {
				t.Errorf("the odd challenge gives %q, %v, want the answer of ejs main#1", got, err)
			}
		}
		done := solverGo(t, askOdd)
		time.Sleep(11 * time.Second) // the port needs 2 for tv, and then it is ejs's turn
		w.workerEnds()
		w.wantN(t, "while ejs prepares", "ejs main#1")
		<-done
		askOdd()
		w.wantDid(t, "in the end", "prepare", "port main#1", "port tv#1", "ejs main#1", "port main#1")
	})
}

// ejs has taken the port's place on main when it is refused. Then main is left alone.
func TestEjsIsRefusedInThePortsPlace(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.onlySolves()
		w.wantStale(t, "with players that do not solve")
		w.failing(func(n solverNote) error {
			switch {
			case n.doing != "solve":
				return nil
			case n.what == "ejs main#1":
				return wire.NewError(wire.KindTime, "solving did not finish")
			}
			return wire.NewError(wire.KindScript, "no solutions")
		})
		w.wantStale(t, "with one that hangs")
		w.failing(nil)
		w.forget()
		w.wantN(t, "with players that do solve", "ejs tv#1")
		w.wantDid(t, "with players that do solve", "solve", "ejs tv#1")
		w.wantNoFile(t, "with players that do solve", VariantMain) // the player stays with tv
	})
}

func TestAPlayerNobodySolves(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				return wire.NewError(wire.KindScript, "cannot prepare "+n.what)
			}
			return nil
		})
		for range 2 {
			_, err := w.n(t)
			if !errors.Is(err, ErrPlayerJSStale) {
				t.Fatalf("N = %v, want ErrPlayerJSStale", err)
			}
			for _, said := range []string{"cannot prepare port main#1", "cannot prepare ejs tv#1"} {
				if !strings.Contains(err.Error(), said) {
					t.Errorf("the error reads %q, want what the first and the last one said: %q", err, said)
				}
			}
		}
		time.Sleep(10*time.Minute - time.Second)
		w.wantStale(t, "within ten minutes")
		w.wantDid(t, "within ten minutes", "prepare", solverFour...)
		time.Sleep(time.Second)
		w.wantStale(t, "after ten minutes")
		w.wantDid(t, "after ten minutes", "prepare", append(slices.Clone(solverFour), solverFour...)...)
		w.wantDid(t, "with scripts just fetched", "recheck")
	})
}

func TestAFailureAsksWhetherTheScriptHasChanged(t *testing.T) {
	runInSolverWorld(t, "it has not", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.onlySolves()
		w.wantStale(t, "an hour later")
		w.wantStale(t, "again")
		w.wantDid(t, "an hour later", "recheck", "main") // tv was fetched just now
		time.Sleep(10*time.Minute - time.Second)
		w.wantStale(t, "within ten minutes")
		w.wantDid(t, "within ten minutes", "recheck", "main")
		time.Sleep(time.Second)
		w.wantStale(t, "after ten minutes")
		w.wantDid(t, "after ten minutes", "recheck", "main", "main", "tv")
	})
	runInSolverWorld(t, "it has", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.onlySolves("port main#2")
		w.forget()
		w.wantN(t, "with a new script", "port main#2")
		w.wantDid(t, "with a new script", "recheck", "main")
		w.wantDid(t, "with a new script", "prepare", "port main#2")
		w.wantDid(t, "with a new script", "solve", "port main#1", "port main#2")
		w.restart()
		w.wantN(t, "after a new start", "port main#2")
		w.wantDid(t, "after a new start", "prepare", "port main#2")
	})
	runInSolverWorld(t, "YouTube goes back to the one before", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		for _, number := range []int{2, 1} {
			time.Sleep(time.Hour)
			w.youTubeHas(VariantMain, number)
			w.onlySolves(fmt.Sprintf("port main#%d", number))
			w.wantN(t, "with another script", fmt.Sprintf("port main#%d", number))
		}
		w.workerEnds()
		w.forget()
		w.wantN(t, "with a new worker", "port main#1")
		w.wantDid(t, "with a new worker", "prepare")
	})
	runInSolverWorld(t, "YouTube's servers do not agree", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(24 * time.Hour)
		w.youTubeChanges(VariantMain)
		w.failing(func(n solverNote) error {
			if n.doing == "fetch" {
				w.youTubeHas(VariantMain, 1) // is what this one says
			}
			return nil
		})
		w.wantN(t, "a day later", "port main#1")
		w.wantDid(t, "a day later", "prepare", "port main#1", "port main#1")
		w.workerEnds()
		w.wantN(t, "with a new worker", "port main#1")
		w.wantDid(t, "with a new worker", "prepare", "port main#1", "port main#1")
	})
	runInSolverWorld(t, "the old file cannot be removed", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		old := w.file(t, VariantMain)
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" || n.doing == "solve" {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.wantStale(t, "with a new script")
		w.solver.store.Put(solverPlayerID, VariantMain, old)
		w.failing(nil)
		time.Sleep(10 * time.Minute)
		w.wantN(t, "after ten minutes", "port main#2")
	})
	runInSolverWorld(t, "many ask at once", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.onlySolves("port main#2")
		w.forget()
		w.burst(t, 8, "port main#2")
		w.wantDid(t, "with 8 callers", "recheck", "main")
		w.wantDid(t, "with 8 callers", "prepare", "port main#2")
	})
	runInSolverWorld(t, "the port gets the new one, also where ejs had to do the old one", func(t *testing.T, w *solverWorld) {
		w.onlySolves("ejs main#1")
		w.wantN(t, "at first", "ejs main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.onlySolves("port main#2")
		w.forget()
		w.wantN(t, "with a new script", "port main#2")
		w.wantDid(t, "with a new script", "prepare", "port main#2")
		w.forget()
		w.wantN(t, "later", "port main#2")
		w.wantDid(t, "later", "solve", "port main#2")
	})
	runInSolverWorld(t, "the port gets the new main one, also where solves begin with tv", func(t *testing.T, w *solverWorld) {
		const odd = "anOddChallenge16"
		w.onlySolves("port tv#1")
		w.wantN(t, "at first", "port tv#1")
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && n.challenge == odd && n.what != "port main#2" {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		if _, err := w.solver.N(t.Context(), solverPlayerID, odd); !errors.Is(err, ErrPlayerJSStale) {
			t.Errorf("the odd challenge gives %v, want ErrPlayerJSStale", err)
		}
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.forget()
		if got, err := w.solver.N(t.Context(), solverPlayerID, odd); err != nil || got != odd+" by port main#2" {
			t.Errorf("the odd challenge gives %q, %v, want the answer of port main#2", got, err)
		}
		w.wantDid(t, "with a new script", "prepare", "port main#2")
	})
	runInSolverWorld(t, "a refusal ends with the script", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.failing(func(n solverNote) error {
			if n.what == "port main#1" {
				return wire.NewError(wire.KindTime, "solving did not finish")
			}
			return nil
		})
		w.wantN(t, "with a new script", "port main#2")
	})
	runInSolverWorld(t, "nobody can solve the new one", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" || n.doing == "solve" {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.wantStale(t, "with a new script")
		w.failing(nil)
		w.restart()
		w.wantN(t, "after a new start", "port main#2") // and not what is left of the old one
	})
	runInSolverWorld(t, "YouTube cannot be reached", func(t *testing.T, w *solverWorld) {
		w.onlySolves()
		w.wantStale(t, "at first")
		time.Sleep(time.Hour)
		w.failing(func(n solverNote) error {
			switch n.doing {
			case "recheck":
				return fmt.Errorf("%w: connection reset", ErrPlayerJSFetch)
			case "solve":
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.forget()
		w.wantStale(t, "an hour later")
		time.Sleep(10*time.Minute - time.Second)
		w.wantStale(t, "within ten minutes")
		w.wantDid(t, "within ten minutes", "recheck", "main") // for the whole player, not for each script
		w.wantDid(t, "within ten minutes", "prepare")
		time.Sleep(time.Second)
		w.wantStale(t, "after ten minutes")
		w.wantDid(t, "after ten minutes", "recheck", "main", "main")
	})
}

// YouTube changes a script while something is still made of the old one.
func TestNothingOfAnOldScriptIsUsed(t *testing.T) {
	runInSolverWorld(t, "a preparation", func(t *testing.T, w *solverWorld) {
		ejs := make(chan struct{})
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "solve" && strings.HasSuffix(n.what, "#1"):
				return wire.NewError(wire.KindScript, "no solutions")
			case n.what == "ejs main#1":
				<-ejs // a long queue, on a small board
			}
			return nil
		})
		waiting := solverGo(t, func() { w.wantN(t, "from the one that waits for ejs", "port main#2") })
		synctest.Wait()
		time.Sleep(11 * time.Minute)
		w.youTubeChanges(VariantMain)
		w.wantN(t, "with a new script", "port main#2")
		close(ejs)
		<-waiting
		w.wantN(t, "later", "port main#2")
		w.workerEnds()
		w.wantN(t, "with a new worker", "port main#2")
		w.wantDid(t, "in the end", "prepare", "port main#1", "port tv#1", "ejs main#1", "port main#2")
		w.restart()
		w.wantN(t, "after a new start", "port main#2")
	})
	runInSolverWorld(t, "a preparation, and the port cannot do the new one either", func(t *testing.T, w *solverWorld) {
		ejs := make(chan struct{})
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "solve" && n.what != "ejs main#2":
				return wire.NewError(wire.KindScript, "no solutions")
			case n.what == "ejs main#1":
				<-ejs
			}
			return nil
		})
		waiting := solverGo(t, func() { w.wantN(t, "from the one that waits for ejs", "ejs main#2") })
		synctest.Wait()
		time.Sleep(11 * time.Minute)
		w.youTubeChanges(VariantMain)
		other := solverGo(t, func() { w.wantN(t, "with a new script", "ejs main#2") })
		synctest.Wait()
		close(ejs)
		<-waiting
		<-other
		w.wantDid(t, "in the end", "prepare", "port main#1", "port tv#1", "ejs main#1", "port main#2", "ejs main#2")
	})
	runInSolverWorld(t, "a file that is being loaded", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(25 * time.Hour)
		w.youTubeChanges(VariantMain)
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "recheck":
				time.Sleep(10 * time.Second)
			case n.doing == "load" && n.what == "port main#1":
				time.Sleep(20 * time.Second)
			}
			return nil
		})
		w.wantN(t, "a day later", "port main#1") // and YouTube is asked
		w.workerEnds()
		w.wantN(t, "while the old one is loaded", "port main#2")
		w.wantN(t, "later", "port main#2")
	})
}

// The player files fetch the main script for others, too. So they can be the first to see
// a new one.
func TestTheFilesSeeANewScript(t *testing.T) {
	runInSolverWorld(t, "and the solver uses the old one", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.forget()
		w.wantN(t, "with a new script", "port main#2")
		w.wantDid(t, "with a new script", "recheck")
		w.wantDid(t, "with a new script", "prepare", "port main#2")
		w.wantDid(t, "with a new script", "solve", "port main#2")
		w.restart()
		w.wantN(t, "after a new start", "port main#2")
		w.wantDid(t, "after a new start", "prepare", "port main#2")
	})
	runInSolverWorld(t, "after a new start, and it is the one that the solver has", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(25 * time.Hour)
		w.restart()
		w.forget()
		w.somebodyFetches()
		w.wantN(t, "after a new start", "port main#1")
		w.wantDid(t, "after a new start", "recheck") // YouTube has just said that it is the current one
		w.wantDid(t, "after a new start", "prepare")
	})
	runInSolverWorld(t, "after a new start, and the solver uses the old one", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.restart()
		w.wantN(t, "after a new start", "port main#1")
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.wantN(t, "with a new script", "port main#2")
	})
	runInSolverWorld(t, "after a new start, and the folder has an old one", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.restart()
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.forget()
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				return wire.NewError(wire.KindScript, "no such player")
			}
			return nil
		})
		w.wantStale(t, "with a new script that nobody can prepare")
		w.wantDid(t, "with a new script that nobody can prepare", "load")
		w.wantNoFile(t, "with a new script that nobody can prepare", VariantMain)
		time.Sleep(10 * time.Minute)
		w.failing(nil)
		w.wantN(t, "ten minutes later", "port main#2")
		w.wantDid(t, "in the end", "recheck")
	})
	runInSolverWorld(t, "after a new start, and the solver has not seen the player yet", func(t *testing.T, w *solverWorld) {
		w.somebodyFetches()
		w.wantN(t, "at first", "port main#1")
		w.wantDid(t, "at first", "prepare", "port main#1")
	})
	runInSolverWorld(t, "while the old one is being prepared", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				time.Sleep(time.Second)
			}
			return nil
		})
		done := solverGo(t, func() { w.wantN(t, "from the one that waits", "port main#2") })
		time.Sleep(500 * time.Millisecond)
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		<-done
		w.wantDid(t, "in the end", "prepare", "port main#1", "port main#2")
		w.wantDid(t, "in the end", "load", "port main#2")
	})
	runInSolverWorld(t, "while the solver fetches the old one", func(t *testing.T, w *solverWorld) {
		overtaken := false
		w.failing(func(n solverNote) error {
			if n.doing == "arrive" && !overtaken {
				overtaken = true
				w.youTubeChanges(VariantMain)
				w.somebodyFetches()
			}
			return nil
		})
		w.wantN(t, "at first", "port main#2")
	})
	// A preparation can join a fetch that was under way when the script changed.
	for late, who := range map[int]string{1: "port main#2", 2: "port main#1"} {
		runInSolverWorld(t, fmt.Sprintf("and the solver gets the old one, %d times", late), func(t *testing.T, w *solverWorld) {
			w.wantN(t, "at first", "port main#1")
			w.youTubeChanges(VariantMain)
			w.somebodyFetches()
			w.forget()
			w.late = late
			for range 2 {
				w.wantN(t, "with a new script", who) // what comes twice is taken as it is
			}
			w.wantDid(t, "with a new script", "fetch", "main", "main")
			w.wantDid(t, "with a new script", "prepare", who)
			w.restart()
			w.wantN(t, "after a new start", who)
		})
	}
	runInSolverWorld(t, "and the solver gets the old one, and then there is one more", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.late = 1
		overtaken := false
		w.failing(func(n solverNote) error {
			if n.doing == "arrive" && !overtaken {
				overtaken = true
				w.youTubeHas(VariantMain, 3)
				w.somebodyFetches()
			}
			return nil
		})
		w.wantN(t, "with a new script", "port main#3")
	})
	// Nobody tells of a new tv script, so the first one that comes counts.
	t.Run("but not the tv script", func(t *testing.T) {
		inSolverBubble(t, func(t *testing.T) {
			w := newSolverWorld("", &solverSpecs{})
			w.onlySolves("port tv#1", "port tv#2")
			w.wantN(t, "at first", "port tv#1")
			w.youTubeChanges(VariantTV)
			w.workerEnds()
			w.forget()
			w.wantN(t, "with a new worker", "port tv#2")
			w.wantDid(t, "with a new worker", "fetch", "tv")
		})
	})
	runInSolverWorld(t, "while YouTube is asked about the old one", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(24 * time.Hour)
		w.failing(func(n solverNote) error {
			if n.doing == "recheck" {
				time.Sleep(time.Minute)
			}
			return nil
		})
		w.wantN(t, "a day later", "port main#1") // and YouTube is asked
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.wantN(t, "with a new script", "port main#2")
		time.Sleep(2 * time.Minute)
		w.wantN(t, "after the answer", "port main#2")
		w.wantDid(t, "in the end", "recheck", "main")
		w.wantDid(t, "in the end", "prepare", "port main#1", "port main#2")
	})
	runInSolverWorld(t, "and another server still has the old one", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		confirmed := w.file(t, VariantMain).Checked
		time.Sleep(24 * time.Hour)
		w.failing(func(n solverNote) error {
			if n.doing == "recheck" {
				time.Sleep(time.Minute)
			}
			return nil
		})
		w.wantN(t, "a day later", "port main#1") // and this server is asked
		w.youTubeHas(VariantMain, 2)
		w.somebodyFetches()
		w.youTubeHas(VariantMain, 1)
		time.Sleep(2 * time.Minute)
		if got := w.file(t, VariantMain).Checked; !got.Equal(confirmed) {
			t.Errorf("the old file counts as confirmed at %v, want %v as before", got, confirmed)
		}
	})
	runInSolverWorld(t, "and another server's word about the old one comes late", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(24 * time.Hour)
		w.failing(func(n solverNote) error {
			if n.doing == "recheck" {
				time.Sleep(3 * time.Minute)
				w.youTubeHas(VariantMain, 1) // is what this server says
			}
			return nil
		})
		w.wantN(t, "a day later", "port main#1") // and it is asked
		w.youTubeHas(VariantMain, 2)
		w.somebodyFetches()
		w.wantN(t, "with a new script", "port main#2")
		time.Sleep(150 * time.Second)
		w.linkRefused()
		time.Sleep(31 * time.Second)
		w.youTubeHas(VariantMain, 2)
		w.failing(nil)
		w.forget()
		w.wantN(t, "after a refused link", "port main#2")
		w.wantDid(t, "after a refused link", "recheck", "main") // it was not about the new one
	})
	runInSolverWorld(t, "in the solver's own fetch", func(t *testing.T, w *solverWorld) {
		const odd = "anOddChallenge16"
		w.wantN(t, "at first", "port main#1")
		w.failing(func(n solverNote) error {
			if n.challenge == odd && strings.HasPrefix(n.what, "port") {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.youTubeChanges(VariantMain)
		if got, err := w.solver.N(t.Context(), solverPlayerID, odd); err != nil || got != odd+" by ejs main#2" {
			t.Errorf("the odd challenge gives %q, %v, want the answer of ejs main#2", got, err)
		}
		w.wantN(t, "later", "ejs main#2")
		w.wantDid(t, "in the end", "prepare", "port main#1", "port tv#1", "ejs main#2")
	})
	runInSolverWorld(t, "that ends a refusal", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && strings.HasSuffix(n.what, "main#1") {
				return wire.NewError(wire.KindScript, "no such player")
			}
			return nil
		})
		w.wantN(t, "at first", "port tv#1")
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.wantN(t, "with a new script", "port main#2")
	})
}

// Both scripts give the same answers, so one does not change alone. But the files only see
// the main one.
func TestANewMainScriptPutsTheTvScriptInDoubt(t *testing.T) {
	// inTv makes a player that stays with its tv script.
	inTv := func(t *testing.T, w *solverWorld) {
		t.Helper()
		w.onlySolves("port tv#1", "port tv#2")
		w.wantN(t, "at first", "port tv#1")
		time.Sleep(time.Hour)
		w.forget()
	}
	runInSolverWorld(t, "it has changed, too", func(t *testing.T, w *solverWorld) {
		inTv(t, w)
		w.youTubeChanges(VariantMain)
		w.youTubeChanges(VariantTV)
		w.somebodyFetches()
		w.wantN(t, "with two new scripts", "port tv#2")
		w.wantDid(t, "with two new scripts", "recheck", "tv")
		w.wantDid(t, "with two new scripts", "prepare", "port main#2", "port tv#2")
		w.wantDid(t, "with two new scripts", "solve", "port main#2", "port tv#2")
	})
	runInSolverWorld(t, "it has not", func(t *testing.T, w *solverWorld) {
		inTv(t, w)
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		for range 2 {
			w.wantN(t, "with a new main script", "port tv#1")
		}
		w.wantDid(t, "with a new main script", "recheck", "tv")
		w.wantDid(t, "with a new main script", "prepare", "port main#2")
	})
	runInSolverWorld(t, "the main one is the same", func(t *testing.T, w *solverWorld) {
		inTv(t, w)
		w.solver.ScriptChanged(solverPlayerID, w.script(solverPlayerID, VariantMain).SHA256)
		w.wantN(t, "with the same main script", "port tv#1")
		w.wantDid(t, "with the same main script", "recheck")
		w.wantDid(t, "with the same main script", "prepare")
	})
	// After a new start nobody knows whether the main one has changed. That is no reason to
	// try again what has failed on it.
	for _, solvesFirst := range []bool{false, true} {
		runInSolverWorld(t, fmt.Sprintf("after a new start, a solve comes first: %v", solvesFirst), func(t *testing.T, w *solverWorld) {
			inTv(t, w)
			w.restart()
			if solvesFirst {
				w.wantN(t, "after a new start", "port tv#1")
			}
			w.somebodyFetches()
			w.wantN(t, "after the files have a main script", "port tv#1")
			w.wantDid(t, "after a new start", "recheck", "tv")
			time.Sleep(time.Hour)
			w.wantDid(t, "after a new start", "prepare") // nor is ejs asked for a second opinion
		})
	}
	runInSolverWorld(t, "it was confirmed a moment ago", func(t *testing.T, w *solverWorld) {
		w.onlySolves("port tv#1")
		w.wantN(t, "at first", "port tv#1")
		time.Sleep(59 * time.Second)
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.wantN(t, "with a new main script", "port tv#1")
		w.wantDid(t, "with a new main script", "recheck")
	})
	t.Run("a pattern learned from it is not kept", func(t *testing.T) {
		inPatternWorld(t, func(t *testing.T, w *solverWorld) {
			inTv(t, w)
			w.failing(func(n solverNote) error {
				if n.doing == "probe" {
					w.youTubeChanges(VariantMain)
					w.somebodyFetches()
				}
				return nil
			})
			w.wantSig(t, "from the tv script", solverSigA)
			w.wantPattern(t, "of the tv script", solverSigB, false)
		})
	})
}

func TestNoWorker(t *testing.T) {
	runInSolverWorld(t, "n", func(t *testing.T, w *solverWorld) {
		w.outageBegins()
		start := time.Now()
		_, err := w.n(t)
		wantTook(t, "waiting for a worker", start, time.Minute)
		if !errors.Is(err, ErrSidecarUnavailable) || !errors.Is(err, jshost.ErrUnavailable) || !strings.Contains(err.Error(), "exit code 3") {
			t.Errorf("N = %v, want ErrSidecarUnavailable and what the host said", err)
		}
		w.outageEnds()
		w.wantN(t, "with a worker again", "port main#1") // so nobody is refused
		if !w.solver.ChallengesSolvable(PlayerURLForID(solverPlayerID)) {
			t.Error("the player counts as one that nobody can solve")
		}
	})
	runInSolverWorld(t, "a signature with a learned pattern", func(t *testing.T, w *solverWorld) {
		w.knowsPattern(solverSigA)
		w.outageBegins()
		start := time.Now()
		w.wantSig(t, "without a worker", solverSigA)
		wantTook(t, "an answer that is at hand", start, 0)
		w.wantDid(t, "without a worker", "fetch")
		if _, err := w.solver.Sig(t.Context(), solverPlayerID, solverSigA+"x"); !errors.Is(err, ErrSidecarUnavailable) {
			t.Errorf("a signature without a pattern gives %v, want ErrSidecarUnavailable", err)
		}
	})
	runInSolverWorld(t, "a signature that finds out too late", func(t *testing.T, w *solverWorld) {
		w.knowsPattern(solverSigA)
		w.failing(func(n solverNote) error { return errSolverNoWorker })
		w.wantSig(t, "without a worker", solverSigA)
	})
	runInSolverWorld(t, "a signature when it begins, whose player is being prepared", func(t *testing.T, w *solverWorld) {
		w.knowsPattern(solverSigA)
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				time.Sleep(10 * time.Second)
			}
			return nil
		})
		start := time.Now()
		outage := solverGo(t, func() { time.Sleep(3 * time.Second); w.outageBegins() })
		w.wantSig(t, "in an outage that has just begun", solverSigA)
		wantTook(t, "an answer that is at hand", start, 3*time.Second)
		<-outage
		w.outageEnds()
	})
	runInSolverWorld(t, "a signature when it begins, whose player is there", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.knowsPattern(solverSigA)
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && n.challenge == solverN {
				time.Sleep(10 * time.Second)
			}
			return nil
		})
		others := solverGo(t, func() { _, _ = w.n(t) }) // so the signature has to wait for its turn
		synctest.Wait()
		start := time.Now()
		outage := solverGo(t, func() { time.Sleep(3 * time.Second); w.outageBegins() })
		w.wantSig(t, "in an outage that has just begun", solverSigA)
		wantTook(t, "an answer that is at hand", start, 3*time.Second)
		<-outage
		w.outageEnds()
		<-others
	})
	runInSolverWorld(t, "Moombox closes", func(t *testing.T, w *solverWorld) {
		w.knowsPattern(solverSigA)
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				return jshost.ErrClosed
			}
			return nil
		})
		if _, err := w.n(t); err != jshost.ErrClosed {
			t.Errorf("N = %v, want ErrClosed as it is", err)
		}
		if _, err := w.solver.Sig(t.Context(), solverPlayerID, solverSigA); err != jshost.ErrClosed {
			t.Errorf("Sig = %v, want ErrClosed as it is", err)
		}
	})
}

// A caller that renews a refused link needs its time for the new address. So one that has
// less than a minute when it meets an outage does not wait for its end.
func TestAHurriedCaller(t *testing.T) {
	nWithin := func(t *testing.T, w *solverWorld, limit time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		_, err := w.solver.N(ctx, solverPlayerID, solverN)
		return err
	}
	wantNoWorker := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrSidecarUnavailable) || !errors.Is(err, jshost.ErrUnavailable) {
			t.Errorf("a caller without time gets %v, want ErrSidecarUnavailable", err)
		}
	}
	slowly := func(n solverNote) error {
		if n.doing == "prepare" {
			time.Sleep(40 * time.Second)
		}
		return nil
	}
	runInSolverWorld(t, "without a worker", func(t *testing.T, w *solverWorld) {
		w.outageBegins()
		start := time.Now()
		wantNoWorker(t, nWithin(t, w, 45*time.Second))
		wantTook(t, "giving up", start, 0)
		// It has begun the preparation all the same, and that asks the host. Otherwise
		// nobody would, and the outage would last for ever.
		w.outageEnds()
		w.wantDid(t, "with a worker again", "prepare", "port main#1")
		w.wantN(t, "with a worker again", "port main#1")
		w.wantDid(t, "with a worker again", "prepare", "port main#1")
	})
	runInSolverWorld(t, "without a worker, behind a caller with time", func(t *testing.T, w *solverWorld) {
		w.outageBegins()
		patient := solverGo(t, func() { w.wantN(t, "with time", "port main#1") })
		synctest.Wait()
		start := time.Now()
		wantNoWorker(t, nWithin(t, w, 45*time.Second))
		wantTook(t, "giving up", start, 0)
		time.Sleep(30 * time.Second)
		w.outageEnds()
		<-patient
		w.wantDid(t, "in the end", "prepare", "port main#1")
	})
	runInSolverWorld(t, "it has too little time left when the outage begins", func(t *testing.T, w *solverWorld) {
		w.failing(slowly)
		start := time.Now()
		outage := solverGo(t, func() { time.Sleep(30 * time.Second); w.outageBegins() })
		wantNoWorker(t, nWithin(t, w, 70*time.Second))
		wantTook(t, "giving up", start, 30*time.Second)
		<-outage
		w.outageEnds()
	})
	runInSolverWorld(t, "it has time when it meets the outage, and less later", func(t *testing.T, w *solverWorld) {
		w.outageBegins()
		outage := solverGo(t, func() { time.Sleep(50 * time.Second); w.outageEnds() })
		if err := nWithin(t, w, 70*time.Second); err != nil {
			t.Errorf("a caller with 70 s gets %v, want the answer after 50 s", err)
		}
		<-outage
	})
	runInSolverWorld(t, "with a worker", func(t *testing.T, w *solverWorld) {
		w.failing(slowly)
		if err := nWithin(t, w, 45*time.Second); err != nil {
			t.Errorf("a caller with 45 s gets %v, want the answer after 40 s", err)
		}
	})
}

func TestAPlayerThatCannotBeFetched(t *testing.T) {
	notThere := fmt.Errorf("%w: %w", ErrPlayerJSFetch, playerFetchStatus(404))
	unfetched := func(err error, variants ...string) func(n solverNote) error {
		return func(n solverNote) error {
			if n.doing == "fetch" && slices.Contains(variants, n.what) {
				return err
			}
			return nil
		}
	}
	runInSolverWorld(t, "neither script is there", func(t *testing.T, w *solverWorld) {
		w.failing(unfetched(notThere, VariantMain, VariantTV))
		for _, when := range []time.Duration{0, 10*time.Minute - time.Second} {
			time.Sleep(when)
			if _, err := w.n(t); !errors.Is(err, ErrPlayerJSFetch) || errors.Is(err, ErrPlayerJSStale) {
				t.Errorf("N = %v, want ErrPlayerJSFetch", err)
			}
			w.wantDid(t, "within ten minutes", "fetch", "main", "tv")
		}
		time.Sleep(time.Second)
		w.failing(nil)
		w.wantN(t, "after ten minutes", "port main#1")
	})
	runInSolverWorld(t, "main is not there", func(t *testing.T, w *solverWorld) {
		w.failing(unfetched(notThere, VariantMain))
		w.wantN(t, "without main", "port tv#1")
	})
	runInSolverWorld(t, "main is not there, and nobody solves tv", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "solve" {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return unfetched(notThere, VariantMain)(n)
		})
		w.wantStale(t, "without main")
		w.wantDid(t, "without main", "fetch", "main", "tv", "tv") // ejs asks for main no second time
	})
	runInSolverWorld(t, "a signature with a learned pattern needs none", func(t *testing.T, w *solverWorld) {
		w.knowsPattern(solverSigA)
		w.failing(unfetched(fmt.Errorf("%w: connection reset", ErrPlayerJSFetch), VariantMain, VariantTV))
		w.wantSig(t, "without YouTube", solverSigA)
	})
	runInSolverWorld(t, "the connection breaks", func(t *testing.T, w *solverWorld) {
		w.failing(unfetched(fmt.Errorf("%w: connection reset", ErrPlayerJSFetch), VariantMain))
		if _, err := w.n(t); !errors.Is(err, ErrPlayerJSFetch) {
			t.Errorf("N = %v, want ErrPlayerJSFetch", err)
		}
		w.wantDid(t, "after a broken connection", "fetch", "main") // tv would fail alike
		w.failing(nil)
		w.wantN(t, "again at once", "port main#1")
	})
}

func TestTheCallersOwnDeadline(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				time.Sleep(5 * time.Second)
			}
			return nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		start := time.Now()
		if _, err := w.solver.N(ctx, solverPlayerID, solverN); err != context.DeadlineExceeded {
			t.Errorf("N = %v, want the context's error and nothing else", err)
		}
		wantTook(t, "a caller with 2 s", start, 2*time.Second)
		w.wantN(t, "the next call", "port main#1")
		wantTook(t, "the next call", start, 5*time.Second)
		w.wantDid(t, "in the end", "prepare", "port main#1")

		// Nor does a call begin anything when its time is over already.
		w.forget()
		if _, err := w.solver.N(ctx, "efab5678", solverN); err != context.DeadlineExceeded {
			t.Errorf("N without any time = %v, want the context's error", err)
		}
		w.wantDid(t, "without any time", "fetch")
	})
	// Whatever else goes wrong at that moment.
	runInSolverWorld(t, "in the middle of a solve", func(t *testing.T, w *solverWorld) {
		ctx, cancel := context.WithCancel(t.Context())
		w.failing(func(n solverNote) error {
			if n.doing != "solve" {
				return nil
			}
			cancel()
			return wire.NewError(wire.KindTime, "solving did not finish")
		})
		if _, err := w.solver.N(ctx, solverPlayerID, solverN); err != context.Canceled {
			t.Errorf("N = %v, want the context's error and nothing else", err)
		}
		w.wantDid(t, "for a caller that has gone", "fetch", "main") // and not tv as well
		w.failing(nil)
		w.wantN(t, "the next call", "port main#1")
	})
}

// Others set limits, too: the HTTP client, the host. They end with the same errors as the
// caller's time, and whoever looks for these means the caller's.
func TestSomebodyElsesDeadline(t *testing.T) {
	for _, c := range []struct {
		doing string
		err   error
		want  []error
	}{
		{"fetch", ErrPlayerJSFetch, []error{ErrPlayerJSFetch}},
		{"prepare", errors.New("no answer from the worker"), []error{ErrPlayerJSStale}},
		{"prepare", jshost.ErrUnavailable, []error{ErrSidecarUnavailable, jshost.ErrUnavailable}},
		{"solve", errors.New("no answer from the worker"), []error{ErrPlayerJSStale}},
	} {
		for _, limit := range []error{context.DeadlineExceeded, context.Canceled} {
			runInSolverWorld(t, fmt.Sprintf("%s: %v: %v", c.doing, c.err, limit), func(t *testing.T, w *solverWorld) {
				var reported error
				w.solver.OnResult(func(_ string, err error) { reported = err })
				w.failing(func(n solverNote) error {
					if n.doing == c.doing || n.doing == "probe" && c.doing == "solve" {
						return fmt.Errorf("%w: %w", c.err, limit)
					}
					return nil
				})
				_, nErr := w.n(t)
				_, sigErr := w.solver.Sig(t.Context(), solverPlayerID, solverSigA)
				checkErr := w.solver.Check(t.Context(), PlayerURLForID(solverPlayerID))
				for what, err := range map[string]error{"N": nErr, "Sig": sigErr, "Check": checkErr, "OnResult": reported} {
					if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
						t.Errorf("%s gives %v, which passes for the end of the caller's time", what, err)
					}
					for _, want := range c.want {
						if !errors.Is(err, want) {
							t.Errorf("%s gives %v, want %v", what, err, want)
						}
					}
					if !strings.Contains(fmt.Sprint(err), limit.Error()) {
						t.Errorf("%s gives %v, which does not say what happened", what, err)
					}
				}
			})
		}
	}
}

func TestABurst(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.burst(t, 8, "port main#1")
		w.wantDid(t, "8 first solves at once", "prepare", "port main#1")
		w.wantDid(t, "8 first solves at once", "load", "port main#1")
		w.restart()
		w.forget()
		w.burst(t, 8, "port main#1")
		w.wantDid(t, "8 solves after a new start", "prepare")
		w.wantDid(t, "8 solves after a new start", "load", "port main#1")
	})
}

// One caller is slow. Until its request comes to the worker, others have found out that
// main does not work, and the player's solves begin with tv.
func TestAStragglerGoesWhereThePlayerIs(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		const slow = "aSlowChallenge16"
		sent := false
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "send" && n.challenge == slow && !sent:
				sent = true
				time.Sleep(5 * time.Second)
				w.workerEnds()
			case n.doing == "solve" && n.what == "port main#1":
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		straggler := solverGo(t, func() {
			if got, err := w.solver.N(t.Context(), solverPlayerID, slow); err != nil || got != slow+" by port tv#1" {
				t.Errorf("the slow one: N = %q, %v, want the answer of port tv#1", got, err)
			}
		})
		w.wantN(t, "the quick one", "port tv#1")
		<-straggler
		w.wantDid(t, "in the end", "prepare", "port main#1", "port tv#1")
		w.wantNoFile(t, "in the end", VariantMain) // which would be the one that failed
	})
}

// One caller hears late that the worker does not have the player any more. Another one has
// had it loaded again since.
func TestOldNews(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		const late = "aLateChallenge16"
		w.wantN(t, "at first", "port main#1")
		w.workerEnds()
		w.forget()
		heard := false
		w.failing(func(n solverNote) error {
			if n.doing == "heard" && n.challenge == late && !heard {
				heard = true
				time.Sleep(5 * time.Second)
			}
			return nil
		})
		done := solverGo(t, func() {
			if got, err := w.solver.N(t.Context(), solverPlayerID, late); err != nil || got != late+" by port main#1" {
				t.Errorf("the one who hears late: N = %q, %v, want the answer of port main#1", got, err)
			}
		})
		synctest.Wait()
		w.wantN(t, "the other one", "port main#1")
		<-done
		w.wantDid(t, "in the end", "load", "port main#1")
	})
}

// The player takes 20 seconds of the one who asks first. The others do not each spend as
// many on it, although it has to be loaded again for them.
func TestABurstOnAPlayerThatHangs(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "load":
				time.Sleep(50 * time.Millisecond) // By then the first one has noted what happened.
			case n.doing == "solve" && n.what == "port main#1":
				time.Sleep(20 * time.Second)
				return wire.NewError(wire.KindTime, "solving did not finish")
			}
			return nil
		})
		start := time.Now()
		w.burst(t, 8, "port tv#1")
		wantTook(t, "a burst on a player that hangs", start, 20*time.Second)
	})
}

// The worker can also end while it loads a player.
func TestAWorkerThatEndsWhileLoading(t *testing.T) {
	for _, folder := range []bool{true, false} {
		t.Run(fmt.Sprintf("what was just prepared, with a folder: %v", folder), func(t *testing.T) {
			inSolverBubble(t, func(t *testing.T) {
				dir := ""
				if folder {
					dir = t.TempDir()
				}
				w := newSolverWorld(dir, &solverSpecs{})
				died := false
				w.failing(func(n solverNote) error {
					if n.doing == "load" && !died {
						died = true
						return jshost.ErrGone
					}
					return nil
				})
				w.wantN(t, "with a worker that ends once", "port main#1")
				w.wantDid(t, "with a worker that ends once", "prepare", "port main#1")
			})
		})
	}
	runInSolverWorld(t, "a file, twice", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.restart()
		w.forget()
		w.failing(func(n solverNote) error {
			if n.doing == "load" {
				return jshost.ErrGone
			}
			return nil
		})
		w.wantStale(t, "with a worker that ends whenever it loads")
		w.wantDid(t, "with a worker that ends whenever it loads", "prepare", solverFour[1:]...) // and not port main again
		w.failing(nil)
		time.Sleep(10 * time.Minute)
		w.forget()
		w.wantN(t, "after ten minutes", "ejs main#1") // which was the last to prepare that script
		w.wantDid(t, "after ten minutes", "prepare")  // the file has done nothing wrong
	})
}

// While no worker can be started, one that ends says nothing about the player that it was
// to prepare. The host has just begun to look for the reason itself.
func TestAPassingTrouble(t *testing.T) {
	// trouble has every worker end over a preparation, for so long.
	trouble := func(w *solverWorld, lasts time.Duration) {
		over := time.Now().Add(lasts)
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && time.Now().Before(over) {
				return errSolverGone
			}
			return nil
		})
	}
	runInSolverWorld(t, "it ends when the solve has come to ejs", func(t *testing.T, w *solverWorld) {
		trouble(w, 5*time.Second)
		w.wantN(t, "during the trouble", "ejs main#1")
		w.wantN(t, "after it", "ejs main#1")
		// The tv script has done nothing wrong, so the port is still to try it.
		w.onlySolves("port tv#1")
		w.wantN(t, "when ejs cannot do it", "port tv#1")
	})
	runInSolverWorld(t, "it ends when the solve has come to the last one", func(t *testing.T, w *solverWorld) {
		trouble(w, 20*time.Second)
		w.wantN(t, "during the trouble", "ejs tv#1")
		time.Sleep(10 * time.Minute)
		w.wantN(t, "ten minutes later", "port main#1")
	})
	runInSolverWorld(t, "it outlasts the solve", func(t *testing.T, w *solverWorld) {
		var reported []error
		w.solver.OnResult(func(_ string, err error) { reported = append(reported, err) })
		trouble(w, 35*time.Second)
		_, err := w.n(t)
		if !errors.Is(err, ErrSidecarUnavailable) || !errors.Is(err, jshost.ErrUnavailable) || errors.Is(err, ErrPlayerJSStale) || !strings.Contains(err.Error(), "exit code 3") {
			t.Errorf("N = %v, want ErrSidecarUnavailable and what the host said", err)
		}
		if len(reported) != 1 || !errors.Is(reported[0], jshost.ErrUnavailable) {
			t.Errorf("reported %v, want ErrUnavailable", reported)
		}
		w.wantDid(t, "during the trouble", "prepare", "port main#1", "port main#1", "port tv#1", "port tv#1",
			"ejs main#1", "ejs main#1", "ejs tv#1", "ejs tv#1") // the host tries each twice
		if lines := w.log.aboveDebug(); len(lines) > 0 {
			t.Errorf("the log says %q, want nothing about the player", lines)
		}
		time.Sleep(time.Minute)
		_, _ = w.n(t) // which has the host start a worker
		synctest.Wait()
		if !w.solver.ChallengesSolvable(PlayerURLForID(solverPlayerID)) {
			t.Error("the player counts as one that nobody can solve")
		}
		w.wantN(t, "after it", "port tv#1")
	})
	// What fails for a reason of its own does so in an outage, too.
	runInSolverWorld(t, "it ends when the solve has come to one that cannot do it", func(t *testing.T, w *solverWorld) {
		over := time.Now().Add(5 * time.Second)
		w.failing(func(n solverNote) error {
			switch {
			case n.doing != "prepare":
			case time.Now().Before(over):
				return errSolverGone
			case n.what == "ejs main#1":
				return wire.NewError(wire.KindScript, "no such player")
			}
			return nil
		})
		w.wantN(t, "during the trouble", "ejs tv#1")
		w.forget()
		w.onlySolves()
		w.wantStale(t, "after it")
		w.wantDid(t, "after it", "prepare") // and not ejs main again
	})
	// Solves of this player begin with ejs, and the first thing to do is to load it.
	for _, before := range []bool{false, true} {
		runInSolverWorld(t, fmt.Sprintf("it is over the loading, and has begun before: %v", before), func(t *testing.T, w *solverWorld) {
			w.onlySolves("ejs main#1")
			w.wantN(t, "at first", "ejs main#1")
			w.restart()
			over := time.Now().Add(time.Second)
			if before {
				over = over.Add(4 * time.Second)
			}
			w.failing(func(n solverNote) error {
				if (n.doing == "prepare" || n.doing == "load") && time.Now().Before(over) {
					return errSolverGone
				}
				return nil
			})
			if before {
				if _, err := w.solver.run.PreparePlayer(t.Context(), wire.ByPort, []byte("something else")); !errors.Is(err, jshost.ErrGone) {
					t.Fatalf("the workers end with %v, want ErrGone", err)
				}
			}
			w.forget()
			w.wantN(t, "during the trouble", "ejs tv#1")
			w.wantDid(t, "during the trouble", "load", "ejs main#1", "ejs main#1", "ejs tv#1")
			if before { // which was no fault of ejs main, then
				w.wantN(t, "after it", "ejs main#1")
			} else {
				w.wantN(t, "after it", "ejs tv#1")
			}
		})
	}
	// One worker has ended over this solve in the trouble, and one after it.
	runInSolverWorld(t, "it ends between two tries", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.workerEnds()
		w.failing(func(n solverNote) error { return errSolverGone })
		if _, err := w.solver.run.PreparePlayer(t.Context(), wire.ByPort, []byte("something else")); !errors.Is(err, jshost.ErrGone) {
			t.Fatalf("the workers end with %v, want ErrGone", err)
		}
		died := map[string]bool{}
		w.failing(func(n solverNote) error {
			if (n.doing == "miss" || n.doing == "solve") && n.what == "port main#1" && !died[n.doing] {
				died[n.doing] = true
				return errSolverGone
			}
			return nil
		})
		w.wantN(t, "during the trouble", "port tv#1")
		w.wantDid(t, "during the trouble", "recheck") // nothing speaks against the script
		w.wantN(t, "after it", "port main#1")
	})
	runInSolverWorld(t, "it is over whatever a worker does", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.workerEnds()
		over := time.Now().Add(20 * time.Second)
		w.failing(func(n solverNote) error {
			if slices.Contains([]string{"prepare", "load", "miss", "solve"}, n.doing) && time.Now().Before(over) {
				return errSolverGone
			}
			return nil
		})
		w.wantN(t, "during the trouble", "ejs tv#1")
		w.wantN(t, "after it", "port main#1") // which has never been at fault
	})
}

// A player that ends every worker over it still comes to ejs, and the players beside it
// are not taken for the like.
func TestAPlayerThatEndsWorkers(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		const healthy = "aaaa0001"
		solve := func(player, who string) {
			t.Helper()
			if got, err := w.solver.N(t.Context(), player, solverN); err != nil || got != solverN+" by "+who {
				t.Errorf("%s: N = %q, %v, want the answer of %s", player, got, err, who)
			}
		}
		solve(healthy, "port main#1")
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "prepare" && strings.HasPrefix(n.what, "port"):
				time.Sleep(700 * time.Millisecond) // so the healthy one is loaded again long before
				return errSolverGone
			case n.doing == "load":
				time.Sleep(50 * time.Millisecond)
			}
			return nil
		})
		others := solverGo(t, func() {
			for range 20 {
				solve(healthy, "port main#1")
				time.Sleep(200 * time.Millisecond)
			}
		})
		solve(solverPlayerID, "ejs main#1")
		<-others
		w.forget()
		solve(solverPlayerID, "ejs main#1")
		w.wantDid(t, "later", "solve", "ejs main#1")
		w.wantDid(t, "later", "prepare")
	})
}

// One worker ends over the port's version of a script, and the next one over ejs's. That
// is once for each of them, and not twice in a row.
func TestADeathCountsForOnePlayer(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		const bad, unlucky = "aBadChallenge_16", "anUnluckySolve_1"
		w.wantN(t, "at first", "port main#1")
		died := map[string]bool{}
		w.failing(func(n solverNote) error {
			switch {
			case n.challenge == bad && n.doing == "solve":
				return wire.NewError(wire.KindScript, "no solutions")
			case n.doing == "prepare" && n.what == "ejs main#1":
				time.Sleep(10 * time.Second)
			case n.challenge == unlucky && n.doing == "solve" && !died[n.what]:
				died[n.what] = true
				time.Sleep(time.Second)
				return errSolverGone
			}
			return nil
		})
		done := solverGo(t, func() { _, _ = w.solver.N(t.Context(), solverPlayerID, bad) })
		time.Sleep(9500 * time.Millisecond) // ejs's version comes while the unlucky one is asked
		if got, err := w.solver.N(t.Context(), solverPlayerID, unlucky); err != nil || got != unlucky+" by ejs main#1" {
			t.Errorf("N = %q, %v, want the answer of ejs main#1", got, err)
		}
		<-done
	})
}

// What has failed with an old script is no reason to leave the new one alone.
func TestARefusalDoesNotHitANewScript(t *testing.T) {
	for _, doing := range []string{"prepare", "solve"} {
		runInSolverWorld(t, "during a "+doing, func(t *testing.T, w *solverWorld) {
			w.failing(func(n solverNote) error {
				if n.doing == doing && n.what == "port main#1" {
					time.Sleep(20 * time.Second)
					return wire.NewError(wire.KindTime, "it did not finish")
				}
				return nil
			})
			done := solverGo(t, func() { w.wantN(t, "from the one that waits", "port main#2") })
			time.Sleep(10 * time.Second)
			w.youTubeChanges(VariantMain)
			w.somebodyFetches()
			<-done
			w.wantDid(t, "in the end", "prepare", "port main#1", "port main#2")
		})
	}
}

// The main script changes while a solve that it has failed is on its way to the next one.
// The new one has not had its try yet.
func TestAPlayerStaysOnlyAfterRealFailures(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		const odd = "anOddChallenge16"
		w.failing(func(n solverNote) error {
			switch {
			case n.challenge == odd && n.what == "port main#1":
				return wire.NewError(wire.KindScript, "no solutions")
			case n.doing == "prepare" && n.what == "port tv#1":
				time.Sleep(2 * time.Second)
			}
			return nil
		})
		done := solverGo(t, func() {
			if got, err := w.solver.N(t.Context(), solverPlayerID, odd); err != nil || got != odd+" by port tv#1" {
				t.Errorf("the odd challenge gives %q, %v, want the answer of port tv#1", got, err)
			}
		})
		time.Sleep(time.Second)
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		<-done
		w.wantN(t, "with a new main script", "port main#2")
	})
}

func TestAWorkerThatLeft(t *testing.T) {
	for _, folder := range []bool{true, false} {
		for _, callers := range []int{1, 8} {
			for _, how := range []string{"before they ask", "while it works for them"} {
				name := fmt.Sprintf("%d callers, it ends %s, with a folder: %v", callers, how, folder)
				t.Run(name, func(t *testing.T) {
					inSolverBubble(t, func(t *testing.T) {
						dir := ""
						if folder {
							dir = t.TempDir()
						}
						w := newSolverWorld(dir, &solverSpecs{})
						w.wantN(t, "at first", "port main#1")
						w.forget()
						if how == "before they ask" {
							w.workerEnds()
						} else {
							end := time.Now().Add(time.Second)
							w.failing(func(n solverNote) error {
								if left := time.Until(end); n.doing == "solve" && left > 0 {
									time.Sleep(left)
									return jshost.ErrGone
								}
								return nil
							})
						}
						w.burst(t, callers, "port main#1")
						w.wantDid(t, "with a new worker", "load", "port main#1")
						if folder {
							w.wantDid(t, "with a new worker", "prepare")
						} else {
							w.wantDid(t, "with a new worker", "prepare", "port main#1")
						}
					})
				})
			}
		}
	}
}

// Without a folder, only memory knows that a player's solves begin with tv.
func TestWithoutAFolderAPlayerStaysWhereItWas(t *testing.T) {
	inSolverBubble(t, func(t *testing.T) {
		w := newSolverWorld("", &solverSpecs{})
		w.onlySolves("port tv#1")
		w.wantN(t, "at first", "port tv#1")
		w.workerEnds()
		w.forget()
		w.wantN(t, "with a new worker", "port tv#1")
		w.wantDid(t, "with a new worker", "prepare", "port tv#1")
	})
}

func TestTheDailyQuestion(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "recheck" {
				time.Sleep(5 * time.Second)
			}
			return nil
		})
		w.wantN(t, "at first", "port main#1")
		time.Sleep(24*time.Hour - time.Second)
		w.wantN(t, "within a day", "port main#1")
		w.wantDid(t, "within a day", "recheck")

		time.Sleep(time.Second)
		start := time.Now()
		w.burst(t, 8, "port main#1")
		wantTook(t, "an answer after a day", start, 0)
		time.Sleep(time.Minute)
		w.wantN(t, "after the question", "port main#1")
		w.restart()
		w.wantN(t, "after a new start", "port main#1")
		w.wantDid(t, "after a day", "recheck", "main") // one question, and its answer is kept
		w.wantDid(t, "after a day", "prepare", "port main#1")

		// The script has changed.
		time.Sleep(24 * time.Hour)
		w.youTubeChanges(VariantMain)
		w.forget()
		w.wantN(t, "after another day", "port main#1")
		time.Sleep(time.Minute)
		w.wantDid(t, "after another day", "prepare", "port main#2")
		start = time.Now()
		w.wantN(t, "after another day's question", "port main#2")
		wantTook(t, "an answer after the question", start, 0)
		w.wantDid(t, "after another day", "recheck", "main")

		// YouTube cannot be reached.
		time.Sleep(24 * time.Hour)
		w.failing(func(n solverNote) error {
			if n.doing == "recheck" {
				return fmt.Errorf("%w: connection reset", ErrPlayerJSFetch)
			}
			return nil
		})
		w.forget()
		w.wantN(t, "without YouTube", "port main#2")
		w.wantDid(t, "without YouTube", "recheck", "main")
		time.Sleep(10*time.Minute - time.Second)
		w.wantN(t, "without YouTube, within ten minutes", "port main#2")
		w.wantDid(t, "without YouTube, within ten minutes", "recheck", "main")
		time.Sleep(time.Second)
		w.wantN(t, "without YouTube, after ten minutes", "port main#2")
		w.wantDid(t, "without YouTube, after ten minutes", "recheck", "main", "main")
		w.wantDid(t, "without YouTube", "prepare")
	})
}

// Another Moombox can use the same folder. YouTube's answer is about one script, and says
// nothing about the file that the other one has put there meanwhile.
func TestTheDailyQuestionIsAboutOneScript(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		file := w.file(t, VariantMain)
		time.Sleep(24 * time.Hour)
		other := *file
		other.Body.SHA256 = "another script's"
		w.failing(func(n solverNote) error {
			if n.doing == "recheck" {
				w.solver.store.Put(solverPlayerID, VariantMain, &other)
			}
			return nil
		})
		w.wantN(t, "a day later", "port main#1")
		w.wantDid(t, "a day later", "recheck", "main")
		if got := w.file(t, VariantMain); got.Body != other.Body || !got.Checked.Equal(file.Checked) {
			t.Errorf("the folder has %v, confirmed at %v, want the other file as it was", got.Body, got.Checked)
		}
	})
}

func TestWhenChallengesCanBeSolved(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		player := PlayerURLForID(solverPlayerID)
		sameInTCL := PlayerURLForID(solverPlayerID + tclIDSuffix)
		const noPlayer = "https://www.youtube.com/watch?v=jNQXAC9IVRw"
		want := func(when string, want bool, urls ...string) {
			t.Helper()
			for _, url := range urls {
				if got := w.solver.ChallengesSolvable(url); got != want {
					t.Errorf("%s: ChallengesSolvable(%q) = %v, want %v", when, url, got, want)
				}
			}
		}
		want("with nothing running", true, player, noPlayer, "")
		w.wantDid(t, "with nothing running", "fetch")
		w.outageBegins()
		want("without a worker", false, player, noPlayer, "")
		w.outageEnds()

		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				return wire.NewError(wire.KindScript, "no such player")
			}
			return nil
		})
		w.wantStale(t, "with a player that nobody solves")
		want("after all four have failed", false, player)
		want("after all four have failed on another player", true, sameInTCL, noPlayer, "")
		time.Sleep(9 * time.Minute)
		w.wantStale(t, "while all four are refused")
		want("nine minutes later", false, player)
		time.Sleep(time.Minute)
		want("ten minutes later", true, player)

		w.wantStale(t, "ten minutes later")
		want("after all four have failed again", false, player)
		time.Sleep(10 * time.Minute)
		w.onlySolves()
		w.wantStale(t, "with players that do not solve")
		want("after all four have failed to solve", false, player)
		w.onlySolves("ejs tv#1")
		w.wantN(t, "with one that does", "ejs tv#1")
		want("after an answer", true, player)
	})
}

// Code that does not load is a damaged file, unless there is no worker to load it.
func TestADamagedFile(t *testing.T) {
	damage := func(t *testing.T, w *solverWorld, variant string) {
		t.Helper()
		w.restart()
		stored := w.file(t, variant)
		stored.Code = append([]byte("damaged "), stored.Code...)
		w.solver.store.Put(solverPlayerID, variant, stored)
		w.forget()
	}
	for _, who := range []string{"port main#1", "ejs tv#1"} {
		runInSolverWorld(t, who, func(t *testing.T, w *solverWorld) {
			w.onlySolves(who)
			w.wantN(t, "at first", who)
			by, _, _ := strings.Cut(who, " ")
			variant := strings.TrimSuffix(strings.TrimPrefix(who, by+" "), "#1")
			damage(t, w, variant)
			w.wantN(t, "with a damaged file", who)
			w.wantDid(t, "with a damaged file", "load", "damaged "+who, who)
			w.wantDid(t, "with a damaged file", "prepare", who)
			w.restart()
			w.forget()
			w.wantN(t, "after a new start", who)
			w.wantDid(t, "after a new start", "load", who)
		})
	}
	runInSolverWorld(t, "nobody can make a new one", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		damage(t, w, VariantMain)
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				return wire.NewError(wire.KindScript, "no such player")
			}
			return nil
		})
		w.wantStale(t, "with a damaged file")
		w.wantNoFile(t, "with a damaged file", VariantMain)
	})
	runInSolverWorld(t, "nothing that is prepared loads", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "load" {
				return wire.NewError(wire.KindScript, "this is no player")
			}
			return nil
		})
		w.wantStale(t, "with players that do not load")
		w.wantNoFile(t, "with players that do not load", VariantMain)
		w.wantNoFile(t, "with players that do not load", VariantTV)
	})
	runInSolverWorld(t, "what was just prepared does not load either", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "load" && n.what == "port main#1" {
				return wire.NewError(wire.KindScript, "this is no player")
			}
			return nil
		})
		w.wantN(t, "without the port on main", "port tv#1")
		w.wantDid(t, "without the port on main", "prepare", "port main#1", "port tv#1")
	})
	runInSolverWorld(t, "no worker to load it", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.restart()
		w.failing(func(n solverNote) error {
			if n.doing == "load" {
				return errSolverNoWorker
			}
			return nil
		})
		if _, err := w.n(t); !errors.Is(err, ErrSidecarUnavailable) {
			t.Errorf("N = %v, want ErrSidecarUnavailable", err)
		}
		w.failing(nil)
		w.forget()
		w.wantN(t, "with a worker again", "port main#1")
		w.wantDid(t, "with a worker again", "prepare")
	})
}

func TestWhichScriptsAreUsed(t *testing.T) {
	runInSolverWorld(t, "a file made from another address", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.restart()
		stored := w.file(t, VariantMain)
		stored.Body.URL = playerVariantURL(solverPlayerID, "player_es6.vflset/en_US/base.js")
		w.solver.store.Put(solverPlayerID, VariantMain, stored)
		w.forget()
		w.wantN(t, "with a file from another address", "port main#1")
		w.wantDid(t, "with a file from another address", "prepare", "port main#1")
	})
	runInSolverWorld(t, "a file that was made with a wrong clock", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.restart()
		stored := w.file(t, VariantMain)
		stored.Checked = time.Now().AddDate(10, 0, 0)
		w.solver.store.Put(solverPlayerID, VariantMain, stored)
		for range 2 {
			w.wantN(t, "with a file from the future", "port main#1")
		}
		w.wantDid(t, "with a file from the future", "recheck", "main") // and not in ten years
	})
	// Without a folder ejs has to prepare it again, but the port is not tried again before.
	t.Run("one address for both scripts, and ejs has to do it", func(t *testing.T) {
		inSolverBubble(t, func(t *testing.T) {
			const player = "75013312" + tclIDSuffix // variantOverrides
			w := newSolverWorld("", &solverSpecs{})
			w.onlySolves("ejs main#1")
			for range 2 {
				if _, err := w.solver.N(t.Context(), player, solverN); err != nil {
					t.Errorf("N = %v, want an answer", err)
				}
				w.workerEnds()
			}
			w.wantDid(t, "with one address", "prepare", "port main#1", "ejs main#1", "ejs main#1")
		})
	})
	runInSolverWorld(t, "one address for both scripts", func(t *testing.T, w *solverWorld) {
		const player = "75013312" + tclIDSuffix // variantOverrides
		w.onlySolves()
		if _, err := w.solver.N(t.Context(), player, solverN); !errors.Is(err, ErrPlayerJSStale) {
			t.Errorf("N = %v, want ErrPlayerJSStale", err)
		}
		w.wantDid(t, "with one address", "prepare", "port main#1", "ejs main#1")
		if w.solver.ChallengesSolvable(PlayerURLForID(player)) {
			t.Error("the player counts as one that somebody can solve")
		}
	})
}

// When a player's own n function throws, its signatures are answered all the same. Those
// answers must not hide that no download works.
func TestSignaturesAndNAreKeptApart(t *testing.T) {
	noN := func(n solverNote) error {
		if n.doing == "solve" && !strings.HasPrefix(n.challenge, "AOq0") {
			return wire.NewError(wire.KindScript, "n is not a function")
		}
		return nil
	}
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		player := PlayerURLForID(solverPlayerID)
		var reported []error
		w.solver.OnResult(func(_ string, err error) { reported = append(reported, err) })
		want := func(when string, solvable bool, want ...error) {
			t.Helper()
			if got := w.solver.ChallengesSolvable(player); got != solvable {
				t.Errorf("%s: ChallengesSolvable = %v, want %v", when, got, solvable)
			}
			if !slices.EqualFunc(reported, want, errors.Is) {
				t.Errorf("%s: reported %v, want %v", when, reported, want)
			}
			reported = nil
		}
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && n.what == "port main#1" {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return noN(n)
		})
		w.wantStale(t, "n")
		want("after an n", false, ErrPlayerJSStale)
		w.wantSig(t, "a signature", solverSigA)
		want("after a signature", false)
		if err := w.solver.Check(t.Context(), player); !errors.Is(err, ErrPlayerJSStale) {
			t.Errorf("Check = %v, want ErrPlayerJSStale", err)
		}
		time.Sleep(3 * time.Hour)
		w.wantSig(t, "a signature hours later", solverSigA)
		want("hours later", true) // it is worth another try, but nobody has seen an n work
		for _, line := range w.log.aboveDebug() {
			if strings.Contains(line, "Downloads work") {
				t.Errorf("the log says %q, although no n is answered", line)
			}
		}

		w.failing(nil)
		w.wantN(t, "an n that works", "ejs main#1")
		w.wantSig(t, "a signature after that", solverSigA)
		want("after an n that works", true, nil, nil)
		found := 0
		for _, line := range w.log.aboveDebug() {
			if strings.Contains(line, "Downloads work") {
				found++
			}
		}
		if found == 0 {
			t.Errorf("the log says %q, want now what the player is solved with", w.log.aboveDebug())
		}
	})
	runInSolverWorld(t, "the other way round", func(t *testing.T, w *solverWorld) {
		var reported []error
		w.solver.OnResult(func(_ string, err error) { reported = append(reported, err) })
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && strings.HasPrefix(n.challenge, "AOq0") {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		if _, err := w.solver.Sig(t.Context(), solverPlayerID, solverSigA); !errors.Is(err, ErrPlayerJSStale) {
			t.Errorf("Sig = %v, want ErrPlayerJSStale", err)
		}
		if _, err := w.n(t); err != nil {
			t.Errorf("N = %v, want an answer", err)
		}
		if len(reported) != 1 {
			t.Errorf("reported %v, want only that signatures fail", reported)
		}
		if w.solver.ChallengesSolvable(PlayerURLForID(solverPlayerID)) {
			t.Error("the player counts as solvable, although no signature is answered")
		}
	})
	runInSolverWorld(t, "a new script ends both", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if strings.HasSuffix(n.what, "#1") {
				return noN(n)
			}
			return nil
		})
		w.wantStale(t, "n")
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		if !w.solver.ChallengesSolvable(PlayerURLForID(solverPlayerID)) {
			t.Error("a new script that nobody has tried counts as one that nobody can solve")
		}
		w.wantN(t, "with a new script", "port main#2")
	})
}

func TestWhatIsReported(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		type report struct {
			player string
			err    error
		}
		var reports []report
		listen := func() {
			w.solver.OnResult(func(playerID string, err error) {
				w.solverIsUnlocked()
				reports = append(reports, report{playerID, err})
			})
		}
		listen()
		want := func(when string, want ...error) {
			t.Helper()
			same := len(reports) == len(want)
			for i := 0; same && i < len(want); i++ {
				same = reports[i].player == solverPlayerID && errors.Is(reports[i].err, want[i])
			}
			if !same {
				t.Errorf("%s: reported %v, want %v", when, reports, want)
			}
			reports = nil
		}

		w.wantN(t, "at first", "port main#1")
		w.wantSig(t, "at first", solverSigA) // which also teaches the pattern
		want("two answers", nil, nil)

		w.outageBegins()
		w.wantSig(t, "from the pattern", solverSigA)
		want("an answer from the pattern")
		if _, err := w.n(t); err == nil {
			t.Error("an n without a worker has an answer")
		}
		want("no worker", jshost.ErrUnavailable)
		w.outageEnds()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := w.solver.N(ctx, solverPlayerID, solverN); err != context.Canceled {
			t.Errorf("a call that ended before it began gives %v", err)
		}
		want("a caller's own end")
		w.failing(func(n solverNote) error { time.Sleep(5 * time.Second); return nil })
		ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if _, err := w.solver.N(ctx, solverPlayerID, solverN); err != context.DeadlineExceeded {
			t.Errorf("a call with 2 s gives %v", err)
		}
		want("a caller's own end in the middle")

		w.failing(func(n solverNote) error {
			if n.doing == "solve" || n.doing == "probe" {
				return wire.NewError(wire.KindTime, "solving did not finish")
			}
			return nil
		})
		w.wantStale(t, "with players that do not solve")
		want("a player that nobody solves", ErrPlayerJSStale)
		w.wantStale(t, "while all four are refused")
		want("a solve that met only refusals", ErrPlayerJSStale)
		w.wantSig(t, "from the pattern again", solverSigA)
		want("an answer from the pattern while all four are refused")

		time.Sleep(10 * time.Minute)
		if err := w.solver.Check(t.Context(), PlayerURLForID(solverPlayerID)); !errors.Is(err, ErrPlayerJSStale) {
			t.Errorf("Check = %v, want ErrPlayerJSStale", err)
		}
		time.Sleep(10 * time.Minute)
		w.failing(nil)
		if err := w.solver.Check(t.Context(), PlayerURLForID(solverPlayerID)); err != nil {
			t.Errorf("Check = %v, want none", err)
		}
		want("a check that fails and one that does not")

		w.failing(func(n solverNote) error { return fmt.Errorf("%w: connection reset", ErrPlayerJSFetch) })
		w.restart()
		listen()
		w.solver.store.Remove(solverPlayerID, VariantMain)
		w.solver.store.Remove(solverPlayerID, VariantTV)
		if _, err := w.n(t); err == nil {
			t.Error("an n without a script has an answer")
		}
		want("a script that cannot be fetched", ErrPlayerJSFetch)
	})
}

func TestCheck(t *testing.T) {
	player := PlayerURLForID(solverPlayerID)
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		if err := w.solver.Check(t.Context(), player); err != nil {
			t.Fatalf("Check = %v, want none", err)
		}
		w.wantDid(t, "a check", "probe", "port main#1")
		w.wantDid(t, "a check", "solve", "port main#1")
		w.wantN(t, "after a check", "port main#1")
		w.wantDid(t, "after a check", "prepare", "port main#1") // it is ready
		w.wantDid(t, "after a check", "load", "port main#1")
	})
	t.Run("each of the two counts", func(t *testing.T) {
		for _, failing := range []string{"probe", "solve"} {
			inSolverWorld(t, func(t *testing.T, w *solverWorld) {
				w.knowsPattern(strings.Repeat("x", 100)) // which proves nothing
				w.failing(func(n solverNote) error {
					if n.doing == failing {
						return wire.NewError(wire.KindScript, "no solutions")
					}
					return nil
				})
				if err := w.solver.Check(t.Context(), player); !errors.Is(err, ErrPlayerJSStale) {
					t.Errorf("Check with a player that fails on every %s = %v, want ErrPlayerJSStale", failing, err)
				}
			})
		}
	})
	runInSolverWorld(t, "without a worker", func(t *testing.T, w *solverWorld) {
		w.outageBegins()
		if err := w.solver.Check(t.Context(), player); !errors.Is(err, jshost.ErrUnavailable) {
			t.Errorf("Check without a worker = %v, want ErrUnavailable", err)
		}
	})
	runInSolverWorld(t, "an address of no player", func(t *testing.T, w *solverWorld) {
		if err := w.solver.Check(t.Context(), "https://www.youtube.com/watch?v=jNQXAC9IVRw"); err == nil {
			t.Error("Check = nil, want an error")
		}
		w.wantDid(t, "without a player", "fetch")
	})
}

func TestWhatTheOperatorSees(t *testing.T) {
	// want checks that so many lines came, about this player, and that each of the
	// first two kinds says that downloads work.
	want := func(t *testing.T, w *solverWorld, when string, works bool, lines int) {
		t.Helper()
		got := w.log.aboveDebug()
		ok := len(got) == lines
		for _, line := range got {
			ok = ok && strings.HasPrefix(line, "WARN") && strings.Contains(line, solverPlayerID) &&
				strings.Contains(line, "Downloads work") == works
		}
		if !ok {
			t.Errorf("%s: the log says %q, want %d warnings about the player that say that downloads work: %v", when, got, lines, works)
		}
	}
	for who, lines := range map[string]int{"port main#1": 0, "port tv#1": 1, "ejs main#1": 1, "ejs tv#1": 2} {
		runInSolverWorld(t, who, func(t *testing.T, w *solverWorld) {
			w.onlySolves(who)
			w.burst(t, 8, who)
			want(t, w, "at first", true, lines)
			w.workerEnds()
			time.Sleep(25 * time.Hour)
			w.wantN(t, "a day later", who)
			w.restart()
			w.wantN(t, "after a new start", who)
			want(t, w, "after a new start", true, lines) // nothing has failed since
		})
	}
	runInSolverWorld(t, "main fails only after a new start", func(t *testing.T, w *solverWorld) {
		w.onlySolves("port tv#1")
		w.wantN(t, "at first", "port tv#1")
		w.restart()
		w.log.lines = nil
		w.wantN(t, "after a new start", "port tv#1")
		want(t, w, "after a new start", true, 0)
		w.onlySolves("ejs tv#1")
		w.wantN(t, "with ejs", "ejs tv#1")
		want(t, w, "with ejs, after main has failed", true, 2)
	})
	runInSolverWorld(t, "nobody", func(t *testing.T, w *solverWorld) {
		w.onlySolves()
		for range 3 {
			w.wantStale(t, "with players that do not solve")
			time.Sleep(3 * time.Minute)
		}
		want(t, w, "within ten minutes", false, 1)
		time.Sleep(time.Minute)
		w.wantStale(t, "ten minutes later")
		want(t, w, "ten minutes later", false, 2)
	})
	runInSolverWorld(t, "ejs has taken the port's place", func(t *testing.T, w *solverWorld) {
		w.onlySolves()
		w.wantStale(t, "with players that do not solve")
		w.log.lines = nil
		w.failing(nil)
		w.wantN(t, "with players that do", "ejs main#1")
		want(t, w, "after an answer from ejs", true, 1)
	})
	runInSolverWorld(t, "nothing that is about the worker or YouTube", func(t *testing.T, w *solverWorld) {
		w.outageBegins()
		_, _ = w.n(t)
		w.outageEnds()
		w.failing(func(n solverNote) error { return fmt.Errorf("%w: connection reset", ErrPlayerJSFetch) })
		_, _ = w.n(t)
		want(t, w, "without a worker and without YouTube", false, 0)
	})
}

// What a script puts into its error text can hold the challenge, and ejs quotes the
// answers of its solvers when they do not agree.
func TestNoSecretsInErrors(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		const answers = `invalid solutions: "S0LVED", "S0LVED\"S0LVED"`
		var reported error
		w.solver.OnResult(func(_ string, err error) { reported = err })
		w.failing(func(n solverNote) error {
			switch n.doing {
			case "solve", "probe":
				return wire.NewError(wire.KindScript, "TypeError: f("+n.challenge+") is not a function, "+answers)
			}
			return nil
		})
		const sig = "a.short.signature"
		_, nErr := w.n(t)
		_, sigErr := w.solver.Sig(t.Context(), solverPlayerID, sig)
		for what, text := range map[string]string{
			"the error of an n":         fmt.Sprint(nErr),
			"the error of a signature":  fmt.Sprint(sigErr),
			"what is reported":          fmt.Sprint(reported),
			"what is logged":            strings.Join(w.log.lines, ""),
			"what a caller looks up in": fmt.Sprint(solverWireErrors(nErr)),
		} {
			if !strings.Contains(text, "TypeError") {
				t.Errorf("%s does not say what went wrong: %s", what, text)
			}
			for _, secret := range []string{solverN, sig, "S0LVED"} {
				if strings.Contains(text, secret) {
					t.Errorf("%s holds %q: %s", what, secret, text)
				}
			}
		}
	})
}

// solverWireErrors returns every *wire.Error that err wraps.
func solverWireErrors(err error) (all []string) {
	switch e := err.(type) {
	case *wire.Error:
		return []string{e.Text}
	case interface{ Unwrap() error }:
		return solverWireErrors(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, err := range e.Unwrap() {
			all = append(all, solverWireErrors(err)...)
		}
	}
	return all
}

func TestOnlySoManyPlayersAreRemembered(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		id := func(i int) string { return fmt.Sprintf("%08x", 0xa0000000+i) }
		solve := func(i int) {
			if _, err := w.solver.N(t.Context(), id(i), solverN); err != nil {
				t.Errorf("N of player %d: %v", i, err)
			}
		}
		solve(0)
		slow := make(chan struct{})
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				<-slow
			}
			return nil
		})
		first := solverGo(t, func() { solve(1) }) // has a preparation under way until the end
		synctest.Wait()
		w.failing(nil)
		for i := 2; i < 50; i++ {
			solve(i)
		}
		if n := len(w.solver.players); n > 32 {
			t.Errorf("%d players are remembered, want 32 at most", n)
		}
		w.forget()
		second := solverGo(t, func() { solve(1) })
		synctest.Wait()
		close(slow)
		<-first
		<-second
		w.wantDid(t, "a player with a preparation under way", "prepare") // both wait for the same one
	})
}

// With more players in use than the worker has room for, one can be gone again before it
// is asked. That must not look like a player that does not work.
func TestMorePlayersThanTheWorkerHasRoomFor(t *testing.T) {
	runInSolverWorld(t, "one that is gone ten times in a row", func(t *testing.T, w *solverWorld) {
		gone := 0
		w.failing(func(n solverNote) error {
			if n.doing == "send" && gone < 10 {
				gone++
				w.workerEnds()
			}
			return nil
		})
		w.wantN(t, "in the end", "port main#1")
		w.wantDid(t, "in the end", "miss", slices.Repeat([]string{"port main#1"}, 10)...)
	})
	runInSolverWorld(t, "six at once", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			switch n.doing {
			case "load":
				time.Sleep(60 * time.Millisecond)
			case "solve":
				time.Sleep(2 * time.Millisecond)
			}
			return nil
		})
		var all []chan struct{}
		for i := range 30 {
			all = append(all, solverGo(t, func() {
				for range 3 {
					got, err := w.solver.N(t.Context(), fmt.Sprintf("%08x", 0xa0000000+i%6), solverN)
					if err != nil || got != solverN+" by port main#1" {
						t.Errorf("caller %d: N = %q, %v, want the answer of port main#1", i, got, err)
					}
				}
			}))
		}
		for _, done := range all {
			<-done
		}
		if len(w.did("miss")) == 0 {
			t.Error("the worker had room for all of them")
		}
	})
}

// A panic must not leave those who wait for the work waiting.
func TestAPanicWhilePreparing(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "fetch" {
				panic("a bug")
			}
			return nil
		})
		if _, err := w.n(t); err == nil || !strings.Contains(err.Error(), "a bug") {
			t.Errorf("N = %v, want an error that names the panic", err)
		}
		w.failing(nil)
		w.wantN(t, "the next call", "port main#1")
	})
}
