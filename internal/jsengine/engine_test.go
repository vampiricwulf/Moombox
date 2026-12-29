package jsengine

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"modernc.org/libc"
	lib "modernc.org/libquickjs"

	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// TestMain runs the package's tests through treeguard.Run, which fails the
// run when they leave a file in this directory.
func TestMain(m *testing.M) { os.Exit(treeguard.Run(m)) }

const mb = 1 << 20

// open returns an engine that is closed when the test ends.
func open(t *testing.T, memoryLimit int) *Engine {
	t.Helper()
	e, err := New(memoryLimit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

// eval runs a script that must not fail.
func eval(t *testing.T, e *Engine, src string) string {
	t.Helper()
	out, err := e.Eval(src)
	if err != nil {
		t.Fatalf("Eval(%.80q): %v", src, err)
	}
	return out
}

func define(t *testing.T, e *Engine, name string, fn func(string) string) {
	t.Helper()
	if err := e.Define(name, fn); err != nil {
		t.Fatal(err)
	}
}

func TestEval(t *testing.T) {
	e := open(t, 64*mb)
	for _, c := range []struct{ src, want string }{
		{"1+1", "2"},
		{"undefined", "undefined"},
		{"'ü\\u0000x'", "ü\x00x"},
		{"({toString:function(){return 'mine'}})", "mine"},
	} {
		if got := eval(t, e, c.src); got != c.want {
			t.Errorf("Eval(%q) = %q, want %q", c.src, got, c.want)
		}
	}
	for _, c := range []struct{ src, want string }{
		{"null.x", "TypeError"},
		{"1+", "SyntaxError"},
		{"throw 'plain'", "plain"},
		{"throw {toString:function(){throw 1}}", "no text"},
		{"({toString:function(){throw 'unreadable'}})", "unreadable"},
	} {
		got, err := e.Eval(c.src)
		if got != "" || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Eval(%q) = %q, %v, want an error with %q", c.src, got, err, c.want)
		}
	}
}

func TestTheLimitStopsAnEndlessLoop(t *testing.T) {
	e := open(t, 64*mb)
	define(t, e, "nap", func(string) string { time.Sleep(5 * time.Millisecond); return "" })
	e.SetLimit(200 * time.Millisecond)
	for _, src := range []string{
		"for(;;){}",
		"try{for(;;){}}finally{}",
		"(async function(){for(;;){}})()",         // the promise takes the interruption for a rejection
		"({toString:function(){for(;;){}}})",      // reading the result runs script
		"throw {toString:function(){for(;;){}}}",  // and so does reading what was thrown
		"/(a+)+b/.test('a'.repeat(99))",           // the loop is the engine's own
		"for(;;)nap()",                            // the time passes outside the engine
		"for(;;){try{nap()}catch(e){}finally{1}}", // which a script must not catch
	} {
		start := time.Now()
		_, err := e.Eval(src)
		if took := time.Since(start); err != ErrStopped || took > 2*time.Second {
			t.Errorf("Eval(%q) gave %v after %v, want ErrStopped within 2 s", src, err, took)
		}
		if got := eval(t, e, "1"); got != "1" {
			t.Errorf("after %q the engine answers %q, want 1", src, got)
		}
	}
	e.SetLimit(0)
	if got := eval(t, e, "var t=Date.now();while(Date.now()-t<300);'done'"); got != "done" {
		t.Errorf("without a limit a long script gave %q, want done", got)
	}
}

// endsInTime runs a script that has no end, with a limit of 200 ms or until
// Stop. One that is still running after 2 s is ended by a panic that goes up
// through the engine, so that the test fails instead of hanging.
func endsInTime(t *testing.T, e *Engine, stop bool, call func() error) {
	t.Helper()
	start, armed := time.Now(), false
	lib.XJS_SetInterruptHandler(e.tls, e.runtime, e.callback(func(tls *libc.TLS, runtime, opaque uintptr) int32 {
		if stop && !armed {
			armed = true
			time.AfterFunc(50*time.Millisecond, e.Stop)
		}
		if time.Since(start) > 2*time.Second {
			panic("still running")
		}
		return e.poll(tls, runtime, opaque)
	}), 0)
	if !stop {
		e.SetLimit(200 * time.Millisecond)
	}
	defer func() {
		took := time.Since(start).Round(10 * time.Millisecond)
		if p := recover(); p != nil {
			t.Errorf("%v after %v", p, took)
		} else if took > 2*time.Second {
			t.Errorf("it ended only after %v", took)
		}
	}()
	if err := call(); err != ErrStopped {
		t.Errorf("it gave %v, want ErrStopped", err)
	}
}

// The interruption ends the code that is running. What called that code can
// swallow it: promises take every exception for a rejection, and what closes an
// iterator throws it again as one that a script can catch. Each script here
// does so in another part of the engine, and then goes on.
func TestNoScriptOutlivesItsLimit(t *testing.T) {
	eval := func(t *testing.T, e *Engine, src string) func() error {
		return func() error { _, err := e.Eval(src); return err }
	}
	compiled := func(t *testing.T, e *Engine, src string) func() error {
		code, err := Compile(src, StripAll)
		if err != nil {
			t.Fatal(err)
		}
		return func() error { return e.RunCompiled(bytes.NewReader(code), len(code)) }
	}
	job := func(t *testing.T, e *Engine, src string) func() error {
		if _, err := e.Eval("Promise.resolve().then(function(){" + src + "})"); err != nil {
			t.Fatal(err)
		}
		return e.RunJobs
	}
	check := func(way string, stop bool, src string, prepare func(*testing.T, *Engine, string) func() error) {
		t.Run(way+" "+src, func(t *testing.T) {
			t.Parallel()
			e := open(t, 64*mb)
			e.turn = nil // no dates here, so they can run side by side
			define(t, e, "nap", func(string) string { time.Sleep(5 * time.Millisecond); return "" })
			endsInTime(t, e, stop, prepare(t, e, src))
		})
	}
	for _, src := range []string{
		"for(;;)(async function(){for(;;){}})()",
		"for(;;)new Promise(function(){for(;;){}})",
		"for(;;)try{new Map([{get 0(){for(;;);}}])}catch(e){}",
		"for(;;)try{Array.from([1].values(),function(){for(;;);})}catch(e){}",
		"for(;;)(async function(){nap()})()",
	} {
		check("Eval, limit", false, src, eval)
		check("Eval, Stop", true, src, eval)
		check("RunCompiled, limit", false, src, compiled)
		check("RunCompiled, Stop", true, src, compiled)
		check("RunJobs, limit", false, src, job)
		check("RunJobs, Stop", true, src, job)
	}
	for _, src := range []string{
		// Promises
		"for(;;)Promise.try(function(){for(;;);})",
		"for(;;)Promise.resolve({get then(){for(;;);}})",
		"for(;;)Promise.all({get [Symbol.iterator](){for(;;);}})",
		"for(;;)Promise.race({[Symbol.iterator]:function(){return {next:function(){for(;;);}}}})",
		"for(;;)Promise.all.call(class extends Promise{static get resolve(){for(;;);}},[1])",
		"for(;;)(async function*(){for(;;);})().next()",
		"for(;;)(async function*(){})().return({get then(){for(;;);}})",
		"for(;;)(async function(){for await(var x of [{get then(){for(;;);}}]);})()",
		"for(;;)import({toString:function(){for(;;);}})",
		"for(;;)import('x',{get with(){for(;;);}})",
		"(async function f(){f();f()})()",
		// Iterators that are closed
		"for(;;)try{Array.from({[Symbol.iterator]:function(){return {next:function(){return {}},return:function(){for(;;);}}}},function(){throw 1})}catch(e){}",
		"for(;;)try{Array.from({[Symbol.iterator]:function(){return {next:function(){return {}},get return(){for(;;);}}}},function(){throw 1})}catch(e){}",
		"for(;;)try{for(var x of {[Symbol.iterator]:function(){return {next:function(){return {}},return:function(){for(;;);}}}})throw 1}catch(e){}",
		"for(;;)try{new (class extends Set{add(){for(;;);}})([1])}catch(e){}",
		"for(;;)try{new WeakMap([{get 0(){for(;;);}}])}catch(e){}",
		"for(;;)try{Object.fromEntries([{get 0(){for(;;);}}])}catch(e){}",
		"for(;;)try{Object.groupBy([1],function(){for(;;);})}catch(e){}",
		"for(;;)try{[1].values().forEach(function(){for(;;);})}catch(e){}",
		"for(;;)try{[1].values().map(function(){for(;;);}).next()}catch(e){}",
		"for(;;)try{[1].values().flatMap(function(){for(;;);}).next()}catch(e){}",
		"for(;;)try{[1,2].values().reduce(function(){for(;;);})}catch(e){}",
		"for(;;)try{[...{[Symbol.iterator]:function(){return {next:function(){for(;;);}}}}]}catch(e){}",
	} {
		check("limit", false, src, eval)
	}
	// Nothing is swallowed here, but a step of the engine takes long: each error
	// lists the 5,000 calls in which it happened.
	const slow = "(function f(){try{f()}finally{f()}})()"
	check("limit", false, slow, eval)
	check("Stop", true, slow, eval)
}

// A deep recursion that is ended gets such an error for every call in it. If
// each of them listed its callers, that alone would take seconds.
func TestAnInterruptionListsNoCallers(t *testing.T) {
	e := open(t, 64*mb)
	e.SetLimit(50 * time.Millisecond)
	const src = "var error;(function deep(n){if(n)return deep(n-1);try{new Map([{get 0(){for(;;);}}])}catch(e){error=e}})(100)"
	if _, err := e.Eval(src); err != ErrStopped {
		t.Fatalf("Eval gave %v, want ErrStopped", err)
	}
	if got := eval(t, e, "error+' '+error.stack"); got != "InternalError: interrupted " {
		t.Errorf("the interruption reads %.80q, %d bytes, want no list of callers", got, len(got))
	}
}

func TestNothingRunsAfterAPanic(t *testing.T) {
	for _, src := range []string{
		"(async function(){fail()})();later()",
		"new Promise(fail);later()",
		"try{new Map([{get 0(){fail()}}])}catch(e){}later()",
		"Promise.resolve({get then(){fail()}});[1].forEach(later)",
	} {
		e := open(t, 64*mb)
		calls := 0
		define(t, e, "fail", func(string) string { panic("no such page") })
		define(t, e, "later", func(string) string { calls++; return "" })
		got := func() (p any) {
			defer func() { p = recover() }()
			e.Eval(src)
			return "nothing"
		}()
		if got != "no such page" || calls != 0 {
			t.Errorf("%s: the Go code saw %v, and %d more function calls ran, want the panic and none", src, got, calls)
		}
	}
}

func TestStopFromAnotherGoroutine(t *testing.T) {
	e := open(t, 64*mb)
	e.Stop() // nothing runs, so this is for nobody: not for the next call either
	if got := eval(t, e, "1"); got != "1" {
		t.Errorf("the call after an idle Stop gave %q, want 1", got)
	}
	// Set from inside the call, the timer cannot fire before it.
	define(t, e, "setTimer", func(string) string { time.AfterFunc(100*time.Millisecond, e.Stop); return "" })
	if _, err := e.Eval("setTimer();for(;;){}"); err != ErrStopped {
		t.Errorf("a stopped loop gave %v, want ErrStopped", err)
	}
	if got := eval(t, e, "1"); got != "1" {
		t.Errorf("the call after a stopped one gave %q, want 1", got)
	}
}

func TestStopWhileAHostFunctionRuns(t *testing.T) {
	e := open(t, 64*mb)
	define(t, e, "halt", func(string) string { e.Stop(); return "" })
	if _, err := e.Eval("try{halt()}catch(e){}finally{globalThis.after=1}"); err != ErrStopped {
		t.Errorf("Eval gave %v, want ErrStopped", err)
	}
	if got := eval(t, e, "typeof after"); got != "undefined" {
		t.Error("the script went on after the function in which it was stopped")
	}
}

// stopper stops an engine while it reads.
type stopper struct {
	io.Reader
	e *Engine
}

func (s stopper) Read(p []byte) (int, error) {
	s.e.Stop()
	return s.Reader.Read(p)
}

func TestStopBeforeTheScriptStarts(t *testing.T) {
	code, err := Compile("globalThis.ran=1", StripAll)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		e, other := takingTurns(t)
		eval(t, e, "0") // a new engine asks whether to go on at its very first step
		for range 20 {  // the free turn or the Stop: chance decides which one it sees first
			if err := e.RunCompiled(stopper{bytes.NewReader(code), e}, len(code)); err != ErrStopped {
				t.Fatalf("RunCompiled gave %v, want ErrStopped", err)
			}
			if got := eval(t, other, "1"); got != "1" { // a turn that is still taken is a deadlock
				t.Fatalf("another engine gave %q, want 1", got)
			}
		}
		if got := eval(t, e, "typeof ran"); got != "undefined" {
			t.Error("a stopped call ran its script")
		}
	})
}

