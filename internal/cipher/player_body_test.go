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
	"path/filepath"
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
	late    <-chan struct{} // the next answer waits for this, after it is decided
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
	resp, err := s.decide(r)
	late := s.late
	s.late = nil
	s.mu.Unlock()
	if late != nil {
		<-late
	}
	return resp, err
}

// decide makes the answer to a request. Its caller holds mu.
func (s *scriptServer) decide(r *http.Request) (*http.Response, error) {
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

// underWay has somebody ask for a script, and the answer is under way until arrive is
// called. YouTube has decided on it already. It is for use in a bubble of synctest.
func underWay(t *testing.T, yt *scriptServer, ask func()) (arrive func()) {
	late, done := make(chan struct{}), make(chan struct{})
	yt.late = late
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		ask()
	}()
	synctest.Wait()
	return func() { close(late); <-done }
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

// sameFolder is another Moombox with the folder of s, or s after a new start.
func sameFolder(t *testing.T, s *GojaResolver) *GojaResolver {
	t.Helper()
	other, err := NewGojaResolver(filepath.Dir(s.playerCache.cacheDir), testLogger{})
	if err != nil {
		t.Fatal(err)
	}
	return other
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
	flip := func(js []byte) []byte { return bytes.Replace(js, []byte("w"), []byte("v"), 1) }

	for _, c := range []struct {
		name string
		how  func(js []byte) []byte
	}{
		{"cut", func(js []byte) []byte { return js[:len(js)/2] }},
		{"emptied", func([]byte) []byte { return nil }},
		{"one byte flipped", flip},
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

	// Older versions kept no digest, and a record can be missing. The file is used as it is
	// when YouTube cannot be reached. Without YouTube's date the player is asked for in full:
	// every answer renews the file's own date, so YouTube would confirm an outdated one.
	for _, c := range []struct{ name, record, date string }{
		{"no digest", `{"lastModified":"` + monday + `","contentLength":21}`, monday},
		{"no date", `{"contentLength":21}`, ""},
		{"no record", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			yt := serveScripts(t, whole)
			s := newRawPlayers(t)
			mustWrite(t, s.playerCache.FilePath(mainURL), []byte(whole.JS))
			if c.record != "" {
				mustWrite(t, s.playerCache.FilePathMeta(mainURL), []byte(c.record))
			}
			yt.down = true
			old := whole
			old.LastModified = c.date
			wantBody(t, s, bodyID, VariantMain, old)
			wantQuestions(t, yt, question{url: mainURL, since: c.date})

			// From now on damage shows.
			damage(t, s, flip)
			yt.down = false
			wantBody(t, s, bodyID, VariantMain, whole)
			wantBody(t, s, bodyID, VariantMain, whole)
			wantQuestions(t, yt, question{url: mainURL}, question{url: mainURL, since: monday})
		})
	}

	// v2.10.4 has left files that are no good, with a date of which YouTube says that nothing
	// has changed. When it could not write a new player, the old one stayed under the date
	// and the length of the new. And it kept an empty answer, whose length it did not record.
	for _, c := range []struct{ name, js, record string }{
		{"the length of another", "var old = 'player of before';", `{"lastModified":"` + monday + `","contentLength":21}`},
		{"empty", "", `{"lastModified":"` + monday + `"}`},
		{"empty, no record", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			yt := serveScripts(t, whole)
			s := newRawPlayers(t)
			mustWrite(t, s.playerCache.FilePath(mainURL), []byte(c.js))
			if c.record != "" {
				mustWrite(t, s.playerCache.FilePathMeta(mainURL), []byte(c.record))
			}
			wantBody(t, s, bodyID, VariantMain, whole)
			wantQuestions(t, yt, question{url: mainURL})
		})
	}
}

