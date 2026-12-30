package jsworker

import (
	"syscall"
	"unsafe"
)

var getProcessMemoryInfo = syscall.NewLazyDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// processMemoryCounters is the PROCESS_MEMORY_COUNTERS_EX of Windows.
type processMemoryCounters struct {
	size, pageFaults                 uint32
	peakWorkingSet, workingSet       uintptr
	peakPagedPool, pagedPool         uintptr
	peakNonPagedPool, nonPagedPool   uintptr
	pagefileUsage, peakPagefileUsage uintptr
	privateUsage                     uintptr
}

// processMemory returns the most memory that the worker has had at one time, Go's and
// the engines' together. It is the commit: what Windows has promised to this process
// alone, used or not. Windows adds up what it has promised to all programs, and when that
// reaches what it can give, Moombox is refused too. The working set, which is what the
// process has in RAM, would not do: memory that nobody has written to is not in it, and
// Windows makes it smaller when memory is short, which is when the limit matters most.
//
// It is the peak because a script can take gigabytes and give them back between two
// looks, again and again. So it never falls, and what the worker took in one busy moment
// counts until its end. It begins with what this process took to start, never with what
// the process that started it has had.
func processMemory() uint64 {
	return uint64(processMemoryInfo().peakPagefileUsage)
}

func processMemoryInfo() (counters processMemoryCounters) {
	process, _ := syscall.GetCurrentProcess() // never fails
	getProcessMemoryInfo.Call(uintptr(process), uintptr(unsafe.Pointer(&counters)), unsafe.Sizeof(counters))
	return counters
}
