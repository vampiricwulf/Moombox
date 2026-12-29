package potoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// A route that gives no integrity token is followed by the other, on a page of its own.
func TestRoutes(t *testing.T) {
	const both = "GenerateIT att/log"
	good := map[string]string{"GenerateIT": `["SECRET",3600]`, "att/log": `{"integrityToken":{"integrityToken":"SECRET"}}`}
	for name, set := range map[string]func(web *fakeWeb, r string){
		"an error":                func(web *fakeWeb, r string) { web.instead[r] = status(500) },
		"too many requests":       func(web *fakeWeb, r string) { web.instead[r] = status(429) },
		"a redirect":              func(web *fakeWeb, r string) { web.instead[r] = redirect("/") },
		"no connection":           func(web *fakeWeb, r string) { web.broken[r] = brokenConnection() },
		"no answer":               func(web *fakeWeb, r string) { web.instead[r] = never(false) },
		"an answer without end":   func(web *fakeWeb, r string) { web.instead[r] = never(true) },
		"an empty answer":         func(web *fakeWeb, r string) { web.instead[r] = text("") },
		"no JSON":                 func(web *fakeWeb, r string) { web.instead[r] = text("<html>") },
		"an empty list":           func(web *fakeWeb, r string) { web.instead[r] = text("[]") },
		"an empty object":         func(web *fakeWeb, r string) { web.instead[r] = text("{}") },
		"only the fallback token": func(web *fakeWeb, r string) { web.instead[r] = text(`[null,3600,100,"SECRET fallback"]`) },
		"an empty token": func(web *fakeWeb, r string) {
			web.instead[r] = text(`{"integrityToken":{"integrityToken":"","estimatedTtlSecs":3600}}`)
		},
		"a number for a token": func(web *fakeWeb, r string) { web.instead[r] = text(`[7,3600]`) },
		"another status":       func(web *fakeWeb, r string) { web.instead[r] = fails(203, good[r]) },
		"too large":            func(web *fakeWeb, r string) { web.instead[r] = text(good[r] + strings.Repeat(" ", 1<<20)) },
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				// GenerateIT is the usual one.
				set(w.web, "GenerateIT")
				w.wantToken(t, "without GenerateIT", "video", false)
				w.wantHost(t, "without GenerateIT", "open 1.1", "run 1.1 homepage 1", "close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2")
				w.wantWeb(t, "without GenerateIT", "homepage", "interpreter", "GenerateIT", "att/log")

				// When it is the turn of att/log, it is the other way round.
				w.web.instead, w.web.broken = map[string]http.HandlerFunc{}, map[string]error{}
				w.wantToken(t, "with both", "video", true)
				w.wantWeb(t, "with both", "GenerateIT")
				set(w.web, "att/log")
				w.maker.LinkRefused()
				w.wantToken(t, "without att/log", "video", true)
				w.wantWeb(t, "without att/log", "att/log", "GenerateIT")
				w.host.did = nil

				// And each of them has one try.
				set(w.web, "GenerateIT")
				err := w.wantNoToken(t, "without both", true)
				if got := strings.Join(w.web.did, " "); got != both {
					t.Errorf("without both: requests for %q, want %q", got, both)
				}
				w.wantHost(t, "without both", "close 1.5", "open 1.6", "run 1.6 homepage 1", "close 1.6", "open 1.7", "run 1.7 homepage 1", "close 1.7")
				if !strings.Contains(err.Error(), "GenerateIT") || !strings.Contains(err.Error(), "att/log") {
					t.Errorf("the error is %q, want both routes in it", err)
				}
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					t.Errorf("%v looks as if the caller's time were over", err)
				}
			})
		})
	}
}

// The error of a mint whose routes do not answer is about them. If it looked like the end of
// the caller's context, the watch in package ythelper would not count it.
func TestAnExchangeThatNeverAnswers(t *testing.T) {
	for name, begins := range map[string]bool{"no answer": false, "an answer without end": true} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.wantToken(t, "a mint", "video", false)
				w.web.noRoute(never(begins))
				w.host.takes = nil
				start := time.Now()
				err := w.wantNoToken(t, "without an answer", true)
				if took := time.Since(start); took != 2*10*time.Second {
					t.Errorf("Mint gives up after %v, want 10 s for each route", took)
				}
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					t.Errorf("%v looks as if the caller's time were over", err)
				}
				if strings.Count(err.Error(), "no answer within 10 s") != 2 {
					t.Errorf("the error is %q, want the time limit of both routes in it", err)
				}
			})
		})
	}
}

