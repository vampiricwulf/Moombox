package botguard

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// TestMain runs the package's tests through treeguard.Run, which fails the
// run when they leave a file in this directory.
func TestMain(m *testing.M) { os.Exit(treeguard.Run(m)) }

// settings is a small ytcfg. It has what a trip through Go values would change: the
// order, the spaces, a number with too many digits, and a name that is there twice.
const settings = `{"VISITOR_DATA":"visitor data", "HL":"en","GL":"US","INNERTUBE_CLIENT_VERSION":"2.20010203.04.05",` +
	`"PLAYER_JS_URL":"\/s\/player\/0a1b2c3d\/player_ias.vflset\/en_US\/base.js",` +
	`"EVENT_ID":"<e>","TRAP":"x});y","N":12345678901234567890,"N":{"HL":"de"}}`

// genuine is a BotGuard challenge as YouTube writes it. Its program has what ends a call
// in it, as real ones may.
const genuine = `{"interpreterUrl":{"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue":"//www.google.com/js/th/abc.js"},` +
	`"interpreterHash":"h","program":"AA})BB","globalName":"trayride"}`

// parsed is what ParsePage has to make of homepage(genuine).
var parsed = Page{
	Ytcfg:          json.RawMessage(settings),
	Program:        "AA})BB",
	GlobalName:     "trayride",
	InterpreterURL: "https://www.google.com/js/th/abc.js",
	Challenge:      "c=1&t=7200",
	PlayerURL:      "https://www.youtube.com/s/player/0a1b2c3d/player_ias.vflset/en_US/base.js",
	VisitorData:    "visitor data",
	ClientVersion:  "2.20010203.04.05",
	HL:             "en",
	GL:             "US",
}

// canonical is what ChallengeFromPage has to make of it.
const canonical = `{"globalName":"trayride",` +
	`"interpreterUrl":{"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue":"//www.google.com/js/th/abc.js"},` +
	`"program":"AA})BB"}`

// homepage returns a page with these settings and this BotGuard challenge.
func homepage(bgChallenge string) string {
	return setting(settings) + ytAtN(quoted(`{"challenge":"c=1&t=7200","bgChallenge":`+bgChallenge+`}`))
}

// setting returns the part of a page that hands over its settings.
func setting(ytcfg string) string { return "<script>ytcfg.set(" + ytcfg + ");</script>" }

// ytAtN returns the part of a page that hands over its challenges, with a comma at the
// end as on YouTube's.
func ytAtN(r string) string { return "<script>window.ytAtN({'R': " + r + ",});</script>" }

// quoted writes text as YouTube's pages do in their scripts.
func quoted(text string) string {
	var out strings.Builder
	for _, c := range []byte(text) {
		switch {
		case c == '\\':
			out.WriteString(`\\`)
		case strings.IndexByte(`"'{}[]<>=&`, c) >= 0:
			fmt.Fprintf(&out, `\x%02x`, c)
		default:
			out.WriteByte(c)
		}
	}
	return "'" + out.String() + "'"
}

// wantGenuine checks that both functions find the genuine challenge on a page.
func wantGenuine(t *testing.T, name, page string) {
	t.Helper()
	if got, reason := ChallengeFromPage([]byte(page)); got != canonical || reason != atnOK {
		t.Errorf("%s: ChallengeFromPage gives %s, %q, want %s", name, got, reason, canonical)
	}
	if got, err := ParsePage([]byte(page)); err != nil || !reflect.DeepEqual(got, parsed) {
		t.Errorf("%s: ParsePage gives\n%+v, %v, want\n%+v", name, got, err, parsed)
	}
}

// wantRefused checks that neither function gives anything of a page's challenge away, and
// that both say why. It compares the whole reason, because nothing of the page may be in
// it but the name of a refused host.
func wantRefused(t *testing.T, name, page, reason string) {
	t.Helper()
	if got, why := ChallengeFromPage([]byte(page)); got != "" || why != reason {
		t.Errorf("%s: ChallengeFromPage gives %q, %q, want the reason %q", name, got, why, reason)
	}
	got, err := ParsePage([]byte(page))
	if err == nil || err.Error() != reason || !reflect.DeepEqual(got, Page{}) {
		t.Errorf("%s: ParsePage gives %+v, %v, want the error %q", name, got, err, reason)
	}
}

