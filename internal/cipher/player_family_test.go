package cipher

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/httpx/httpxtest"
)

// TestPlayerVariantFamilies pins how a player URL is read into the two
// variant families (yt-dlp's _PLAYER_JS_VARIANT_MAP_STS_V5 and _STS_V8,
// 129be0853 / #18135). A `tcl` variant is rewritten to player_ias_tcl, any
// other to the main variant; a `tcl` player's id carries tclIDSuffix, so its
// cache key is its own; and the id turns back into its family's URL. tce and
// tcc are regular variants.
//
// Mutants: CanonicalPlayerURL sending every variant to main; the suffix
// dropped from extractPlayerIDFromURL (the two families share a key);
// playerURLForID ignoring the suffix; tclPathRe matching `_tce`.
func TestPlayerVariantFamilies(t *testing.T) {
	const (
		base = "https://www.youtube.com/s/player/abcdef12/"
		main = base + "player_ias.vflset/en_US/base.js"
		tcl  = base + "player_ias_tcl.vflset/en_US/base.js"
	)
	for _, tc := range []struct {
		path string
		tcl  bool
	}{
		{"player_ias.vflset/en_US/base.js", false},
		{"player_es6.vflset/en_US/base.js", false},
		{"player_ias_tce.vflset/en_US/base.js", false},
		{"player_es6_tcc.vflset/en_US/base.js", false},
		{"tv-player-ias.vflset/tv-player-ias.js", false},
		{"player_embed_es6.vflset/en_US/base.js", false},
		{"player_ias_tcl.vflset/en_US/base.js", true},
		{"player_es6_tcl.vflset/en_US/base.js", true},
		{"tv-player-ias-tcl.vflset/tv-player-ias-tcl.js", true},
		{"tv-player-es6-tcl.vflset/tv-player-es6-tcl.js", true},
		{"player-plasma-ias-phone-tcl-en_US.vflset/base.js", true},
		{"player_embed_es6_tcl.vflset/en_US/base.js", true},
	} {
		u := base + tc.path
		wantURL, wantID := main, "abcdef12"
		if tc.tcl {
			wantURL, wantID = tcl, "abcdef12"+tclIDSuffix
		}
		if got := IsTCLPlayerURL(u); got != tc.tcl {
			t.Errorf("IsTCLPlayerURL(%s) = %v, want %v", tc.path, got, tc.tcl)
		}
		if got := CanonicalPlayerURL(u); got != wantURL {
			t.Errorf("CanonicalPlayerURL(%s) = %q, want %q", tc.path, got, wantURL)
		}
		if got := PlayerIDFromURL(u); got != wantID {
			t.Errorf("PlayerIDFromURL(%s) = %q, want %q", tc.path, got, wantID)
		}
		if got := playerURLForID(PlayerIDFromURL(u)); got != wantURL {
			t.Errorf("playerURLForID(PlayerIDFromURL(%s)) = %q, want %q", tc.path, got, wantURL)
		}
		if got := PlayerIDOf(u); got != "abcdef12" {
			t.Errorf("PlayerIDOf(%s) = %q, want the bare id", tc.path, got)
		}
		if got := TCLPlayerURL(u); got != tcl {
			t.Errorf("TCLPlayerURL(%s) = %q, want %q", tc.path, got, tcl)
		}
	}
	if CacheKey(main) == CacheKey(tcl) {
		t.Error("the main and tcl variants of one player share a cache key")
	}
	if got := TCLPlayerURL("https://example.com/player.js"); got != "https://example.com/player.js" {
		t.Errorf("TCLPlayerURL of a URL naming no player = %q, want it unchanged", got)
	}
}

// TestEachFamilyFetchesItsOwnBodies: every fetch made for a `tcl` player asks
// for a `tcl` file — the STS read, the body the sidecar is sent, the tv body
// of its retry — and a regular player's for a regular one. The two bodies of
// one player id are cached apart, so each family reads its own signature
// timestamp: the eight-digit one a `tcl` response's challenges belong to, or
// the five-digit one.
//
// Mutants: the STS or disk cache keyed by the bare id (the second read
// returns the first family's STS); fetchTVPlayerJS asking tv-player-ias for a
// `tcl` player.
func TestEachFamilyFetchesItsOwnBodies(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	orig := playerHTTPClient
	playerHTTPClient = httpxtest.NewClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		sts := "20797"
		if strings.Contains(r.URL.Path, "tcl") {
			sts = "20797001"
		}
		_, _ = w.Write([]byte("var cfg={a:1,signatureTimestamp:" + sts + ",b:2};// " + r.URL.Path))
	}))
	t.Cleanup(func() { playerHTTPClient = orig })

	g, err := NewGojaResolver(t.TempDir(), &testLogger{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const base = "https://www.youtube.com/s/player/abcdef12/"
	for _, tc := range []struct{ url, want string }{
		{base + "player_ias_tcl.vflset/en_US/base.js", "20797001"},
		{base + "player_ias.vflset/en_US/base.js", "20797"},
		{base + "player_ias_tcl.vflset/en_US/base.js", "20797001"},
	} {
		if got, err := g.GetSts(ctx, tc.url); err != nil || got != tc.want {
			t.Errorf("GetSts(%s) = %q, %v; want %q", tc.url, got, err, tc.want)
		}
	}
	if js, err := g.PlayerJS("abcdef12" + tclIDSuffix); err != nil || !strings.HasSuffix(js, "/player_ias_tcl.vflset/en_US/base.js") {
		t.Errorf("PlayerJS of the tcl player = %q, %v; want the tcl body", js, err)
	}
	if js, err := g.TVPlayerJS(ctx, "abcdef12"+tclIDSuffix); err != nil || !strings.HasSuffix(js, "/tv-player-ias-tcl.vflset/tv-player-ias-tcl.js") {
		t.Errorf("TVPlayerJS of the tcl player = %q, %v; want the tv_tcl body", js, err)
	}
	if js, err := g.TVPlayerJS(ctx, "abcdef12"); err != nil || !strings.HasSuffix(js, "/tv-player-ias.vflset/tv-player-ias.js") {
		t.Errorf("TVPlayerJS of the regular player = %q, %v; want the tv body", js, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{
		"/s/player/abcdef12/player_ias_tcl.vflset/en_US/base.js",
		"/s/player/abcdef12/player_ias.vflset/en_US/base.js",
		"/s/player/abcdef12/tv-player-ias-tcl.vflset/tv-player-ias-tcl.js",
		"/s/player/abcdef12/tv-player-ias.vflset/tv-player-ias.js",
	} {
		if !slices.Contains(paths, want) {
			t.Errorf("no fetch of %s; fetched %v", want, paths)
		}
	}
}
