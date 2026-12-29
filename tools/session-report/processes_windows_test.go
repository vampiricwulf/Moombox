package main

import (
	"fmt"
	"os"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// older has Windows give what it gave before 10 22H2.
func older(t *testing.T) {
	original := countersSize
	t.Cleanup(func() { countersSize = original })
	countersSize = uint32(unsafe.Offsetof(memoryCounters{}.privateWorkingSet))
}

func TestWhoIsInTheJob(t *testing.T) {
	cmd := somebody(t)
	f, err := newFamily(cmd.Process)
	if err != nil {
		t.Fatal(err)
	}
	defer f.close()

	// A Moombox puts its helpers into a job of its own.
	inner, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(inner)
	var refused error
	err = cmd.Process.WithHandle(func(handle uintptr) {
		refused = windows.AssignProcessToJobObject(inner, windows.Handle(handle))
	})
	if err != nil || refused != nil {
		t.Fatal(err, refused)
	}
	if m, err := f.look(uint32(cmd.Process.Pid)); err != nil || m.id != cmd.Process.Pid || m.committed < m.memory {
		t.Errorf("a helper gives %+v and the error %v", m, err)
	}

	// The number of one that has ended can be somebody else's by now.
	if m, err := f.look(uint32(os.Getpid())); err != errEnded {
		t.Errorf("a stranger with a number from the list gives %+v and the error %v", m, err)
	}
}

// A virus scanner reads a program like this. What nobody has touched before then becomes
// its private memory, among it 32 MB of Go's crypto library.
func TestAReaderFromOutside(t *testing.T) {
	if raceEnabled {
		t.Skip("such a build brings in more than a released one")
	}
	cmd := somebody(t)
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(process)
	looks := lookAround(t, process, func() {
		var region windows.MemoryBasicInformation
		block := make([]byte, 1<<20)
		for at := uintptr(0); windows.VirtualQueryEx(process, at, &region, unsafe.Sizeof(region)) == nil; at = region.BaseAddress + region.RegionSize {
			const image = 0x1000000 // MEM_IMAGE
			for o := uintptr(0); region.Type == image && o < region.RegionSize; o += uintptr(len(block)) {
				windows.ReadProcessMemory(process, region.BaseAddress+o, &block[0], min(uintptr(len(block)), region.RegionSize-o), nil)
			}
		}
	})
	if looks[0].memory > 32<<20 {
		t.Skip("somebody else has read it already")
	}
	if first, _ := jump(looks); first != 4 {
		t.Errorf("nobody knows the step in %s", inWords(looks))
	}
}

// A program that asks for as much and uses it at once is its own fault.
func TestAProgramThatTakesAsMuch(t *testing.T) {
	looks := lookAround(t, windows.CurrentProcess(), func() {
		block := reserve(t, 32<<20)
		for i := 0; i < len(block); i += 4096 {
			block[i] = 1
		}
	})
	if grown := looks[4].memory - looks[3].memory; grown < 31<<20 {
		t.Fatalf("the process has only %d MB more: %s", grown>>20, inWords(looks))
	}
	if first, _ := jump(looks); first != 0 {
		t.Errorf("that looks like a reader from outside: %s", inWords(looks))
	}
}

// lookAround looks at a process four times, does something, and looks four times more, as
// if there were 50 ms between two looks.
func lookAround(t *testing.T, process windows.Handle, do func()) (looks []look) {
	t.Helper()
	begin := time.Now()
	for i := range 8 {
		if i == 4 {
			do()
		}
		memory, committed, err := memoryIn(process)
		if err != nil {
			t.Fatal(err)
		}
		looks = append(looks, look{at: begin.Add(time.Duration(i) * 50 * time.Millisecond), memory: memory, committed: committed})
	}
	return looks
}

func inWords(looks []look) (words string) {
	for _, l := range looks {
		words += fmt.Sprintf("%d of %d MB, ", l.memory>>20, l.committed>>20)
	}
	return words
}

// reserve returns memory that nobody has used yet. That of Go could be what an earlier
// test has left.
func reserve(t *testing.T, size int) []byte {
	t.Helper()
	address, err := windows.VirtualAlloc(0, uintptr(size), windows.MEM_RESERVE|windows.MEM_COMMIT, windows.PAGE_READWRITE)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.VirtualFree(address, 0, windows.MEM_RELEASE) })
	return at(address, size)
}

// mapped returns the content of a file as memory.
func mapped(t *testing.T, path string) []byte {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	mapping, err := windows.CreateFileMapping(windows.Handle(file.Fd()), nil, windows.PAGE_READONLY, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(mapping)
	address, err := windows.MapViewOfFile(mapping, windows.FILE_MAP_READ, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.UnmapViewOfFile(address) })
	return at(address, int(info.Size()))
}

func at(address uintptr, size int) []byte {
	return unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&address))), size)
}
