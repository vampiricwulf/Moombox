package potoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/httpx/httpxtest"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// fakeWeb is YouTube and Google, as far as the maker asks them for something. It knows
// four requests by name: homepage, interpreter, GenerateIT and att/log.
type fakeWeb struct {
	t     *testing.T
	asked func() // called for every request

	mu       sync.Mutex
	did      []string
	last     map[string]webRequest // the last one of each name
	counts   map[string]int
	takes    map[string]time.Duration    // until the answer begins
	instead  map[string]http.HandlerFunc // answers other than the usual ones
	broken   map[string]error            // what the connection fails with
	panics   string                      // the request that has a mistake of Moombox's own in it
	homepage func(n int) string          // the nth homepage that is asked for
	life     string                      // of the integrity tokens, as JSON
}

type webRequest struct {
	header http.Header
	body   []byte
}

func newFakeWeb(t *testing.T) *fakeWeb {
	return &fakeWeb{
		t:      t,
		last:   map[string]webRequest{},
		counts: map[string]int{},
		takes: map[string]time.Duration{
			"homepage": 300 * time.Millisecond, "interpreter": 100 * time.Millisecond,
			"GenerateIT": 100 * time.Millisecond, "att/log": 100 * time.Millisecond,
		},
		instead:  map[string]http.HandlerFunc{},
		broken:   map[string]error{},
		homepage: func(n int) string { return homepageWith(n, "a") },
		life:     "43200",
	}
}

// settingsOf is the ytcfg of the nth homepage. Its numbers and spaces would not survive a
// trip through Go values.
func settingsOf(n int) string {
	return fmt.Sprintf(`{"EVENT_ID":"SECRET event %d", "VISITOR_DATA":"SECRET visitor %d","N":12345678901234567890,`+
		`"INNERTUBE_CLIENT_VERSION":"2.%d","HL":"en","GL":"US","PLAYER_JS_URL":"/s/player/%d/base.js"}`, n, n, n, n)
}

// homepageWith is a made-up homepage. script is the name of the interpreter on it.
func homepageWith(n int, script string) string {
	attestation, _ := json.Marshal(map[string]any{
		"challenge": fmt.Sprintf("c=SECRET challenge %d&t=7200", n),
		"bgChallenge": map[string]any{
			"program":        fmt.Sprintf("SECRET program %d", n),
			"globalName":     "trayride",
			"interpreterUrl": map[string]string{"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue": "//www.google.com/js/th/" + script + ".js"},
		},
	})
	return "<script>ytcfg.set(" + settingsOf(n) + ");</script><script>window.ytAtN({R: " + string(attestation) + "});</script>"
}

// RoundTrip makes a fakeWeb the connection of an http.Client.
func (web *fakeWeb) RoundTrip(r *http.Request) (*http.Response, error) {
	web.asked()
	body := []byte{}
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body.Close()
	}
	what := web.name(r)
	web.mu.Lock()
	web.did = append(web.did, what)
	web.last[what] = webRequest{r.Header.Clone(), body}
	web.counts[what]++
	n, takes, instead, broken := web.counts[what], web.takes[what], web.instead[what], web.broken[what]
	panics := web.panics == what
	web.mu.Unlock()
	if panics {
		panic("a mistake in " + what)
	}
	if broken != nil {
		return nil, broken
	}
	return httpxtest.NewClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(takes):
		case <-r.Context().Done():
			return
		}
		if instead != nil {
			instead(w, r)
			return
		}
		io.WriteString(w, web.usual(what, n, r, body))
	})).Transport.RoundTrip(r)
}

func (web *fakeWeb) name(r *http.Request) string {
	switch what := r.Method + " " + r.URL.String(); {
	case what == "GET https://www.youtube.com/":
		return "homepage"
	case strings.HasPrefix(what, "GET https://www.google.com/js/th/"):
		return "interpreter"
	case what == "POST https://jnn-pa.googleapis.com/$rpc/google.internal.waa.v1.Waa/GenerateIT":
		return "GenerateIT"
	case what == "POST https://www.youtube.com/youtubei/v1/att/log?prettyPrint=false":
		return "att/log"
	default:
		web.t.Errorf("somebody asks for %s", what)
		return what
	}
}

