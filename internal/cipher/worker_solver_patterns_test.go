package cipher

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// inPatternWorld runs a test in a bubble with patterns that are kept where Moombox keeps
// them. They are made outside of it, because a goroutine of theirs never ends.
func inPatternWorld(t *testing.T, test func(t *testing.T, w *solverWorld)) {
	patterns := newKeptPatterns(t, t.TempDir())
	inSolverBubble(t, func(t *testing.T) {
		test(t, newSolverWorld(t.TempDir(), patterns))
	})
}

func runInPatternWorld(t *testing.T, name string, test func(t *testing.T, w *solverWorld)) {
	t.Run(name, func(t *testing.T) { inPatternWorld(t, test) })
}

// keptPatterns are the patterns where Moombox keeps them.
type keptPatterns struct{ *GojaResolver }

func newKeptPatterns(t *testing.T, dir string) keptPatterns {
	t.Helper()
	patterns, err := NewGojaResolver(dir, &solverLog{})
	if err != nil {
		t.Fatal(err)
	}
	return keptPatterns{patterns}
}

func (k keptPatterns) drop(playerID string) { k.InvalidateSolver(playerURLForID(playerID)) }

// wantPattern checks whether a signature is answered without a worker.
func (w *solverWorld) wantPattern(t *testing.T, when, sig string, want bool) {
	t.Helper()
	w.outageBegins()
	defer w.outageEnds()
	got, err := w.solver.Sig(t.Context(), solverPlayerID, sig)
	if want && (err != nil || got != solverTurned(sig)) {
		t.Errorf("%s: without a worker Sig = %q, %v, want %q", when, got, err, solverTurned(sig))
	}
	if !want && !errors.Is(err, ErrSidecarUnavailable) {
		t.Errorf("%s: without a worker Sig = %q, %v, want ErrSidecarUnavailable", when, got, err)
	}
}

func TestAPatternIsLearnedOncePerLength(t *testing.T) {
	inPatternWorld(t, func(t *testing.T, w *solverWorld) {
		for range 2 {
			w.wantSig(t, "with a worker", solverSigA)
			w.wantSig(t, "with a worker", solverSigB)
		}
		w.wantDid(t, "with signatures of one length", "probe", "port main#1")
		w.wantDid(t, "with signatures of one length", "solve", "port main#1", "port main#1", "port main#1", "port main#1")
		w.wantPattern(t, "of that length", solverSigB, true)
		w.wantPattern(t, "of another length", solverSigB+"x", false)
		w.wantSig(t, "with a worker", solverSigB+"x")
		w.wantDid(t, "with another length", "probe", "port main#1", "port main#1")
		w.wantPattern(t, "of the other length", solverSigA+"y", true)
	})
}

func TestAPatternOutlivesARestart(t *testing.T) {
	dir := t.TempDir()
	first, second := newKeptPatterns(t, dir), newKeptPatterns(t, dir)
	inSolverBubble(t, func(t *testing.T) {
		w := newSolverWorld(t.TempDir(), first)
		w.wantSig(t, "with a worker", solverSigA)
		w = newSolverWorld(t.TempDir(), second)
		w.wantPattern(t, "after a new start", solverSigB, true)
	})
}

// A pattern goes with the player's other files, and is learned again afterwards.
func TestADroppedPatternIsLearnedAgain(t *testing.T) {
	inPatternWorld(t, func(t *testing.T, w *solverWorld) {
		w.wantSig(t, "with a worker", solverSigA)
		w.patterns.drop(solverPlayerID)
		w.wantPattern(t, "after the player's files are dropped", solverSigB, false)
		w.wantSig(t, "with a worker again", solverSigA)
		w.wantPattern(t, "after another signature", solverSigB, true)
	})
}

// Whatever goes wrong with the synthetic signature concerns the pattern alone. The
// player has just answered a real one.
func TestAPatternThatCannotBeLearned(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error // of the synthetic signature
	}{
		{"it does not reproduce the real answer", solverAnswer(solverTurned(syntheticSigChallenge(len(solverSigA) - 1)))},
		{"it would leave the signature", solverAnswer(syntheticSigChallenge(len(solverSigA) + 5))},
		{"no answer", solverAnswer("")},
		{"the script fails", wire.NewError(wire.KindScript, "no solutions")},
		{"it takes too long", wire.NewError(wire.KindTime, "solving did not finish")},
		{"the worker ends", jshost.ErrGone},
	} {
		runInPatternWorld(t, c.name, func(t *testing.T, w *solverWorld) {
			w.wantN(t, "at first", "port main#1")
			time.Sleep(time.Hour) // so that a failure of the player would ask YouTube
			w.failing(func(n solverNote) error {
				if n.doing == "probe" {
					return c.err
				}
				return nil
			})
			var reports []error
			w.solver.OnResult(func(_ string, err error) { reports = append(reports, err) })
			w.forget()
			for range 2 {
				w.wantSig(t, "with a worker", solverSigA)
				w.wantSig(t, "with a worker", solverSigB)
			}
			w.wantDid(t, "with four signatures", "probe", "port main#1")
			w.wantDid(t, "with four signatures", "recheck")
			w.wantDid(t, "with four signatures", "prepare")
			if len(reports) != 4 || errors.Join(reports...) != nil {
				t.Errorf("reported %v, want four answers", reports)
			}
			if lines := w.log.aboveDebug(); len(lines) > 0 {
				t.Errorf("the log says %q, want nothing", lines)
			}
			w.wantPattern(t, "after four signatures", solverSigB, false)
		})
	}
}

