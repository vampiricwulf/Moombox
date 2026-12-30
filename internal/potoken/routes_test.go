package potoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/jshost"
)

// A route that gives no integrity token is followed by the other, on a page of its own.
func TestRoutes(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"an error":                status(500),
		"a page of a filter":      text("<html>SECRET"),
		"an empty list":           text("[]"),
		"only the fallback token": text(`[null,3600,100,"SECRET fallback"]`), // Google does not believe BotGuard's answer
		"an empty token":          text(`{"integrityToken":{"integrityToken":"","estimatedTtlSecs":3600}}`),
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				// GenerateIT is the first one.
				w.web.instead["GenerateIT"] = answer
				w.wantToken(t, "without GenerateIT", "video", false)
				w.wantHost(t, "without GenerateIT", "open 1.1", "run 1.1 homepage 1", "close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2")
				w.wantWeb(t, "without GenerateIT", "homepage", "interpreter", "GenerateIT", "att/log")

				// Now att/log is the current one, and it is the other way round.
				clear(w.web.instead)
				w.web.instead["att/log"] = answer
				w.wantToken(t, "without att/log", "video", true)
				w.wantWeb(t, "without att/log", "att/log", "GenerateIT")

				// And each of them has one try.
				w.web.noRoute(answer)
				err := w.wantNoToken(t, "without both", true)
				w.wantWeb(t, "without both", "GenerateIT", "att/log")
				if !strings.Contains(err.Error(), "GenerateIT") || !strings.Contains(err.Error(), "att/log") {
					t.Errorf("the error is %q, want both routes in it", err)
				}

				// That neither gives one says nothing against the current one.
				clear(w.web.instead)
				w.wantToken(t, "when both work again", "video", true)
				w.wantWeb(t, "when both work again", "GenerateIT")
			})
		})
	}
}

// The other route has to have its turn before the caller's time is over, also when the first
// one never answers. Otherwise nobody would ever find out that the other one works. But a
// route that is the only one gets all of the time.
func TestTheTimeOfTheFirstRoute(t *testing.T) {
	// mint asks for a token for somebody who has 10 s, when nothing but the routes takes time.
	mint := func(t *testing.T, w *world, want time.Duration) {
		t.Helper()
		w.host.takes, w.web.did = nil, nil
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		start := time.Now()
		if _, err := w.maker.Mint(ctx, "video", true); err != nil || time.Since(start) != want {
			t.Errorf("Mint gives %v after %v, want a token after %v", err, time.Since(start), want)
		}
	}
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"the first one never answers": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.web.instead["GenerateIT"] = never(false)
			w.web.takes = map[string]time.Duration{"att/log": 4 * time.Second}
			mint(t, w, 9*time.Second)
			w.wantWeb(t, "the mint", "GenerateIT", "att/log")
		},
		"there is no other one": func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.web.instead["homepage"] = status(500)
			w.sleep(3 * time.Hour) // so the challenge is too old for att/log
			w.web.takes = map[string]time.Duration{"GenerateIT": 6 * time.Second}
			mint(t, w, 6*time.Second)
			w.wantWeb(t, "the mint", "homepage", "GenerateIT")
		},
	})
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

