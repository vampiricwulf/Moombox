package jsworker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// standin stands in for Google's script. It answers with what it sees, and its
// token is the length of the integrity token and then the binding.
const standin = `globalThis.standin={a:function(p,ready){ready(function(done,args){
  args[2].push(function(it){return function(b){return Uint8Array.from([it.length].concat(Array.from(b)))}});
  done(JSON.stringify({program:p,bind:args[0]||null,doc:typeof document.createElement,yt:!!window.yt.config_,
    src:standin.a.toString().indexOf("ready")>0}))
},function(){},function(){},function(){})}}`

// answering is a script that hands over a function with this body: it gets done,
// to answer with, and args, whose third element takes the function for tokens.
func answering(body string) string {
	return "globalThis.standin={a:function(program,ready){ready(function(done,args){" + body + "})}}"
}

// makingTokens is a script whose function for tokens has this body: it gets it,
// the integrity token.
func makingTokens(body string) string {
	return answering("args[2].push(function(it){" + body + "});done('answer')")
}

// openTestPage returns a page that is closed when the test ends.
func openTestPage(t *testing.T) *page {
	t.Helper()
	if raceEnabled {
		t.Skip("the page is too slow under the race detector")
	}
	p, err := openPage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.close)
	return p
}

// run runs script on the page in the place of Google's.
func run(ctx context.Context, p *page, script string) (string, error) {
	in := wire.BotGuardIn{Ytcfg: json.RawMessage(`{"EVENT_ID":"x"}`), Program: "P", GlobalName: "standin"}
	return p.botGuard(ctx, in, script)
}

// mustRun is run for a script that has to answer.
func mustRun(t *testing.T, p *page, script string) string {
	t.Helper()
	answer, err := run(t.Context(), p, script)
	if err != nil {
		t.Fatal(err)
	}
	return answer
}

// wantBytes checks a token, which is base64 in the form that is good for an
// address.
func wantBytes(t *testing.T, what, token string, err error, want string) {
	t.Helper()
	got, decodeErr := base64.URLEncoding.DecodeString(token)
	if err != nil || decodeErr != nil || string(got) != want {
		t.Errorf("%s gave %q, %v, want %q in base64", what, token, err, want)
	}
}

func TestAPageRunsBotGuardAndMakesTokens(t *testing.T) {
	p := openTestPage(t)
	const want = `{"program":"P","bind":null,"doc":"function","yt":true,"src":true}`
	if got := mustRun(t, p, standin); got != want {
		t.Errorf("BotGuard sees %s, want %s", got, want)
	}
	integrityToken := base64.StdEncoding.EncodeToString([]byte{1, 2, 3})
	for _, binding := range []string{"vid", "another ü"} {
		token, err := p.token(t.Context(), integrityToken, binding)
		wantBytes(t, "the binding "+binding, token, err, "\x03"+binding)
	}
}

// BotGuard reads who calls it and puts that into its answer. These are the callers
// on the page whose tokens YouTube accepted, for each of its four functions that
// the page calls. The first in a list is the function itself.
func TestWhoCallsBotGuard(t *testing.T) {
	p := openTestPage(t)
	mustRun(t, p, `globalThis.callers={};
		globalThis.standin={a:function(program,ready){
			callers.start=new Error().stack;
			ready(function(done,args){
				callers.answer=new Error().stack;
				args[2].push(function(){
					callers.tokenMaker=new Error().stack;
					return function(){callers.token=new Error().stack;return new Uint8Array(1)}
				});
				done("answer")
			})
		}}`)
	if _, err := p.token(t.Context(), "AAAA", "vid"); err != nil {
		t.Fatal(err)
	}
	for function, want := range map[string]string{
		"start":      "at a (<input>) at <anonymous> (<eval>) at <eval> (<eval>)",
		"answer":     "at <anonymous> (<input>) at <anonymous> (<eval>) at <eval> (<eval>)",
		"tokenMaker": "at <anonymous> (<input>) at <anonymous> (<eval>) at <eval> (<eval>)",
		"token":      "at <anonymous> (<input>) at <anonymous> (<eval>)", // from a promise
	} {
		stack := strings.Join(strings.Fields(evalOn(t, p, "callers."+function)), " ")
		if got := regexp.MustCompile(`:\d+:\d+`).ReplaceAllString(stack, ""); got != want {
			t.Errorf("%s has the callers\n%s, want\n%s", function, got, want)
		}
	}
}

