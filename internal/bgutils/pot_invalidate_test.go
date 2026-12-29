package bgutils

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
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
// and then get another link refused. The maker is told what the reason is.
//
// Mutants: the finished tokens kept (no second mint), or those of other bindings; the
// maker not told, or told the wrong reason, or both.
func TestNoFinishedTokenStays(t *testing.T) {
	for name, tc := range map[string]struct {
		letGo func(*PotProvider)
		told  string
	}{
		"LinkRefused":      {(*PotProvider).LinkRefused, "link refused"},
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

// The maker sees each token once, when it makes it. How old a refused link can be depends
// on when its token was handed out, which can be hours later. So a report says when that was
// done last with one that was finished already.
//
// Mutants: the time left out; also taken for a token that has just been made, be it the first
// for its binding or a new one in place of a finished one; only the first hand-out noted.
func TestAReportSaysWhenATokenWasLastHandedOut(t *testing.T) {
	type request struct {
		at      time.Duration
		binding string
		bypass  bool
	}
	for name, tc := range map[string]struct {
		requests []request
		want     time.Duration // -1 for never
	}{
		"nobody has asked":       {nil, -1},
		"one that was just made": {[]request{{0, "a", false}}, -1},
		"a finished one":         {[]request{{0, "a", false}, {time.Hour, "a", false}}, time.Hour},
		"a finished one, twice":  {[]request{{0, "a", false}, {time.Hour, "a", false}, {2 * time.Hour, "a", false}}, 2 * time.Hour},
		"two of them":            {[]request{{0, "a", false}, {0, "b", false}, {time.Hour, "a", false}, {2 * time.Hour, "b", false}}, 2 * time.Hour},
		"a new one in its place": {[]request{{0, "a", false}, {time.Hour, "a", false}, {2 * time.Hour, "a", true}}, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				maker := &fakeMaker{}
				pp := NewPotProvider(maker, &testLogger{})
				start := time.Now()
				for _, r := range tc.requests {
					time.Sleep(time.Until(start.Add(r.at)))
					if _, err := pp.GeneratePoTokenString(context.Background(), r.binding, r.bypass); err != nil {
						t.Fatalf("no token for %s: %v", r.binding, err)
					}
				}
				time.Sleep(3 * time.Hour)
				pp.LinkRefused()
				want := time.Time{}
				if tc.want >= 0 {
					want = start.Add(tc.want)
				}
				if !maker.handedOut.Equal(want) {
					t.Errorf("the maker hears of %v, want %v (the first request was at %v)", maker.handedOut, want, start)
				}
			})
		})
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
