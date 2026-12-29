package cipher

import (
	"context"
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

// linkRefused is what happens when YouTube refuses a link of the player: the solver hears
// of it, and the learned patterns go.
func (w *solverWorld) linkRefused() {
	w.solver.LinkRefused(PlayerURLForID(solverPlayerID))
	w.patterns.drop(solverPlayerID)
}

// asked returns the challenges that somebody had to answer, in order.
func (w *solverWorld) asked(who string) []string {
	synctest.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	var challenges []string
	for _, n := range w.notes {
		if n.doing == "solve" && n.what == who {
			challenges = append(challenges, n.challenge)
		}
	}
	return challenges
}

// ejsAgrees has ejs's version of a player give the port's answers. For signatures it does
// so by itself.
func ejsAgrees(n solverNote) error {
	script, ejs := strings.CutPrefix(n.what, "ejs ")
	if n.doing == "solve" && ejs && n.challenge != solverSigA {
		return solverAnswer(n.challenge + " by port " + script)
	}
	return nil
}

// slowRechecks has YouTube take its time to say whether a script has changed.
func slowRechecks(takes map[string]time.Duration) func(n solverNote) error {
	return func(n solverNote) error {
		if n.doing == "recheck" {
			time.Sleep(takes[n.what])
		}
		return nil
	}
}

func TestARefusedLinkKeepsThePlayer(t *testing.T) {
	runInSolverWorld(t, "its script is still the current one", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.forget()
		w.linkRefused()
		w.wantDid(t, "without a solve", "recheck")
		w.burst(t, 8, "port main#1")
		w.wantN(t, "later", "port main#1")
		w.wantDid(t, "after a refused link", "recheck", "main")
		w.wantDid(t, "after a refused link", "fetch")
		w.wantDid(t, "after a refused link", "prepare")
	})
	runInSolverWorld(t, "its script is another one", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.linkRefused()
		w.forget()
		w.wantN(t, "after a refused link", "port main#2")
		w.wantDid(t, "after a refused link", "recheck", "main")
		w.wantDid(t, "after a refused link", "prepare", "port main#2")
		w.wantDid(t, "after a refused link", "solve", "port main#2")
	})
	runInSolverWorld(t, "its script is another one, and the clock has been set back", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.clockGoesBack(time.Hour) // so YouTube's last word has yet to come
		w.youTubeChanges(VariantMain)
		w.linkRefused()
		w.wantN(t, "after a refused link", "port main#2")
	})
	runInSolverWorld(t, "its script is another one, and ejs had to do the old one", func(t *testing.T, w *solverWorld) {
		w.onlySolves("ejs main#1")
		w.wantN(t, "at first", "ejs main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.onlySolves("port main#2")
		w.linkRefused()
		w.forget()
		w.wantN(t, "after a refused link", "port main#2")
		w.wantDid(t, "after a refused link", "prepare", "port main#2")
		w.wantDid(t, "after a refused link", "solve", "port main#2")
	})
	runInSolverWorld(t, "the solver has not met it since the start", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.restart()
		w.linkRefused()
		w.forget()
		w.wantN(t, "after a refused link", "port main#1")
		w.wantDid(t, "after a refused link", "recheck", "main")
		w.wantDid(t, "after a refused link", "prepare")
	})
	runInSolverWorld(t, "it uses its tv script", func(t *testing.T, w *solverWorld) {
		w.onlySolves("port tv#1")
		w.wantN(t, "at first", "port tv#1")
		time.Sleep(time.Hour)
		w.linkRefused()
		w.forget()
		w.wantN(t, "after a refused link", "port tv#1")
		w.wantDid(t, "after a refused link", "recheck", "tv")
		w.wantDid(t, "after a refused link", "prepare")
	})
	runInSolverWorld(t, "an address of no player", func(t *testing.T, w *solverWorld) {
		for _, address := range []string{"", "https://www.youtube.com/watch?v=jNQXAC9IVRw"} {
			w.solver.LinkRefused(address)
		}
		if n := len(w.solver.players); n > 0 {
			t.Errorf("%d players are remembered, want none", n)
		}
	})
}

// YouTube's servers do not agree about dates. An old script can come under the date of the
// new one, and that would confirm it for ever. After a refused link YouTube has to send the
// script. It has 3 MB, so that is not for every link.
func TestAScriptUnderTheWrongDate(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(ejsAgrees)
		w.oneDate = true
		w.wantN(t, "at first", "port main#1")
		w.youTubeChanges(VariantMain)
		time.Sleep(time.Hour)
		w.linkRefused()
		w.wantN(t, "after a refused link", "port main#2")
		for range 12 {
			time.Sleep(10 * time.Minute)
			w.linkRefused()
			w.wantN(t, "after another one", "port main#2")
		}
		whole := 0
		for _, n := range w.notes {
			if n.doing == "recheck" && n.challenge == "" {
				whole++
			}
		}
		if whole != 3 {
			t.Errorf("YouTube had to send the script %d times in two hours, want 3", whole)
		}
	})
}

// Ten links that are refused within a second are one event.
func TestManyRefusedLinks(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		w.failing(ejsAgrees)
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		for range 10 {
			w.linkRefused()
			w.wantN(t, "within a second", "port main#1")
			time.Sleep(100 * time.Millisecond)
		}
		w.wantDid(t, "within a second", "recheck", "main")
		time.Sleep(58 * time.Second)
		w.linkRefused()
		w.wantN(t, "within a minute", "port main#1")
		w.wantDid(t, "within a minute", "recheck", "main")
		time.Sleep(2 * time.Second)
		w.linkRefused()
		w.wantN(t, "after a minute", "port main#1")
		w.wantDid(t, "after a minute", "recheck", "main", "main")
	})
}