// A Stop can come right after the engine asked whether to go on, and the script
// end before it asks again.
func TestStopTooLateForTheScript(t *testing.T) {
	e := open(t, 64*mb)
	lib.XJS_SetInterruptHandler(e.tls, e.runtime, e.callback(func(*libc.TLS, uintptr, uintptr) int32 {
		e.Stop()
		return 0 // go on
	}), 0)
	if got, err := e.Eval("1"); err != ErrStopped {
		t.Errorf("Eval gave %q, %v, want ErrStopped", got, err)
	}
}

func TestTheMemoryLimit(t *testing.T) {
	for _, src := range []string{
		"var a=[];for(;;)a.push(new Array(1000).fill(1))",
		"var a=[];for(;;)a.push({})", // no room is left for an error object: the engine throws null
		"'x'.repeat(1<<28)",          // one request too large, and plenty of room
	} {
		e, err := New(16 * mb)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Eval(src); err != ErrMemory {
			t.Errorf("Eval(%q) gave %v, want ErrMemory", src, err)
		}
		e.Close()
	}
	e := open(t, 16*mb)
	if _, err := e.Eval("throw null"); err == nil || err == ErrMemory {
		t.Errorf("a script that throws null gave %v, want an error other than ErrMemory", err)
	}
	if got := eval(t, e, "try{'x'.repeat(1<<28)}catch(e){'coped'}"); got != "coped" {
		t.Errorf("a script that does without the memory gave %q, want coped", got)
	}
	if _, err := e.Eval("null.x"); err == nil || err == ErrMemory {
		t.Errorf("a later mistake gave %v, want an error other than ErrMemory", err)
	}
	// What the engine still has free is enough for some functions.
	full := open(t, 0)
	var err error
	for i := 0; err == nil && i < 10_000; i++ {
		err = full.Define("f"+strconv.Itoa(i), func(string) string { return "" })
	}
	if err != ErrMemory {
		t.Errorf("defining functions without memory gave %v, want ErrMemory", err)
	}
}

