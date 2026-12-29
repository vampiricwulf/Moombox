package jsworker

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsengine"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// TestMain runs the package's tests through treeguard.Run, which fails the
// run when they leave a file in this directory. An engine that is still open at
// the end fails it too: the worker would never get its memory back.
//
// Started the way Moombox starts a worker, the test program is a real one.
func TestMain(m *testing.M) {
	if Requested(os.Args) {
		os.Exit(Main("9.9.9", os.Args))
	}
	openEngines := watchEngines()
	code := treeguard.Run(m)
	if open := openEngines(); len(open) > 0 {
		fmt.Fprintf(os.Stderr, "%d engines were never closed. They were made by:\n  %s\n", len(open), strings.Join(open, "\n  "))
		code = 1
	}
	os.Exit(code)
}

// watchEngines notes every engine that the worker's code makes from now on. The
// function that it returns says who made those that are still open.
func watchEngines() (open func() []string) {
	var mu sync.Mutex
	made := map[*jsengine.Engine]string{}
	watch := func(create func(int) (*jsengine.Engine, error)) func(int) (*jsengine.Engine, error) {
		return func(memoryLimit int) (*jsengine.Engine, error) {
			e, err := create(memoryLimit)
			if err == nil {
				mu.Lock()
				defer mu.Unlock()
				made[e] = callers()
			}
			return e, err
		}
	}
	newEngine, newEngineWithoutDates = watch(newEngine), watch(newEngineWithoutDates)
	return func() (open []string) {
		for e, by := range made {
			// A closed engine takes no function. Eval would tell as well, but not of
			// an engine from a synctest bubble, whose channels are no good out here.
			if e.Define("open", func(string) string { return "" }) == nil {
				open = append(open, by)
			}
		}
		slices.Sort(open)
		return open
	}
}

// callers lists the functions of this package that called the one that asks, up to
// the test.
func callers() string {
	var names []string
	pc := make([]uintptr, 32)
	frames := runtime.CallersFrames(pc[:runtime.Callers(3, pc)])
	for {
		frame, more := frames.Next()
		if _, name, ours := strings.Cut(frame.Function, "/internal/jsworker."); ours {
			names = append(names, name)
		}
		if !more {
			return strings.Join(names, " < ")
		}
	}
}

// A small player with the shape of YouTube's: synthPlayer(builderAlr) of
// internal/cipher/extractor_test.go, where its parts are explained.
//
//go:embed testdata/synth_player.js
var synthPlayer string

// wantKind checks that err is an Error of this kind.
func wantKind(t *testing.T, what string, err error, kind string) {
	t.Helper()
	var e *wire.Error
	if !errors.As(err, &e) || e.Kind != kind {
		t.Errorf("%s gave %v, want an error of kind %s", what, err, kind)
	}
}

