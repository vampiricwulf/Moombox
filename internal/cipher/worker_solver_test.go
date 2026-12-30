package cipher

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// The four, in the order in which they are asked.
var solverFour = []string{"port main#1", "port tv#1", "ejs main#1", "ejs tv#1"}

func TestTheOrder(t *testing.T) {
	runInSolverWorld(t, "a signature with a learned pattern", func(t *testing.T, w *solverWorld) {
		w.knowsPattern(solverSigA)
		w.onlySolves()
		w.wantSig(t, "with a pattern", solverSigA)
		w.wantDid(t, "before the pattern", "prepare", solverFour[:2]...)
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
			if got, err := w.solver.N(t.Context(), solverPlayerID, bad); !errors.Is(err, ErrNoSolverAnswers) {
				t.Errorf("the bad challenge gives %q, %v, want ErrNoSolverAnswers", got, err)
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
			if !errors.Is(err, ErrNoSolverAnswers) {
				t.Fatalf("N = %v, want ErrNoSolverAnswers", err)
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
	// A preparation can join a fetch that was under way when the script changed. But what
	// comes twice is taken as it is.
	runInSolverWorld(t, "and the solver gets the old one twice", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.forget()
		w.late = 2
		for range 2 {
			w.wantN(t, "with a new script", "port main#1")
		}
		w.wantDid(t, "with a new script", "fetch", "main", "main")
		w.wantDid(t, "with a new script", "prepare", "port main#1")
		w.restart()
		w.wantN(t, "after a new start", "port main#1")
	})
	runInSolverWorld(t, "and nobody could solve the old one", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && strings.HasSuffix(n.what, "#1") {
				return wire.NewError(wire.KindScript, "no such player")
			}
			return nil
		})
		w.wantStale(t, "at first")
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		if !w.solver.ChallengesSolvable(PlayerURLForID(solverPlayerID)) {
			t.Error("a new script that nobody has tried counts as one that nobody can solve")
		}
		w.wantN(t, "with a new script", "port main#2")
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
	// After a new start nobody knows whether the main one has changed. That is no reason to
	// try again what has failed on it.
	runInSolverWorld(t, "after a new start", func(t *testing.T, w *solverWorld) {
		inTv(t, w)
		w.restart()
		w.wantN(t, "after a new start", "port tv#1")
		w.somebodyFetches()
		w.wantN(t, "after the files have a main script", "port tv#1")
		w.wantDid(t, "after a new start", "recheck", "tv")
		time.Sleep(time.Hour)
		w.wantDid(t, "after a new start", "prepare") // nor is ejs asked for a second opinion
	})
}

func TestNoWorker(t *testing.T) {
	runInSolverWorld(t, "n", func(t *testing.T, w *solverWorld) {
		w.outageBegins()
		start := time.Now()
		_, err := w.n(t)
		wantTook(t, "waiting for a worker", start, time.Minute)
		if !errors.Is(err, ErrSolverUnavailable) || !errors.Is(err, jshost.ErrUnavailable) || !strings.Contains(err.Error(), "exit code 3") {
			t.Errorf("N = %v, want ErrSolverUnavailable and what the host said", err)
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
		if _, err := w.solver.Sig(t.Context(), solverPlayerID, solverSigA+"x"); !errors.Is(err, ErrSolverUnavailable) {
			t.Errorf("a signature without a pattern gives %v, want ErrSolverUnavailable", err)
		}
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
		if !errors.Is(err, ErrSolverUnavailable) || !errors.Is(err, jshost.ErrUnavailable) {
			t.Errorf("a caller without time gets %v, want ErrSolverUnavailable", err)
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
}

// Somebody who renews a refused link has 45 seconds and does not wait for a worker. If the
// link's own player ends them all, such a solve may be the only one that knows why there is
// none, and has to say it. Whoever looks for the player that is to blame goes by that. So a
// solve that has only met the outage gives no reason of its own.
func TestWhoKnowsWhyThereIsNoWorker(t *testing.T) {
	// renews has such a caller ask, and checks what stands behind the text of ErrUnavailable.
	renews := func(t *testing.T, w *solverWorld, when, why string) {
		t.Helper()
		var reported error
		w.solver.OnResult(func(_ string, err error) { reported = err })
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		_, err := w.solver.N(ctx, solverPlayerID, solverN)
		if !errors.Is(err, jshost.ErrUnavailable) || ctx.Err() != nil {
			t.Fatalf("%s: N = %v, want ErrUnavailable in time", when, err)
		}
		if _, says, _ := strings.Cut(err.Error(), jshost.ErrUnavailable.Error()); says != why {
			t.Errorf("%s: N = %v, want %q behind that no worker can be started", when, err, why)
		}
		if reported != err {
			t.Errorf("%s: reported %v, want %v", when, reported, err)
		}
		w.solver.OnResult(nil)
	}
	itEnded := ": " + errSolverGone.Error()
	// ending has every worker end that is to do this.
	ending := func(doing string) func(n solverNote) error {
		return func(n solverNote) error {
			if n.doing == doing {
				time.Sleep(730 * time.Millisecond)
				return errSolverGone
			}
			return nil
		}
	}
	runInSolverWorld(t, "its player ends every worker that prepares it", func(t *testing.T, w *solverWorld) {
		w.failing(ending("prepare"))
		renews(t, w, "the first one", itEnded)
		time.Sleep(3 * time.Minute)
		renews(t, w, "one that finds the player left alone", itEnded)
	})
	// Its preparation has begun when none could be started anyway. So it can be somebody
	// else who ends them.
	runInSolverWorld(t, "its player has met them in an outage", func(t *testing.T, w *solverWorld) {
		w.failing(ending("prepare"))
		w.outageBegins()
		patient := solverGo(t, func() { _, _ = w.n(t) })
		synctest.Wait()
		w.outageEnds()
		renews(t, w, "then", "")
		<-patient
	})
	// The first way fails, and at the same time an outage begins.
	for name, c := range map[string]struct {
		times int // how often a worker is asked before that
		err   error
		why   string
	}{
		"the worker has ended over it twice": {2, fmt.Errorf("%w: panic: f(%s) = %q", jshost.ErrGone, solverN, "S0LVED"), ": the script worker ended: panic: f(…) = …"},
		"it had to be killed":                {1, wire.NewError(wire.KindTime, "no answer to solve in 25s"), ": no answer to solve in 25s"},
		"it was an odd challenge":            {1, wire.NewError(wire.KindScript, "no solutions"), ""},
	} {
		runInSolverWorld(t, name, func(t *testing.T, w *solverWorld) {
			asked := 0
			w.failing(func(n solverNote) error {
				if n.doing != "solve" {
					return nil
				}
				if asked++; asked == c.times {
					w.outageBegins()
				}
				return c.err
			})
			renews(t, w, "then", c.why)
		})
	}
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
			if _, err := w.n(t); !errors.Is(err, ErrPlayerJSFetch) || errors.Is(err, ErrNoSolverAnswers) {
				t.Errorf("N = %v, want ErrPlayerJSFetch", err)
			}
			w.wantDid(t, "within ten minutes", "fetch", "main", "tv")
		}
		time.Sleep(time.Second)
		w.failing(nil)
		w.wantN(t, "after ten minutes", "port main#1")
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
}

// Others set limits, too: the HTTP client, the host. They end with the same errors as the
// caller's time, and whoever looks for these means the caller's.
func TestSomebodyElsesDeadline(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" {
				return fmt.Errorf("%w: %w", jshost.ErrUnavailable, context.DeadlineExceeded)
			}
			return nil
		})
		if _, err := w.n(t); !errors.Is(err, ErrSolverUnavailable) || !errors.Is(err, jshost.ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("N = %v, want ErrSolverUnavailable, and nothing that passes for the end of the caller's time", err)
		}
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
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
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
	runInSolverWorld(t, "it outlasts the solve", func(t *testing.T, w *solverWorld) {
		var reported []error
		w.solver.OnResult(func(_ string, err error) { reported = append(reported, err) })
		over := time.Now().Add(35 * time.Second)
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && time.Now().Before(over) {
				return errSolverGone
			}
			return nil
		})
		_, err := w.n(t)
		if !errors.Is(err, ErrSolverUnavailable) || !errors.Is(err, jshost.ErrUnavailable) || errors.Is(err, ErrNoSolverAnswers) || !strings.Contains(err.Error(), "exit code 3") {
			t.Errorf("N = %v, want ErrSolverUnavailable and what the host said", err)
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
	// Solves of this player begin with ejs, and the first thing to do is to load it.
	runInSolverWorld(t, "it is over the loading", func(t *testing.T, w *solverWorld) {
		w.onlySolves("ejs main#1")
		w.wantN(t, "at first", "ejs main#1")
		w.restart()
		over := time.Now().Add(5 * time.Second)
		w.failing(func(n solverNote) error {
			if (n.doing == "prepare" || n.doing == "load") && time.Now().Before(over) {
				return errSolverGone
			}
			return nil
		})
		if _, err := w.solver.run.PreparePlayer(t.Context(), wire.ByPort, []byte("something else")); !errors.Is(err, jshost.ErrGone) {
			t.Fatalf("the workers end with %v, want ErrGone", err)
		}
		w.forget()
		w.wantN(t, "during the trouble", "ejs tv#1")
		w.wantDid(t, "during the trouble", "load", "ejs main#1", "ejs main#1", "ejs tv#1")
		w.wantN(t, "after it", "ejs main#1") // which was not at fault
	})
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

// What has failed with an old script is no reason to leave the new one alone.
func TestARefusalDoesNotHitANewScript(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && n.what == "port main#1" {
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

func TestAWorkerThatLeft(t *testing.T) {
	for _, folder := range []bool{true, false} {
		t.Run(fmt.Sprintf("8 callers, it ends while it works for them, with a folder: %v", folder), func(t *testing.T) {
			inSolverBubble(t, func(t *testing.T) {
				dir := ""
				if folder {
					dir = t.TempDir()
				}
				w := newSolverWorld(dir, &solverSpecs{})
				w.wantN(t, "at first", "port main#1")
				w.forget()
				end := time.Now().Add(time.Second)
				w.failing(func(n solverNote) error {
					if left := time.Until(end); n.doing == "solve" && left > 0 {
						time.Sleep(left)
						return jshost.ErrGone
					}
					return nil
				})
				w.burst(t, 8, "port main#1")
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
	runInSolverWorld(t, "it is made anew", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.restart()
		stored := w.file(t, VariantMain)
		stored.Code = append([]byte("damaged "), stored.Code...)
		w.solver.store.Put(solverPlayerID, VariantMain, stored)
		w.forget()
		w.wantN(t, "with a damaged file", "port main#1")
		w.wantDid(t, "with a damaged file", "load", "damaged port main#1", "port main#1")
		w.wantDid(t, "with a damaged file", "prepare", "port main#1")
		w.restart()
		w.forget()
		w.wantN(t, "after a new start", "port main#1")
		w.wantDid(t, "after a new start", "load", "port main#1")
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
	runInSolverWorld(t, "no worker to load it", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.restart()
		w.failing(func(n solverNote) error {
			if n.doing == "load" || n.doing == "prepare" { // so nothing takes its place, if it goes
				return errSolverNoWorker
			}
			return nil
		})
		if _, err := w.n(t); !errors.Is(err, ErrSolverUnavailable) {
			t.Errorf("N = %v, want ErrSolverUnavailable", err)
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
	runInSolverWorld(t, "one address for both scripts", func(t *testing.T, w *solverWorld) {
		const player = "75013312" + tclIDSuffix // variantOverrides
		w.onlySolves()
		if _, err := w.solver.N(t.Context(), player, solverN); !errors.Is(err, ErrNoSolverAnswers) {
			t.Errorf("N = %v, want ErrNoSolverAnswers", err)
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
		want("after an n", false, ErrNoSolverAnswers)
		w.wantSig(t, "a signature", solverSigA)
		want("after a signature", false)
		if err := w.solver.Check(t.Context(), player); !errors.Is(err, ErrNoSolverAnswers) {
			t.Errorf("Check = %v, want ErrNoSolverAnswers", err)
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
		want("a player that nobody solves", ErrNoSolverAnswers)
		w.wantStale(t, "while all four are refused")
		want("a solve that met only refusals", ErrNoSolverAnswers)
		w.wantSig(t, "from the pattern again", solverSigA)
		want("an answer from the pattern while all four are refused")

		time.Sleep(10 * time.Minute)
		if err := w.solver.Check(t.Context(), PlayerURLForID(solverPlayerID)); !errors.Is(err, ErrNoSolverAnswers) {
			t.Errorf("Check = %v, want ErrNoSolverAnswers", err)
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
				if err := w.solver.Check(t.Context(), player); !errors.Is(err, ErrNoSolverAnswers) {
					t.Errorf("Check with a player that fails on every %s = %v, want ErrNoSolverAnswers", failing, err)
				}
			})
		}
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

// YouTube has a new player every few days, and Moombox runs for months.
func TestOnlySoManyPlayersAreRemembered(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		for i := range 40 {
			if _, err := w.solver.N(t.Context(), fmt.Sprintf("%08x", 0xa0000000+i), solverN); err != nil {
				t.Errorf("N of player %d: %v", i, err)
			}
		}
		synctest.Wait()
		if n := len(w.solver.players); n > solverPlayers {
			t.Errorf("%d players are remembered, want %d at most", n, solverPlayers)
		}
	})
}

// With more players in use than the worker has room for, one can be gone again before it
// is asked. That must not look like a player that does not work.
func TestMorePlayersThanTheWorkerHasRoomFor(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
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
