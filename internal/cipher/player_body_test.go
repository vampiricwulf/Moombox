package cipher

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	mbgoja "github.com/vampiricwulf/Moombox/internal/goja"
)

const (
	monday  = "Mon, 23 Nov 2026 05:32:19 GMT"
	tuesday = "Tue, 24 Nov 2026 05:32:19 GMT"

	bodyID  = "abcdef12"
	mainURL = "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js"
	tvURL   = "https://www.youtube.com/s/player/abcdef12/tv-player-ias.vflset/tv-player-ias.js"
)

// scriptServer stands in for YouTube. It has one script for each address, and answers 304
// to somebody who has one of the same date or a later one.
type scriptServer struct {
	mu      sync.Mutex
	scripts map[string]PlayerBody // by address
	etag    string                // comes with every script; YouTube sends none
	trouble *http.Response        // comes instead of every script
	down    bool
	asked   []question
}

// question is what somebody has asked for, and what they said they had.
type question struct{ url, since, etag string }

// serveScripts puts these scripts in the place of YouTube's for one test.
func serveScripts(t *testing.T, bodies ...PlayerBody) *scriptServer {
	s := &scriptServer{scripts: map[string]PlayerBody{}}
	for _, b := range bodies {
		s.serve(b)
	}
	client := playerHTTPClient
	playerHTTPClient = &http.Client{Transport: s}
	t.Cleanup(func() { playerHTTPClient = client })
	return s
}

// serve has an address answer with another script from now on.
func (s *scriptServer) serve(b PlayerBody) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scripts[b.URL] = b
}

func (s *scriptServer) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := question{r.URL.String(), r.Header.Get("If-Modified-Since"), r.Header.Get("If-None-Match")}
	s.asked = append(s.asked, q)
	script, ok := s.scripts[q.url]
	switch {
	case s.down:
		return nil, errors.New("no route to host")
	case s.trouble != nil:
		return s.trouble, nil
	case !ok:
		return httpAnswer(http.StatusNotFound, ""), nil
	case notNewer(script.LastModified, q.since):
		return httpAnswer(http.StatusNotModified, ""), nil
	}
	resp := httpAnswer(http.StatusOK, script.JS)
	if script.LastModified != "" {
		resp.Header.Set("Last-Modified", script.LastModified)
	}
	if s.etag != "" {
		resp.Header.Set("ETag", s.etag)
	}
	return resp, nil
}

func notNewer(date, than string) bool {
	d, err1 := http.ParseTime(date)
	t, err2 := http.ParseTime(than)
	return err1 == nil && err2 == nil && !d.After(t)
}

func httpAnswer(status int, text string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(text))}
}

// questions returns what was asked since the last call.
func (s *scriptServer) questions() []question {
	s.mu.Lock()
	defer s.mu.Unlock()
	asked := s.asked
	s.asked = nil
	return asked
}

// bodyOf returns what YouTube sends for a script.
func bodyOf(url, js, date string) PlayerBody {
	return PlayerBody{JS: js, URL: url, LastModified: date, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(js)))}
}

