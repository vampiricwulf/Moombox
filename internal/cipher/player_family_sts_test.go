package cipher

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestKnownPlayerVariant pins yt-dlp's two variant tables
// (_PLAYER_JS_VARIANT_MAP_BY_STS_SUFFIX, 4a30f99a1 / #18247): a path either
// names, any locale standing for en_US, is known with its family; anything
// else is not, whatever its name suggests.
//
// Mutants: an unknown path reported known by its `tcl` in the name; the
// locale match dropped; a query string defeating the match; a table row lost.
func TestKnownPlayerVariant(t *testing.T) {
	const base = "https://www.youtube.com/s/player/abcdef12/"
	for _, tc := range []struct {
		path       string
		tcl, known bool
	}{
		{"player_ias.vflset/en_US/base.js", false, true},
		{"player_ias.vflset/de_DE/base.js", false, true},
		{"player_es6_tce.vflset/en_US/base.js", false, true},
		{"tv-player-es6-tcc.vflset/tv-player-es6-tcc.js", false, true},
		{"player-plasma-ias-phone-en_US.vflset/base.js", false, true},
		{"player-plasma-ias-phone-ja_JP.vflset/base.js", false, true},
		{"house_brand_player_es6.vflset/en_US/base.js", false, true},
		{"player_embed_es6_tcl.vflset/en_US/base.js", true, true},
		{"player_es6_tcl.vflset/fr_FR/base.js", true, true},
		{"tv-player-ias-tcl.vflset/tv-player-ias-tcl.js", true, true},
		{"player-plasma-es6-tcl-en_US.vflset/base.js", true, true},
		{"player_ias.vflset/en_US/base.js?x=1", false, true},
		{"player_ias_tcx.vflset/en_US/base.js", false, false},
		{"player_new_tcl.vflset/en_US/base.js", false, false},
		{"www-widgetapi.vflset/www-widgetapi.js", false, false},
		{"", false, false},
	} {
		tcl, known := KnownPlayerVariant(base + tc.path)
		if tcl != tc.tcl || known != tc.known {
			t.Errorf("KnownPlayerVariant(%q) = tcl %v, known %v; want %v, %v", tc.path, tcl, known, tc.tcl, tc.known)
		}
	}
	if _, known := KnownPlayerVariant("https://www.youtube.com/watch?v=x"); known {
		t.Error("a URL with no /s/player/<id>/ is not a known variant")
	}
	for _, p := range append(append([]string{}, regularVariantPaths...), tclVariantPaths...) {
		if _, known := KnownPlayerVariant(base + p); !known {
			t.Errorf("table row %q is not matched by its own table", p)
		}
	}
	for _, p := range tclVariantPaths {
		if !IsTCLPlayerURL(base + p) {
			t.Errorf("IsTCLPlayerURL misses the tcl table's %q", p)
		}
	}
	for _, p := range regularVariantPaths {
		if IsTCLPlayerURL(base + p) {
			t.Errorf("IsTCLPlayerURL takes the regular table's %q", p)
		}
	}
}

// TestSTSSuffixAndFamilyURL: the digits behind a timestamp's fifth name the
// family, and PlayerURLOfFamily builds that family's fetched variant.
func TestSTSSuffixAndFamilyURL(t *testing.T) {
	for sts, want := range map[int]string{20798: "", 20798001: "001", 20798002: "002", 0: "", 207980: "0"} {
		if got := STSSuffix(sts); got != want {
			t.Errorf("STSSuffix(%d) = %q, want %q", sts, got, want)
		}
	}
	if !KnownSTSSuffix("") || !KnownSTSSuffix("001") || KnownSTSSuffix("002") || KnownSTSSuffix("0") {
		t.Error("KnownSTSSuffix: only none and 001 are families")
	}
	const u = "https://www.youtube.com/s/player/abcdef12/player_new.vflset/en_US/base.js"
	if got, want := PlayerURLOfFamily(u, true), "https://www.youtube.com/s/player/abcdef12/"+tclVariantPath; got != want {
		t.Errorf("PlayerURLOfFamily(tcl) = %q, want %q", got, want)
	}
	if got, want := PlayerURLOfFamily(u, false), "https://www.youtube.com/s/player/abcdef12/"+mainVariantPath; got != want {
		t.Errorf("PlayerURLOfFamily(regular) = %q, want %q", got, want)
	}
	if got := PlayerURLOfFamily("https://example.test/x.js", true); got != "https://example.test/x.js" {
		t.Errorf("a URL naming no player must come back unchanged, got %q", got)
	}
}

