package potoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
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
				// GenerateIT is the first one.
				set(w.web, "GenerateIT")
				w.wantToken(t, "without GenerateIT", "video", false)
				w.wantHost(t, "without GenerateIT", "open 1.1", "run 1.1 homepage 1", "close 1.1", "open 1.2", "run 1.2 homepage 1", "token 1.2")
				w.wantWeb(t, "without GenerateIT", "homepage", "interpreter", "GenerateIT", "att/log")

				// Now att/log is the current one, and it is the other way round.
				w.web.instead, w.web.broken = map[string]http.HandlerFunc{}, map[string]error{}
				set(w.web, "att/log")
				w.wantToken(t, "without att/log", "video", true)
				w.wantWeb(t, "without att/log", "att/log", "GenerateIT")
				w.host.did = nil

				// And each of them has one try.
				set(w.web, "GenerateIT")
				err := w.wantNoToken(t, "without both", true)
				if got := strings.Join(w.web.did, " "); got != both {
					t.Errorf("without both: requests for %q, want %q", got, both)
				}
				w.wantHost(t, "without both", "close 1.4", "open 1.5", "run 1.5 homepage 1", "close 1.5", "open 1.6", "run 1.6 homepage 1", "close 1.6")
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

// The other route has to have its turn before the caller's time is over, also when the first
// one never answers. Otherwise nobody would ever find out that the other one works.
func TestTheTimeOfTheFirstRoute(t *testing.T) {
	const all = 10 * time.Second // that a route has at most
	for _, silent := range []route{generateIT, attLog} {
		for name, c := range map[string]struct {
			has  time.Duration // the caller, 0 for no deadline
			gets time.Duration // the first route
		}{
			"10 s":        {10 * time.Second, 5 * time.Second},
			"9 s":         {9 * time.Second, 4500 * time.Millisecond},
			"45 s":        {45 * time.Second, all},
			"no deadline": {0, all},
		} {
			t.Run(fmt.Sprintf("%s, and %s is silent", name, silent), func(t *testing.T) {
				inWorld(t, func(t *testing.T, w *world) {
					if silent == attLog { // which has to be the current route for that
						w.web.instead["GenerateIT"] = status(500)
					}
					w.wantToken(t, "the first mint", "video", false)
					clear(w.web.instead)
					w.maker.Drop()

					// Nothing else takes any time, and the other route takes all that there is.
					rest := all
					if c.has > 0 {
						rest = min(all, c.has-c.gets)
					}
					w.host.takes, w.web.did = nil, nil
					w.web.takes = map[string]time.Duration{string(silent.other()): rest - time.Millisecond}
					w.web.instead[string(silent)] = never(false)
					ctx, cancel := t.Context(), context.CancelFunc(func() {})
					if c.has > 0 {
						ctx, cancel = context.WithTimeout(ctx, c.has)
					}
					defer cancel()
					start := time.Now()
					_, err := w.maker.Mint(ctx, "video", false)
					if took, want := time.Since(start), c.gets+rest-time.Millisecond; err != nil || took != want {
						t.Errorf("Mint gives %v after %v, want a token after %v", err, took, want)
					}
					w.wantWeb(t, "the mint", string(silent), string(silent.other()))

					// The next one goes there at once.
					w.maker.Drop()
					w.wantToken(t, "the next mint", "video", false)
					w.wantWeb(t, "the next mint", string(silent.other()))
				})
			})
		}
	}
	t.Run("there is no other one", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.web.instead["homepage"] = status(500)
			w.sleep(3 * time.Hour) // so the challenge is too old for att/log
			w.host.takes, w.web.did = nil, nil
			w.web.takes = map[string]time.Duration{"GenerateIT": 6 * time.Second}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			start := time.Now()
			if _, err := w.maker.Mint(ctx, "video", true); err != nil || time.Since(start) != 6*time.Second {
				t.Errorf("Mint gives %v after %v, want a token after 6 s", err, time.Since(start))
			}
			w.wantWeb(t, "the mint", "homepage", "GenerateIT")
		})
	})
	t.Run("both never answer", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.wantToken(t, "the first mint", "video", false)
			w.host.takes, w.web.did = nil, nil
			w.web.noRoute(never(false))
			ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
			defer cancel()
			start := time.Now()
			if _, err := w.maker.Mint(ctx, "video", true); err != context.DeadlineExceeded || time.Since(start) != 9*time.Second {
				t.Errorf("Mint gives %v after %v, want the context's error after 9 s", err, time.Since(start))
			}
			w.wantWeb(t, "the mint", "GenerateIT", "att/log")
			if !w.log.has("no integrity token by GenerateIT: no answer within 4.5 s") {
				t.Errorf("the log does not say how long GenerateIT had: %q", w.log.lines)
			}
		})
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

