package bgutils

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// reportLink reports a refused link to the provider. It has carried "a-token" since
// half past ten, and began at ten.
func reportLink(pp *PotProvider) {
	began := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	pp.LinkRefused("a-token", began.Add(30*time.Minute), began)
}

// linkReported is what the maker is told then.
const linkReported = "link refused a-token 10:30:00 10:00:00"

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

	mu    sync.Mutex
	calls []string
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

func (m *fakeMaker) LinkRefused(token string, since, linkSince time.Time) {
	m.note(fmt.Sprintf("link refused %s %s %s", token, since.Format(time.TimeOnly), linkSince.Format(time.TimeOnly)))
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
