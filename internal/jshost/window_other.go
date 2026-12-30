//go:build !windows

package jshost

import "os/exec"

// hideWindow has nothing to do here. There is no window, and childproc puts the worker
// into a process group of its own, so a Ctrl+C in the terminal does not reach it.
func hideWindow(*exec.Cmd) {}