// What the two routes ask BotGuard for and send to Google and YouTube.
func TestWhatAttLogGets(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.web.instead["GenerateIT"] = status(500)
		w.wantToken(t, "a mint", "video", false)

		_, page := w.host.open(t)
		const challenge, engagement = "c=SECRET challenge 1&t=7200", "ENGAGEMENT_TYPE_INTEGRITY_GENERATION"
		if want := map[string]any{"c": challenge, "e": engagement}; !reflect.DeepEqual(parsed(t, page.in.Binding), want) {
			t.Errorf("BotGuard's answer is for %s, want %v", page.in.Binding, want)
		}
		if want := map[string]any{
			"context": map[string]any{"client": map[string]any{
				"clientName": "WEB", "clientVersion": "2.1", "visitorData": "SECRET visitor 1", "platform": "DESKTOP", "hl": "en", "gl": "US",
			}},
			"challenge":            challenge,
			"engagementType":       engagement,
			"webResponse":          page.answer,
			"returnIntegrityToken": true,
		}; !reflect.DeepEqual(parsed(t, w.web.last["att/log"].body), want) {
			t.Errorf("att/log gets %s, want %v", w.web.last["att/log"].body, want)
		}
	})
}

func parsed(t *testing.T, text []byte) (v any) {
	t.Helper()
	if err := json.Unmarshal(text, &v); err != nil {
		t.Errorf("%q is no JSON: %v", text, err)
	}
	return v
}

// After a refused link the next integrity token comes by the other route than the last one,
// if a token was made a short time before. All others come by GenerateIT.
func TestWhoseTurnItIs(t *testing.T) {
	// fresh makes a token and checks by which routes the maker tries to get there.
	fresh := func(t *testing.T, w *world, when string, want ...string) {
		t.Helper()
		w.web.did = nil
		w.wantToken(t, when, "video", true)
		w.web.did = slices.DeleteFunc(w.web.did, func(what string) bool { return what == "homepage" || what == "interpreter" })
		w.wantWeb(t, when, want...)
	}
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"one refusal after the other": func(t *testing.T, w *world) {
			fresh(t, w, "at first", "GenerateIT")
			w.maker.LinkRefused()
			fresh(t, w, "after a refusal", "att/log")
			fresh(t, w, "after that", "GenerateIT")
			w.maker.LinkRefused()
			fresh(t, w, "after another refusal", "att/log")
			w.maker.LinkRefused()
			fresh(t, w, "after a refusal of att/log's", "GenerateIT")
			fresh(t, w, "after that", "GenerateIT")
		},
		"several refusals are one": func(t *testing.T, w *world) {
			fresh(t, w, "at first", "GenerateIT")
			w.maker.LinkRefused()
			w.maker.LinkRefused()
			w.maker.Drop()
			fresh(t, w, "after two refusals", "att/log")
			fresh(t, w, "after that", "GenerateIT")
		},
		"it does not take a fresh token": func(t *testing.T, w *world) {
			fresh(t, w, "at first", "GenerateIT")
			w.maker.LinkRefused()
			w.web.did = nil
			w.wantToken(t, "an ordinary mint after the refusal", "video", false)
			w.wantWeb(t, "an ordinary mint after the refusal", "att/log")
		},
		"ten minutes": func(t *testing.T, w *world) {
			fresh(t, w, "at first", "GenerateIT")
			w.sleep(5 * time.Minute)
			w.wantToken(t, "a token from the same page", "visitor", false)
			w.sleep(10*time.Minute - time.Second)
			w.maker.LinkRefused()
			fresh(t, w, "after a refusal within ten minutes of the last token", "att/log")
			w.sleep(10*time.Minute + time.Second)
			w.maker.LinkRefused()
			fresh(t, w, "after a later one", "GenerateIT")
		},
		"before the first token": func(t *testing.T, w *world) {
			w.maker.LinkRefused()
			fresh(t, w, "the first", "GenerateIT")
		},
		"dropping the page": func(t *testing.T, w *world) {
			fresh(t, w, "at first", "GenerateIT")
			w.maker.Drop()
			fresh(t, w, "after Drop", "GenerateIT")
		},
		"the other route has failed": func(t *testing.T, w *world) {
			w.web.instead["GenerateIT"] = status(500)
			fresh(t, w, "at first", "GenerateIT", "att/log")
			clear(w.web.instead)
			w.maker.LinkRefused()
			fresh(t, w, "after a refusal of att/log's", "GenerateIT")
		},
		"a mint without a token does not count": func(t *testing.T, w *world) {
			fresh(t, w, "at first", "GenerateIT")
			w.maker.LinkRefused()
			w.web.noRoute(status(500))
			w.wantNoToken(t, "after a refusal", true)
			clear(w.web.instead)
			fresh(t, w, "the next one", "att/log")
			fresh(t, w, "after that", "GenerateIT")
		},
		"a refusal while a mint is at work": func(t *testing.T, w *world) {
			fresh(t, w, "at first", "GenerateIT")
			w.host.takes["run"] = 2 * time.Second
			done := beside(t, func() { w.wantToken(t, "the mint", "video", true) })
			time.Sleep(time.Second)
			w.maker.LinkRefused()
			<-done
			fresh(t, w, "after it", "att/log")
			fresh(t, w, "after that", "GenerateIT")
		},
		"a refusal while the other route is at work": func(t *testing.T, w *world) {
			// What was refused came by GenerateIT, like the token before, so that is still in doubt.
			fresh(t, w, "at first", "GenerateIT")
			w.maker.LinkRefused()
			w.host.takes["run"] = 2 * time.Second
			w.web.did = nil
			done := beside(t, func() { w.wantToken(t, "the mint", "video", true) })
			time.Sleep(time.Second)
			w.maker.LinkRefused()
			<-done
			w.wantWeb(t, "the mint", "att/log")
			fresh(t, w, "after it", "att/log")
			fresh(t, w, "after that", "GenerateIT")
		},
		"a page that is lost after the answer": func(t *testing.T, w *world) {
			fresh(t, w, "at first", "GenerateIT")
			w.maker.LinkRefused()
			w.host.fails["token 1.2"] = errWorkerGone
			fresh(t, w, "after a refusal", "att/log", "GenerateIT") // att/log had its turn
		},
		"a homepage without a challenge": func(t *testing.T, w *world) {
			w.web.homepage = func(n int) string { return strings.Replace(homepageWith(n, "a"), `"challenge"`, `"other"`, 1) }
			fresh(t, w, "at first", "GenerateIT")
			w.maker.LinkRefused()
			fresh(t, w, "after a refusal", "GenerateIT")
			w.web.instead["GenerateIT"] = status(500)
			w.web.did = nil
			w.wantNoToken(t, "without GenerateIT", true)
			w.wantWeb(t, "without GenerateIT", "GenerateIT")
		},
	})
}

