package main

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// reserve returns memory that nobody has used yet. That of Go could be what an earlier
// test has left.
func reserve(t *testing.T, size int) []byte {
	t.Helper()
	return mmap(t, -1, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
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
	return mmap(t, int(file.Fd()), int(info.Size()), unix.PROT_READ, unix.MAP_PRIVATE)
}

func mmap(t *testing.T, file, size, protection, flags int) []byte {
	t.Helper()
	block, err := unix.Mmap(file, 0, size, protection, flags)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Munmap(block) })
	return block
}