// Somebody who renews a refused link has other things to do in its 10 to 45 seconds.
func TestNobodyWaitsLongForYouTubesWord(t *testing.T) {
	runInSolverWorld(t, "it comes too late", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.failing(slowRechecks(map[string]time.Duration{VariantMain: 30 * time.Second}))
		w.linkRefused()
		w.forget()
		start := time.Now()
		first := solverGo(t, func() {
			w.wantN(t, "from the first one", "port main#1")
			wantTook(t, "the first one", start, 5*time.Second)
		})
		time.Sleep(3 * time.Second)
		w.wantN(t, "from one that comes later", "port main#1")
		wantTook(t, "both", start, 5*time.Second)
		<-first
		w.wantN(t, "from one that comes after five seconds", "port main#1")
		wantTook(t, "all three", start, 5*time.Second)
		time.Sleep(30 * time.Second)
		w.wantN(t, "after its word", "port main#2")
		w.wantDid(t, "in the end", "recheck", "main")
	})
	// Five seconds in all, whatever comes up on the way of a solve.
	for _, main := range []time.Duration{4 * time.Second, 6 * time.Second, 30 * time.Second} {
		runInSolverWorld(t, fmt.Sprintf("a solve needs it for both scripts, and main's takes %v", main), func(t *testing.T, w *solverWorld) {
			const bad, odd = "aBadChallenge_16", "anOddChallenge16"
			w.failing(func(n solverNote) error {
				if n.doing == "solve" && n.challenge == bad {
					return wire.NewError(wire.KindScript, "no solutions")
				}
				return nil
			})
			if _, err := w.solver.N(t.Context(), solverPlayerID, bad); !errors.Is(err, ErrPlayerJSStale) {
				t.Errorf("the bad challenge gives %v, want ErrPlayerJSStale", err)
			}
			// Now both scripts are loaded, as ejs has prepared them.
			time.Sleep(time.Hour)
			slowly := slowRechecks(map[string]time.Duration{VariantMain: main, VariantTV: 30 * time.Second})
			w.failing(func(n solverNote) error {
				if n.doing == "solve" && strings.HasSuffix(n.what, "main#1") {
					return wire.NewError(wire.KindScript, "no solutions")
				}
				return slowly(n)
			})
			w.linkRefused()
			start := time.Now()
			if got, err := w.solver.N(t.Context(), solverPlayerID, odd); err != nil || got != odd+" by ejs tv#1" {
				t.Errorf("the odd challenge gives %q, %v, want the answer of ejs tv#1", got, err)
			}
			wantTook(t, "a solve with two questions", start, 5*time.Second)
			time.Sleep(time.Minute)
			w.wantDid(t, "in the end", "recheck", "main", "tv") // for the next ones
		})
	}
	for _, refused := range []bool{true, false} {
		runInSolverWorld(t, fmt.Sprintf("the player fails on the challenge, and a link was refused: %v", refused), func(t *testing.T, w *solverWorld) {
			w.wantN(t, "at first", "port main#1")
			time.Sleep(time.Hour)
			w.youTubeChanges(VariantMain)
			slowly := slowRechecks(map[string]time.Duration{VariantMain: 30 * time.Second})
			w.failing(func(n solverNote) error {
				if n.doing == "solve" && n.what == "port main#1" {
					return wire.NewError(wire.KindScript, "no solutions")
				}
				return slowly(n)
			})
			if refused {
				w.linkRefused()
			}
			start := time.Now()
			w.wantN(t, "from the next way", "port tv#1")
			wantTook(t, "a solve whose first way fails", start, 5*time.Second)
			time.Sleep(30 * time.Second)
			w.wantN(t, "after its word", "port main#2")
			w.wantDid(t, "in the end", "recheck", "main")
		})
	}
	// Then nobody has tried the new script yet, and it must not count as one that nobody can
	// solve.
	runInSolverWorld(t, "it comes when the solve is at its last way", func(t *testing.T, w *solverWorld) {
		w.onlySolves("ejs main#1")
		w.wantN(t, "at first", "ejs main#1") // so solves begin with ejs
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.log.lines = nil
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "recheck":
				time.Sleep(8 * time.Second)
			case n.doing == "prepare" && n.what == "ejs tv#1":
				time.Sleep(10 * time.Second)
			case n.doing == "solve" && strings.HasSuffix(n.what, "#1"):
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.wantStale(t, "with the old script")
		if !w.solver.ChallengesSolvable(PlayerURLForID(solverPlayerID)) {
			t.Error("the player counts as one that nobody can solve")
		}
		if lines := w.log.aboveDebug(); len(lines) > 0 {
			t.Errorf("the log says %q, want nothing", lines)
		}
		w.wantN(t, "with the new script", "port main#2")
	})
	for _, fails := range []bool{false, true} {
		runInSolverWorld(t, fmt.Sprintf("its caller's time ends first, and the player fails: %v", fails), func(t *testing.T, w *solverWorld) {
			w.wantN(t, "at first", "port main#1")
			time.Sleep(time.Hour)
			slowly := slowRechecks(map[string]time.Duration{VariantMain: 30 * time.Second})
			w.failing(func(n solverNote) error {
				if fails && n.doing == "solve" {
					return wire.NewError(wire.KindScript, "no solutions")
				}
				return slowly(n)
			})
			if !fails {
				w.linkRefused()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			start := time.Now()
			if _, err := w.solver.N(ctx, solverPlayerID, solverN); err != context.DeadlineExceeded {
				t.Errorf("N = %v, want the context's error and nothing else", err)
			}
			wantTook(t, "a caller with 2 s", start, 2*time.Second)
			w.wantDid(t, "for a caller that has gone", "prepare", "port main#1") // and no other way
		})
	}
	runInSolverWorld(t, "YouTube cannot be reached", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.failing(func(n solverNote) error {
			if n.doing == "recheck" {
				return fmt.Errorf("%w: connection reset", ErrPlayerJSFetch)
			}
			return ejsAgrees(n)
		})
		w.linkRefused()
		for range 2 {
			w.wantN(t, "without YouTube", "port main#1")
		}
		w.wantDid(t, "without YouTube", "recheck", "main")
		time.Sleep(10 * time.Minute)
		w.youTubeChanges(VariantMain)
		w.failing(nil)
		w.wantN(t, "ten minutes later", "port main#2") // it still has to say something
	})
	// YouTube needs no worker for its word. So a solve goes on waiting in an outage.
	runInSolverWorld(t, "without a worker", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.failing(slowRechecks(map[string]time.Duration{VariantMain: 2 * time.Second}))
		w.outageBegins()
		w.linkRefused()
		start := time.Now()
		outage := solverGo(t, func() { time.Sleep(20 * time.Second); w.outageEnds() })
		w.wantN(t, "after the outage", "port main#1")
		wantTook(t, "waiting for a worker", start, 20*time.Second)
		<-outage
	})
}

