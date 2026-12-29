// Package jsengine runs scripts on QuickJS, which modernc.org/libquickjs
// translates from C to Go. It is a thin layer: run text or compiled code, end
// it at a time or memory limit, and lend it functions written in Go.
//
// How the engine is interrupted, how it calls Go, and how errors and strings
// cross over follow modernc.org/quickjs v0.27.0 (Copyright 2024 The quickjs-go
// Authors, BSD-3-Clause), the general wrapper around the same engine.
//
// Engines are independent of each other, but on Windows only one at a time runs
// script: see New.
package jsengine

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"modernc.org/libc"
	lib "modernc.org/libquickjs"
)

// Version names the engine. Compiled code is good for this engine only.
const Version = "libquickjs v0.14.0"

var (
	// ErrStopped is how a call ends that ran into its time limit or that Stop
	// ended. The engine can be used again, but a promise of the script that was
	// ended may never settle.
	ErrStopped = errors.New("the script was stopped at its time limit")
	// ErrMemory is how a call ends that failed after the engine was refused
	// memory, or whose calls took more than the engine has left. A script that
	// did without the memory it was refused has not failed.
	ErrMemory = errors.New("the script reached its memory limit")

	errUnusable = errors.New("the script engine is closed or busy")
)

// What an engine is doing.
const (
	idle     int32 = iota
	running        // a call is in progress
	stopping       // and Stop was called since it began
	closed
)

// Engine is one QuickJS engine with one global object. One goroutine may use
// it at a time; only Stop may come from another. A function given to Define
// runs in the middle of a call and may use nothing of the engine but Stop. Nor
// may it run script in another engine, which could wait forever for the turn
// that this one has.
type Engine struct {
	tls     *libc.TLS
	runtime uintptr // *lib.TJSRuntime
	context uintptr // *lib.TJSContext

	state     atomic.Int32
	stop      chan struct{} // gets one value from the Stop that ends a call
	turn      chan struct{} // full while an engine runs script; nil: this one takes no turns
	limit     time.Duration
	callbacks []any // see callback

	// Of the call in progress:
	deadline time.Time // zero: no limit
	cut      bool      // it has to end before its script does
	refused  bool      // the engine was refused memory
	outgrown bool      // its calls took more memory than the engine has left
	passed   int64     // bytes of arguments that its bound functions pass on now
	panicked any       // what a host function panicked with
}

// New returns an engine whose scripts can hold up to memoryLimit bytes, the
// frames of their calls included: see frameRoom.
//
// On Windows the engines that New makes take turns: Eval, RunCompiled and
// RunJobs wait while another engine is in one of them, because two that convert
// local dates at the same moment get wrong ones. An engine waits for the call in
// progress only, also when the other has a series of them to make.
func New(memoryLimit int) (*Engine, error) {
	e := &Engine{tls: libc.NewTLS(), turn: turn, stop: make(chan struct{}, 1)}
	if e.runtime = lib.XJS_NewRuntime(e.tls); e.runtime != 0 {
		if e.context = lib.XJS_NewContext(e.tls, e.runtime); e.context == 0 {
			lib.XJS_FreeRuntime(e.tls, e.runtime)
		}
	}
	if e.context == 0 {
		e.tls.Close()
		return nil, errors.New("no memory for a script engine")
	}
	lib.XJS_SetInterruptHandler(e.tls, e.runtime, e.callback(e.poll), 0)
	e.watchMemory()
	e.watchBoundFunctions()
	lib.XJS_SetMemoryLimit(e.tls, e.runtime, lib.Tsize_t(memoryLimit))
	return e, nil
}

