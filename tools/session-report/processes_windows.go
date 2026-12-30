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

// members returns who is running. With an error somebody is missing in it, or somebody's
// memory.
func (f *family) members() (members []member, failed error) {
	size := uint32(unsafe.Sizeof(f.list))
	if err := windows.QueryInformationJobObject(f.job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&f.list)), size, nil); err != nil {
		return nil, fmt.Errorf("QueryInformationJobObject: %w", err)
	}
	for _, id := range f.list.ids[:f.list.listed] {
		m, err := f.look(uint32(id))
		if err == errEnded || m.name == "conhost.exe" { // the host of a console, which is a part of Windows
			continue
		}
		if err != nil {
			failed = fmt.Errorf("process %d: %w", id, err) // or it is just ending
		}
		if m.name != "" {
			members = append(members, m)
		}
	}
	return members, failed
}

var isProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// look returns the member with this number. With an error it has what could be found out.
func (f *family) look(id uint32) (m member, err error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, id)
	if err == windows.ERROR_INVALID_PARAMETER { // there is no such process
		return m, errEnded
	}
	if err != nil {
		return m, fmt.Errorf("OpenProcess: %w", err)
	}
	defer windows.CloseHandle(process)
	ours := int32(0)
	if ok, _, err := isProcessInJob.Call(uintptr(process), uintptr(f.job), uintptr(unsafe.Pointer(&ours))); ok == 0 {
		return m, fmt.Errorf("IsProcessInJob: %w", err)
	}
	if ours == 0 { // the member has ended, and somebody else has got its number
		return m, errEnded
	}
	m.id = int(id)
	size := uint32(len(f.path))
	if err = windows.QueryFullProcessImageName(process, 0, &f.path[0], &size); err == nil {
		m.name = strings.ToLower(filepath.Base(windows.UTF16ToString(f.path[:size])))
		m.memory, m.committed, err = memoryIn(process)
	}
	if err != nil {
		if ended, e := windows.WaitForSingleObject(process, 0); e == nil && ended == windows.WAIT_OBJECT_0 {
			return m, errEnded
		}
	}
	return m, err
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
	memory, _, err := memoryIn(process)
	return memory, err
}

var getProcessMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// memoryCounters is a PROCESS_MEMORY_COUNTERS_EX2, which Windows has since 10 22H2.
type memoryCounters struct {
	size, faults                                             uint32
	peakWorkingSet, workingSet                               uintptr
	peakPagedPool, pagedPool, peakNonPagedPool, nonPagedPool uintptr
	pagefile, peakPagefile, private, privateWorkingSet       uintptr
	sharedCommit                                             uint64
}

// countersSize is how much of the counters is asked for. The tests ask for as much as an
// older Windows has.
var countersSize = uint32(unsafe.Sizeof(memoryCounters{}))

// memoryIn returns how much memory a process has for itself, and how much it has asked for.
func memoryIn(process windows.Handle) (memory, committed int64, err error) {
	counters := memoryCounters{size: countersSize}
	if ok, _, err := getProcessMemoryInfo.Call(uintptr(process), uintptr(unsafe.Pointer(&counters)), uintptr(countersSize)); ok == 0 {
		return 0, 0, fmt.Errorf("GetProcessMemoryInfo: %w", err)
	}
	if counters.size < uint32(unsafe.Sizeof(counters)) { // it has only filled in what it knows
		return 0, 0, errors.New("this Windows does not tell a private working set")
	}
	return int64(counters.privateWorkingSet), int64(counters.private), nil
}
