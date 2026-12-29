package jsworker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// Requested reports whether the program was started to be a worker. args are its
// arguments, with the program's name first.
func Requested(args []string) bool { return len(args) > 1 && args[1] == wire.Arg }

// Main makes a worker of the program and returns the exit code: 0 when its input has
// ended, wire.ExitOtherRelease when it was asked for another protocol, and 1 when it
// cannot read the input. The program has to exit with it, because only that ends the
// requests which are still running. A worker that takes too much memory exits by itself:
// see watchMemory. version is the release, for Moombox's log.
func Main(version string, args []string) int {
	w := newWorker(os.Stdout)
	// Only messages go there. Whatever else in the program prints something would do
	// it between two of them, or within one.
	os.Stdout = os.Stderr
	debug.SetGCPercent(50) // memory counts more here than time
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				panicked("watching the memory", r)
			}
		}()
		watchMemory(ctx, maxMemory, goMemory, os.Exit)
	}()
	return w.run(version, args, os.Stdin)
}

// maxMemory is how much memory Go may have from the system. Each engine has a limit, but
// what else works on scripts here is Go, the port of ejs above all, and a few kilobytes
// made for it can take gigabytes. Real scripts were seen to take 78 MB at most: BotGuard
// on two pages, a player prepared by the port and one by ejs, and four loaded ones that
// solve, all at once.
const maxMemory = 512 << 20

// watchMemory ends the worker when it finds more than limit taken. It looks every 100 ms.
// For Moombox that is a death like any other: it asks once more, and then in another way.
// It takes a line on stderr that begins as Go's own does for the reason.
func watchMemory(ctx context.Context, limit uint64, taken func() uint64, end func(exitCode int)) {
	look := time.NewTicker(100 * time.Millisecond)
	defer look.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-look.C:
		}
		if now := taken(); now > limit {
			fmt.Fprintf(os.Stderr, "fatal error: the script worker took %d MB of memory, and %d MB is its limit\n", now>>20, limit>>20)
			end(2) // as Go does when there is no memory left
			return
		}
	}
}

// goMemory returns how much memory Go has from the system: what is mapped, less what it
// has given back. The engines' is not in it. To ask stops nothing.
func goMemory() uint64 {
	samples := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	metrics.Read(samples)
	return samples[0].Value.Uint64() - samples[1].Value.Uint64()
}

// worker answers requests. Each begins when it comes, in a goroutine of its own, and
// the locks are only there because a page, and the players, serve one goroutine at a
// time. Whatever else should not run side by side waits in Moombox, where a caller
// that waits can also leave.
type worker struct {
	outMu sync.Mutex // held for each message, so that it goes out whole
	out   io.Writer

	pagesMu  sync.Mutex // for the two below; nobody waits for a page while holding it
	pages    map[int]*sharedPage
	lastPage int

	playersMu sync.Mutex
	players   players
}

func newWorker(out io.Writer) *worker {
	return &worker{out: out, pages: map[int]*sharedPage{}}
}

// run says hello and then answers the requests that come from in.
func (w *worker) run(version string, args []string, in io.Reader) (exitCode int) {
	w.send(wire.Message{Hello: &wire.Hello{Protocol: wire.Protocol, Version: version}})
	if len(args) < 3 || args[2] != wire.Protocol {
		return wire.ExitOtherRelease
	}
	requests := bufio.NewReaderSize(in, 64<<10)
	for {
		m, err := wire.Read(requests)
		if err == io.EOF {
			return 0
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "reading the requests:", err)
			return 1
		}
		go func() {
			defer func() {
				if r := recover(); r != nil {
					panicked(m.Op, r)
				}
			}()
			w.serve(&m)
		}()
	}
}

// send sends a message. When it fails because nobody reads any more, there is nothing
// to do about it: the input ends then, too.
func (w *worker) send(m wire.Message) error {
	w.outMu.Lock()
	defer w.outMu.Unlock()
	return wire.Write(w.out, m)
}

// answer is what a request leads to if it does not fail.
type answer struct {
	body  any    // nil for none
	file  []byte // the attachment, nil for none
	after func() // what is left to do when the answer is out, nil for nothing
}

// serve answers a request. What can wait comes after the answer, so that nobody
// waits for it.
func (w *worker) serve(m *wire.Message) {
	a, err := w.do(m)
	w.reply(m.ID, a, err)
	if a.after != nil {
		a.after()
	}
	switch m.Op {
	case wire.OpOpenPage, wire.OpBotGuard, wire.OpClosePage, wire.OpPrepare, wire.OpLoad:
		// Each of these held a large script. The others are quick and hold none.
		m.Files = nil
		debug.FreeOSMemory()
	}
}

// reply sends the answer to a request: a, or err if that is not nil. There is always
// one. Without it the caller would wait until the request's time is over, and Moombox
// would take the worker for dead.
func (w *worker) reply(id int64, a answer, err error) {
	m := wire.Message{ID: id}
	if err != nil {
		if !errors.As(err, &m.Err) { // does not happen, but silence would be worse
			m.Err = wire.NewError(wire.KindScript, err.Error())
		}
	} else {
		if a.body != nil {
			m.Body, _ = json.Marshal(a.body) // a number, or texts: does not fail
		}
		if a.file != nil {
			m.Files = [][]byte{a.file}
		}
	}
	if w.send(m) == wire.ErrTooLarge {
		w.send(wire.Message{ID: id, Err: errTooLarge})
	}
}

