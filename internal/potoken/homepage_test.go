package potoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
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

func status(code int) http.HandlerFunc  { return fails(code, "") }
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

// brokenConnection is what net/http says when a connection breaks. It has the address of
// this PC in it.
func brokenConnection() error {
	return &net.OpError{Op: "read", Net: "tcp",
		Source: &net.TCPAddr{IP: net.IPv4(192, 168, 1, 5), Port: 50234},
		Addr:   &net.TCPAddr{IP: net.IPv4(142, 250, 74, 46), Port: 443},
		Err:    os.NewSyscallError("read", syscall.ECONNRESET)}
}

// noSuchName is what it says when a name cannot be looked up. Its text can have the two
// addresses of that request in it.
func noSuchName() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{
		Err:  "read udp 192.168.1.5:50234->192.168.1.1:53: i/o timeout",
		Name: "www.youtube.com", Server: "192.168.1.1:53", IsTimeout: true}}
}

// otherCertificate is what it says to the certificate of a proxy that goes by its address
// instead of a name.
func otherCertificate() error {
	return &tls.CertificateVerificationError{Err: x509.HostnameError{Certificate: &x509.Certificate{}, Host: "192.168.1.9"}}
}

// badCertificate is what it says to a certificate that is not valid.
func badCertificate(why x509.InvalidReason, detail string) error {
	return &tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Cert: &x509.Certificate{}, Reason: why, Detail: detail}}
}

// unknownAuthority is what it says to a certificate by somebody who only has the name of an
// authority that this PC knows. That name is in the text, and here it is an address.
func unknownAuthority() error {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	otherKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	made := func(c, by *x509.Certificate, key *ecdsa.PrivateKey) *x509.Certificate {
		c.SerialNumber, c.NotAfter = big.NewInt(1), time.Now().Add(time.Hour)
		text, _ := x509.CreateCertificate(rand.Reader, c, by, &key.PublicKey, key)
		c, _ = x509.ParseCertificate(text)
		return c
	}
	authority := &x509.Certificate{Subject: pkix.Name{CommonName: "192.168.1.9"}, IsCA: true, BasicConstraintsValid: true}
	known := x509.NewCertPool()
	known.AddCert(made(authority, authority, key))
	_, err := made(&x509.Certificate{}, authority, otherKey).Verify(x509.VerifyOptions{Roots: known})
	return &tls.CertificateVerificationError{Err: err}
}

// socketTimeout is like the timeouts of packages net and net/http: errors.Is takes it for
// the end of a context.
type socketTimeout struct{}

func (socketTimeout) Error() string        { return "i/o timeout" }
func (socketTimeout) Is(target error) bool { return target == context.DeadlineExceeded }

