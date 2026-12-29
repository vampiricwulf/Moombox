package main

import (
	"os"
	"testing"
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
	if m, err := f.look(uint32(cmd.Process.Pid)); err != nil || m.id != cmd.Process.Pid {
		t.Errorf("a helper gives %+v and the error %v", m, err)
	}

	// The number of one that has ended can be somebody else's by now.
	if m, err := f.look(uint32(os.Getpid())); err != errEnded {
		t.Errorf("a stranger with a number from the list gives %+v and the error %v", m, err)
	}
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