func TestRunawayRecursion(t *testing.T) {
	e := open(t, 64*mb)
	if _, err := e.Eval("(function f(){f()})()"); err == nil || !strings.Contains(err.Error(), "stack overflow") {
		t.Errorf("endless recursion gave %v, want a stack overflow", err)
	}
	if got := eval(t, e, "1"); got != "1" {
		t.Errorf("the call after it gave %q, want 1", got)
	}
}

func TestScriptsReachNothing(t *testing.T) {
	e := open(t, 64*mb)
	for _, name := range []string{"std", "os", "require", "process", "fetch", "print", "console", "setTimeout", "__loadScript"} {
		if got := eval(t, e, "typeof "+name); got != "undefined" {
			t.Errorf("typeof %s is %s, want undefined", name, got)
		}
	}
	eval(t, e, "import('std').then(function(){globalThis.module='loaded'},function(){globalThis.module='refused'})")
	if err := e.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if got := eval(t, e, "module"); got != "refused" {
		t.Errorf("importing a module: %s, want refused", got)
	}
}

func TestDefine(t *testing.T) {
	e := open(t, 64*mb)
	define(t, e, "greet", func(a string) string { return "hi " + a })
	for _, c := range []struct{ src, want string }{
		{"greet('ü\\u0000x')", "hi ü\x00x"},
		{"greet()", "hi undefined"},
		{"try{greet({toString:function(){throw 'nobody'}})}catch(e){e}", "nobody"},
	} {
		if got := eval(t, e, c.src); got != c.want {
			t.Errorf("%s = %q, want %q", c.src, got, c.want)
		}
	}
	long := strings.Repeat("ü€😀", mb/len("ü€😀"))
	if got := eval(t, e, "greet('"+long+"')"); got != "hi "+long {
		t.Errorf("a 1 MB argument came back as %d bytes that differ, want %d", len(got), len("hi "+long))
	}
	// A page takes its functions off the global object before it runs a script.
	if got := eval(t, e, "var mine=greet;delete globalThis.greet;typeof greet+mine('')"); got != "undefinedhi " {
		t.Errorf("a function taken off the global object gave %q", got)
	}
	eval(t, e, "Object.freeze(globalThis)")
	if err := e.Define("late", func(string) string { return "" }); err == nil {
		t.Error("defining a function where none can be added gave no error")
	}
}