// Whatever YouTube says, or does not say, and whatever the clock says: one question is
// enough.
func TestNobodyAsksYouTubeWithoutEnd(t *testing.T) {
	for name, c := range map[string]struct {
		happens func(w *solverWorld)
		breaks  bool // the question ends with a panic
	}{
		"the clock is set back after a refused link":  {func(w *solverWorld) { w.linkRefused(); w.clockGoesBack(2 * time.Hour) }, false},
		"the clock is set back before a refused link": {func(w *solverWorld) { w.clockGoesBack(2 * time.Hour); w.linkRefused() }, false},
		"the question breaks off":                     {func(w *solverWorld) { w.linkRefused() }, true},
	} {
		for _, fails := range []bool{false, true} {
			runInSolverWorld(t, fmt.Sprintf("%s, and the player fails: %v", name, fails), func(t *testing.T, w *solverWorld) {
				w.wantN(t, "at first", "port main#1")
				time.Sleep(time.Hour)
				w.failing(func(n solverNote) error {
					switch {
					case n.doing == "recheck":
						time.Sleep(50 * time.Millisecond)
						if c.breaks {
							panic("a bug")
						}
					case fails && n.doing == "solve" && n.what == "port main#1":
						return wire.NewError(wire.KindScript, "no solutions")
					}
					return nil
				})
				c.happens(w)
				ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
				defer cancel()
				want := solverN + " by port main#1"
				if fails {
					want = solverN + " by port tv#1"
				}
				for range 2 {
					if got, err := w.solver.N(ctx, solverPlayerID, solverN); err != nil || got != want {
						t.Errorf("N = %q, %v, want %q", got, err, want)
					}
				}
				w.wantDid(t, "in two solves", "recheck", "main")
			})
		}
	}
}

