package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// memoryKind says what memoryOf returns. The Task Manager shows the same.
const memoryKind = "private working set"

// hide gives a program a console that nobody sees. A Ctrl+C in ours does not reach it.
func hide(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

// family is a program with all the processes that it has led to. They are in one job
// object: whatever one of them starts is in it, too. The number of a process's parent
// would not do, because Windows gives it to somebody else when the parent has ended.
type family struct {
	job windows.Handle

	// What Windows writes to in members. It would not do on the stack, which can move.
	list processList
	path [windows.MAX_LONG_PATH]uint16
}

// processList is a JOBOBJECT_BASIC_PROCESS_ID_LIST with room for more processes than a
// Moombox ever has.
type processList struct {
	assigned, listed uint32
	ids              [1024]uintptr
}

// newFamily is to be called before the program has started anything.
func newFamily(program *os.Process) (*family, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	var refused error
	err = program.WithHandle(func(handle uintptr) {
		refused = windows.AssignProcessToJobObject(job, windows.Handle(handle))
	})
	if err == nil {
		err = refused
	}
	if err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	return &family{job: job}, nil
}

// members returns who is running. With an error it is not everybody.
func (f *family) members() (members []member, failed error) {
	size := uint32(unsafe.Sizeof(f.list))
	if err := windows.QueryInformationJobObject(f.job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&f.list)), size, nil); err != nil {
		return nil, fmt.Errorf("QueryInformationJobObject: %w", err)
	}
	for _, id := range f.list.ids[:f.list.listed] {
		m, err := f.look(uint32(id))
		switch {
		case err == errEnded:
		case err != nil:
			failed = err
		case m.name != "conhost.exe": // the host of a console, which is a part of Windows
			members = append(members, m)
		}
	}
	return members, failed
}

var errEnded = errors.New("the process has ended")

func (f *family) look(id uint32) (member, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, id)
	if err == windows.ERROR_INVALID_PARAMETER { // there is no such process
		return member{}, errEnded
	}
	if err != nil {
		return member{}, fmt.Errorf("OpenProcess: %w", err)
	}
	defer windows.CloseHandle(process)
	size := uint32(len(f.path))
	memory := int64(0)
	if err = windows.QueryFullProcessImageName(process, 0, &f.path[0], &size); err == nil {
		memory, err = memoryIn(process)
	}
	if err != nil {
		if ended, e := windows.WaitForSingleObject(process, 0); e == nil && ended == windows.WAIT_OBJECT_0 {
			return member{}, errEnded
		}
		return member{}, fmt.Errorf("process %d: %w", id, err) // or it is just ending
	}
	return member{int(id), strings.ToLower(filepath.Base(windows.UTF16ToString(f.path[:size]))), memory}, nil
}

// end ends whoever is still running.
func (f *family) end() error { return windows.TerminateJobObject(f.job, 1) }

func (f *family) close() { windows.CloseHandle(f.job) }

// memoryOf returns how much memory a process has for itself, in bytes.
func memoryOf(id int) (int64, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(id))
	if err != nil {
		return 0, fmt.Errorf("OpenProcess: %w", err)
	}
	defer windows.CloseHandle(process)
	return memoryIn(process)
}

var getProcessMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

func memoryIn(process windows.Handle) (int64, error) {
	var counters struct { // PROCESS_MEMORY_COUNTERS_EX2, since Windows 10 22H2
		size, faults                                             uint32
		peakWorkingSet, workingSet                               uintptr
		peakPagedPool, pagedPool, peakNonPagedPool, nonPagedPool uintptr
		pagefile, peakPagefile, private, privateWorkingSet       uintptr
		sharedCommit                                             uint64
	}
	counters.size = uint32(unsafe.Sizeof(counters))
	if ok, _, err := getProcessMemoryInfo.Call(uintptr(process), uintptr(unsafe.Pointer(&counters)), uintptr(counters.size)); ok == 0 {
		return 0, fmt.Errorf("GetProcessMemoryInfo: %w", err)
	}
	return int64(counters.privateWorkingSet), nil
}