// block puts a folder in the place of a file, so that nobody can write or delete the file.
// The function that it returns takes the folder away and puts back what was there.
func block(t *testing.T, path string) (unblock func()) {
	t.Helper()
	aside := path + ".aside"
	had := fileExists(path)
	if had {
		if err := os.Rename(path, aside); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		if had {
			if err := os.Rename(aside, path); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The program can end at any moment, and a file can be impossible to write or to delete.
// Whatever happens, the record must never say of a new body that it is the current one
// while something from the old one is beside it. YouTube would confirm that for ever.
func TestTheOldGoesBeforeTheNewCounts(t *testing.T) {
	old := bodyOf(mainURL, "var player = 'old';", monday)
	now := bodyOf(mainURL, "var player = 'new one';", tuesday)

	t.Run("something old cannot be deleted", func(t *testing.T) {
		for _, path := range []func(*PlayerCache) string{
			func(pc *PlayerCache) string { return pc.FilePathSigSpec(mainURL) },
			func(pc *PlayerCache) string { return pc.FilePathPreprocessed(mainURL) },
		} {
			yt := serveScripts(t, old)
			s := newRawPlayers(t)
			wantBody(t, s, bodyID, VariantMain, old)
			unblock := block(t, path(s.playerCache))
			yt.serve(now)
			wantBody(t, s, bodyID, VariantMain, now)
			yt.questions()
			wantBody(t, s, bodyID, VariantMain, now)
			wantQuestions(t, yt, question{url: mainURL, since: monday}) // the cache still has the old one
			unblock()
			wantBody(t, s, bodyID, VariantMain, now)
			yt.questions()
			wantBody(t, s, bodyID, VariantMain, now)
			wantQuestions(t, yt, question{url: mainURL, since: tuesday})
		}
	})

	t.Run("the raw player cannot be written", func(t *testing.T) {
		yt := serveScripts(t, old)
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, old)
		yt.serve(now)
		unblock := block(t, s.playerCache.FilePath(mainURL))
		synctest.Test(t, func(t *testing.T) { // on Windows it is tried for a second
			wantBody(t, s, bodyID, VariantMain, now)
		})
		unblock()
		yt.down = true
		wantBody(t, s, bodyID, VariantMain, old) // the record still fits what is there
	})
}

// A timestamp is only right together with the body that it was read from.
func TestATimestampDoesNotOutliveItsBody(t *testing.T) {
	old := bodyOf(mainURL, "var player = {signatureTimestamp:20001};", monday)
	now := bodyOf(mainURL, "var player = {signatureTimestamp:20002};", tuesday)
	wantTimestamp := func(t *testing.T, s *GojaResolver, want string) {
		t.Helper()
		if got, err := s.GetSts(context.Background(), mainURL); err != nil || got != want {
			t.Errorf("the timestamp is %q, %v, want %s", got, err, want)
		}
	}
	getSts := func(s *GojaResolver) func() {
		return func() { _, _ = s.GetSts(context.Background(), mainURL) }
	}
	playerBody := func(s *GojaResolver) func() {
		return func() { _, _ = s.PlayerBody(context.Background(), bodyID, VariantMain) }
	}

	t.Run("another Moombox was faster", func(t *testing.T) { // the raw players are in a common folder
		yt := serveScripts(t, old)
		dir := t.TempDir()
		var both [2]*GojaResolver
		for i := range both {
			s, err := NewGojaResolver(dir, testLogger{})
			if err != nil {
				t.Fatal(err)
			}
			both[i] = s
		}
		wantTimestamp(t, both[0], "20001")
		yt.serve(now)
		wantBody(t, both[1], bodyID, VariantMain, now)
		yt.questions()
		wantBody(t, both[0], bodyID, VariantMain, now)
		wantQuestions(t, yt, question{url: mainURL, since: tuesday}) // which YouTube answers with 304
		wantTimestamp(t, both[0], "20002")
	})

	t.Run("Recheck was faster", func(t *testing.T) {
		yt := serveScripts(t, old)
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, old)
		synctest.Test(t, func(t *testing.T) {
			arrive := underWay(t, yt, getSts(s))
			yt.serve(now)
			if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, old); !changed || err != nil {
				t.Errorf("Recheck gave %t, %v, want true", changed, err)
			}
			// From here on nobody gets the old one, although a fetch for it is under way.
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if got, err := s.PlayerBody(ctx, bodyID, VariantMain); err != nil || got != now {
				t.Errorf("PlayerBody gave %+v, %v, want the new one", got, err)
			}
			if got, err := s.GetSts(ctx, mainURL); err != nil || got != "20002" {
				t.Errorf("the timestamp is %q, %v, want 20002", got, err)
			}
			arrive()
			wantTimestamp(t, s, "20002")
		})
	})

	t.Run("Recheck was faster, and nobody asks before the answer is there", func(t *testing.T) {
		yt := serveScripts(t, old)
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, old)
		synctest.Test(t, func(t *testing.T) {
			arrive := underWay(t, yt, getSts(s))
			yt.serve(now)
			if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, old); !changed || err != nil {
				t.Errorf("Recheck gave %t, %v, want true", changed, err)
			}
			arrive()
			wantTimestamp(t, s, "20002")
		})
	})

	// Both scripts of a player have the same timestamp. If tv has another one, main will.
	t.Run("the tv script has changed", func(t *testing.T) {
		tv := bodyOf(tvURL, "var tv = 1;", monday)
		yt := serveScripts(t, old, bodyOf(tvURL, "var tv = 2;", tuesday))
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, old)
		synctest.Test(t, func(t *testing.T) {
			arrive := underWay(t, yt, getSts(s))
			if changed, err := s.Recheck(t.Context(), bodyID, VariantTV, tv); !changed || err != nil {
				t.Errorf("Recheck gave %t, %v, want true", changed, err)
			}
			arrive()
			yt.serve(now)
			wantTimestamp(t, s, "20002")
		})
	})

	// The same while the fetch is not one for the timestamp, and somebody asks for that
	// before the answer is there.
	t.Run("the tv script has changed, the main one is being fetched", func(t *testing.T) {
		tv := bodyOf(tvURL, "var tv = 1;", monday)
		yt := serveScripts(t, old, bodyOf(tvURL, "var tv = 2;", tuesday))
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, old)
		synctest.Test(t, func(t *testing.T) {
			arrive := underWay(t, yt, playerBody(s))
			yt.serve(now)
			if changed, err := s.Recheck(t.Context(), bodyID, VariantTV, tv); !changed || err != nil {
				t.Errorf("Recheck gave %t, %v, want true", changed, err)
			}
			asked := make(chan struct{})
			go func() {
				defer close(asked)
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("panic: %v", r)
					}
				}()
				getSts(s)()
			}()
			synctest.Wait()
			arrive()
			<-asked
			wantTimestamp(t, s, "20002")
		})
	})

	// Recheck can confirm a script that is newer than the one that a fetch is bringing.
	t.Run("Recheck was faster, and has seen a newer one", func(t *testing.T) {
		yt := serveScripts(t, old)
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, old)
		yt.serve(bodyOf(mainURL, "var player = {signatureTimestamp:20005};", tuesday))
		synctest.Test(t, func(t *testing.T) {
			arrive := underWay(t, yt, getSts(s))
			newest := bodyOf(mainURL, "var player = {signatureTimestamp:20006};", "Wed, 25 Nov 2026 05:32:19 GMT")
			yt.serve(newest)
			if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, bodyOf(mainURL, newest.JS, "")); changed || err != nil {
				t.Errorf("Recheck gave %t, %v, want false", changed, err)
			}
			wantBody(t, s, bodyID, VariantMain, newest)
			arrive()
			wantTimestamp(t, s, "20006")
		})
	})

	// Then every fetch reads the old one from the disk and gets the new one from YouTube.
	t.Run("the cache cannot take the new one", func(t *testing.T) {
		yt := serveScripts(t, old)
		s := newRawPlayers(t)
		wantTimestamp(t, s, "20001")
		block(t, s.playerCache.FilePathSigSpec(mainURL))
		yt.serve(now)
		wantBody(t, s, bodyID, VariantMain, now)
		synctest.Test(t, func(t *testing.T) {
			arrive := underWay(t, yt, playerBody(s))
			got := make(chan string, 1)
			go func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("panic: %v", r)
					}
				}()
				sts, _ := s.GetSts(context.Background(), mainURL)
				got <- sts
			}()
			synctest.Wait()
			arrive()
			if sts := <-got; sts != "20002" {
				t.Errorf("the timestamp is %q, want 20002, because PlayerBody has given the new one", sts)
			}
		})
	})
}