// NewWithoutDates makes an engine whose scripts have no Date. It takes no turns
// (see New), so a script that runs for many seconds does not hold up another
// engine.
func NewWithoutDates(memoryLimit int) (*Engine, error) {
	e, err := New(memoryLimit)
	if err != nil {
		return nil, err
	}
	e.turn = nil
	if _, err := e.Eval("'use strict';delete globalThis.Date"); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

// Close frees the engine's memory. Later calls fail.
func (e *Engine) Close() {
	if !e.state.CompareAndSwap(idle, closed) {
		return // closed before, or lost: see run
	}
	lib.XJS_FreeContext(e.tls, e.context)
	lib.XJS_FreeRuntime(e.tls, e.runtime)
	e.tls.Close()
	e.callbacks = nil
}

// SetLimit bounds the time for which every later call runs script. Waiting for a
// turn does not count. 0 means no limit. A single step of the engine, such as
// sorting a large array, is not cut short.
func (e *Engine) SetLimit(d time.Duration) { e.limit = d }

// Stop ends the call in progress with ErrStopped, also while it waits for its
// turn. Between two calls it does nothing: it never reaches the next one.
func (e *Engine) Stop() {
	if e.state.CompareAndSwap(running, stopping) {
		e.stop <- struct{}{} // there is room: run takes it out before the next call
	}
}

// Eval runs src as a script and returns String(result). When the script throws,
// the error reads as String of what it threw.
func (e *Engine) Eval(src string) (string, error) {
	var out string
	err := e.run(func() error {
		if !e.takeTurn() {
			return ErrStopped
		}
		defer e.giveTurn()
		result, err := e.script(src, lib.MJS_EVAL_TYPE_GLOBAL)
		if err != nil {
			return err
		}
		text, ok := e.text(result)
		e.free(result)
		if !ok {
			return e.exception()
		}
		out = text
		return nil
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

// RunJobs runs the promise jobs that wait, and those that they add, until none
// is left. A job that fails does not keep the others from running; the first
// error is returned.
func (e *Engine) RunJobs() error {
	return e.run(func() (first error) {
		if !e.takeTurn() {
			return ErrStopped
		}
		defer e.giveTurn()
		for lib.XJS_IsJobPending(e.tls, e.runtime) != 0 && !e.mustEnd() {
			if lib.XJS_ExecutePendingJob(e.tls, e.runtime, 0) >= 0 {
				continue
			}
			if first == nil {
				first = e.exception()
			} else { // unread, because its text can be as large as the engine
				e.free(lib.XJS_GetException(e.tls, e.context))
			}
		}
		return first
	})
}

// Define makes fn a global function. It is called with String(argument).
func (e *Engine) Define(name string, fn func(arg string) string) error {
	return e.run(func() error {
		cname, err := libc.CString(name)
		if err != nil {
			return err
		}
		defer libc.Xfree(e.tls, cname)
		host := e.callback(func(_ *libc.TLS, _ uintptr, _ lib.TJSValue, _ int32, args uintptr) lib.TJSValue {
			return e.host(fn, *at[lib.TJSValue](args))
		})
		// The length of 1 makes the engine supply an argument that is missing.
		function := lib.XJS_NewCFunction2(e.tls, e.context, host, cname, 1, lib.EJS_CFUNC_generic, 0)
		defined := !isException(function)
		if defined {
			global := lib.XJS_GetGlobalObject(e.tls, e.context)
			// This takes function over, even when it fails.
			defined = lib.XJS_DefinePropertyValueStr(e.tls, e.context, global, cname, function,
				lib.MJS_PROP_WRITABLE|lib.MJS_PROP_CONFIGURABLE|lib.MJS_PROP_THROW) >= 0
			e.free(global)
		}
		if defined {
			return nil
		}
		// Reading the exception could run script, and this call has no turn.
		e.free(lib.XJS_GetException(e.tls, e.context))
		if e.refused {
			return ErrMemory
		}
		return fmt.Errorf("the global object does not take the function %s", name)
	})
}

// run makes one call into the engine and says how it ended. What ended a script
// does not always come out as its exception: see mustEnd.
func (e *Engine) run(call func() error) error {
	if !e.state.CompareAndSwap(idle, running) {
		return errUnusable
	}
	e.deadline, e.cut, e.refused, e.outgrown, e.panicked = time.Time{}, false, false, false, nil
	// If call does not return, a panic or runtime.Goexit has come up through
	// the engine and taken frames away that its memory still points to. Running
	// it again, or freeing that memory, could write there. So it is lost.
	after := closed
	defer func() {
		if e.state.Swap(after) == stopping {
			<-e.stop
		}
	}()
	err := call()
	after = idle
	if e.panicked != nil {
		panic(e.panicked)
	}
	switch {
	case e.outgrown:
		return ErrMemory
	case e.cut || e.state.Load() == stopping:
		return ErrStopped
	}
	return err
}

// takeTurn waits until this engine may run script, and starts the time limit.
// It returns false when Stop ends the call first.
func (e *Engine) takeTurn() bool {
	if e.turn != nil {
		select {
		case e.turn <- struct{}{}:
		case <-e.stop:
			e.stop <- struct{}{} // run takes it out
			return false
		}
	}
	if e.state.Load() == stopping {
		e.giveTurn()
		return false
	}
	if e.limit != 0 {
		e.deadline = time.Now().Add(e.limit)
	}
	return true
}

func (e *Engine) giveTurn() {
	if e.turn != nil {
		<-e.turn
	}
}

// mustEnd reports whether the call in progress has to end now. Once true, it
// stays true until the call has ended, and the engine asks at every step.
//
// It has to, because an interruption ends only the code that is running, and
// what called that code can swallow it: promises take every exception for a
// rejection, and what closes an iterator throws it again as one that a script
// can catch. Asked at every step, no function starts and no loop goes round
// again, so the script is over soon whatever it swallows.
func (e *Engine) mustEnd() bool {
	e.cut = e.cut || e.outgrown || e.panicked != nil || e.state.Load() == stopping ||
		!e.deadline.IsZero() && !time.Now().Before(e.deadline)
	if e.cut {
		e.askAfter(0)
		// Every function that ends gets an error that lists its callers. Deep in
		// a recursion that adds up to seconds, so the list ends before it begins.
		if frame := at[lib.TJSRuntime](e.runtime).Fcurrent_stack_frame; frame != 0 {
			at[lib.TJSStackFrame](frame).Fjs_mode |= lib.MJS_MODE_BACKTRACE_BARRIER
		}
	}
	return e.cut
}

// poll is how the engine asks whether to go on. Anything but 0 ends the code
// that is running, past every catch and finally in it.
func (e *Engine) poll(*libc.TLS, uintptr, uintptr) int32 {
	room := int64(0)
	if !e.cut {
		room = e.frameRoom()
		e.outgrown = room < 0
	}
	if e.mustEnd() {
		return 1
	}
	// Every step until the next poll can be a call. With room for all their
	// frames none of them needs to be seen.
	e.askAfter(int32(min(room/maxFrame, pollSteps)))
	return 0
}

// pollSteps is how many steps a script runs at most before the engine asks
// again. The engine's own number is 10,000, but one step can sort an array or
// search a megabyte of text, and 10,000 of those take 7 to 20 s. Asking costs
// about 16 ns and 6 more for each call in progress: see frameRoom.
const pollSteps = 100

// maxFrame is the most that the frame of one call takes: see frameRoom.
const maxFrame = 65535 * (3*16 + 8)

// frameRoom returns how many bytes the engine has left when the frames of the
// calls in progress are counted, and less than 0 when they do not fit. The
// engine itself does not count them. A frame comes straight from the system:
// 16 bytes for each parameter, variable and operand of its function, and 8 for
// each variable that a function inside it uses. A script decides all of these
// numbers, up to 65,535 each, and needs none of the memory: 5,000 calls within
// one another ask the system for 15 GB in a fraction of a second, and give it
// back before anybody looks.
//
// Every call in progress is looked at, each time. Nothing less would do:
// between two polls a script can leave every call and make as many others.
//
// And a script can count its steps, and so begin and end its calls between two
// polls. That is why poll asks again before more calls can have begun than
// there is room for, at every step in the end. An empty engine of 128 MB asks
// every 34 steps, and only one with 367 MB to spare asks every 100.
//
// What that costs, in an engine of 128 MB: about 4 % of the time of BotGuard
// and of the port's work on a player, all of it for asking every 34 steps
// instead of every 100. A loop that does nothing else takes a sixth longer 100
// calls deep, up to twice as long 300 deep, four times 1,000 deep and up to
// twenty times 5,000 deep; one that works on arrays in each round, twice as
// long 1,000 deep and three times 5,000 deep. With every step asking, an empty
// loop takes a third longer. The time limit holds for all of it as before.
//
// What the engine allocates between two polls is not held against the frames
// until the second. So for those steps a script can have its engine's limit in
// allocations and beside it the frames that fitted before: less than twice the
// limit together.
//
// A script that has filled its engine has nothing left for a frame. It ends at
// the next poll, also when it has caught the refusal.
func (e *Engine) frameRoom() int64 {
	const valueSize = int64(unsafe.Sizeof(lib.TJSValue{}))
	left := e.left()
	for address := at[lib.TJSRuntime](e.runtime).Fcurrent_stack_frame; address != 0 && left >= 0; {
		frame := at[lib.TJSStackFrame](address)
		address = frame.Fprev_frame
		if frame.Fcur_func.Ftag != lib.EJS_TAG_OBJECT {
			continue
		}
		function := at[lib.TJSObject](*(*uintptr)(unsafe.Pointer(&frame.Fcur_func.Fu)))
		// A generator or an async function is of another class: its frame is in
		// the engine's memory and counted there. A function of the engine itself
		// is too, and its frame has 4 KB at most, which nothing counts.
		if function.Fclass_id != lib.EJS_CLASS_BYTECODE_FUNCTION {
			continue
		}
		code := at[lib.TJSFunctionBytecode](*(*uintptr)(unsafe.Pointer(&function.Fu)))
		left -= (int64(code.Farg_count)+int64(code.Fvar_count)+int64(code.Fstack_size))*valueSize +
			int64(code.Fvar_ref_count)*int64(unsafe.Sizeof(uintptr(0)))
	}
	return left
}

// left returns how many bytes the engine has left for the frames of calls: its
// limit, less what it has allocated and what bound functions pass on.
func (e *Engine) left() int64 {
	memory := &at[lib.TJSRuntime](e.runtime).Fmalloc_ctx.Fmalloc_state
	return int64(memory.Fmalloc_limit) - int64(memory.Fmalloc_size) - e.passed
}

// askAfter sets how many steps from now the engine asks. A step is a function
// call or one round of a loop.
func (e *Engine) askAfter(steps int32) {
	at[lib.TJSContext](e.context).Finterrupt_counter = steps
}

// watchMemory notes when the engine is refused memory. The exception does not
// tell: with no room for an error object the engine throws null, as a script
// can too, and a script can catch the error and throw another.
func (e *Engine) watchMemory() {
	functions := &at[lib.TJSRuntime](e.runtime).Fmalloc_ctx.Fmf
	malloc := *(*func(*libc.TLS, uintptr, lib.Tsize_t) uintptr)(unsafe.Pointer(&functions.Fjs_malloc))
	realloc := *(*func(*libc.TLS, uintptr, uintptr, lib.Tsize_t) uintptr)(unsafe.Pointer(&functions.Fjs_realloc))
	functions.Fjs_malloc = e.callback(func(tls *libc.TLS, state uintptr, size lib.Tsize_t) uintptr {
		p := malloc(tls, state, size)
		e.refused = e.refused || p == 0
		return p
	})
	functions.Fjs_realloc = e.callback(func(tls *libc.TLS, state, old uintptr, size lib.Tsize_t) uintptr {
		p := realloc(tls, state, old, size)
		e.refused = e.refused || p == 0
		return p
	})
}

// watchBoundFunctions counts the arguments that bound functions pass on. Each
// call of one takes 16 bytes straight from the system for every argument, its
// own and those it was called with, and has no frame that says so. Bound to
// 65,000 arguments, a function that calls itself took 1.5 GB in half a second,
// and one bound again and again passes on all of them at each call.
//
// A call that would take more than the engine has left ends the script at once,
// as a poll would.
func (e *Engine) watchBoundFunctions() {
	class := at[lib.TJSClass](at[lib.TJSRuntime](e.runtime).Fclass_array + lib.EJS_CLASS_BOUND_FUNCTION*unsafe.Sizeof(lib.TJSClass{}))
	type call = func(*libc.TLS, uintptr, lib.TJSValue, lib.TJSValue, int32, uintptr, int32) lib.TJSValue
	bound := *(*call)(unsafe.Pointer(&class.Fcall))
	class.Fcall = e.callback(call(func(tls *libc.TLS, context uintptr, function, this lib.TJSValue, argc int32, argv uintptr, flags int32) lib.TJSValue {
		object := at[lib.TJSObject](*(*uintptr)(unsafe.Pointer(&function.Fu)))
		own := at[lib.TJSBoundFunction](*(*uintptr)(unsafe.Pointer(&object.Fu))).Fargc
		size := (int64(own) + int64(argc)) * int64(unsafe.Sizeof(lib.TJSValue{}))
		e.passed += size
		defer func() { e.passed -= size }()
		e.outgrown = e.outgrown || !e.cut && e.left() < 0
		if e.outgrown {
			e.mustEnd() // from now on the engine asks at every step
			return e.interrupt()
		}
		return bound(tls, context, function, this, argc, argv, flags)
	}))
}

// host calls fn for the script that called it with arg.
func (e *Engine) host(fn func(string) string, arg lib.TJSValue) lib.TJSValue {
	s, ok := e.text(arg)
	if !ok {
		return lib.TJSValue{Ftag: lib.EJS_TAG_EXCEPTION}
	}
	s = e.contain(fn, s)
	if e.mustEnd() {
		// The script must not run on until the next poll, least of all after a
		// panic.
		return e.interrupt()
	}
	return e.value(s)
}

// interrupt ends the code that is running, past every catch and finally in it,
// as the engine itself does after a poll. It returns what a function that the
// engine called has to return then.
func (e *Engine) interrupt() lib.TJSValue {
	interrupted := lib.XJS_ThrowInternalError(e.tls, e.context, interruptedText, 0)
	lib.XJS_SetUncatchableException(e.tls, e.context, 1)
	return interrupted
}

// contain calls fn and keeps a panic from going up through the engine. run
// lets it go on once the script has ended.
func (e *Engine) contain(fn func(string) string, arg string) string {
	defer func() {
		if r := recover(); r != nil {
			e.panicked = r
		}
	}()
	return fn(arg)
}

// script hands src to the engine, which runs it, or compiles it when flags say
// so.
func (e *Engine) script(src string, flags int32) (lib.TJSValue, error) {
	p, err := libc.CString(src)
	if err != nil {
		return lib.TJSValue{}, err
	}
	defer libc.Xfree(e.tls, p)
	result := lib.XJS_Eval(e.tls, e.context, p, lib.Tsize_t(len(src)), scriptName, flags)
	if isException(result) {
		return result, e.exception()
	}
	return result, nil
}

// exception takes the exception that waits in the engine and returns it as an
// error. Its text can come from script, so the caller needs a turn if this
// engine has run any.
func (e *Engine) exception() error {
	thrown := lib.XJS_GetException(e.tls, e.context)
	text, ok := e.text(thrown)
	if !ok {
		e.free(lib.XJS_GetException(e.tls, e.context)) // what reading the first one threw
	}
	e.free(thrown)
	switch {
	case e.refused:
		return ErrMemory
	case text == "":
		return errors.New("the script threw something that has no text")
	}
	return errors.New(text)
}

// text returns String(v), or false with an exception waiting in the engine, as
// for a symbol. Half a surrogate pair stays what the engine makes of it, the
// three bytes of its code point (WTF-8).
func (e *Engine) text(v lib.TJSValue) (string, bool) {
	const size = int(unsafe.Sizeof(lib.Tsize_t(0)))
	length := e.tls.Alloc(size) // a Go variable could move before the engine writes to it
	defer e.tls.Free(size)
	p := lib.XJS_ToCStringLen2(e.tls, e.context, length, v, 0)
	if p == 0 {
		return "", false
	}
	s := string(unsafe.Slice(at[byte](p), *at[lib.Tsize_t](length)))
	lib.XJS_FreeCString(e.tls, e.context, p)
	return s, true
}

// value returns s as a script's string, or the exception when there is no room
// for it.
func (e *Engine) value(s string) lib.TJSValue {
	s = wtf8(s)
	p, err := libc.CString(s)
	if err != nil {
		return lib.XJS_ThrowOutOfMemory(e.tls, e.context)
	}
	defer libc.Xfree(e.tls, p)
	return lib.XJS_NewStringLen(e.tls, e.context, p, lib.Tsize_t(len(s)))
}

func (e *Engine) free(v lib.TJSValue) { lib.XFreeValue(e.tls, e.context, v) }

// callback returns the address at which the engine can call f. It keeps the
// address in memory that the garbage collector does not read, so the Engine
// holds f. That also keeps f on the heap: a function on the stack would move
// when the stack grows.
func (e *Engine) callback(f any) uintptr {
	e.callbacks = append(e.callbacks, f)
	return (*[2]uintptr)(unsafe.Pointer(&f))[1]
}

func isException(v lib.TJSValue) bool { return v.Ftag == lib.EJS_TAG_EXCEPTION }

// at turns an address in the engine's memory into a pointer.
func at[T any](address uintptr) *T {
	return (*T)(*(*unsafe.Pointer)(unsafe.Pointer(&address)))
}

// Text that the engine reads up to its NUL.
var (
	scriptName      = constant("<eval>\x00")
	interruptedText = constant("interrupted\x00")
)

// constant returns the address of a string literal, which never moves.
func constant(literal string) uintptr {
	return uintptr(unsafe.Pointer(unsafe.StringData(literal)))
}

// wtf8 returns s with U+FFFD for every byte that belongs to no character. The
// engine would drop such a byte together with the character after it. Half a
// surrogate pair in the form that text gives it counts as a character.
func wtf8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for len(s) > 0 {
		if len(s) >= 3 && s[0] == 0xED && s[1]&0xE0 == 0xA0 && s[2]&0xC0 == 0x80 {
			b.WriteString(s[:3])
			s = s[3:]
			continue
		}
		r, n := utf8.DecodeRuneInString(s)
		b.WriteRune(r)
		s = s[n:]
	}
	return b.String()
}