func TestTheBindingReachesBotGuard(t *testing.T) {
	for _, c := range []struct{ name, binding, want string }{
		{"a binding", `{"c":"x","e":"y"}`, `{"c":"x","e":"y"}`},
		{"none", "", "undefined"},
		{"none, after a trip through JSON", "null", "undefined"},
	} {
		p := openTestPage(t)
		in := wire.BotGuardIn{Ytcfg: json.RawMessage(`{}`), GlobalName: "standin"}
		if c.binding != "" {
			in.Binding = json.RawMessage(c.binding)
		}
		got, err := p.botGuard(t.Context(), in, answering("args[2].push(function(){});done(String(JSON.stringify(args[0])))"))
		if err != nil || got != c.want {
			t.Errorf("%s: BotGuard gets %s, %v, want %s", c.name, got, err, c.want)
		}
	}
}

// Google writes the interpreter and the program, YouTube the rest. All of it has to
// arrive as it is, and no trace of how it got there.
func TestTheChallengeReachesBotGuard(t *testing.T) {
	const odd = "\"\\'<&>\u2028\x01\ufffdü€😀\r\n"
	p := openTestPage(t)
	in := wire.BotGuardIn{Program: odd, GlobalName: "stand in", Ytcfg: json.RawMessage(`{"b":"<\u2028ü","a":[null,1.5]}`)}
	answer, err := p.botGuard(t.Context(), in, "/*"+odd+"*/globalThis['stand in']={a:function(program,ready){ready(function(done,args){"+`
		args[2].push(function(){});
		var helpers=Object.getOwnPropertyNames(globalThis).filter(function(name){return name.slice(0,2)==="__"});
		done(JSON.stringify([program,window.yt.config_,helpers]))`+"})}}/*"+odd+"*/")
	if err != nil {
		t.Fatal(err)
	}
	var got []any
	want := []any{odd, map[string]any{"b": "<\u2028ü", "a": []any{nil, 1.5}}, []any{}}
	if err := json.Unmarshal([]byte(answer), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("BotGuard sees %s, want %q", answer, want)
	}
}

func TestTheIntegrityTokenReachesBotGuard(t *testing.T) {
	p := openTestPage(t)
	mustRun(t, p, makingTokens("return function(b){return Uint8Array.from([...it, ...b])}"))
	for _, integrityToken := range []string{"-_8=", "+/8=", "-_8", "-_8."} {
		token, err := p.token(t.Context(), integrityToken, "?")
		wantBytes(t, integrityToken, token, err, "\xfb\xff?")
	}
}

// The function that BotGuard makes for an integrity token serves for every token,
// also when it comes as a promise.
func TestAnIntegrityTokenIsUsedForManyTokens(t *testing.T) {
	p := openTestPage(t)
	mustRun(t, p, "var made=0;"+makingTokens("made++;return Promise.resolve(function(b){return Promise.resolve(Uint8Array.from([made, ...b]))})"))
	for _, c := range []struct{ integrityToken, binding, want string }{
		{"AAAA", "a", "\x01a"},
		{"AAAA", "b", "\x01b"},
		{"BBBB", "c", "\x02c"},
	} {
		token, err := p.token(t.Context(), c.integrityToken, c.binding)
		wantBytes(t, c.integrityToken+" and "+c.binding, token, err, c.want)
	}
}

