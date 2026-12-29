// Command session-report drives a built Moombox through one ordinary signed-out session
// and prints what it costs: the memory of the program and of its helper, and the times
// from a cold start. It compares them with the targets for a release.
//
//	go run ./tools/session-report -live <ID> -video <ID> [flags] <program>
//
// The program gets a folder of its own. It is left alone for a while, records the
// round-the-clock stream -live, makes three tokens and downloads -video. That sends a
// handful of requests to YouTube. Without -live and -video only the times of a player are
// measured, which needs no network.
//
// The output holds no token, no address of any media and nothing of the program's log.
// The exit code is 1 if a target is missed or something went wrong.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/vampiricwulf/Moombox/internal/childproc"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run is the whole tool. The report goes to out, everything else to errs.
func run(ctx context.Context, args []string, out, errs io.Writer) (exitCode int) {
	flags := flag.NewFlagSet("session-report", flag.ContinueOnError)
	flags.SetOutput(errs)
	live := flags.String("live", "", "the `ID` of a YouTube stream that is live now, best one that always is")
	video := flags.String("video", "", "the `ID` of a YouTube video")
	folder := flags.String("dir", "", "a new or empty `folder` for all that the program writes (default: a new one for temporary files)")
	keep := flags.Bool("keep", false, "do not delete that folder in the end; the log in it says more")
	player := flags.String("player", "internal/cipher/testdata/player_cb017549.js", "a `file` with a player as YouTube sends it")
	flags.Usage = func() {
		fmt.Fprintln(errs, "usage: session-report [-live <ID> -video <ID>] [flags] <program>")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	if flags.NArg() != 1 || (*live == "") != (*video == "") {
		flags.Usage()
		return 2
	}

	r := &report{}
	s, err := newStage(flags.Arg(0), *folder)
	if err != nil {
		fmt.Fprintln(errs, "session-report:", err)
		return 1
	}
	r.size = s.size
	say := func(what string) { fmt.Fprintln(errs, time.Now().Format(time.TimeOnly), what) }
	say("a player from a cold start")
	r.timePlayers(ctx, s, *player)
	if *live != "" && ctx.Err() == nil {
		if err := r.session(ctx, s, *live, *video, say); err != nil && ctx.Err() == nil {
			r.wrong = append(r.wrong, err.Error())
		}
	}
	if *keep {
		s.log.Close()
		say("kept " + s.folder)
	} else if err := s.leave(); err != nil {
		r.wrong = append(r.wrong, "the folder is still there: "+err.Error())
	}
	if ctx.Err() != nil {
		say("interrupted")
		for _, wrong := range r.wrong {
			say(wrong)
		}
		return 1
	}
	if !r.print(out) {
		return 1
	}
	return 0
}

// stage is where the program runs: a folder that holds everything it uses.
type stage struct {
	folder string
	// program is a copy, because a Moombox looks after what updates leave beside its
	// file, and deletes it.
	program string
	size    int64 // of the program's file
	env     []string
	log     *os.File // what the program prints
}

func newStage(program, folder string) (_ *stage, err error) {
	// Whatever is in the folder will be deleted, so it must not be somebody's.
	if folder == "" {
		folder, err = os.MkdirTemp("", "moombox-session-")
	} else if err = os.MkdirAll(folder, 0o755); err == nil {
		var entries []fs.DirEntry
		if entries, err = os.ReadDir(folder); err == nil && len(entries) > 0 {
			err = fmt.Errorf("%s is not empty", folder)
		}
	}
	if err == nil {
		folder, err = filepath.Abs(folder)
	}
	if err != nil {
		return nil, err
	}
	s := &stage{folder: folder, program: filepath.Join(folder, filepath.Base(program)), env: environment(os.Environ(), folder)}
	for _, sub := range folders {
		err = cmp.Or(err, os.MkdirAll(filepath.Join(folder, sub), 0o755))
	}
	if err == nil {
		s.size, err = copyFile(program, s.program)
	}
	if err == nil {
		s.log, err = os.Create(filepath.Join(folder, "printed.txt"))
	}
	if err != nil {
		s.leave()
		return nil, err
	}
	return s, nil
}

// folders are the variables that name a user's folders, on Windows and on Linux, and
// where in the stage's folder these are.
var folders = map[string]string{
	"HOME": "home", "USERPROFILE": "home", "APPDATA": "roaming", "LOCALAPPDATA": "local",
	"TMPDIR": "temp", "TEMP": "temp", "TMP": "temp",
}

// environment returns the environment of the program: ours, without any variable that
// is Moombox's own, and with every folder inside of the given one.
func environment(ours []string, folder string) []string {
	env := []string{"_MOOMBOX_CHILD=1"} // without the launcher, which would take the lock of the user's Moombox
	for name, sub := range folders {
		env = append(env, name+"="+filepath.Join(folder, sub))
	}
	for _, v := range ours {
		name, _, _ := strings.Cut(strings.ToUpper(v), "=") // Windows takes them in any case
		own := strings.HasPrefix(name, "MOOMBOX") || strings.HasPrefix(name, "_MOOMBOX")
		// The XDG ones would be followed instead of HOME.
		if _, ok := folders[name]; !ok && !own && !strings.HasPrefix(name, "XDG_") {
			env = append(env, v)
		}
	}
	return env
}

func copyFile(from, to string) (size int64, err error) {
	in, err := os.Open(from)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return 0, err
	}
	size, err = io.Copy(out, in)
	return size, cmp.Or(err, out.Close())
}

