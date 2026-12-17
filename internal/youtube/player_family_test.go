package youtube

import (
	"context"
	"errors"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/cipher"
)

// TestSettlePlayerFamilyReadsAnUnknownVariantsSTS is yt-dlp 4a30f99a1
// (#18247): a player on a variant no table names has its family read off its
// own signature timestamp, once, and the extraction runs on that family's
// variant; a variant the tables name is settled by its name with nothing
// fetched.
//
// Mutants: the unknown variant settled by its name (the `tcl` row comes back
// on main); the verdict not remembered (two reads); a failed read remembered
// (the retry never reads); an unknown suffix settled as `tcl`.
func TestSettlePlayerFamilyReadsAnUnknownVariantsSTS(t *testing.T) {
	const (
		base    = "https://www.youtube.com/s/player/0a1b2c3d/"
		unknown = base + "player_new.vflset/en_US/base.js"
		main    = base + "player_ias.vflset/en_US/base.js"
		tcl     = base + "player_ias_tcl.vflset/en_US/base.js"
	)
	for _, tc := range []struct {
		name      string
		in        string
		sts       int
		err       error
		want      string
		wantReads int
	}{
		{"known regular variant: no read", base + "player_es6.vflset/en_US/base.js", 0, nil, main, 0},
		{"known tcl variant: no read", base + "player_es6_tcl.vflset/en_US/base.js", 0, nil, tcl, 0},
		{"unknown variant stating five digits", unknown, 20798, nil, main, 1},
		{"unknown variant stating the tcl suffix", unknown, 20798001, nil, tcl, 1},
		{"unknown variant stating another suffix", unknown, 20798002, nil, main, 1},
		{"unknown variant whose read fails", unknown, 0, errors.New("boom"), main, 2},
		{"no player in the URL", "https://www.youtube.com/x.js", 0, nil, "https://www.youtube.com/x.js", 0},
		{"no URL", "", 0, nil, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			orig := fetchPlayerSTS
			fetchPlayerSTS = func(_ context.Context, u string) (int, error) {
				reads++
				if u != tc.in {
					t.Errorf("read %q, want the URL as named %q", u, tc.in)
				}
				return tc.sts, tc.err
			}
			t.Cleanup(func() { fetchPlayerSTS = orig })
			p := NewPlayerAPI(nil, noopLogger{})
			for range 2 {
				if got := p.settlePlayerFamily(context.Background(), tc.in); got != tc.want {
					t.Errorf("settlePlayerFamily(%q) = %q, want %q", tc.in, got, tc.want)
				}
			}
			if reads != tc.wantReads {
				t.Errorf("STS reads = %d, want %d", reads, tc.wantReads)
			}
		})
	}
}

// TestPageKeepsAnUnknownVariantsPath: the page boundary rewrites a variant
// the tables name to its family's one and leaves any other on its own path,
// so the family read has the real file to fetch.
func TestPageKeepsAnUnknownVariantsPath(t *testing.T) {
	const unknown = "https://www.youtube.com/s/player/0a1b2c3d/player_new_tcl.vflset/en_US/base.js"
	if got := normalizePlayerJSURL(`\/s\/player\/0a1b2c3d\/player_new_tcl.vflset\/en_US\/base.js`); got != unknown {
		t.Errorf("an unknown variant came back as %q, want its own path %q", got, unknown)
	}
	if got := pagePlayerURL(`{"jsUrl":"/s/player/0a1b2c3d/player_new_tcl.vflset/en_US/base.js"}`); got != unknown {
		t.Errorf("pagePlayerURL = %q, want %q", got, unknown)
	}
	if _, known := cipher.KnownPlayerVariant(unknown); known {
		t.Fatal("the fixture must be a variant no table names")
	}
}
