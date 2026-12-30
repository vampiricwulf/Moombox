package bgutils

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type testLogger struct{}

func (l *testLogger) Debug(msg string, args ...any) {}
func (l *testLogger) Info(msg string, args ...any)  {}
func (l *testLogger) Warn(msg string, args ...any)  {}
func (l *testLogger) Error(msg string, args ...any) {}

// ---------------------------------------------------------------------------
// randomAlphaNum
// ---------------------------------------------------------------------------

func TestRandomAlphaNum(t *testing.T) {
	tests := []struct {
		name string
		n    int
	}{
		{"length_0", 0},
		{"length_1", 1},
		{"length_13", 13},
		{"length_50", 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := randomAlphaNum(tt.n)
			if len(result) != tt.n {
				t.Errorf("expected length %d, got %d", tt.n, len(result))
			}
			for _, c := range result {
				if !strings.ContainsRune(alphaNum, c) {
					t.Errorf("unexpected character %q in output", c)
				}
			}
		})
	}
}

func TestRandomAlphaNum_NotConstant(t *testing.T) {
	// Two calls with length 20 should almost certainly differ
	a := randomAlphaNum(20)
	b := randomAlphaNum(20)
	if a == b {
		t.Errorf("two random strings are identical: %q", a)
	}
}

// ---------------------------------------------------------------------------
// Finished tokens
// ---------------------------------------------------------------------------

// A finished token is handed out again for six hours, to its own binding only. After
// that the next request has a new one made, and an expired token does not stay in
// memory because nobody asks for its binding any more.
//
// Mutants: an expired token handed out; one binding answered with another's; expired
// tokens left in the map.
func TestAFinishedTokenIsKeptForSixHours(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var asked atomic.Int32
		pp := NewPotProvider(&fakeMaker{mint: func(_ context.Context, binding string, _ bool) (string, error) {
			return fmt.Sprintf("%s-%d", binding, asked.Add(1)), nil
		}}, &testLogger{})
		began := time.Now()
		expect := func(binding, want string) {
			t.Helper()
			s, err := pp.GeneratePoToken(context.Background(), binding, false)
			if err != nil || s.PoToken != want || s.ContentBinding != binding {
				t.Errorf("after %v a token for %q = %+v, %v; want %q", time.Since(began), binding, s, err, want)
			}
		}

		expect("a", "a-1")
		expect("forgotten", "forgotten-2")
		time.Sleep(3 * time.Hour)
		expect("b", "b-3")
		time.Sleep(3*time.Hour - time.Second)
		expect("a", "a-1")
		time.Sleep(time.Second)
		expect("a", "a-4")
		expect("b", "b-3")
		if _, ok := pp.sessionCache["forgotten"]; ok {
			t.Error("an expired token is still held")
		}
	})
}

// With bypassCache a finished token is no answer. The maker is asked for one from a new
// BotGuard run, and that is the one which is handed out from then on.
//
// Mutants: the cache read all the same; fresh not passed on; the new token not kept.
func TestPotProvider_BypassCache_SkipsSession(t *testing.T) {
	maker := &fakeMaker{mint: func(_ context.Context, _ string, fresh bool) (string, error) {
		if fresh {
			return "new-token", nil
		}
		return "first-token", nil
	}}
	pp := NewPotProvider(maker, &testLogger{})
	for _, step := range []struct {
		bypass bool
		want   string
	}{{false, "first-token"}, {false, "first-token"}, {true, "new-token"}, {false, "new-token"}} {
		got, err := pp.GeneratePoTokenString(context.Background(), "VIDEOID", step.bypass)
		if err != nil || got != step.want {
			t.Errorf("bypassCache %v = %q, %v; want %q", step.bypass, got, err, step.want)
		}
	}
	if got, want := maker.told(), []string{"mint VIDEOID", "mint VIDEOID fresh"}; !slices.Equal(got, want) {
		t.Errorf("the maker was told %q, want %q", got, want)
	}
}

