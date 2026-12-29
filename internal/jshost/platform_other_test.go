//go:build !windows

package jshost_test

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// running reports whether the process pid runs the program exe. One that has ended and
// that nobody has waited for has no program any more. It takes long until a number is
// given to another process here, so the time does not matter.
func running(pid int, exe string, _ time.Time) bool {
	path, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	return err == nil && strings.TrimSuffix(path, " (deleted)") == exe
}

// sharesTerminal reports whether a Ctrl+C in the terminal of the process pid reaches this
// one too. It goes to a whole process group.
func sharesTerminal(pid int) bool {
	group, err := syscall.Getpgid(pid)
	return err != nil || group == syscall.Getpgrp()
}

// giveTerminal puts a program into a process group of its own, as a shell does.
func giveTerminal(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