func TestAPageIsRead(t *testing.T) {
	const payload = `{"responseContext":{},"challenge":"c=1&t=7200","bgChallenge":` + genuine + `}`
	for name, page := range map[string]string{
		"R is text":                      setting(settings) + ytAtN(quoted(payload)),
		"R is text in double quotes":     setting(settings) + ytAtN(jsonText(payload)),
		"R is an object":                 setting(settings) + ytAtN(payload),
		"R is one of several":            setting(settings) + "<script>window.ytAtN({Q: 1, R: " + quoted(payload) + ", T: 'x'});</script>",
		"its & is escaped":               setting(settings) + ytAtN(quoted(strings.Replace(payload, "&", `\u0026`, 1))),
		"its & is escaped twice":         setting(settings) + ytAtN(quoted(strings.Replace(payload, "&", `\\u0026`, 1))),
		"its & is escaped in an object":  setting(settings) + ytAtN(strings.Replace(payload, "&", `\\u0026`, 1)),
		"the settings come last":         ytAtN(quoted(payload)) + setting(settings),
		"more settings come after these": homepage(genuine) + setting(`{"HL":"de","VISITOR_DATA":"another"}`),
	} {
		wantGenuine(t, name, page)
	}
}

// jsonText writes text as JSON does.
func jsonText(text string) string {
	quoted, _ := json.Marshal(text)
	return string(quoted)
}

// BotGuard answers for the program and the challenge that it is given. If one of them was
// altered on the way, nothing would say so: YouTube would only refuse the tokens. These
// texts look like code that a converter from JS to JSON rewrites.
func TestTextOnAPageStaysAsItIs(t *testing.T) {
	for _, text := range []string{
		"Array(1)", "new Array(1)", "new Map([[1,2]])", "new Map([1])", `new Date("x")`, "new Foo(bar)",
		`parseInt(" 12 ")`, `(function(a){return a})("x")`,
		"a // b", "/* c */", "`x` ${y}", "it's", `a "quote"`, `back\slash`, "void 0", "!0", "a,]", "ü€😀",
	} {
		name := jsonText(text)
		payload := "{" + name + ":" + name + `,"challenge":` + name + `,"bgChallenge":` + strings.Replace(genuine, `"AA})BB"`, name, 1) + "}"
		for form, r := range map[string]string{"text": quoted(payload), "text in double quotes": jsonText(payload), "an object": payload} {
			page := []byte(setting(settings) + "<script>window.ytAtN({" + name + ":" + name + ",'R':" + r + ",});</script>")
			got, err := ParsePage(page)
			if err != nil || got.Program != text || got.Challenge != text {
				t.Errorf("%q, R is %s: the program is %q and the challenge %q, %v", text, form, got.Program, got.Challenge, err)
			}
			var back struct{ Program string }
			if canonical, reason := ChallengeFromPage(page); json.Unmarshal([]byte(canonical), &back) != nil || back.Program != text {
				t.Errorf("%q, R is %s: ChallengeFromPage has the program %q, %s", text, form, back.Program, reason)
			}
		}
	}
}

// What only some uses of a page need, it can lack.
func TestAPageThatLacksSomething(t *testing.T) {
	want := Page{Program: "AA})BB", GlobalName: "trayride", InterpreterURL: "https://www.google.com/js/th/abc.js"}
	for name, c := range map[string]struct{ ytcfg, r string }{
		"it is not there":      {`{"EVENT_ID":"e"}`, `{"bgChallenge":` + genuine + `}`},
		"it is null":           {`{"VISITOR_DATA":null,"PLAYER_JS_URL":null}`, `{"challenge":null,"bgChallenge":` + genuine + `}`},
		"it is something else": {`{"VISITOR_DATA":{},"HL":1,"GL":[],"INNERTUBE_CLIENT_VERSION":2,"PLAYER_JS_URL":true}`, `{"challenge":{},"bgChallenge":` + genuine + `}`},
		"only its name fits":   {`{"visitor_data":"x","hl":"x"}`, `{"Challenge":"x","bgChallenge":` + genuine + `}`},
	} {
		want.Ytcfg = json.RawMessage(c.ytcfg)
		got, err := ParsePage([]byte(setting(c.ytcfg) + ytAtN(quoted(c.r))))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: ParsePage gives\n%+v, %v, want\n%+v", name, got, err, want)
		}
	}
}