func TestTheSecondOpinion(t *testing.T) {
	runInSolverWorld(t, "ejs agrees", func(t *testing.T, w *solverWorld) {
		w.failing(ejsAgrees)
		// The last four count, and one that comes again counts once.
		for _, i := range []int{1, 2, 3, 4, 4, 0, 4} {
			if i == 0 {
				w.wantSig(t, "at first", solverSigA)
				continue
			}
			n := fmt.Sprintf("nChallenge_no%d_x", i)
			if got, err := w.solver.N(t.Context(), solverPlayerID, n); err != nil || got != n+" by port main#1" {
				t.Errorf("N = %q, %v, want the answer of port main#1", got, err)
			}
		}
		w.solver.OnResult(func(_ string, err error) { t.Errorf("a second opinion is reported: %v", err) })
		w.linkRefused()
		w.forget()
		time.Sleep(time.Minute - time.Second)
		w.wantDid(t, "within a minute", "fetch")
		time.Sleep(time.Second)
		w.wantDid(t, "after a minute", "fetch", "main")
		w.wantDid(t, "after a minute", "prepare", "ejs main#1")
		got := w.asked("ejs main#1")
		slices.Sort(got)
		if want := []string{solverSigA, "nChallenge_no2_x", "nChallenge_no3_x", "nChallenge_no4_x"}; !slices.Equal(got, want) {
			t.Errorf("ejs was asked %q, want %q", got, want)
		}

		// Nothing changes, and it is not asked again, also when the player has been loaded
		// again since.
		w.solver.OnResult(nil)
		w.workerEnds()
		w.wantN(t, "after a second opinion", "port main#1")
		if by := w.file(t, VariantMain).By; by != wire.ByPort {
			t.Errorf("the folder has the player from %s, want the port's", by)
		}
		time.Sleep(time.Hour)
		w.linkRefused()
		w.wantN(t, "after another refused link", "port main#1")
		time.Sleep(time.Hour)
		w.wantDid(t, "after another refused link", "prepare", "ejs main#1")
		if lines := w.log.aboveDebug(); len(lines) > 0 {
			t.Errorf("the log says %q, want nothing", lines)
		}
	})
	runInSolverWorld(t, "the port has not answered anything since the start", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.restart()
		w.forget()
		w.linkRefused()
		time.Sleep(time.Hour)
		w.wantDid(t, "after a refused link", "fetch")
	})
	runInSolverWorld(t, "ejs has been answering already", func(t *testing.T, w *solverWorld) {
		w.onlySolves("ejs main#1")
		w.wantN(t, "at first", "ejs main#1")
		w.forget()
		w.linkRefused()
		time.Sleep(time.Hour)
		w.wantDid(t, "after a refused link", "fetch")
	})
	runInSolverWorld(t, "nobody waits for it", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && n.what == "ejs main#1" {
				time.Sleep(20 * time.Second)
			}
			return ejsAgrees(n)
		})
		w.wantN(t, "at first", "port main#1")
		w.linkRefused()
		time.Sleep(70 * time.Second)
		w.wantDid(t, "while ejs prepares", "prepare", "port main#1", "ejs main#1")
		w.linkRefused() // which starts no other one
		start := time.Now()
		w.burst(t, 8, "port main#1")
		wantTook(t, "a burst while ejs prepares", start, 0)
		time.Sleep(time.Hour)
		w.wantDid(t, "in the end", "prepare", "port main#1", "ejs main#1")
	})
	runInSolverWorld(t, "a solve needs ejs meanwhile", func(t *testing.T, w *solverWorld) {
		const odd = "anOddChallenge16"
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "prepare" && n.what == "ejs main#1":
				time.Sleep(20 * time.Second)
			case n.doing == "solve" && n.challenge == odd && strings.HasPrefix(n.what, "port"):
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.wantN(t, "at first", "port main#1")
		w.linkRefused()
		time.Sleep(70 * time.Second)
		start := time.Now()
		if got, err := w.solver.N(t.Context(), solverPlayerID, odd); err != nil || got != odd+" by ejs main#1" {
			t.Errorf("the odd challenge gives %q, %v, want the answer of ejs main#1", got, err)
		}
		wantTook(t, "waiting for the same preparation", start, 10*time.Second)
		time.Sleep(time.Hour)
		w.wantDid(t, "in the end", "prepare", "port main#1", "ejs main#1", "port tv#1")
		if lines := w.log.aboveDebug(); len(lines) != 1 {
			t.Errorf("the log says %q, want one line", lines)
		}
	})
	runInSolverWorld(t, "ejs takes over within the minute", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.linkRefused()
		w.onlySolves("ejs main#1")
		w.wantN(t, "in the same minute", "ejs main#1")
		w.forget()
		time.Sleep(time.Hour)
		w.wantDid(t, "after the minute", "fetch")
	})
	runInSolverWorld(t, "the player goes on to its tv script meanwhile", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "prepare" && n.what == "ejs main#1":
				time.Sleep(20 * time.Second)
			case n.doing == "solve" && n.what == "port main#1" && n.challenge != solverN:
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.wantN(t, "at first", "port main#1")
		w.linkRefused()
		time.Sleep(70 * time.Second)
		if got, err := w.solver.N(t.Context(), solverPlayerID, "anOddChallenge16"); err != nil || got != "anOddChallenge16 by port tv#1" {
			t.Errorf("the odd challenge gives %q, %v, want the answer of port tv#1", got, err)
		}
		time.Sleep(time.Hour)
		w.wantN(t, "later", "port tv#1") // the opinion was about the main one
		w.wantNoFile(t, "later", VariantMain)
	})
	for _, after := range []time.Duration{30 * time.Second, 70 * time.Second} {
		runInSolverWorld(t, fmt.Sprintf("the player goes back to its main script after %v", after), func(t *testing.T, w *solverWorld) {
			w.failing(func(n solverNote) error {
				switch {
				case n.doing == "prepare" && n.what == "ejs tv#1":
					time.Sleep(20 * time.Second)
				case n.doing == "solve" && n.what == "port main#1":
					return wire.NewError(wire.KindScript, "no solutions")
				}
				return nil
			})
			w.wantN(t, "at first", "port tv#1")
			w.log.lines = nil
			w.linkRefused()
			time.Sleep(after)
			w.youTubeChanges(VariantMain)
			w.somebodyFetches()
			w.wantN(t, "with a new main script", "port main#2")
			time.Sleep(time.Hour)
			w.wantN(t, "later", "port main#2") // the opinion was about the tv one
			prepared := []string{"port main#1", "port tv#1", "port main#2"}
			if after > time.Minute {
				prepared = slices.Insert(prepared, 2, "ejs tv#1")
			}
			w.wantDid(t, "in the end", "prepare", prepared...)
			if lines := w.log.aboveDebug(); len(lines) > 0 {
				t.Errorf("the log says %q, want nothing", lines)
			}
			w.restart()
			w.wantN(t, "after a new start", "port main#2")
		})
	}
	// Nobody else tells the solver of a new tv script.
	runInSolverWorld(t, "it is the first to see another tv script", func(t *testing.T, w *solverWorld) {
		w.onlySolves("port tv#1", "port tv#2")
		w.wantN(t, "at first", "port tv#1")
		w.linkRefused()
		w.youTubeChanges(VariantTV)
		w.wantN(t, "in the same minute", "port tv#1")
		time.Sleep(2 * time.Minute)
		w.wantN(t, "after the second opinion", "port tv#2")
		w.wantDid(t, "after the second opinion", "recheck")
	})
	// An answer of the port's version can still be on its way when something else has taken
	// its place.
	for _, ejs := range []bool{false, true} {
		runInSolverWorld(t, fmt.Sprintf("an answer comes late, and ejs has taken over: %v", ejs), func(t *testing.T, w *solverWorld) {
			const late = "aLateChallenge16"
			w.wantN(t, "at first", "port main#1")
			w.failing(func(n solverNote) error {
				switch {
				case n.doing == "heard" && n.challenge == late:
					time.Sleep(5 * time.Second)
				case ejs && n.doing == "solve" && n.challenge == solverN && strings.HasPrefix(n.what, "port"):
					return wire.NewError(wire.KindScript, "no solutions")
				}
				return nil
			})
			done := solverGo(t, func() { _, _ = w.solver.N(t.Context(), solverPlayerID, late) })
			synctest.Wait()
			who := "ejs main#1"
			if !ejs {
				who = "port main#2"
				w.youTubeChanges(VariantMain)
				w.somebodyFetches()
			}
			w.wantN(t, "meanwhile", who)
			<-done
			w.wantN(t, "afterwards", who)
			w.forget()
			w.linkRefused()
			time.Sleep(time.Hour)
			if ejs {
				w.wantDid(t, "after a refused link", "prepare")
			} else {
				w.wantDid(t, "after a refused link", "prepare", "ejs main#2")
			}
		})
	}
	// On a small board ejs takes minutes for a player. What becomes of the script before says
	// nothing about this one.
	for _, fails := range []bool{false, true} {
		runInSolverWorld(t, fmt.Sprintf("ejs is still busy with the script before, and fails: %v", fails), func(t *testing.T, w *solverWorld) {
			const bad = "aBadChallenge_16"
			w.wantN(t, "at first", "port main#1")
			w.failing(func(n solverNote) error {
				switch {
				case n.doing == "prepare" && n.what == "ejs main#1":
					time.Sleep(4 * time.Minute)
					if fails {
						return wire.NewError(wire.KindTime, "it did not finish")
					}
				case n.doing == "solve" && n.challenge == bad:
					return wire.NewError(wire.KindScript, "no solutions")
				}
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if _, err := w.solver.N(ctx, solverPlayerID, bad); err != context.DeadlineExceeded {
				t.Errorf("the bad challenge gives %v, want the context's error", err)
			}
			w.youTubeChanges(VariantMain)
			w.somebodyFetches()
			w.wantN(t, "with a new script", "port main#2")
			w.linkRefused()
			time.Sleep(time.Hour)
			w.wantN(t, "later", "port main#2")
			if got := w.file(t, VariantMain); got.By != wire.ByPort || got.Body.SHA256 != w.script(solverPlayerID, VariantMain).SHA256 {
				t.Errorf("the folder has a player from %s of the script %.8s, want the port's of the new one", got.By, got.Body.SHA256)
			}
			w.forget()
			time.Sleep(10 * time.Minute)
			w.linkRefused()
			time.Sleep(5 * time.Minute)
			w.wantDid(t, "after the next refused link", "prepare", "ejs main#2")
		})
	}
	runInSolverWorld(t, "one after the other, for all players", func(t *testing.T, w *solverWorld) {
		var mu sync.Mutex
		running, most := 0, 0
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && strings.HasPrefix(n.what, "ejs") {
				mu.Lock()
				running++
				most = max(most, running)
				mu.Unlock()
				time.Sleep(20 * time.Second)
				mu.Lock()
				running--
				mu.Unlock()
			}
			return nil
		})
		for i := range 3 {
			id := fmt.Sprintf("%08x", 0xa0000000+i)
			if _, err := w.solver.N(t.Context(), id, solverN); err != nil {
				t.Errorf("player %d: %v", i, err)
			}
			w.solver.LinkRefused(PlayerURLForID(id))
		}
		w.forget()
		time.Sleep(time.Hour)
		w.wantDid(t, "in the end", "prepare", "ejs main#1", "ejs main#1", "ejs main#1")
		if most != 1 {
			t.Errorf("%d second opinions at once, want one", most)
		}
	})
	runInSolverWorld(t, "the script has changed since the refused link", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.linkRefused()
		w.wantN(t, "after a refused link", "port main#2")
		time.Sleep(time.Hour)
		w.wantDid(t, "in the end", "prepare", "port main#1", "port main#2")
	})
	runInSolverWorld(t, "the script changes, and nobody has noticed", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.linkRefused()
		w.youTubeChanges(VariantMain)
		w.forget()
		time.Sleep(time.Hour)
		w.wantDid(t, "after a refused link", "fetch", "main")
		w.wantDid(t, "after a refused link", "prepare")
	})
	runInSolverWorld(t, "the script changes while ejs prepares", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && n.what == "ejs main#1" {
				time.Sleep(20 * time.Second)
			}
			return nil
		})
		w.wantN(t, "at first", "port main#1")
		w.linkRefused()
		time.Sleep(70 * time.Second)
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.wantN(t, "with a new script", "port main#2")
		time.Sleep(time.Hour)
		w.wantN(t, "later", "port main#2")
		w.restart()
		w.wantN(t, "after a new start", "port main#2")
	})
}

