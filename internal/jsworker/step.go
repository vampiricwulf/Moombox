package jsworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsengine"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// engineMemory is how much the scripts of one page or one player can hold.
const engineMemory = 128 << 20

// Every engine of the worker comes from one of these. The tests watch what they
// return, to see that each engine is closed in the end.
var (
	newEngine             = jsengine.New
	newEngineWithoutDates = jsengine.NewWithoutDates
)

// call makes one call on e as a part of a step. The step's context has a
// deadline, and when it is over the call ends with jsengine.ErrStopped. The time
// for which e waits for its turn counts, so the worker answers within its limit
// even while another engine is busy (see jsengine.New).
//
// Two things end the call. Stop ends the wait as well as the script, but does
// nothing if it comes just before the call begins. The engine's own limit ends
// the script then, but does not count the wait.
func call(ctx context.Context, e *jsengine.Engine, f func() error) error {
	if ctx.Err() != nil {
		return jsengine.ErrStopped
	}
	deadline, _ := ctx.Deadline()
	e.SetLimit(max(time.Until(deadline), time.Millisecond)) // 0 would mean no limit
	stopped := make(chan struct{})
	release := context.AfterFunc(ctx, func() {
		defer close(stopped)
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintln(os.Stderr, "panic while stopping a script:", r)
			}
		}()
		e.Stop()
	})
	defer func() {
		if !release() {
			<-stopped // or it could end the next call instead
		}
	}()
	return f()
}

// eval is Eval as a part of a step.
func eval(ctx context.Context, e *jsengine.Engine, src string) (result string, err error) {
	err = call(ctx, e, func() (err error) {
		result, err = e.Eval(src)
		return err
	})
	return result, err
}

// quote writes text as a string for a script, which JSON writes in the same way.
func quote(text string) string {
	literal, _ := json.Marshal(text) // does not fail for a string
	return string(literal)
}

// failure turns the error that ended a step into the worker's answer. doing says
// what the step was for.
func failure(doing string, err error) error {
	switch {
	case errors.Is(err, jsengine.ErrStopped):
		return wire.NewError(wire.KindTime, doing+" did not finish")
	case errors.Is(err, jsengine.ErrMemory):
		return wire.NewError(wire.KindMemory, doing+" took too much memory")
	}
	return wire.NewError(wire.KindScript, err.Error())
}