// The maker keeps what it knows of the homepage, whatever becomes of the worker, and loads
// it again when it is old or used up.
func TestHomepageData(t *testing.T) {
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"it outlives the worker": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.host.workerEnds()
			w.wantToken(t, "after the worker has ended", "video", false)
			w.host.fails["run 2.2"] = errWorkerGone
			w.wantToken(t, "when the worker ends meanwhile", "video", true)
			w.wantWeb(t, "all", "homepage", "interpreter", "GenerateIT", "GenerateIT", "GenerateIT")
		},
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
		"the PC has slept": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.web.did = nil
			w.sleep(8 * time.Hour)
			w.wantToken(t, "after eight hours of sleep", "video", true)
			w.wantWeb(t, "after eight hours of sleep", "homepage", "GenerateIT")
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
				w.maker.LinkRefused(noneKept)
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
		"a refused link right after the start": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.maker.LinkRefused(noneKept)
			w.wantToken(t, "after the refusal", "video", true)
			if n := w.web.count("homepage"); n != 1 {
				t.Errorf("%d requests for the homepage within a minute, want one", n)
			}
			time.Sleep(time.Minute)
			w.wantToken(t, "a minute later", "video", true)
			if n := w.web.count("homepage"); n != 2 {
				t.Errorf("%d requests for the homepage, want two: the first one is still used up", n)
			}
		},
		"a link is refused while it loads": func(t *testing.T, w *world) {
			// What was refused came from an older homepage.
			w.web.takes["homepage"] = 2 * time.Second
			done := beside(t, func() { w.wantToken(t, "the mint", "video", false) })
			time.Sleep(time.Second)
			w.maker.LinkRefused(noneKept)
			<-done
			time.Sleep(time.Minute)
			w.wantToken(t, "the next mint", "video", false)
			if n := w.web.count("homepage"); n != 1 {
				t.Errorf("%d requests for the homepage, want one", n)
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
			names := []string{"a", "a", "b", "a"}
			w.web.homepage = func(n int) string { return homepageWith(n, names[n-1]) }
			for i, name := range names {
				w.wantToken(t, "homepage "+fmt.Sprint(i+1), "video", true)
				if _, page := w.host.open(t); page.interpreter != "SECRET script "+name {
					t.Errorf("with homepage %d BotGuard gets %q, want script %s", i+1, page.interpreter, name)
				}
				w.sleep(3 * time.Hour)
			}
			w.wantWeb(t, "all", "homepage", "interpreter", "GenerateIT", "homepage", "GenerateIT",
				"homepage", "interpreter", "GenerateIT", "homepage", "interpreter", "GenerateIT")
		},
		"the rest of the page can go": func(t *testing.T, w *world) {
			w.web.homepage = func(n int) string { return homepageWith(n, "a") + strings.Repeat(" ", 1<<20) }
			w.wantToken(t, "a mint", "video", false)
			if _, page := w.host.open(t); cap(page.in.Ytcfg) > 2*len(page.in.Ytcfg) {
				t.Errorf("the %d bytes of ytcfg hold on to %d", len(page.in.Ytcfg), cap(page.in.Ytcfg))
			}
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

// When the homepage cannot be loaded, the last data serves whatever its age. But att/log
// cannot be taken with a challenge that is older than two hours.
func TestAFailedLoad(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(web *fakeWeb)
		took time.Duration // until the mint goes on
	}{
		"status 500":              {func(web *fakeWeb) { web.instead["homepage"] = status(500) }, 300 * time.Millisecond},
		"no connection":           {func(web *fakeWeb) { web.broken["homepage"] = brokenConnection() }, 0},
		"no answer":               {func(web *fakeWeb) { web.instead["homepage"] = never(false) }, 8 * time.Second},
		"an answer without end":   {func(web *fakeWeb) { web.instead["homepage"] = never(true) }, 8 * time.Second},
		"no challenge on it":      {func(web *fakeWeb) { web.instead["homepage"] = text("<html>") }, 300 * time.Millisecond},
		"a captcha":               {func(web *fakeWeb) { web.instead["homepage"] = redirect("https://www.google.com/sorry/index") }, 300 * time.Millisecond},
		"no script":               {func(web *fakeWeb) { web.instead["interpreter"] = status(404) }, 400 * time.Millisecond},
		"an empty script":         {func(web *fakeWeb) { web.instead["interpreter"] = text("") }, 400 * time.Millisecond},
		"no answer to the script": {func(web *fakeWeb) { web.instead["interpreter"] = never(false) }, 10*time.Second + 300*time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.web.homepage = func(n int) string { return homepageWith(n, fmt.Sprint(n)) }
				w.wantToken(t, "the first mint", "video", false)
				w.host.takes["open"] = 0
				w.sleep(30 * time.Hour)
				c.set(w.web)
				w.host.did, w.web.did = nil, nil
				start := time.Now()
				w.wantToken(t, "after the failed load", "video", false)
				if took, want := time.Since(start), c.took+310*time.Millisecond; took != want {
					t.Errorf("the mint takes %v, want %v", took, want)
				}
				w.wantHost(t, "after the failed load", "close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2")
				if _, page := w.host.open(t); page.interpreter != "SECRET script 1" {
					t.Errorf("BotGuard gets %q with the last homepage, want that one's script", page.interpreter)
				}

				// att/log has to stay away from data that is this old.
				w.web.instead["GenerateIT"] = status(503)
				w.web.did = nil
				w.wantNoToken(t, "without GenerateIT", true)
				w.wantWeb(t, "without GenerateIT", "GenerateIT")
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
			w.maker.LinkRefused(noneKept)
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
// caller's: the watch in package ythelper would not count it, and nobody would be told.
func TestNoHomepageAtAll(t *testing.T) {
	for name, c := range map[string]struct {
		set func(web *fakeWeb)
		why string
	}{
		"status 500":            {func(web *fakeWeb) { web.instead["homepage"] = status(500) }, "status 500"},
		"no answer":             {func(web *fakeWeb) { web.instead["homepage"] = never(false) }, "no answer within 8 s"},
		"an answer without end": {func(web *fakeWeb) { web.instead["homepage"] = never(true) }, "no answer within 8 s"},
		"a timeout below": {func(web *fakeWeb) {
			web.broken["homepage"] = &net.OpError{Op: "dial", Net: "tcp", Err: socketTimeout{}}
		}, "i/o timeout"},
		"no connection":       {func(web *fakeWeb) { web.broken["homepage"] = brokenConnection() }, syscall.ECONNRESET.Error()},
		"no such name":        {func(web *fakeWeb) { web.broken["homepage"] = noSuchName() }, "looked up"},
		"another certificate": {func(web *fakeWeb) { web.broken["homepage"] = otherCertificate() }, "certificate"},
		"a certificate for some addresses only": {func(web *fakeWeb) {
			web.broken["homepage"] = badCertificate(x509.CANotAuthorizedForThisName, `IP address "192.168.1.9" is not permitted by any constraint`)
		}, "not authorized to sign for this name"},
		"a certificate by nobody we know": {func(web *fakeWeb) { web.broken["homepage"] = unknownAuthority() }, "unknown authority"},
		"an expired certificate": {func(web *fakeWeb) { // or a clock that is wrong
			web.broken["homepage"] = badCertificate(x509.Expired, "current time 2026-12-29T10:00:00Z is after 2026-12-01T00:00:00Z")
		}, "expired or is not yet valid: current time 2026-12-29T10:00:00Z is after 2026-12-01T00:00:00Z"},
		"an expired certificate, as Windows says it": {func(web *fakeWeb) {
			web.broken["homepage"] = badCertificate(x509.Expired, "")
		}, "expired or is not yet valid"},
		"a proxy that is mistyped": {func(web *fakeWeb) {
			web.broken["homepage"] = &net.OpError{Op: "dial", Net: "tcp", Err: &net.AddrError{Err: "too many colons in address", Addr: "192.168.1.9:80:80"}}
		}, "too many colons in address"},
		"too many requests": {func(web *fakeWeb) { web.instead["homepage"] = status(429) }, "too many requests"},
		"a captcha": {func(web *fakeWeb) {
			web.instead["homepage"] = redirect("https://www.google.com/sorry/index?continue=x")
		}, "captcha"},
		"the consent page":   {func(web *fakeWeb) { web.instead["homepage"] = redirect("https://consent.youtube.com/m?continue=x") }, "consent.youtube.com"},
		"no challenge on it": {func(web *fakeWeb) { web.instead["homepage"] = text("<html>") }, "ytcfg"},
		"too large":          {func(web *fakeWeb) { web.instead["homepage"] = text(homepageWith(1, "a") + strings.Repeat(" ", 4<<20)) }, "larger than 4 MB"},
		"no script":          {func(web *fakeWeb) { web.instead["interpreter"] = status(404) }, "status 404"},
		"no answer to it":    {func(web *fakeWeb) { web.instead["interpreter"] = never(false) }, "no answer within 10 s"},
		"a script too large": {func(web *fakeWeb) { web.instead["interpreter"] = text(strings.Repeat(" ", 20<<20+1)) }, "larger than 20 MB"},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				c.set(w.web)
				start := time.Now()
				err := w.wantNoToken(t, "a mint", false)
				if text := err.Error(); !strings.HasPrefix(text, "YouTube's homepage could not be read: ") || !strings.Contains(text, c.why) {
					t.Errorf("the error is %q, want the homepage and %q in it", text, c.why)
				} else if strings.Count(text, "homepage could not be read") != 1 || strings.HasSuffix(text, " ") {
					t.Errorf("the error is %q, want each thing said once, and no loose end", text)
				}
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					t.Errorf("%v looks as if the caller's time were over", err)
				}
				w.wantHost(t, "a mint", "open 1.1", "close 1.1")

				// Until the next load may begin, that is known without opening a page.
				if time.Since(start) > 10*time.Second {
					return
				}
				time.Sleep(time.Until(start.Add(10*time.Second - time.Millisecond)))
				again := time.Now()
				if next := w.wantNoToken(t, "right after it", false); next.Error() != err.Error() || time.Since(again) != 0 {
					t.Errorf("right after it the error is %q after %v, want %q at once", next, time.Since(again), err)
				}
				w.wantHost(t, "right after it")
			})
		})
	}
}