func TestAScriptThatNeverAnswersIsStopped(t *testing.T) {
	const waiting = "setInterval(function(){},100);"
	for _, c := range []struct {
		name, script string
		took         time.Duration
	}{
		{"it hands nothing over", "globalThis.standin={a:function(){" + waiting + "}}", 10 * time.Second},
		{"it does not answer", answering(waiting), 10 * time.Second},
		{"it would answer in a minute", answering("setTimeout(done,60000,'answer')"), 10 * time.Second},
		// Each of the two steps has a limit of its own.
		{"it takes long for both", "globalThis.standin={a:function(program,ready){setTimeout(ready,9000,function(){" + waiting + "})}}", 19 * time.Second},
		// Nothing is left that could still happen.
		{"it hands nothing over and is done", "globalThis.standin={a:function(){}}", 0},
		{"it does not answer and is done", answering(""), 0},
		{"it would answer in 300 years", answering("setTimeout(done,1e13,'answer')"), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := openTestPage(t)
				start := time.Now()
				_, err := run(t.Context(), p, c.script)
				wantKind(t, "BotGuard", err, wire.KindTime)
				if took := time.Since(start); took != c.took {
					t.Errorf("it took %v, want %v", took, c.took)
				}
			})
		})
	}
}

func TestATokenThatNeverComes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := openTestPage(t)
		mustRun(t, p, makingTokens("return new Promise(function(){setInterval(function(){},100)})"))
		start := time.Now()
		_, err := p.token(t.Context(), "AAAA", "vid")
		wantKind(t, "the token", err, wire.KindTime)
		if took := time.Since(start); took != 10*time.Second {
			t.Errorf("it took %v, want 10 s", took)
		}
	})
}

// Time that a script uses up does not pass in a synctest bubble.
func TestAScriptThatHangsIsStopped(t *testing.T) {
	const loop = "for(;;){}"
	for name, script := range map[string]string{
		"at once":                loop,
		"when it is called":      "globalThis.standin={a:function(){" + loop + "}}",
		"while it is asked":      answering(loop),
		"in a promise":           answering("Promise.resolve().then(function(){" + loop + "})"),
		"in promises that chain": answering("(function again(){Promise.resolve().then(again)})()"),
		"in a timer":             answering("setTimeout(function(){" + loop + "})"),
		"in timers that chain":   answering("(function again(){setTimeout(again)})()"),
	} {
		t.Run(name, func(t *testing.T) {
			p := openTestPage(t)
			start := time.Now()
			_, err := run(within(t, 300*time.Millisecond), p, script)
			wantKind(t, "BotGuard", err, wire.KindTime)
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("it took %v, want 300 ms", took)
			}
		})
	}
}

func TestAScriptThatFails(t *testing.T) {
	const anyText = ""
	for _, c := range []struct{ name, script, kind, text string }{
		{"it answers and has no function for tokens", answering("done('answer')"), wire.KindScript, "no token function"},
		{"its answer is no text", answering("args[2].push(function(){});done({})"), wire.KindScript, "no answer"},
		{"its answer is empty", answering("args[2].push(function(){});done('')"), wire.KindScript, "no answer"},
		{"it makes no global", "1", wire.KindScript, anyText},
		{"it is no script", "for(", wire.KindScript, anyText},
		{"it throws", "throw 'what it says'", wire.KindScript, "what it says"},
		{"it throws when it is asked", answering("throw 'what it says'"), wire.KindScript, "what it says"},
		{"it throws in a timer", answering("setTimeout(function(){throw 'what it says'})"), wire.KindScript, "what it says"},
		{"it calls itself for ever", "(function f(){f()})()", wire.KindScript, anyText},
		{"it takes all the memory", "for(var all=[];;)all.push('x'.repeat(1<<20))", wire.KindMemory, anyText},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := openTestPage(t)
			_, err := run(t.Context(), p, c.script)
			wantKind(t, "BotGuard", err, c.kind)
			if c.text != anyText && (err == nil || err.Error() != c.text) {
				t.Errorf("the error reads %q, want %q", err, c.text)
			}
		})
	}
}

