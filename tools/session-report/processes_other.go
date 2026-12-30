//go:build !windows && !linux

package main

import (
	"errors"
	"os"
	"os/exec"
)

// Moombox runs on Windows and on Linux. Elsewhere this only has to build.

const memoryKind = "memory"

var errOnlyThere = errors.New("only on Windows and on Linux")

func hide(*exec.Cmd) {}

type family struct{}

func newFamily(*os.Process) (*family, error) { return nil, errOnlyThere }

func (*family) members() ([]member, error) { return nil, errOnlyThere }
func (*family) end() error                 { return errOnlyThere }
func (*family) close()                     {}

func memoryOf(int) (int64, error) { return 0, errOnlyThere }