func TestAPageWithoutAChallenge(t *testing.T) {
	for name, c := range map[string]struct{ call, reason string }{
		"no call":                    {`<script>var x = 1;</script>`, atnNoCall},
		"a call that never ends":     {`<script>window.ytAtN({R: "unclosed`, atnUnbalanced},
		"a call with a variable":     {"<script>window.ytAtN({R: `${x}`});</script>", atnJSConvert},
		"a call with half a comment": {`<script>window.ytAtN({R: 1 /* });</script>`, atnJSConvert},
		"a call with code in it":     {`<script>window.ytAtN({R: new Map([["bgChallenge", 1]])});</script>`, atnOuterParse},
		"no value for R":             {`<script>window.ytAtN({R: });</script>`, atnOuterParse},
		"no R":                       {`<script>window.ytAtN({Q: "{}"});</script>`, atnNoRKey},
		"R is no JSON":               {`<script>window.ytAtN({R: "not json"});</script>`, atnRParse},
		"R is a name":                {`<script>window.ytAtN({R: window});</script>`, atnRParse},
		"R is a number":              {`<script>window.ytAtN({R: 1});</script>`, atnRParse},
		"R is null":                  {`<script>window.ytAtN({R: null});</script>`, atnRParse},
		"R is without one":           {`<script>window.ytAtN({R: "{\"noChallenge\":1}"});</script>`, atnNoChallenge},
		"it is no object":            {ytAtN(`{bgChallenge: "text"}`), atnChallengeShape},
		"it is null":                 {ytAtN(`{bgChallenge: null}`), atnChallengeShape},
		"it has no program":          {ytAtN(`{bgChallenge: {globalName: "g"}}`), atnNoProgram},
		"its program is empty":       {ytAtN(`{bgChallenge: {program: ""}}`), atnNoProgram},
		"it names no script":         {ytAtN(`{bgChallenge: {program: "P", globalName: "g"}}`), atnNoInterpURL},
		"its script has no address":  {ytAtN(`{"bgChallenge":` + challengeWith("") + `}`), atnNoInterpURL},
		"its script is no object": {ytAtN(`{bgChallenge: {program: "P", interpreterUrl: "//www.google.com/js/th/abc.js"}}`),
			atnInterpURLShape},
	} {
		wantRefused(t, name, setting(settings)+c.call, c.reason)
	}
}

func TestAPageWithoutSettings(t *testing.T) {
	for name, page := range map[string]string{
		"none":                      "",
		"one by its name":           `<script>ytcfg.set("EVENT_ID", "e");</script>`,
		"settings that are no JSON": setting(`{EVENT_ID: secret}`),
		"settings that never end":   `<script>ytcfg.set({"EVENT_ID":"secret"`,
		"none in them":              setting(`{}`),
	} {
		got, err := ParsePage([]byte(ytAtN(quoted(`{"bgChallenge":`+genuine+`}`)) + page))
		if err == nil || err.Error() != "no ytcfg on page" || !reflect.DeepEqual(got, Page{}) {
			t.Errorf("%s: ParsePage gives %+v, %v, want an error that names ytcfg", name, got, err)
		}
	}
}

// A page has text of others in it: titles, descriptions. What looks like the page's own
// calls in there must not hide them.
func TestTextThatLooksLikeACall(t *testing.T) {
	for _, text := range []string{
		`<script>var d="window.ytAtN({Q:1})";</script>`,
		`<script>var d="window.ytAtN({";</script>`,
		`<script>window.ytAtN({R: window});</script>`,
		`<script>var d="window.ytAtN({R:{challenge:'another'}})";</script>`,
		`<script>var d={"t":"ytcfg.set({not:json}) haha"};</script>`,
		`<script>var d="ytcfg.set({";</script>`,
		`<script>var d="ytcfg.set({})";</script>`,
		`<script>ytcfg.set("KEY", 1);</script>`,
	} {
		wantGenuine(t, text, text+homepage(genuine))
		wantGenuine(t, "after the page's own: "+text, homepage(genuine)+text)
	}
}

// The first call that has a BotGuard challenge is the page's. When that one is refused,
// one further on is most likely not YouTube's, so it is not tried.
func TestOnlyTheFirstChallengeCounts(t *testing.T) {
	refused := challengeWith("//evil.tld/p.js")
	wantRefused(t, "a second challenge", homepage(refused)+homepage(genuine), atnBadInterpHost+": evil.tld")
}

// A call that never ends is read to the end of the page, and a description can have
// hundreds of them.
func TestAPageWithManyCalls(t *testing.T) {
	const unended = "window.ytAtN({"
	wantGenuine(t, "some", strings.Repeat(unended, maxCalls-1)+homepage(genuine))
	wantRefused(t, "too many", strings.Repeat(unended, maxCalls)+homepage(genuine), atnUnbalanced)
}

