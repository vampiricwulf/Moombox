package youtube

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/cipher"
)

// TestProbesStateTheRememberedPlayersSTS: a probe-only call fetches no page,
// and used to state no signature timestamp at all — which a TV client is
// answered "The page needs to be reloaded" for (checked signed out,
// 2026-12-10), a refusal that says nothing about the broadcast. yt-dlp states
// the STS on every call of a client that takes a JS player; the probes now
// state the one of the player the last page named, read once per player.
//
// Mutants: probePlayer returning 0 (no timestamp in any body); the STS read
// on every probe (more than one player fetch); a probe with no remembered
// player sending a timestamp from nowhere.
func TestProbesStateTheRememberedPlayersSTS(t *testing.T) {
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		_, _ = io.WriteString(w, `var a={signatureTimestamp:20798,b:1};`)
	}))
	defer srv.Close()
	solver, err := cipher.NewGojaResolver(t.TempDir(), noopLogger{})
	if err != nil {
		t.Fatalf("NewGojaResolver: %v", err)
	}

	tr := serveBodies(t, nil)
	p := newRetryTestAPI()
	p.SetCipherSolver(solver)

	if _, err := p.ProbeVideoStatusAuthenticated(context.Background(), "test1234567", "vd"); err != nil {
		t.Fatalf("probe with no remembered player: %v", err)
	}
	if got := tr.of("7"); len(got) != 1 || hasAnySTS(got[0]) {
		t.Fatalf("with no remembered player the probe must state no STS; bodies %q", got)
	}

	p.rememberPlayerURL(srv.URL+"/s/player/0a1b2c3d/player_es6.vflset/en_US/base.js", "homepage")
	if _, err := p.ProbeVideoStatusAuthenticated(context.Background(), "test1234567", "vd"); err != nil {
		t.Fatalf("status probe: %v", err)
	}
	if _, err := p.ProbeVideoSchedule(context.Background(), "test1234567", "vd"); err != nil {
		t.Fatalf("schedule probe: %v", err)
	}
	if _, _, err := p.ProbeVideoDate(context.Background(), "test1234567", "vd"); err != nil {
		t.Fatalf("date probe: %v", err)
	}
	tv, web := tr.of("7"), tr.of("1")
	if len(tv) != 2 || !hasSTS(tv[1], "20798") {
		t.Errorf("TV status probe bodies %q, want the second to state signatureTimestamp 20798", tv)
	}
	if len(web) != 2 || !hasSTS(web[0], "20798") || !hasSTS(web[1], "20798") {
		t.Errorf("web probe bodies %q, want both to state signatureTimestamp 20798", web)
	}
	if n := fetches.Load(); n != 1 {
		t.Errorf("player fetched %d times for three probes, want once", n)
	}
}

// hasAnySTS reports whether a player request body states a signature
// timestamp at all.
func hasAnySTS(body string) bool {
	return strings.Contains(body, `"signatureTimestamp"`)
}
