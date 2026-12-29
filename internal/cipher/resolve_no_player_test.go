package cipher

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestDirectURLResolvesWithoutAPlayer is the audit's overlay probe
// (yt-pot-jsc-4) made a test: a format whose URL carries neither an encrypted
// signature nor an n asks nothing of a player, and resolves to itself — with
// no player URL at all (the watch page failed and took it down), with no
// solver wired, and with a player URL whose player nothing can solve with,
// the solver not asked. yt-dlp sends such a URL as YouTube served it
// (_video.py:3556-3579); Moombox failed it with "player URL is required", or
// with the player fetch's own error.
//
// The rows below the passthrough pin its edge: an n in the query, an n handed
// in, or an encrypted signature still needs the player, and without one still
// fails as before.
//
// Mutants: the passthrough dropped from RoutedResolveURL (the rows without a
// player or a solver fail, naming what is missing); needsNoPlayer ignoring the
// query's n, or NParam, or the signature (the matching "still needs" row, or
// the NParam call, resolves).
func TestDirectURLResolvesWithoutAPlayer(t *testing.T) {
	const direct = "https://rr1---sn-x.googlevideo.com/videoplayback?itag=18&expire=1&c=VISIONOS"

	asked := 0
	cannotSolve := func(string) (string, error) { asked++; return "", errors.New("no player here") }
	solver := &fakeRoutedSolver{SigFn: cannotSolve, NFn: cannotSolve}

	for _, tc := range []struct {
		name      string
		solver    Solver
		playerURL string
		req       ResolveFormatRequest
		wantErr   string // "" — resolves to the URL itself
	}{
		{name: "no player URL", solver: solver, req: ResolveFormatRequest{URL: direct}},
		{name: "no player URL, no solver", req: ResolveFormatRequest{URL: direct}},
		{name: "no solver", playerURL: nTestPlayerURL, req: ResolveFormatRequest{URL: direct}},
		{name: "a player nothing can solve with", solver: solver, playerURL: nTestPlayerURL, req: ResolveFormatRequest{URL: direct}},
		{name: "still needs: n in the query", solver: solver, req: ResolveFormatRequest{URL: direct + "&n=raw-n"}, wantErr: "player URL is required"},
		{name: "still needs: an encrypted signature", solver: solver, req: ResolveFormatRequest{URL: direct, EncryptedSig: "ENC"}, wantErr: "player URL is required"},
		{name: "still needs: no solver for an n", req: ResolveFormatRequest{URL: direct + "&n=raw-n"}, wantErr: "no solver available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveFormatURL(context.Background(), tc.solver, tc.playerURL, tc.req)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ResolveFormatURL = %q, %v; want an error naming %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveFormatURL: %v — a URL that asks nothing of a player must resolve without one", err)
			}
			if got != direct {
				t.Errorf("ResolveFormatURL = %q, want the URL unchanged (%q)", got, direct)
			}
		})
	}
	// NParam is the other way an n reaches RoutedResolveURL.
	if _, err := RoutedResolveURL(context.Background(), solver, ResolveURLRequest{StreamURL: direct, NParam: "raw-n"}); err == nil ||
		!strings.Contains(err.Error(), "player URL is required") {
		t.Errorf("RoutedResolveURL with NParam and no player = %v, want \"player URL is required\"", err)
	}
	if asked != 0 {
		t.Errorf("the solver was asked %d times, for URLs that need nothing of it or have no player to ask it about", asked)
	}
}
