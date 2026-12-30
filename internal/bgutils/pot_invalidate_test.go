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

// A mint that slips in while the maker is being told of a refused link is made with what
// the report is about to throw away. Whoever waits for it gets it, because an old token
// is better than none, but nobody after them.
//
// Mutants: cacheGen not moved, or moved before the maker is told (token-1 is handed out
// again); the maker told with the provider's lock held (it hangs, because nobody can ask
// in the meantime).
func TestATokenFromBeforeIsHandedOutButNotKept(t *testing.T) {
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
		maker.whileTold = func() {
			for range 2 { // the one that leads, and one that waits for it
				before = append(before, ask(context.Background(), t, pp, "VIDEOID", false))
				synctest.Wait()
			}
		}
		reportLink(pp)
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
}
