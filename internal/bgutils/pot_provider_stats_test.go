package bgutils

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
)

// TestStatsZeroOnFreshProvider verifies a fresh provider returns
// all-zero counters.
func TestStatsZeroOnFreshProvider(t *testing.T) {
	pp := NewPotProvider(&fakeMaker{}, &testLogger{})

	got := pp.Stats()
	want := PotStats{}
	if got != want {
		t.Errorf("Stats on fresh provider: want zero, got %+v", got)
	}
}

// TestStatsCountEachRequestWhereItEnded runs one request of every kind and checks
// after each that its own counter moved and no other: a mint, a finished token, a
// failed mint with one caller waiting for it, and a caller without the time to wait
// that is turned away because no script worker can be started. The last one never
// reaches the maker, so it is an error without a failed mint.
//
// Mutants: any counter not moved, or moved by another kind of request; the waiter of a
// failed mint counted as an error of its own.
func TestStatsCountEachRequestWhereItEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		fail := false
		maker := &fakeMaker{}
		maker.mint = func(context.Context, string, bool) (string, error) {
			if fail {
				<-release
				return "", errors.New("no token today")
			}
			return "token", nil
		}
		pp := NewPotProvider(maker, &testLogger{})
		ctx := context.Background()
		check := func(after string, want PotStats) {
			t.Helper()
			if got := pp.Stats(); got != want {
				t.Errorf("after %s: %+v, want %+v", after, got, want)
			}
		}

		<-ask(ctx, t, pp, "a", false)
		check("a mint", PotStats{MintsOK: 1})
		<-ask(ctx, t, pp, "a", false)
		check("a finished token", PotStats{MintsOK: 1, SessionHits: 1})

		fail = true
		leader := ask(ctx, t, pp, "b", false)
		synctest.Wait()
		waiter := ask(ctx, t, pp, "b", false)
		synctest.Wait()
		maker.down.Store(true)
		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if r := <-ask(short, t, pp, "b", false); !errors.Is(r.err, jshost.ErrUnavailable) {
			t.Errorf("a caller without the time to wait = %q, %v; want ErrUnavailable", r.token, r.err)
		}
		check("a caller turned away", PotStats{MintsOK: 1, SessionHits: 1, InflightWaits: 1, GenerateErrors: 1})
		close(release)
		<-leader
		<-waiter
		check("a failed mint", PotStats{MintsOK: 1, SessionHits: 1, InflightWaits: 1, GenerateErrors: 2, MintsFailed: 1})
	})
}