// usual is the answer when nothing goes wrong. The two that give an integrity token look at
// BotGuard's answer: each wants another one, and the token is good for its page only.
func (web *fakeWeb) usual(what string, n int, r *http.Request, body []byte) string {
	const mark = "SECRET integrity token by "
	switch what {
	case "homepage":
		return web.homepage(n)
	case "interpreter":
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		return "SECRET script " + strings.TrimSuffix(name, ".js")
	case "GenerateIT":
		var in []string
		json.Unmarshal(body, &in)
		if len(in) == 2 && in[0] == "O43z0dpjhgX20SCx4KAo" {
			if a := web.answer(in[1]); a.Binding == nil {
				return fmt.Sprintf(`["%s%s for %s",%s,100,"SECRET fallback"]`, mark, what, pageName(a.Page), web.life)
			}
		}
		return `[null,43200,100,"SECRET fallback"]`
	case "att/log":
		var in struct{ Challenge, EngagementType, WebResponse string }
		json.Unmarshal(body, &in)
		a := web.answer(in.WebResponse)
		var binding struct{ C, E string }
		json.Unmarshal(a.Binding, &binding)
		if in.Challenge != "" && binding.C == in.Challenge && binding.E == in.EngagementType {
			return fmt.Sprintf(`{"responseContext":{},"integrityToken":{"integrityToken":"%s%s for %s","estimatedTtlSecs":%s,"refreshThreshold":100}}`,
				mark, what, pageName(a.Page), web.life)
		}
		return `{"responseContext":{}}`
	}
	return ""
}

// answer reads what fakeHost.BotGuard has answered.
func (web *fakeWeb) answer(text string) (a fakeAnswer) {
	content, ok := strings.CutPrefix(text, answerMark)
	if !ok || json.Unmarshal([]byte(content), &a) != nil {
		web.t.Errorf("this is no answer of BotGuard: %s", text)
	}
	return a
}

// count returns how many requests with that name there have been.
func (web *fakeWeb) count(what string) int {
	web.mu.Lock()
	defer web.mu.Unlock()
	return web.counts[what]
}

// noRoute has both routes to an integrity token answer like this.
func (web *fakeWeb) noRoute(answer http.HandlerFunc) {
	web.instead["GenerateIT"], web.instead["att/log"] = answer, answer
}

func fails(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

func status(code int) http.HandlerFunc  { return fails(code, "SECRET") }
func text(body string) http.HandlerFunc { return fails(http.StatusOK, body) }

func redirect(to string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusFound)
	}
}

// never answers a request. If it is told to begin, the answer begins and does not end.
func never(begins bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if begins {
			io.WriteString(w, "<html>")
		}
		<-r.Context().Done()
	}
}