// within returns a context that ends after d, for a step that would take its
// whole limit.
func within(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

// noPlayers returns players whose engines are closed when the test ends.
func noPlayers(t *testing.T) *players {
	p := new(players)
	t.Cleanup(func() {
		for _, l := range p.loaded {
			l.engine.Close()
		}
	})
	return p
}

// compiled returns the compiled form of a player whose prepared text is given.
func compiled(t *testing.T, prepared string) []byte {
	t.Helper()
	code, err := compilePlayer(prepared)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// load loads a player whose prepared text is given.
func load(t *testing.T, p *players, name, prepared string) {
	t.Helper()
	if err := p.load(name, compiled(t, prepared)); err != nil {
		t.Fatalf("loading %s: %v", name, err)
	}
}

// solveN asks for the answer to one n.
func solveN(ctx context.Context, p *players, name, n string) (string, error) {
	out, err := p.solve(ctx, wire.SolveIn{Player: name, Ns: []string{n}})
	return out.Ns[n], err
}

func TestPortAndEjsAgree(t *testing.T) {
	const odd = "\"\u2028\\" // what has a meaning in the text of a script
	in := wire.SolveIn{Player: "synth", Sigs: []string{"abcd", "a%2Fb"}, Ns: []string{"abcdef", odd}}
	want := wire.SolveOut{
		Sigs: map[string]string{"abcd": "dbca", "a%2Fb": "b%2Fa"},
		Ns:   map[string]string{"abcdef": "fedcba_n", odd: "\\\u2028\"_n"},
	}
	for _, by := range []string{wire.ByPort, wire.ByEjs} {
		code, err := preparePlayer(t.Context(), by, synthPlayer)
		if err != nil {
			t.Errorf("%s: %v", by, err)
			continue
		}
		if text := []byte(".reverse()"); bytes.Contains([]byte(synthPlayer), text) && bytes.Contains(code, text) {
			t.Errorf("prepared by %s the code still holds the player's text", by)
		}
		p := noPlayers(t)
		if err := p.load("synth", code); err != nil {
			t.Errorf("%s: %v", by, err)
			continue
		}
		got, err := p.solve(t.Context(), in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("prepared by %s the player gives %q, %v, want %q", by, got, err, want)
		}
	}
}

func TestPreparingFails(t *testing.T) {
	for _, by := range []string{wire.ByPort, wire.ByEjs} {
		_, err := preparePlayer(t.Context(), by, "var a=1;var b=2;var c=3;")
		wantKind(t, by+" with a script that is no player", err, wire.KindScript)
		_, err = preparePlayer(within(t, 0), by, synthPlayer)
		wantKind(t, by+" without any time", err, wire.KindTime)
	}
	_, err := preparePlayer(t.Context(), "", synthPlayer)
	wantKind(t, "nobody", err, wire.KindRequest)
}

// Moombox takes 10 MB of a player at most. The port can need more than a hundred times
// what it gets, so more than that must not reach it.
func TestAPlayerThatIsTooLargeIsNotPrepared(t *testing.T) {
	js := synthPlayer + strings.Repeat(" ", 10<<20-len(synthPlayer))
	if _, err := preparePlayer(t.Context(), wire.ByPort, js); err != nil {
		t.Errorf("a player of 10 MB gives %v", err)
	}
	for _, by := range []string{wire.ByPort, wire.ByEjs} {
		_, err := preparePlayer(t.Context(), by, js+" ")
		wantKind(t, by+" with a player of one byte more", err, wire.KindScript)
	}
}

func TestSolvingAPlayerThatIsNotLoaded(t *testing.T) {
	_, err := solveN(t.Context(), noPlayers(t), "synth", "abcdef")
	wantKind(t, "solving", err, wire.KindNotLoaded)
}

func TestAnAnswerThatIsNone(t *testing.T) {
	p := noPlayers(t)
	for _, answer := range []string{
		`""`,
		`5`,
		`null`,
		`"x".repeat(10001)`,              // several together would take more memory than the engine may
		`"enhanced_except_" + challenge`, // what a player's own catch makes of an exception
	} {
		load(t, p, "n", "_result.n = (challenge) => "+answer)
		got, err := solveN(t.Context(), p, "n", "abcdef")
		wantKind(t, "an n that gives "+answer, err, wire.KindScript)
		if got != "" {
			t.Errorf("an n that gives %s: the answer is %.80q, want none", answer, got)
		}
	}
	for _, answer := range []string{
		`""`,
		`5`,
		`null`,
		`"x".repeat(10001)`,
		`challenge`, // what comes out of a player that does nothing with it
	} {
		load(t, p, "sig", "_result.sig = (challenge) => "+answer)
		_, err := p.solve(t.Context(), wire.SolveIn{Player: "sig", Sigs: []string{"abcd"}})
		wantKind(t, "a signature that gives "+answer, err, wire.KindScript)
	}
	// One good answer does not make up for a missing one.
	load(t, p, "half", "_result.n = (challenge) => challenge === 'bad' ? '' : 'good'")
	out, err := p.solve(t.Context(), wire.SolveIn{Player: "half", Ns: []string{"fine", "bad"}})
	wantKind(t, "one bad answer of two", err, wire.KindScript)
	if len(out.Ns) != 0 {
		t.Errorf("one bad answer of two: got %q, want no answers", out.Ns)
	}
}

// Together these answers are more than a message can hold. So most of them are never
// asked for.
func TestLongAnswersToManyChallenges(t *testing.T) {
	p := noPlayers(t)
	load(t, p, "long", `let asked = 0;
		_result.n = (challenge) => challenge === "how many" ? asked + " so far" : (asked++, "€".repeat(9000) + challenge + "_")`)
	in := wire.SolveIn{Player: "long"}
	for i := range 300 {
		in.Ns = append(in.Ns, fmt.Sprint(i))
	}
	_, err := p.solve(t.Context(), in)
	wantKind(t, "300 answers of 27 KB", err, wire.KindScript)
	if got, err := solveN(t.Context(), p, "long", "how many"); got != "39 so far" || err != nil {
		t.Errorf("the player was asked %q, %v, want 39 times", got, err)
	}
}

// Only n has an answer for an exception that ends in the challenge.
func TestASignatureMayEndInItsChallenge(t *testing.T) {
	p := noPlayers(t)
	load(t, p, "sig", "_result.sig = (challenge) => 'x' + challenge")
	out, err := p.solve(t.Context(), wire.SolveIn{Player: "sig", Sigs: []string{"abcd"}})
	if err != nil || out.Sigs["abcd"] != "xabcd" {
		t.Errorf("got %q, %v, want xabcd", out.Sigs, err)
	}
}

func TestAPlayerThatIsStoppedIsGone(t *testing.T) {
	for _, c := range []struct{ name, n, kind string }{
		{"an endless loop", "for (;;);", wire.KindTime},
		// Each answer has the time, but not all of them together.
		{"slow answers", "const start = Date.now(); while (Date.now() - start < 100); return 'x';", wire.KindTime},
		{"too much memory", "return 'x'.repeat(1 << 28);", wire.KindMemory},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := noPlayers(t)
			load(t, p, "bad", "_result.n = (challenge) => { "+c.n+" }")
			load(t, p, "good", "_result.n = (challenge) => 'answer'")
			start := time.Now()
			_, err := p.solve(within(t, 300*time.Millisecond), wire.SolveIn{Player: "bad", Ns: []string{"1", "2", "3", "4", "5", "6"}})
			wantKind(t, "solving", err, c.kind)
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("it took %v, want 300 ms", took)
			}
			_, err = solveN(t.Context(), p, "bad", "1")
			wantKind(t, "solving again", err, wire.KindNotLoaded)
			if got, err := solveN(t.Context(), p, "good", "1"); got != "answer" || err != nil {
				t.Errorf("the other player gives %q, %v, want its answer", got, err)
			}
		})
	}
}

