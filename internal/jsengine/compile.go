package jsengine

import (
	"bytes"
	"fmt"
	"io"
	"unsafe"

	"modernc.org/libc"
	lib "modernc.org/libquickjs"
)

// Strip says what compiled code leaves out.
type Strip int

const (
	KeepSource  Strip = 0 // nothing
	StripSource Strip = 1 // the text of functions: toString does not show it
	StripAll    Strip = 3 // also where in the text an error happened
)

// compileMemory bounds the engine that compiles. The page takes 65 MB with its
// source and 35 MB without, a player 29 MB.
const compileMemory = 128 << 20

// Compile translates src for RunCompiled. The same text gives the same bytes.
//
// It always uses an engine of its own. What to leave out holds for everything
// an engine compiles from then on, scripts that arrive later included, and
// Google's BotGuard script reads its own text. No script runs there, so Compile
// takes no turn.
func Compile(src string, strip Strip) ([]byte, error) {
	e, err := New(compileMemory)
	if err != nil {
		return nil, err
	}
	defer e.Close()
	lib.XJS_SetStripInfo(e.tls, e.runtime, int32(strip))
	var out []byte
	err = e.run(func() error {
		code, err := e.script(src, lib.MJS_EVAL_TYPE_GLOBAL|lib.MJS_EVAL_FLAG_COMPILE_ONLY)
		if err != nil {
			return err
		}
		const size = int(unsafe.Sizeof(lib.Tsize_t(0)))
		length := e.tls.Alloc(size)
		defer e.tls.Free(size)
		p := lib.XJS_WriteObject(e.tls, e.context, length, code, lib.MJS_WRITE_OBJ_BYTECODE)
		e.free(code)
		if p == 0 {
			return e.exception()
		}
		out = bytes.Clone(unsafe.Slice(at[byte](p), *at[lib.Tsize_t](length)))
		lib.Xjs_free(e.tls, e.context, p)
		return nil
	})
	return out, err
}

// RunCompiled runs size bytes of compiled code from r.
//
// Compiled code is trusted input: the engine does not check it. Bytes that
// Compile did not write, or wrote for another Version, can read and write any
// of this process's memory.
func (e *Engine) RunCompiled(r io.Reader, size int) error {
	return e.run(func() error {
		code, err := e.load(r, size)
		if err != nil {
			return err
		}
		if !e.takeTurn() {
			e.free(code)
			return ErrStopped
		}
		defer e.giveTurn()
		if isException(code) {
			return e.exception()
		}
		result := lib.XJS_EvalFunction(e.tls, e.context, code) // frees code
		if isException(result) {
			return e.exception()
		}
		e.free(result)
		return nil
	})
}

// load reads compiled code by way of one buffer outside Go's heap. The code
// runs without it: the page alone is 4.7 MB. What the engine cannot load comes
// back as an exception.
func (e *Engine) load(r io.Reader, size int) (lib.TJSValue, error) {
	p := libc.Xmalloc(e.tls, lib.Tsize_t(size))
	if p == 0 {
		return lib.TJSValue{}, fmt.Errorf("cannot allocate %d bytes for compiled code", size)
	}
	defer libc.Xfree(e.tls, p)
	if _, err := io.ReadFull(r, unsafe.Slice(at[byte](p), size)); err != nil {
		return lib.TJSValue{}, fmt.Errorf("reading compiled code: %w", err)
	}
	return lib.XJS_ReadObject(e.tls, e.context, p, lib.Tsize_t(size), lib.MJS_READ_OBJ_BYTECODE), nil
}