// The maker keeps what it knows of the homepage, and loads it again when it is old or used up.
func TestHomepageData(t *testing.T) {
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"two hours": func(t *testing.T, w *world) {
			// Counted from when the load began, because YouTube made the page soon after that.
			w.web.takes["homepage"] = 5 * time.Second
			start := time.Now()
			w.wantToken(t, "the first mint", "video", false)
			w.web.did = nil
			w.sleep(2*time.Hour - time.Since(start))
			w.wantToken(t, "when it is two hours old", "video", true)
			w.wantWeb(t, "when it is two hours old", "GenerateIT")
			w.sleep(time.Second)
			w.wantToken(t, "when it is older", "video", true)
			w.wantWeb(t, "when it is older", "homepage", "GenerateIT")
			w.wantHost(t, "all", "open 1.1", "run 1.1 homepage 1", "token 1.1", "close 1.1",
				"open 1.2", "run 1.2 homepage 1", "token 1.2", "close 1.2", "open 1.3", "run 1.3 homepage 2", "token 1.3")
		},
		"the clock was set back": func(t *testing.T, w *world) {
			// Or nothing would be loaded for a day.
			w.wantToken(t, "the first mint", "video", false)
			w.web.did = nil
			w.sleep(-24 * time.Hour)
			w.wantToken(t, "a day earlier", "video", false)
			w.wantWeb(t, "a day earlier", "homepage", "GenerateIT")
		},
		"a refused link": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			time.Sleep(5 * time.Minute)
			for i := range 5 {
				w.anyLinkRefused()
				w.wantToken(t, fmt.Sprintf("after refusal %d", i+1), "video", true)
				time.Sleep(10 * time.Second)
			}
			if n := w.web.count("homepage"); n != 2 {
				t.Errorf("%d requests for the homepage, want one before the refusals and one after five within a minute", n)
			}
			// The last four came after that one, so it is used up as well.
			time.Sleep(10 * time.Second)
			w.wantToken(t, "a minute after the second request", "video", true)
			if n := w.web.count("homepage"); n != 3 {
				t.Errorf("%d requests for the homepage a minute later, want three", n)
			}
			time.Sleep(time.Hour)
			w.wantToken(t, "an hour later", "video", true)
			if n := w.web.count("homepage"); n != 3 {
				t.Errorf("%d requests for the homepage without another refusal, want three", n)
			}
			if n := w.web.count("interpreter"); n != 1 {
				t.Errorf("%d requests for Google's script, want one: a refused link says nothing about it", n)
			}
		},
		"dropping the page keeps it": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			time.Sleep(5 * time.Minute)
			w.maker.Drop()
			w.wantToken(t, "the next mint", "video", false)
			w.wantWeb(t, "both", "homepage", "interpreter", "GenerateIT", "GenerateIT")
		},
		"Google's script": func(t *testing.T, w *world) {
			names := []string{"a", "a", "b"}
			w.web.homepage = func(n int) string { return homepageWith(n, names[n-1]) }
			for i, name := range names {
				w.wantToken(t, "homepage "+fmt.Sprint(i+1), "video", true)
				if _, page := w.host.open(t); page.interpreter != "SECRET script "+name {
					t.Errorf("with homepage %d BotGuard gets %q, want script %s", i+1, page.interpreter, name)
				}
				w.sleep(3 * time.Hour)
			}
			w.wantWeb(t, "all", "homepage", "interpreter", "GenerateIT", "homepage", "GenerateIT",
				"homepage", "interpreter", "GenerateIT")
		},
	})
}

// time.Now also has a reading of a clock that stands still while some systems sleep, and Sub
// would go by that. In a bubble it has none.
func TestTheClockIsTheOneOnTheWall(t *testing.T) {
	if now := New(newFakeHost(t), &http.Client{}, &fakeLog{t: t}).now(); now != now.Round(0) {
		t.Errorf("the maker reads %v, which goes by a clock that can stand still", now)
	}
}

// When a load fails, the last data serves, and with the script that belongs to it. But att/log
// cannot be taken with a challenge that is older than two hours.
func TestAFailedLoad(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{"no script": status(404), "an empty script": text("")} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.web.homepage = func(n int) string { return homepageWith(n, fmt.Sprint(n)) }
				w.wantToken(t, "the first mint", "video", false)
				w.sleep(30 * time.Hour)
				w.web.instead["interpreter"] = answer
				w.host.did = nil
				w.wantToken(t, "after the failed load", "video", false)
				w.wantHost(t, "after the failed load", "close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2")
				if _, page := w.host.open(t); page.interpreter != "SECRET script 1" {
					t.Errorf("BotGuard gets %q with the last homepage, want that one's script", page.interpreter)
				}
			})
		})
	}
	t.Run("with a challenge that is still good", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			loaded := w.maker.now()
			sleepUntil := func(age time.Duration) { w.sleep(age - w.maker.now().Sub(loaded)) }
			w.wantToken(t, "the first mint", "video", false)
			w.host.takes["open"] = 0
			w.web.instead["homepage"] = redirect("https://www.google.com/sorry/index")
			w.web.instead["GenerateIT"] = status(503)
			sleepUntil(2*time.Hour - 5*time.Minute)
			w.anyLinkRefused()
			w.web.did = nil
			w.wantToken(t, "after a refused link and a captcha", "video", true)
			w.wantWeb(t, "after a refused link and a captcha", "homepage", "GenerateIT", "att/log")

			sleepUntil(2 * time.Hour)
			w.wantToken(t, "when it is two hours old", "video", true)
			w.wantWeb(t, "when it is two hours old", "att/log")
			sleepUntil(2*time.Hour + time.Second)
			w.wantNoToken(t, "when it is older", true)
			w.wantWeb(t, "when it is older", "GenerateIT")
		})
	})
}

