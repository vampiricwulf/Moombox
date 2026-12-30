package jshost

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/vampiricwulf/Moombox/internal/childproc"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// process is a program that was started to be a worker.
type process struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Kill   func()      // from any goroutine, and also when it has ended already
	Wait   func() exit // from the one that has started it, when Stdout has ended
}

// exit is how a program has ended.
type exit struct {
	Text   string // "exit status 1" or "signal: killed"
	Signal bool   // it was a signal
}

// procSelf is the running program on Linux, whatever is at its path by now.
const procSelf = "/proc/self/exe"

// start starts the program. What it writes to stderr goes there, and all of it has
// before Wait returns.
func (o Options) start(stderr io.Writer) (*process, error) {
	path, err := o.Exe()
	if err != nil {
		return nil, err
	}
	cmd := childproc.CommandContext(context.Background(), path, o.Args...)
	if path == procSelf { // the process list would show that
		if name, err := os.Executable(); err == nil {
			cmd.Args[0] = name
		}
	}
	cmd.Env = environment(os.Environ())
	cmd.Stderr = stderr
	cmd.WaitDelay = leaveTime // for the rest of stderr, if something else has the pipe too
	hideWindow(cmd.Cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if err := goesFirst(cmd.Process.Pid); err != nil {
		o.Logger.Debug("[YouTubeHelper] if memory runs out, the system may end Moombox and not the script worker", "err", err)
	}
	return &process{
		Stdin:  stdin,
		Stdout: stdout,
		Kill:   func() { cmd.Process.Kill() },
		Wait: func() exit {
			err := cmd.Wait()
			if cmd.ProcessState == nil {
				return exit{Text: err.Error()}
			}
			status, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
			return exit{Text: cmd.ProcessState.String(), Signal: status.Signaled()}
		},
	}, nil
}

// environment is Moombox's own without what is meant for Moombox alone: the marks that
// its launcher sets, and the switch for its profiler. PATH is not in it either. Each
// start of a worker initialises all packages of Moombox, and one of them,
// github.com/atotto/clipboard, looks for its programs in the whole PATH. In WSL, which
// has the folders of Windows there, that takes half a second. A worker starts no
// program.
func environment(moombox []string) []string {
	return slices.DeleteFunc(moombox, func(v string) bool {
		name, _, _ := strings.Cut(v, "=")
		if runtime.GOOS == "windows" { // Path is the same variable there
			name = strings.ToUpper(name)
		}
		return strings.HasPrefix(name, "_MOOMBOX_") || name == "MOOMBOX_PPROF" || name == "PATH"
	})
}

// worker is a worker and what it has been given to do. Host.mu guards it.
type worker struct {
	number  int
	process *process      // nil until it has been started
	gone    chan struct{} // closed when its process has ended

	deadline time.Time // when it is killed if it has not said hello
	hello    bool      // it has
	leaves   time.Time // when it was let go, if it was
	killed   time.Time // when it was killed, if it was
	reason   string    // why, if the host had a reason to kill it
	stuck    string    // what the system does not get done, if it was still there long after that

	requests []*call // what it works on, in the order in which it was sent
	lastID   int64
	answered bool      // it has answered a request
	idle     time.Time // since when it works on nothing, if that is so

	queue []wire.Message // what has to be written to its stdin
	more  *sync.Cond     // tells write that there is something in the queue, or no more to come
}

// serves reports whether the worker takes requests. w can be nil: there is none.
func (w *worker) serves() bool {
	return w != nil && w.hello && w.leaves.IsZero() && w.killed.IsZero()
}

// undecided reports whether there is something to wait for in a worker that takes no
// requests. Either its start is under way, or it has just failed, and the reason comes
// with the end of its process. Both have a limit, because the system may get neither
// done. w can be nil here too.
func (w *worker) undecided(now time.Time) bool {
	switch {
	case w == nil, w.stuck != "":
		return false
	case !w.hello:
		return now.Before(w.deadline)
	}
	return w.reason == "" && now.Before(w.killed.Add(leaveTime))
}

// busyWith reports whether something has the slot.
func (w *worker) busyWith(slot string) bool {
	return slot != "" && slices.ContainsFunc(w.requests, func(c *call) bool { return c.slot() == slot })
}

// send gives the worker a request.
func (w *worker) send(c *call) {
	w.requests = append(w.requests, c)
	c.id = w.post(wire.Message{Op: c.op, Body: c.in, Files: c.files})
}

// post puts a message in the queue and returns its number. No caller waits for the
// pipe: a worker that does not read would hold it up for longer than its context allows.
func (w *worker) post(m wire.Message) int64 {
	w.lastID++
	m.ID = w.lastID
	w.queue = append(w.queue, m)
	w.more.Signal()
	return m.ID
}

// closePage has the worker close a page. This is no request: nobody waits for it.
func (w *worker) closePage(page int) {
	w.post(wire.Message{Op: wire.OpClosePage, Body: json.RawMessage(strconv.Itoa(page))})
}

// take returns the request with this number, which is over. It is nil if there is none.
func (w *worker) take(id int64) *call {
	i := slices.IndexFunc(w.requests, func(c *call) bool { return c.id == id })
	if i < 0 {
		return nil
	}
	c := w.requests[i]
	w.requests = slices.Delete(w.requests, i, i+1)
	w.idle = time.Now()
	return c
}

// letGo ends the worker by closing its stdin.
func (w *worker) letGo(now time.Time) {
	w.leaves = now
	w.more.Signal()
}

// kill ends the worker, if nothing has yet. The first reason counts.
func (w *worker) kill(reason string) {
	if !w.killed.IsZero() {
		return
	}
	w.killed, w.reason = time.Now(), reason
	if w.process != nil {
		w.process.Kill()
	}
	w.more.Signal()
}

// ending is why a worker is no more.
type ending struct {
	otherRelease bool // it belonged to one
	reason       string
}

// launch starts a worker, in a goroutine that goes on without whoever has asked for it.
func (h *Host) launch(now time.Time) {
	h.workers++
	w := &worker{number: h.workers, deadline: now.Add(helloTime), gone: make(chan struct{}), more: sync.NewCond(&h.mu)}
	h.worker = w
	go func() {
		defer close(w.gone)
		defer func() {
			if r := recover(); r != nil {
				h.panicked(r)
			}
		}()
		e := ending{reason: "panic"}
		defer func() { h.ended(w, e) }() // whatever happens, or nobody would ever get a worker again
		e = h.run(w)
		h.report(w, e)
	}()
}

// run is the life of a worker. Its process is started and waited for in one goroutine,
// because on Linux it is tied to the thread that has started it (see childproc).
func (h *Host) run(w *worker) (e ending) {
	said := &complaints{logger: h.o.Logger}
	p, err := h.start(said)
	if err != nil {
		return ending{reason: oneLine(err.Error())}
	}
	written := make(chan struct{})
	go func() {
		defer close(written)
		defer func() {
			if r := recover(); r != nil {
				h.panicked(r)
			}
		}()
		h.write(w, p.Stdin)
	}()
	defer func() {
		h.change(func() { w.kill(e.reason) })
		<-written // or it could still refuse a request that ended gives an outcome, too
		how := p.Wait()
		said.end()
		signal := ""
		if how.Signal {
			signal = how.Text
		}
		if e.otherRelease {
			return
		}
		// What the host knows is certain, and what Go writes when it ends a program is
		// the next best. A system that is short of memory kills without a word. Of what
		// else was said the first line counts: an old release, which does not know the
		// arguments, names them there, and then lists all that it knows.
		e.reason = oneLine(cmp.Or(w.reason, said.crash, signal, said.first, how.Text))
	}()
	h.change(func() {
		w.process = p
		if !w.killed.IsZero() { // before there was a process
			p.Kill()
			w.killed, w.stuck = time.Now(), ""
		}
	})
	return h.read(w, p.Stdout)
}

// cutOff is for a worker that is still there long after it was killed. If only something
// else has its pipes, its end is noted as soon as they are closed on this side. If it is
// the system that has not ended it, or is still starting it (then p is nil), all that is
// left is to say so, because no other is started before that. The goroutine is for the
// lock, which whoever calls this holds.
func (h *Host) cutOff(p *process) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				h.panicked(r)
			}
		}()
		h.o.Logger.Warn(fmt.Sprintf("[YouTubeHelper] the script worker is still there %v after it was killed", leaveTime))
		if p != nil {
			p.Stdin.Close()
			p.Stdout.Close()
		}
	}()
}

