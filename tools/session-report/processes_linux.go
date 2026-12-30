package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// memoryKind says what memoryOf returns.
const memoryKind = "anonymous resident memory"

// hide has nothing to do: childproc puts a program in a process group of its own, which
// a Ctrl+C in the terminal does not reach.
func hide(*exec.Cmd) {}

// family is a program with all the processes that it has led to. These are all the
// descendants of this process, which starts nothing else meanwhile.
type family struct{ program int }

// newFamily is to be called before the program has started anything.
func newFamily(program *os.Process) (*family, error) {
	// A process whose parent ends becomes a child of this one then, and not of init.
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return nil, fmt.Errorf("PR_SET_CHILD_SUBREAPER: %w", err)
	}
	return &family{program.Pid}, nil
}

// members returns who is running. With an error somebody is missing in it, or somebody's
// memory.
func (f *family) members() (members []member, failed error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	parents, names := map[int]int{}, map[int]string{}
	for _, e := range entries {
		id, err := strconv.Atoi(e.Name())
		if err != nil {
			continue // no process
		}
		name, parent, err := stat(id)
		switch {
		case err == nil:
			parents[id], names[id] = parent, name
		case err == errEnded, errors.Is(err, fs.ErrPermission) && f.foreign(id): // nothing to us
		default:
			failed = fmt.Errorf("process %d: %w", id, err)
		}
	}
	for id, name := range names {
		if !descends(id, parents) {
			continue
		}
		memory, err := memoryOf(id)
		if err == errEnded {
			continue
		}
		if err != nil {
			failed = fmt.Errorf("process %d: %w", id, err) // or it is just ending
		}
		members = append(members, member{id: id, name: name, memory: memory})
	}
	return members, failed
}

// read returns what a file about a process says. The tests let it say something else.
var read = func(id int, file string) ([]byte, error) {
	text, err := os.ReadFile(fmt.Sprintf("/proc/%d/%s", id, file))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
		err = errEnded
	}
	return text, err
}

// foreign reports whether a process that Linux hides (hidepid) is somebody else's, or has
// just ended. Who descends from the program belongs to the same user as this one.
func (f *family) foreign(id int) bool {
	user, err := owner(id)
	return id != f.program && (err == nil && user != os.Geteuid() || errors.Is(err, fs.ErrNotExist))
}

// owner returns whose process it is, which Linux tells also of one that it hides. The
// tests let it say something else.
var owner = func(id int) (int, error) {
	info, err := os.Stat(fmt.Sprintf("/proc/%d", id))
	if err != nil {
		return 0, err
	}
	return int(info.Sys().(*syscall.Stat_t).Uid), nil
}

// stat returns the name of a process and the number of its parent.
func stat(id int) (name string, parent int, err error) {
	line, err := read(id, "stat")
	if err != nil {
		return "", 0, err
	}
	// 1234 (name) S 1233 ...: the name can have any character in it.
	begin, end := bytes.IndexByte(line, '('), bytes.LastIndexByte(line, ')')
	if begin < 0 || end < begin {
		return "", 0, errors.New("its stat has no name")
	}
	var state string
	if _, err := fmt.Sscan(string(line[end+1:]), &state, &parent); err != nil {
		return "", 0, fmt.Errorf("its stat: %w", err)
	}
	if state == "Z" || state == "X" {
		return "", 0, errEnded // it is only waiting for its parent to notice
	}
	return string(line[begin+1 : end]), parent, nil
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

// memoryOf returns how much memory a process has for itself, in bytes.
func memoryOf(id int) (int64, error) {
	status, err := read(id, "status")
	if err != nil {
		return 0, err
	}
	return memoryIn(status)
}

func memoryIn(status []byte) (int64, error) {
	if kB, err := strconv.ParseInt(field(status, "RssAnon"), 10, 64); err == nil {
		return kB << 10, nil
	}
	if state := field(status, "State"); state == "Z" || state == "X" {
		return 0, errEnded // it is only waiting for its parent to notice
	}
	return 0, errors.New("this Linux does not tell the anonymous memory")
}

// field returns the first word after a name in the status of a process.
func field(status []byte, name string) (value string) {
	_, rest, _ := bytes.Cut(status, []byte("\n"+name+":"))
	fmt.Sscan(string(rest), &value)
	return value
}