// If a second opinion cannot be had, nothing changes. After an hour the next refused link
// can lead to one, unless it was ejs itself that has failed.
func TestNoSecondOpinion(t *testing.T) {
	const other = "anotherChallenge"
	when := func(doing string, err error) func(n solverNote) error {
		return func(n solverNote) error {
			if n.doing == doing {
				return err
			}
			return nil
		}
	}
	for name, c := range map[string]struct {
		fails  func(n solverNote) error
		itself bool // it is ejs that has failed
	}{
		"ejs cannot prepare the player":        {when("prepare", wire.NewError(wire.KindScript, "no such player")), true},
		"ejs takes too long":                   {when("prepare", wire.NewError(wire.KindTime, "it did not finish")), true},
		"ejs takes too much memory":            {when("prepare", wire.NewError(wire.KindMemory, "it took too much")), true},
		"the worker ends over the preparation": {when("prepare", errSolverGone), true},
		"its version does not load":            {when("load", wire.NewError(wire.KindScript, "this is no player")), true},
		"the worker ends over its version":     {when("load", errSolverGone), true},
		"its version takes too long":           {when("solve", wire.NewError(wire.KindTime, "it did not finish")), true},
		"its version takes too much memory":    {when("solve", wire.NewError(wire.KindMemory, "it took too much")), true},
		"it cannot answer one of them": {func(n solverNote) error {
			if n.doing == "solve" && n.challenge == other {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		}, false},
		"the worker ends over an answer": {when("solve", errSolverGone), false}, // over any request in it
		"no worker can be started":       {when("prepare", errSolverNoWorker), false},
		"the script cannot be fetched":   {when("fetch", fmt.Errorf("%w: connection reset", ErrPlayerJSFetch)), false},
	} {
		runInSolverWorld(t, name, func(t *testing.T, w *solverWorld) {
			w.wantN(t, "at first", "port main#1")
			if _, err := w.solver.N(t.Context(), solverPlayerID, other); err != nil {
				t.Errorf("another challenge gives %v", err)
			}
			w.failing(func(n solverNote) error {
				if strings.HasPrefix(n.what, "ejs") || n.doing == "fetch" {
					if err := c.fails(n); err != nil {
						return err
					}
				}
				return ejsAgrees(n)
			})
			w.linkRefused()
			time.Sleep(5 * time.Minute)
			w.wantN(t, "afterwards", "port main#1")
			if by := w.file(t, VariantMain).By; by != wire.ByPort {
				t.Errorf("the folder has the player from %s, want the port's", by)
			}
			if lines := w.log.aboveDebug(); len(lines) > 0 {
				t.Errorf("the log says %q, want nothing", lines)
			}

			w.failing(ejsAgrees)
			w.wantSig(t, "afterwards", solverSigA) // which ejs has never been asked about
			w.forget()
			w.linkRefused()
			time.Sleep(50 * time.Minute)
			w.wantDid(t, "within an hour", "fetch")
			time.Sleep(10 * time.Minute)
			w.linkRefused()
			time.Sleep(5 * time.Minute)
			if c.itself {
				w.wantDid(t, "after an hour", "fetch")
				return
			}
			w.wantDid(t, "after an hour", "prepare", "ejs main#1")
			if got := w.asked("ejs main#1"); len(got) != 3 {
				t.Errorf("ejs was asked %q, want all three challenges", got)
			}
		})
	}
	// A worker that ends in an outage says nothing about ejs.
	runInSolverWorld(t, "the worker ends over the preparation, in an outage", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.linkRefused()
		time.Sleep(time.Minute - 100*time.Millisecond)
		w.workerEnds() // for the host only workers count that have not answered anything
		over := time.Now().Add(10 * time.Second)
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && time.Now().Before(over) {
				return errSolverGone
			}
			return ejsAgrees(n)
		})
		if _, err := w.solver.run.PreparePlayer(t.Context(), wire.ByPort, []byte("something else")); !errors.Is(err, jshost.ErrGone) {
			t.Fatalf("the workers end with %v, want ErrGone", err)
		}
		time.Sleep(5 * time.Minute)
		w.wantDid(t, "in the outage", "prepare", "port main#1", "port something else", "port something else", "ejs main#1", "ejs main#1")
		_, _ = w.n(t) // which has the host start a worker again
		w.wantN(t, "after the outage", "port main#1")
		w.forget()
		time.Sleep(time.Hour)
		w.linkRefused()
		time.Sleep(5 * time.Minute)
		w.wantDid(t, "after an hour", "prepare", "ejs main#1")
	})
	runInSolverWorld(t, "it breaks off", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.failing(func(n solverNote) error {
			if n.doing == "fetch" {
				panic("a bug")
			}
			return nil
		})
		w.forget()
		for range 6 {
			w.linkRefused()
			time.Sleep(10 * time.Minute)
		}
		w.wantDid(t, "within an hour", "fetch", "main")
	})
	// A new script has nothing to do with all that.
	runInSolverWorld(t, "for the script before", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && n.what == "ejs main#1" {
				return wire.NewError(wire.KindScript, "no such player")
			}
			return ejsAgrees(n)
		})
		w.wantN(t, "at first", "port main#1")
		w.linkRefused()
		time.Sleep(5 * time.Minute)
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.wantN(t, "with a new script", "port main#2")
		w.forget()
		w.linkRefused()
		time.Sleep(5 * time.Minute)
		w.wantDid(t, "with a new script", "prepare", "ejs main#2")
	})
	// It has to leave no trace: a solve that needs ejs right after it asks it.
	runInSolverWorld(t, "ejs is not refused because of that", func(t *testing.T, w *solverWorld) {
		const odd = "anOddChallenge16"
		w.wantN(t, "at first", "port main#1")
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && n.what == "ejs main#1" {
				return wire.NewError(wire.KindScript, "no such player")
			}
			return nil
		})
		w.linkRefused()
		time.Sleep(2 * time.Minute)
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && strings.HasPrefix(n.what, "port") {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		if got, err := w.solver.N(t.Context(), solverPlayerID, odd); err != nil || got != odd+" by ejs main#1" {
			t.Errorf("the odd challenge gives %q, %v, want the answer of ejs main#1", got, err)
		}
	})
	// But it does not ask what is left alone for solves.
	runInSolverWorld(t, "ejs is refused already", func(t *testing.T, w *solverWorld) {
		const bad = "aBadChallenge_16"
		w.wantN(t, "at first", "port main#1")
		w.failing(func(n solverNote) error {
			if n.doing == "prepare" && n.what == "ejs main#1" || n.doing == "solve" && n.challenge == bad {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		if _, err := w.solver.N(t.Context(), solverPlayerID, bad); !errors.Is(err, ErrPlayerJSStale) {
			t.Errorf("the bad challenge gives %v, want ErrPlayerJSStale", err)
		}
		w.failing(nil)
		w.forget()
		for range 2 { // nor later, because it was the script that it could not do
			w.linkRefused()
			time.Sleep(2 * time.Hour)
		}
		w.wantDid(t, "after refused links", "prepare")
	})
}

// YouTube can refuse one link after the other, and then ejs must not keep a small board
// busy that has other things to do.
func TestRefusedLinksForTwoHours(t *testing.T) {
	for name, c := range map[string]struct {
		takes time.Duration
		err   error
		want  int // how often ejs begins
	}{
		"ejs cannot prepare the player": {10 * time.Second, wire.NewError(wire.KindScript, "no such player"), 1},
		"ejs runs into its limit":       {5 * time.Minute, wire.NewError(wire.KindTime, "it did not finish"), 1},
		"ejs finds no worker":           {0, errSolverNoWorker, 2},
	} {
		runInSolverWorld(t, name, func(t *testing.T, w *solverWorld) {
			w.failing(func(n solverNote) error {
				if n.doing == "prepare" && n.what == "ejs main#1" {
					time.Sleep(c.takes)
					return c.err
				}
				return nil
			})
			for range 2 * 60 * 2 {
				w.wantN(t, "with refused links", "port main#1")
				w.linkRefused()
				time.Sleep(30 * time.Second)
			}
			w.wantDid(t, "in two hours", "prepare", append([]string{"port main#1"}, slices.Repeat([]string{"ejs main#1"}, c.want)...)...)
		})
	}
}

// The port can do the one of a player's two functions and not the other. So ejs has only
// confirmed what it was asked about.
func TestAnAgreementIsAboutOneKind(t *testing.T) {
	// opinion has a link refused, waits for ejs, and checks what that was asked.
	opinion := func(t *testing.T, w *solverWorld, when string, want ...string) {
		t.Helper()
		w.forget()
		w.linkRefused()
		time.Sleep(2 * time.Minute)
		if got := w.asked("ejs main#1"); !slices.Equal(got, want) {
			t.Errorf("%s: ejs was asked %q, want %q", when, got, want)
		}
	}
	for _, sigFirst := range []bool{false, true} {
		runInSolverWorld(t, fmt.Sprintf("a signature comes first: %v", sigFirst), func(t *testing.T, w *solverWorld) {
			ask := func(sig bool) (challenge string) {
				t.Helper()
				if sig {
					w.wantSig(t, "from the port", solverSigA)
					return solverSigA
				}
				w.wantN(t, "from the port", "port main#1")
				return solverN
			}
			w.failing(ejsAgrees)
			opinion(t, w, "the first one", ask(sigFirst))
			ask(sigFirst)
			opinion(t, w, "the second one", ask(!sigFirst))
			for range 3 {
				ask(true)
				ask(false)
				opinion(t, w, "when both are settled")
			}
			w.wantDid(t, "when both are settled", "prepare")
		})
	}
	runInSolverWorld(t, "the port's signatures are wrong", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if err := portTurnsWrongly(n); err != nil {
				return err
			}
			return ejsAgrees(n)
		})
		w.wantN(t, "at first", "port main#1")
		opinion(t, w, "about n", solverN)
		w.wantWrongSig(t, "later")
		opinion(t, w, "about the signature", solverSigA)
		w.wantSig(t, "after two opinions", solverSigA)
	})
	runInSolverWorld(t, "there are many more n", func(t *testing.T, w *solverWorld) {
		w.failing(ejsAgrees)
		many := func() (ns []string) {
			for i := range 5 {
				ns = append(ns, fmt.Sprintf("nChallenge_no%d_x", i))
				if _, err := w.solver.N(t.Context(), solverPlayerID, ns[i]); err != nil {
					t.Errorf("N(%q) = %v", ns[i], err)
				}
			}
			return ns
		}
		w.wantSig(t, "at first", solverSigA)
		opinion(t, w, "about the last four", many()[1:]...)
		w.wantSig(t, "later", solverSigA)
		many()
		opinion(t, w, "about what is left", solverSigA)
	})
	runInSolverWorld(t, "ejs has no answer to the signature", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && n.what == "ejs main#1" && n.challenge == solverSigA {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return ejsAgrees(n)
		})
		w.wantN(t, "at first", "port main#1")
		w.wantSig(t, "at first", solverSigA)
		opinion(t, w, "about both", solverN, solverSigA)
		w.failing(ejsAgrees)
		w.wantN(t, "later", "port main#1")
		opinion(t, w, "within an hour")
		time.Sleep(time.Hour)
		opinion(t, w, "after an hour", solverSigA)
	})
}