var errTooLarge = wire.NewError(wire.KindScript, "the answer is too large")

// do does what a request asks for. A panic is one more way in which that can fail.
func (w *worker) do(m *wire.Message) (a answer, err error) {
	defer func() {
		if r := recover(); r != nil {
			a, err = answer{}, panicked(m.Op, r)
		}
	}()
	ctx := context.Background() // each step has a limit of its own
	switch m.Op {
	case wire.OpOpenPage:
		if err := fits(m, nil, 0); err != nil {
			return answer{}, err
		}
		p, err := openPage(ctx)
		if err != nil {
			return answer{}, err
		}
		return answer{body: w.keep(p)}, nil

	case wire.OpBotGuard:
		var in wire.BotGuardIn
		if err := fits(m, &in, 2); err != nil {
			return answer{}, err
		}
		in.Ytcfg = m.Files[1]
		text, err := w.onPage(in.Page, wire.MaxFile, func(p *page) (string, error) {
			return p.botGuard(ctx, in, string(m.Files[0]))
		})
		return answer{file: []byte(text)}, err

	case wire.OpToken:
		var in wire.TokenIn
		if err := fits(m, &in, 0); err != nil {
			return answer{}, err
		}
		token, err := w.onPage(in.Page, maxToken, func(p *page) (string, error) {
			return p.token(ctx, in.IntegrityToken, in.Binding)
		})
		return answer{body: token}, err

	case wire.OpClosePage:
		var number int
		if err := fits(m, &number, 0); err != nil {
			return answer{}, err
		}
		if p := w.take(number); p != nil {
			return answer{after: p.closeWhenFree}, nil
		}
		return answer{}, nil

	case wire.OpPrepare:
		var in wire.PrepareIn
		if err := fits(m, &in, 1); err != nil {
			return answer{}, err
		}
		code, err := preparePlayer(ctx, in.By, string(m.Files[0]))
		return answer{file: code}, err

	case wire.OpLoad:
		var in wire.LoadIn
		if err := fits(m, &in, 1); err != nil {
			return answer{}, err
		}
		w.playersMu.Lock()
		defer w.playersMu.Unlock()
		return answer{}, w.players.load(in.Player, m.Files[0])

	case wire.OpSolve:
		var in wire.SolveIn
		if err := fits(m, &in, 0); err != nil {
			return answer{}, err
		}
		w.playersMu.Lock()
		defer w.playersMu.Unlock()
		out, err := w.players.solve(ctx, in)
		return answer{body: out}, err
	}
	return answer{}, wire.NewError(wire.KindRequest, "no such request: "+m.Op)
}

// panicked makes an error of a panic and puts its stack on stderr. The text there
// must not begin with panic: as Go's own does, because Moombox takes that for the
// reason why a worker died.
func panicked(doing string, r any) error {
	err := wire.NewError(wire.KindScript, fmt.Sprint(doing, " panicked: ", r))
	fmt.Fprintf(os.Stderr, "%v\n%s", err, debug.Stack())
	return err
}

// fits reads the body of a request into body, which is nil for a request without one,
// and checks how many attachments there are.
func fits(m *wire.Message, body any, files int) error {
	ok := len(m.Files) == files
	if body == nil {
		ok = ok && m.Body == nil
	} else {
		ok = ok && json.Unmarshal(m.Body, body) == nil
	}
	if !ok {
		return wire.NewError(wire.KindRequest, "the body or the attachments do not fit "+m.Op)
	}
	return nil
}

// sharedPage is a page that several requests can ask for at once. Whoever uses it
// holds the lock.
type sharedPage struct {
	sync.Mutex
	*page
}

// closeWhenFree closes the page as soon as nothing runs on it.
func (p *sharedPage) closeWhenFree() {
	p.Lock()
	defer p.Unlock()
	p.close()
}

// keep adds a page to the open ones and returns its number.
func (w *worker) keep(p *page) int {
	w.pagesMu.Lock()
	defer w.pagesMu.Unlock()
	w.lastPage++
	w.pages[w.lastPage] = &sharedPage{page: p}
	return w.lastPage
}

// take removes a page from the open ones and returns it, or nil if it is not one of
// them.
func (w *worker) take(number int) *sharedPage {
	w.pagesMu.Lock()
	defer w.pagesMu.Unlock()
	p := w.pages[number]
	delete(w.pages, number)
	return p
}

// maxToken is how many characters a token can have. A real one has a few hundred.
const maxToken = 10_000

// onPage has use get a text from a page, which can have up to longest bytes. If that
// fails in any way, the page is closed and no longer kept, because its caller will not
// come back for it. It only stays when the request made no sense and nothing was tried.
func (w *worker) onPage(number, longest int, use func(*page) (string, error)) (string, error) {
	w.pagesMu.Lock()
	p := w.pages[number]
	w.pagesMu.Unlock()
	if p == nil {
		return "", wire.NewError(wire.KindNotLoaded, "the page is not open")
	}
	p.Lock()
	defer p.Unlock()
	stays := false // also when use panics
	defer func() {
		if !stays {
			p.close()
			w.take(number)
		}
	}()
	text, err := use(p.page)
	if len(text) > longest {
		return "", errTooLarge
	}
	var failed *wire.Error
	stays = err == nil || errors.As(err, &failed) && failed.Kind == wire.KindRequest
	return text, err
}