// Without any data the error says that it was the homepage, and why, because Moombox can
// show that to the operator. No time limit of the maker's own may look like the end of the
// caller's: the watch in package ythelper would not count it, and nobody would be told. And
// everybody who waits for the same token would begin the mint anew (bgutils.PotProvider). The
// same function makes all requests, so this goes for the other three too.
func TestNoHomepageAtAll(t *testing.T) {
	for name, c := range map[string]struct {
		set func(web *fakeWeb)
		why string
	}{
		"status 500":            {func(web *fakeWeb) { web.instead["homepage"] = status(500) }, "status 500"},
		"no answer":             {func(web *fakeWeb) { web.instead["homepage"] = never(false) }, "no answer within 8 s"},
		"an answer without end": {func(web *fakeWeb) { web.instead["homepage"] = never(true) }, "no answer within 8 s"},
		"no connection":         {func(web *fakeWeb) { web.broken["homepage"] = httpxtest.BrokenConnection() }, syscall.ECONNRESET.Error()},
		"too many requests":     {func(web *fakeWeb) { web.instead["homepage"] = status(429) }, "too many requests"},
		"a captcha": {func(web *fakeWeb) {
			web.instead["homepage"] = redirect("https://www.google.com/sorry/index?continue=x")
		}, "captcha"},
		"the consent page": {func(web *fakeWeb) {
			web.instead["homepage"] = redirect("https://SECRET:SECRET@consent.youtube.com/SECRET?SECRET")
		}, `it redirects to "consent.youtube.com"`},
		"no challenge on it": {func(web *fakeWeb) { web.instead["homepage"] = text("<html>SECRET") }, "ytcfg"},
		"too large":          {func(web *fakeWeb) { web.instead["homepage"] = text(homepageWith(1, "a") + strings.Repeat(" ", 4<<20)) }, "larger than 4 MB"},
		"no script":          {func(web *fakeWeb) { web.instead["interpreter"] = status(404) }, "script did not come: status 404"},
		"a script too large": {func(web *fakeWeb) {
			web.instead["interpreter"] = func(w http.ResponseWriter, _ *http.Request) {
				if n, _ := io.WriteString(w, strings.Repeat(" ", 40<<20)); n == 40<<20 {
					web.t.Error("a script of 40 MB is read to its end")
				}
			}
		}, "larger than 20 MB"},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				c.set(w.web)
				err := w.wantNoToken(t, "a mint", false)
				if text := err.Error(); !strings.HasPrefix(text, couldNotRead) || !strings.Contains(text, c.why) || strings.Count(text, couldNotRead) != 1 {
					t.Errorf("the error is %q, want the homepage and %q in it, once", text, c.why)
				}
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					t.Errorf("%v looks as if the caller's time were over", err)
				}
			})
		})
	}
}

// couldNotRead is how the error of a mint begins that had to do without YouTube's homepage, or
// with an old one.
const couldNotRead = "YouTube's homepage could not be read: "

