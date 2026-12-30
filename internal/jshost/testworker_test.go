package jshost_test

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// The test program is also each worker that these tests start as a process. With
// wire.Arg it is the real one, and with fakeArg a stand-in whose behaviour is the next
// argument. With moomboxArg it is a Moombox of its own, to which something happens.
const (
	fakeArg    = "-fake-worker"
	moomboxArg = "-moombox"
)

// TestMain runs the package's tests through treeguard.Run, which fails the run when
// they leave a file in this directory.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case wire.Arg:
			noteProcess()
			os.Exit(jsworker.Main("9.9.9", os.Args))
		case fakeArg:
			noteProcess()
			os.Exit(standInProcess(os.Args[2]))
		case moomboxArg:
			os.Exit(moombox(os.Args[2]))
		}
	}
	if os.Getenv(processesEnv) != "" {
		// A worker, or a Moombox, that got none of these arguments. It would run all
		// the tests, and each of them would start more like it.
		fmt.Fprintln(os.Stderr, "the test program was started without saying what as")
		os.Exit(1)
	}
	// Under the race detector a program sleeps for a second before it exits. The
	// worker processes do without.
	if g := os.Getenv("GORACE"); !strings.Contains(g, "atexit_sleep_ms") {
		os.Setenv("GORACE", strings.TrimSpace(g+" atexit_sleep_ms=0"))
	}
	os.Exit(treeguard.Run(m))
}

// behaviour is how a stand-in differs from a worker that is all right. The zero value
// does not differ, except that a stand-in runs no script and answers at once.
type behaviour struct {
	Missing  string        // the error of the start: there is no program (not for a process)
	Panics   bool          // the start panics (not for a process)
	Starts   time.Duration // how long the start takes (not for a process)
	Exits    bool          // it ends before it says anything
	Hello    time.Duration // how long it takes to say hello
	Mute     bool          // it never does
	Protocol string        // which it speaks, if it is of another release
	Before   string        // what it writes to stdout before it says hello
	After    string        // and after that
	Takes    time.Duration // how long it works on each request
	Silent   []string      // the requests that it does not answer
	Deaf     bool          // it reads no request
	Closes   bool          // it closes its input, so that nobody can write to it
	Wrong    bool          // it answers something else than what it was asked for
	Fails    *wire.Error   // it answers everything with this, as it is
	Says     string        // what it writes to stderr at each request
	Dies     string        // the request at which it ends
	Stderr   string        // what it writes there before it ends by itself
	Code     int           // the exit code then
	Signal   string        // what ends it in the place of an exit code (not for a process)
	Stays    bool          // it does not end with its input, but a minute later
	Survives time.Duration // how long it goes on when it was killed (not for a process)
	Held     bool          // something else has its pipes, also when it has ended (not for a process)
	Lingers  time.Duration // how long its process stays when its output has ended, killed or not (not for a process)
	Leaves   string        // a program with its "stdout" or its "stderr" stays behind (only for a process)
	Tells    string        // what it gives as the compiled player: its "environment", its "name" or its "terminal"
}

// standIn is a worker that runs no script. It speaks wire and works on every request at
// once, like the real one.
type standIn struct {
	behaviour
	in          io.Reader
	out, stderr io.Writer
	killed      <-chan struct{} // nil if it is a process, which needs no telling

	pages int

	mu      sync.Mutex
	got     []string // the requests, in the order in which they came
	crowded []string // those that came while something else had their slot
}

// slot says what a request has to wait for: another one with the same slot. BotGuard,
// tokens and closing a page have none.
func slot(m wire.Message) string {
	switch m.Op {
	case wire.OpOpenPage:
		return "a page"
	case wire.OpPrepare:
		return "preparing " + string(m.Body)
	case wire.OpLoad, wire.OpSolve:
		return "the loaded players"
	}
	return ""
}

