package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// TestFormatIsSolvedByItsOwnPlayer: a format's n is solved by the player its
// own client was asked on (youtube.Format.PlayerURL), not the extraction's.
// One extraction can hold two players — the signed-in lead client is
// answered on the `tcl` variant family while the page runs a regular one —
// and an n solved on the other family's player is refused by the CDN (yt-dlp
// 129be0853, #18135: player_url_map). A format that names none is solved by
// the extraction's, as before.
//
// Mutant: either resolve helper passing the extraction's player URL through
// (the tcl format is solved on the regular player).
func TestFormatIsSolvedByItsOwnPlayer(t *testing.T) {
	const (
		mainURL = "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js"
		tclURL  = "https://www.youtube.com/s/player/abcdef12/player_ias_tcl.vflset/en_US/base.js"
	)
	solver := &orderedSolver{onN: func(_ context.Context, playerID, n string) (string, error) {
		return "solved-by-" + playerID, nil
	}}
	formats := []youtube.Format{
		{Itag: 299, URL: "https://example.com/v?n=abc", PlayerURL: tclURL},
		{Itag: 140, URL: "https://example.com/a?n=abc"},
	}
	for _, tc := range []struct {
		itag int
		want string
	}{
		{299, "n=solved-by-abcdef12-tcl"},
		{140, "n=solved-by-abcdef12"},
	} {
		byItag, err := resolveFormatURLByItag(context.Background(), formats, tc.itag, solver, nil, mainURL, nil)
		if err != nil || !strings.HasSuffix(byItag, tc.want) {
			t.Errorf("resolveFormatURLByItag(%d) = %q, %v; want %s", tc.itag, byItag, err, tc.want)
		}
		direct, err := resolveFormatURL(context.Background(), formatByItag(formats, tc.itag), solver, nil, mainURL, nil)
		if err != nil || !strings.HasSuffix(direct, tc.want) {
			t.Errorf("resolveFormatURL(%d) = %q, %v; want %s", tc.itag, direct, err, tc.want)
		}
	}

	info := &youtube.VideoInfo{PlayerURL: mainURL, DashManifestPlayerURL: tclURL}
	if info.DashPlayerURL() != tclURL || info.HlsPlayerURL() != mainURL {
		t.Errorf("manifest players: DASH %q, HLS %q; want the manifest's own, then the extraction's", info.DashPlayerURL(), info.HlsPlayerURL())
	}
}
