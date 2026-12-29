package jsworker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsengine"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// client is Moombox's side of a worker that runs in this process. The messages go
// through memory. One goroutine may use it.
type client struct {
	t      *testing.T
	worker *worker
	out    io.Writer // where the worker's messages go
	in     io.WriteCloser
	exit   chan int // gets the worker's exit code

	mu      sync.Mutex // guards the rest
	last    int64
	waiting map[int64]chan wire.Message
}

// newClient starts a worker. When the test ends, the worker does, and nothing of it
// is left.
func newClient(t *testing.T) *client {
	t.Helper()
	goroutines := runtime.NumGoroutine()
	requests, in := io.Pipe()
	fromWorker, out := io.Pipe()
	c := &client{
		t: t, worker: newWorker(out), out: out, in: in,
		exit: make(chan int, 1), waiting: map[int64]chan wire.Message{},
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		c.exit <- c.worker.run("9.9.9", []string{"moombox", wire.Arg, wire.Protocol}, requests)
	}()
	hello := make(chan wire.Message, 1)
	c.waiting[0] = hello // it has no number
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		c.receive(bufio.NewReader(fromWorker))
		fromWorker.Close()
	}()
	t.Cleanup(func() {
		in.Close()
		if code := <-c.exit; code != 0 {
			t.Errorf("the worker exits with %d, want 0", code)
		}
		c.mu.Lock()
		missing := slices.Collect(maps.Values(c.waiting))
		c.mu.Unlock()
		for _, answer := range missing {
			wait(answer)
		}
		for _, p := range c.worker.pages {
			p.Lock()
			p.close()
			p.Unlock()
		}
		for _, p := range c.worker.players.loaded {
			p.engine.Close()
		}
		out.Close()
		// What a request does after its answer must not reach into the next test.
		for end := time.Now().Add(time.Minute); runtime.NumGoroutine() > goroutines; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d goroutines of the worker are left", runtime.NumGoroutine()-goroutines)
			}
		}
	})
	want := wire.Message{Hello: &wire.Hello{Protocol: wire.Protocol, Version: "9.9.9"}}
	if first, ok := wait(hello); !ok || !reflect.DeepEqual(first, want) {
		t.Fatalf("the first message is %+v, want Hello", first)
	}
	return c
}

// receive hands each answer to whoever waits for it. When no more come, those who
// still wait find their channel closed.
func (c *client) receive(messages *bufio.Reader) {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for id, answer := range c.waiting {
			close(answer)
			delete(c.waiting, id)
		}
	}()
	for {
		m, err := wire.Read(messages)
		if err == io.EOF {
			return
		}
		if err != nil {
			c.t.Errorf("reading the worker's messages: %v", err)
			return
		}
		c.mu.Lock()
		answer := c.waiting[m.ID]
		delete(c.waiting, m.ID)
		c.mu.Unlock()
		if answer == nil {
			c.t.Errorf("an answer to request %d, which waits for none: %s", m.ID, show(m))
			continue
		}
		answer <- m
	}
}

// send sends a request. The answer comes on the channel.
func (c *client) send(op string, body any, files ...[]byte) <-chan wire.Message {
	c.t.Helper()
	m := wire.Message{Op: op, Files: files}
	if body != nil {
		text, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		m.Body = text
	}
	answer := make(chan wire.Message, 1)
	c.mu.Lock()
	c.last += 7 // which numbers they are is up to Moombox
	m.ID = c.last
	c.waiting[m.ID] = answer
	c.mu.Unlock()
	if err := wire.Write(c.in, m); err != nil {
		c.mu.Lock()
		delete(c.waiting, m.ID)
		c.mu.Unlock()
		c.t.Fatalf("sending %s: %v", op, err)
	}
	return answer
}

// wait returns an answer, or false if none comes. The longest limit of a request in
// these tests is 20 s.
func wait(answer <-chan wire.Message) (m wire.Message, ok bool) {
	select {
	case m, ok = <-answer:
	case <-time.After(30 * time.Second):
	}
	return m, ok
}

// ask sends a request that must not fail and returns the answer.
func (c *client) ask(op string, body any, files ...[]byte) wire.Message {
	c.t.Helper()
	return c.mustWork(op, c.send(op, body, files...))
}

func (c *client) mustWork(what string, answer <-chan wire.Message) wire.Message {
	c.t.Helper()
	m, ok := wait(answer)
	if !ok {
		c.t.Fatalf("%s gives no answer", what)
	}
	if m.Err != nil {
		c.t.Fatalf("%s gives an error of kind %s: %v", what, m.Err.Kind, m.Err)
	}
	return m
}

