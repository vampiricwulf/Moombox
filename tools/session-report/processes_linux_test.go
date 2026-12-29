package main

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// older has Linux give what it gave before 4.5.
func older(t *testing.T) {
	original := anonymous
	t.Cleanup(func() { anonymous = original })
	anonymous = "NoSuchMemory"
}

func TestTheMemoryInAStatus(t *testing.T) {
	const running = "Name:\tmoombox\nState:\tS (sleeping)\nTgid:\t7\n"
	if got, err := memoryIn([]byte(running + "VmRSS:\t    9000 kB\nRssAnon:\t    1234 kB\nRssFile:\t    7766 kB\n")); got != 1234<<10 || err != nil {
		t.Errorf("got %d and the error %v, want 1234 kB", got, err)
	}
	for _, state := range []string{"Z (zombie)", "X (dead)"} {
		if got, err := memoryIn([]byte("Name:\tmoombox\nState:\t" + state + "\nTgid:\t7\n")); err != errEnded {
			t.Errorf("a process in the state %s gives %d and the error %v", state, got, err)
		}
	}
	if got, err := memoryIn([]byte(running + "VmRSS:\t    9000 kB\n")); err == nil || err == errEnded {
		t.Errorf("an older kernel gives %d and the error %v", got, err)
	}
}

func TestAStatusThatCannotBeRead(t *testing.T) {
	if got, err := memoryOf(1 << 23); err != errEnded { // no process has so high a number
		t.Errorf("a process that is gone gives %d and the error %v", got, err)
	}
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Max: limit.Max}); err != nil {
		t.Fatal(err)
	}
	got, err := memoryOf(os.Getpid())
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	if err == nil || err == errEnded {
		t.Errorf("without a file to open this process has %d bytes, and the error is %v", got, err)
	}
}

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