// A mint goes on with the last data when the homepage cannot be read. If it fails, that can be
// the reason, and nothing else would tell an operator. So the error says it, whatever else it
// says, and says it first: the end can be cut off.
func TestAMintThatFailsWithOldData(t *testing.T) {
	const captcha = couldNotRead + "it asks for a captcha; "
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"no route gives an integrity token": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.sleep(48 * time.Hour)
			w.web.instead["homepage"] = redirect("https://www.google.com/sorry/index")
			w.web.noRoute(text("[]"))
			if err := w.wantNoToken(t, "without a homepage", true); !strings.HasPrefix(err.Error(), captcha+"no integrity token by GenerateIT: ") {
				t.Errorf("the error is %q, want the homepage and the route in it", err)
			}
			clear(w.web.instead)
			w.sleep(time.Hour)
			w.wantToken(t, "when YouTube answers again", "video", true)
			w.web.noRoute(text("[]"))
			if err := w.wantNoToken(t, "without a route", true); strings.Contains(err.Error(), "homepage") {
				t.Errorf("the error is %q, but the homepage has been read since", err)
			}
		},
		"no worker can be started": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.sleep(48 * time.Hour)
			w.web.instead["homepage"] = redirect("https://www.google.com/sorry/index")
			w.host.takes["open"] = time.Second // so the load is over before that
			w.host.fails["open 1.2"] = errNoStart
			if err := w.wantNoToken(t, "without a homepage", true); !strings.HasPrefix(err.Error(), captcha) || !errors.Is(err, jshost.ErrUnavailable) {
				t.Errorf("the error is %q, want the homepage and jshost.ErrUnavailable in it", err)
			}
		},
		"the next load is under way": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.sleep(3 * time.Hour)
			w.web.instead["homepage"] = status(500)
			w.wantToken(t, "with a homepage that cannot be read", "video", true)
			clear(w.web.instead)
			w.sleep(9 * time.Hour)
			w.host.fails["open 1.3"] = errNoStart
			if err := w.wantNoToken(t, "nine hours later, without a worker", true); strings.Contains(err.Error(), "homepage") {
				t.Errorf("the error is %q, want nothing in it that is nine hours old", err)
			}
		},
	})
}

// YouTube answers too many requests for its homepage with a captcha, and then for everybody
// behind the same address.
func TestHowOftenTheHomepageIsLoaded(t *testing.T) {
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"with data that can serve": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.sleep(3 * time.Hour)
			w.web.instead["homepage"] = status(500)
			start := time.Now()
			for time.Since(start) < 5*time.Minute {
				w.wantToken(t, "a mint", "video", true)
				time.Sleep(time.Second)
			}
			if n := w.web.count("homepage") - 1; n != 5 {
				t.Errorf("%d requests in five minutes, want five", n)
			}
		},
		"a captcha, with data": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.sleep(3 * time.Hour)
			w.web.instead["homepage"] = redirect("https://www.google.com/sorry/index?q=x")
			w.wantToken(t, "the captcha", "video", true)
			clear(w.web.instead)
			w.wantPause(t, 10*time.Minute, func() { w.wantToken(t, "a mint", "video", true) })
		},
		"too many requests for the script, without data": func(t *testing.T, w *world) {
			w.web.instead["interpreter"] = status(429)
			w.wantNoToken(t, "the refusal", false)
			clear(w.web.instead)
			w.wantPause(t, 10*time.Minute, func() { w.maker.PlayerURL(t.Context()) })
		},
	})
}

