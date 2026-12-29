package jsengine

import (
	"bytes"
	"fmt"
	"strings"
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
			for call := range 20 {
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

func TestWaitingIsNotRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		holder, waiter := takingTurns(t)
		define(t, waiter, "nap", func(string) string { time.Sleep(10 * time.Millisecond); return "" })
		waiter.SetLimit(200 * time.Millisecond)
		time.AfterFunc(time.Second, hold(t, holder))
		start := time.Now()
		_, err := waiter.Eval("for(;;)nap()")
		if took := time.Since(start); err != ErrStopped || took != 1200*time.Millisecond {
			t.Errorf("Eval gave %v after %v, want ErrStopped after 1 s of waiting and its 200 ms", err, took)
		}
	})
}

// A token must not wait behind everything that a player still has to solve.
func TestTurnsAlternate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		busy, waiter := takingTurns(t)
		define(t, busy, "nap", func(string) string { time.Sleep(10 * time.Millisecond); return "" })
		result := inBackground(t, func() error {
			for range 10 {
				if _, err := busy.Eval("nap()"); err != nil {
					return err
				}
			}
			return nil
		})
		synctest.Wait() // the first of the ten calls is running
		start := time.Now()
		eval(t, waiter, "1")
		if waited := time.Since(start); waited != 10*time.Millisecond {
			t.Errorf("waited %v, want 10 ms for the call in progress", waited)
		}
		if err := <-result; err != nil {
			t.Error(err)
		}
	})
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

func TestAnEndedScriptGivesTheTurnBack(t *testing.T) {
	stuck, other := open(t, 64*mb), open(t, 64*mb)
	running := make(chan struct{})
	define(t, stuck, "begin", func(string) string { close(running); return "" })
	result := inBackground(t, func() error {
		endsInTime(t, stuck, false, func() error {
			_, err := stuck.Eval("begin();for(;;)(async function(){for(;;){}})()")
			return err
		})
		return nil
	})
	<-running
	start := time.Now()
	if got := eval(t, other, "1"); got != "1" {
		t.Errorf("the other engine gave %q, want 1", got)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Errorf("the other engine waited %v for a script with a limit of 200 ms", waited)
	}
	<-result
}

func TestAPanicGivesTheTurnBack(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *Engine){
		"in a host function": func(t *testing.T, e *Engine) {
			define(t, e, "fail", func(string) string { panic("no") })
		},
		"inside the engine": func(t *testing.T, e *Engine) {
			define(t, e, "fail", func(string) string { return "" })
			lib.XJS_SetInterruptHandler(e.tls, e.runtime, e.callback(func(*libc.TLS, uintptr, uintptr) int32 { panic("no") }), 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failing, other := takingTurns(t)
				prepare(t, failing)
				got := func() (p any) {
					defer func() { p = recover() }()
					failing.Eval("fail();for(;;){}")
					return nil
				}()
				if got != "no" {
					t.Fatalf("the script ended with %v, want the panic", got)
				}
				if got := eval(t, other, "1"); got != "1" {
					t.Errorf("the other engine gave %q, want 1", got)
				}
			})
		})
	}
}

// An engine from New runs script all the while, on Windows with the turn that
// all of them share.
func TestWhatNeedsNoTurn(t *testing.T) {
	defer hold(t, open(t, 64*mb))()
	result := inBackground(t, func() error {
		code, err := Compile("typeof Date", StripAll)
		if err != nil {
			return err
		}
		e, err := NewWithoutDates(64 * mb)
		if err != nil {
			return err
		}
		defer e.Close()
		if got, err := e.Eval("typeof Date"); got != "undefined" || err != nil {
			t.Errorf("typeof Date is %q, %v, want undefined", got, err)
		}
		if err := e.RunJobs(); err != nil {
			return err
		}
		return e.RunCompiled(bytes.NewReader(code), len(code))
	})
	select {
	case err := <-result:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Error("compiling, or an engine without dates, waits for the script of another engine")
	}
}

// everythingReachable lists the path of every property that a script can reach
// from the global object, from what only syntax gives it, and from there on
// through values, accessors and prototypes.
const everythingReachable = `(function(){
	var paths=[],seen=new Set(),queue=[[globalThis,'global'],
		[function(){},'function'],[function*(){},'generator'],[async function(){},'async'],[async function*(){},'asyncGenerator'],
		[(function*(){})(),'generated'],[(async function*(){})(),'asyncGenerated'],[(function(){return arguments})(),'arguments'],
		[(function(){'use strict';return arguments})(),'strictArguments'],[/./,'regexp'],[[].values(),'array'],['a'.matchAll(/a/g),'matches'],
		[''[Symbol.iterator](),'string'],[new Map().keys(),'map'],[new Set().keys(),'set'],[Iterator.from({next:1}),'wrapped'],
		[[].values().map(String),'helper'],[Promise.resolve(),'promise'],[Proxy.revocable({},{}),'proxy'],[Symbol.prototype,'symbol']];
	while(queue.length){
		var at=queue.shift(),o=at[0],path=at[1];
		if(o===null||typeof o!=='object'&&typeof o!=='function'||seen.has(o))continue;
		seen.add(o);
		queue.push([Object.getPrototypeOf(o),path+'.(prototype)']);
		Reflect.ownKeys(o).forEach(function(key){
			var p=Object.getOwnPropertyDescriptor(o,key),name=path+'.'+String(key);
			paths.push(name);
			queue.push([p.value,name],[p.get,name+'.(get)'],[p.set,name+'.(set)']);
		});
	}
	return paths.join('\n');
})()`

func TestNoWayBackToDates(t *testing.T) {
	without, err := NewWithoutDates(64 * mb)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(without.Close)
	var want []string
	dates := 0
	for path := range strings.Lines(eval(t, open(t, 64*mb), everythingReachable)) {
		if strings.HasPrefix(path, "global.Date") {
			dates++
			continue
		}
		want = append(want, path)
	}
	if dates < 50 {
		t.Fatalf("the search found only %d properties of Date where it exists", dates)
	}
	got := eval(t, without, everythingReachable)
	if got != strings.Join(want, "") {
		t.Errorf("an engine without dates differs in more than Date:\n%s", firstDifference(got, strings.Join(want, "")))
	}
}

// firstDifference shows the line in which two texts part.
func firstDifference(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			return fmt.Sprintf("line %d: got %q, want %q", i, g[i], w[i])
		}
	}
	return fmt.Sprintf("got %d lines, want %d", len(g), len(w))
}