// A mint goes on with the last data when the homepage cannot be read. If it fails, that can be
// the reason, and nothing else would tell an operator. So the error says it, whatever else it
// says.
func TestAMintThatFailsWithOldData(t *testing.T) {
	captcha := redirect("https://www.google.com/sorry/index")
	for name, c := range map[string]struct {
		homepage http.HandlerFunc
		set      func(w *world) // after the first token, by page 1.1
		want     error          // for errors.Is; nil if there is nothing to find
		says     []string
	}{
		"no route gives an integrity token": {captcha, func(w *world) { w.web.noRoute(text("[]")) }, nil,
			[]string{"no integrity token by GenerateIT: the answer has none", "a captcha"}},
		"BotGuard takes too long": {status(503), func(w *world) {
			w.host.fails["run 1.2"] = wire.NewError(wire.KindTime, "asking BotGuard did not finish")
		}, nil, []string{"asking BotGuard did not finish", "status 503"}},
		"the workers end": {never(false), func(w *world) {
			w.host.fails["run 1.2"], w.host.fails["run 2.1"] = errWorkerGone, errWorkerGone
		}, jshost.ErrGone, []string{"exit status 2", "no answer within 8 s"}},
		"no worker can be started": {captcha, func(w *world) {
			w.host.fails["open 1.2"] = fmt.Errorf("%w: exit status 1", jshost.ErrUnavailable)
		}, jshost.ErrUnavailable, []string{"exit status 1", "a captcha"}},
		"Moombox closes": {captcha, func(w *world) { w.host.fails["run 1.2"] = jshost.ErrClosed }, jshost.ErrClosed, []string{"a captcha"}},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.wantToken(t, "the first mint", "video", false)
				w.sleep(48 * time.Hour)
				w.web.instead["homepage"] = c.homepage
				w.host.takes["open"] = time.Second // so the load is over before anything else goes wrong
				c.set(w)
				err := w.wantNoToken(t, "without a homepage", true)
				if !strings.HasPrefix(err.Error(), "YouTube's homepage could not be read: ") {
					t.Errorf("the error is %q, want the homepage first: the end can be cut off", err)
				}
				for _, part := range append(c.says, "homepage could not be read") {
					if strings.Count(err.Error(), part) != 1 {
						t.Errorf("the error is %q, want %q in it, once", err, part)
					}
				}
				if c.want != nil && !errors.Is(err, c.want) {
					t.Errorf("errors.Is does not find %v in %v", c.want, err)
				}
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					t.Errorf("%v looks as if the caller's time were over", err)
				}

				// A load that goes well ends that, whatever else goes wrong.
				clear(w.web.instead)
				w.sleep(time.Hour)
				w.wantToken(t, "when YouTube answers again", "video", true)
				w.web.noRoute(status(500))
				if err := w.wantNoToken(t, "without a route", true); strings.Contains(err.Error(), "homepage") {
					t.Errorf("the error is %q, but nothing is wrong with the homepage", err)
				}
			})
		})
	}
	t.Run("the next load is under way", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.sleep(3 * time.Hour)
			w.web.instead["homepage"] = status(500)
			w.wantToken(t, "with a homepage that cannot be read", "video", true)
			clear(w.web.instead)
			w.sleep(9 * time.Hour)
			w.host.fails["open 1.3"] = fmt.Errorf("%w: exit status 1", jshost.ErrUnavailable)
			err := w.wantNoToken(t, "nine hours later, without a worker", true)
			if !errors.Is(err, jshost.ErrUnavailable) || strings.Contains(err.Error(), "homepage") {
				t.Errorf("the error is %q, want the worker in it, and nothing that is nine hours old", err)
			}
		})
	})
	t.Run("the caller leaves", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.sleep(48 * time.Hour)
			w.web.instead["homepage"] = captcha
			w.host.takes["run"] = 5 * time.Second
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, err := w.maker.Mint(ctx, "video", true); err != context.DeadlineExceeded {
				t.Errorf("Mint gives %v, want nothing but the context's error", err)
			}
		})
	})
}