// run is the life of a stand-in. It returns the exit code. Only this goroutine writes:
// two that write to one io.Pipe wait for a mutex, and that stops the clock of a bubble.
func (s *standIn) run() int {
	over := make(chan struct{})
	defer close(over)
	if s.Exits {
		return s.end()
	}
	if s.Leaves != "" {
		s.leave()
	}
	hello := time.After(s.Hello)
	if s.Mute {
		hello = nil
	}
	select {
	case <-hello:
	case <-s.killed:
		return -1
	}
	io.WriteString(s.out, s.Before)
	wire.Write(s.out, wire.Message{Hello: &wire.Hello{Protocol: cmp.Or(s.Protocol, wire.Protocol), Version: "9.9.9"}})
	if s.Protocol != "" && !s.Stays {
		return wire.ExitOtherRelease
	}
	io.WriteString(s.out, s.After)
	if s.Closes {
		s.in.(io.Closer).Close()
	}

	requests, answers := make(chan wire.Message), make(chan wire.Message)
	under := map[int64]string{} // the slots of the requests that it works on
	var dying <-chan time.Time
	if !s.Deaf {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					panicked(s.stderr, r)
				}
			}()
			defer close(requests)
			for in := bufio.NewReader(s.in); ; {
				m, err := wire.Read(in)
				if err != nil {
					return
				}
				select {
				case requests <- m:
				case <-over:
					return
				}
			}
		}()
	}
	for {
		select {
		case m, more := <-requests:
			if !more && s.Stays {
				requests, dying = nil, time.After(time.Minute)
				continue
			}
			if !more {
				return 0
			}
			s.mu.Lock()
			s.got = append(s.got, strings.TrimSpace(m.Op+" "+string(m.Body)))
			for _, taken := range under {
				if taken == slot(m) && taken != "" {
					s.crowded = append(s.crowded, m.Op)
				}
			}
			s.mu.Unlock()
			under[m.ID] = slot(m)
			if s.Says != "" {
				fmt.Fprintln(s.stderr, s.Says)
			}
			if m.Op == s.Dies {
				dying = time.After(s.Takes)
				continue
			}
			if slices.Contains(s.Silent, m.Op) {
				continue
			}
			answer := s.answer(m)
			if s.Takes == 0 {
				delete(under, m.ID)
				wire.Write(s.out, answer)
				continue
			}
			go func() {
				defer func() {
					if r := recover(); r != nil {
						panicked(s.stderr, r)
					}
				}()
				select {
				case <-time.After(s.Takes):
				case <-over:
					return
				}
				select {
				case answers <- answer:
				case <-over:
				}
			}()
		case answer := <-answers:
			delete(under, answer.ID)
			wire.Write(s.out, answer)
		case <-dying:
			return s.end()
		case <-s.killed:
			return -1
		}
	}
}

func panicked(stderr io.Writer, r any) { fmt.Fprintln(stderr, "panic: the stand-in:", r) }

// end is what it does when it ends by itself. A long text comes in pieces, as from a
// pipe.
func (s *standIn) end() int {
	for piece := range slices.Chunk([]byte(s.Stderr), 4<<10) {
		s.stderr.Write(piece)
	}
	return s.Code
}

func (s *standIn) answer(m wire.Message) wire.Message {
	a := wire.Message{ID: m.ID}
	body := func(v any) { a.Body, _ = json.Marshal(v) }
	if s.Wrong {
		body([]string{"neither a number nor a text"})
		return a
	}
	if s.Fails != nil {
		a.Err = s.Fails
		return a
	}
	switch m.Op {
	case wire.OpOpenPage:
		s.pages++
		body(s.pages)
	case wire.OpBotGuard:
		a.Files = [][]byte{slices.Concat(m.Files...)}
	case wire.OpToken:
		var in wire.TokenIn
		json.Unmarshal(m.Body, &in)
		body("a token for " + in.Binding)
	case wire.OpPrepare:
		switch s.Tells {
		case "environment":
			a.Files = [][]byte{[]byte(strings.Join(os.Environ(), "\n"))}
		case "name":
			a.Files = [][]byte{[]byte(os.Args[0])}
		case "terminal":
			a.Files = [][]byte{[]byte("its own")}
			if sharesTerminal(os.Getppid()) {
				a.Files = [][]byte{[]byte("Moombox's")}
			}
		default:
			a.Files = [][]byte{append([]byte("compiled "), m.Files[0]...)}
		}
	case wire.OpSolve:
		var in wire.SolveIn
		json.Unmarshal(m.Body, &in)
		out := wire.SolveOut{Sigs: map[string]string{}, Ns: map[string]string{}}
		for _, x := range in.Sigs {
			out.Sigs[x] = "s:" + x
		}
		for _, x := range in.Ns {
			out.Ns[x] = "s:" + x
		}
		body(out)
	}
	return a
}

// leave starts a program that has one of the pipes and stays for a minute.
func (s *standIn) leave() {
	args := standInArgs(behaviour{Hello: time.Minute})
	program := exec.Command(os.Args[0], args...)
	if s.Leaves == "stdout" {
		program.Stdout = os.Stdout
	} else {
		program.Stderr = os.Stderr
	}
	if err := program.Start(); err != nil {
		fmt.Fprintln(s.stderr, "leaving a program behind:", err)
	}
}

// requests returns what the stand-in has been asked for until now.
func (s *standIn) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