// A script's string can hold one half of a surrogate pair, and a Go string any
// byte. Neither may cost the text around it.
func TestStringsThatAreNotUnicode(t *testing.T) {
	e := open(t, 64*mb)
	define(t, e, "echo", func(a string) string { return a })
	for _, s := range []string{`a\ud83db`, `a\ude00b`, `\ude00\ud83d`, `\ud83d\ude00`} {
		if got := eval(t, e, "echo('"+s+"')==='"+s+"'"); got != "true" {
			t.Errorf("'%s' did not come back from Go as it was", s)
		}
	}
	define(t, e, "broken", func(string) string { return "a\x80b\xffc\xed\xa0" })
	if got, want := eval(t, e, "broken()"), "a\uFFFDb\uFFFDc\uFFFD\uFFFD"; got != want {
		t.Errorf("a string with stray bytes became %q, want %q", got, want)
	}
}

// The engine knows a function by its address alone, which does not keep it
// alive.
func TestTheGarbageCollectorSparesHostFunctions(t *testing.T) {
	e := open(t, 64*mb)
	var greeting weak.Pointer[strings.Builder]
	{
		b := new(strings.Builder)
		b.WriteString("hi ")
		greeting = weak.Make(b)
		define(t, e, "greet", func(a string) string { return b.String() + a })
	}
	runtime.GC()
	if greeting.Value() == nil {
		t.Fatal("a function the engine still calls was collected")
	}
	if got := eval(t, e, "greet('you')"); got != "hi you" {
		t.Errorf("greet gave %q, want hi you", got)
	}
}

