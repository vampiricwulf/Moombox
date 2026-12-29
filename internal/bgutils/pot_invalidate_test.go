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

// Everything goes, on both sides: no finished token is handed out again, for no binding,
// and the maker drops what it makes new ones with. A refused link is one of the reasons,
// because a finished token can be refused for the same one: it would wait here for hours
// and then get another link refused. The maker is told what the reason is, and which link
// was refused.
//
// Mutants: the finished tokens kept (no second mint), or those of other bindings; the
// maker not told, or told the wrong reason, or both; the two times of the link swapped.
func TestNoFinishedTokenStays(t *testing.T) {
	for name, tc := range map[string]struct {
		letGo func(*PotProvider)
		told  string
	}{
		"LinkRefused":      {reportLink, linkReported},
		"InvalidateCaches": {(*PotProvider).InvalidateCaches, "drop"},
		"Cleanup":          {(*PotProvider).Cleanup, "drop"},
	} {
		t.Run(name, func(t *testing.T) {
			maker := &fakeMaker{}
			pp := NewPotProvider(maker, &testLogger{})
			mustMint(t, pp, "a", "b")
			tc.letGo(pp)
			mustMint(t, pp, "a", "b")
			if got, want := maker.told(), []string{"mint a", "mint b", tc.told, "mint a", "mint b"}; !slices.Equal(got, want) {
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

// Letting go never makes anything: a mint would start a script worker, and Cleanup
// runs while Moombox shuts down.
//
// Mutant: any of the four asking for a new token.
func TestCleanupStartsNothing(t *testing.T) {
	maker := &fakeMaker{}
	pp := NewPotProvider(maker, &testLogger{})
	mustMint(t, pp, "a")
	reportLink(pp)
	pp.InvalidateIntegrityTokens()
	pp.InvalidateCaches()
	pp.Cleanup()
	if got, want := maker.told(), []string{"mint a", linkReported, "drop", "drop", "drop"}; !slices.Equal(got, want) {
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
		"LinkRefused":               reportLink,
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