// read passes on what the worker says until there is no more, or something that is no
// message. Then e has the reason to end it.
func (h *Host) read(w *worker, stdout io.Reader) (e ending) {
	messages := bufio.NewReaderSize(stdout, 64<<10)
	m, err := wire.Read(messages)
	if err == nil {
		if m.Hello == nil {
			return ending{reason: "it began without hello"}
		}
		version := oneLine(m.Hello.Version)
		if m.Hello.Protocol != wire.Protocol {
			const reason = "the program file belongs to another release, so Moombox has to be restarted"
			h.mu.Lock()
			log := h.o.Logger.Info
			if h.trouble.repeats(reason) {
				log = h.o.Logger.Debug
			}
			h.mu.Unlock()
			log("[YouTubeHelper] "+reason, "version", version)
			return ending{otherRelease: true, reason: reason}
		}
		h.o.Logger.Debug("[YouTubeHelper] the script worker is ready", "version", version)
		h.greeted(w)
	}
	for err == nil {
		if m, err = wire.Read(messages); err == nil {
			h.answered(w, m)
		}
	}
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return ending{} // it has ended, or is about to
	}
	return ending{reason: "reading its messages: " + err.Error()}
}

// write sends what is in the queue until the worker has to end.
func (h *Host) write(w *worker, stdin io.WriteCloser) {
	defer stdin.Close()
	for {
		m, more := h.nextMessage(w)
		if !more {
			return
		}
		switch err := wire.Write(stdin, m); err {
		case nil:
		case wire.ErrTooLarge:
			h.refused(w, m.ID)
		default: // the pipe is broken, so the worker is no good any more
			h.change(func() { w.kill("") })
			return
		}
	}
}