// newRawPlayers returns a resolver that has nothing on disk.
func newRawPlayers(t *testing.T) *GojaResolver {
	t.Helper()
	s, err := NewGojaResolver(t.TempDir(), testLogger{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// wantBody checks what PlayerBody returns.
func wantBody(t *testing.T, s *GojaResolver, playerID, variant string, want PlayerBody) {
	t.Helper()
	if got, err := s.PlayerBody(context.Background(), playerID, variant); err != nil || got != want {
		t.Errorf("%s, %s gave %+v, %v, want %+v", playerID, variant, got, err, want)
	}
}

// wantQuestions checks what was asked since the last look.
func wantQuestions(t *testing.T, yt *scriptServer, want ...question) {
	t.Helper()
	if got := yt.questions(); !slices.Equal(got, want) {
		t.Errorf("YouTube was asked for %q, want %q", got, want)
	}
}

func TestPlayerBody(t *testing.T) {
	const tcl, both = "abcdef12" + tclIDSuffix, "75013312" + tclIDSuffix // both: main and tv are one script
	bodies := map[[2]string]PlayerBody{
		{bodyID, VariantMain}: bodyOf(mainURL, "var main = 1;", monday),
		{bodyID, VariantTV}:   bodyOf(tvURL, "var tv = 1;", monday),
		{tcl, VariantMain}:    bodyOf("https://www.youtube.com/s/player/abcdef12/player_ias_tcl.vflset/en_US/base.js", "var tcl = 1;", tuesday),
		{tcl, VariantTV}:      bodyOf("https://www.youtube.com/s/player/abcdef12/tv-player-ias-tcl.vflset/tv-player-ias-tcl.js", "var tvtcl = 1;", ""),
		{both, VariantMain}:   bodyOf("https://www.youtube.com/s/player/75013312/tv-player-ias-tcl.vflset/tv-player-ias-tcl.js", "var both = 1;", monday),
		{both, VariantTV}:     bodyOf("https://www.youtube.com/s/player/75013312/tv-player-ias-tcl.vflset/tv-player-ias-tcl.js", "var both = 1;", monday),
	}
	yt := serveScripts(t)
	s := newRawPlayers(t)
	for _, b := range bodies {
		yt.serve(b)
	}
	for what, b := range bodies {
		wantBody(t, s, what[0], what[1], b)
		wantQuestions(t, yt, question{url: b.URL})
	}
	// The main one is on disk now, and YouTube says whether it is still the current one.
	// The tv one is downloaded again.
	for what, b := range bodies {
		wantBody(t, s, what[0], what[1], b)
		q := question{url: b.URL}
		if what[1] == VariantMain {
			q.since = b.LastModified
		}
		wantQuestions(t, yt, q)
	}
	// Without an answer from YouTube, or with one that is no script, the main one is the
	// one on disk, and there is no tv one.
	for _, trouble := range []func(){
		func() { yt.trouble = httpAnswer(http.StatusOK, "") },
		func() { yt.down = true },
	} {
		trouble()
		for what, b := range bodies {
			if what[1] == VariantMain {
				wantBody(t, s, what[0], what[1], b)
			} else if got, err := s.PlayerBody(context.Background(), what[0], what[1]); !errors.Is(err, ErrPlayerJSFetch) || got != (PlayerBody{}) {
				t.Errorf("%s, tv without YouTube gave %+v, %v, want nothing and ErrPlayerJSFetch", what[0], got, err)
			}
		}
	}
}

func TestACutRawPlayerIsFetchedAgain(t *testing.T) {
	whole := bodyOf(mainURL, "var whole = 'player';", monday)
	// damage changes the file of the raw player.
	damage := func(t *testing.T, s *GojaResolver, how func(js []byte) []byte) {
		t.Helper()
		path := s.playerCache.FilePath(mainURL)
		mustWrite(t, path, how(mustRead(t, path)))
	}
	cut := func(js []byte) []byte { return js[:len(js)/2] }

	for _, c := range []struct {
		name string
		how  func(js []byte) []byte
	}{
		{"cut", cut},
		{"emptied", func([]byte) []byte { return nil }},
		{"one byte flipped", func(js []byte) []byte { return bytes.Replace(js, []byte("w"), []byte("v"), 1) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			yt := serveScripts(t, whole)
			yt.etag = `"v1"`
			s := newRawPlayers(t)
			wantBody(t, s, bodyID, VariantMain, whole)
			wantBody(t, s, bodyID, VariantMain, whole)
			wantQuestions(t, yt, question{url: mainURL}, question{mainURL, monday, `"v1"`})

			damage(t, s, c.how)
			yt.down = true
			synctest.Test(t, func(t *testing.T) { // it is tried three times, with pauses
				if got, err := s.PlayerBody(t.Context(), bodyID, VariantMain); !errors.Is(err, ErrPlayerJSFetch) || got != (PlayerBody{}) {
					t.Errorf("without YouTube the damaged player gave %+v, %v, want nothing and ErrPlayerJSFetch", got, err)
				}
			})
			wantQuestions(t, yt, question{url: mainURL}, question{url: mainURL}, question{url: mainURL})
			yt.down = false
			wantBody(t, s, bodyID, VariantMain, whole)
			wantQuestions(t, yt, question{url: mainURL})
			wantBody(t, s, bodyID, VariantMain, whole)
			wantQuestions(t, yt, question{mainURL, monday, `"v1"`})
		})
	}

	// An older version kept no digest, and the first ones kept no record at all. Then the
	// file's own date stands in for the one that YouTube gave.
	for _, c := range []struct{ name, record, date string }{
		{"no digest", `{"lastModified":"` + monday + `","contentLength":21}`, monday},
		{"no record", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			yt := serveScripts(t, whole)
			s := newRawPlayers(t)
			path := s.playerCache.FilePath(mainURL)
			mustWrite(t, path, []byte(whole.JS))
			if c.record != "" {
				mustWrite(t, s.playerCache.FilePathMeta(mainURL), []byte(c.record))
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			old := whole
			old.LastModified = c.date
			since := c.date
			if since == "" {
				since = info.ModTime().UTC().Format(http.TimeFormat)
			}
			wantBody(t, s, bodyID, VariantMain, old)
			wantQuestions(t, yt, question{url: mainURL, since: since})

			// From now on damage shows.
			damage(t, s, cut)
			wantBody(t, s, bodyID, VariantMain, whole)
			wantQuestions(t, yt, question{url: mainURL})
		})
	}
}

func TestRecheck(t *testing.T) {
	mainBody, tvBody := bodyOf(mainURL, "var main = 1;", monday), bodyOf(tvURL, "var tv = 1;", monday)
	for _, c := range []struct {
		name    string
		later   func(yt *scriptServer, b *PlayerBody) // what happens at YouTube in the meantime
		changed bool
		fails   bool
	}{
		{"nothing new", func(*scriptServer, *PlayerBody) {}, false, false},
		{"another date only", func(yt *scriptServer, b *PlayerBody) {
			*b = bodyOf(b.URL, b.JS, tuesday)
			yt.serve(*b)
		}, false, false},
		{"another script", func(yt *scriptServer, b *PlayerBody) {
			*b = bodyOf(b.URL, "var another = 1;", tuesday)
			yt.serve(*b)
		}, true, false},
		{"another script of the same length", func(yt *scriptServer, b *PlayerBody) {
			*b = bodyOf(b.URL, strings.ReplaceAll(b.JS, "1", "2"), tuesday)
			yt.serve(*b)
		}, true, false},
		{"not reached", func(yt *scriptServer, _ *PlayerBody) { yt.down = true }, false, true},
		{"trouble", func(yt *scriptServer, _ *PlayerBody) { yt.trouble = httpAnswer(http.StatusServiceUnavailable, "") }, false, true},
		{"gone", func(yt *scriptServer, _ *PlayerBody) { yt.trouble = httpAnswer(http.StatusNotFound, "") }, false, true},
		{"an empty answer", func(yt *scriptServer, _ *PlayerBody) { yt.trouble = httpAnswer(http.StatusOK, "") }, false, true},
		{"half an answer", func(yt *scriptServer, _ *PlayerBody) {
			yt.trouble = httpAnswer(http.StatusOK, "")
			yt.trouble.Body = io.NopCloser(io.MultiReader(strings.NewReader("var ano"), cutReader{}))
		}, false, true},
	} {
		for _, b := range []PlayerBody{mainBody, tvBody} {
			variant := VariantMain
			if b == tvBody {
				variant = VariantTV
			}
			t.Run(c.name+", "+variant, func(t *testing.T) {
				yt := serveScripts(t, mainBody, tvBody)
				s := newRawPlayers(t)
				wantBody(t, s, bodyID, VariantMain, mainBody)
				yt.questions()

				now := b
				c.later(yt, &now)
				changed, err := s.Recheck(t.Context(), bodyID, variant, b)
				if changed != c.changed || (err != nil) != c.fails {
					t.Errorf("Recheck gave %t, %v, want %t and an error: %t", changed, err, c.changed, c.fails)
				}
				if c.fails && !errors.Is(err, ErrPlayerJSFetch) {
					t.Errorf("Recheck gave %v, want ErrPlayerJSFetch", err)
				}
				wantQuestions(t, yt, question{url: b.URL, since: monday})

				// What came is in the cache of raw players, which has only the main ones.
				cached := mainBody
				if variant == VariantMain {
					cached = now
				}
				yt.down = true
				wantBody(t, s, bodyID, VariantMain, cached)
			})
		}
	}

	t.Run("nothing cached", func(t *testing.T) { // as after a day
		yt := serveScripts(t, mainBody)
		s := newRawPlayers(t)
		if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, mainBody); changed || err != nil {
			t.Errorf("Recheck gave %t, %v, want false", changed, err)
		}
		wantQuestions(t, yt, question{url: mainURL, since: monday})
		another := bodyOf(mainURL, "var another = 1;", tuesday)
		yt.serve(another)
		if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, mainBody); !changed || err != nil {
			t.Errorf("Recheck gave %t, %v, want true", changed, err)
		}
		wantQuestions(t, yt, question{url: mainURL, since: monday})
		wantBody(t, s, bodyID, VariantMain, another)
		wantQuestions(t, yt, question{url: mainURL, since: tuesday}) // so it is there
	})

	t.Run("no date", func(t *testing.T) {
		undated := bodyOf(mainURL, "var main = 1;", "")
		yt := serveScripts(t, undated)
		s := newRawPlayers(t)
		if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, undated); changed || err != nil {
			t.Errorf("Recheck gave %t, %v, want false", changed, err)
		}
		wantQuestions(t, yt, question{url: mainURL})
		yt.down = true
		wantBody(t, s, bodyID, VariantMain, undated) // all of it came, so it is there
	})

	// Moombox used to fetch a player from another address, say. What is there now must not
	// be taken for the script that it fetches today.
	t.Run("another address", func(t *testing.T) {
		es6 := bodyOf("https://www.youtube.com/s/player/abcdef12/player_es6.vflset/en_US/base.js", "var es6 = 1;", monday)
		yt := serveScripts(t, mainBody, bodyOf(es6.URL, "var es6 = 2;", tuesday))
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, mainBody)
		if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, es6); !changed || err != nil {
			t.Errorf("Recheck gave %t, %v, want true", changed, err)
		}
		yt.down = true
		wantBody(t, s, bodyID, VariantMain, mainBody)
	})
}

