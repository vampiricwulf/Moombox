package bgutils

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// A time limit that ran out INSIDE a mint, such as the one on reading YouTube's
// homepage, is the answer for those who wait for it, not the leader's leaving.
// Otherwise every waiter would run the doomed mint again in turn, each held up by the
// one before it, the last for all of them. The leader here has as little time as the
// recovery from a 403, which is no reason to ask again either: the mint did not fail for
// want of time to wait for a worker.
//
// Mutants: retry on `isContextErr(entry.err) && ctx.Err() == nil`, without leaderGone, or
// on any failure of a leader whose time is short (the waiters' own mints reach the maker).
func TestAMintTimeoutIsTheWaitersAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		maker := &fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			<-release
			return "", fmt.Errorf("reading YouTube's homepage: %w", context.DeadlineExceeded)
		}}
		pp := NewPotProvider(maker, &testLogger{})

		replies := []<-chan reply{ask(within(t, 45*time.Second), t, pp, "SAMEVIDEO", false)}
		synctest.Wait() // the leader
		for range 3 {
			replies = append(replies, ask(context.Background(), t, pp, "SAMEVIDEO", false))
		}
		synctest.Wait()
		if got := pp.Stats().InflightWaits; got != 3 {
			t.Errorf("InflightWaits = %d, want 3: the others did not join the leader's mint", got)
		}
		close(release)

		for i, c := range replies {
			if r := <-c; !errors.Is(r.err, context.DeadlineExceeded) {
				t.Errorf("request %d = %q, %v; want the mint's own time limit", i, r.token, r.err)
			}
		}
		if got := maker.told(); len(got) != 1 {
			t.Errorf("the maker was told %q, want the leader's mint alone", got)
		}
	})
}
