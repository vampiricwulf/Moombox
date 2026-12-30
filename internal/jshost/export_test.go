package jshost

import "io"

// What the tests put in the place of a program that was started.
type (
	Process = process
	Exit    = exit
)

// NewWith returns a Host that gets its workers from start. A worker that is no process
// lets the rules about time be tested on the clock of a synctest bubble.
func NewWith(o Options, start func(stderr io.Writer) (*Process, error)) *Host {
	h := New(o)
	h.start = start
	return h
}