// New integrity tokens come by the current route. It changes when it gives none, or when a
// refused link speaks against it, and stays otherwise.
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
			fresh(t, w, "after that", "att/log")
			w.host.workerEnds()
			fresh(t, w, "with another worker", "att/log")
			w.sleep(24 * time.Hour)
			w.refused(fresh(t, w, "a day later", "att/log"), judged)
			fresh(t, w, "after a refusal of att/log's", "GenerateIT")
			w.sleep(24 * time.Hour)
			fresh(t, w, "another day later", "GenerateIT")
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
		"several links with one token": func(t *testing.T, w *world) {
			token := fresh(t, w, "at first", "GenerateIT")
			w.refused(token, judged)
			w.refused(token, judged)
			fresh(t, w, "after two refusals", "att/log")
			w.sleep(5 * time.Minute)
			w.refused(token, judged)
			fresh(t, w, "after a third one", "att/log")
		},
		"a token that it does not know": func(t *testing.T, w *world) {
			w.anyLinkRefused()
			fresh(t, w, "the first", "GenerateIT")
			w.anyLinkRefused()
			fresh(t, w, "the second", "GenerateIT")
		},
		"dropping the page": func(t *testing.T, w *world) {
			fresh(t, w, "at first", "GenerateIT")
			w.maker.Drop()
			fresh(t, w, "after Drop", "GenerateIT")
		},
		"a token that was kept for six hours": func(t *testing.T, w *world) {
			token := fresh(t, w, "at first", "GenerateIT")
			w.sleep(6*time.Hour + 4*time.Minute)
			fresh(t, w, "another one", "GenerateIT")
			w.sleep(time.Minute)
			w.refused(token, 5*time.Minute)
			fresh(t, w, "after a refusal of the first", "att/log")
		},

		"one that gives no integrity token": func(t *testing.T, w *world) {
			w.web.instead["GenerateIT"] = status(500)
			fresh(t, w, "at first", "GenerateIT", "att/log")
			clear(w.web.instead)
			byAttLog := fresh(t, w, "when GenerateIT works again", "att/log")
			w.web.instead["att/log"] = status(500)
			fresh(t, w, "without att/log", "att/log", "GenerateIT")
			clear(w.web.instead)
			fresh(t, w, "when att/log works again", "GenerateIT")
			w.refused(byAttLog, judged)
			fresh(t, w, "after a refusal of att/log's", "GenerateIT")
		},
		"neither gives one": func(t *testing.T, w *world) {
			for _, current := range []string{"GenerateIT", "att/log"} {
				fresh(t, w, "at first", current)
				w.web.noRoute(status(500))
				w.wantNoToken(t, "without both", true)
				clear(w.web.instead)
				w.refused(fresh(t, w, "when both work again", current), judged)
			}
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
		"a refusal while the homepage loads": func(t *testing.T, w *world) {
			token := fresh(t, w, "at first", "GenerateIT")
			w.sleep(3 * time.Hour)
			w.web.takes["homepage"] = 2 * time.Second
			w.web.did = nil
			done := beside(t, func() { w.wantToken(t, "the mint", "video", true) })
			time.Sleep(time.Second)
			w.refused(token, judged)
			<-done
			w.wantWeb(t, "the mint", "homepage", "att/log")
		},
		"a refusal while BotGuard runs, and then the page is lost": func(t *testing.T, w *world) {
			token := fresh(t, w, "at first", "GenerateIT")
			w.host.takes["run"] = 2 * time.Second
			w.host.fails["run 1.2"] = errWorkerGone
			w.web.did, w.host.did = nil, nil
			done := beside(t, func() { w.wantToken(t, "the mint", "video", true) })
			time.Sleep(time.Second)
			w.refused(token, judged)
			<-done
			w.wantWeb(t, "the mint", "att/log")
			w.wantHost(t, "the mint", "close 1.1", "open 1.2", "run 1.2 homepage 1", "open 2.1", "run 2.1 homepage 1", "token 2.1", "close 2.1")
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
			w.sleep(judged)
			w.refused(late, judged)
			fresh(t, w, "after a refusal of its token", "att/log")
		},
		"a page that is lost after the answer": func(t *testing.T, w *world) {
			w.refused(fresh(t, w, "at first", "GenerateIT"), judged)
			w.host.fails["token 1.2"] = errWorkerGone
			fresh(t, w, "after a refusal", "att/log", "att/log")
		},

		"GenerateIT stands in for att/log": func(t *testing.T, w *world) {
			w.refused(fresh(t, w, "at first", "GenerateIT"), judged)
			fresh(t, w, "after a refusal", "att/log")
			w.sleep(3 * time.Hour)
			w.web.instead["homepage"] = status(500)
			w.refused(fresh(t, w, "with a homepage that is too old", "GenerateIT"), judged)
			clear(w.web.instead)
			time.Sleep(time.Minute)
			fresh(t, w, "with a new one, after a refusal of GenerateIT's", "att/log")
		},
		"a homepage without a challenge": func(t *testing.T, w *world) {
			w.web.homepage = func(n int) string { return strings.Replace(homepageWith(n, "a"), `"challenge"`, `"other"`, 1) }
			w.refused(fresh(t, w, "at first", "GenerateIT"), judged)
			fresh(t, w, "after a refusal", "GenerateIT")
			w.web.instead["GenerateIT"] = status(500)
			w.web.did = nil
			w.wantNoToken(t, "without GenerateIT", true)
			w.wantWeb(t, "without GenerateIT", "GenerateIT")
		},
	}
	// A link that is old enough to be judged, with a token that has not been accepted yet.
	for name, link := range map[string]struct {
		age, had time.Duration // how old it is, and for how long it has had its token
		want     string
	}{
		"a new link, right when it is judged":       {judged, judged, "att/log"},
		"one that has just begun":                   {5 * time.Second, 5 * time.Second, "GenerateIT"},
		"a whole file after a long chunk":           {5 * time.Minute, 5 * time.Minute, "att/log"},
		"one whose stream ends after six minutes":   {6 * time.Minute, 6 * time.Minute, "GenerateIT"},
		"an old link with a new token":              {3 * time.Hour, time.Second, "att/log"},
		"an old link that has always had its token": {3 * time.Hour, 3 * time.Hour, "GenerateIT"},
	} {
		tests["a refusal of "+name] = func(t *testing.T, w *world) {
			token, now := fresh(t, w, "at first", "GenerateIT"), w.maker.now()
			w.maker.LinkRefused(token, now.Add(-link.had), now.Add(-link.age))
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

// YouTube closes a route, and refuses every link with a token by it. Many links can be refused
// one after the other, and after the first of them nobody may get such a token any more.
//
// The links get their tokens from the provider, as all of Moombox does. Each has one made for
// itself, or the provider has kept one for three hours that is good for all of them.
func TestAClosedRoute(t *testing.T) {
	type link struct {
		asks  time.Duration // for its token
		lives time.Duration // from then on, until it is reported
		fresh bool
	}
	const playlist = 71 * time.Second // it is asked for every 5 s, and refused six times until somebody says so
	var together, hoursOld []link
	for i := range time.Duration(10) {
		together = append(together, link{asks: i * 90 * time.Millisecond, lives: judged})
		hoursOld = append(hoursOld, link{asks: i * 20 * time.Minute, lives: 184*time.Minute + i*400*time.Millisecond - i*20*time.Minute})
	}
	for name, c := range map[string]struct {
		links []link
		most  int // how often each of them may be refused
	}{
		"the picture and the sound of one recording": {[]link{{asks: 0, lives: judged}, {asks: 800 * time.Millisecond, lives: judged}}, 1},
		"two playlists":                              {[]link{{asks: 0, lives: playlist}, {asks: 800 * time.Millisecond, lives: playlist}}, 1},
		"ten links that began together":              {together, 1},
		"one that began just before the refusal":     {[]link{{asks: 0, lives: judged}, {asks: 40 * time.Second, lives: judged}}, 1},
		"one whose token is being made at that time": {[]link{{asks: 0, lives: judged}, {asks: judged - 200*time.Millisecond, lives: judged, fresh: true}}, 1},
		// The tokens of nine had been accepted long ago, so that these are refused says nothing.
		// They get one more by the same route. The last one is young enough to count, and can
		// still join the mint of one before it.
		"all links at once, four minutes to 3 h old": {hoursOld, 2},
	} {
		for _, closed := range []route{generateIT, attLog} {
			for _, run := range []time.Duration{200 * time.Millisecond, 5 * time.Second} {
				for _, kept := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, %s, runs of %v, a kept token %v", name, closed, run, kept), func(t *testing.T) {
						inWorld(t, func(t *testing.T, w *world) {
							provider := bgutils.NewPotProvider(w.maker, slog.New(slog.DiscardHandler))
							// get gets a token for binding, and the route by which it came.
							get := func(binding string, fresh bool) (token string, by route) {
								ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
								defer cancel()
								token, err := provider.GeneratePoTokenString(ctx, binding, fresh)
								if err != nil {
									t.Errorf("no token for %s: %v", binding, err)
								}
								_, text, _ := strings.Cut(token, " integrity token by ")
								text, _, _ = strings.Cut(text, " for ")
								return token, route(text)
							}
							if closed == attLog {
								w.web.instead["GenerateIT"] = status(500)
							}
							get("the account", false)
							clear(w.web.instead)
							time.Sleep(2 * time.Hour)
							get("somebody else", true) // so that the homepage is not too old when the links begin
							time.Sleep(time.Hour)
							w.host.takes["run"] = run

							var all []chan struct{}
							for i, l := range c.links {
								who := fmt.Sprintf("link %d", i+1)
								binding := who
								if kept && !l.fresh {
									binding = "the account"
								}
								all = append(all, beside(t, func() {
									time.Sleep(l.asks)
									token, by := get(binding, l.fresh)
									if by != closed {
										t.Errorf("%s begins with a token by %s, want one by the route that will be closed", who, by)
									}
									for n := 1; by == closed; n++ {
										if n > c.most {
											t.Errorf("%s was refused, and its new token comes by %s again", who, by)
											return
										}
										began := time.Now()
										time.Sleep(l.lives)
										provider.LinkRefused(token, began, began)
										token, by = get(binding, true)
										l.lives = judged
									}
								}))
							}
							for _, done := range all {
								<-done
							}
							if _, by := get("the next one", true); by == closed {
								t.Errorf("after all that the next token comes by %s", by)
							}
						})
					})
				}
			}
		}
	}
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
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(3*time.Second, cancel)
			if _, err := w.maker.Mint(ctx, "video", false); err != context.Canceled {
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
