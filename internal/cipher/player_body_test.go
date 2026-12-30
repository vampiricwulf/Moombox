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

type cutReader struct{}

func (cutReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// halfAnAnswer is a script that breaks off.
func halfAnAnswer() *http.Response {
	resp := httpAnswer(http.StatusOK, "")
	resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("var ha"), cutReader{}))
	return resp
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
func newRawPlayers(t *testing.T) *Players {
	t.Helper()
	s, err := NewPlayers(t.TempDir(), testLogger{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// wantBody checks what PlayerBody returns.
func wantBody(t *testing.T, s *Players, playerID, variant string, want PlayerBody) {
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
		func() { yt.trouble = httpAnswer(http.StatusTooManyRequests, "") },
		func() { yt.trouble = halfAnAnswer() },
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
	// damage flips a byte in the file of the raw player, which has the same length then.
	damage := func(t *testing.T, s *Players) {
		t.Helper()
		path := s.playerCache.FilePath(mainURL)
		mustWrite(t, path, bytes.Replace(mustRead(t, path), []byte("w"), []byte("v"), 1))
	}

	t.Run("one byte flipped", func(t *testing.T) {
		yt := serveScripts(t, whole)
		yt.etag = `"v1"`
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, whole)
		wantBody(t, s, bodyID, VariantMain, whole)
		wantQuestions(t, yt, question{url: mainURL}, question{mainURL, monday, `"v1"`})

		damage(t, s)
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

	// Older versions kept no digest, and a record can be missing. The file is used as it is
	// when YouTube cannot be reached. Without YouTube's date the player is asked for in full:
	// every answer renews the file's own date, so YouTube would confirm an outdated one.
	for _, c := range []struct{ name, record, date string }{
		{"no digest", `{"lastModified":"` + monday + `","contentLength":21}`, monday},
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
			damage(t, s)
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
	} {
		t.Run(c.name, func(t *testing.T) {
			yt := serveScripts(t, whole)
			s := newRawPlayers(t)
			mustWrite(t, s.playerCache.FilePath(mainURL), []byte(c.js))
			mustWrite(t, s.playerCache.FilePathMeta(mainURL), []byte(c.record))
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

	t.Run("the old patterns cannot be deleted", func(t *testing.T) {
		yt := serveScripts(t, old)
		s := newRawPlayers(t)
		wantBody(t, s, bodyID, VariantMain, old)
		unblock := block(t, s.playerCache.FilePathSigSpec(mainURL))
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
	wantTimestamp := func(t *testing.T, s *Players, want string) {
		t.Helper()
		if got, err := s.GetSts(context.Background(), mainURL); err != nil || got != want {
			t.Errorf("the timestamp is %q, %v, want %s", got, err, want)
		}
	}
	getSts := func(s *Players) func() {
		return func() { _, _ = s.GetSts(context.Background(), mainURL) }
	}

	t.Run("Recheck was faster", func(t *testing.T) {
		yt := serveScripts(t, old)
		s := newRawPlayers(t)
		var heard []string
		s.OnScriptChanged(func(_, sha256 string) { heard = append(heard, sha256) })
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
			if want := []string{old.SHA256, now.SHA256}; !slices.Equal(heard, want) {
				t.Errorf("the solver has heard of %q, want %q: the old one that comes late is no news", heard, want)
			}
		})
	})

	// After a refused link nobody joins a download that is under way, so there can be two.
	// Here both bring the old script, and the one that is for the timestamp is the slower
	// one. By the time it ends, somebody has got the new script.
	t.Run("two downloads at once", func(t *testing.T) {
		yt := serveScripts(t, old)
		s := newRawPlayers(t)
		synctest.Test(t, func(t *testing.T) {
			first := underWay(t, yt, func() { _, _ = s.PlayerBody(context.Background(), bodyID, VariantMain) })
			s.LinkRefused(mainURL)
			second := underWay(t, yt, getSts(s))
			first()
			yt.serve(now)
			wantBody(t, s, bodyID, VariantMain, now)
			second()
			wantTimestamp(t, s, "20002")
		})
	})
}

func TestRecheck(t *testing.T) {
	mainBody, tvBody := bodyOf(mainURL, "var main = 1;", monday), bodyOf(tvURL, "var tv = 1;", monday)
	for _, c := range []struct {
		name    string
		later   func(yt *scriptServer, b *PlayerBody) // what happens at YouTube in the meantime
		changed bool
	}{
		{"nothing new", func(*scriptServer, *PlayerBody) {}, false},
		{"another date only", func(yt *scriptServer, b *PlayerBody) {
			*b = bodyOf(b.URL, b.JS, tuesday)
			yt.serve(*b)
		}, false},
		{"another script, of the same length", func(yt *scriptServer, b *PlayerBody) {
			*b = bodyOf(b.URL, strings.ReplaceAll(b.JS, "1", "2"), tuesday)
			yt.serve(*b)
		}, true},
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
				if changed != c.changed || err != nil {
					t.Errorf("Recheck gave %t, %v, want %t", changed, err, c.changed)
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

	// The cache has nothing after a day, but YouTube still need not send a script that it
	// has not changed.
	t.Run("nothing cached", func(t *testing.T) {
		yt := serveScripts(t, mainBody)
		if changed, err := newRawPlayers(t).Recheck(t.Context(), bodyID, VariantMain, mainBody); changed || err != nil {
			t.Errorf("Recheck gave %t, %v, want false", changed, err)
		}
		wantQuestions(t, yt, question{url: mainURL, since: monday})
	})

	t.Run("no date", func(t *testing.T) { // so YouTube has to send the script
		yt := serveScripts(t, mainBody)
		if changed, err := newRawPlayers(t).Recheck(t.Context(), bodyID, VariantMain, bodyOf(mainURL, mainBody.JS, "")); changed || err != nil {
			t.Errorf("Recheck gave %t, %v, want false", changed, err)
		}
		wantQuestions(t, yt, question{url: mainURL})
	})
}

// What was learned from a player goes when another body comes.
func TestWhatWasMadeFromAnOldBody(t *testing.T) {
	const script, otherScript = "var player = {signatureTimestamp:20001};", "var player = {signatureTimestamp:20002};"
	oldMain, oldTV := bodyOf(mainURL, script, monday), bodyOf(tvURL, script, monday)
	newMain, newTV := bodyOf(mainURL, otherScript, tuesday), bodyOf(tvURL, otherScript, tuesday)

	// left names what is still there of it.
	left := func(yt *scriptServer, s *Players) (there []string) {
		if _, ok := s.sigSpec(bodyID, 3); ok {
			there = append(there, "signature pattern")
		}
		yt.questions()
		if _, err := s.GetSts(context.Background(), mainURL); err == nil && len(yt.questions()) == 0 { // without YouTube
			there = append(there, "timestamp")
		}
		return there
	}
	playerBody := func(s *Players) error {
		_, err := s.PlayerBody(context.Background(), bodyID, VariantMain)
		return err
	}

	for _, c := range []struct {
		name string
		now  PlayerBody // what YouTube has by then
		ask  func(s *Players) error
	}{
		{"another body", newMain, playerBody},
		{"another body, and the old one has been deleted", newMain, func(s *Players) error { // as after a day
			if err := os.Remove(s.playerCache.FilePath(mainURL)); err != nil {
				return err
			}
			return playerBody(s)
		}},
		// Both scripts give the same answers, so what was learned from the player is old when
		// one of them changes.
		{"another tv body", newTV, func(s *Players) error {
			_, err := s.Recheck(context.Background(), bodyID, VariantTV, oldTV)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			yt := serveScripts(t, oldMain, oldTV)
			s := newRawPlayers(t)
			for range 2 { // the first time the script is a new one, and nothing that comes with that is kept
				if _, err := s.GetSts(t.Context(), mainURL); err != nil {
					t.Fatal(err)
				}
			}
			s.putSigSpec(bodyID, 3, []int{2, 0, 1})
			if got := left(yt, s); len(got) != 2 {
				t.Fatalf("%q is there, want both", got)
			}
			yt.serve(c.now)
			if err := c.ask(s); err != nil {
				t.Error(err)
			}
			if got := left(yt, s); len(got) != 0 {
				t.Errorf("%q is still there", got)
			}
		})
	}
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
	start := func() *Players {
		s, err := NewPlayers(dir, testLogger{})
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
	block(t, s.playerCache.FilePathSigSpec(mainURL))
	third := bodyOf(mainURL, "var player = 3;", "Wed, 25 Nov 2026 05:32:19 GMT")
	yt.serve(third)
	wantBody(t, s, bodyID, VariantMain, third)
	want("one that the cache cannot take", third)
}
