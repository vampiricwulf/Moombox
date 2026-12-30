package cipher

import "testing"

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