func (c *client) mustFail(what string, answer <-chan wire.Message, kind string) {
	c.t.Helper()
	m, ok := wait(answer)
	if !ok {
		c.t.Fatalf("%s gives no answer", what)
	}
	if m.Err == nil || m.Err.Kind != kind || m.Body != nil || m.Files != nil {
		c.t.Errorf("%s gives %s, want an error of kind %s and nothing else", what, show(m), kind)
	}
}

// show describes an answer for a test that did not want it.
func show(m wire.Message) string {
	return fmt.Sprintf("the body %.80q, %d attachments and the error %v", m.Body, len(m.Files), m.Err)
}

// bodyOf returns what is in an answer.
func bodyOf[T any](t *testing.T, m wire.Message) (body T) {
	t.Helper()
	if err := json.Unmarshal(m.Body, &body); err != nil {
		t.Fatalf("the answer has the body %.200q: %v", m.Body, err)
	}
	return body
}

func (c *client) openPage() (page int) {
	c.t.Helper()
	if raceEnabled {
		c.t.Skip("the page is too slow under the race detector")
	}
	return bodyOf[int](c.t, c.ask(wire.OpOpenPage, nil))
}

// botGuard runs script on a page in the place of Google's.
func (c *client) botGuard(page int, script string) <-chan wire.Message {
	c.t.Helper()
	in := wire.BotGuardIn{Page: page, GlobalName: "standin", Ytcfg: json.RawMessage("{}")}
	return c.send(wire.OpBotGuard, in, []byte(script), in.Ytcfg)
}

func (c *client) token(page int, binding string) <-chan wire.Message {
	c.t.Helper()
	return c.send(wire.OpToken, wire.TokenIn{Page: page, IntegrityToken: "AAAA", Binding: binding})
}

// load loads a player whose prepared text is given.
func (c *client) load(player, prepared string) {
	c.t.Helper()
	c.ask(wire.OpLoad, wire.LoadIn{Player: player}, compiled(c.t, prepared))
}

func (c *client) solve(player string, ns ...string) <-chan wire.Message {
	c.t.Helper()
	return c.send(wire.OpSolve, wire.SolveIn{Player: player, Ns: ns})
}

// Scripts in the place of Google's.
var (
	echo  = makingTokens("return function(b){return b}") // its token is the binding
	stuck = answering("setInterval(function(){},100)")   // until its 10 s are over
)

func TestAWorkerMakesTokens(t *testing.T) {
	c := newClient(t)
	page, other := c.openPage(), c.openPage()
	if page != 1 || other != 2 {
		t.Errorf("the pages have the numbers %d and %d, want 1 and 2", page, other)
	}

	// As a part of the body this ytcfg would be too much for a line.
	in := wire.BotGuardIn{
		Page: page, Program: "P", GlobalName: "standin", Binding: json.RawMessage(`{"e":"x"}`),
		Ytcfg: json.RawMessage(`{"text":"` + strings.Repeat("<", wire.MaxLine) + `"}`),
	}
	script := answering(`args[2].push(function(){return function(b){return b}});
		done(JSON.stringify([program, args[0], window.yt.config_.text.length]))`)
	answer := c.ask(wire.OpBotGuard, in, []byte(script), in.Ytcfg)
	if want := `["P",{"e":"x"},1048576]`; answer.Body != nil || len(answer.Files) != 1 || string(answer.Files[0]) != want {
		t.Errorf("BotGuard's answer is %s, want the attachment %s", show(answer), want)
	}
	for _, binding := range []string{"vid", "another ü"} {
		token := bodyOf[string](t, c.mustWork("a token", c.token(page, binding)))
		wantBytes(t, "the binding "+binding, token, nil, binding)
	}
	c.mustFail("a token on the page where BotGuard has not run", c.token(other, "vid"), wire.KindRequest)
	c.mustWork("BotGuard there after that", c.botGuard(other, echo)) // nothing was tried before

	if answer := c.ask(wire.OpClosePage, page); answer.Body != nil || answer.Files != nil {
		t.Errorf("closing the page gives %s, want nothing", show(answer))
	}
	c.mustFail("a token on the closed page", c.token(page, "vid"), wire.KindNotLoaded)
	c.ask(wire.OpClosePage, page) // is no error
	c.ask(wire.OpClosePage, 99)
	if third := c.openPage(); third != 3 {
		t.Errorf("the page after that has the number %d, want 3", third)
	}
}

