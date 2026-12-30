package bgutils

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
)

// While no script worker can be started, a mint may wait for one, for a minute or a little
// longer (awaitMint). The host tells its own callers whether they have the time for that
// (owner ruling R-F1: do not wait when time is short). It never sees the deadlines of those
// who wait for another's mint, so the provider holds them to the same rule.

// within is a context with d left.
func within(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// Behind a mint that waits for a worker, a caller with less than a minute left gives up
// as soon as none can be started, so that the work it has after the token — the new
// address of a refused link — keeps nearly all of its time. One that arrives then does
// not wait at all. What counts is the time left when the caller meets the outage, not
// when it arrived; and one that has a minute then waits on, although less is left to it
// while it does. The host has the same rule for whoever asks it.
//
// Mutants: no second look at CanStart (the short ones wait until their deadlines); no
// look at it on arrival (the late one waits for the next look, and counts as a
// waiter); every caller held to it (the patient ones give up too); the time asked on
// arrival alone (the one with 90 s waits on); the time asked again at every look (the
// one with a minute gives up).
func TestACallerShortOfTimeDoesNotWaitOutAnothersMint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		back := make(chan struct{})
		maker := &fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			<-back // the host has the leader wait for a worker
			return "token", nil
		}}
		pp := NewPotProvider(maker, &testLogger{})
		leader := ask(context.Background(), t, pp, "VIDEOID", false)
		synctest.Wait()

		short := map[string]<-chan reply{
			"45 s":                         ask(within(t, 45*time.Second), t, pp, "VIDEOID", false),
			"90 s, 55 of them left":        ask(within(t, 90*time.Second), t, pp, "VIDEOID", false),
			"a moment under a minute left": ask(within(t, 95*time.Second-time.Millisecond), t, pp, "VIDEOID", false),
		}
		patient := map[string]<-chan reply{
			"5 min":       ask(within(t, 5*time.Minute), t, pp, "VIDEOID", false),
			"no deadline": ask(context.Background(), t, pp, "VIDEOID", false),
		}
		time.Sleep(35 * time.Second) // while a worker can be started, everybody waits
		maker.down.Store(true)
		for name, c := range short {
			r := <-c
			if !errors.Is(r.err, jshost.ErrUnavailable) {
				t.Errorf("the caller with %s = %q, %v; want ErrUnavailable", name, r.token, r.err)
			}
			if r.took < 35*time.Second || r.took > 36*time.Second {
				t.Errorf("the caller with %s gave up after %v, want within a second of the outage at 35 s", name, r.took)
			}
		}
		patient["a minute, arriving now"] = ask(within(t, time.Minute), t, pp, "VIDEOID", false)
		if r := <-ask(within(t, 45*time.Second), t, pp, "VIDEOID", false); !errors.Is(r.err, jshost.ErrUnavailable) || r.took != 0 {
			t.Errorf("a short caller that arrives during the outage = %q, %v after %v; want ErrUnavailable at once", r.token, r.err, r.took)
		}
		synctest.Wait()
		if got := pp.Stats(); got.InflightWaits != 6 || got.GenerateErrors != 4 {
			t.Errorf("after the outage began: %+v; want 6 waits, since the late one did not wait, and 4 errors", got)
		}

		time.Sleep(30 * time.Second)
		maker.down.Store(false)
		close(back)
		if r := <-leader; r.err != nil {
			t.Errorf("the leader = %v", r.err)
		}
		for name, c := range patient {
			if r := <-c; r.err != nil || r.token != "token" {
				t.Errorf("the caller with %s = %q, %v; want the leader's token", name, r.token, r.err)
			}
		}
		if got := maker.told(); len(got) != 1 {
			t.Errorf("the maker was told %q, want the leader's mint alone", got)
		}
	})
}

// When a worker is back and gone again, that is another outage: whether a caller has the
// time is asked anew, and what it had in the first one does not count.
//
// Mutant: the first answer kept (the caller waits until its deadline).
func TestASecondOutageIsDecidedAnew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		back := make(chan struct{})
		maker := &fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			<-back
			return "token", nil
		}}
		pp := NewPotProvider(maker, &testLogger{})
		leader := ask(context.Background(), t, pp, "VIDEOID", false)
		synctest.Wait()

		maker.down.Store(true)
		waiter := ask(within(t, 90*time.Second), t, pp, "VIDEOID", false)
		time.Sleep(20 * time.Second)
		maker.down.Store(false)
		time.Sleep(20 * time.Second)
		maker.down.Store(true) // the waiter has 50 s left
		r := <-waiter
		if !errors.Is(r.err, jshost.ErrUnavailable) || r.took < 40*time.Second || r.took > 41*time.Second {
			t.Errorf("the waiter = %q, %v after %v; want ErrUnavailable within a second of the second outage at 40 s", r.token, r.err, r.took)
		}
		close(back)
		<-leader
	})
}

