package main

import (
	"fmt"
	"os"
	"regexp"
	"testing"

	"golang.org/x/sys/unix"
)

// older has Linux give what it gave before 4.5.
func older(t *testing.T) {
	original := read
	t.Cleanup(func() { read = original })
	read = func(id int, file string) ([]byte, error) {
		text, err := original(id, file)
		return regexp.MustCompile(`(?m)^RssAnon:.*\n`).ReplaceAll(text, nil), err
	}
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

func TestWhatCannotBeRead(t *testing.T) {
	const gone = 1 << 23 // no process has so high a number
	if got, err := memoryOf(gone); err != errEnded {
		t.Errorf("a process that is gone gives %d and the error %v", got, err)
	}
	if name, _, err := stat(gone); err != errEnded {
		t.Errorf("a process that is gone gives the name %q and the error %v", name, err)
	}
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Max: limit.Max}); err != nil {
		t.Fatal(err)
	}
	got, e1 := memoryOf(os.Getpid())
	name, _, e2 := stat(os.Getpid())
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	if e1 == nil || e1 == errEnded {
		t.Errorf("without a file to open this process has %d bytes, and the error is %v", got, e1)
	}
	if e2 == nil || e2 == errEnded {
		t.Errorf("without a file to open this process has the name %q, and the error is %v", name, e2)
	}
}

func TestAProcessThatNobodyCanPlace(t *testing.T) {
	cmd := somebody(t)
	f, err := newFamily(cmd.Process)
	if err != nil {
		t.Fatal(err)
	}
	original := read
	t.Cleanup(func() { read = original })
	for _, c := range []struct {
		name   string
		id     int
		stat   string
		err    error
		fails  bool
		others int // of ours that are found all the same
	}{
		{"one that could be ours", cmd.Process.Pid, "", unix.EMFILE, true, 0},
		{"one with a strange stat", cmd.Process.Pid, "1 2 3", nil, true, 0},
		{"one that nobody but its owner may see", 1, "", unix.EPERM, false, 1},
		{"one that has just ended", cmd.Process.Pid, "", errEnded, false, 0},
		{"one that waits for its parent", cmd.Process.Pid, fmt.Sprintf("7 (moombox) Z %d", os.Getpid()), nil, false, 0},
	} {
		read = func(id int, file string) ([]byte, error) {
			if id == c.id && file == "stat" {
				return []byte(c.stat), c.err
			}
			return original(id, file)
		}
		members, err := f.members()
		if (err != nil) != c.fails || len(members) != c.others {
			t.Errorf("%s: got %+v and the error %v", c.name, members, err)
		}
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