func TestATokenThatIsNone(t *testing.T) {
	for name, body := range map[string]string{
		"it throws":                       "throw 'no'",
		"it makes no function":            "return 5",
		"the function throws":             "return function(){throw 'no'}",
		"the function's promise fails":    "return function(){return Promise.reject('no')}",
		"the function gives nothing":      "return function(){}",
		"the function gives text":         "return function(){return 'token'}",
		"the function gives an empty one": "return function(){return new Uint8Array()}",
	} {
		t.Run(name, func(t *testing.T) {
			p := openTestPage(t)
			mustRun(t, p, makingTokens(body))
			_, err := p.token(t.Context(), "AAAA", "vid")
			wantKind(t, "the token", err, wire.KindScript)
		})
	}
}

func TestAPageServesOneRun(t *testing.T) {
	p := openTestPage(t)
	_, err := p.token(t.Context(), "AAAA", "vid")
	wantKind(t, "a token before the run", err, wire.KindRequest)
	_, err = p.botGuard(t.Context(), wire.BotGuardIn{Ytcfg: json.RawMessage("{"), GlobalName: "standin"}, standin)
	wantKind(t, "a run with half of a ytcfg", err, wire.KindRequest)
	_, err = p.botGuard(t.Context(), wire.BotGuardIn{Ytcfg: json.RawMessage("{}"), Binding: json.RawMessage("{"), GlobalName: "standin"}, standin)
	wantKind(t, "a run with half of a binding", err, wire.KindRequest)

	mustRun(t, p, standin) // nothing was tried, so the page is as good as new

	_, err = run(t.Context(), p, standin)
	wantKind(t, "a second run", err, wire.KindRequest)
	token, err := p.token(t.Context(), "AAAA", "vid")
	wantBytes(t, "a token after the second run", token, err, "\x03vid")
}

// BotGuard itself makes a token out of an empty one.
func TestATokenNeedsAnIntegrityToken(t *testing.T) {
	p := openTestPage(t)
	mustRun(t, p, standin)
	_, err := p.token(t.Context(), "", "vid")
	wantKind(t, "a token with an empty integrity token", err, wire.KindRequest)
	token, err := p.token(t.Context(), "AAAA", "vid") // nothing was tried before
	wantBytes(t, "a token after that", token, err, "\x03vid")
}

func TestAPageThatFailedIsClosed(t *testing.T) {
	for name, fail := range map[string]func(*testing.T, *page) error{
		"starting": func(t *testing.T, p *page) error { _, err := run(t.Context(), p, "throw 1"); return err },
		"asking":   func(t *testing.T, p *page) error { _, err := run(t.Context(), p, answering("throw 1")); return err },
		"a token": func(t *testing.T, p *page) error {
			mustRun(t, p, makingTokens("throw 1"))
			_, err := p.token(t.Context(), "AAAA", "vid")
			return err
		},
	} {
		p := openTestPage(t)
		wantKind(t, name, fail(t, p), wire.KindScript)
		_, err := run(t.Context(), p, standin)
		wantKind(t, "a run after "+name+" failed", err, wire.KindNotLoaded)
		_, err = p.token(t.Context(), "AAAA", "vid")
		wantKind(t, "a token after "+name+" failed", err, wire.KindNotLoaded)
	}
}

func TestOpeningAPageHasALimit(t *testing.T) {
	if raceEnabled {
		t.Skip("the page is too slow under the race detector")
	}
	_, err := openPage(within(t, 5*time.Millisecond))
	wantKind(t, "opening", err, wire.KindTime)
}

func TestThePageHidesItsHelpers(t *testing.T) {
	p := openTestPage(t)
	if got := evalOn(t, p, `Object.getOwnPropertyNames(globalThis).filter((name) => name.startsWith("__")).join()`); got != "" {
		t.Errorf("the global object still has %s", got)
	}
}

// evalOn evaluates a script on the page that must not fail.
func evalOn(t *testing.T, p *page, src string) string {
	t.Helper()
	got, err := eval(within(t, time.Minute), p.engine, src)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return got
}

func TestTheTimersOfAPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := openTestPage(t)
		got := mustRun(t, p, answering(`
			args[2].push(function(){});
			var start=performance.now(), log=[], ticks=0;
			function note(what){log.push(what+"@"+(performance.now()-start))}
			setTimeout(note,20,"late");
			setTimeout(note,10,"early");
			setTimeout(note,10,"next");
			setTimeout(function(){clearTimeout(never);setTimeout(note,0,"nested")},10);
			var never=setTimeout(note,10,"never");
			setTimeout(note,undefined,"now");
			var clock=setInterval(function(){note("tick");if(++ticks===3)clearInterval(clock)},7);
			setTimeout(function(){done(log.join(" "))},50);
			queueMicrotask(function(){note("job")});
		`))
		const want = "job@0 now@0 tick@7 early@10 next@10 nested@10 tick@14 late@20 tick@21"
		if got != want {
			t.Errorf("the timers ran as\n%s, want\n%s", got, want)
		}
	})
}

// Between two steps Moombox is on the network, and a page's time goes on.
func TestTimersRunBetweenTwoSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := openTestPage(t)
		mustRun(t, p, "var ran=[0];"+answering(`
			args[2].push(function(){var before=ran.slice();return function(){return Uint8Array.from(before)}});
			setTimeout(function(){ran.push(1)});
			setTimeout(function(){Promise.resolve().then(function(){ran.push(2)})},900);
			setTimeout(function(){ran.push(3)},2000);
			done("answer")`))
		time.Sleep(time.Second)
		token, err := p.token(t.Context(), "AAAA", "")
		wantBytes(t, "a token after a second", token, err, "\x00\x01\x02")
	})
}

// A script that is busy for long finds several timers due at once.
func TestTimersThatAreLate(t *testing.T) {
	p := openTestPage(t)
	got := mustRun(t, p, answering(`
		args[2].push(function(){});
		var log=[], start=performance.now();
		setTimeout(function(){log.push("30");done(log.join(" "))},30);
		setTimeout(function(){log.push("20")},20);
		setTimeout(function(){log.push("10");setTimeout(function(){log.push("late")})},10);
		while(performance.now()-start<50);
	`))
	if want := "10 20 30"; got != want {
		t.Errorf("the timers ran as %s, want %s", got, want)
	}
}

func TestWhatAPageOffersItsScripts(t *testing.T) {
	p := openTestPage(t)
	const fails = `((f) => { try { return f(); } catch (e) { return e.name; } })`
	for _, c := range []struct{ src, want string }{
		{`btoa("\xff\0a")`, "/wBh"},
		{`btoa("")`, ""},
		{fails + `(() => btoa("€"))`, "InvalidCharacterError"},
		{`atob("/wBh") === "\xff\0a"`, "true"},
		{`atob(" YQ=\n= ") + atob("YQ") + atob("")`, "aa"},
		{fails + `(() => atob("YQ="))`, "InvalidCharacterError"},
		{fails + `(() => atob("Y"))`, "InvalidCharacterError"},
		{fails + `(() => atob("-_8="))`, "InvalidCharacterError"},
		{`new TextEncoder().encode("aü€😀\ud800").join()`, "97,195,188,226,130,172,240,159,152,128,239,191,189"},
		{`new TextEncoder().encode().length`, "0"},
		{`new TextDecoder().decode(new TextEncoder().encode("aü€😀"))`, "aü€😀"},
		{`new TextDecoder().decode(new TextEncoder().encode("ü").buffer) + new TextDecoder().decode()`, "ü"},
		{`JSON.stringify(structuredClone({ a: [1, { b: null }] }))`, `{"a":[1,{"b":null}]}`},
		{`typeof console.log("nowhere")`, "undefined"},
		{`Math.abs(performance.timeOrigin + performance.now() - Date.now()) < 1000`, "true"},
		{`document.readyState + " " + location.href + " " + document.referrer + " " + origin`, "complete https://www.youtube.com/ https://www.youtube.com/ https://www.youtube.com"},
		{`navigator === window.navigator && document === window.document`, "true"},
	} {
		if got := evalOn(t, p, c.src); got != c.want {
			t.Errorf("%s gives %q, want %q", c.src, got, c.want)
		}
	}
	before, err := strconv.ParseFloat(evalOn(t, p, "performance.now()"), 64)
	time.Sleep(20 * time.Millisecond)
	after, err2 := strconv.ParseFloat(evalOn(t, p, "performance.now()"), 64)
	if err != nil || err2 != nil || after-before < 20 {
		t.Errorf("the page's clock went from %v to %v in 20 ms", before, after)
	}

	const random = "Array.from(window.crypto.getRandomValues(new Uint8Array(16))).join()"
	if a, b := evalOn(t, p, random), evalOn(t, p, random); a == b {
		t.Errorf("two times 16 random bytes are both %s", a)
	}
	const uuid = "window.crypto.randomUUID()"
	a, b := evalOn(t, p, uuid), evalOn(t, p, uuid)
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(a) || a == b {
		t.Errorf("two UUIDs are %s and %s", a, b)
	}
}