// stalled gives no answer until the request is given up, or only the beginning of one.
type stalled struct{ begins bool }

func (s stalled) RoundTrip(r *http.Request) (*http.Response, error) {
	if !s.begins {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	resp := httpAnswer(http.StatusOK, "")
	resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("var ha"), untilDone{r.Context()}))
	return resp, nil
}

type untilDone struct{ ctx context.Context }

func (u untilDone) Read([]byte) (int, error) {
	<-u.ctx.Done()
	return 0, u.ctx.Err()
}

// Callers take context.DeadlineExceeded for the end of their own time, which is nobody's
// fault and counts for nothing. The limit of a request is ours, and it is a fault.
func TestOurOwnLimitIsNotTheCallers(t *testing.T) {
	for _, transport := range []stalled{{begins: false}, {begins: true}} {
		t.Run(fmt.Sprintf("begins=%t", transport.begins), func(t *testing.T) {
			client := playerHTTPClient
			playerHTTPClient = &http.Client{Transport: transport, Timeout: 30 * time.Second}
			t.Cleanup(func() { playerHTTPClient = client })
			s := newRawPlayers(t)
			synctest.Test(t, func(t *testing.T) {
				for name, ask := range map[string]func(ctx context.Context) error{
					"PlayerBody, main": func(ctx context.Context) error { _, err := s.PlayerBody(ctx, bodyID, VariantMain); return err },
					"PlayerBody, tv":   func(ctx context.Context) error { _, err := s.PlayerBody(ctx, bodyID, VariantTV); return err },
					"Recheck": func(ctx context.Context) error {
						_, err := s.Recheck(ctx, bodyID, VariantMain, bodyOf(mainURL, "var main = 1;", monday))
						return err
					},
					"GetSts": func(ctx context.Context) error { _, err := s.GetSts(ctx, mainURL); return err },
				} {
					err := ask(t.Context())
					if !errors.Is(err, ErrPlayerJSFetch) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
						t.Errorf("%s gave %v, want ErrPlayerJSFetch and nothing that looks like the caller's time", name, err)
					}
				}
			})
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
	const script, otherScript = "var player = {signatureTimestamp:20001};", "var player = {signatureTimestamp:20002};"
	oldMain, oldTV := bodyOf(mainURL, script, monday), bodyOf(tvURL, script, monday)
	all := []string{"prepared copy", "signature pattern", "solver", "refusal", "timestamp"}
	inMemory, notTimestamp, none := all[2:], all[:4], []string{}

	// makeAll makes all of it from the script that YouTube has now.
	makeAll := func(t *testing.T, s *GojaResolver) {
		t.Helper()
		for range 2 { // the first time the script is a new one, and nothing that comes with that is kept
			if _, err := s.GetSts(t.Context(), mainURL); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.playerCache.PutPreprocessed(mainURL, "prepared"); err != nil {
			t.Fatal(err)
		}
		s.putSigSpec(bodyID, 3, []int{2, 0, 1})
		s.cacheSolvers(CacheKey(mainURL), &Solvers{})
		s.refuse(CacheKey(mainURL), mbgoja.ErrExecutionTimeout)
	}
	// left names what is still there of it.
	left := func(yt *scriptServer, s *GojaResolver) []string {
		prepared, _ := s.playerCache.GetPreprocessed(mainURL)
		_, pattern := s.sigSpec(bodyID, 3)
		solver, refusal := s.solverData[CacheKey(mainURL)] != nil, s.refuses(mainURL)
		yt.questions()
		_, err := s.GetSts(context.Background(), mainURL)
		timestamp := err == nil && len(yt.questions()) == 0 // without YouTube
		there := []bool{prepared != "", pattern, solver, refusal, timestamp}
		return slices.DeleteFunc(slices.Clone(all), func(name string) bool { return !there[slices.Index(all, name)] })
	}

	playerBody := func(s *GojaResolver) error {
		_, err := s.PlayerBody(context.Background(), bodyID, VariantMain)
		return err
	}
	fetchForTimestamp := func(s *GojaResolver) error {
		s.stsCache.InvalidateKey(CacheKey(mainURL))
		_, err := s.GetSts(context.Background(), mainURL)
		return err
	}
	recheck := func(variant string, b PlayerBody) func(s *GojaResolver) error {
		return func(s *GojaResolver) error {
			_, err := s.Recheck(context.Background(), bodyID, variant, b)
			return err
		}
	}
	// evict takes the raw player off the disk, as after a day.
	evict := func(t *testing.T, s *GojaResolver) {
		t.Helper()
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
	// otherMoombox has another Moombox with the same folder fetch the player.
	otherMoombox := func(t *testing.T, s *GojaResolver) {
		t.Helper()
		if err := playerBody(sameFolder(t, s)); err != nil {
			t.Fatal(err)
		}
	}
	nothing := func(*testing.T, *GojaResolver) {}

	for _, c := range []struct {
		name   string
		url    string // of the script that changes or does not
		before func(t *testing.T, s *GojaResolver)
		ask    func(s *GojaResolver) error
		// What is still there after YouTube has said that nothing has changed, after the same
		// body with another date, and after another body.
		current, same, other []string
	}{
		{"PlayerBody", mainURL, nothing, playerBody, all, all, none},
		// What is on disk can be from the time before this start, and without the old body
		// nobody can tell.
		{"PlayerBody after a day", mainURL, evict, playerBody, inMemory, inMemory, none},
		{"PlayerBody after another Moombox", mainURL, otherMoombox, playerBody, all, all, none},
		{"GetSts", mainURL, nothing, fetchForTimestamp, all, all, none},
		// When a script comes, the timestamp has to be read from it again.
		{"Recheck", mainURL, nothing, recheck(VariantMain, oldMain), all, notTimestamp, none},
		{"Recheck after a day", mainURL, evict, recheck(VariantMain, oldMain), all, notTimestamp, none},
		// Both scripts give the same answers. What was learned from the player is old when
		// one of them changes, but what was made from main is as good as main is.
		{"Recheck of tv", tvURL, nothing, recheck(VariantTV, oldTV), all, all, []string{"prepared copy", "solver", "refusal"}},
	} {
		for _, now := range []struct {
			name string
			body PlayerBody
			want []string
		}{
			{"nothing new", bodyOf(c.url, script, monday), c.current},
			{"another date only", bodyOf(c.url, script, tuesday), c.same},
			{"another body", bodyOf(c.url, otherScript, tuesday), c.other},
		} {
			t.Run(c.name+", "+now.name, func(t *testing.T) {
				yt := serveScripts(t, oldMain, oldTV)
				s := newRawPlayers(t)
				makeAll(t, s)
				if got := left(yt, s); !slices.Equal(got, all) {
					t.Fatalf("made %q, want %q", got, all)
				}
				yt.serve(now.body)
				c.before(t, s)
				if err := c.ask(s); err != nil {
					t.Error(err)
				}
				if got := left(yt, s); !slices.Equal(got, now.want) {
					t.Errorf("%q is there, want %q", got, now.want)
				}
			})
		}
	}

	// A compiled player can be older than what the cache has. Then what is in memory is
	// from the new body and stays, but a pattern can have been learned from the old one.
	t.Run("Recheck of an old player, the cache has the new one", func(t *testing.T) {
		yt := serveScripts(t, bodyOf(mainURL, otherScript, tuesday))
		s := newRawPlayers(t)
		makeAll(t, s)
		if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, oldMain); !changed || err != nil {
			t.Errorf("Recheck gave %t, %v, want true", changed, err)
		}
		if got, want := left(yt, s), []string{"solver", "refusal"}; !slices.Equal(got, want) {
			t.Errorf("%q is there, want %q", got, want)
		}
	})
	t.Run("Recheck of an old player, YouTube is back at it", func(t *testing.T) {
		yt := serveScripts(t, bodyOf(mainURL, otherScript, monday))
		s := newRawPlayers(t)
		makeAll(t, s)
		yt.serve(bodyOf(mainURL, script, tuesday))
		if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, oldMain); changed || err != nil {
			t.Errorf("Recheck gave %t, %v, want false", changed, err)
		}
		if got := left(yt, s); len(got) != 0 {
			t.Errorf("%q of the other script is there, want nothing", got)
		}
	})
}

// After a refused link everything goes that was learned from the player, because it can be
// what was wrong. The script stays, and YouTube only has to say that it is still the
// current one. The solver hears of the link before the patterns go: from then on it learns
// none from an answer that is in question.
func TestWhatARefusedLinkTakes(t *testing.T) {
	script := bodyOf(mainURL, "var player = {signatureTimestamp:20001};", monday)
	yt := serveScripts(t, script)
	s := newRawPlayers(t)
	for range 2 { // the first one is not kept, see TestWhatWasMadeFromAnOldBody
		if _, err := s.GetSts(t.Context(), mainURL); err != nil {
			t.Fatal(err)
		}
	}
	s.putSigSpec(bodyID, 3, []int{2, 0, 1})
	pattern := func() bool { _, there := s.sigSpec(bodyID, 3); return there }

	var heard []string
	s.OnLinkRefused(func(playerURL string) {
		if heard = append(heard, playerURL); !pattern() {
			t.Error("the pattern was gone before the solver has heard of the link")
		}
	})
	yt.questions()
	const page = "https://www.youtube.com/s/player/abcdef12/player_es6.vflset/de_DE/base.js" // as a page can name it
	for _, playerURL := range []string{page, "", "https://www.youtube.com/watch?v=jNQXAC9IVRw"} {
		s.LinkRefused(playerURL)
	}
	if want := []string{page}; !slices.Equal(heard, want) {
		t.Errorf("the solver has heard of %q, want %q: the others name no player", heard, want)
	}
	if pattern() {
		t.Error("the pattern is still there")
	}
	wantQuestions(t, yt) // that is for the solver to ask
	if got, err := s.GetSts(t.Context(), mainURL); err != nil || got != "20001" {
		t.Errorf("the timestamp is %q, %v, want 20001", got, err)
	}
	wantQuestions(t, yt, question{url: mainURL, since: monday}) // it was read anew, from the script that is there
}

// Whoever keeps something of a player elsewhere hears of every body that is another one
// than the last, and of the first after a start.
func TestWhoHearsOfANewBody(t *testing.T) {
	old, now := bodyOf(mainURL, "var player = 1;", monday), bodyOf(mainURL, "var player = 2;", tuesday)
	tcl := bodyOf(playerURLForID("abcdef12"+tclIDSuffix), "var player = 'tcl';", monday)
	yt := serveScripts(t, old, tcl)
	dir := t.TempDir()
	var heard []string
	start := func() *GojaResolver {
		s, err := NewGojaResolver(dir, testLogger{})
		if err != nil {
			t.Fatal(err)
		}
		heard = nil
		s.OnScriptChanged(func(playerID, sha256 string) { heard = append(heard, playerID+" "+sha256) })
		return s
	}
	want := func(when string, bodies ...PlayerBody) {
		t.Helper()
		var changes []string
		for _, b := range bodies {
			id := bodyID
			if b.URL == tcl.URL {
				id += "-tcl" // the players of the two families have nothing in common
			}
			changes = append(changes, id+" "+b.SHA256)
		}
		if !slices.Equal(heard, changes) {
			t.Errorf("%s: heard of %q, want %q", when, heard, changes)
		}
		heard = nil
	}
	s := start()
	wantBody(t, s, bodyID, VariantMain, old)
	want("the first download", old)
	wantBody(t, s, bodyID, VariantMain, old)
	want("nothing new")
	wantBody(t, s, bodyID+tclIDSuffix, VariantMain, tcl)
	want("the player's other family", tcl)
	yt.serve(now)
	wantBody(t, s, bodyID, VariantMain, now)
	want("another body", now)
	s = start()
	wantBody(t, s, bodyID, VariantMain, now)
	want("the first after a start, from the disk", now)
	s.playerCache.Remove(mainURL)
	wantBody(t, s, bodyID, VariantMain, now)
	want("the same one downloaded again")

	block(t, s.playerCache.FilePathSigSpec(mainURL))
	third := bodyOf(mainURL, "var player = 3;", "Wed, 25 Nov 2026 05:32:19 GMT")
	yt.serve(third)
	wantBody(t, s, bodyID, VariantMain, third)
	want("one that the cache cannot take", third)
	wantBody(t, s, bodyID, VariantMain, third)
	want("the same one again, while the cache has another")
	yt.down = true
	wantBody(t, s, bodyID, VariantMain, now)
	want("the one in the cache, because YouTube cannot be reached", now)
}

// Whoever hears of a new body may ask for it at once.
func TestWhoHearsOfANewBodyGetsIt(t *testing.T) {
	old, now := bodyOf(mainURL, "var player = 1;", monday), bodyOf(mainURL, "var player = 2;", tuesday)
	// askAtOnce has the one who hears of a body ask for it while YouTube cannot be reached,
	// so that only the disk can have it. It returns how often that was.
	askAtOnce := func(t *testing.T, yt *scriptServer, s *GojaResolver) *int {
		heard := new(int)
		s.OnScriptChanged(func(string, string) {
			*heard++
			yt.down = true
			defer func() { yt.down = false }()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if got, err := s.PlayerBody(ctx, bodyID, VariantMain); err != nil || got != now {
				t.Errorf("PlayerBody gave %+v, %v, want the new one", got, err)
			}
		})
		return heard
	}

	for _, c := range []struct {
		name  string
		start bool // this Moombox has not had the old one yet, only the disk has
	}{
		{"from Recheck, while an older fetch is under way", false},
		{"from Recheck, while the first fetch after a start is under way", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			yt := serveScripts(t, old)
			s := newRawPlayers(t)
			wantBody(t, s, bodyID, VariantMain, old)
			if c.start {
				s = sameFolder(t, s)
			}
			synctest.Test(t, func(t *testing.T) {
				arrive := underWay(t, yt, func() { _, _ = s.PlayerBody(context.Background(), bodyID, VariantMain) })
				yt.serve(now)
				heard := askAtOnce(t, yt, s)
				if changed, err := s.Recheck(t.Context(), bodyID, VariantMain, old); !changed || err != nil {
					t.Errorf("Recheck gave %t, %v, want true", changed, err)
				}
				arrive()
				wantBody(t, s, bodyID, VariantMain, now)
				if *heard != 1 {
					t.Errorf("somebody heard of a body %d times, want once, of the new one", *heard)
				}
			})
		})
	}

	// Here the fetch that has found the new body is the one that is under way.
	t.Run("from a fetch, after another Moombox was faster", func(t *testing.T) {
		yt := serveScripts(t, old)
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, old)
		yt.serve(now)
		wantBody(t, sameFolder(t, s), bodyID, VariantMain, now)
		synctest.Test(t, func(t *testing.T) {
			heard := askAtOnce(t, yt, s)
			start := time.Now()
			wantBody(t, s, bodyID, VariantMain, now)
			if took := time.Since(start); *heard != 1 || took != 0 {
				t.Errorf("the new body was announced %d times and it took %v, want once and at once", *heard, took)
			}
		})
	})
}