func TestAWorkerSolves(t *testing.T) {
	c := newClient(t)
	for _, by := range []string{wire.ByPort, wire.ByEjs} {
		player := c.ask(wire.OpPrepare, wire.PrepareIn{By: by}, []byte(synthPlayer))
		if player.Body != nil || len(player.Files) != 1 {
			t.Fatalf("%s gives %s, want one attachment", by, show(player))
		}
		if answer := c.ask(wire.OpLoad, wire.LoadIn{Player: by}, player.Files[0]); answer.Body != nil || answer.Files != nil {
			t.Errorf("loading gives %s, want nothing", show(answer))
		}
		in := wire.SolveIn{Player: by, Sigs: []string{"abcd"}, Ns: []string{"abcdef", "<&>\u2028"}}
		want := wire.SolveOut{
			Sigs: map[string]string{"abcd": "dbca"},
			Ns:   map[string]string{"abcdef": "fedcba_n", "<&>\u2028": "\u2028>&<_n"},
		}
		if got := bodyOf[wire.SolveOut](t, c.ask(wire.OpSolve, in)); !reflect.DeepEqual(got, want) {
			t.Errorf("prepared by %s the player gives %q, want %q", by, got, want)
		}
	}
	c.mustFail("solving with a player that nobody loaded", c.solve("another", "abcdef"), wire.KindNotLoaded)
}

func TestARequestThatDoesNotFit(t *testing.T) {
	file := []byte("1")
	c := newClient(t)
	for _, r := range []struct {
		op    string
		body  any
		files [][]byte
	}{
		{"", nil, nil},
		{"page.reload", 1, nil},
		{wire.OpOpenPage, 1, nil},
		{wire.OpOpenPage, nil, [][]byte{file}},
		{wire.OpBotGuard, nil, [][]byte{file, file}},
		{wire.OpBotGuard, wire.BotGuardIn{Page: 1}, nil},
		{wire.OpBotGuard, wire.BotGuardIn{Page: 1}, [][]byte{file}}, // without its ytcfg
		{wire.OpToken, "text", nil},
		{wire.OpToken, wire.TokenIn{Page: 1}, [][]byte{file}},
		{wire.OpClosePage, nil, nil},
		{wire.OpClosePage, "text", nil},
		{wire.OpClosePage, 1, [][]byte{file}},
		{wire.OpPrepare, nil, [][]byte{file}},
		{wire.OpPrepare, wire.PrepareIn{By: wire.ByPort}, nil},
		{wire.OpPrepare, wire.PrepareIn{By: "nobody"}, [][]byte{file}},
		{wire.OpLoad, nil, [][]byte{file}},
		{wire.OpLoad, wire.LoadIn{Player: "a"}, nil},
		{wire.OpLoad, wire.LoadIn{Player: "a"}, [][]byte{file, file}},
		{wire.OpSolve, nil, nil},
		{wire.OpSolve, map[string]string{"Ns": "text"}, nil},
		{wire.OpSolve, wire.SolveIn{Player: "a"}, [][]byte{file}},
	} {
		c.mustFail(fmt.Sprintf("%q with the body %v and %d attachments", r.op, r.body, len(r.files)), c.send(r.op, r.body, r.files...), wire.KindRequest)
	}
}

// The time of a synctest bubble goes on only when nothing in it runs. So what does
// not have to wait takes none.
func TestAPageThatIsStuckHoldsUpNoOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newClient(t)
		page, other := c.openPage(), c.openPage()
		c.mustWork("BotGuard", c.botGuard(other, echo))
		waiting := c.botGuard(page, stuck)
		synctest.Wait() // until it does
		start := time.Now()
		c.mustWork("a token on another page", c.token(other, "vid"))
		c.load("player", "_result.n = (challenge) => challenge + '_n'")
		c.mustWork("solving", c.solve("player", "1"))
		if took := time.Since(start); took != 0 {
			t.Errorf("the other requests took %v, want no time", took)
		}
		c.mustFail("BotGuard on the page that is stuck", waiting, wire.KindTime)
		if took := time.Since(start); took != 10*time.Second {
			t.Errorf("the page was stuck for %v, want 10 s", took)
		}
	})
}

