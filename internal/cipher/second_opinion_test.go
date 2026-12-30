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
		w.restart() // the link can be from before a new start
		w.forget()
		w.linkRefused()
		w.wantDid(t, "without a solve", "recheck")
		w.burst(t, 8, "port main#1")
		w.wantN(t, "later", "port main#1")
		w.wantDid(t, "after a refused link", "recheck", "main")
		w.wantDid(t, "after a refused link", "fetch")
		w.wantDid(t, "after a refused link", "prepare")
	})
	// The port has the first try with it, also where ejs had to do the one before.
	runInSolverWorld(t, "its script is another one", func(t *testing.T, w *solverWorld) {
		w.onlySolves("ejs main#1")
		w.wantN(t, "at first", "ejs main#1")
		time.Sleep(time.Hour)
		w.youTubeChanges(VariantMain)
		w.failing(nil)
		w.linkRefused()
		w.forget()
		w.wantN(t, "after a refused link", "port main#2")
		w.wantDid(t, "after a refused link", "recheck", "main")
		w.wantDid(t, "after a refused link", "prepare", "port main#2")
		w.wantDid(t, "after a refused link", "solve", "port main#2")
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
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if _, err := w.solver.N(ctx, solverPlayerID, solverN); err != context.DeadlineExceeded {
			t.Errorf("a caller with 2 s gets %v, want the context's error and nothing else", err)
		}
		wantTook(t, "a caller with 2 s", start, 2*time.Second)
		time.Sleep(time.Second)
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
	runInSolverWorld(t, "a solve needs it for both scripts", func(t *testing.T, w *solverWorld) {
		const bad, odd = "aBadChallenge_16", "anOddChallenge16"
		w.failing(func(n solverNote) error {
			if n.doing == "solve" && n.challenge == bad {
				return wire.NewError(wire.KindScript, "no solutions")
			}
			return nil
		})
		if _, err := w.solver.N(t.Context(), solverPlayerID, bad); !errors.Is(err, ErrNoSolverAnswers) {
			t.Errorf("the bad challenge gives %v, want ErrNoSolverAnswers", err)
		}
		// Now both scripts are loaded, as ejs has prepared them.
		time.Sleep(time.Hour)
		slowly := slowRechecks(map[string]time.Duration{VariantMain: 6 * time.Second, VariantTV: 30 * time.Second})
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
	// Then nobody has tried the new script yet, and it must not count as one that nobody can
	// solve.
	runInSolverWorld(t, "it comes when the solve is at its last way", func(t *testing.T, w *solverWorld) {
		w.wantN(t, "at first", "port main#1")
		time.Sleep(time.Hour)
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "recheck":
				time.Sleep(8 * time.Second)
				w.youTubeChanges(VariantMain)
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
		time.Sleep(5 * time.Minute) // ejs agrees meanwhile, but the script is still in doubt
		w.wantSig(t, "without YouTube", solverSigA)
		if spec, ok := w.patterns.sigSpec(solverPlayerID, len(solverSigA)); ok {
			t.Errorf("without YouTube the pattern %v is learned", spec)
		}
		time.Sleep(5 * time.Minute)
		w.youTubeChanges(VariantMain)
		w.failing(nil)
		w.wantN(t, "ten minutes later", "port main#2") // it still has to say something
	})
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
	runInSolverWorld(t, "the player goes back to its main script meanwhile", func(t *testing.T, w *solverWorld) {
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
		time.Sleep(70 * time.Second)
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		w.wantN(t, "with a new main script", "port main#2")
		time.Sleep(time.Hour)
		w.wantN(t, "later", "port main#2") // the opinion was about the tv one
		w.wantDid(t, "in the end", "prepare", "port main#1", "port tv#1", "ejs tv#1", "port main#2")
		if lines := w.log.aboveDebug(); len(lines) > 0 {
			t.Errorf("the log says %q, want nothing", lines)
		}
		w.restart()
		w.wantN(t, "after a new start", "port main#2")
	})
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
	// On a small board ejs takes minutes for a player. What becomes of the script before says
	// nothing about this one, and an answer of its player that comes late does not either.
	runInSolverWorld(t, "ejs is still busy with the script before", func(t *testing.T, w *solverWorld) {
		const bad, late = "aBadChallenge_16", "aLateChallenge16"
		w.wantN(t, "at first", "port main#1")
		w.failing(func(n solverNote) error {
			switch {
			case n.doing == "prepare" && n.what == "ejs main#1":
				time.Sleep(4 * time.Minute)
			case n.doing == "solve" && n.challenge == bad:
				return wire.NewError(wire.KindScript, "no solutions")
			case n.doing == "heard" && n.challenge == late:
				time.Sleep(5 * time.Second)
			}
			return ejsAgrees(n)
		})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if _, err := w.solver.N(ctx, solverPlayerID, bad); err != context.DeadlineExceeded {
			t.Errorf("the bad challenge gives %v, want the context's error", err)
		}
		answered := solverGo(t, func() { _, _ = w.solver.N(t.Context(), solverPlayerID, late) })
		synctest.Wait()
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		<-answered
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
		w.wantN(t, "in the end", "port main#2") // ejs agrees about the answers of this one
	})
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
	// The solve has the new script then, and joins what ejs is doing with the old one. The
	// player that comes out must not pass for one of the new script, or it would be used from
	// then on, also after a new start.
	runInSolverWorld(t, "the script changes, and then a solve needs ejs", func(t *testing.T, w *solverWorld) {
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
		w.youTubeChanges(VariantMain)
		w.somebodyFetches()
		if got, err := w.solver.N(t.Context(), solverPlayerID, odd); err != nil || got != odd+" by ejs main#2" {
			t.Errorf("the odd challenge gives %q, %v, want the answer of ejs main#2", got, err)
		}
		w.restart()
		w.wantN(t, "after a new start", "ejs main#2")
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
		"the worker ends over the preparation": {when("prepare", errSolverGone), true},
		"its version takes too long":           {when("solve", wire.NewError(wire.KindTime, "it did not finish")), true},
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
}

// The port can do the one of a player's two functions and not the other. So ejs has only
// confirmed what it was asked about.
func TestAnAgreementIsAboutOneKind(t *testing.T) {
	inSolverWorld(t, func(t *testing.T, w *solverWorld) {
		// opinion has a link refused, waits for ejs, and checks what that was asked.
		opinion := func(when string, want ...string) {
			t.Helper()
			w.forget()
			w.linkRefused()
			time.Sleep(2 * time.Minute)
			if got := w.asked("ejs main#1"); !slices.Equal(got, want) {
				t.Errorf("%s: ejs was asked %q, want %q", when, got, want)
			}
		}
		w.failing(ejsAgrees)
		w.wantN(t, "at first", "port main#1")
		opinion("the first one", solverN)
		w.wantN(t, "later", "port main#1")
		w.wantSig(t, "later", solverSigA)
		opinion("the second one", solverSigA)
		w.wantN(t, "when both are settled", "port main#1")
		w.wantSig(t, "when both are settled", solverSigA)
		opinion("when both are settled")
		w.wantDid(t, "when both are settled", "prepare")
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
	runInSolverWorld(t, "in one of four answers, after one that ejs does not have", func(t *testing.T, w *solverWorld) {
		const none, other = "aChallengeForNone", "anotherChallenge"
		w.wantN(t, "at first", "port main#1")
		for _, n := range []string{none, other, "nChallenge_no2_x"} {
			if _, err := w.solver.N(t.Context(), solverPlayerID, n); err != nil {
				t.Errorf("N(%q) = %v", n, err)
			}
		}
		w.failing(func(n solverNote) error {
			switch n.challenge {
			case none:
				return wire.NewError(wire.KindScript, "no solutions")
			case other:
				return nil
			}
			return ejsAgrees(n)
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
	// Neither a pattern comes of that one, nor another second opinion.
	runInPatternWorld(t, "an answer of the port comes when ejs has just taken over", func(t *testing.T, w *solverWorld) {
		w.failing(func(n solverNote) error {
			if n.doing == "heard" && n.challenge == solverSigB {
				time.Sleep(10 * time.Second)
			}
			return portTurnsWrongly(n)
		})
		w.wantWrongSig(t, "at first")
		w.linkRefused()
		time.Sleep(55 * time.Second)
		if got, err := w.solver.Sig(t.Context(), solverPlayerID, solverSigB); err != nil || got != wronglyTurned(solverSigB) {
			t.Errorf("five seconds before ejs has its say Sig = %q, %v, want the port's wrong answer", got, err)
		}
		w.wantDid(t, "within these ten seconds", "prepare", "port main#1", "ejs main#1")
		w.wantPattern(t, "after them", solverSigA, false)
		w.linkRefused()
		time.Sleep(5 * time.Minute)
		w.wantSig(t, "after another refused link", solverSigA)
		w.wantDid(t, "after another refused link", "prepare", "port main#1", "ejs main#1")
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

// A length whose pattern was given up is tried again after a refused link.
func TestARefusedLinkAndThePatterns(t *testing.T) {
	inPatternWorld(t, func(t *testing.T, w *solverWorld) {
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