// start has the stand-in live in this process.
func (s *standIn) start(t *testing.T, stderr io.Writer) *jshost.Process {
	toWorker, stdin := io.Pipe()
	stdout, fromWorker := io.Pipe()
	killed := make(chan struct{})
	s.in, s.out, s.stderr, s.killed = toWorker, fromWorker, stderr, killed
	exit := make(chan jshost.Exit, 1)
	closePipes := func() {
		if !s.Held {
			toWorker.Close()
			fromWorker.Close()
		}
	}
	kill := sync.OnceFunc(func() {
		close(killed)
		closePipes()
	})
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		e := jshost.Exit{Text: fmt.Sprint("exit status ", s.run())}
		if s.Signal != "" {
			e = jshost.Exit{Text: s.Signal, Signal: true}
		}
		select {
		case <-killed:
			e = jshost.Exit{Text: "signal: killed", Signal: true}
		default:
		}
		exit <- e
		closePipes()
	}()
	return &jshost.Process{
		Stdin: stdin, Stdout: stdout,
		Kill: func() {
			if s.Survives == 0 {
				kill()
			} else {
				time.AfterFunc(s.Survives, kill)
			}
		},
		Wait: func() jshost.Exit {
			e := <-exit
			time.Sleep(s.Lingers)
			return e
		},
	}
}

// standInArgs are the arguments that make the test program a stand-in.
func standInArgs(b behaviour) []string {
	arg, _ := json.Marshal(b)
	return []string{fakeArg, string(arg)}
}

func standInProcess(arg string) int {
	s := standIn{in: os.Stdin, out: os.Stdout, stderr: os.Stderr}
	if err := json.Unmarshal([]byte(arg), &s.behaviour); err != nil {
		fmt.Fprintln(os.Stderr, "the behaviour:", err)
		return 1
	}
	return s.run()
}

// processesEnv names a folder in which every worker process leaves a note: a file that
// has its number in the name, and in it the path of its program.
const processesEnv = "JSHOST_TEST_PROCESSES"

func noteProcess() {
	exe, err := os.Executable()
	if err == nil {
		var note *os.File
		note, err = os.CreateTemp(os.Getenv(processesEnv), fmt.Sprint(os.Getpid(), "-"))
		if err == nil {
			note.WriteString(exe)
			err = note.Close()
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "noting the process:", err)
		os.Exit(1)
	}
}

// processes finds the worker processes that a test has started.
type processes struct {
	t   *testing.T
	dir string
}

// watchProcesses is for a test that starts some. It fails if one of them is left when
// the test is over. There is no need to kill that one: none stays for longer than a
// minute after whoever has started it.
func watchProcesses(t *testing.T) processes {
	t.Helper()
	p := processes{t, t.TempDir()}
	t.Setenv(processesEnv, p.dir)
	t.Cleanup(func() {
		if left := p.left(); len(left) != 0 {
			t.Errorf("the worker processes %v are left", left)
		}
	})
	return p
}

// started returns how many there have been.
func (p processes) started() int {
	p.t.Helper()
	return len(p.notes())
}

// left returns the numbers of those that still run.
func (p processes) left() (pids []int) {
	p.t.Helper()
	for _, name := range p.notes() {
		note, err := os.Stat(name)
		if err != nil {
			p.t.Fatal(err)
		}
		exe, err := os.ReadFile(name)
		if err != nil {
			p.t.Fatal(err)
		}
		number, _, _ := strings.Cut(note.Name(), "-")
		pid, err := strconv.Atoi(number)
		if err != nil {
			p.t.Fatal(err)
		}
		if running(pid, string(exe), note.ModTime()) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func (p processes) notes() []string {
	p.t.Helper()
	notes, err := filepath.Glob(filepath.Join(p.dir, "*-*"))
	if err != nil {
		p.t.Fatal(err)
	}
	return notes
}

// recorder keeps what the host logs, one line for each call: the level, the message,
// and then the names and values.
type recorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *recorder) note(level, msg string, args []any) {
	line := level + " " + msg
	for i := 0; i+1 < len(args); i += 2 {
		line += fmt.Sprintf(" %v=%v", args[i], args[i+1])
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
}

func (r *recorder) Debug(msg string, args ...any) { r.note("DEBUG", msg, args) }
func (r *recorder) Info(msg string, args ...any)  { r.note("INFO", msg, args) }
func (r *recorder) Warn(msg string, args ...any)  { r.note("WARN", msg, args) }
func (r *recorder) Error(msg string, args ...any) { r.note("ERROR", msg, args) }

// at returns the lines of these levels.
func (r *recorder) at(levels ...string) (lines []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, line := range r.lines {
		if level, _, _ := strings.Cut(line, " "); slices.Contains(levels, level) {
			lines = append(lines, line)
		}
	}
	return lines
}