func TestAPlayerThatThrowsStays(t *testing.T) {
	p := noPlayers(t)
	load(t, p, "moody", "_result.n = (challenge) => { if (challenge === 'no') throw 'no solutions'; return 'answer'; }")
	_, err := solveN(t.Context(), p, "moody", "no")
	wantKind(t, "a challenge it cannot solve", err, wire.KindScript)
	if err != nil && err.Error() != "no solutions" {
		t.Errorf("the error reads %q, want the player's own text", err)
	}
	if got, err := solveN(t.Context(), p, "moody", "yes"); got != "answer" || err != nil {
		t.Errorf("the next challenge gives %q, %v, want its answer", got, err)
	}
}

func TestAPlayerThatDoesNotLoad(t *testing.T) {
	for _, c := range []struct{ name, script, kind string }{
		{"an endless loop", "for (;;);", wire.KindTime},
		{"an exception", "null.x", wire.KindScript},
		{"too much memory", "'x'.repeat(1 << 28)", wire.KindMemory},
	} {
		p := noPlayers(t)
		load(t, p, "player", "_result.n = (challenge) => 'old'")
		wantKind(t, c.name, p.loadBefore(within(t, 200*time.Millisecond), "player", compiled(t, c.script)), c.kind)
		// Nor does the one before it answer in its place.
		_, err := solveN(t.Context(), p, "player", "1")
		wantKind(t, "solving after "+c.name, err, wire.KindNotLoaded)
	}
}

