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

// processMemory returns how much memory the worker has now, Go's and the engines'
// together. It is the commit: what Windows has promised to this process alone, used or
// not. The working set, which is what the process has in RAM, would not do. Windows makes
// it smaller when memory is short, and that is when the limit matters most.
func processMemory() uint64 {
	process, _ := syscall.GetCurrentProcess() // never fails
	var counters processMemoryCounters
	getProcessMemoryInfo.Call(uintptr(process), uintptr(unsafe.Pointer(&counters)), unsafe.Sizeof(counters))
	return uint64(counters.privateUsage)
}