// A mint that fails gives its error to the caller and leaves nothing behind: the next
// request asks the maker again.
func TestPotProvider_MinterError(t *testing.T) {
	broken := errors.New("mint failed")
	fail := true
	pp := NewPotProvider(&fakeMaker{mint: func(context.Context, string, bool) (string, error) {
		if fail {
			return "", broken
		}
		return "token", nil
	}}, &testLogger{})

	if s, err := pp.GeneratePoToken(context.Background(), "error-binding", false); !errors.Is(err, broken) || s != nil {
		t.Errorf("a failed mint = %+v, %v; want the maker's error and no session", s, err)
	}
	fail = false
	if got, err := pp.GeneratePoTokenString(context.Background(), "error-binding", false); err != nil || got != "token" {
		t.Errorf("the request after it = %q, %v; want a token", got, err)
	}
}

// ---------------------------------------------------------------------------
// Joining a mint in flight
// ---------------------------------------------------------------------------

func TestPotProvider_InflightDedup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		maker := &fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			<-release
			return "dedup-token", nil
		}}
		pp := NewPotProvider(maker, &testLogger{})

		var replies []<-chan reply
		for range 3 {
			replies = append(replies, ask(context.Background(), t, pp, "dedup-binding", false))
		}
		// Another binding is another mint: it is not held up by the first one.
		other := ask(context.Background(), t, pp, "other-binding", false)
		synctest.Wait()
		if got := pp.Stats().InflightWaits; got != 2 {
			t.Errorf("InflightWaits = %d, want 2: one leads the mint, the other two join it", got)
		}
		close(release)

		for i, c := range append(replies, other) {
			if r := <-c; r.err != nil || r.token != "dedup-token" {
				t.Errorf("request %d = %q, %v; want the token", i, r.token, r.err)
			}
		}
		got := maker.told()
		slices.Sort(got)
		if want := []string{"mint dedup-binding", "mint other-binding"}; !slices.Equal(got, want) {
			t.Errorf("the maker was told %q, want one mint for each binding", got)
		}
	})
}

// A caller that waits for another's mint leaves when its own context ends.
func TestPotProvider_ContextCancelDuringInflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		pp := NewPotProvider(&fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			<-release
			return "token", nil
		}}, &testLogger{})

		leader := ask(context.Background(), t, pp, "cancel-binding", false)
		synctest.Wait()
		waiter := <-ask(within(t, 50*time.Millisecond), t, pp, "cancel-binding", false)
		if !errors.Is(waiter.err, context.DeadlineExceeded) || waiter.took != 50*time.Millisecond {
			t.Errorf("the waiter = %q, %v after %v; want its own deadline after 50 ms", waiter.token, waiter.err, waiter.took)
		}
		close(release)
		if r := <-leader; r.err != nil || r.token != "token" {
			t.Errorf("the leader = %q, %v; want its token", r.token, r.err)
		}
	})
}

// A panic in the maker is that mint's error, for its caller and for those who wait for
// it. If it escaped, the mint would stay in flight for ever, and with it every later
// request for the same binding. It is a fault of the program and no bad day of YouTube's,
// so the log says where it happened, once and as an error.
//
// Mutants: the recover removed (the leader's goroutine panics); the line dropped, or
// without the stack.
func TestAPanicInTheMakerIsTheMintsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &recordingLogger{}
		release := make(chan struct{})
		var asked atomic.Int32
		pp := NewPotProvider(&fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			if asked.Add(1) == 1 {
				<-release
				panic("a nil page")
			}
			return "token", nil
		}}, logs)

		leader := ask(context.Background(), t, pp, "VIDEOID", false)
		synctest.Wait()
		waiter := ask(context.Background(), t, pp, "VIDEOID", false)
		synctest.Wait()
		close(release)
		for name, c := range map[string]<-chan reply{"the leader": leader, "the waiter": waiter} {
			if r := <-c; r.err == nil || !strings.Contains(r.err.Error(), "a nil page") {
				t.Errorf("%s = %q, %v; want an error that says what the panic said", name, r.token, r.err)
			}
		}
		faults := logs.matching(func(l logLine) bool { return l.level == "error" })
		if len(faults) != 1 {
			t.Fatalf("Error lines = %v, want one", faults)
		}
		if stack, _ := faults[0].attrs()["stack"].(string); !strings.Contains(stack, "TestAPanicInTheMakerIsTheMintsError") {
			t.Errorf("the Error line = %v, want the stack with the place of the panic", faults[0])
		}
		if r := <-ask(context.Background(), t, pp, "VIDEOID", false); r.err != nil || r.token != "token" {
			t.Errorf("the next request = %q, %v; want a token", r.token, r.err)
		}
	})
}