func TestAPanicInAHostFunction(t *testing.T) {
	e := open(t, 64*mb)
	define(t, e, "fail", func(string) string { panic("no such page") })
	got := func() (p any) {
		defer func() { p = recover() }()
		e.Eval("try{fail()}catch(e){}finally{globalThis.after=1}")
		return "nothing"
	}()
	if got != "no such page" {
		t.Errorf("the Go code that ran the script saw %v, want the function's panic", got)
	}
	if got := eval(t, e, "typeof after"); got != "undefined" {
		t.Error("the script went on after the function that panicked")
	}
}

// A goroutine that ends in the middle of a call takes the engine's own frames
// with it. What is left must neither run nor be freed: both would write to
// memory that is gone.
func TestAnEngineLeftInTheMiddleOfACall(t *testing.T) {
	e := open(t, 64*mb)
	define(t, e, "leave", func(string) string { runtime.Goexit(); return "" })
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		e.Eval("(function(){var a={};leave(a);return a})()")
	}()
	<-done
	if got, err := e.Eval("1"); err == nil {
		t.Errorf("the engine still answers %q, want an error", got)
	}
}

func TestAnEngineThatCannotWorkSaysSo(t *testing.T) {
	e := open(t, 64*mb)
	define(t, e, "nested", func(string) string {
		if _, err := e.Eval("1"); err != nil {
			return "refused"
		}
		return "ran"
	})
	if got := eval(t, e, "nested()"); got != "refused" {
		t.Errorf("a call from within a call: %s, want refused", got)
	}
	e.Close()
	e.Stop() // the caller's context may end after the work did
	if got, err := e.Eval("1"); err == nil {
		t.Errorf("a closed engine answers %q, want an error", got)
	}
}

func TestRunJobs(t *testing.T) {
	e := open(t, 64*mb)
	eval(t, e, "Promise.resolve().then(function(){globalThis.a=1}).then(function(){globalThis.b=a+1})")
	if got := eval(t, e, "typeof a"); got != "undefined" {
		t.Error("a promise job ran before RunJobs")
	}
	if err := e.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if got := eval(t, e, "a+','+b"); got != "1,2" {
		t.Errorf("after RunJobs a,b = %s, want 1,2", got)
	}
}

// What a promise's function throws becomes a rejection. Out of a job comes only
// what a finalizer throws, once the engine has collected the object.
func TestAJobThatFails(t *testing.T) {
	e := open(t, 64*mb)
	eval(t, e, "var seen='',gone=new FinalizationRegistry(function(name){seen+=name;throw name});"+
		"for(var i=1;i<4;i++)gone.register({},'job'+i);"+
		"for(var a=[];a.length<20000;)a.push({})")
	if err := e.RunJobs(); err == nil || err.Error() != "job1" {
		t.Errorf("RunJobs gave %v, want the first error", err)
	}
	if got := eval(t, e, "seen"); got != "job1job2job3" {
		t.Errorf("these jobs ran: %q, want all three", got)
	}
}

