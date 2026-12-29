package bgutils

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
)

// makerOfOldAndNew answers an ordinary mint with the token of the minter it holds
// and a fresh one with a token of a new run, each once its channel is closed.
func makerOfOldAndNew(ordinary, fresh <-chan struct{}) *fakeMaker {
	return &fakeMaker{mint: func(_ context.Context, _ string, isFresh bool) (string, error) {
		if isFresh {
			<-fresh
			return "token-of-a-new-run", nil
		}
		<-ordinary
		return "token-of-the-old-minter", nil
	}}
}

// A bypassCache mint — the 403 credential refresh — must not be handed a token of the
// minter that it wants to replace: with that token the next segment is refused again.
// So it does not join an ordinary mint in flight for the same binding. And the
// ordinary mint, which began before it, does not leave its own token behind over the
// one that the refresh brings.
//
// Mutants: the bypass key removed (the refresh joins and gets the old token); the
// cacheGen check removed (the old token is handed out afterwards).
func TestABypassMintNeverJoinsAnOrdinaryOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release, at := make(chan struct{}), make(chan struct{})
		close(at)
		pp := NewPotProvider(makerOfOldAndNew(release, at), &testLogger{})
		ctx := context.Background()

		ordinary := ask(ctx, t, pp, "VIDEOID", false)
		synctest.Wait() // the maker is at it
		bypass := ask(ctx, t, pp, "VIDEOID", true)
		synctest.Wait()
		select {
		case r := <-bypass:
			if r.err != nil || r.token != "token-of-a-new-run" {
				t.Errorf("the bypass mint = %q, %v; want the token of a new run", r.token, r.err)
			}
		default:
			t.Error("the bypass mint waits for the ordinary one")
		}
		close(release)
		if r := <-ordinary; r.err != nil || r.token != "token-of-the-old-minter" {
			t.Errorf("the ordinary mint = %q, %v; want what the maker gave it", r.token, r.err)
		}

		if r := <-ask(ctx, t, pp, "VIDEOID", false); r.token != "token-of-a-new-run" {
			t.Errorf("the next request got %q; the ordinary mint left its token over the refresh's", r.token)
		}
	})
}

// An ordinary caller that arrives while a bypass mint is in flight joins it, also when
// an ordinary one is in flight as well: its token is the fresher one.
//
// Mutant: the two keys in the other order (the caller gets the old minter's token).
func TestAnOrdinaryMintJoinsABypassOneInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		maker := makerOfOldAndNew(release, release)
		pp := NewPotProvider(maker, &testLogger{})
		ctx := context.Background()

		first := ask(ctx, t, pp, "VIDEOID", false)
		synctest.Wait()
		bypass := ask(ctx, t, pp, "VIDEOID", true)
		synctest.Wait()
		second := ask(ctx, t, pp, "VIDEOID", false)
		synctest.Wait()
		close(release)
		<-first
		<-bypass
		if r := <-second; r.err != nil || r.token != "token-of-a-new-run" {
			t.Errorf("the ordinary caller = %q, %v; want the bypass mint's token", r.token, r.err)
		}
		if got, want := maker.told(), []string{"mint VIDEOID", "mint VIDEOID fresh"}; !slices.Equal(got, want) {
			t.Errorf("the maker was told %q, want %q", got, want)
		}
	})
}

// Two bypass mints for one binding are one: the video and the audio of a capture are
// refused at the same moment, and one new run serves both.
//
// Mutant: a bypass caller joining nothing (the maker is asked twice).
func TestABypassMintJoinsAnotherOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		maker := makerOfOldAndNew(nil, release)
		pp := NewPotProvider(maker, &testLogger{})

		video := ask(context.Background(), t, pp, "VIDEOID", true)
		synctest.Wait()
		audio := ask(context.Background(), t, pp, "VIDEOID", true)
		synctest.Wait()
		close(release)
		for name, r := range map[string]reply{"video": <-video, "audio": <-audio} {
			if r.err != nil || r.token != "token-of-a-new-run" {
				t.Errorf("%s = %q, %v; want the token of a new run", name, r.token, r.err)
			}
		}
		if got := maker.told(); len(got) != 1 {
			t.Errorf("the maker was told %q, want one mint", got)
		}
	})
}
