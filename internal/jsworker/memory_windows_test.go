package jsworker

import (
	"testing"

	"golang.org/x/sys/windows"
)

// Windows takes memory out of RAM when it is short of it, and a script can give memory
// back before the worker looks. Neither must make a worker look small.
func TestMemoryThatIsNotInRAMOrGivenBackCounts(t *testing.T) {
	// Earlier tests have had more than there is now, and only what goes beyond that
	// shows.
	now := processMemoryInfo()
	size := now.peakPagefileUsage - now.privateUsage + 64<<20
	if size > 1<<30 {
		t.Skipf("this process has had %d MB more than it has now", (size>>20)-64)
	}
	before := processMemory()
	more := func() int { return (int(processMemory()) - int(before)) >> 20 }
	held, err := windows.VirtualAlloc(0, size, windows.MEM_RESERVE|windows.MEM_COMMIT, windows.PAGE_READWRITE)
	if err != nil {
		t.Fatal(err)
	}
	// Nobody has touched it, so it is not in RAM.
	if more := more(); more < 32 {
		t.Errorf("with 64 MB more than ever that are not in RAM, the worker counts %d MB more", more)
	}
	if err := windows.VirtualFree(held, 0, windows.MEM_RELEASE); err != nil {
		t.Fatal(err)
	}
	if more := more(); more < 32 {
		t.Errorf("when it has given them back, the worker counts %d MB more", more)
	}
}