func TestTheLatestLoadCounts(t *testing.T) {
	p := noPlayers(t)
	for _, answer := range []string{"port", "ejs"} {
		load(t, p, "player", "_result.n = (challenge) => '"+answer+"'")
		if got, err := solveN(t.Context(), p, "player", "1"); got != answer || err != nil {
			t.Errorf("the player gives %q, %v, want %s", got, err, answer)
		}
	}
}

func TestFourPlayersAreLoadedAtMost(t *testing.T) {
	p := noPlayers(t)
	const script = "_result.n = (challenge) => 'answer'"
	for _, name := range []string{"a", "b", "c", "d"} {
		load(t, p, name, script)
	}
	if _, err := solveN(t.Context(), p, "a", "1"); err != nil {
		t.Fatal(err)
	}
	load(t, p, "b", script) // again, which needs no room
	load(t, p, "e", script)
	for _, name := range []string{"c", "a", "b", "d", "e"} {
		_, err := solveN(t.Context(), p, name, "1")
		if name == "c" { // used longest ago
			wantKind(t, "solving with c", err, wire.KindNotLoaded)
		} else if err != nil {
			t.Errorf("solving with %s: %v", name, err)
		}
	}
}

// holdTurn has another engine run script until the test ends, or for 5 s at most.
// On Windows no engine from jsengine.New runs any in the meantime.
func holdTurn(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("engines take turns on Windows only")
	}
	busy, err := jsengine.New(16 << 20)
	if err != nil {
		t.Fatal(err)
	}
	running, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	hold := func(string) string {
		close(running)
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		return ""
	}
	if err := busy.Define("hold", hold); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		if _, err := busy.Eval("hold()"); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		close(release)
		<-done
		busy.Close()
	})
	<-running
}

// Otherwise a player that hangs would hold up a token for longer than Moombox
// waits before it takes the worker for dead.
func TestAStepsTimeRunsWhileItWaitsForItsTurn(t *testing.T) {
	p := noPlayers(t)
	load(t, p, "player", "_result.n = (challenge) => 'answer'")
	holdTurn(t)
	start := time.Now()
	_, err := solveN(within(t, 200*time.Millisecond), p, "player", "1")
	wantKind(t, "solving while another engine has the turn", err, wire.KindTime)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("it took %v, want 200 ms", took)
	}
}

// lateContext ends later than its deadline says, as every context does a little.
type lateContext struct{ context.Context }

func (lateContext) Deadline() (time.Time, bool) { return time.Now(), true }

func TestAStepsTimeIsOverWhenItsContextIsLate(t *testing.T) {
	e, err := jsengine.New(16 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	const busy = "const start = Date.now(); while (Date.now() - start < 3000);"
	if _, err := eval(lateContext{t.Context()}, e, busy); err != jsengine.ErrStopped {
		t.Errorf("a script of 3 s after the end of its step gave %v, want ErrStopped", err)
	}
}

// Such a call could wait for its turn, and nothing would end the wait: Stop has
// come and gone.
func TestNoCallBeginsAfterTheEndOfItsStep(t *testing.T) {
	e, err := jsengine.New(16 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	began := false
	if err := call(within(t, 0), e, func() error { began = true; return nil }); err != jsengine.ErrStopped || began {
		t.Errorf("a call after the end gave %v and began: %v, want ErrStopped and no beginning", err, began)
	}
}

// ejs needs about 10 s for a player of YouTube's. No token waits for that.
func TestPreparingAPlayerTakesNoTurn(t *testing.T) {
	holdTurn(t)
	for _, by := range []string{wire.ByPort, wire.ByEjs} {
		if _, err := preparePlayer(within(t, 2*time.Second), by, synthPlayer); err != nil {
			t.Errorf("%s while another engine has the turn: %v", by, err)
		}
	}
}

// The time of a step can be over in the moment in which its last call ends well.
// That must not end a call of the next one.
func TestAStepsEndDoesNotReachTheNextStep(t *testing.T) {
	e, err := jsengine.New(16 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for i := range 2000 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		if err := call(ctx, e, func() error { cancel(); return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err := eval(within(t, time.Minute), e, "for (let i = 0; i < 100; i++);"); err != nil {
			t.Fatalf("round %d: the next step gives %v", i, err)
		}
	}
}