// On Windows a player that hangs in its script would keep the page's engine from
// running any (see jsengine.New). So this one hangs before it has an engine.
func TestAPlayerThatIsStuckHoldsUpNoOther(t *testing.T) {
	c := newClient(t)
	page := 0
	if !raceEnabled {
		page = c.openPage()
		c.mustWork("BotGuard", c.botGuard(page, echo))
	}
	const script = "_result.n = (challenge) => challenge + '_n'"
	code := compiled(t, script)
	begun, goOn := make(chan struct{}), make(chan struct{})
	create := newEngine
	replaceNewEngine(t, func(memoryLimit int) (*jsengine.Engine, error) {
		close(begun)
		<-goOn
		return create(memoryLimit)
	})
	release := sync.OnceFunc(func() { close(goOn) })
	t.Cleanup(release)

	loading := c.send(wire.OpLoad, wire.LoadIn{Player: "player"}, code)
	<-begun
	solving := c.solve("player", "1") // waits for the load
	c.ask(wire.OpPrepare, wire.PrepareIn{By: wire.ByPort}, []byte(synthPlayer))
	c.mustFail("nonsense", c.send("nonsense", nil), wire.KindRequest)
	if page != 0 {
		c.mustWork("a token", c.token(page, "vid"))
	}
	select {
	case <-loading:
		t.Fatal("the load is over before it could go on")
	case <-solving:
		t.Fatal("a player answers that is not loaded yet")
	default:
	}
	release()
	c.mustWork("loading", loading)
	c.mustWork("solving", solving)
}

// replaceNewEngine has the worker get its engines from create until the test ends.
func replaceNewEngine(t *testing.T, create func(memoryLimit int) (*jsengine.Engine, error)) {
	original := newEngine
	newEngine = create
	t.Cleanup(func() { newEngine = original })
}

// Each token takes a while in which its page does nothing. A page that served two
// requests at once would begin with the next one then.
func TestEightTokensAtOnce(t *testing.T) {
	c := newClient(t)
	page := c.openPage()
	c.mustWork("BotGuard", c.botGuard(page, makingTokens("return function(b){return new Promise(function(done){setTimeout(done,5,b)})}")))
	answers := map[string]<-chan wire.Message{}
	for i := range 8 {
		binding := fmt.Sprint("video ", i)
		answers[binding] = c.token(page, binding)
	}
	for binding, answer := range answers {
		wantBytes(t, binding, bodyOf[string](t, c.mustWork("a token", answer)), nil, binding)
	}
}

// barePage returns a page without jsdom, which would be too slow under the race
// detector. Its tokens are the binding, as text.
func barePage(t *testing.T) *page {
	t.Helper()
	e, err := newEngine(16 << 20)
	if err != nil {
		t.Fatal(err)
	}
	const script = `globalThis[Symbol.for("mb")] = {
		runTimers: () => Infinity,
		token(integrityToken, binding) { this.over = true; this.result = () => binding; },
	}`
	if _, err := eval(within(t, time.Minute), e, script); err != nil {
		t.Fatal(err)
	}
	return &page{engine: e, ran: true}
}

// Pages come and go here while others are in use. All other tests with a page skip
// under the race detector, so this is what it sees of the pages' locks.
func TestManyPagesAtOnce(t *testing.T) {
	c := newClient(t)
	type request struct {
		page    int
		binding string
		answer  <-chan wire.Message
	}
	var tokens []request
	var closings []<-chan wire.Message
	var bare []*page // made before, because on Windows two engines wait for each other
	for range 8 {
		bare = append(bare, barePage(t))
	}
	var pages []int
	for _, p := range bare {
		number := c.worker.keep(p)
		pages = append(pages, number)
		if got := bodyOf[string](t, c.mustWork("a token", c.token(number, "first"))); got != "first" {
			t.Errorf("page %d gives %q, want its token", number, got)
		}
		ask := func(binding string) {
			tokens = append(tokens, request{number, binding, c.token(number, binding)})
		}
		ask("before a")
		ask("before b")
		closings = append(closings, c.send(wire.OpClosePage, number))
		ask("after")
	}
	for _, r := range tokens {
		m, ok := wait(r.answer)
		switch {
		case !ok:
			t.Fatalf("page %d gives no answer", r.page)
		case m.Err != nil && m.Err.Kind == wire.KindNotLoaded: // the page closed first
		case m.Err != nil || bodyOf[string](t, m) != r.binding:
			t.Errorf("page %d gives %s for %q, want its token", r.page, show(m), r.binding)
		}
	}
	for _, closing := range closings {
		c.mustWork("closing", closing)
	}
	for _, number := range pages {
		c.wantClosed(number)
	}
}