// ---------------------------------------------------------------------------
// OnMint
// ---------------------------------------------------------------------------

// Whoever listens hears what the maker answered, each time it was asked, a caller's own
// ended context included, and hears nothing of a request that did not reach the maker:
// a finished token, or a wait for another's mint. By then the mint is over and no lock
// is held, so the listener may take its time and may ask the provider itself.
//
// Mutants: failures alone reported, or successes alone; an ended context left out; a
// waiter or a cache hit reported as well; the listener called under the lock, or while
// the mint is still in flight.
func TestOnMintHearsEveryAnswerOfTheMaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broken := errors.New("no token today")
		release := make(chan struct{})
		pp := NewPotProvider(&fakeMaker{mint: func(ctx context.Context, binding string, _ bool) (string, error) {
			switch binding {
			case "broken":
				<-release
				return "", broken
			case "abandoned":
				<-ctx.Done()
				return "", ctx.Err()
			}
			return "token", nil
		}}, &testLogger{})
		var heard []error
		pp.OnMint(func(err error) {
			if !pp.mu.TryLock() {
				t.Error("the listener was called with the lock held")
				return
			}
			if n := len(pp.inflight); n != 0 {
				t.Errorf("the listener was called with %d mints still in flight", n)
			}
			pp.mu.Unlock()
			heard = append(heard, err)
		})
		ctx := context.Background()

		<-ask(ctx, t, pp, "good", false)
		<-ask(ctx, t, pp, "good", false) // a finished token
		leader := ask(ctx, t, pp, "broken", false)
		synctest.Wait()
		waiter := ask(ctx, t, pp, "broken", false)
		synctest.Wait()
		close(release)
		<-leader
		<-waiter
		<-ask(within(t, time.Second), t, pp, "abandoned", false)

		want := []error{nil, broken, context.DeadlineExceeded}
		if !slices.EqualFunc(heard, want, func(got, want error) bool { return errors.Is(got, want) }) {
			t.Errorf("the listener heard %v, want %v", heard, want)
		}
	})
}

// ---------------------------------------------------------------------------
// What the callers get
// ---------------------------------------------------------------------------

// A request without a binding gets one made up for it, as visitor data would be. Two
// such requests are two visitors, and each is told its binding with its token, because
// the token is good for nothing else.
func TestPotProvider_EmptyContentBinding(t *testing.T) {
	pp := NewPotProvider(&fakeMaker{}, &testLogger{})
	seen := map[string]bool{}
	for range 2 {
		token, binding, err := pp.GeneratePoTokenSession(context.Background(), "", false)
		if err != nil || binding == "" || token != "token-for-"+binding {
			t.Errorf("a token without a binding = %q for %q, %v; want one that is good for the binding named", token, binding, err)
		}
		seen[binding] = true
	}
	if len(seen) != 2 {
		t.Errorf("two requests got the bindings %v, want two different ones", seen)
	}
}

func TestPotProvider_GeneratePoTokenSession(t *testing.T) {
	pp := NewPotProvider(&fakeMaker{}, &testLogger{})
	token, actualBinding, err := pp.GeneratePoTokenSession(context.Background(), "session-binding", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token != "token-for-session-binding" {
		t.Errorf("token = %q, want the maker's", token)
	}
	if actualBinding != "session-binding" {
		t.Errorf("binding = %q, want the one asked for", actualBinding)
	}
}

// The yt-dlp plugin's route lists the minters held. There is one or there is none, and
// none is an empty list, not null.
func TestPotProvider_GetMinterCacheKeys(t *testing.T) {
	maker := &fakeMaker{}
	pp := NewPotProvider(maker, &testLogger{})
	if keys := pp.GetMinterCacheKeys(); keys == nil || len(keys) != 0 {
		t.Errorf("without a minter = %#v, want an empty list", keys)
	}
	maker.holds.Store(true)
	if keys := pp.GetMinterCacheKeys(); !slices.Equal(keys, []string{"default"}) {
		t.Errorf("with a minter = %q, want [default]", keys)
	}
}
