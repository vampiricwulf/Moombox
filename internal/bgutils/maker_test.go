package bgutils

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeMaker is a TokenMaker that answers as a test wants and records what it was
// told, in order.
type fakeMaker struct {
	// mint answers Mint. Without it the token is "token-for-" and the binding.
	mint func(ctx context.Context, binding string, fresh bool) (string, error)
	// whileTold runs inside LinkRefused and Drop, before they return.
	whileTold func()
	// whileAsked runs inside CanStart, before it answers.
	whileAsked func()

	down  atomic.Bool // no script worker can be started
	holds atomic.Bool // a minter is held

	mu        sync.Mutex
	calls     []string
	handedOut time.Time // what the last report of a refused link said
}

func (m *fakeMaker) note(call string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, call)
}

// told is everything that the maker was told so far.
func (m *fakeMaker) told() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

func (m *fakeMaker) Mint(ctx context.Context, binding string, fresh bool) (string, error) {
	call := "mint " + binding
	if fresh {
		call += " fresh"
	}
	m.note(call)
	if m.mint != nil {
		return m.mint(ctx, binding, fresh)
	}
	return "token-for-" + binding, nil
}

func (m *fakeMaker) LinkRefused(lastHandedOut time.Time) {
	m.note("link refused")
	m.mu.Lock()
	m.handedOut = lastHandedOut
	m.mu.Unlock()
	if m.whileTold != nil {
		m.whileTold()
	}
}

func (m *fakeMaker) Drop() {
	m.note("drop")
	if m.whileTold != nil {
		m.whileTold()
	}
}

func (m *fakeMaker) HoldsMinter() bool { return m.holds.Load() }

func (m *fakeMaker) CanStart() bool {
	if m.whileAsked != nil {
		m.whileAsked()
	}
	return !m.down.Load()
}

// reply is what one request came to, and how long it took.
type reply struct {
	token string
	err   error
	took  time.Duration
}

// ask makes one request on a goroutine of its own.
func ask(ctx context.Context, t *testing.T, pp *PotProvider, binding string, bypassCache bool) <-chan reply {
	t.Helper()
	out := make(chan reply, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a request panicked: %v", r)
				close(out)
			}
		}()
		start := time.Now()
		token, err := pp.GeneratePoTokenString(ctx, binding, bypassCache)
		out <- reply{token, err, time.Since(start)}
	}()
	return out
}
