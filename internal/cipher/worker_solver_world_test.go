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
	oneDate bool                     // YouTube gives all versions of a script the same date
	late    int                      // so many fetches of the main script have begun before its last change and end with the one before
	cached  map[string]PlayerBody    // each player's main script in the files' cache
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
		cached:   map[string]PlayerBody{},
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
	date := "the day of " + js
	if w.oneDate {
		date = "the same day"
	}
	return PlayerBody{
		JS:           js,
		URL:          variantURL(playerID, variant),
		LastModified: date,
		SHA256:       fmt.Sprintf("%x", sha256.Sum256([]byte(js))),
	}
}

// PlayerBody has YouTube confirm the main script in the cache, which goes by its date.
func (w *solverWorld) PlayerBody(_ context.Context, playerID, variant string) (PlayerBody, error) {
	if err := w.note("fetch", variant, ""); err != nil {
		return PlayerBody{}, err
	}
	b := w.script(playerID, variant)
	if variant == VariantMain {
		if old, late := w.isLate(playerID); late {
			return old, nil
		}
		w.mu.Lock()
		if cached := w.cached[playerID]; cached.LastModified == b.LastModified {
			b = cached
		}
		w.mu.Unlock()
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

// Recheck notes the date that the question carries. If there is one, only that counts.
func (w *solverWorld) Recheck(_ context.Context, playerID, variant string, b PlayerBody) (bool, error) {
	if err := w.note("recheck", variant, b.LastModified); err != nil {
		return false, err
	}
	now := w.script(playerID, variant)
	if now.SHA256 == b.SHA256 || b.LastModified != "" && b.LastModified == now.LastModified {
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
	before := w.cached[playerID].SHA256
	news := w.told[playerID] != b.SHA256
	w.cached[playerID], w.told[playerID] = b, b.SHA256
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
	spec, _ := s.m.Load(fmt.Sprint(playerID, length))
	pattern, _ := spec.([]int)
	return pattern, len(pattern) > 0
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
