package bgutils

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// A caller that waits for another's mint for the same binding does not get that one's
// own leaving as its answer: a monitor's probe that is cancelled must not hand
// "context canceled" to a job's mint for the same video, which would go on without a
// token and be refused. It asks again for itself.
//
// Mutant: no retry when the leader has left (the waiter returns context.Canceled).
func TestALeadersCancellationIsNotTheWaitersAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var asked atomic.Int32
		pp := NewPotProvider(&fakeMaker{mint: func(ctx context.Context, _ string, _ bool) (string, error) {
			if asked.Add(1) == 1 {
				<-ctx.Done()
				return "", fmt.Errorf("opening a page: %w", ctx.Err())
			}
			return "the-waiters-own", nil
		}}, &testLogger{})

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		defer cancelLeader()
		leader := ask(leaderCtx, t, pp, "SAMEVIDEO", false)
		synctest.Wait()
		waiter := ask(context.Background(), t, pp, "SAMEVIDEO", false)
		synctest.Wait()
		if got := pp.Stats().InflightWaits; got != 1 {
			t.Errorf("InflightWaits = %d, want 1: the waiter did not join the leader's mint", got)
		}

		cancelLeader()
		if r := <-leader; !errors.Is(r.err, context.Canceled) {
			t.Errorf("the leader = %q, %v; want its own cancellation", r.token, r.err)
		}
		if r := <-waiter; r.err != nil || r.token != "the-waiters-own" {
			t.Errorf("the waiter, whose context is live, = %q, %v; want a token of its own", r.token, r.err)
		}
	})
}
