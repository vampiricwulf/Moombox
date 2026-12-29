package jsworker

import "syscall"

// processMemory returns the most that the worker has had in RAM at one time: Go's memory,
// the engines', and what it has used of the program's file, but not what is swapped out.
// It never falls, and it begins with the peak of the process that started this one: see
// memoryLimits. What the worker has now is only in /proc/self/statm, and it opens no file.
func processMemory() uint64 {
	var usage syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &usage) // does not fail for the process itself
	return uint64(usage.Maxrss) << 10              // it comes in KB
}
