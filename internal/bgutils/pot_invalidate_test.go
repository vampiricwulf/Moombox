package bgutils

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// mustMint asks for a token for each binding, one after the other.
func mustMint(t *testing.T, pp *PotProvider, bindings ...string) {
	t.Helper()
	for _, b := range bindings {
		if got, err := pp.GeneratePoTokenString(context.Background(), b, false); err != nil || got != "token-for-"+b {
			t.Fatalf("a token for %q = %q, %v", b, got, err)
		}
	}
}

// InvalidateCaches lets everything go, on both sides: no finished token is handed out
// again, and the maker drops what it makes new ones with. Cleanup does the same.
//
// Mutants: the finished tokens kept (no second mint); the maker not told.
func TestInvalidateCachesReachesTheMaker(t *testing.T) {
	for name, letGo := range map[string]func(*PotProvider){
		"InvalidateCaches": (*PotProvider).InvalidateCaches,
		"Cleanup":          (*PotProvider).Cleanup,
	} {
		t.Run(name, func(t *testing.T) {
			maker := &fakeMaker{}
			pp := NewPotProvider(maker, &testLogger{})
			mustMint(t, pp, "a", "b")
			letGo(pp)
			mustMint(t, pp, "a", "b")
			if got, want := maker.told(), []string{"mint a", "mint b", "drop", "mint a", "mint b"}; !slices.Equal(got, want) {
				t.Errorf("the maker was told %q, want %q", got, want)
			}
		})
	}
}

// InvalidateIntegrityTokens is for the next token only: the finished ones stay.
//
// Mutants: the finished tokens dropped too (a second mint for a); the maker not told.
func TestInvalidateIntegrityTokensKeepsFinishedTokens(t *testing.T) {
	maker := &fakeMaker{}
	pp := NewPotProvider(maker, &testLogger{})
	mustMint(t, pp, "a")
	pp.InvalidateIntegrityTokens()
	mustMint(t, pp, "a", "b")
	if got, want := maker.told(), []string{"mint a", "drop", "mint b"}; !slices.Equal(got, want) {
		t.Errorf("the maker was told %q, want %q", got, want)
	}
}

// A refused link of one video says nothing about the finished tokens of the others: a
// recording that runs well must not have to make a new one because of it.
//
// Mutants: LinkRefused dropping the finished tokens (a and b are minted again); the
// maker told to drop instead.
func TestLinkRefusedKeepsOtherTokens(t *testing.T) {
	maker := &fakeMaker{}
	pp := NewPotProvider(maker, &testLogger{})
	mustMint(t, pp, "a", "b")
	pp.LinkRefused()
	mustMint(t, pp, "a", "b")
	if got, want := maker.told(), []string{"mint a", "mint b", "link refused"}; !slices.Equal(got, want) {
		t.Errorf("the maker was told %q, want %q", got, want)
	}
}

// Letting go never makes anything: a mint would start a script worker, and Cleanup
// runs while Moombox shuts down.
//
// Mutant: any of the four asking for a new token.
func TestCleanupStartsNothing(t *testing.T) {
	maker := &fakeMaker{}
	pp := NewPotProvider(maker, &testLogger{})
	mustMint(t, pp, "a")
	pp.LinkRefused()
	pp.InvalidateIntegrityTokens()
	pp.InvalidateCaches()
	pp.Cleanup()
	if got, want := maker.told(), []string{"mint a", "link refused", "drop", "drop", "drop"}; !slices.Equal(got, want) {
		t.Errorf("the maker was told %q, want %q", got, want)
	}
}

// A mint that began before one of these calls is made with what the call has just
// thrown away. Whoever waits for it gets it, because an old token is better than none,
// but nobody after them. The same goes for a mint that slips in while the maker is
// being told, when it still holds the old minter.
//
// Mutants: one of the three not moving cacheGen (its rows hand out token-1 again);
// cacheGen moved before the maker is told (the "slips in" rows do); the maker told with
// the provider's lock held (they hang, because nobody can ask in the meantime).
func TestATokenFromBeforeIsHandedOutButNotKept(t *testing.T) {
	for name, letGo := range map[string]func(*PotProvider){
		"LinkRefused":               (*PotProvider).LinkRefused,
		"InvalidateCaches":          (*PotProvider).InvalidateCaches,
		"InvalidateIntegrityTokens": (*PotProvider).InvalidateIntegrityTokens,
	} {
		for _, slipsIn := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, slips in %v", name, slipsIn), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					release := make(chan struct{})
					var asked atomic.Int32
					maker := &fakeMaker{mint: func(context.Context, string, bool) (string, error) {
						n := asked.Add(1)
						<-release
						return fmt.Sprintf("token-%d", n), nil
					}}
					pp := NewPotProvider(maker, &testLogger{})

					var before []<-chan reply
					begin := func() {
						for range 2 { // the one that leads, and one that waits for it
							before = append(before, ask(context.Background(), t, pp, "VIDEOID", false))
							synctest.Wait()
						}
					}
					if slipsIn {
						maker.whileTold = begin
					} else {
						begin()
					}
					letGo(pp)
					close(release)
					for i, c := range before {
						if r := <-c; r.err != nil || r.token != "token-1" {
							t.Errorf("request %d from before = %q, %v; want the token of the mint that it waited for", i, r.token, r.err)
						}
					}
					if r := <-ask(context.Background(), t, pp, "VIDEOID", false); r.token != "token-2" {
						t.Errorf("the next request = %q, %v; want a new token, not the one from before", r.token, r.err)
					}
				})
			})
		}
	}
}