func TestEightSolvesAtOnce(t *testing.T) {
	c := newClient(t)
	c.load("player", "_result.n = (challenge) => { const start = Date.now(); while (Date.now() - start < 5); return challenge + '_n'; }")
	answers := map[string]<-chan wire.Message{}
	for i := range 8 {
		n := fmt.Sprint("challenge ", i)
		answers[n] = c.solve("player", n)
	}
	for n, answer := range answers {
		if got := bodyOf[wire.SolveOut](t, c.mustWork("solving", answer)).Ns[n]; got != n+"_n" {
			t.Errorf("%s gives %q, want %s_n", n, got, n)
		}
	}
}

// slowly is a writer that gives everybody else time after each write.
type slowly struct{ io.Writer }

func (s slowly) Write(b []byte) (int, error) {
	n, err := s.Writer.Write(b)
	time.Sleep(5 * time.Millisecond)
	return n, err
}

// These answers have an attachment, so each of them takes two writes. If another
// message came between the two, reading would fail.
func TestMessagesGoOutWhole(t *testing.T) {
	c := newClient(t)
	c.worker.out = slowly{c.out}
	var answers []<-chan wire.Message
	for range 8 {
		answers = append(answers, c.send(wire.OpPrepare, wire.PrepareIn{By: wire.ByPort}, []byte(synthPlayer)))
	}
	for _, answer := range answers {
		if m := c.mustWork("preparing", answer); len(m.Files) != 1 || len(m.Files[0]) == 0 {
			t.Errorf("the answer is %s, want an attachment", show(m))
		}
	}
}

// wantClosed checks that a page is closed, and that the worker does not keep it.
func (c *client) wantClosed(page int) {
	c.t.Helper()
	c.worker.pagesMu.Lock()
	kept := c.worker.pages[page] != nil
	c.worker.pagesMu.Unlock()
	if kept {
		c.t.Errorf("the worker still has page %d", page)
	}
	c.mustFail("a token on a closed page", c.token(page, "vid"), wire.KindNotLoaded)
}

func TestAPageThatFailedIsForgotten(t *testing.T) {
	c := newClient(t)
	page := c.openPage()
	c.mustFail("a script that throws", c.botGuard(page, "throw 'no'"), wire.KindScript)
	c.wantClosed(page)
}

// To its caller such a page has failed like any other, so nobody would ever close it.
func TestAPageThatGivesTooMuchIsForgotten(t *testing.T) {
	c := newClient(t)
	page := c.openPage()
	c.mustFail("an answer of BotGuard's that is too large", c.botGuard(page, answering("args[2].push(function(){});done('x'.repeat((32<<20)+1))")), wire.KindScript)
	c.wantClosed(page)

	page = c.openPage()
	c.mustWork("BotGuard", c.botGuard(page, makingTokens("return function(b){return new Uint8Array(+new TextDecoder().decode(b))}")))
	if token := bodyOf[string](t, c.mustWork("the longest token", c.token(page, "7500"))); len(token) != 10000 {
		t.Errorf("the longest token has %d characters, want 10000", len(token))
	}
	c.mustFail("one that is longer", c.token(page, "7501"), wire.KindScript)
	c.wantClosed(page)
}

// Whoever closes a page has no use for it any more, and does not wait for what still
// runs on it.
func TestClosingAPageThatIsBusy(t *testing.T) {
	c := newClient(t)
	page := c.openPage()
	p := c.worker.pages[page]
	begun, goOn := make(chan struct{}), make(chan struct{})
	mayFinish := func(string) string { // BotGuard asks every few milliseconds
		select {
		case <-begun:
		default:
			close(begun)
		}
		select {
		case <-goOn:
			return "yes"
		default:
			return "no"
		}
	}
	if err := p.engine.Define("mayFinish", mayFinish); err != nil {
		t.Fatal(err)
	}
	busy := c.botGuard(page, answering("args[2].push(function(){});setInterval(function(){if(mayFinish()==='yes')done('answer')},5)"))
	select {
	case <-begun:
	case m := <-busy:
		t.Fatalf("BotGuard gives %s before it may", show(m))
	}
	c.ask(wire.OpClosePage, page)
	c.mustFail("a token after that", c.token(page, "vid"), wire.KindNotLoaded)
	close(goOn)
	if m := c.mustWork("BotGuard", busy); len(m.Files) != 1 || string(m.Files[0]) != "answer" {
		t.Errorf("BotGuard gives %s, want its answer", show(m))
	}
	closed := false
	for end := time.Now().Add(30 * time.Second); !closed && time.Now().Before(end); time.Sleep(time.Millisecond) {
		p.Lock()
		closed = p.closed
		p.Unlock()
	}
	if !closed {
		t.Error("the page stays open")
	}
}

