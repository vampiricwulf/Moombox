package cipher

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testPlayerID = "abcdef12"

// fakePlayerServer hosts a fake YouTube player JS endpoint that conforms
// to RFC 7232: returns 304 when If-Modified-Since matches the configured
// Last-Modified, otherwise 200 with the configured body + headers.
type fakePlayerServer struct {
	mu           sync.Mutex
	body         string
	lastModified string
	etag         string
	hits         atomic.Int32
	server       *httptest.Server
}

func newFakePlayerServer(body, lastModified, etag string) *fakePlayerServer {
	fs := &fakePlayerServer{
		body:         body,
		lastModified: lastModified,
		etag:         etag,
	}
	fs.server = httptest.NewServer(http.HandlerFunc(fs.handle))
	return fs
}

func (fs *fakePlayerServer) URL() string {
	return fs.server.URL + "/s/player/" + testPlayerID + "/player_ias.vflset/en_US/base.js"
}

func (fs *fakePlayerServer) Hits() int32 { return fs.hits.Load() }

func (fs *fakePlayerServer) Set(body, lastModified, etag string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.body = body
	fs.lastModified = lastModified
	fs.etag = etag
}

func (fs *fakePlayerServer) Close() { fs.server.Close() }

func (fs *fakePlayerServer) handle(w http.ResponseWriter, r *http.Request) {
	fs.hits.Add(1)
	fs.mu.Lock()
	body, lm, etag := fs.body, fs.lastModified, fs.etag
	fs.mu.Unlock()

	ifNoneMatch := r.Header.Get("If-None-Match")
	ifModifiedSince := r.Header.Get("If-Modified-Since")

	if etag != "" && ifNoneMatch == etag {
		if lm != "" {
			w.Header().Set("Last-Modified", lm)
		}
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if lm != "" && ifModifiedSince == lm {
		w.Header().Set("Last-Modified", lm)
		w.WriteHeader(http.StatusNotModified)
		return
	}

	if lm != "" {
		w.Header().Set("Last-Modified", lm)
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Content-Length", itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func itoa(n int) string {
	// Avoid pulling in strconv just for tests; use fmt-free path.
	if n == 0 {
		return "0"
	}
	digits := make([]byte, 0, 12)
	for n > 0 {
		digits = append(digits, byte('0'+n%10))
		n /= 10
	}
	for i, j := 0, len(digits)-1; i < j; i, j = i+1, j-1 {
		digits[i], digits[j] = digits[j], digits[i]
	}
	return string(digits)
}

// usePlayerHTTPClient swaps the package-global playerHTTPClient for the
// duration of a test so requests go to the test server instead of YouTube.
// Returns a restore function.
func usePlayerHTTPClient(t *testing.T) func() {
	t.Helper()
	orig := playerHTTPClient
	playerHTTPClient = http.DefaultClient
	return func() { playerHTTPClient = orig }
}

// TestFetch_304_ReturnsCached — server returns 304; Fetch returns cached
// content with Changed=false; mtime is refreshed; meta.json unchanged.
func TestFetch_304_ReturnsCached(t *testing.T) {
	defer usePlayerHTTPClient(t)()

	const oldBody = "// old player JS"
	fs := newFakePlayerServer(oldBody, "Wed, 01 Jan 2025 00:00:00 GMT", `"v1"`)
	defer fs.Close()

	dir := t.TempDir()
	pc, err := NewPlayerCache(dir, nopPlayerCacheLogger{})
	if err != nil {
		t.Fatalf("NewPlayerCache: %v", err)
	}

	// Prime the cache with a 200 response.
	js1, changed1, err := pc.Fetch(context.Background(), fs.URL())
	if err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	if !changed1 {
		t.Fatalf("first Fetch: want Changed=true (cold cache), got false")
	}
	if js1 != oldBody {
		t.Fatalf("first Fetch body: want %q got %q", oldBody, js1)
	}

	// A sig spec beside it (audit G49), refreshed with the rest.
	if err := pc.PutSigSpec(fs.URL(), 3, []int{2, 0, 1}); err != nil {
		t.Fatalf("PutSigSpec: %v", err)
	}

	// Backdate the cache file so mtime refresh is observable.
	old := time.Now().Add(-1 * time.Hour)
	for _, path := range []string{pc.FilePath(fs.URL()), pc.FilePathSigSpec(fs.URL())} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
	}
	metaBefore, _ := os.ReadFile(pc.FilePathMeta(fs.URL()))

	// Second Fetch: server has not rotated; expect 304.
	js2, changed2, err := pc.Fetch(context.Background(), fs.URL())
	if err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if changed2 {
		t.Errorf("304 path: want Changed=false, got true")
	}
	if js2 != oldBody {
		t.Errorf("304 path body: want %q got %q", oldBody, js2)
	}

	info, err := os.Stat(pc.FilePath(fs.URL()))
	if err != nil {
		t.Fatalf("stat after 304: %v", err)
	}
	if !info.ModTime().After(old.Add(30 * time.Minute)) {
		t.Errorf("304 path mtime: want refreshed past %v, got %v", old, info.ModTime())
	}
	if info, err := os.Stat(pc.FilePathSigSpec(fs.URL())); err != nil || !info.ModTime().After(old.Add(30*time.Minute)) {
		t.Errorf("304 path: the sig spec's mtime should be refreshed with the player's (stat err = %v)", err)
	}

	metaAfter, _ := os.ReadFile(pc.FilePathMeta(fs.URL()))
	if string(metaBefore) != string(metaAfter) {
		t.Errorf("304 path: meta should be unchanged, before=%s after=%s", metaBefore, metaAfter)
	}
}

// TestFetch_200_DifferentSize_RotatesCache — server returns 200 with
// different body/length; Fetch evicts the old preprocessed sidecar,
// stores new content, returns Changed=true.
func TestFetch_200_DifferentSize_RotatesCache(t *testing.T) {
	defer usePlayerHTTPClient(t)()

	const oldBody = "// old player JS"
	const newBody = "// new player JS with materially different content padding to grow"

	fs := newFakePlayerServer(oldBody, "Wed, 01 Jan 2025 00:00:00 GMT", `"v1"`)
	defer fs.Close()

	dir := t.TempDir()
	pc, err := NewPlayerCache(dir, nopPlayerCacheLogger{})
	if err != nil {
		t.Fatalf("NewPlayerCache: %v", err)
	}

	if _, _, err := pc.Fetch(context.Background(), fs.URL()); err != nil {
		t.Fatalf("first Fetch: %v", err)
	}

	// Plant a preprocessed sidecar — it should be removed on rotation.
	if err := pc.PutPreprocessed(fs.URL(), "preprocessed-from-old-js"); err != nil {
		t.Fatalf("PutPreprocessed: %v", err)
	}
	// And the regex extractor's copy, which an older binary would read
	// (owner ruling RV-12), likewise.
	if err := os.WriteFile(pc.legacyPreprocessedPath(fs.URL()), []byte("regex copy of the old JS"), 0o644); err != nil {
		t.Fatal(err)
	}
	// And the copies other ports wrote, under another pin or revision
	// (ejsPortVersion, ejsPortRevision), likewise: an older binary run again
	// over this directory would compile its own.
	otherPorts := []string{
		filepath.Join(pc.cacheDir, CacheKey(fs.URL())+".prepared-ejs-0123456.js"),
		filepath.Join(pc.cacheDir, CacheKey(fs.URL())+".prepared-ejs-"+ejsPortVersion[:7]+"-r0.js"),
	}
	for _, p := range otherPorts {
		if err := os.WriteFile(p, []byte("another port's copy of the old JS"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// And a sig spec learned from the old JS (audit G49), likewise.
	if err := pc.PutSigSpec(fs.URL(), 3, []int{2, 0, 1}); err != nil {
		t.Fatalf("PutSigSpec: %v", err)
	}

	// Server rotates.
	fs.Set(newBody, "Thu, 02 Jan 2025 00:00:00 GMT", `"v2"`)

	js, changed, err := pc.Fetch(context.Background(), fs.URL())
	if err != nil {
		t.Fatalf("rotated Fetch: %v", err)
	}
	if !changed {
		t.Errorf("rotated Fetch: want Changed=true, got false")
	}
	if js != newBody {
		t.Errorf("rotated body: want %q got %q", newBody, js)
	}

	// Preprocessed must be gone.
	if _, err := os.Stat(pc.FilePathPreprocessed(fs.URL())); !os.IsNotExist(err) {
		t.Errorf("the prepared copy should be removed on rotation, stat err = %v", err)
	}
	if _, err := os.Stat(pc.legacyPreprocessedPath(fs.URL())); !os.IsNotExist(err) {
		t.Errorf("the regex extractor's copy should be removed on rotation, stat err = %v", err)
	}
	for _, p := range otherPorts {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("another port's copy %s should be removed on rotation, stat err = %v", filepath.Base(p), err)
		}
	}
	if _, ok := pc.GetSigSpec(fs.URL(), 3); ok {
		t.Errorf("the sig spec should be removed on rotation")
	}

	// Meta should reflect new headers.
	meta := pc.readMeta(fs.URL())
	if meta.LastModified != "Thu, 02 Jan 2025 00:00:00 GMT" {
		t.Errorf("meta.LastModified after rotation: got %q", meta.LastModified)
	}
	if meta.ETag != `"v2"` {
		t.Errorf("meta.ETag after rotation: got %q", meta.ETag)
	}
	if meta.ContentLength != int64(len(newBody)) {
		t.Errorf("meta.ContentLength after rotation: got %d want %d", meta.ContentLength, len(newBody))
	}
}

// TestFetch_200_SameBody_TreatedAsUnchanged — Last-Modified flap defense:
// 200 with the cached body is treated as unchanged content even when
// Last-Modified differs. Another body is a change, also one of the same
// length.
func TestFetch_200_SameBody_TreatedAsUnchanged(t *testing.T) {
	defer usePlayerHTTPClient(t)()

	const body = "// player JS body that does not change"
	fs := newFakePlayerServer(body, "Wed, 01 Jan 2025 00:00:00 GMT", "")
	defer fs.Close()

	dir := t.TempDir()
	pc, err := NewPlayerCache(dir, nopPlayerCacheLogger{})
	if err != nil {
		t.Fatalf("NewPlayerCache: %v", err)
	}

	if _, _, err := pc.Fetch(context.Background(), fs.URL()); err != nil {
		t.Fatalf("first Fetch: %v", err)
	}

	// A sig spec beside it, refreshed with the rest.
	if err := pc.PutSigSpec(fs.URL(), 3, []int{2, 0, 1}); err != nil {
		t.Fatalf("PutSigSpec: %v", err)
	}
	old := time.Now().Add(-1 * time.Hour)
	if err := os.Chtimes(pc.FilePathSigSpec(fs.URL()), old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	// Server flaps Last-Modified (CDN edge inconsistency) but content is
	// byte-identical.
	fs.Set(body, "Thu, 02 Jan 2025 00:00:00 GMT", "")

	js, changed, err := pc.Fetch(context.Background(), fs.URL())
	if err != nil {
		t.Fatalf("flap Fetch: %v", err)
	}
	if changed {
		t.Errorf("Last-Modified flap with identical body: want Changed=false, got true")
	}
	if js != body {
		t.Errorf("flap body: want %q got %q", body, js)
	}
	if info, err := os.Stat(pc.FilePathSigSpec(fs.URL())); err != nil || !info.ModTime().After(old.Add(30*time.Minute)) {
		t.Errorf("flap: the sig spec's mtime should be refreshed with the player's (stat err = %v)", err)
	}

	// Meta should still update so the next conditional GET uses the
	// current Last-Modified value.
	meta := pc.readMeta(fs.URL())
	if meta.LastModified != "Thu, 02 Jan 2025 00:00:00 GMT" {
		t.Errorf("flap meta.LastModified: got %q want updated", meta.LastModified)
	}

	other := strings.Replace(body, "not", "now", 1)
	fs.Set(other, "Fri, 03 Jan 2025 00:00:00 GMT", "")
	js, changed, err = pc.Fetch(context.Background(), fs.URL())
	if err != nil || !changed || js != other {
		t.Errorf("another body of the same length: got %q, Changed=%t, %v, want %q and Changed=true", js, changed, err, other)
	}
}

// TestFetch_NetworkFailure_ServesCached — when revalidation fails (server
// unreachable) and a cache exists, return the cached entry rather than
// crater the caller.
func TestFetch_NetworkFailure_ServesCached(t *testing.T) {
	defer usePlayerHTTPClient(t)()

	const body = "// cached player JS"
	fs := newFakePlayerServer(body, "Wed, 01 Jan 2025 00:00:00 GMT", "")

	dir := t.TempDir()
	pc, err := NewPlayerCache(dir, nopPlayerCacheLogger{})
	if err != nil {
		t.Fatalf("NewPlayerCache: %v", err)
	}

	if _, _, err := pc.Fetch(context.Background(), fs.URL()); err != nil {
		t.Fatalf("prime Fetch: %v", err)
	}

	// Kill the server; next Fetch must hit the network-error fallback.
	fs.Close()

	js, changed, err := pc.Fetch(context.Background(), fs.URL())
	if err != nil {
		t.Fatalf("offline Fetch: want nil err (cache fallback), got %v", err)
	}
	if changed {
		t.Errorf("offline Fetch: want Changed=false, got true")
	}
	if js != body {
		t.Errorf("offline body: want %q got %q", body, js)
	}
}

// TestFetch_Singleflight_CoalescesByCacheKey — concurrent Fetches for the
// same player (even via locale-variant URLs) share a single round-trip.
//
// The round trip is held until every caller is inside fetchSF.Do — the
// leader making it and the 14 waiting on it — so they all overlap there
// however late one was scheduled. The handler used to sleep 50 ms, and
// later to wait for every caller to reach the line before Fetch and then
// 20 ms more; a caller first run, or descheduled on that line, after the
// leader's fetch had finished made a round trip of its own (hits 2).
//
// Mutants: no coalescing (every caller fetches; the hold gives up after 5 s
// as nobody is in Do, and hits is 15); keying by URL instead of CacheKey
// (hits 3).
func TestFetch_Singleflight_CoalescesByCacheKey(t *testing.T) {
	defer usePlayerHTTPClient(t)()

	const body = "// shared player JS"
	fs := newFakePlayerServer(body, "Wed, 01 Jan 2025 00:00:00 GMT", "")
	defer fs.Close()

	const concurrency = 5
	slowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fs.hits.Add(1)
		if n := waitForFetchesInSingleflight(concurrency*3, 5*time.Second); n != concurrency*3 {
			t.Logf("answering with %d of %d Fetches inside fetchSF.Do", n, concurrency*3)
		}
		w.Header().Set("Last-Modified", "Wed, 01 Jan 2025 00:00:00 GMT")
		w.Header().Set("Content-Length", itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer slowServer.Close()

	dir := t.TempDir()
	pc, err := NewPlayerCache(dir, nopPlayerCacheLogger{})
	if err != nil {
		t.Fatalf("NewPlayerCache: %v", err)
	}

	// Three locale variants of the same URL — the singleflight key is
	// CacheKey(playerURL), which strips the locale.
	urls := []string{
		slowServer.URL + "/s/player/" + testPlayerID + "/player_ias.vflset/en_US/base.js",
		slowServer.URL + "/s/player/" + testPlayerID + "/player_ias.vflset/en_GB/base.js",
		slowServer.URL + "/s/player/" + testPlayerID + "/player_ias.vflset/de/base.js",
	}

	startHits := fs.Hits()

	var wg sync.WaitGroup
	wg.Add(concurrency * len(urls))
	for range concurrency {
		for _, u := range urls {
			go func(u string) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("concurrent Fetch %s panicked: %v", u, r)
					}
				}()
				_, _, err := pc.Fetch(context.Background(), u)
				if err != nil {
					t.Errorf("concurrent Fetch %s: %v", u, err)
				}
			}(u)
		}
	}
	wg.Wait()

	// 5 concurrent × 3 locale variants = 15 Fetch calls, but they all
	// collapse to one CacheKey, so we expect exactly 1 round-trip.
	hits := fs.Hits() - startHits
	if hits != 1 {
		t.Errorf("singleflight coalescing: want 1 round-trip across 15 concurrent Fetches, got %d", hits)
	}
}

// The raw players are below the folder that the cache is given. Where that is none, or one
// that nobody can use, they are in the system's temporary folder, because Moombox has to
// start all the same.
func TestWhereTheRawPlayersAre(t *testing.T) {
	temp := t.TempDir()
	for _, name := range []string{"TMP", "TEMP", "TMPDIR"} { // see os.TempDir
		t.Setenv(name, temp)
	}
	const playerURL = "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js"
	noFolder := filepath.Join(t.TempDir(), "file")
	mustWrite(t, noFolder, nil)
	given := filepath.Join(t.TempDir(), "Moombox", "players")
	for _, c := range []struct {
		name, dir, want string
		above           int32 // lines above Debug
	}{
		{"a folder", given, given, 0},
		{"no folder", "", filepath.Join(temp, "yt-cipher"), 0},
		{"one that cannot be made", filepath.Join(noFolder, "players"), filepath.Join(temp, "yt-cipher"), 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			log := &storeLog{}
			pc, err := NewPlayerCache(c.dir, log)
			if err != nil {
				t.Fatal(err)
			}
			if got := log.above.Load(); got != c.above {
				t.Errorf("%d lines above Debug, want %d", got, c.above)
			}
			for _, when := range []string{"at first", "after somebody has deleted the folder"} {
				if err := pc.Put(playerURL, "var player;"); err != nil {
					t.Errorf("%s: %v", when, err)
				}
				if got := filepath.Dir(pc.FilePath(playerURL)); got != filepath.Join(c.want, "player_cache") || !fileExists(pc.FilePath(playerURL)) {
					t.Errorf("%s: the player is in %s: %v, want it in %s", when, got, fileExists(pc.FilePath(playerURL)), c.want)
				}
				if err := os.RemoveAll(c.want); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// waitForFetchesInSingleflight polls every goroutine's stack until want of
// them are in PlayerCache.Fetch's fetchSF.Do — the leader inside the call,
// the rest waiting on it — or within has passed, and returns how many were.
func waitForFetchesInSingleflight(want int, within time.Duration) int {
	deadline := time.Now().Add(within)
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		for n == len(buf) {
			buf = make([]byte, 2*len(buf))
			n = runtime.Stack(buf, true)
		}
		in := 0
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(g, "golang.org/x/sync/singleflight.(*Group).Do(") &&
				strings.Contains(g, "cipher.(*PlayerCache).Fetch(") {
				in++
			}
		}
		if in >= want || time.Now().After(deadline) {
			return in
		}
		time.Sleep(time.Millisecond)
	}
}
