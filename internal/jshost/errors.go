// Package jshost is Moombox's side of the script worker. It starts the worker when
// something has to be asked of it, and lets it go when it has had nothing to do for a
// while. Package wire says what the two send each other.
package jshost

import (
	"context"
	"errors"
	"time"
)

// What a request can fail with besides the error of its context and a *wire.Error, which
// says that the work itself has failed. Callers use errors.Is: the first two come with
// the reason around them.
var (
	ErrUnavailable = errors.New("the script worker cannot be started")
	ErrGone        = errors.New("the script worker ended")
	ErrClosed      = errors.New("the script worker is shut down")
)

// PageID names an open page. It is only good for the worker that the page is in.
type PageID struct{ Worker, Page int }

// MayWait reports whether a caller has the time to wait while no worker can be
// started. One that renews a refused link has less than a minute, and needs it for the
// new address. It gets ErrUnavailable at once.
//
// Whoever lets callers wait for work that another caller has begun has to ask this
// too, because the host never sees the deadlines of the callers behind the first.
func MayWait(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) >= time.Minute
}
