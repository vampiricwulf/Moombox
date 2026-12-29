package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"

	"golang.org/x/sys/unix"
)

// memoryKind says what memoryOf returns.
const memoryKind = "anonymous resident memory"

// hide has nothing to do: childproc puts a program in a process group of its own, which
// a Ctrl+C in the terminal does not reach.
func hide(*exec.Cmd) {}

// family is a program with all the processes that it has led to. These are all the
// descendants of this process, which starts nothing else meanwhile.
type family struct{}

// newFamily is to be called before the program has started anything.
func newFamily(*os.Process) (*family, error) {
	// A process whose parent ends becomes a child of this one then, and not of init.
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return nil, fmt.Errorf("PR_SET_CHILD_SUBREAPER: %w", err)
	}
	return &family{}, nil
}

// members returns who is running. With an error it is not everybody.
func (f *family) members() (members []member, failed error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	parents, names := map[int]int{}, map[int]string{}
	for _, e := range entries {
		if id, err := strconv.Atoi(e.Name()); err == nil {
			if name, parent, ok := stat(id); ok {
				parents[id], names[id] = parent, name
			}
		}
	}
	for id, name := range names {
		if !descends(id, parents) {
			continue
		}
		memory, err := memoryOf(id)
		switch {
		case err == errEnded:
		case err != nil:
			failed = err
		default:
			members = append(members, member{id, name, memory})
		}
	}
	return members, failed
}

// stat returns the name of a process and the number of its parent, unless the process
// has ended.
func stat(id int) (name string, parent int, ok bool) {
	// 1234 (name) S 1233 ...: the name can have any character in it.
	line, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", id))
	begin, end := bytes.IndexByte(line, '('), bytes.LastIndexByte(line, ')')
	if err != nil || begin < 0 || end < begin {
		return "", 0, false
	}
	var state string
	if _, err := fmt.Sscan(string(line[end+1:]), &state, &parent); err != nil || state == "Z" || state == "X" {
		return "", 0, false
	}
	return string(line[begin+1 : end]), parent, true
}

// descends reports whether a process comes from this one.
func descends(id int, parents map[int]int) bool {
	for range 100 { // the numbers are not all from the same moment, and could make a circle
		switch id = parents[id]; id {
		case os.Getpid():
			return true
		case 0:
			return false
		}
	}
	return false
}

// end ends whoever is still running.
func (f *family) end() error {
	members, err := f.members()
	for _, m := range members {
		process, e := os.FindProcess(m.id) // has a handle to it
		if e == nil {
			e = process.Kill()
		}
		if e != nil && !errors.Is(e, os.ErrProcessDone) {
			err = errors.Join(err, e)
		}
	}
	return err
}

func (f *family) close() {}

var errEnded = errors.New("the process has ended")

// memoryOf returns how much memory a process has for itself, in bytes.
func memoryOf(id int) (int64, error) {
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", id))
	if err != nil {
		return 0, errEnded
	}
	_, rest, ok := bytes.Cut(status, []byte("\nRssAnon:"))
	if !ok {
		return 0, errEnded // it is only waiting for its parent to notice
	}
	var kB int64
	if _, err := fmt.Sscan(string(rest), &kB); err != nil {
		return 0, fmt.Errorf("RssAnon: %w", err)
	}
	return kB << 10, nil
}
