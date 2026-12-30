package jsengine

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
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
// iterator throws it again as one that a script can catch. Such a script then
// goes on.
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
	const swallows = "for(;;)(async function(){for(;;){}})()"
	for _, c := range []struct {
		name    string
		stop    bool // by Stop, not by the limit
		prepare func(*testing.T, *Engine, string) func() error
		src     string
	}{
		{"Eval", false, eval, swallows},
		{"Eval and Stop", true, eval, swallows},
		{"RunCompiled", false, compiled, swallows},
		{"RunJobs", false, job, swallows},
		{"an iterator that is closed", false, eval, "for(;;)try{new Map([{get 0(){for(;;);}}])}catch(e){}"},
		{"calls and no loop", false, eval, "(async function f(){f();f()})()"},
		{"short jobs, and always one more", false, job, "(function again(){Promise.resolve().then(again)})()"},
		{"a loop of the engine's own", false, eval, "/(a+)+b/.test('a'.repeat(99))"},
		// Each error lists the 5,000 calls in which it happened.
		{"steps that take long", false, eval, "(function f(){try{f()}finally{f()}})()"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := open(t, 64*mb)
			e.turn = nil // no dates here, so they can run side by side
			endsInTime(t, e, c.stop, c.prepare(t, e, c.src))
		})
	}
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
	e := open(t, 64*mb)
	calls := 0
	define(t, e, "fail", func(string) string { panic("no such page") })
	define(t, e, "later", func(string) string { calls++; return "" })
	got := func() (p any) {
		defer func() { p = recover() }()
		e.Eval("(async function(){fail()})();later()")
		return "nothing"
	}()
	if got != "no such page" || calls != 0 {
		t.Errorf("the Go code saw %v, and %d more function calls ran, want the panic and none", got, calls)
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

func TestTheMemoryLimit(t *testing.T) {
	for _, src := range []string{
		"var a=[];for(;;)a.push({})", // no room is left for an error object: the engine throws null
		"'x'.repeat(1<<28)",          // one request too large, and plenty of room
	} {
		if _, err := open(t, 4*mb).Eval(src); err != ErrMemory {
			t.Errorf("Eval(%q) gave %v, want ErrMemory", src, err)
		}
	}
	e := open(t, 16*mb)
	if got := eval(t, e, "try{'x'.repeat(1<<28)}catch(e){'coped'}"); got != "coped" {
		t.Errorf("a script that does without the memory gave %q, want coped", got)
	}
	if _, err := e.Eval("null.x"); err == nil || err == ErrMemory {
		t.Errorf("a later mistake gave %v, want an error other than ErrMemory", err)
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
	} {
		if got := eval(t, e, c.src); got != c.want {
			t.Errorf("%s = %q, want %q", c.src, got, c.want)
		}
	}
}

// A script's string can hold one half of a surrogate pair, and a Go string any
// byte. Neither may cost the text around it.
func TestStringsThatAreNotUnicode(t *testing.T) {
	e := open(t, 64*mb)
	define(t, e, "echo", func(a string) string { return a })
	const halves = `'\ude00a\ud83db\ude00\ud83d'`
	if got := eval(t, e, "echo("+halves+")==="+halves); got != "true" {
		t.Errorf("%s did not come back from Go as it was", halves)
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

// The text of an exception can fill the engine, and Go would hold a copy of each.
func TestOnlyTheFirstFailureOfManyJobsIsRead(t *testing.T) {
	const size, jobs = 4 * mb, 50
	e := open(t, 64*mb)
	eval(t, e, "var ran=0,text='x'.repeat("+strconv.Itoa(size)+"),gone=new FinalizationRegistry(function(first){ran++;throw first||text});"+
		"for(var i=0;i<"+strconv.Itoa(jobs)+";i++)gone.register({},i?'':'the first');"+
		"for(var a=[];a.length<60000;)a.push({})") // until the engine collects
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

func TestCompiledCode(t *testing.T) {
	code, err := Compile("globalThis.f=function f(x){return x+1}", StripSource)
	if err != nil {
		t.Fatal(err)
	}
	e := open(t, 64*mb)
	if err := e.RunCompiled(bytes.NewReader(code), len(code)); err != nil {
		t.Fatal(err)
	}
	if got := eval(t, e, "f.toString()"); strings.Contains(got, "x+1") {
		t.Errorf("f.toString() = %q, want nothing of the source", got)
	}
	// Google's script reads its own source, next to a page without any.
	if got := eval(t, e, "(function g(x){return x+2}).toString()"); !strings.Contains(got, "x+2") {
		t.Errorf("a function that came as source reads %q", got)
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
// would take 14 MB of it.
func TestTheFramesOfCallsCountAsMemory(t *testing.T) {
	const many = "Array(3000).fill(0)"
	for name, src := range map[string]string{
		"variables":                    `var f = Function("n", "var " + ` + many + `.map((_, i) => "v" + i) + "; return n ? f(n - 1) + 1 : 0")`,
		"parameters":                   `var f = Function("n", ...` + many + `.map((_, i) => "p" + i), "return n ? f(n - 1) + 1 : 0")`,
		"operands that are never used": `var f = Function("n", "if (n >= 0) return n ? f(n - 1) + 1 : 0; f(" + ` + many + ` + ")")`,
		"arguments of a bound function": `var n; function g(first) { return n-- ? bound() + 1 : 0 }
			var bound = g.bind(null, ...` + many + `); function f(depth) { n = depth; return bound() }`,
	} {
		t.Run(name, func(t *testing.T) {
			e := open(t, 4*mb)
			eval(t, e, src)
			if got, err := e.Eval("try { f(300) } catch (e) {} globalThis.wentOn = 1"); err != ErrMemory {
				t.Errorf("300 calls gave %q, %v, want ErrMemory", got, err)
			}
			// It has ended there, and nothing of it is left: a script that asks for little
			// gets it.
			if got := eval(t, e, "typeof wentOn + ' ' + f(10)"); got != "undefined 10" {
				t.Errorf("wentOn and 10 calls after that gave %q, want undefined 10", got)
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
}