// TestFetchPlayerSTSReadsTheBodyAsNamed: the file is fetched at the URL
// given, not at its family's canonical variant, and its timestamp read.
//
// Mutants: the URL canonicalised before the GET (the server sees another
// path); a body with no timestamp returning 0 with no error.
func TestFetchPlayerSTSReadsTheBodyAsNamed(t *testing.T) {
	var paths []string
	body := `var a={signatureTimestamp:20798001,b:1};`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	const path = "/s/player/abcdef12/player_new.vflset/en_US/base.js"
	sts, err := FetchPlayerSTS(context.Background(), srv.URL+path)
	if err != nil || sts != 20798001 {
		t.Fatalf("FetchPlayerSTS = %d, %v; want 20798001", sts, err)
	}
	if len(paths) != 1 || paths[0] != path {
		t.Errorf("fetched %v, want the one path %q as named", paths, path)
	}
	body = `var a={};`
	if sts, err := FetchPlayerSTS(context.Background(), srv.URL+path); err == nil {
		t.Errorf("a body stating no timestamp must be an error, got %d", sts)
	}
}

// TestVariantOverrideIsTheFamilysFetchedVariant is yt-dlp's built-in
// override '75013312.001>tv_tcl' (4a30f99a1): ejs cannot solve that player's
// player_ias_tcl body, so its `tcl` family is fetched on tv-player-ias-tcl
// everywhere a URL is built — for the sidecar and for the goja port, which
// has no tv retry. Its regular family and every other player are untouched,
// and the override keeps the family's cache key.
//
// Mutants: the table keyed without the family suffix (the regular family
// moves to tv); any of the four builders not reading the table.
func TestVariantOverrideIsTheFamilysFetchedVariant(t *testing.T) {
	const (
		base  = "https://www.youtube.com/s/player/75013312/"
		tvTCL = base + "tv-player-ias-tcl.vflset/tv-player-ias-tcl.js"
		main  = base + "player_ias.vflset/en_US/base.js"
	)
	for name, got := range map[string]string{
		"CanonicalPlayerURL of the page's tcl variant": CanonicalPlayerURL(base + "player_es6_tcl.vflset/en_US/base.js"),
		"TCLPlayerURL of a regular variant":            TCLPlayerURL(main),
		"PlayerURLOfFamily(tcl)":                       PlayerURLOfFamily(main, true),
		"playerURLForID":                               playerURLForID("75013312" + tclIDSuffix),
	} {
		if got != tvTCL {
			t.Errorf("%s = %q, want the tv body %q", name, got, tvTCL)
		}
	}
	if got := CanonicalPlayerURL(base + "player_es6.vflset/en_US/base.js"); got != main {
		t.Errorf("the regular family moved: %q, want %q", got, main)
	}
	if got := playerURLForID("75013312"); got != main {
		t.Errorf("playerURLForID(regular) = %q, want %q", got, main)
	}
	if got, want := TCLPlayerURL("https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js"),
		"https://www.youtube.com/s/player/abcdef12/"+tclVariantPath; got != want {
		t.Errorf("another player's tcl variant = %q, want %q", got, want)
	}
	if PlayerIDFromURL(tvTCL) != "75013312"+tclIDSuffix {
		t.Errorf("the override changed the family's key: %q", PlayerIDFromURL(tvTCL))
	}
}
