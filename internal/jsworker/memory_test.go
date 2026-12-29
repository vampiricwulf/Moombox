package jsworker

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// measured returns a measure of memory that gives one value after the other, and from
// then on the last one.
func measured(values ...uint64) func() uint64 {
	return func() uint64 {
		now := values[0]
		if len(values) > 1 {
			values = values[1:]
		}
		return now
	}
}

func TestTheWorkerEndsWhenItTakesTooMuchMemory(t *testing.T) {
	for _, test := range []struct {
		of     string // what is too much, as the reason names it
		limits []memoryLimit
	}{
		{"for Go", memoryLimits(measured(0, maxGoMemory, maxGoMemory+1), measured(0))},
		{"in all", memoryLimits(measured(0), measured(0 /* at the start */, 0, maxMemory, maxMemory+1))},
	} {
		t.Run(test.of, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				var stderr strings.Builder
				var ended []int
				start := time.Now()
				watchMemory(ctx, &stderr, test.limits, func(exitCode int) { ended = append(ended, exitCode) })
				if took := time.Since(start); !slices.Equal(ended, []int{2}) || took != 300*time.Millisecond {
					t.Errorf("the worker ended with %d after %v, want 2 at the third look, after 300 ms", ended, took)
				}
				wantReason(t, stderr.String(), test.of)
			})
		})
	}
}

// wantReason checks what a worker says that ends itself. Moombox takes a line that
// begins like this for the reason. of is what there was too much of.
func wantReason(t *testing.T, stderr, of string) {
	t.Helper()
	if !strings.HasPrefix(stderr, "fatal error: ") || !strings.Contains(stderr, " MB of memory "+of+", ") || strings.Count(stderr, "\n") != 1 {
		t.Errorf("stderr has %q, want one line that begins with fatal error and names the memory %s", stderr, of)
	}
}

// On Linux a new process begins with the peak of the one that started it. After Moombox
// itself has taken more than a worker may, its workers must still live.
func TestAWorkerThatBeginsAboveTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		taken := uint64(3 * maxMemory)
		limits := memoryLimits(measured(0), func() uint64 { return taken })
		watch := func() (stderr string, ended bool) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			var line strings.Builder
			watchMemory(ctx, &line, limits, func(int) { ended = true })
			return line.String(), ended
		}
		if stderr, ended := watch(); ended || stderr != "" {
			t.Errorf("a worker that has taken nothing itself ended: %q", stderr)
		}
		taken++ // so now it has taken more than the other ever had
		stderr, ended := watch()
		if !ended {
			t.Error("a worker that took more than it began with still runs")
		}
		wantReason(t, stderr, "in all")
	})
}

// Moombox may be too busy to read, or a script may have filled the pipe.
func TestAFullStderrDoesNotKeepTheWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unread, stderr := io.Pipe() // what is written waits until somebody reads it
		defer unread.Close()
		ended := make(chan int, 2) // the second is for when the line does get out
		start := time.Now()
		go func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panic: %v", r)
				}
			}()
			watchMemory(t.Context(), stderr, memoryLimits(measured(maxGoMemory+1), measured(0)), func(exitCode int) { ended <- exitCode })
		}()
		select {
		case code := <-ended:
			if took := time.Since(start); code != 2 || took != 200*time.Millisecond {
				t.Errorf("the worker ended with %d after %v, want 2 after 200 ms, 100 after the first look", code, took)
			}
		case <-time.After(time.Minute):
			t.Error("a worker whose stderr nobody reads goes on")
		}
	})
}

// The engines have limits of their own, so only what Go takes counts here. What earlier
// tests left in Go can go meanwhile, so the 64 MB only have to be there more than half.
func TestWhatTheWorkerCountsAsGosMemory(t *testing.T) {
	const size = 64 << 20
	debug.FreeOSMemory() // or Go would first use what it has and does not need
	before := goMemory()
	more := func() int { return (int(goMemory()) - int(before)) >> 20 }

	func() {
		held := make([]byte, size)
		if more := more(); more < 32 {
			t.Errorf("with 64 MB in Go the worker counts %d MB more", more)
		}
		runtime.KeepAlive(held)
	}()
	debug.FreeOSMemory()
	if more := more(); more > 32 {
		t.Errorf("when Go has given them back, it still counts %d MB more", more)
	}

	e, err := newEngine(2 * size)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := eval(within(t, time.Minute), e, "var held = new ArrayBuffer(64 << 20); held.byteLength"); err != nil {
		t.Fatal(err)
	}
	if more := more(); more > 32 {
		t.Errorf("with 64 MB in an engine it counts %d MB more", more)
	}
}

// Each of these asks a real worker for more than one of its limits allows.
func TestAWorkerThatTakesTooMuchMemoryEndsItself(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector takes several times as much")
	}
	t.Run("for Go", func(t *testing.T) {
		// 10 KB are enough: the port's parser keeps an error for each label and each of
		// the same name around it. If nothing ended the worker, it would take 1 GB and
		// then go on.
		player := []byte(strings.Repeat("a:", 5000))
		wantEnd(t, wire.Message{Op: wire.OpPrepare, Body: json.RawMessage(`{"By":"port"}`), Files: [][]byte{player}}, 1, "for Go")
	})
	t.Run("in all", func(t *testing.T) {
		// No script gets there by itself: its engine ends it. But every page that
		// nobody closes keeps an engine with about 20 MB, so 50 of them are too much,
		// and at 16 MB each these would be. On Linux the worker begins with this
		// process's peak: see memoryLimits.
		pages := int(max(maxMemory, processMemory()) >> 24)
		wantEnd(t, wire.Message{Op: wire.OpOpenPage}, pages, "in all")
	})
}

// wantEnd sends a request to a real worker again and again, at most so many times. The
// worker has to end instead of answering one of them, and to say that it took too much
// memory of this kind.
func wantEnd(t *testing.T, request wire.Message, times int, of string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], wire.Arg, wire.Protocol) // see TestMain
	cmd.Dir = t.TempDir()
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	messages := bufio.NewReader(out)
	if m, err := wire.Read(messages); err != nil || m.Hello == nil {
		t.Errorf("the worker begins with %s, %v, want Hello", show(m), err)
	}
	var last wire.Message
	for request.ID = 1; err == nil && request.ID <= int64(times); request.ID++ {
		if err := wire.Write(in, request); err != nil {
			t.Error(err)
		}
		last, err = wire.Read(messages)
	}
	if err != io.EOF {
		t.Errorf("the worker answers %d times, at last with %s, %v, want it to end", times, show(last), err)
	}
	in.Close() // not before: that ends it as well
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 2 {
		t.Errorf("the worker ended with %v, want exit code 2", cmd.ProcessState)
	}
	wantReason(t, stderr.String(), of)
}