// Only a route's own failure brings the other one in. When the worker is the trouble, the
// mint starts over with the same one, and when the caller has left, not at all. Taken
// together a mint opens three pages at most.
func TestTheOtherRouteIsNoWayOut(t *testing.T) {
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"the worker ends": func(t *testing.T, w *world) {
			w.host.fails["run 1.1"] = errWorkerGone
			w.wantToken(t, "a mint", "video", false)
			w.wantWeb(t, "a mint", "homepage", "interpreter", "GenerateIT")
		},
		"the caller leaves": func(t *testing.T, w *world) {
			w.web.takes["GenerateIT"] = 5 * time.Second
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, err := w.maker.Mint(ctx, "video", false); err != context.DeadlineExceeded {
				t.Errorf("Mint gives %v, want the context's error", err)
			}
			w.wantWeb(t, "a mint", "homepage", "interpreter", "GenerateIT")
			w.wantHost(t, "a mint", "open 1.1", "run 1.1 homepage 1", "close 1.1")
		},
		"both": func(t *testing.T, w *world) {
			w.web.instead["GenerateIT"] = status(500)
			w.host.fails["run 1.2"] = errWorkerGone
			w.wantToken(t, "a mint", "video", false)
			w.wantHost(t, "a mint", "open 1.1", "run 1.1 homepage 1", "close 1.1",
				"open 1.2", "run 1.2 homepage 1", "open 2.1", "run 2.1 homepage 1", "token 2.1")
			w.wantWeb(t, "a mint", "homepage", "interpreter", "GenerateIT", "att/log")
		},
		"both, the other way round": func(t *testing.T, w *world) {
			w.web.instead["GenerateIT"] = status(500)
			w.host.fails["run 1.1"] = errWorkerGone
			w.wantToken(t, "a mint", "video", false)
			w.wantHost(t, "a mint", "open 1.1", "run 1.1 homepage 1",
				"open 2.1", "run 2.1 homepage 1", "close 2.1", "open 2.2", "run 2.2 homepage 1", "token 2.2")
		},
		"both, and then a third thing": func(t *testing.T, w *world) {
			w.web.instead["GenerateIT"] = status(500)
			w.host.fails["run 1.2"] = errWorkerGone
			w.host.fails["run 2.1"] = wire.NewError(wire.KindScript, "no token function")
			err := w.wantNoToken(t, "a mint", false)
			if !strings.Contains(err.Error(), "GenerateIT") || !strings.Contains(err.Error(), "no token function") {
				t.Errorf("the error is %q, want both reasons in it", err)
			}
			w.wantHost(t, "a mint", "open 1.1", "run 1.1 homepage 1", "close 1.1",
				"open 1.2", "run 1.2 homepage 1", "open 2.1", "run 2.1 homepage 1")
		},
		"no worker for the second page": func(t *testing.T, w *world) {
			w.web.instead["GenerateIT"] = status(500)
			w.host.fails["open 1.2"] = fmt.Errorf("%w: exit status 1", jshost.ErrUnavailable)
			if err := w.wantNoToken(t, "a mint", false); !errors.Is(err, jshost.ErrUnavailable) {
				t.Errorf("the error is %v, want jshost.ErrUnavailable in it", err)
			}
		},
	})
}