// YouTube answers too many requests for its homepage with a captcha, and then for everybody
// behind the same address.
func TestHowOftenTheHomepageIsLoaded(t *testing.T) {
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"without any data": func(t *testing.T, w *world) {
			w.web.instead["homepage"] = status(500)
			start := time.Now()
			for time.Since(start) < time.Minute {
				w.wantNoToken(t, "a mint", false)
				time.Sleep(time.Second)
			}
			if n := w.web.count("homepage"); n != 6 {
				t.Errorf("%d requests in a minute, want six", n)
			}
			time.Sleep(10 * time.Second)
			w.web.instead["homepage"] = status(404)
			if err := w.wantNoToken(t, "another failure", false); !strings.Contains(err.Error(), "status 404") {
				t.Errorf("the error is %q, want the reason of the last failure", err)
			}
			clear(w.web.instead)
			time.Sleep(10 * time.Second)
			w.wantToken(t, "when YouTube answers again", "video", false)
		},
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
		"too many requests, without data": func(t *testing.T, w *world) {
			w.web.instead["homepage"] = status(429)
			w.wantNoToken(t, "the refusal", false)
			clear(w.web.instead)
			w.wantPause(t, 10*time.Minute, func() { w.maker.PlayerURL(t.Context()) })
			w.wantToken(t, "after the pause", "video", false)
		},
		"a captcha for the script": func(t *testing.T, w *world) {
			// It is as much a warning as the one for the page.
			w.web.instead["interpreter"] = redirect("/sorry/index")
			w.wantNoToken(t, "the captcha", false)
			clear(w.web.instead)
			w.wantPause(t, 10*time.Minute, func() { w.maker.PlayerURL(t.Context()) })
		},
		"a captcha for a route": func(t *testing.T, w *world) {
			// That says nothing about the homepage.
			w.web.instead["GenerateIT"] = status(429)
			w.wantToken(t, "the refusal", "video", false)
			clear(w.web.instead)
			w.maker.LinkRefused(noneKept)
			time.Sleep(time.Minute)
			w.web.did = nil
			w.wantToken(t, "a minute later", "video", false)
			w.wantWeb(t, "a minute later", "homepage", "att/log")
		},
		"the PC sleeps through the pause": func(t *testing.T, w *world) {
			w.web.instead["homepage"] = status(429)
			w.wantNoToken(t, "the refusal", false)
			clear(w.web.instead)
			w.sleep(10 * time.Minute)
			w.wantToken(t, "after it", "video", false)
		},
	})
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