// The text of an exception can fill the engine, and Go would hold a copy of each.
func TestOnlyTheFirstFailureOfManyJobsIsRead(t *testing.T) {
	const size, jobs = 4 * mb, 50
	e := open(t, 64*mb)
	eval(t, e, "var ran=0,text='x'.repeat("+strconv.Itoa(size)+"),gone=new FinalizationRegistry(function(first){ran++;throw first||text});"+
		"for(var i=0;i<"+strconv.Itoa(jobs)+";i++)gone.register({},i?'':'the first');"+
		"for(var a=[];a.length<200000;)a.push({})") // until the engine collects
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := e.RunJobs()
	runtime.ReadMemStats(&after)
	if err == nil || err.Error() != "the first" {
		t.Errorf("RunJobs gave %.80q, want the first error", err)
	}
	if got := eval(t, e, "ran"); got != strconv.Itoa(jobs) {
		t.Errorf("%s jobs ran, want %d", got, jobs)
	}
	if took := after.TotalAlloc - before.TotalAlloc; took > size {
		t.Errorf("RunJobs took %d MB for the texts of the other exceptions", took>>20)
	}
}

func TestTheLimitStopsPromiseJobs(t *testing.T) {
	for _, src := range []string{
		"Promise.resolve().then(function(){for(;;){}})",       // the promise takes the interruption for a rejection
		"(function again(){Promise.resolve().then(again)})()", // every job is short, and there is always one more
	} {
		e := open(t, 64*mb)
		eval(t, e, src)
		e.SetLimit(200 * time.Millisecond)
		start := time.Now()
		err := e.RunJobs()
		if took := time.Since(start); err != ErrStopped || took > 2*time.Second {
			t.Errorf("RunJobs after %q gave %v after %v, want ErrStopped within 2 s", src, err, took)
		}
	}
}

func TestCompiledCode(t *testing.T) {
	const src = "globalThis.f=function f(x){return x+1}"
	for _, c := range []struct {
		name     string
		strip    Strip
		readable bool
	}{
		{"KeepSource", KeepSource, true},
		{"StripSource", StripSource, false},
		{"StripAll", StripAll, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, err := Compile(src, c.strip)
			if err != nil {
				t.Fatal(err)
			}
			again, err := Compile(src, c.strip)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(code, again) {
				t.Error("two compilations differ")
			}
			e := open(t, 64*mb)
			if err := e.RunCompiled(bytes.NewReader(code), len(code)); err != nil {
				t.Fatal(err)
			}
			if got := eval(t, e, "f(1)"); got != "2" {
				t.Errorf("f(1) = %s, want 2", got)
			}
			if got := eval(t, e, "f.toString()"); strings.Contains(got, "x+1") != c.readable {
				t.Errorf("f.toString() = %q, source kept: want %v", got, c.readable)
			}
			// Google's script reads its own source, next to a page without any.
			if got := eval(t, e, "(function g(x){return x+2}).toString()"); !strings.Contains(got, "x+2") {
				t.Errorf("a function that came as source reads %q", got)
			}
		})
	}
}

func TestCompiledCodeThatFails(t *testing.T) {
	if _, err := Compile("1+", StripAll); err == nil || !strings.Contains(err.Error(), "SyntaxError") {
		t.Errorf("compiling half an expression gave %v, want a SyntaxError", err)
	}
	// run leaves the last missing bytes of the compiled code out.
	run := func(src string, memoryLimit, missing int) error {
		t.Helper()
		code, err := Compile(src, StripAll)
		if err != nil {
			t.Fatal(err)
		}
		e := open(t, memoryLimit)
		e.SetLimit(500 * time.Millisecond)
		return e.RunCompiled(bytes.NewReader(code[:len(code)-missing]), len(code))
	}
	if err := run("null.x", 64*mb, 0); err == nil || !strings.Contains(err.Error(), "TypeError") {
		t.Errorf("a mistake gave %v, want a TypeError", err)
	}
	if err := run("1", 64*mb, 1); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("code that ends early gave %v, want io.ErrUnexpectedEOF", err)
	}
	if err := run("for(;;){}", 64*mb, 0); err != ErrStopped {
		t.Errorf("an endless loop gave %v, want ErrStopped", err)
	}
	if err := run("["+strings.Repeat("'0123456789abcdef',", 50_000)+"]", mb/2, 0); err != ErrMemory {
		t.Errorf("code larger than the memory limit gave %v, want ErrMemory", err)
	}
	code, err := Compile("1", StripAll)
	if err != nil {
		t.Fatal(err)
	}
	code[0]++ // the version of the format
	if err := open(t, 64*mb).RunCompiled(bytes.NewReader(code), len(code)); err == nil || !strings.Contains(err.Error(), "version") {
		t.Errorf("code in another format gave %v, want an error that names the version", err)
	}
}

