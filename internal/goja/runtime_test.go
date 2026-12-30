package goja

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// --- RunStringWithTimeout (audit goja.md Q1) ---

func TestRunStringWithTimeoutSuccess(t *testing.T) {
	vm := NewPlainRuntime()
	v, err := RunStringWithTimeout(context.Background(), vm, "1 + 2", 1*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v == nil || v.ToInteger() != 3 {
		t.Errorf("expected 3, got %v", v)
	}
}

func TestRunStringWithTimeoutTimeoutFires(t *testing.T) {
	vm := NewPlainRuntime()
	// Infinite loop — must hit the timeout branch.
	_, err := RunStringWithTimeout(context.Background(), vm, "while (true) {}", 100*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, ErrExecutionTimeout) {
		t.Errorf("want ErrExecutionTimeout, got: %v", err)
	}
}

func TestRunStringWithTimeoutContextCancel(t *testing.T) {
	vm := NewPlainRuntime()
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel almost immediately — JS loop forever.
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	_, err := RunStringWithTimeout(ctx, vm, "while (true) {}", 5*time.Second)
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrExecutionTimeout) {
		t.Errorf("expected context.Canceled and no timeout, got: %v", err)
	}
}

// TestRunStringWithTimeoutVMReusableAfterTimeout locks the post-timeout
// invariant: vm.ClearInterrupt is called after the goroutine settles
// so the runtime stays usable. Pre-Q1 the Interrupt flag persisted
// and the next RunString tripped immediately. This regression buffer
// runs JS that loops, hits the timeout, then runs JS that should
// succeed on the same VM.
func TestRunStringWithTimeoutVMReusableAfterTimeout(t *testing.T) {
	vm := NewPlainRuntime()
	// Hit the timeout once.
	_, err := RunStringWithTimeout(context.Background(), vm, "while (true) {}", 50*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout on first run")
	}
	// Now run something that should succeed — the runtime must not
	// be poisoned by the prior interrupt.
	v, err := RunStringWithTimeout(context.Background(), vm, "40 + 2", 1*time.Second)
	if err != nil {
		t.Fatalf("VM should be reusable after timeout, got: %v", err)
	}
	if v == nil || v.ToInteger() != 42 {
		t.Errorf("expected 42, got %v", v)
	}
}

// TestRunStringWithTimeoutPropagatesRunStringError covers the success-
// path-with-RunString-error case (e.g. ReferenceError / SyntaxError
// thrown by the JS code itself). Should return the RunString error
// untouched, not wrap it.
func TestRunStringWithTimeoutPropagatesRunStringError(t *testing.T) {
	vm := NewPlainRuntime()
	_, err := RunStringWithTimeout(context.Background(), vm, "thisIsNotDefined.foo()", 1*time.Second)
	if err == nil {
		t.Fatal("expected RunString error")
	}
	// Goja surfaces the JS error as the underlying string; we just want
	// to confirm it's not the timeout / context-cancel sentinel.
	if strings.Contains(err.Error(), "execution timeout") {
		t.Errorf("error should not be timeout, got: %v", err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error should not be context error, got: %v", err)
	}
}