// New integrity tokens come by the current route. It changes when it gives none (TestRoutes),
// or when a refused link speaks against it, and stays otherwise.
func TestTheCurrentRoute(t *testing.T) {
	// fresh makes a token and checks by which routes the maker tries to get there.
	fresh := func(t *testing.T, w *world, when string, want ...string) (token string) {
		t.Helper()
		w.web.did = nil
		token = w.wantToken(t, when, "video", true)
		w.web.did = slices.DeleteFunc(w.web.did, func(what string) bool { return what == "homepage" || what == "interpreter" })
		w.wantWeb(t, when, want...)
		return token
	}
	tests := map[string]func(t *testing.T, w *world){
		"refused links": func(t *testing.T, w *world) {
			w.refused(fresh(t, w, "at first", "GenerateIT"), judged)
			fresh(t, w, "after a refusal", "att/log")
			w.refused(fresh(t, w, "after that", "att/log"), judged)
			fresh(t, w, "after a refusal of att/log's", "GenerateIT")
		},
		"it does not take a fresh token": func(t *testing.T, w *world) {
			w.refused(fresh(t, w, "at first", "GenerateIT"), judged)
			w.web.did = nil
			w.wantToken(t, "an ordinary mint after the refusal", "video", false)
			w.wantWeb(t, "an ordinary mint after the refusal", "att/log")
		},
		"several links with tokens by the route from before": func(t *testing.T, w *world) {
			// Whenever they are refused, they say nothing about the other one.
			var links []string
			for range 5 {
				links = append(links, fresh(t, w, "at first", "GenerateIT"))
			}
			for i, token := range links {
				w.refused(token, judged)
				fresh(t, w, fmt.Sprintf("after refusal %d", i+1), "att/log")
				w.sleep(time.Minute)
			}
		},
		"a token that it does not know": func(t *testing.T, w *world) {
			w.anyLinkRefused()
			fresh(t, w, "after the refusal", "GenerateIT")
		},
		"a token that the provider has kept as long as it may": func(t *testing.T, w *world) {
			token := fresh(t, w, "at first", "GenerateIT")
			w.sleep(bgutils.SessionCacheTTL + 4*time.Minute)
			fresh(t, w, "another one", "GenerateIT") // which makes it forget the oldest
			w.sleep(time.Minute)
			w.refused(token, 5*time.Minute)
			fresh(t, w, "after a refusal of the first", "att/log")
		},

		"a refusal while the page opens": func(t *testing.T, w *world) {
			token := fresh(t, w, "at first", "GenerateIT")
			w.host.takes["open"] = 2 * time.Second
			w.web.did = nil
			done := beside(t, func() { w.wantToken(t, "the mint", "video", true) })
			time.Sleep(time.Second)
			w.refused(token, judged)
			<-done
			w.wantWeb(t, "the mint", "att/log")
		},
		"a refusal while BotGuard runs": func(t *testing.T, w *world) {
			// Its answer is for the route that was refused, and so its token is one more by that.
			token := fresh(t, w, "at first", "GenerateIT")
			w.host.takes["run"] = 2 * time.Second
			w.web.did = nil
			var late string
			done := beside(t, func() { late = w.wantToken(t, "the mint", "video", true) })
			time.Sleep(time.Second)
			w.refused(token, judged)
			<-done
			w.wantWeb(t, "the mint", "GenerateIT")
			fresh(t, w, "the next one", "att/log") // the mint has not brought its route back
			w.sleep(judged)
			w.refused(late, judged)
			fresh(t, w, "after a refusal of its token", "att/log")
		},
		"a refusal while the held page makes a token": func(t *testing.T, w *world) {
			// Then the maker looks up where the refused one comes from while it notes that of the
			// new one. Without the lock that ends the program, and the race detector sees it.
			token := fresh(t, w, "at first", "GenerateIT")
			w.host.takes["token"] = 2 * time.Second
			done := beside(t, func() { w.wantToken(t, "the mint", "video", false) })
			time.Sleep(time.Second)
			w.refused(token, judged)
			<-done
			fresh(t, w, "after the refusal", "att/log")
		},

		"GenerateIT stands in for att/log": func(t *testing.T, w *world) {
			w.refused(fresh(t, w, "at first", "GenerateIT"), judged)
			fresh(t, w, "after a refusal", "att/log")
			w.sleep(3 * time.Hour)
			w.web.instead["homepage"] = status(500)
			standIn := fresh(t, w, "with a homepage that is too old", "GenerateIT")
			clear(w.web.instead)
			time.Sleep(time.Minute)
			fresh(t, w, "with a new one", "att/log")
			w.refused(standIn, judged)
			fresh(t, w, "after a refusal of GenerateIT's", "att/log")
		},
		"a homepage without a challenge": func(t *testing.T, w *world) {
			w.web.homepage = func(n int) string { return strings.Replace(homepageWith(n, "a"), `"challenge"`, `"other"`, 1) }
			w.refused(fresh(t, w, "at first", "GenerateIT"), judged)
			fresh(t, w, "after a refusal", "GenerateIT")
		},
	}
	// A link that is old enough to be judged, with a token that has not been accepted yet.
	for name, link := range map[string]struct {
		age, had time.Duration // how old it is, and for how long it has had its token
		want     string
		atOnce   bool // its token is judged at once, and nobody says when it began
	}{
		"one that has just begun":                 {5 * time.Second, 5 * time.Second, "GenerateIT", false},
		"a playlist that a setup has asked for":   {0, 0, "att/log", true},
		"a whole file after a long chunk":         {5 * time.Minute, 5 * time.Minute, "att/log", false},
		"one whose stream ends after six minutes": {6 * time.Minute, 6 * time.Minute, "GenerateIT", false},
		"an old link with a new token":            {3 * time.Hour, time.Second, "att/log", false},
	} {
		tests["a refusal of "+name] = func(t *testing.T, w *world) {
			token, now := fresh(t, w, "at first", "GenerateIT"), w.maker.now()
			began := now.Add(-link.age)
			if link.atOnce {
				began = time.Time{}
			}
			w.maker.LinkRefused(token, now.Add(-link.had), began)
			fresh(t, w, "after the refusal", link.want)
		}
	}
	eachInWorld(t, tests)
}