// command returns the program with these arguments. It ends with ctx, and with this
// tool, however that ends.
func (s *stage) command(ctx context.Context, args ...string) *childproc.Cmd {
	cmd := childproc.CommandContext(ctx, s.program, args...)
	cmd.Dir, cmd.Env, cmd.Stderr = s.folder, s.env, s.log
	hide(cmd.Cmd)
	return cmd
}

// leave deletes the folder. On Windows somebody can still hold a file for a moment after
// its program has ended, a virus scanner for one.
func (s *stage) leave() (err error) {
	s.log.Close()
	for range 100 {
		if err = os.RemoveAll(s.folder); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

// report is what has been found out.
type report struct {
	size         int64           // of the program's file
	fresh, known []time.Duration // from a cold start, with a player that is new and with one that is not
	noPlayer     string          // why there are none of these

	phases []phase // of the session
	whole  bool    // whether all of it went well
	tokens []time.Duration
	helped bool // whether a helper was running when the first token was asked for

	wrong []string // what went wrong
}

// phase is a part of the session.
type phase struct {
	name   string
	took   time.Duration
	status string // of its download
	figures
}

// isIdle reports whether nothing is asked of the program, and nothing has been for a
// while. The names of these phases begin with it.
func (p *phase) isIdle() bool { return strings.HasPrefix(p.name, "idle") }

// timePlayers measures how long a script worker takes to answer one n, from the start of
// its process. For a new player it has to prepare it first.
func (r *report) timePlayers(ctx context.Context, s *stage, file string) {
	js, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		r.noPlayer = "there is no player " + file
		return
	}
	var code, given []byte // the compiled player, and nil as long as it is new
	for _, times := range []*[]time.Duration{&r.fresh, &r.known} {
		for i := 0; i < 5 && err == nil; i++ {
			var took time.Duration
			took, code, err = s.coldStart(ctx, js, given)
			*times = append(*times, took)
		}
		given = code
	}
	if err != nil {
		r.fresh, r.known, r.noPlayer = nil, nil, err.Error()
		if err != errNoWorker && ctx.Err() == nil {
			r.wrong = append(r.wrong, "a player from a cold start: "+err.Error())
		}
	}
}

// errNoWorker is no fault: the program is from before the script worker.
var errNoWorker = errors.New("the program has no script worker")

// coldStart starts a script worker and has it answer one n. code is the compiled player.
// Without it the worker has to make it from js. It is returned.
func (s *stage) coldStart(ctx context.Context, js, code []byte) (took time.Duration, _ []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute) // longer than the worker's own limits
	defer cancel()
	cmd := s.command(ctx, wire.Arg, wire.Protocol)
	in, err := cmd.StdinPipe()
	if err != nil {
		return 0, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, nil, err
	}
	begin := time.Now()
	if err := cmd.Start(); err != nil {
		return 0, nil, err
	}
	code, err = solve(in, bufio.NewReader(out), js, code)
	took = time.Since(begin)
	in.Close() // that ends the worker
	time.AfterFunc(5*time.Second, cancel)
	if ended := cmd.Wait(); err == nil && ended != nil {
		err = fmt.Errorf("the script worker ended with: %w", ended)
	}
	return took, code, err
}