func TestADisagreement(t *testing.T) {
	for _, variant := range []string{VariantMain, VariantTV} {
		runInSolverWorld(t, "with the "+variant+" script", func(t *testing.T, w *solverWorld) {
			port, ejs := "port "+variant+"#1", "ejs "+variant+"#1"
			w.onlySolves(port, ejs)
			w.wantN(t, "at first", port)
			w.log.lines = nil
			w.linkRefused()
			w.wantN(t, "in the same minute", port)
			time.Sleep(2 * time.Minute)
			w.forget()
			w.wantN(t, "after a second opinion", ejs)
			w.linkRefused()
			time.Sleep(time.Hour)
			w.restart()
			w.wantN(t, "after a new start", ejs)
			w.wantDid(t, "after a second opinion", "prepare")

			lines := w.log.aboveDebug()
			if len(lines) != 1 || !strings.HasPrefix(lines[0], "WARN") || !strings.Contains(lines[0], solverPlayerID) || !strings.Contains(lines[0], "answers differently") {
				t.Errorf("the log says %q, want one warning that names the player and says that ejs answers differently", lines)
			}
			if strings.Contains(strings.Join(w.log.lines, ""), solverN) {
				t.Errorf("the log holds the challenge: %q", w.log.lines)
			}
		})
	}
	runInSolverWorld(t, "in one of four answers", func(t *testing.T, w *solverWorld) {
		const other = "anotherChallenge"
		w.wantN(t, "at first", "port main#1")
		for _, n := range []string{"nChallenge_no1_x", other, "nChallenge_no2_x"} {
			if _, err := w.solver.N(t.Context(), solverPlayerID, n); err != nil {
				t.Errorf("N(%q) = %v", n, err)
			}
		}
		w.failing(func(n solverNote) error {
			if n.challenge == other {
				return nil
			}
			return ejsAgrees(n)
		})
		w.linkRefused()
		time.Sleep(2 * time.Minute)
		w.failing(nil)
		w.wantN(t, "after a second opinion", "ejs main#1")
	})
	runInSolverWorld(t, "in one answer, and ejs has none for another", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1") // the one that is compared first
		if _, err := w.solver.N(t.Context(), solverPlayerID, "anotherChallenge"); err != nil {
			t.Errorf("another challenge gives %v", err)
		}
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && n.what == "ejs main#1" && n.challenge == solverN {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.linkRefused()
		time.Sleep(2 * time.Minute)
		w.failing(nil)
		w.wantN(t, "after a second opinion", "ejs main#1")
	})
	// What the port makes of this player is not to be trusted, whichever script it is.
	runInSolverWorld(t, "the port is not asked any more", func(t *testing.T, w *solverWorld) {
		const odd = "anOddChallenge16"
		w.wantN(t, "at first", "port main#1")
		// A challenge that nobody answers leaves the port's version of the tv script behind.
		w.failing(func(n solverNote) error {
			if n.doing == "solve" || n.doing == "prepare" && strings.HasPrefix(n.what, "ejs") {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.wantStale(t, "with a bad challenge")
		w.failing(nil)
		if by := w.file(t, VariantTV).By; by != wire.ByPort {
			t.Fatalf("the folder has the tv player from %s, want the port's", by)
		}
		time.Sleep(10 * time.Minute)
		w.linkRefused()
		time.Sleep(2 * time.Minute)
		w.wantNoFile(t, "after a second opinion", VariantTV)
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && n.what == "ejs main#1" {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.forget()
		if got, err := w.solver.N(t.Context(), solverPlayerID, odd); err != nil || got != odd+" by ejs tv#1" {
			t.Errorf("the odd challenge gives %q, %v, want the answer of ejs tv#1", got, err)
		}
		w.wantDid(t, "with an odd challenge", "prepare", "ejs tv#1")
	})
	runInSolverWorld(t, "a new script gives the port another chance", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		w.linkRefused()
		time.Sleep(2 * time.Minute)
		w.wantN(t, "after a second opinion", "ejs main#1")
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.wantN(t, "with a new script", "port main#2")
	})
	// The port answers wrongly, and it answers the synthetic signature in the same way. So
	// a pattern that is learned from it would be wrong, too, and outlive it.
	runInPatternWorld(t, "no pattern is learned from the port meanwhile", func(t *testing.T, w *solverWorld) {
		w.failing(portTurnsWrongly)
		w.wantWrongSig(t, "at first")
		w.linkRefused()
		w.wantWrongSig(t, "in the same minute")
		if spec, ok := w.patterns.sigSpec(solverPlayerID, len(solverSigA)); ok {
			t.Errorf("in the same minute the pattern %v is learned", spec)
		}
		time.Sleep(3 * time.Minute)
		w.wantSig(t, "after a second opinion", solverSigA)
		w.wantPattern(t, "after a second opinion", solverSigB, true)
	})
	runInPatternWorld(t, "the port's pattern comes when ejs has just taken over", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "heard" && strings.ContainsRune(n.challenge, 0) {
				time.Sleep(10 * time.Second)
			}
			return portTurnsWrongly(n)
		})
		w.wantWrongSig(t, "at first")
		w.linkRefused()
		time.Sleep(55 * time.Second)
		w.wantWrongSig(t, "five seconds before ejs has its say")
		w.wantPattern(t, "after that", solverSigB, false)
		w.wantSig(t, "from ejs", solverSigA)
		w.wantPattern(t, "from ejs", solverSigB, true)
	})
}