// Compiled code is kept on disk, so another engine must come with another
// Version.
func TestVersionIsTheEngineLinkedIn(t *testing.T) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("the test binary holds no build information")
	}
	for _, m := range info.Deps {
		if m.Path == "modernc.org/libquickjs" {
			if want := "libquickjs " + m.Version; Version != want {
				t.Errorf("Version is %q, want %q", Version, want)
			}
			return
		}
	}
	t.Fatal("modernc.org/libquickjs is not linked in")
}

// The worker runs a page and a player side by side.
func TestEnginesRunSideBySide(t *testing.T) {
	var wg sync.WaitGroup
	for n := range 4 {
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
			if err := e.Define("number", func(string) string { return strconv.Itoa(n) }); err != nil {
				t.Error(err)
				return
			}
			got, err := e.Eval("var sum=0;for(var i=0;i<5000;i++)sum+=+number();sum")
			if want := strconv.Itoa(5000 * n); got != want || err != nil {
				t.Errorf("engine %d gave %q, %v, want %s", n, got, err, want)
			}
		})
	}
	wg.Wait()
}

func TestJulyKeepsItsSummerOffset(t *testing.T) {
	e := open(t, 64*mb)
	for _, c := range []struct {
		month  time.Month
		script string
	}{
		{time.January, "-new Date(2026,0,1).getTimezoneOffset()*60"},
		{time.July, "-new Date(2026,6,1).getTimezoneOffset()*60"},
	} {
		_, want := time.Date(2026, c.month, 1, 0, 0, 0, 0, time.Local).Zone()
		if got := eval(t, e, c.script); got != strconv.Itoa(want) {
			t.Errorf("on 1 %v a script is %s s east of UTC, Go %d s", c.month, got, want)
		}
	}
	// A build server runs on UTC, where every month has the same offset.
	const zone = "America/Los_Angeles"
	if runtime.GOOS != "linux" || os.Getenv("TZ") == zone {
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), "TZ="+zone)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("in %s: %v\n%s", zone, err, out)
	}
}

// The frames of calls and what bound functions pass on are not in the engine's
// own count of its memory: they come straight from the system. Each of these
// would take 14 MB of it, and the last one 72.
func TestTheFramesOfCallsCountAsMemory(t *testing.T) {
	const many = "Array(3000).fill(0)"
	for name, src := range map[string]string{
		"variables":                    `var f = Function("n", "var " + ` + many + `.map((_, i) => "v" + i) + "; return n ? f(n - 1) + 1 : 0")`,
		"parameters":                   `var f = Function("n", ...` + many + `.map((_, i) => "p" + i), "return n ? f(n - 1) + 1 : 0")`,
		"operands that are never used": `var f = Function("n", "if (n >= 0) return n ? f(n - 1) + 1 : 0; f(" + ` + many + ` + ")")`,
		"arguments of a bound function": `var n; function g(first) { return n-- ? bound() + 1 : 0 }
			var bound = g.bind(null, ...` + many + `); function f(depth) { n = depth; return bound() }`,
		"arguments of a function bound again and again": `function f(depth) {
			var bound = () => depth; for (var i = 0; i < depth; i++) bound = bound.bind(null, ...Array(100).fill(0)); return bound() }`,
	} {
		t.Run(name, func(t *testing.T) {
			e := open(t, 4*mb)
			eval(t, e, src)
			for _, call := range []string{
				"f(300)",
				"try { f(300) } catch (e) {} 'coped'",
				"(function* () { try { yield f(300) } finally { return 'coped' } })().next().value",
			} {
				if got, err := e.Eval(call); err != ErrMemory {
					t.Errorf("Eval(%q) gave %q, %v, want ErrMemory", call, got, err)
				}
			}
			eval(t, e, "var settled = 'not'; Promise.resolve().then(() => f(300)).then(() => settled = 'kept', () => settled = 'broken')")
			if err := e.RunJobs(); err != ErrMemory {
				t.Errorf("RunJobs gave %v, want ErrMemory", err)
			}
			// Nothing of it is left: a script that asks for little gets it.
			if got := eval(t, e, "settled + ' ' + f(10)"); got != "not 10" {
				t.Errorf("the call after it gave %q, want not 10", got)
			}
		})
	}
}