// It takes long to read a long object. A description can have calls that begin in its first
// copy on the page and end in its second, with half of the page between them.
func TestAPageWithLongCalls(t *testing.T) {
	call := func(object string, length int) string {
		pad := strings.Repeat("x", length-len(object)-len(`{,P:''}`))
		return "<script>window.ytAtN({" + object + ",P:'" + pad + "'});</script>"
	}
	r := "R:" + quoted(`{"challenge":"c=1&t=7200","bgChallenge":`+genuine+`}`)
	wantGenuine(t, "as long as it may be", setting(settings)+call(r, maxCallBytes))
	wantRefused(t, "too long", setting(settings)+call(r, maxCallBytes+1), atnTooLong)
	wantGenuine(t, "after one that is too long", call("Q:1", maxCallBytes+1)+homepage(genuine))
	wantRefused(t, "after one that leaves no room", call("Q:1", maxCallBytes-10)+homepage(genuine), atnNoRoom)
	wantGenuine(t, "after one that finds no room", call("Q:1", maxCallBytes-2000)+call("Q:1", 3000)+homepage(genuine))
}

// Whatever a description begins and does not end, YouTube's own call is found, and it takes
// no longer than with a harmless one.
func TestAPageWithAHostileDescription(t *testing.T) {
	read := func(unit string) (time.Duration, string) {
		description := "}window.ytAtN({" + strings.Repeat(unit, 5000/len(unit))
		page := setting(settings) + description + strings.Repeat("ab 12 ", (245<<10)/len("ab 12 ")) + description + homepage(genuine)
		start := time.Now()
		got, _ := ChallengeFromPage([]byte(page))
		return time.Since(start), got
	}
	for _, unit := range []string{"a/*", "a,/*"} {
		var took, plain time.Duration
		var got string
		for range 3 { // the machine may have something else to do
			plain, _ = read("ab ")
			took, got = read(unit)
			if took <= 10*plain || took > 100*plain {
				break
			}
		}
		if got != canonical || took > 10*plain {
			t.Errorf("a description of %s took %v and a harmless one %v; the challenge is %s", unit, took, plain, got)
		}
	}
}

// The worker looks the interpreter up under this name among all that a page has.
func TestTheGlobalNameIsAName(t *testing.T) {
	named := func(name string) string {
		return homepage(strings.Replace(genuine, `"trayride"`, jsonText(name), 1))
	}
	for _, name := range []string{"trayride", "_$1", strings.Repeat("x", 64)} {
		if got, err := ParsePage([]byte(named(name))); err != nil || got.GlobalName != name {
			t.Errorf("the name %q: ParsePage gives %q, %v", name, got.GlobalName, err)
		}
	}
	for _, name := range []string{"", "__proto__", "a-b", "0abc", "with space", "a\n", strings.Repeat("x", 65)} {
		got, err := ParsePage([]byte(named(name)))
		if err == nil || err.Error() != atnNoGlobalName || !reflect.DeepEqual(got, Page{}) {
			t.Errorf("the name %q: ParsePage gives %+v, %v, want the error %q", name, got, err, atnNoGlobalName)
		}
	}
	// For the diagnostic of a watch page a challenge without a name is one all the same.
	if got, reason := ChallengeFromPage([]byte(named(""))); reason != atnOK || !strings.Contains(got, `"globalName":""`) {
		t.Errorf("without a name ChallengeFromPage gives %s, %q", got, reason)
	}
}

// The player is a script that is fetched and run, so it comes from YouTube whatever host
// a page names.
func TestThePlayerIsYouTubes(t *testing.T) {
	const player = "/s/player/0a1b2c3d/player_ias.vflset/en_US/base.js"
	for stated, want := range map[string]string{
		player:                                 "https://www.youtube.com" + player,
		"https://www.youtube.com" + player:     "https://www.youtube.com" + player,
		"http://evil.tld" + player:             "https://www.youtube.com" + player,
		"//evil.tld:8443" + player:             "https://www.youtube.com" + player,
		"https://user:pw@evil.tld" + player:    "https://www.youtube.com" + player,
		".evil.tld" + player:                   "",
		"https:evil.tld" + player:              "",
		"https://evil.tld":                     "",
		"https://bad host" + player:            "",
		"":                                     "",
		"javascript:alert(1)//www.youtube.com": "",
	} {
		page := setting(`{"PLAYER_JS_URL":`+jsonText(stated)+`}`) + ytAtN(quoted(`{"bgChallenge":`+genuine+`}`))
		if got, err := ParsePage([]byte(page)); err != nil || got.PlayerURL != want {
			t.Errorf("a page that names %q: the player is at %q, %v, want %q", stated, got.PlayerURL, err, want)
		}
	}
}