// solve speaks with a script worker until it has answered one n.
func solve(in io.Writer, out *bufio.Reader, js, code []byte) ([]byte, error) {
	hello, err := wire.Read(out)
	if err != nil || hello.Hello == nil {
		return nil, errNoWorker
	}
	if theirs := hello.Hello.Protocol; theirs != wire.Protocol {
		return nil, fmt.Errorf("the script worker speaks protocol %.10q, this tool %q", theirs, wire.Protocol)
	}
	id := int64(0)
	ask := func(op string, body any, files ...[]byte) (wire.Message, error) {
		text, err := json.Marshal(body)
		if err != nil {
			return wire.Message{}, err
		}
		id++
		if err := wire.Write(in, wire.Message{ID: id, Op: op, Body: text, Files: files}); err != nil {
			return wire.Message{}, err
		}
		answer, err := wire.Read(out)
		if err == nil && answer.Err != nil {
			err = fmt.Errorf("the script worker refuses %s (%s)", op, answer.Err.Kind)
		}
		return answer, err
	}
	const player, n = "player", "ZdZIqFPQK-Ty8wId"
	if code == nil {
		answer, err := ask(wire.OpPrepare, wire.PrepareIn{By: wire.ByPort}, js)
		if err != nil {
			return nil, err
		}
		if len(answer.Files) != 1 {
			return nil, errors.New("the script worker gives no compiled player")
		}
		code = answer.Files[0]
	}
	if _, err := ask(wire.OpLoad, wire.LoadIn{Player: player}, code); err != nil {
		return nil, err
	}
	answer, err := ask(wire.OpSolve, wire.SolveIn{Player: player, Ns: []string{n}})
	if err != nil {
		return nil, err
	}
	var solved wire.SolveOut
	if err := json.Unmarshal(answer.Body, &solved); err != nil || solved.Ns[n] == "" {
		return nil, errors.New("the script worker gives no answer to an n")
	}
	return code, nil
}

// lengths says how long the parts of a session take. The figures behind the targets come
// from sessions like this.
var lengths = sessionLengths{
	idle:   25 * time.Second,
	live:   40 * time.Second,
	pause:  20 * time.Second,
	video:  45 * time.Second,
	helper: 40 * time.Second,
	others: 5 * time.Second,
}

type sessionLengths struct {
	idle, live, pause, video time.Duration
	helper                   time.Duration // for the helper to end by itself; a script worker takes 30 s
	others                   time.Duration // for whatever the program has started to end after it
}

// errNeedless ends a part of the session that there is no reason for.
var errNeedless = errors.New("needless")