// wronglyTurned is what the port's version makes of a signature when it does not understand
// the player.
func wronglyTurned(sig string) string {
	r := []rune(sig)
	slices.Reverse(r)
	return string(r)
}

// portTurnsWrongly has the port's version answer all signatures like that, also the
// synthetic one.
func portTurnsWrongly(n solverNote) error {
	isSig := n.doing == "probe" || n.doing == "solve" && strings.HasPrefix(n.challenge, "AOq0")
	if isSig && strings.HasPrefix(n.what, "port") {
		return solverAnswer(wronglyTurned(n.challenge))
	}
	return nil
}

func (w *solverWorld) wantWrongSig(t *testing.T, when string) {
	t.Helper()
	if got, err := w.solver.Sig(t.Context(), solverPlayerID, solverSigA); err != nil || got != wronglyTurned(solverSigA) {
		t.Errorf("%s: Sig = %q, %v, want the port's wrong answer", when, got, err)
	}
}

func TestARefusedLinkAndThePatterns(t *testing.T) {
	runInPatternWorld(t, "a length that was given up is tried again", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "probe" {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		w.wantSig(t, "at first", solverSigA)
		w.failing(nil)
		w.wantSig(t, "after it was given up", solverSigA)
		w.wantPattern(t, "after it was given up", solverSigB, false)
		w.linkRefused()
		time.Sleep(3 * time.Minute) // the second opinion agrees
		w.wantSig(t, "after a refused link", solverSigA)
		w.wantPattern(t, "after a refused link", solverSigB, true)
	})
}
