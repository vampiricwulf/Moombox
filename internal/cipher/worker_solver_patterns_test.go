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
	players, err := NewPlayers(t.TempDir(), &solverLog{})
	if err != nil {
		t.Fatal(err)
	}
	inSolverBubble(t, func(t *testing.T) {
		test(t, newSolverWorld(t.TempDir(), keptPatterns{players}))
	})
}

func runInPatternWorld(t *testing.T, name string, test func(t *testing.T, w *solverWorld)) {
	t.Run(name, func(t *testing.T) { inPatternWorld(t, test) })
}

// keptPatterns are the patterns where Moombox keeps them.
type keptPatterns struct{ *Players }

func (k keptPatterns) drop(playerID string) { k.dropLearned(playerID) }

// wantPattern checks whether a signature is answered without a worker.
func (w *solverWorld) wantPattern(t *testing.T, when, sig string, want bool) {
	t.Helper()
	w.outageBegins()
	defer w.outageEnds()
	got, err := w.solver.Sig(t.Context(), solverPlayerID, sig)
	if want && (err != nil || got != solverTurned(sig)) {
		t.Errorf("%s: without a worker Sig = %q, %v, want %q", when, got, err, solverTurned(sig))
	}
	if !want && !errors.Is(err, ErrSolverUnavailable) {
		t.Errorf("%s: without a worker Sig = %q, %v, want ErrSolverUnavailable", when, got, err)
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

// Whatever goes wrong with the synthetic signature concerns the pattern alone. The
// player has just answered a real one.
func TestAPatternThatCannotBeLearned(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error // of the synthetic signature
	}{
		{"it does not reproduce the real answer", solverAnswer(solverTurned(syntheticSigChallenge(len(solverSigA) - 1)))},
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

			// A new script may do better.
			w.failing(nil)
			w.youTubeChanges(VariantMain)
			w.somebodyFetches()
			w.wantSig(t, "with a new script", solverSigA)
			w.wantPattern(t, "with a new script", solverSigB, true)
		})
	}
}

// A caller that leaves says nothing about the pattern, nor does a worker that is not there
// or does not have the player any more: the next signature tries again.
func TestAPatternThatWasNotDecided(t *testing.T) {
	inPatternWorld(t, func(t *testing.T, w *solverWorld) {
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
		for _, undecided := range []error{errSolverNoWorker, wire.NewError(wire.KindNotLoaded, "the player is not loaded")} {
			w.failing(func(n solverNote) error {
				if n.doing == "probe" {
					return undecided
				}
				return nil
			})
			w.wantSig(t, "while the pattern cannot be learned", solverSigA)
		}
		w.failing(nil)
		w.wantSig(t, "from the next caller", solverSigA)
		w.wantPattern(t, "after the next caller", solverSigB, true)
	})
}

// A pattern does not say which script it is from. One of the old script would stay beside
// the new one, and answer when there is no worker.
func TestAPatternOfAnOldScript(t *testing.T) {
	inPatternWorld(t, func(t *testing.T, w *solverWorld) {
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
		// The daily question finds a new script while the pattern is being learned.
		time.Sleep(24 * time.Hour)
		w.youTubeChanges(VariantMain)
		w.wantSig(t, "from the old script", solverSigA)
		time.Sleep(time.Minute)
		w.wantDid(t, "after the question", "prepare", "port main#1", "port main#2")
		w.wantPattern(t, "after the change", solverSigB, false)
		w.wantSig(t, "from the new script", solverSigA)
		w.wantPattern(t, "from the new script", solverSigB, true)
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
