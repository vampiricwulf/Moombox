package cipher

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/vampiricwulf/Moombox/internal/httpx/httpxtest"
)

// Two extractions ask for the same new player's STS at once, and the one
// that asked first is cancelled while the player JS is still downloading.
// The cancelled one leaves with its own context's error; the other, whose
// context is live, gets the STS from the same single download. It used to be
// handed the first caller's context.Canceled, which extractSTS turns into
// "no STS": that extraction's player requests went out without a
// signatureTimestamp.
//
// Mutants: the fetch run on the first caller's context (the second caller
// gets context.Canceled); a waiter that starts a fetch of its own instead of
// sharing (GETs 2).
func TestStsACancelledFirstCallerDoesNotPoisonTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const playerURL = "https://www.youtube.com/s/player/abcd1234/player_ias.vflset/en_US/base.js"
		var gets atomic.Int32
		serve := make(chan struct{})
		orig := playerHTTPClient
		playerHTTPClient = httpxtest.NewClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gets.Add(1)
			<-serve
			_, _ = w.Write([]byte(`var cfg={signatureTimestamp:19834,other:1};`))
		}))
		defer func() { playerHTTPClient = orig }()
		pc, err := NewPlayerCache(t.TempDir(), testLogger{})
		if err != nil {
			t.Fatal(err)
		}
		sc := NewStsCache()

		type answer struct {
			sts string
			err error
		}
		firstCtx, cancelFirst := context.WithCancel(context.Background())
		defer cancelFirst()
		first := make(chan answer, 1)
		go func() {
			sts, err := sc.GetSts(firstCtx, pc, playerURL)
			first <- answer{sts, err}
		}()
		synctest.Wait() // the first caller's download is held by the server
		second := make(chan answer, 1)
		go func() {
			sts, err := sc.GetSts(context.Background(), pc, playerURL)
			second <- answer{sts, err}
		}()
		synctest.Wait()

		cancelFirst()
		if got := <-first; !errors.Is(got.err, context.Canceled) {
			t.Errorf("cancelled caller = %q, %v; want its own context.Canceled", got.sts, got.err)
		}
		close(serve)
		if got := <-second; got.err != nil || got.sts != "19834" {
			t.Errorf("caller with a live context = %q, %v; want the STS 19834", got.sts, got.err)
		}
		if n := gets.Load(); n != 1 {
			t.Errorf("player GETs = %d, want the one shared download", n)
		}
	})
}