// nextMessage waits for something to send. more is false when the worker is to end.
// Whatever is in the queue then is for nobody.
func (h *Host) nextMessage(w *worker) (m wire.Message, more bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for w.killed.IsZero() && w.leaves.IsZero() {
		if len(w.queue) > 0 {
			m = w.queue[0]
			w.queue = slices.Delete(w.queue, 0, 1)
			return m, true
		}
		w.more.Wait()
	}
	return m, false
}

// report puts the end of a worker into the log. That is worth a warning, unless it was
// to end, an update explains it, or the log has said the same of the one before: in an
// outage, which can last for days, somebody asks for a worker every minute. The interfaces
// call the worker the YouTube helper.
func (h *Host) report(w *worker, e ending) {
	h.mu.Lock()
	log, what := h.o.Logger.Warn, ErrGone
	if h.wanted(w) || e.otherRelease || h.trouble.repeats(e.reason) {
		log = h.o.Logger.Debug
	}
	if w.process == nil {
		what = ErrUnavailable
	}
	h.mu.Unlock()
	log("[YouTubeHelper] "+what.Error(), "reason", e.reason)
}

// complaints is what a worker writes to stderr. Each line goes into the log, and two of
// them can tell why it ended.
type complaints struct {
	logger logger
	line   []byte // the beginning of the one that has not ended yet
	first  string // the first line
	crash  string // the first one that begins like Go's own when it ends a program
	stack  bool   // from here on come the stacks that Go writes after it
}

// maxLine is how much of a line counts.
const maxLine = 4 << 10

func (c *complaints) Write(p []byte) (int, error) {
	defer func() { // the goroutine is one of os/exec
		if r := recover(); r != nil {
			c.logger.Error("[YouTubeHelper] panic", "panic", fmt.Sprint(r))
		}
	}()
	for rest := p; len(rest) > 0; {
		line, after, ended := bytes.Cut(rest, []byte("\n"))
		c.line = append(c.line, line[:min(len(line), maxLine-len(c.line))]...)
		if ended {
			c.end()
		}
		rest = after
	}
	return len(p), nil
}

// end ends a line.
func (c *complaints) end() {
	line := strings.TrimRight(string(c.line), " \t\r")
	c.line = c.line[:0]
	if line == "" {
		return
	}
	shown := oneLine(line)
	if c.stack = c.stack || strings.HasPrefix(line, "goroutine "); c.stack {
		shown = printable(line) // oneLine would take the names of the files for secrets
	}
	c.logger.Debug("[YouTubeHelper] the script worker says", "stderr", shown)
	c.first = cmp.Or(c.first, line)
	for _, beginning := range []string{"panic:", "fatal error:", "runtime:"} {
		if strings.HasPrefix(line, beginning) {
			c.crash = cmp.Or(c.crash, line)
		}
	}
}

// oneLine makes a text that can go to the operator and into the log of what a program or
// the system says: it is short, and nothing is left in it that could be a secret. A
// worker does the same with its errors. But a script can have taken it over.
func oneLine(text string) string { return wire.NewError("", text).Text }

// printable takes out what a terminal would obey.
func printable(line string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, line)
}
