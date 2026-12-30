package jsengine

import (
	"bytes"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"modernc.org/libc"
	lib "modernc.org/libquickjs"
)

// Without turns two engines on Windows get each other's dates here, whatever
// the zone of the machine.
func TestLocalDatesSideBySide(t *testing.T) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, month := range []time.Month{time.January, time.July} {
		wg.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panic: %v", r)
				}
			}()
			e, err := New(64 * mb)
			if err != nil {
				t.Error(err)
				return
			}
			defer e.Close()
			first := time.Date(2026, month, 1, 0, 0, 0, 0, time.Local)
			_, offset := first.Zone()
			src := fmt.Sprintf("for(var wrong=0,i=0;i<1000;i++){var d=new Date(2026,%d,1);"+
				"if(+d!==%d||d.getTimezoneOffset()!==%d)wrong++}wrong", month-1, first.UnixMilli(), -offset/60)
			<-start
			for call := range 5 {
				if got, err := e.Eval(src); got != "0" || err != nil {
					t.Errorf("1 %v, call %d: %s of 1000 dates wrong, %v", month, call, got, err)
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

// takingTurns returns two engines that take turns on every system. The turn is
// their own, so that a synctest bubble sees who waits for it.
func takingTurns(t *testing.T) (*Engine, *Engine) {
	t.Helper()
	turn := make(chan struct{}, 1)
	a, b := open(t, 64*mb), open(t, 64*mb)
	a.turn, b.turn = turn, turn
	return a, b
}

// inBackground calls f in a goroutine and returns a channel with its result.
func inBackground(t *testing.T, f func() error) <-chan error {
	result := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		result <- f()
	}()
	return result
}

// hold has e run a script until release is called.
func hold(t *testing.T, e *Engine) (release func()) {
	t.Helper()
	running, done := make(chan struct{}), make(chan struct{})
	define(t, e, "hold", func(string) string { close(running); <-done; return "" })
	result := inBackground(t, func() error { _, err := e.Eval("hold()"); return err })
	<-running
	return func() {
		close(done)
		if err := <-result; err != nil {
			t.Errorf("the script that held the turn: %v", err)
		}
	}
}

func TestScriptWaitsForItsTurn(t *testing.T) {
	code, err := Compile("globalThis.ran=1", StripAll)
	if err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func(*Engine) error{
		"Eval":        func(e *Engine) error { _, err := e.Eval("globalThis.ran=1"); return err },
		"RunCompiled": func(e *Engine) error { return e.RunCompiled(bytes.NewReader(code), len(code)) },
		"RunJobs":     func(e *Engine) error { return e.RunJobs() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				holder, waiter := takingTurns(t)
				eval(t, waiter, "Promise.resolve().then(function(){globalThis.ran=1})")
				release := hold(t, holder)
				result := inBackground(t, func() error { return call(waiter) })
				synctest.Wait()
				if len(result) > 0 {
					t.Error("it returned while another engine ran script")
				}
				release()
				if err := <-result; err != nil {
					t.Error(err)
				}
				if got := eval(t, waiter, "ran"); got != "1" {
					t.Errorf("ran = %s, want 1", got)
				}
			})
		})
	}
}

func TestStopEndsAWaitingCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		holder, waiter := takingTurns(t)
		define(t, waiter, "halt", func(string) string { waiter.Stop(); return "" })
		release := hold(t, holder)
		result := inBackground(t, func() error { _, err := waiter.Eval("globalThis.ran=1"); return err })
		synctest.Wait()
		waiter.Stop()
		if err := <-result; err != ErrStopped { // the other engine still has the turn
			t.Errorf("the waiting call gave %v, want ErrStopped", err)
		}
		waiter.Stop() // nothing waits or runs now
		release()
		// A trace of a Stop would show in some of these: the turn is free too.
		for range 20 {
			if got := eval(t, waiter, "typeof ran"); got != "undefined" {
				t.Fatal("the stopped call ran its script")
			}
		}
		for range 20 {
			if _, err := waiter.Eval("halt()"); err != ErrStopped {
				t.Fatalf("a running call gave %v, want ErrStopped", err)
			}
			if got := eval(t, waiter, "1"); got != "1" {
				t.Fatalf("the call after it gave %q, want 1", got)
			}
		}
	})
}

// A panic inside the engine takes frames away to which its memory still points.
// So nothing may run on it any more, while every other engine has to.
func TestAPanicGivesTheTurnBack(t *testing.T) {
	code, err := Compile("for(;;){}", StripAll)
	if err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func(*Engine){
		"Eval":        func(e *Engine) { e.Eval("for(;;){}") },
		"RunCompiled": func(e *Engine) { e.RunCompiled(bytes.NewReader(code), len(code)) },
		"RunJobs":     func(e *Engine) { e.RunJobs() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failing, other := takingTurns(t)
				eval(t, failing, "Promise.resolve().then(function(){for(;;){}})")
				lib.XJS_SetInterruptHandler(failing.tls, failing.runtime, failing.callback(func(*libc.TLS, uintptr, uintptr) int32 { panic("no") }), 0)
				got := func() (p any) {
					defer func() { p = recover() }()
					call(failing)
					return nil
				}()
				if got != "no" {
					t.Fatalf("the script ended with %v, want the panic", got)
				}
				if got := eval(t, other, "1"); got != "1" {
					t.Errorf("the other engine gave %q, want 1", got)
				}
				if got, err := failing.Eval("1"); err == nil {
					t.Errorf("the engine that panicked still answers %q, want an error", got)
				}
			})
		})
	}
}
