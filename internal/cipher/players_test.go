package cipher

import (
	"errors"
	"os"
	"testing"
	"time"
)

// A learned pattern answers only a signature that it fits, and only as long as the player's
// other files count, which is a day without word from YouTube. There is one for each length.
func TestWhenAPatternAnswers(t *testing.T) {
	s := newRawPlayers(t)
	solver := &WorkerSolver{files: s}
	for _, c := range []struct {
		name string
		spec []int
		want string
	}{
		{"one that points behind the signature", []int{2, 0, 3}, ""},
		{"one that points before it", []int{2, 0, -1}, ""},
		{"a good one", []int{2, 0}, "ca"},
	} {
		s.putSigSpec(bodyID, 3, c.spec)
		if got := solver.fromPattern(bodyID, "abc"); got != c.want {
			t.Errorf("%s gives %q, want %q", c.name, got, c.want)
		}
	}
	s.putSigSpec(bodyID, 4, []int{3, 1})
	for signature, want := range map[string]string{"abc": "ca", "abcd": "db"} {
		if got := solver.fromPattern(bodyID, signature); got != want {
			t.Errorf("with patterns for two lengths %s gives %q, want %q", signature, got, want)
		}
	}
	then := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(s.playerCache.FilePathSigSpec(mainURL), then, then); err != nil {
		t.Fatal(err)
	}
	if got := solver.fromPattern(bodyID, "abc"); got != "" {
		t.Errorf("the good one gives %q more than a day later, want nothing", got)
	}
}

// Nobody is asked for a script of what is no player.
func TestNoTVScriptOfWhatIsNoPlayer(t *testing.T) {
	yt := serveScripts(t)
	for _, playerID := range []string{"../../watch", PlayerIDFromURL("https://www.youtube.com/s/player/not-hex!/base.js")} {
		if got, err := newRawPlayers(t).PlayerBody(t.Context(), playerID, VariantTV); !errors.Is(err, ErrPlayerJSFetch) {
			t.Errorf("%q has the tv script %+v, %v, want ErrPlayerJSFetch", playerID, got, err)
		}
	}
	wantQuestions(t, yt)
}