// session takes the program through a session. What goes wrong with one part of it is
// noted, and the session goes on as long as the program does.
func (r *report) session(ctx context.Context, s *stage, live, video string, say func(string)) error {
	m, err := start(ctx, s)
	if err != nil {
		return err
	}
	r.whole = true
	defer func() {
		if err := m.watcher.stop(); err != nil {
			r.whole = false
			r.wrong = append(r.wrong, "the memory could not be read: "+err.Error())
		}
		r.wrong = append(r.wrong, m.stop()...)
	}()

	var current job // the download of the phase
	rest := func(d time.Duration) func() error { return func() error { return m.wait(d) } }
	for i, p := range []struct {
		name string
		do   func() error
	}{
		{"start", m.ready},
		{"idle", rest(lengths.idle)},
		{"live recording", func() error {
			err := m.download(&current, live, lengths.live, "Downloading")
			// Whatever has become of it, it must not go on in the next phase.
			return cmp.Or(err, m.ask("POST", "/api/jobs/"+url.PathEscape(current.ID)+"/cancel", nil, nil))
		}},
		// The first token has to be from a cold start.
		{"until the helper ends", func() (err error) {
			if !m.watcher.helped() {
				return errNeedless
			}
			for end := time.Now().Add(lengths.helper); err == nil && m.watcher.helped() && time.Now().Before(end); {
				err = m.wait(50 * time.Millisecond)
			}
			return err
		}},
		{"idle after a recording", rest(lengths.pause)},
		{"three tokens", func() error {
			r.helped = m.watcher.helped()
			for i := range 3 {
				// Each is for a video that nobody asked for before: the program keeps the
				// tokens that it has made, also those for the recording.
				took, err := m.token(fmt.Sprintf("session-re%d", i))
				if err != nil {
					return err
				}
				r.tokens = append(r.tokens, took)
			}
			return nil
		}},
		{"after the tokens", rest(lengths.pause)},
		{"video", func() error { return m.download(&current, video, lengths.video, "Finished") }},
	} {
		say(p.name)
		current.Status = ""
		begin := time.Now()
		err := p.do()
		if err == errNeedless {
			continue
		}
		took := time.Since(begin)
		if samples := m.watcher.take(); len(samples) > 0 {
			r.phases = append(r.phases, phase{p.name, took, current.Status, summarize(samples)})
		}
		if err == nil {
			continue
		}
		r.whole = false
		// When the program has ended, its connections fail a little earlier.
		if ended := m.wait(time.Second); ended != nil {
			return ended
		}
		r.wrong = append(r.wrong, p.name+": "+err.Error())
		if i == 0 {
			break // nobody would answer
		}
	}
	return nil
}

// moombox is a Moombox that runs.
type moombox struct {
	address string
	begin   time.Time
	ctx     context.Context // ends with the program; its cause says why
	end     context.CancelCauseFunc
	ended   chan struct{} // closed when the process has ended
	family  *family
	watcher *watcher
}

// settings keep the program to what a session is about: no chat, no browser for cookies
// and no question for a new release. The PC may go to sleep as it likes.
const settings = `[network]
port = %d

[logs]
log_level = "DEBUG"

[downloader]
max_video_resolution = 360
download_chat = false
keep_awake = false

[cookies]
auto_enabled = false
acquisition = "profile"

[updates]
auto_check_updates = false
`

// start starts the program. The caller has to stop it.
func start(ctx context.Context, s *stage) (*moombox, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	config := filepath.Join(s.folder, "config.toml")
	if err := os.WriteFile(config, fmt.Appendf(nil, settings, port), 0o600); err != nil {
		return nil, err
	}

	m := &moombox{address: fmt.Sprintf("http://127.0.0.1:%d", port), begin: time.Now(), ended: make(chan struct{})}
	m.ctx, m.end = context.WithCancelCause(ctx)
	cmd := s.command(m.ctx, "-config", config, "-no-tui")
	cmd.Stdout = s.log
	started := make(chan error, 1)
	go func() { // one goroutine from the start to the end, as childproc wants it
		defer func() {
			if r := recover(); r != nil {
				err := fmt.Errorf("panic: %v", r)
				m.end(err)
				select {
				case started <- err:
				default:
				}
			}
			close(m.ended)
		}()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		started <- nil
		cmd.Wait()
		m.end(fmt.Errorf("the program has ended by itself (%v)", cmd.ProcessState))
	}()
	if err := <-started; err != nil {
		m.end(err)
		return nil, err
	}
	m.family, err = newFamily(cmd.Process)
	if err != nil {
		m.end(err)
		<-m.ended
		return nil, err
	}
	m.watcher = watch(m.family, cmd.Process.Pid)
	return m, nil
}