// Without any data there is no token, and a stream that begins waits for one. So the next try
// comes after ten seconds. But if YouTube has answered and it was of no use, it will answer the
// same the next time, and each request is one more from this address. An outage of the network
// says nothing of that kind: a token has to come soon after it.
func TestTheTriesWithoutAnyData(t *testing.T) {
	for name, c := range map[string]struct {
		set    func(web *fakeWeb)
		want   []int // the seconds at which the homepage is asked for
		outage bool  // which a job sees by the last error
	}{
		"a page that is of no use": {func(web *fakeWeb) { web.instead["homepage"] = text("<html>") },
			[]int{0, 10, 30, 70, 150, 310, 630, 1230, 1830}, false},
		"the page, but no connection for the script": {func(web *fakeWeb) { web.broken["interpreter"] = httpxtest.BrokenConnection() },
			[]int{0, 10, 30, 70}, true},
		"no answer in time": {func(web *fakeWeb) { web.instead["homepage"] = never(false) },
			[]int{0, 10, 20, 30}, true},
		"an outage after two answers": {func(web *fakeWeb) {
			web.instead["homepage"] = status(500)
			time.AfterFunc(15*time.Second, func() {
				web.mu.Lock()
				defer web.mu.Unlock()
				web.broken["homepage"] = httpxtest.BrokenConnection()
			})
		}, []int{0, 10, 30, 50, 70}, true},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				c.set(w.web)
				var got []int
				var err error
				start := time.Now()
				for time.Since(start) < time.Duration(c.want[len(c.want)-1]+5)*time.Second {
					before, at := w.web.count("homepage"), time.Since(start)
					err = w.wantNoToken(t, "a mint", false)
					if w.web.count("homepage") > before {
						got = append(got, int(at/time.Second))
					}
					time.Sleep(time.Until(start.Add(time.Since(start).Truncate(time.Second) + time.Second)))
				}
				if !slices.Equal(got, c.want) {
					t.Errorf("the homepage is asked for after %v s, want %v", got, c.want)
				}
				if _, outage := errors.AsType[net.Error](err); outage != c.outage {
					t.Errorf("a job takes the last error for an outage: %v, want %v: %v", outage, c.outage, err)
				}
				if n := len(w.host.did); n != 2*len(got) { // between the requests it is known without a page
					t.Errorf("the host was asked for %q, want to open and to close a page for each request", w.host.did)
				}
				clear(w.web.instead)
				clear(w.web.broken)
				time.Sleep(10 * time.Minute)
				w.wantToken(t, "when all is well", "video", false)
			})
		})
	}
}

// wantPause checks that the homepage, which was just refused, is not asked for again before
// the pause is over, however often somebody asks for something. It is after that.
func (w *world) wantPause(t *testing.T, pause time.Duration, ask func()) {
	t.Helper()
	before := w.web.count("homepage")
	start := time.Now()
	for time.Since(start) < pause-2*time.Second {
		ask()
		time.Sleep(5 * time.Second)
	}
	if n := w.web.count("homepage") - before; n != 0 {
		t.Errorf("%d requests for the homepage during the pause, want none", n)
	}
	time.Sleep(time.Until(start.Add(pause + time.Second)))
	ask()
	if n := w.web.count("homepage") - before; n != 1 {
		t.Errorf("%d requests for the homepage after the pause, want one", n)
	}
}

// A load belongs to nobody: it goes on when the first who needed it has left, and whoever
// needs the homepage meanwhile waits for it.
func TestALoadIsShared(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.web.takes["homepage"] = 5 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := w.maker.PlayerURL(ctx); err != context.DeadlineExceeded {
			t.Errorf("a caller that leaves gets %v, want its context's error", err)
		}
		start := time.Now()
		done := beside(t, func() { w.wantToken(t, "a mint that waits, too", "video", false) })
		if url, err := w.maker.PlayerURL(t.Context()); err != nil || url != "https://www.youtube.com/s/player/1/base.js" {
			t.Errorf("PlayerURL gives %q, %v, want the player of homepage 1", url, err)
		}
		if took, want := time.Since(start), 4*time.Second+w.web.takes["interpreter"]; took != want {
			t.Errorf("it takes %v, want %v, the rest of the load that the first caller began", took, want)
		}
		<-done
		w.wantWeb(t, "all three", "homepage", "interpreter", "GenerateIT")
	})
}