// A load belongs to nobody. Whoever needs the homepage waits for the one that is under way.
func TestALoadIsShared(t *testing.T) {
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"its first caller leaves": func(t *testing.T, w *world) {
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
		},
		"it is slow": func(t *testing.T, w *world) {
			w.web.takes["homepage"], w.web.takes["interpreter"] = 7*time.Second, 9*time.Second
			first := beside(t, func() { w.wantToken(t, "the first caller", "video", false) })
			time.Sleep(12 * time.Second) // after ten another one could begin
			if _, err := w.maker.PlayerURL(t.Context()); err != nil {
				t.Errorf("PlayerURL gives %v", err)
			}
			<-first
			w.wantWeb(t, "both", "homepage", "interpreter", "GenerateIT")
		},
	})
}

// When a mint fails for good, and the homepage or Google's script may be the reason, the next
// one gets both of them anew. Otherwise a bad homepage would cost all tokens for two hours,
// and a bad copy of the script for as long as Google does not give it another address.
func TestAHomepageThatMayBeToBlame(t *testing.T) {
	noFunction := wire.NewError(wire.KindScript, "no token function")
	tooLong := wire.NewError(wire.KindTime, "asking BotGuard did not finish")
	notOpen := wire.NewError(wire.KindNotLoaded, "the page is not open")
	noAnswer := func(web *fakeWeb) { web.instead["GenerateIT"] = status(500) }
	for name, c := range map[string]struct {
		fails   map[string]error
		web     func(web *fakeWeb) // nil: it answers
		limit   time.Duration      // of the caller; 0: none
		blamed  bool
		succeed bool
	}{
		"BotGuard gives no function, twice":  {fails: map[string]error{"run 1.1": noFunction, "run 1.2": noFunction}, blamed: true},
		"BotGuard takes too long":            {fails: map[string]error{"run 1.1": tooLong}, blamed: true},
		"the function gives no token, twice": {fails: map[string]error{"token 1.1": noFunction, "token 1.2": noFunction}, blamed: true},
		"the token takes too much memory":    {fails: map[string]error{"token 1.1": wire.NewError(wire.KindMemory, "too much memory")}, blamed: true},
		"neither route gives a token":        {web: func(web *fakeWeb) { web.noRoute(status(500)) }, blamed: true},
		"one route fails, and then BotGuard": {fails: map[string]error{"run 1.2": tooLong}, web: noAnswer, blamed: true},
		"the only route gives none": {web: func(web *fakeWeb) {
			web.homepage = func(n int) string { return strings.Replace(homepageWith(n, "a"), `"challenge"`, `"other"`, 1) }
			noAnswer(web)
		}, blamed: true},

		"BotGuard ends the worker, twice":     {fails: map[string]error{"run 1.1": errWorkerGone, "run 2.1": errWorkerGone}, blamed: true},
		"the token ends it, twice":            {fails: map[string]error{"token 1.1": errWorkerGone, "token 2.1": errWorkerGone}, blamed: true},
		"one route fails, and BotGuard twice": {fails: map[string]error{"run 1.2": errWorkerGone, "run 2.1": errWorkerGone}, web: noAnswer, blamed: true},

		"the second attempt works":            {fails: map[string]error{"run 1.1": noFunction}, succeed: true},
		"the other route works":               {web: noAnswer, succeed: true},
		"the worker ends once":                {fails: map[string]error{"run 1.1": errWorkerGone, "run 2.1": notOpen}},
		"the second worker ends":              {fails: map[string]error{"run 1.1": notOpen, "run 1.2": errWorkerGone}},
		"it ends once, and then cannot start": {fails: map[string]error{"run 1.1": errWorkerGone, "open 2.1": fmt.Errorf("%w: exit status 1", jshost.ErrUnavailable)}},
		"it ends while pages open, twice":     {fails: map[string]error{"open 1.1": errWorkerGone, "open 2.1": errWorkerGone}},
		"the page is closed, twice":           {fails: map[string]error{"run 1.1": notOpen, "run 1.2": notOpen}},
		"the page does not open":              {fails: map[string]error{"open 1.1": noFunction}},
		"no worker can be started":            {fails: map[string]error{"open 1.1": fmt.Errorf("%w: exit status 1", jshost.ErrUnavailable)}},
		"Moombox closes":                      {fails: map[string]error{"run 1.1": jshost.ErrClosed}},
		"the caller leaves":                   {limit: 500 * time.Millisecond}, // while BotGuard runs
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				if c.fails != nil {
					w.host.fails = c.fails
				}
				if c.web != nil {
					c.web(w.web)
				}
				start := time.Now()
				ctx, cancel := t.Context(), context.CancelFunc(func() {})
				if c.limit > 0 {
					ctx, cancel = context.WithTimeout(ctx, c.limit)
				}
				defer cancel()
				if _, err := w.maker.Mint(ctx, "video", false); (err == nil) != c.succeed {
					t.Errorf("Mint gives %v, want success: %v", err, c.succeed)
				}
				w.settle(time.Second)
				w.host.fails = map[string]error{}
				clear(w.web.instead)

				w.wantToken(t, "right after it", "video", true)
				if n := w.web.count("homepage"); n != 1 {
					t.Errorf("%d requests for the homepage within a minute, want one", n)
				}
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
	t.Run("Google's script was something else", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.web.instead["interpreter"] = text("<html>")
			w.wantNoToken(t, "with the page of a filter", false)
			w.settle(time.Minute)

			// That is not forgotten when the next loads fail. Their callers have left before
			// BotGuard could fail once more.
			for what, answer := range map[string]http.HandlerFunc{"homepage": status(500), "interpreter": status(404)} {
				clear(w.web.instead)
				w.web.instead[what] = answer
				ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
				if _, err := w.maker.Mint(ctx, "video", false); err != context.DeadlineExceeded {
					t.Errorf("without the %s Mint gives %v, want the context's error", what, err)
				}
				cancel()
				w.settle(time.Minute)
			}
			clear(w.web.instead)
			w.wantToken(t, "with Google's script", "video", false)
			if n := w.web.count("homepage"); n != 4 {
				t.Errorf("%d requests for the homepage, want four", n)
			}

			n := w.web.count("interpreter")
			w.sleep(3 * time.Hour)
			w.wantToken(t, "with the next homepage", "video", true)
			if again := w.web.count("interpreter") - n; again != 0 {
				t.Errorf("%d requests for a script that is good, want none", again)
			}
		})
	})
	t.Run("a newer one has come", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			start := time.Now()
			w.wantToken(t, "the first mint", "video", false)
			w.sleep(2*time.Hour - time.Second - time.Since(start))
			w.host.takes["run"] = 5 * time.Second
			w.host.fails["run 1.2"] = tooLong
			done := beside(t, func() { // with a homepage that is just good enough
				if token, err := w.maker.Mint(t.Context(), "video", true); err == nil {
					t.Errorf("Mint gives %q, want an error", token)
				}
			})
			time.Sleep(3 * time.Second)
			if url, err := w.maker.PlayerURL(t.Context()); err != nil || !strings.Contains(url, "/player/2/") {
				t.Errorf("PlayerURL gives %q, %v, want the player of homepage 2", url, err)
			}
			<-done
			time.Sleep(time.Minute)
			w.wantToken(t, "the next mint", "video", false)
			if n := w.web.count("homepage"); n != 2 {
				t.Errorf("%d requests for the homepage, want two: nothing is wrong with the second one", n)
			}
		})
	})
}