func TestAPanicEndsOneRequest(t *testing.T) {
	c := newClient(t)
	stderr := redirect(t, &os.Stderr)
	code := compiled(t, "_result.n = (challenge) => challenge + '_n'")
	create := newEngine
	replaceNewEngine(t, func(int) (*jsengine.Engine, error) { panic("out of order") })
	c.mustFail("a load that panics", c.send(wire.OpLoad, wire.LoadIn{Player: "player"}, code), wire.KindScript)
	newEngine = create
	c.ask(wire.OpLoad, wire.LoadIn{Player: "player"}, code)
	c.mustWork("solving", c.solve("player", "1"))

	text := stderr()
	if !strings.Contains(text, "out of order") || !strings.Contains(text, "TestAPanicEndsOneRequest") {
		t.Errorf("stderr has %q, want what the panic says and who called", text)
	}
	// Moombox takes such a line for the reason why a worker died. This one lives.
	for line := range strings.Lines(text) {
		if strings.HasPrefix(line, "panic:") {
			t.Errorf("stderr has the line %q", line)
		}
	}
}

func TestAPageThatPanicsIsForgotten(t *testing.T) {
	c := newClient(t)
	redirect(t, &os.Stderr)
	page := c.openPage()
	if err := c.worker.pages[page].engine.Define("fail", func(string) string { panic("out of order") }); err != nil {
		t.Fatal(err)
	}
	c.mustFail("a script that panics", c.botGuard(page, "fail()"), wire.KindScript)
	c.wantClosed(page)
}

// Without an answer the caller would wait for the request's whole limit, and Moombox
// would take the worker for dead.
func TestAnAnswerThatIsTooLarge(t *testing.T) {
	c := newClient(t)
	c.load("player", "_result.n = (challenge) => '<'.repeat(9000) + challenge + '_n'") // JSON takes 6 bytes for each <
	var ns []string
	for i := range 30 {
		ns = append(ns, fmt.Sprint(i))
	}
	c.mustFail("answers that are too large as JSON", c.solve("player", ns...), wire.KindScript)
	c.mustWork("some that are not", c.solve("player", ns[:3]...))

	page := c.openPage()
	c.mustWork("BotGuard", c.botGuard(page, makingTokens("return function(){return new Uint8Array(16<<20)}")))
	took := allocated(func() { c.mustFail("a token of 21 MB", c.token(page, "vid"), wire.KindScript) })
	if took > 42<<20 {
		t.Errorf("a token of 21 MB took %d MB outside the engine, want it refused before it is copied again", took>>20)
	}
}

// allocated returns how many bytes Go allocates while f runs, whether it keeps them or
// not.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Every error of the worker's is one from wire. Another would still be an answer.
func TestAnErrorFromElsewhereIsAnAnswer(t *testing.T) {
	var out bytes.Buffer
	newWorker(&out).reply(5, answer{}, errors.New("from elsewhere"))
	got, err := wire.Read(bufio.NewReader(&out))
	want := wire.Message{ID: 5, Err: &wire.Error{Kind: wire.KindScript, Text: "from elsewhere"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("the answer is %+v, %v, want %+v", got, err, want)
	}
}

// cleanings counts how often the program has been told to give memory back.
func cleanings() int {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int(stats.NumForcedGC)
}

// counting notes the number of cleanings before each write.
type counting struct {
	io.Writer
	cleanings int
}

func (c *counting) Write(b []byte) (int, error) {
	c.cleanings = cleanings()
	return c.Writer.Write(b)
}

func TestMemoryIsGivenBackAfterTheAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newClient(t)
		out := &counting{Writer: c.out}
		c.worker.out = out
		// check wants memory to be given back so often before the answer and after it.
		check := func(before, after int, op string, body any, files ...[]byte) wire.Message {
			t.Helper()
			start := cleanings()
			m := c.ask(op, body, files...)
			synctest.Wait() // until the worker has nothing left to do
			if b, a := out.cleanings-start, cleanings()-out.cleanings; b != before || a != after {
				t.Errorf("%s gives memory back %d times before the answer and %d after it, want %d and %d", op, b, a, before, after)
			}
			return m
		}
		player := check(1, 1, wire.OpPrepare, wire.PrepareIn{By: wire.ByPort}, []byte(synthPlayer)) // see preparePlayer
		check(0, 1, wire.OpLoad, wire.LoadIn{Player: "player"}, player.Files[0])
		check(0, 0, wire.OpSolve, wire.SolveIn{Player: "player", Ns: []string{"abcdef"}})
		if raceEnabled {
			return // the page is too slow there
		}
		page := bodyOf[int](t, check(0, 1, wire.OpOpenPage, nil))
		in := wire.BotGuardIn{Page: page, GlobalName: "standin", Ytcfg: json.RawMessage("{}")}
		check(0, 1, wire.OpBotGuard, in, []byte(echo), in.Ytcfg)
		check(0, 0, wire.OpToken, wire.TokenIn{Page: page, IntegrityToken: "AAAA", Binding: "vid"})
		check(0, 1, wire.OpClosePage, page)
	})
}