// The maker runs for months, and it remembers each token only as long as somebody can still
// report it.
func TestTokensAreForgotten(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		for i := range 24 * 60 {
			w.wantToken(t, "one a minute", fmt.Sprint("video ", i), false)
			w.sleep(time.Minute)
		}
		if n, most := len(w.maker.tokens), int(remembered/time.Minute)+1; n > most {
			t.Errorf("after a day with a token every minute the maker remembers %d, want %d at most", n, most)
		}
	})
}

// A mint can lose a page and a route, and still gets its token. When no worker can be started
// for the other route, it is that which ends it.
func TestTheOtherRouteIsNoWayOut(t *testing.T) {
	eachInWorld(t, map[string]func(t *testing.T, w *world){
		"a route and then a page": func(t *testing.T, w *world) {
			w.web.instead["GenerateIT"] = status(500)
			w.host.fails["run 1.2"] = errWorkerGone
			w.wantToken(t, "a mint", "video", false)
			w.wantHost(t, "a mint", "open 1.1", "run 1.1 homepage 1", "close 1.1",
				"open 1.2", "run 1.2 homepage 1", "open 2.1", "run 2.1 homepage 1", "token 2.1")
			w.wantWeb(t, "a mint", "homepage", "interpreter", "GenerateIT", "att/log")
		},
		"no worker for the second page": func(t *testing.T, w *world) {
			w.web.instead["GenerateIT"] = status(500)
			w.host.fails["open 1.2"] = errNoStart
			if err := w.wantNoToken(t, "a mint", false); !errors.Is(err, jshost.ErrUnavailable) {
				t.Errorf("the error is %v, want jshost.ErrUnavailable in it", err)
			}
		},
	})
}

// YouTube has accepted tokens with exactly these headers, and the User-Agent is a part of
// Google's verdict.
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
			headers["User-Agent"] = userAgent
			if !reflect.DeepEqual(got, headers) {
				t.Errorf("%s has the headers %q, want %q", what, got, headers)
			}
		}
	})
}

// The script that is run has to come from the address that was checked. So a redirect is not
// followed: the fake web would complain about the request.
func TestTheClient(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.web.instead["interpreter"] = redirect("https://evil.example/js/th/a.js")
		if err := w.wantNoToken(t, "a mint", false); !strings.Contains(err.Error(), `it redirects to "evil.example"`) {
			t.Errorf("the error is %q, want where the script would have come from", err)
		}
	})
}