// A page that is lost, or that gives no function for tokens, says nothing about the next one.
// So a mint starts over once, from the same homepage. When it fails for good, and the homepage
// or Google's script may be the reason, the next mint gets both of them anew. Otherwise a bad
// homepage would cost all tokens for two hours, and a bad copy of the script for as long as
// Google does not give it another address.
func TestAHomepageThatMayBeToBlame(t *testing.T) {
	notOpen := wire.NewError(wire.KindNotLoaded, "the page is not open")
	for name, c := range map[string]struct {
		fails  map[string]error
		web    func(web *fakeWeb) // nil: it answers
		pages  int                // that the mint opens
		works  bool               // there is a token
		blamed bool
	}{
		"BotGuard ends the worker":           {fails: map[string]error{"run 1.1": errWorkerGone}, pages: 2, works: true},
		"BotGuard ends the worker, twice":    {fails: map[string]error{"run 1.1": errWorkerGone, "run 2.1": errWorkerGone}, pages: 2, blamed: true},
		"the function gives no token, twice": {fails: map[string]error{"token 1.1": errNoFunction, "token 1.2": errNoFunction}, pages: 2, blamed: true},
		"BotGuard takes too long":            {fails: map[string]error{"run 1.1": errTooLong}, pages: 1, blamed: true},
		"neither route gives a token":        {web: func(web *fakeWeb) { web.noRoute(status(500)) }, pages: 2, blamed: true},

		"the page is closed, twice":           {fails: map[string]error{"run 1.1": notOpen, "run 1.2": notOpen}, pages: 2},
		"the page does not open":              {fails: map[string]error{"open 1.1": errNoFunction}, pages: 1}, // nor would another one
		"no worker can be started":            {fails: map[string]error{"open 1.1": errNoStart}, pages: 1},
		"it ends once, and then cannot start": {fails: map[string]error{"run 1.1": errWorkerGone, "open 2.1": errNoStart}, pages: 2},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.host.fails = c.fails
				if c.web != nil {
					c.web(w.web)
				}
				start := time.Now()
				if _, err := w.maker.Mint(t.Context(), "video", false); (err == nil) != c.works {
					t.Errorf("Mint gives %v, want a token: %v", err, c.works)
				}
				pages := 0
				for _, what := range w.host.did {
					if strings.HasPrefix(what, "open ") {
						pages++
					}
				}
				if pages != c.pages {
					t.Errorf("the host was asked for %q, want %d pages", w.host.did, c.pages)
				}

				w.settle(time.Second) // the homepage may still be loading
				w.host.fails = nil
				clear(w.web.instead)
				time.Sleep(time.Until(start.Add(time.Minute)))
				w.wantToken(t, "a minute later", "video", true)
				want := 1
				if c.blamed {
					want = 2
				}
				if n, scripts := w.web.count("homepage"), w.web.count("interpreter"); n != want || scripts != want {
					t.Errorf("%d requests for the homepage and %d for the script, want %d of each", n, scripts, want)
				}
			})
		})
	}
}

// The address of the current player comes from the homepage, as long as that is at most two
// hours old. A refused link says nothing about it.
func TestPlayerURL(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		player := func(when string, n int) {
			t.Helper()
			if url, err := w.maker.PlayerURL(t.Context()); err != nil || url != fmt.Sprintf("https://www.youtube.com/s/player/%d/base.js", n) {
				t.Errorf("%s: PlayerURL gives %q, %v, want the player of homepage %d", when, url, err, n)
			}
		}
		start := time.Now()
		player("at first", 1)
		w.anyLinkRefused()
		w.sleep(2*time.Hour - time.Since(start))
		player("after two hours and a refused link", 1)
		w.sleep(time.Second)
		player("after more than two hours", 2)
	})
}

// A mistake of Moombox's own in a load must not leave anybody waiting.
func TestAPanicInALoad(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.log.errors = 1
		w.web.panics = "homepage"
		if err := w.wantNoToken(t, "a mint", false); !strings.HasPrefix(err.Error(), couldNotRead) {
			t.Errorf("the error is %v, want that the homepage could not be read", err)
		}
		if w.log.errors != 0 {
			t.Error("the panic is not in the log")
		}
		w.web.panics = ""
		time.Sleep(10 * time.Second)
		w.wantToken(t, "the next load", "video", false)

		// It can come with every load, when YouTube has changed the page. The last data serves then.
		w.log.errors, w.web.panics = 1, "homepage"
		w.sleep(3 * time.Hour)
		w.wantToken(t, "with the last homepage", "video", true)
	})
}