func TestFramesThatFit(t *testing.T) {
	e := open(t, 16*mb)
	// As deep as the engine goes, with frames of the usual size.
	if got := eval(t, e, "(function f(n) { var a, b, c, d; return n ? f(n - 1) + 1 : 0 })(4000)"); got != "4000" {
		t.Errorf("4000 calls within one another gave %q, want 4000", got)
	}
	// The frame of a generator is in the engine's memory and counted there. 200
	// of 48 KB, each run by the one before it, fit once but not twice.
	got := eval(t, e, `
		var g = Function("return function* (next) { var " + Array(3000).fill(0).map((_, i) => "v" + i) + "; for (var i = 0; !next && i < 300; i++); yield next ? next.next().value + 1 : 1 }")();
		var last; for (var i = 0; i < 200; i++) last = g(last);
		last.next().value`)
	if got != "200" {
		t.Errorf("200 generators that run each other gave %q, want 200", got)
	}
	// What a bound function passes on is given back when it returns: these are
	// 16 KB at a time, and 32 MB one after the other.
	got = eval(t, e, "var bound = (() => 1).bind(null, ...Array(1000).fill(0)), n = 0; for (var i = 0; i < 2000; i++) n += bound(); n")
	if got != "2000" {
		t.Errorf("2000 calls of a bound function, one after the other, gave %q, want 2000", got)
	}
}

// A frame has a pointer for each variable that a function inside it uses, also
// when no such function is ever made. Without them 200 calls would take 9.6 MB,
// with them 14.4.
func TestWhatInnerFunctionsUseCounts(t *testing.T) {
	e := open(t, 12*mb)
	_, err := e.Eval(`
		var names = Array(3000).fill(0).map((_, i) => "v" + i);
		var f = Function("n", "var " + names + "; if (n) return f(n - 1) + 1; for (var i = 0; i < 300; i++); return 0; var inner = () => [" + names + "]");
		f(200)`)
	if err != ErrMemory {
		t.Errorf("200 calls with 3,000 variables that a function inside uses gave %v, want ErrMemory", err)
	}
}

// Bound functions that call each other are no steps of the script that anybody
// would count, and 99 of them can pass on 5 GB. So each is refused before it
// takes what does not fit, and nothing runs after that: not what it is bound
// to, and not what follows where the script cannot be told to end. Here the
// eight would take 17 MB.
func TestABoundFunctionIsRefusedAtOnce(t *testing.T) {
	e := open(t, 16*mb)
	ran := 0
	define(t, e, "run", func(string) string { ran++; return "" })
	eval(t, e, "var bound = run; for (var i = 0; i < 8; i++) bound = bound.bind(null, ...Array(30000).fill(0))")
	for _, call := range []string{
		"bound()",
		"(async function () { bound() })(); run()",
		"new Promise(() => bound()); run()",
		"try { new Map([{ get 0() { bound() } }]) } catch (e) {} run()",
	} {
		// Wherever the engine's next poll falls.
		for wait := range 10 {
			src := "for (var i = 0; i < " + strconv.Itoa(10*wait) + "; i++); " + call
			if got, err := e.Eval(src); err != ErrMemory {
				t.Errorf("Eval(%q) gave %q, %v, want ErrMemory", src, got, err)
			}
		}
	}
	if ran != 0 {
		t.Errorf("%d calls of a function ran after a bound function was refused, want none", ran)
	}
}

// How many steps a script makes is certain, so it can time its calls: here they
// begin and end between two polls that come every 100 steps, round after
// round. An engine asks again before more calls can have begun than it has
// room for, whatever their frames take.
func TestCallsThatFitBetweenTwoPolls(t *testing.T) {
	for _, test := range []struct {
		name   string
		memory int
		rest   string // of the function, which never runs
		depth  int
	}{
		{"49 calls of 80 KB", 4 * mb, `"var " + Array(5000).fill(0).map((_, i) => "v" + i)`, 48},
		{"24 calls of 1 MB", 16 * mb, `"f(" + Array(65000).fill(0) + ")"`, 23},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := open(t, test.memory)
			eval(t, e, `var f = Function("n", "if (n > 0) return f(n - 1); if (n == 0) return 0; " + `+test.rest+`)`)
			e.SetLimit(time.Second)
			for wait := range 10 {
				src := "for (var i = 0; i < " + strconv.Itoa(10*wait) + "; i++); for (;;) f(" + strconv.Itoa(test.depth) + ")"
				if _, err := e.Eval(src); err != ErrMemory {
					t.Errorf("Eval(%q) gave %v, want ErrMemory", src, err)
				}
			}
		})
	}
}