// stop ends the program and returns what is wrong with its end. Whatever it has started
// has to end with it. The watcher must have stopped.
func (m *moombox) stop() (wrong []string) {
	m.end(errors.New("the session is over"))
	<-m.ended
	defer m.family.close()
	left := m.family.outlast(lengths.others)
	if left == "" {
		return nil
	}
	wrong = append(wrong, "still running after the program had ended: "+left)
	err := m.family.end()
	if left := m.family.outlast(lengths.others); left != "" {
		wrong = append(wrong, fmt.Sprintf("could not be ended: %s (%v)", left, err))
	}
	return wrong
}

// outlast returns the names of those who are still running after some time.
func (f *family) outlast(d time.Duration) string {
	for end := time.Now().Add(d); ; time.Sleep(50 * time.Millisecond) {
		members, err := f.members()
		if len(members) == 0 && err == nil {
			return ""
		}
		if time.Now().After(end) {
			var names []string
			for _, m := range members {
				names = append(names, m.name)
			}
			if err != nil {
				names = append(names, err.Error())
			}
			return strings.Join(names, ", ")
		}
	}
}

// wait waits, unless the program ends or somebody interrupts.
func (m *moombox) wait(d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-m.ctx.Done():
		return context.Cause(m.ctx)
	}
}

// ready waits until the program answers.
func (m *moombox) ready() error {
	for {
		var status struct{ Uptime float64 }
		err := m.ask("GET", "/api/status", nil, &status)
		since := time.Since(m.begin)
		if err == nil && status.Uptime > since.Seconds() {
			return errors.New("another program is at the port that was free")
		}
		if err == nil || since > time.Minute {
			return err
		}
		if err := m.wait(100 * time.Millisecond); err != nil {
			return err
		}
	}
}

// ask sends a request to the program and decodes the answer into answer, if that is not
// nil. What the program says about an error is not in ours, because it can quote an
// address.
func (m *moombox) ask(method, path string, body, answer any) error {
	ctx, cancel := context.WithTimeout(m.ctx, 100*time.Second)
	defer cancel()
	var text []byte
	if body != nil {
		var err error
		if text, err = json.Marshal(body); err != nil {
			return err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, m.address+path, bytes.NewReader(text))
	if err != nil {
		return err
	}
	request.Header.Set("Origin", m.address) // it refuses what could come from a website
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		return fmt.Errorf("%s %s: HTTP status %d", method, path, response.StatusCode)
	}
	if answer == nil {
		return nil
	}
	return json.NewDecoder(response.Body).Decode(answer)
}

// job is what the program calls a download.
type job struct{ ID, Status string }

// download has the program download a video. It is an error if the job does not have the
// wanted status some time after that.
func (m *moombox) download(j *job, video string, d time.Duration, want string) error {
	if err := m.ask("POST", "/api/jobs", map[string]string{"url": "https://www.youtube.com/watch?v=" + video}, j); err != nil {
		return err
	}
	if err := m.wait(d); err != nil {
		return err
	}
	if err := m.ask("GET", "/api/jobs/"+url.PathEscape(j.ID), nil, j); err != nil {
		return err
	}
	if j.Status != want {
		return fmt.Errorf("the status is %s, not %s", j.Status, want)
	}
	return nil
}

// token has the program make a token and returns how long that took.
func (m *moombox) token(binding string) (took time.Duration, err error) {
	var answer struct{ PoToken string }
	begin := time.Now()
	err = m.ask("POST", "/get_pot", map[string]string{"content_binding": binding}, &answer)
	if err == nil && answer.PoToken == "" {
		err = errors.New("the answer has no token")
	}
	return time.Since(begin), err
}

// member is a process of a family at one moment.
type member struct {
	id     int
	name   string
	memory int64
}

const samplesPerSecond = 20

// sample is what the program, its helpers and FFmpeg have at one moment, in bytes.
type sample struct {
	main, helper, ffmpeg int64
	helpers              int // how many there are
}

