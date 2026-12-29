//go:build !windows

package jsengine

// turn is nil, so engines take none: the C library converts every local date in
// memory of the caller's here, and any number of engines can run script at once.
var turn chan struct{}