// A caller that leaves, and a worker that does, say nothing about the pattern: the next
// signature tries again.
func TestAPatternThatWasNotDecided(t *testing.T) {
	runInPatternWorld(t, "the caller leaves", func(t *testing.T, w *solverWorld) {
		ctx, cancel := context.WithCancel(t.Context())
		w.failing(func(n solverNote) error {
			if n.doing == "probe" {
				cancel()
				time.Sleep(time.Second)
			}
			return nil
		})
		got, err := w.solver.Sig(ctx, solverPlayerID, solverSigA)
		if err != nil || got != solverTurned(solverSigA) {
			t.Errorf("Sig = %q, %v, want the answer that was there already", got, err)
		}
		w.wantPattern(t, "after a caller that left", solverSigB, false)
		w.failing(nil)
		w.wantSig(t, "from the next caller", solverSigA)
		w.wantPattern(t, "after the next caller", solverSigB, true)
	})
	for name, err := range map[string]error{
		"no worker can be started":     errSolverNoWorker,
		"the player is not loaded now": wire.NewError(wire.KindNotLoaded, "the player is not loaded"),
	} {
		runInPatternWorld(t, name, func(t *testing.T, w *solverWorld) {
			w.failing(func(n solverNote) error {
				if n.doing == "probe" {
					return err
				}
				return nil
			})
			w.wantSig(t, "at first", solverSigA)
			w.failing(nil)
			w.wantSig(t, "later", solverSigA)
			w.wantPattern(t, "later", solverSigB, true)
		})
	}
}

// A pattern does not say which script it is from. One of the old script would stay beside
// the new one, and answer when there is no worker.
func TestAPatternOfAnOldScript(t *testing.T) {
	// changing has the daily question find a new script, a second after the answer to sig.
	changing := func(t *testing.T, w *solverWorld, sig string) {
		t.Helper()
		time.Sleep(24 * time.Hour)
		w.youTubeChanges(VariantMain)
		w.wantSig(t, "from the old script", sig)
		time.Sleep(time.Minute)
		w.wantDid(t, "after the question", "prepare", "port main#1", "port main#2")
	}
	runInPatternWorld(t, "it is being learned when the script changes", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.failing(func(n solverNote) error {
			switch n.doing {
			case "recheck":
				time.Sleep(time.Second)
			case "probe":
				time.Sleep(2 * time.Second)
			}
			return nil
		})
		changing(t, w, solverSigA)
		w.wantPattern(t, "after the change", solverSigB, false)
		w.wantSig(t, "from the new script", solverSigA)
		w.wantPattern(t, "from the new script", solverSigB, true)
	})
	runInPatternWorld(t, "it could not be learned from the old one", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "probe" && n.what == "port main#1" {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.wantSig(t, "at first", solverSigA)
		changing(t, w, solverSigA)
		w.wantSig(t, "from the new script", solverSigA)
		w.wantDid(t, "in the end", "probe", "port main#1", "port main#2")
		w.wantPattern(t, "from the new script", solverSigB, true)
	})
}

// An answer to somebody who has gone helps nobody, and the end of its time is what a
// caller has to hear.
func TestAnEndedCallerGetsNoPattern(t *testing.T) {
	inPatternWorld(t, func(t *testing.T, w *solverWorld) {
		w.wantSig(t, "with a worker", solverSigA)
		w.forget()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got, err := w.solver.Sig(ctx, solverPlayerID, solverSigB); err != context.Canceled {
			t.Errorf("with a worker: Sig = %q, %v, want the context's error", got, err)
		}
		w.outageBegins()
		if got, err := w.solver.Sig(ctx, solverPlayerID, solverSigB); err != context.Canceled {
			t.Errorf("without one: Sig = %q, %v, want the context's error", got, err)
		}
		w.outageEnds()
		w.wantDid(t, "for a caller that has gone", "solve")

		// Its time can also end while the solve goes on.
		w.failing(func(n solverNote) error {
			time.Sleep(time.Second)
			return wire.NewError(wire.KindScript, "no solutions")
		})
		ctx, cancel = context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		if got, err := w.solver.Sig(ctx, solverPlayerID, solverSigB); err != context.DeadlineExceeded {
			t.Errorf("with half a second: Sig = %q, %v, want the context's error", got, err)
		}
	})
}

// Those who come while the pattern is being learned have their answers already.
func TestABurstOfSignaturesLearnsOnce(t *testing.T) {
	inPatternWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			switch n.doing {
			case "solve":
				time.Sleep(10 * time.Millisecond)
			case "probe":
				time.Sleep(time.Minute)
			}
			return nil
		})
		start := time.Now()
		var all []chan struct{}
		took := make(chan time.Duration, 8)
		for range 8 {
			all = append(all, solverGo(t, func() {
				w.wantSig(t, "in a burst", solverSigA)
				took <- time.Since(start)
			}))
		}
		for _, done := range all {
			<-done
		}
		close(took)
		waited := 0
		for d := range took {
			if d > time.Second {
				waited++
			}
		}
		if waited != 1 {
			t.Errorf("%d of 8 callers wait for the pattern, want one", waited)
		}
		w.wantDid(t, "in a burst", "probe", "port main#1")
		w.failing(nil)
		w.wantPattern(t, "after a burst", solverSigB, true)
	})
}

// A signature is at most some hundred characters long. The synthetic one would be as
// long as whatever somebody asks for.
func TestNoPatternForWhatIsNoSignature(t *testing.T) {
	inPatternWorld(t, func(t *testing.T, w *solverWorld) {
		w.wantSig(t, "with a very long one", strings.Repeat("0123456789", 200))
		w.wantDid(t, "with a very long one", "probe")
	})
}
