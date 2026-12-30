//go:build !windows && !linux

package jsworker

// processMemory is not known here, so only Go's memory has a limit. Moombox supports
// Windows and Linux; everything else only has to build.
func processMemory() uint64 { return 0 }