// TestWhatWasMadeFromAnOldBody: it goes when another body comes, whoever has asked for that
// one, and stays when the same one does.
func TestWhatWasMadeFromAnOldBody(t *testing.T) {
	old := bodyOf(mainURL, "var player = {signatureTimestamp:20001};", monday)
	all := []string{"prepared copy", "signature pattern", "solver", "refusal", "timestamp"}

	// left names what is still there of it.
	left := func(s *GojaResolver) []string {
		key := CacheKey(mainURL)
		prepared, _ := s.playerCache.GetPreprocessed(mainURL)
		_, pattern := s.sigSpec(bodyID, 3)
		_, timestamp := s.stsCache.cache[key]
		there := []bool{prepared != "", pattern, s.solverData[key] != nil, s.refuses(mainURL), timestamp}
		return slices.DeleteFunc(slices.Clone(all), func(name string) bool { return !there[slices.Index(all, name)] })
	}

	// makeAll makes all of it from the script that YouTube has now.
	makeAll := func(t *testing.T) *GojaResolver {
		t.Helper()
		s := newRawPlayers(t)
		if sts, err := s.GetSts(t.Context(), mainURL); err != nil || sts != "20001" {
			t.Fatalf("the timestamp is %q, %v, want 20001", sts, err)
		}
		if err := s.playerCache.PutPreprocessed(mainURL, "prepared"); err != nil {
			t.Fatal(err)
		}
		s.putSigSpec(bodyID, 3, []int{2, 0, 1})
		s.cacheSolvers(CacheKey(mainURL), &Solvers{})
		s.refuse(CacheKey(mainURL), mbgoja.ErrExecutionTimeout)
		if got := left(s); !slices.Equal(got, all) {
			t.Fatalf("made %q, want %q", got, all)
		}
		return s
	}

	playerBody := func(s *GojaResolver) error {
		_, err := s.PlayerBody(context.Background(), bodyID, VariantMain)
		return err
	}
	fetchForTimestamp := func(s *GojaResolver) error {
		_, _, err := s.playerCache.Fetch(context.Background(), mainURL)
		return err
	}
	recheck := func(s *GojaResolver) error {
		_, err := s.Recheck(context.Background(), bodyID, VariantMain, old)
		return err
	}
	none := []string{}
	for _, c := range []struct {
		name        string
		ask         func(s *GojaResolver) error
		evicted     bool     // the raw player is not on disk any more
		same, other []string // what is still there after such a body
	}{
		{"PlayerBody", playerBody, false, all, none},
		// Without the old body it cannot tell. The refusal stays then, because it would
		// cost a lot to find out again (owner ruling R3-9).
		{"PlayerBody after a day", playerBody, true, []string{"refusal"}, []string{"refusal"}},
		{"a fetch for the timestamp", fetchForTimestamp, false, all, none},
		{"Recheck", recheck, false, all, none},
		{"Recheck after a day", recheck, true, all, none},
	} {
		for _, now := range []struct {
			name string
			body PlayerBody
			want []string
		}{
			{"nothing new", old, c.same},
			{"another date only", bodyOf(mainURL, old.JS, tuesday), c.same},
			{"another body", bodyOf(mainURL, "var player = {signatureTimestamp:20002};", tuesday), c.other},
		} {
			t.Run(c.name+", "+now.name, func(t *testing.T) {
				yt := serveScripts(t, old)
				s := makeAll(t)
				if c.evicted {
					then := time.Now().Add(-25 * time.Hour)
					for _, path := range []string{s.playerCache.FilePath(mainURL), s.playerCache.FilePathMeta(mainURL)} {
						if err := os.Chtimes(path, then, then); err != nil {
							t.Fatal(err)
						}
					}
					if err := s.playerCache.Evict(); err != nil {
						t.Fatal(err)
					}
				}
				yt.serve(now.body)
				if err := c.ask(s); err != nil {
					t.Error(err)
				}
				if got := left(s); !slices.Equal(got, now.want) {
					t.Errorf("%q is there, want %q", got, now.want)
				}
			})
		}
	}

	// A compiled player can be older than what the cache has.
	t.Run("Recheck, YouTube is back at a script from before", func(t *testing.T) {
		before := bodyOf(mainURL, "var player = {signatureTimestamp:20000};", "")
		yt := serveScripts(t, old)
		s := makeAll(t)
		yt.serve(before)
		if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, before); changed || err != nil {
			t.Errorf("Recheck gave %t, %v, want false", changed, err)
		}
		if got := left(s); len(got) != 0 {
			t.Errorf("%q of the other script is there, want nothing", got)
		}
	})
}