// Google and YouTube see one client in all four requests, and it does not say that it is a
// browser which the page is not. These are the headers with which YouTube accepted the
// tokens.
func TestIdentity(t *testing.T) {
	const userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36(KHTML, like Gecko)"
	want := map[string]map[string]string{
		"homepage": {
			"Accept": "*/*", "Accept-Language": "en-US,en;q=0.7", "Cookie": "PREF=hl=en&tz=UTC; SOCS=CAI",
		},
		"interpreter": {},
		"GenerateIT": {
			"Content-Type": "application/json+protobuf", "X-User-Agent": "grpc-web-javascript/0.1",
			"X-Goog-Api-Key": "AIzaSyDyT5W0Jh49F30Pqqtyfdf7pDLFKLJoAnw",
		},
		"att/log": {
			"Content-Type": "application/json", "Origin": "https://www.youtube.com", "Referer": "https://www.youtube.com/",
			"X-Goog-Visitor-Id": "SECRET visitor 1", "X-Youtube-Client-Name": "1", "X-Youtube-Client-Version": "2.1",
		},
	}
	inWorld(t, func(t *testing.T, w *world) {
		w.web.instead["GenerateIT"] = status(500)
		w.wantToken(t, "a mint", "video", false)
		for what, headers := range want {
			got := map[string]string{}
			for name, values := range w.web.last[what].header {
				got[name] = strings.Join(values, " and ")
			}
			for _, value := range got {
				if strings.Contains(value, "Chrome") || strings.Contains(value, "Firefox") || value == constants.UserAgents.Web {
					t.Errorf("%s: %q names a browser", what, value)
				}
			}
			headers["User-Agent"] = userAgent
			if !reflect.DeepEqual(got, headers) {
				t.Errorf("%s has the headers %q, want %q", what, got, headers)
			}
		}
	})
}

// The maker takes the connection of the client that it is given, which knows Moombox's
// proxy, and nothing else: no cookies, and no permission to go where a redirect leads.
func TestTheClient(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		jar, _ := cookiejar.New(nil)
		youTube, _ := url.Parse("https://www.youtube.com/")
		jar.SetCookies(youTube, []*http.Cookie{{Name: "SID", Value: "SECRET"}})
		given := &http.Client{Transport: w.web, Jar: jar, Timeout: time.Minute}
		w.maker = New(w.host, given, w.log)

		w.web.instead["homepage"] = func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Set-Cookie", "VISITOR=SECRET")
			fmt.Fprint(rw, homepageWith(1, "a"))
		}
		w.web.instead["GenerateIT"] = redirect("https://www.youtube.com/elsewhere") // the fake web would complain
		w.wantToken(t, "a mint", "video", false)
		for what, cookie := range map[string]string{"homepage": "PREF=hl=en&tz=UTC; SOCS=CAI", "interpreter": "", "GenerateIT": "", "att/log": ""} {
			if got := w.web.last[what].header.Get("Cookie"); got != cookie {
				t.Errorf("%s has the cookie %q, want %q", what, got, cookie)
			}
		}
		if given.Jar != jar || given.CheckRedirect != nil || given.Timeout != time.Minute || len(jar.Cookies(youTube)) != 1 {
			t.Errorf("the client that the maker was given has changed: %+v", given)
		}
	})
}
