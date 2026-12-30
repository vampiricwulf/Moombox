package cipher

import (
	"strings"
	"testing"
)

// TestCanonicalPlayerURL pins the rewrite every player URL takes: any variant
// of a player becomes that player's main variant (yt-dlp's
// _construct_player_url, default variant 'main'), and any locale its en_US
// (beyond upstream, which keeps the page's: the de_DE row), the host is
// kept, and a URL with no /s/player/<id>/ segment is left as it is.
//
// Mutants: CanonicalPlayerURL returning its input (every rewriting row
// fails); PlayerIDOf answering for a URL with no /s/player/<hex>/ segment.
func TestCanonicalPlayerURL(t *testing.T) {
	const main = "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js"
	for _, tc := range []struct{ in, want string }{
		{main, main},
		{"https://www.youtube.com/s/player/abcdef12/player_es6.vflset/en_US/base.js", main},
		{"https://www.youtube.com/s/player/abcdef12/player_ias_tce.vflset/en_US/base.js", main},
		{"https://www.youtube.com/s/player/abcdef12/player_ias.vflset/de_DE/base.js", main},
		{"https://www.youtube.com/s/player/abcdef12/tv-player-ias.vflset/tv-player-ias.js", main},
		{"http://127.0.0.1:8080/s/player/ABCDEF12/player_es6.vflset/en_US/base.js", "http://127.0.0.1:8080/s/player/ABCDEF12/player_ias.vflset/en_US/base.js"},
		// Nothing yt-dlp's _extract_player_info would read an id out of.
		{"https://www.youtube.com/s/player/not-hex!/player_es6.vflset/en_US/base.js", "https://www.youtube.com/s/player/not-hex!/player_es6.vflset/en_US/base.js"},
		{"https://example.com/player.js", "https://example.com/player.js"},
		{"", ""},
	} {
		if got := CanonicalPlayerURL(tc.in); got != tc.want {
			t.Errorf("CanonicalPlayerURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := PlayerURLForID("abcdef12"); got != main {
		t.Errorf("PlayerURLForID = %q, want the main variant %q", got, main)
	}
	for in, want := range map[string]string{
		main: "abcdef12",
		"https://www.youtube.com/s/player/not-hex!/base.js": "",
		"https://example.com/player.js":                     "",
	} {
		if got := PlayerIDOf(in); got != want {
			t.Errorf("PlayerIDOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// The player's address on a page can name another variant than main (es6 here, as during one
// of YouTube's experiments), and the solver always fetches main, while the disk has one entry
// for each player ID (audit G50). Both were published together, so they have the same date:
// asked with that of one, YouTube would confirm the other. So every fetch asks for main.
//
// Mutant: the CanonicalPlayerURL call dropped from Fetch (es6 is asked for, and the fetch of
// main gets its body).
func TestPlayerCacheVariantsDoNotOverwriteEachOther(t *testing.T) {
	es6URL := strings.Replace(mainURL, "player_ias", "player_es6", 1)
	script := bodyOf(mainURL, "var main;", monday)
	yt := serveScripts(t, script, bodyOf(es6URL, "var es6;", monday))
	s := newRawPlayers(t)
	// The timestamp is read with the page's address.
	for _, u := range []string{es6URL, mainURL, es6URL} {
		if got, err := s.playerCache.Fetch(t.Context(), u); err != nil || got != script {
			t.Errorf("%s gave %+v, %v, want %+v", u, got, err, script)
		}
	}
	again := question{url: mainURL, since: monday}
	wantQuestions(t, yt, question{url: mainURL}, again, again)
}