// The address of the current player comes from the homepage. A refused link says nothing
// about it.
func TestPlayerURL(t *testing.T) {
	player := func(t *testing.T, w *world, when string, n int) {
		t.Helper()
		if url, err := w.maker.PlayerURL(t.Context()); err != nil || url != fmt.Sprintf("https://www.youtube.com/s/player/%d/base.js", n) {
			t.Errorf("%s: PlayerURL gives %q, %v, want the player of homepage %d", when, url, err, n)
		}
	}
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"its age": func(t *testing.T, w *world) {
			start := time.Now()
			player(t, w, "at first", 1)
			w.maker.LinkRefused(noneKept)
			w.sleep(2*time.Hour - time.Since(start))
			player(t, w, "after two hours and a refused link", 1)
			w.sleep(time.Second)
			player(t, w, "after more than two hours", 2)
			w.wantToken(t, "a mint", "video", false)
			w.wantWeb(t, "all", "homepage", "interpreter", "homepage", "GenerateIT")
			w.wantHost(t, "all", "open 1.1", "run 1.1 homepage 2", "token 1.1")
		},
		"a failed load": func(t *testing.T, w *world) {
			w.web.instead["homepage"] = status(500)
			if url, err := w.maker.PlayerURL(t.Context()); err == nil || !strings.Contains(err.Error(), "YouTube's homepage could not be read: status 500") {
				t.Errorf("without any data PlayerURL gives %q, %v, want why there is none", url, err)
			}
			clear(w.web.instead)
			time.Sleep(10 * time.Second)
			player(t, w, "when YouTube answers again", 2)
			w.web.instead["homepage"] = status(500)
			w.sleep(30 * time.Hour)
			player(t, w, "after a failed load", 2)
		},
		"no player": func(t *testing.T, w *world) {
			w.web.homepage = func(n int) string { return strings.Replace(homepageWith(n, "a"), "PLAYER_JS_URL", "OTHER", 1) }
			if url, err := w.maker.PlayerURL(t.Context()); err == nil {
				t.Errorf("PlayerURL gives %q for a homepage that names no player, want an error", url)
			}
			w.wantToken(t, "a mint", "video", false) // which does not need it
		},
	})
}

// A mistake of Moombox's own in a load must not leave anybody waiting.
func TestAPanicInALoad(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.log.errors = 1
		w.web.panics = "homepage"
		if err := w.wantNoToken(t, "a mint", false); !strings.HasPrefix(err.Error(), "YouTube's homepage could not be read: ") {
			t.Errorf("the error is %v, want that the homepage could not be read", err)
		}
		if w.log.errors != 0 {
			t.Error("the panic is not in the log")
		}
		w.web.panics = ""
		time.Sleep(10 * time.Second)
		w.wantToken(t, "the next load", "video", false)
	})
}