// Memory that is still in use cannot be given back.
func TestAttachmentsAreDroppedBeforeThat(t *testing.T) {
	const size = 24 << 20
	inUse := func() int {
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return int(stats.HeapAlloc)
	}
	synctest.Test(t, func(t *testing.T) {
		c := newClient(t)
		// The engine reads what belongs to the code, and leaves the rest.
		code := append(compiled(t, "_result.n = (challenge) => challenge + '_n'"), make([]byte, size)...)
		runtime.GC()
		before := inUse()
		c.ask(wire.OpLoad, wire.LoadIn{Player: "player"}, code)
		synctest.Wait()
		if more := inUse() - before; more > size/2 {
			t.Errorf("%d MB more are in use after a request with %d MB", more>>20, size>>20)
		}
		runtime.KeepAlive(code)

		page, other := c.openPage(), c.openPage()
		script := echo + "//" + strings.Repeat("x", size)
		runtime.GC()
		before = inUse()
		c.mustWork("BotGuard", c.botGuard(page, script))
		synctest.Wait()
		if more := inUse() - before; more > size/2 { // the page is still open
			t.Errorf("%d MB more are in use after an interpreter of %d MB", more>>20, size>>20)
		}
		runtime.KeepAlive(script)

		script = answering(fmt.Sprintf("args[2].push(function(){});done('x'.repeat(%d))", size))
		runtime.GC()
		before = inUse()
		answer := c.mustWork("BotGuard", c.botGuard(other, script))
		synctest.Wait()
		if more := inUse() - before; more > size*3/2 { // the client has the answer too
			t.Errorf("%d MB more are in use after an answer of %d MB", more>>20, size>>20)
		}
		runtime.KeepAlive(answer)
	})
}

func TestTheWorkerEndsWhenItTakesTooMuchMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 100 << 20
		stderr := redirect(t, &os.Stderr)
		looks := []uint64{0, limit, limit + 1}
		taken := func() (now uint64) {
			now, looks = looks[0], looks[1:]
			return now
		}
		var ended []int
		start := time.Now()
		watchMemory(t.Context(), limit, taken, func(exitCode int) { ended = append(ended, exitCode) })
		if took := time.Since(start); !slices.Equal(ended, []int{2}) || took != 300*time.Millisecond {
			t.Errorf("the worker ended with %d after %v, want 2 at the third look, after 300 ms", ended, took)
		}
		wantReason(t, stderr())

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		watchMemory(ctx, limit, func() uint64 { return limit }, func(int) { t.Error("the worker ended below its limit") })
	})
}

// wantReason checks what a worker says that ends itself. Moombox takes a line that
// begins like this for the reason.
func wantReason(t *testing.T, stderr string) {
	t.Helper()
	if !strings.HasPrefix(stderr, "fatal error: ") || strings.Count(stderr, "\n") != 1 {
		t.Errorf("stderr has %q, want one line that begins with fatal error", stderr)
	}
}

// The engines have limits of their own, so only what Go takes counts.
func TestWhatTheWorkerCountsAsItsMemory(t *testing.T) {
	const size = 64 << 20
	debug.FreeOSMemory() // or Go would first use what it has and does not need
	before := goMemory()
	more := func() int { return (int(goMemory()) - int(before)) >> 20 }

	func() {
		held := make([]byte, size)
		if more := more(); more < 60 {
			t.Errorf("with 64 MB in Go the worker counts %d MB more", more)
		}
		runtime.KeepAlive(held)
	}()
	debug.FreeOSMemory()
	if more := more(); more > 8 {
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
	if more := more(); more > 8 {
		t.Errorf("with 64 MB in an engine it counts %d MB more", more)
	}
}

// 10 KB are enough: the port's parser keeps an error for each label and each of the same
// name around it. If nothing ended this worker, it would take 1 GB and then go on.
func TestAWorkerThatTakesTooMuchMemoryEndsItself(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector takes several times as much")
	}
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
	labels := wire.Message{ID: 1, Op: wire.OpPrepare, Body: json.RawMessage(`{"By":"port"}`), Files: [][]byte{[]byte(strings.Repeat("a:", 5000))}}
	if err := wire.Write(in, labels); err != nil {
		t.Error(err)
	}
	if m, err := wire.Read(messages); err != io.EOF {
		t.Errorf("the worker answers with %s, %v, want it to end", show(m), err)
	}
	in.Close() // not before: that ends it as well
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 2 {
		t.Errorf("the worker ended with %v, want exit code 2", cmd.ProcessState)
	}
	wantReason(t, stderr.String())
}

func TestTheWorkerEndsWithItsInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newClient(t)
		c.botGuard(c.openPage(), stuck)
		start := time.Now()
		c.in.Close()
		code := <-c.exit
		if took := time.Since(start); code != 0 || took != 0 {
			t.Errorf("the worker ends with %d after %v, want 0 at once, also while a request runs", code, took)
		}
		c.exit <- code // newClient wants to see it too
	})
}

// redirect puts a file in the place of one of the program's standard files until
// the test ends. The function that it returns gives what is in it.
func redirect(t *testing.T, standard **os.File) (content func() string) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "standard"))
	if err != nil {
		t.Fatal(err)
	}
	original := *standard
	*standard = f
	t.Cleanup(func() {
		*standard = original
		f.Close()
	})
	return func() string {
		t.Helper()
		text, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
}

// runMain runs Main on input, and says what is on the standard output and error after
// that.
func runMain(t *testing.T, input string, args ...string) (code int, out, printed string) {
	t.Helper()
	defer debug.SetGCPercent(debug.SetGCPercent(100)) // Main sets its own
	redirect(t, &os.Stdin)
	if _, err := os.Stdin.WriteString(input); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stdin.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	stdout, stderr := redirect(t, &os.Stdout), redirect(t, &os.Stderr)
	code = Main("9.9.9", append([]string{"moombox"}, args...))
	return code, stdout(), stderr()
}

// wantHello checks that out is the message with which a worker begins, and nothing
// more.
func wantHello(t *testing.T, out string) {
	t.Helper()
	messages := bufio.NewReader(strings.NewReader(out))
	m, err := wire.Read(messages)
	if err != nil || m.Hello == nil || *m.Hello != (wire.Hello{Protocol: wire.Protocol, Version: "9.9.9"}) {
		t.Errorf("the output begins with %+v, %v, want Hello", m, err)
	}
	if _, err := wire.Read(messages); err != io.EOF {
		t.Errorf("after Hello comes %v, want nothing", err)
	}
}

func TestAnotherProtocolIsRefused(t *testing.T) {
	for _, args := range [][]string{{wire.Arg, "0"}, {wire.Arg}} {
		code, out, printed := runMain(t, "never read", args...)
		if code != wire.ExitOtherRelease || printed != "" {
			t.Errorf("%q: Main returns %d and says %q, want %d and nothing", args, code, printed, wire.ExitOtherRelease)
		}
		wantHello(t, out)
	}
}

func TestHowTheWorkerExits(t *testing.T) {
	for _, c := range []struct {
		name, input string
		code        int
	}{
		{"no request", "", 0},
		{"no message", "moombox\n", 1},
		{"half a message", `{"ID":1`, 1},
		{"half an attachment", `{"ID":1,"Sizes":[5]}` + "\n12", 1},
		{"an endless line", strings.Repeat(" ", 2*wire.MaxLine), 1},
	} {
		code, out, printed := runMain(t, c.input, wire.Arg, wire.Protocol)
		if lines := strings.Count(printed, "\n"); code != c.code || lines != c.code {
			t.Errorf("%s: Main returns %d and says %q, want %d and as many lines", c.name, code, printed, c.code)
		}
		wantHello(t, out)
	}
}

func TestOnlyMessagesGoToTheStandardOutput(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(100)) // Main sets its own
	stdout, stderr := redirect(t, &os.Stdout), redirect(t, &os.Stderr)
	Main("9.9.9", []string{"moombox", wire.Arg, "0"})
	fmt.Print("printed by something else")
	wantHello(t, stdout())
	if got := stderr(); got != "printed by something else" {
		t.Errorf("the standard error has %q, want what was printed", got)
	}
}

func TestRequested(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"moombox", wire.Arg, "1"}, true},
		{[]string{"moombox", wire.Arg}, true},
		{[]string{"moombox"}, false},
		{nil, false},
		{[]string{wire.Arg}, false},
		{[]string{"moombox", "add", wire.Arg}, false},
	} {
		if got := Requested(c.args); got != c.want {
			t.Errorf("%q: %v, want %v", c.args, got, c.want)
		}
	}
}
