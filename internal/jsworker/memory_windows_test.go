package jsworker

import (
	"testing"

	"golang.org/x/sys/windows"
)

// Windows takes memory out of RAM when it is short of it. That must not make a worker
// look small.
func TestMemoryThatIsNotInRAMCounts(t *testing.T) {
	const size = 64 << 20
	before := processMemory()
	held, err := windows.VirtualAlloc(0, size, windows.MEM_RESERVE|windows.MEM_COMMIT, windows.PAGE_READWRITE)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.VirtualFree(held, 0, windows.MEM_RELEASE)
	// Nobody has touched it, so it is not in RAM.
	if more := (int(processMemory()) - int(before)) >> 20; more < 32 {
		t.Errorf("with 64 MB that are not in RAM the worker counts %d MB more", more)
	}
}
