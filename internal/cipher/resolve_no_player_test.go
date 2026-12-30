package cipher

import (
	"context"
	"errors"
	"testing"
)

// TestDirectURLResolvesWithoutAPlayer is the audit's overlay probe
// (yt-pot-jsc-4) made a test: a format whose URL carries neither an encrypted
// signature nor an n asks nothing of a player, and resolves to itself — with
// no player URL at all (the watch page failed and took it down), and with a
// player URL whose player nothing can solve with, the solver not asked. yt-dlp
// sends such a URL as YouTube served it
// (_video.py:3556-3579); Moombox failed it with "player URL is required", or
// with the player fetch's own error.
//
// Mutant: the passthrough dropped from RoutedResolveURL (the row without a
// player fails, naming what is missing).
func TestDirectURLResolvesWithoutAPlayer(t *testing.T) {
	const direct = "https://rr1---sn-x.googlevideo.com/videoplayback?itag=18&expire=1&c=VISIONOS"

	asked := 0
	cannotSolve := func(string) (string, error) { asked++; return "", errors.New("no player here") }
	solver := &fakeRoutedSolver{SigFn: cannotSolve, NFn: cannotSolve}

	for name, playerURL := range map[string]string{
		"no player URL":                   "",
		"a player nothing can solve with": nTestPlayerURL,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ResolveFormatURL(context.Background(), solver, playerURL, ResolveFormatRequest{URL: direct})
			if err != nil {
				t.Fatalf("ResolveFormatURL: %v — a URL that asks nothing of a player must resolve without one", err)
			}
			if got != direct {
				t.Errorf("ResolveFormatURL = %q, want the URL unchanged (%q)", got, direct)
			}
		})
	}
	if asked != 0 {
		t.Errorf("the solver was asked %d times, for a URL that needs nothing of it", asked)
	}
}