// newSample sorts the members of a family. The helper is Node or the script worker: every
// process that is not FFmpeg.
func newSample(program int, members []member) (s sample) {
	for _, m := range members {
		switch name := strings.ToLower(m.name); {
		case m.id == program:
			s.main = m.memory
		case strings.HasPrefix(name, "ffmpeg"), strings.HasPrefix(name, "ffprobe"):
			s.ffmpeg += m.memory
		default:
			s.helper += m.memory
			s.helpers++
		}
	}
	return s
}

// watcher takes samples of a family.
type watcher struct {
	mu      sync.Mutex
	samples []sample // since the last take
	last    sample

	quit, done chan struct{}
	failed     error // to be read when done is closed
}

func watch(f *family, program int) *watcher {
	w := &watcher{quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer func() {
			if r := recover(); r != nil {
				w.failed = fmt.Errorf("panic: %v", r)
			}
		}()
		tick := time.NewTicker(time.Second / samplesPerSecond)
		defer tick.Stop()
		var failed error
		for missed := 0; missed < samplesPerSecond; { // some fail, because of a process that is just ending
			select {
			case <-w.quit:
				return
			case <-tick.C:
			}
			var members []member
			if members, failed = f.members(); failed != nil {
				missed++
				continue
			}
			missed = 0
			if s := newSample(program, members); s.main > 0 { // or the program is starting or ending itself
				w.mu.Lock()
				w.samples, w.last = append(w.samples, s), s
				w.mu.Unlock()
			}
		}
		w.failed = failed
	}()
	return w
}

// stop returns why there are no more samples, if there is a reason.
func (w *watcher) stop() error {
	close(w.quit)
	<-w.done
	return w.failed
}

// take returns the samples since the last call.
func (w *watcher) take() []sample {
	w.mu.Lock()
	defer w.mu.Unlock()
	samples := w.samples
	w.samples = nil
	return samples
}

// helped reports whether a helper is running.
func (w *watcher) helped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last.helpers > 0
}

// figures says what the samples of a phase come to. both is the program and its helper
// at the same moment.
type figures struct{ main, helper, both, ffmpeg spread }

type spread struct{ median, highest int64 }

func summarize(samples []sample) figures {
	of := func(value func(sample) int64) spread {
		var values []int64
		for _, s := range samples {
			values = append(values, value(s))
		}
		return spread{median(values), slices.Max(values)}
	}
	return figures{
		main:   of(func(s sample) int64 { return s.main }),
		helper: of(func(s sample) int64 { return s.helper }),
		both:   of(func(s sample) int64 { return s.main + s.helper }),
		ffmpeg: of(func(s sample) int64 { return s.ffmpeg }),
	}
}

func median[T int64 | time.Duration](values []T) T {
	sorted := slices.Sorted(slices.Values(values))
	middle := len(sorted) / 2
	if len(sorted)%2 == 0 {
		return (sorted[middle-1] + sorted[middle]) / 2
	}
	return sorted[middle]
}

// unit is how a figure is printed.
type unit struct {
	name   string
	one    int64 // in bytes or nanoseconds
	digits int
}

// The targets were made from figures that counted memory in units of 2^20 bytes and the
// file in millions, both as MB.
var (
	memoryMB = unit{"MB", 1 << 20, 1}
	fileMB   = unit{"MB", 1e6, 1}
	seconds  = unit{"s", int64(time.Second), 2}
)

func (u unit) text(value int64, digits int) string {
	return strconv.FormatFloat(float64(value)/float64(u.one), 'f', digits, 64)
}

// target is something that a release has to keep to, and what was measured.
type target struct {
	name         string
	unit         unit
	value, limit int64
	missing      string // why there is no value
	spoiled      string // why the value does not count
}

type verdict string

const (
	pass        verdict = "PASS"
	fail        verdict = "FAIL"
	notMeasured verdict = "not measured"
)

func (t target) verdict() verdict {
	switch {
	case t.missing != "":
		return notMeasured
	case t.spoiled != "" || t.value > t.limit:
		return fail
	}
	return pass
}