// A script can ask for any number of bytes, with an array that lies about its length.
// Go would take that much memory, and when there is none left the whole worker ends.
func TestRandomBytesAreNeverMoreThanAPageMayAskFor(t *testing.T) {
	for count, want := range map[string]int{"0": 0, "16": 16, "65536": 65536, "65537": 65536, "1000000": 65536, "-1": 0, "undefined": 0} {
		if got := len(randomHex(count)); got != 2*want {
			t.Errorf("for %s bytes a script gets %d characters, want %d", count, got, 2*want)
		}
	}
}

// What the engine holds is limited, what Go holds for it is not. So Go must not make
// much more of a script, or take a large text from a page that wants to be asked for
// another one again and again.
func TestALargeScriptTakesLittleMemoryOutsideTheEngine(t *testing.T) {
	const size = 8 << 20
	const change = `var text="x".repeat(8<<20), mb=globalThis[Symbol.for("mb")];`
	const wait = `globalThis.standin={a:function(){setInterval(function(){},1)}};`
	for _, c := range []struct{ name, script string }{
		{"an interpreter of 8 MB", standin + "//" + strings.Repeat("<", size)},
		{"a text for whether the step is over", change + wait + `Object.defineProperty(mb,"over",{get:function(){return text},set:function(){}})`},
		{"a text for when the next timer is due", change + wait + `mb.runTimers=function(){return text}`},
	} {
		p := openTestPage(t)
		took := allocated(func() { run(within(t, 300*time.Millisecond), p, c.script) })
		if took > size {
			t.Errorf("%s takes %d MB outside the engine, want less than 8", c.name, took>>20)
		}
	}
}

// The saved challenges are real ones and hold an address. So a failure names the
// file and says nothing of what is in it, or of what the script says.
func TestSavedChallenges(t *testing.T) {
	folder := os.Getenv("MOOMBOX_BOTGUARD_POOL")
	if folder == "" {
		t.Skip("MOOMBOX_BOTGUARD_POOL names no folder with saved BotGuard challenges")
	}
	files, err := filepath.Glob(filepath.Join(folder, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no challenges in the folder that MOOMBOX_BOTGUARD_POOL names (%v)", err)
	}
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".json"), func(t *testing.T) {
			text, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var saved struct {
				Program, GlobalName, Interpreter string
				Ytcfg                            json.RawMessage
			}
			if json.Unmarshal(text, &saved) != nil {
				t.Fatal("the file is not JSON")
			}
			p := openTestPage(t)
			in := wire.BotGuardIn{Ytcfg: saved.Ytcfg, Program: saved.Program, GlobalName: saved.GlobalName}
			answer, err := p.botGuard(t.Context(), in, saved.Interpreter)
			if err != nil {
				kind := "an error that is none of the worker's"
				var e *wire.Error
				if errors.As(err, &e) {
					kind = e.Kind
				}
				t.Fatalf("BotGuard failed: %s, with a text of %d bytes", kind, len(err.Error()))
			}
			t.Logf("an answer of %d characters", len(answer))
		})
	}
}