// A leader that was refused because its own time was short is no answer for a waiter
// that has the time: that one asks for itself, and the host lets it wait for a worker.
// A waiter without the time takes the leader's answer. It would be told the same.
//
// Mutants: the patient waiter taking the leader's answer (it fails 30 s before a worker
// is back); the short one asking again (the maker is asked for it too, or it waits
// behind the patient one's mint).
func TestAWaiterWithTheTimeOutlivesALeaderWithout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refuse := make(chan struct{})
		var asked atomic.Int32
		maker := &fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			if asked.Add(1) == 1 {
				<-refuse
				return "", fmt.Errorf("%w: the program file is missing", jshost.ErrUnavailable)
			}
			time.Sleep(30 * time.Second) // until a worker is back
			return "token", nil
		}}
		pp := NewPotProvider(maker, &testLogger{})

		leader := ask(within(t, 20*time.Second), t, pp, "VIDEOID", false)
		synctest.Wait()
		short := ask(within(t, 20*time.Second), t, pp, "VIDEOID", false)
		patient := ask(context.Background(), t, pp, "VIDEOID", false)
		synctest.Wait()
		close(refuse)

		for name, c := range map[string]<-chan reply{"the leader": leader, "the short waiter": short} {
			if r := <-c; !errors.Is(r.err, jshost.ErrUnavailable) || r.took != 0 {
				t.Errorf("%s = %q, %v after %v; want ErrUnavailable at once", name, r.token, r.err, r.took)
			}
		}
		if r := <-patient; r.err != nil || r.token != "token" || r.took != 30*time.Second {
			t.Errorf("the patient waiter = %q, %v after %v; want a token of its own after 30 s", r.token, r.err, r.took)
		}
		if got := maker.told(); len(got) != 2 {
			t.Errorf("the maker was told %q, want the leader's mint and the patient waiter's", got)
		}
	})
}

// A leader that had the time to wait for a worker was refused for everybody. If each of
// those who waited with it asked again, they would be refused one after the other, and
// every time with a line in the log.
//
// Mutants: whoever has the time asking again (the maker is asked ten times); a leader with
// any deadline taken for one without the time (twice).
func TestARefusalAfterTheWholeWaitHoldsForAll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &recordingLogger{}
		maker := &fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			time.Sleep(time.Minute) // the host has its caller wait for a worker, in vain
			return "", jshost.ErrUnavailable
		}}
		maker.down.Store(true)
		pp := NewPotProvider(maker, logs)

		callers := []<-chan reply{ask(within(t, 5*time.Minute), t, pp, "VIDEOID", false)}
		synctest.Wait()
		for range 9 {
			callers = append(callers, ask(context.Background(), t, pp, "VIDEOID", false))
		}
		for i, c := range callers {
			if r := <-c; !errors.Is(r.err, jshost.ErrUnavailable) || r.took != time.Minute {
				t.Errorf("caller %d = %q, %v after %v; want ErrUnavailable after a minute", i, r.token, r.err, r.took)
			}
		}
		if got := maker.told(); len(got) != 1 {
			t.Errorf("the maker was told %q, want one mint", got)
		}
		if loud := logs.matching(func(l logLine) bool { return l.level != "debug" }); len(loud) != 1 {
			t.Errorf("lines above Debug = %v, want one", loud)
		}
	})
}

// A caller whose own context has ended hears that and nothing else. Neither the end of
// another's context nor an outage is what kept the token from it, and it was not turned
// away because its time was short.
//
// Mutants: no look at the context on arrival (ErrUnavailable, and one error more); none
// when the leader's answer is there (now and then the leader's end, or another mint).
func TestACallersOwnEndComesFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		leaves := func(ctx context.Context, _ string, _ bool) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}

		down := &fakeMaker{mint: leaves}
		down.down.Store(true)
		pp := NewPotProvider(down, &testLogger{})
		leaderCtx, leave := context.WithCancel(context.Background())
		leader := ask(leaderCtx, t, pp, "VIDEOID", false)
		synctest.Wait()
		if r := <-ask(within(t, 0), t, pp, "VIDEOID", false); !errors.Is(r.err, context.DeadlineExceeded) {
			t.Errorf("one that comes too late, during an outage, = %q, %v; want its own deadline", r.token, r.err)
		}
		if got := pp.Stats().GenerateErrors; got != 0 {
			t.Errorf("GenerateErrors = %d, want 0: nobody was turned away", got)
		}
		leave()
		<-leader

		for range 32 { // both are there when it looks, and select takes either
			maker := &fakeMaker{mint: leaves}
			pp := NewPotProvider(maker, &testLogger{})
			leader := ask(within(t, time.Minute), t, pp, "VIDEOID", false)
			synctest.Wait()
			own, end := context.WithCancel(context.Background())
			maker.whileAsked = func() {
				<-leader
				end()
			}
			if r := <-ask(own, t, pp, "VIDEOID", false); !errors.Is(r.err, context.Canceled) {
				t.Fatalf("one that ended with the leader = %q, %v; want its own cancellation, not the leader's deadline", r.token, r.err)
			}
			if got := maker.told(); len(got) != 1 {
				t.Fatalf("the maker was told %q, want the leader's mint alone", got)
			}
		}
	})
}

// Whoever has no mint to wait for reaches the maker, whatever CanStart says and however
// little time it has. The host tries to start a worker only when it is asked, so an
// outage in which only hurried callers came would otherwise never end.
//
// Mutant: the check of CanStart made before every mint (the maker is never asked).
func TestAnOutageDoesNotLockItselfIn(t *testing.T) {
	maker := &fakeMaker{mint: func(context.Context, string, bool) (string, error) {
		return "", jshost.ErrUnavailable
	}}
	maker.down.Store(true)
	pp := NewPotProvider(maker, &testLogger{})
	if _, err := pp.GeneratePoTokenString(within(t, 10*time.Second), "VIDEOID", true); !errors.Is(err, jshost.ErrUnavailable) {
		t.Errorf("err = %v, want the maker's ErrUnavailable", err)
	}
	if got, want := maker.told(), []string{"mint VIDEOID fresh"}; !slices.Equal(got, want) {
		t.Errorf("the maker was told %q, want %q", got, want)
	}
}