// targets compares what was measured with what is wanted.
func (r *report) targets() []target {
	idle := target{name: "Idle, Moombox with its helper", unit: memoryMB, limit: 35 << 20}
	peak := target{name: "Peak, Moombox with its helper, without FFmpeg", unit: memoryMB, limit: 130 << 20}
	token := target{name: "Cold token", unit: seconds, limit: int64(1500 * time.Millisecond)}
	known := target{name: "Known player, from a cold start", unit: seconds, limit: int64(150 * time.Millisecond)}
	for _, p := range r.phases {
		if p.isIdle() { // it has to be low before a recording and after it
			idle.value = max(idle.value, p.both.median)
		}
		peak.value = max(peak.value, p.both.highest)
	}
	none := "there was no session"
	if len(r.phases) > 0 {
		none = "the session was not whole"
	}
	if !r.whole {
		idle.missing, peak.missing = none, none
	}
	if len(r.tokens) > 0 {
		token.value = int64(r.tokens[0])
	} else {
		token.missing = none
	}
	if r.helped {
		token.spoiled = "a helper was running before, so this was no cold start"
	}
	if len(r.known) == 0 {
		known.missing = r.noPlayer
	} else {
		known.value = int64(median(r.known))
	}
	targets := []target{idle, peak, token, known}
	if runtime.GOOS == "windows" {
		targets = append(targets, target{name: "The program file on Windows", unit: fileMB, value: r.size, limit: 52e6})
	}
	return targets
}

// print writes the report and reports whether everything is as it should be.
func (r *report) print(out io.Writer) (ok bool) {
	if len(r.phases) > 0 {
		fmt.Fprintf(out, "Memory in MB (%s): the median and the highest of %d samples a second\n\n", memoryKind, samplesPerSecond)
		fmt.Fprintf(out, "%-24s%8s%16s%16s%16s%16s\n", "", "seconds", "Moombox", "helper", "both", "FFmpeg")
		for _, p := range r.phases {
			fmt.Fprintf(out, "%-24s%8.1f", p.name, p.took.Seconds())
			for _, s := range []spread{p.main, p.helper, p.both, p.ffmpeg} {
				fmt.Fprintf(out, "%8s%8s", memoryMB.text(s.median, 1), memoryMB.text(s.highest, 1))
			}
			fmt.Fprintln(out, strings.TrimRight("  "+p.status, " "))
		}
		fmt.Fprintln(out)
	}

	if len(r.tokens) > 0 {
		var times []string
		for _, d := range r.tokens {
			times = append(times, seconds.text(int64(d), 2))
		}
		fmt.Fprintf(out, "%-34s%s s\n", "Three tokens, one after another", strings.Join(times, ", "))
	}
	for _, player := range []struct {
		name  string
		times []time.Duration
	}{
		{"A new player, from a cold start", r.fresh},
		{"A known player, from a cold start", r.known},
	} {
		if len(player.times) > 0 {
			fmt.Fprintf(out, "%-34s%s s (the median of %d, from %s to %s)\n", player.name, seconds.text(int64(median(player.times)), 2),
				len(player.times), seconds.text(int64(slices.Min(player.times)), 2), seconds.text(int64(slices.Max(player.times)), 2))
		}
	}
	if len(r.tokens)+len(r.known) > 0 {
		fmt.Fprintln(out)
	}

	fmt.Fprintf(out, "%-46s%10s%10s\n\n", "Target", "value", "limit")
	ok = true
	for _, t := range r.targets() {
		value, why := "-", cmp.Or(t.missing, t.spoiled)
		if t.missing == "" {
			value = t.unit.text(t.value, t.unit.digits) + " " + t.unit.name
		}
		line := fmt.Sprintf("%-46s%10s%10s  %s", t.name, value, t.unit.text(t.limit, -1)+" "+t.unit.name, t.verdict())
		if why != "" {
			line += ": " + why
		}
		fmt.Fprintln(out, line)
		ok = ok && t.verdict() != fail
	}

	if len(r.wrong) > 0 {
		fmt.Fprint(out, "\nWent wrong\n\n")
		for _, wrong := range r.wrong {
			fmt.Fprintln(out, wrong)
		}
	}
	return ok && len(r.wrong) == 0
}
