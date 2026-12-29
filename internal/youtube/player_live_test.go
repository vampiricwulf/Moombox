package youtube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// The live tests of today's player and of a format URL YouTube serves (owner
// ruling RV-15). Neither prints a URL: a format URL carries the signature and
// the requester's address. Only player IDs, itags, sources, sizes, times,
// statuses and what a format needed are logged.

// liveSolver is what cmd/moombox builds to solve YouTube's challenges: the
// host, whose script worker is this test program (TestMain), the player files,
// and the solver over both. The folders are new, so nothing is known before.
func liveSolver(t *testing.T) (*jshost.Host, *cipher.GojaResolver, workerSolver) {
	t.Helper()
	host := jshost.New(jshost.Options{
		Exe:    jshost.SelfPath,
		Args:   []string{wire.Arg, wire.Protocol},
		Idle:   30 * time.Second,
		Logger: noopLogger{},
	})
	t.Cleanup(host.Close)
	players, err := cipher.NewGojaResolver(t.TempDir(), noopLogger{})
	if err != nil {
		t.Fatalf("player files: %v", err)
	}
	store := cipher.NewCompiledStore(t.TempDir(), noopLogger{})
	return host, players, workerSolver{cipher.NewWorkerSolver(host, players, store, noopLogger{}), store}
}

type workerSolver struct {
	*cipher.WorkerSolver
	store *cipher.CompiledStore
}

// Batch is what cipher.Solver asks for and nobody here calls.
func (workerSolver) Batch(context.Context, string, []string, []string) (sigs, ns map[string]string, err error) {
	return nil, nil, errors.New("not here")
}

// answeredBy says who has given the last answer for a player, and with which of
// its scripts. The solver keeps no other file of the player than that one's.
func (s workerSolver) answeredBy(playerURL string) string {
	for _, script := range []string{cipher.VariantMain, cipher.VariantTV} {
		if file, ok := s.store.Get(cipher.PlayerIDFromURL(playerURL), script); ok {
			return file.By + "/" + script
		}
	}
	return "nobody"
}

// TestLiveCurrentPlayerSolves has the Go port of ejs and ejs itself solve
// today's player, the one YouTube's homepage names. When YouTube changes its
// player, the first question is which of the two can still do it: Moombox goes
// on with ejs when the port cannot. So each is asked on its own, whatever comes
// of the other: for a signature and for an n, with the main script of the
// player in both families. Where both answer, the answers are the same.
//
// The last line says it in short. Whether YouTube accepts the answers is for
// TestLiveFormatURLServes.
//
// Enable with MOOMBOX_LIVE_YT_TEST=1 (network).
func TestLiveCurrentPlayerSolves(t *testing.T) {
	if os.Getenv("MOOMBOX_LIVE_YT_TEST") != "1" {
		t.Skip("set MOOMBOX_LIVE_YT_TEST=1 to solve today's player live")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	host, players, _ := liveSolver(t)

	page, _, err := fetchClientConfigPageHTTP(ctx, constants.ConfigPageWeb, constants.UserAgents.Web, constants.SignedOutYouTubePageCookie)
	if err != nil {
		t.Fatalf("homepage: %v", err)
	}
	playerURL := pagePlayerURL(string(page))
	if playerURL == "" {
		t.Fatal("the homepage named no player")
	}
	t.Log(solveBothFamilies(t, ctx, host, players, playerURL))
}

// solveBothFamilies solves a player in both families, and says in short who
// could do it.
func solveBothFamilies(t *testing.T, ctx context.Context, host *jshost.Host, players *cipher.GojaResolver, playerURL string) string {
	var said []string
	for _, family := range []struct {
		name string
		tcl  bool
	}{{"main", false}, {"tcl", true}} {
		what := "not asked" // -run can leave any part of this out
		t.Run(family.name, func(t *testing.T) {
			what = "its script did not come"
			id := cipher.PlayerIDFromURL(cipher.PlayerURLOfFamily(playerURL, family.tcl))
			body, err := players.PlayerBody(ctx, id, cipher.VariantMain)
			if err != nil {
				t.Fatalf("player %s: %v", id, err)
			}
			t.Logf("player %s: %d bytes", id, len(body.JS))
			var port, ejs solvedBy
			t.Run(wire.ByPort, func(t *testing.T) { port.solve(t, ctx, host, wire.ByPort, id, body.JS) })
			t.Run(wire.ByEjs, func(t *testing.T) { ejs.solve(t, ctx, host, wire.ByEjs, id, body.JS) })
			what = fmt.Sprintf("the port %s, ejs %s", port, ejs)
			var differ []string
			if port.sig != "" && ejs.sig != "" && port.sig != ejs.sig {
				differ = append(differ, "signatures")
			}
			if port.n != "" && ejs.n != "" && port.n != ejs.n {
				differ = append(differ, "answers to the n")
			}
			if differ != nil {
				what += ", but they give different " + strings.Join(differ, " and ")
				t.Error(what)
			}
		})
		said = append(said, family.name+": "+what)
	}
	return fmt.Sprintf("player %s, %s", cipher.PlayerIDOf(playerURL), strings.Join(said, "; "))
}

// solvedBy holds the answers of a player that one of the two has prepared, ""
// for none.
type solvedBy struct {
	asked  bool
	sig, n string
}

func (s solvedBy) String() string {
	switch {
	case !s.asked:
		return "was not asked"
	case s.sig != "" && s.n != "":
		return "solves both"
	case s.sig != "":
		return "solves the signature only"
	case s.n != "":
		return "solves the n only"
	}
	return "solves nothing"
}

// solve has the script worker prepare the player by the port or by ejs, and
// then asks it for a signature and for an n. The worker refuses an answer that
// is none, such as the challenge itself.
func (s *solvedBy) solve(t *testing.T, ctx context.Context, host *jshost.Host, by, id, js string) {
	const sig = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_.0123456789ab"
	const n = "abcdefghij_12345"

	s.asked = true
	start := time.Now()
	took := func() time.Duration {
		d := time.Since(start).Round(time.Millisecond)
		start = time.Now()
		return d
	}
	code, err := host.PreparePlayer(ctx, by, []byte(js))
	if err != nil {
		t.Fatalf("cannot prepare it: %v", err)
	}
	t.Logf("prepared in %v: %d bytes", took(), len(code))
	name := id + "-" + by
	if err := host.LoadPlayer(ctx, name, code); err != nil {
		t.Fatalf("what it has prepared cannot be loaded: %v", err)
	}
	t.Logf("loaded in %v", took())
	if out, err := host.SolvePlayer(ctx, name, []string{sig}, nil); err != nil {
		t.Errorf("no signature: %v", err)
	} else {
		s.sig = out.Sigs[sig]
		t.Logf("a signature in %v", took())
	}
	if out, err := host.SolvePlayer(ctx, name, nil, []string{n}); err != nil {
		t.Errorf("no answer to an n: %v", err)
	} else {
		s.n = out.Ns[n]
		t.Logf("an n in %v", took())
	}
}

// TestLiveFormatURLServes extracts a stable video anonymously and, with a
// session, signed in, resolves an audio format URL the way the worker does
// (cipher.ResolveFormatURL with the format's own player) and asks YouTube for
// its first KiB. A 403 here is what the format counts other live tests check
// cannot see: a URL that lists fine and is refused when fetched (an n or a
// signature solved wrong, a client's URLs newly needing a token). Formats
// whose client needs a GVS PO token (GvsTokenRequired) are left out: they are
// for the tests of the tokens. A format that needs the player's JS is
// preferred, so the solve is on the path; one that does not is checked too
// when the extraction has one. What each needed is logged, and who has answered.
// Where no format needed an answer, YouTube has accepted none, and the test is
// skipped at its end.
//
// Enable with MOOMBOX_LIVE_YT_TEST=1; the signed-in half also needs
// MOOMBOX_LIVE_YT_COOKIES.
func TestLiveFormatURLServes(t *testing.T) {
	if os.Getenv("MOOMBOX_LIVE_YT_TEST") != "1" {
		t.Skip("set MOOMBOX_LIVE_YT_TEST=1 to fetch a format URL live")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	_, players, solver := liveSolver(t)
	needed := false // did a format need an answer of its player?

	t.Run("anonymous", func(t *testing.T) {
		svc := NewService(cookies.NewCookieJar(), noopLogger{})
		svc.PlayerAPI.SetPlayers(players)
		info, err := svc.PlayerAPI.GetVideoInfoPublic(ctx, "aqz-KE-bpKQ")
		if err != nil {
			t.Fatalf("GetVideoInfoPublic: %.300v", err)
		}
		needed = checkFormatURLs(t, ctx, solver, info) || needed
	})
	t.Run("signed_in", func(t *testing.T) {
		path := liveCookieFile(t, "MOOMBOX_LIVE_YT_COOKIES")
		if path == "" {
			t.Skip("set MOOMBOX_LIVE_YT_COOKIES=<path to a signed-in Netscape cookie file> for the signed-in half")
		}
		jar := cookies.NewCookieJar()
		if err := jar.Load(path); err != nil {
			t.Fatalf("load cookie file: %v", err)
		}
		svc := NewService(jar, noopLogger{})
		if !svc.HasAnyAuthCookie() {
			t.Fatal("that cookie file carries no YouTube auth cookie")
		}
		svc.PlayerAPI.SetPlayers(players)
		info, err := svc.PlayerAPI.GetVideoInfoAuthenticated(ctx, "aqz-KE-bpKQ")
		if err != nil {
			t.Fatalf("GetVideoInfoAuthenticated: %.300v", err)
		}
		needed = checkFormatURLs(t, ctx, solver, info) || needed
	})
	if !needed && !t.Failed() {
		t.Skip("no format needed an answer of its player, so YouTube has accepted none")
	}
}

// checkFormatURLs asks for the first KiB of up to two audio formats of a
// video: one that needs an answer of its player, and one that does not. It
// reports whether there was one that needs an answer.
func checkFormatURLs(t *testing.T, ctx context.Context, solver workerSolver, info *VideoInfo) (needed bool) {
	var withJS, without *Format
	for i := range info.Formats {
		f := &info.Formats[i]
		if !f.IsAudio() || f.IsVideo() || GvsTokenRequired(f.Source) || (f.URL == "" && f.EncryptedSig == "") {
			continue
		}
		if f.NeedsPlayerJS() {
			if withJS == nil {
				withJS = f
			}
		} else if without == nil {
			without = f
		}
	}
	if withJS == nil && without == nil {
		t.Skipf("the extraction (%d formats) kept no audio format whose client needs no GVS token", len(info.Formats))
	}
	for _, f := range []*Format{withJS, without} {
		if f == nil {
			continue
		}
		playerURL := f.SolverPlayerURL(info.PlayerURL)
		what := fmt.Sprintf("itag %d (%s, needs %s)", f.Itag, f.Source, needsOfPlayer(f, playerURL))
		awaitAd(t, ctx, what, f)
		u, err := cipher.ResolveFormatURL(ctx, solver, playerURL, cipher.ResolveFormatRequest{
			URL: f.URL, EncryptedSig: f.EncryptedSig, SigKey: f.SigKey,
		})
		if err != nil {
			t.Errorf("%s: resolve failed: %.200v", what, err)
			continue
		}
		if f.NeedsPlayerJS() {
			what += ", last answered by " + solver.answeredBy(playerURL)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header.Set("User-Agent", constants.UserAgents.Web)
		req.Header.Set("Range", "bytes=0-1023")
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Errorf("%s: GET failed (URL not shown)", what)
			continue
		}
		resp.Body.Close()
		t.Logf("%s: status %d", what, resp.StatusCode)
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			t.Errorf("%s: YouTube answered %d to the first KiB", what, resp.StatusCode)
		}
	}
	return withJS != nil
}

// awaitAd waits until YouTube serves a format. A response with a pre-roll ad
// serves no media until the ad may be skipped (playbackAvailableAt); asked
// sooner, YouTube answers 403.
func awaitAd(t *testing.T, ctx context.Context, what string, f *Format) {
	wait := time.Until(f.AvailableAt)
	if wait <= 0 {
		return
	}
	t.Logf("%s: waiting %s for the pre-roll ad", what, wait.Round(time.Second))
	select {
	case <-time.After(wait + time.Second):
	case <-ctx.Done():
	}
}

// needsOfPlayer says what a format needs of its player before it can be
// fetched.
func needsOfPlayer(f *Format, playerURL string) string {
	what := "a signature and an n"
	switch sig, n := f.EncryptedSig != "", cipher.HasNChallenge(f.URL); {
	case !sig && !n:
		return "nothing of a player"
	case !n:
		what = "a signature"
	case !sig:
		what = "an n"
	}
	return what + " of player " + cipher.PlayerIDFromURL(playerURL)
}

// TestLiveMembershipTabParses fetches a channel's /membership tab with the
// session, through both readers the feed monitor and the backfill scan use
// (FetchMembershipVideos, FetchChannelTabPage). The account need not be a
// member: what is checked is that the page comes back signed in, that both
// readers take it without an error, and what they read (counts only). A
// login wall, or a reader that no longer recognises the page, fails here
// rather than as members-only streams that are silently never found.
//
// Enable with MOOMBOX_LIVE_YT_COOKIES=<path to a signed-in Netscape cookie
// file>.
func TestLiveMembershipTabParses(t *testing.T) {
	path := liveCookieFile(t, "MOOMBOX_LIVE_YT_COOKIES")
	if path == "" {
		t.Skip("set MOOMBOX_LIVE_YT_COOKIES=<path to a signed-in Netscape cookie file> to read a membership tab live")
	}
	jar := cookies.NewCookieJar()
	if err := jar.Load(path); err != nil {
		t.Fatalf("load cookie file: %v", err)
	}
	svc := NewService(jar, noopLogger{})
	if !svc.HasAnyAuthCookie() {
		t.Fatal("that cookie file carries no YouTube auth cookie")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// A large channel with memberships on: Hololive's Usada Pekora.
	const channel = "UC1DCedRgGHBdm81E1llLhOQ"
	vids, auth, access, err := svc.FetchMembershipVideos(ctx, channel)
	if err != nil {
		t.Fatalf("membership page: %.300v", err)
	}
	t.Logf("membership page: session %s, member access %t, %d videos", auth, access, len(vids))
	if auth != SessionAuthLoggedIn {
		t.Errorf("the membership page's session verdict = %q, want %q", auth, SessionAuthLoggedIn)
	}

	page, err := svc.FetchChannelTabPage(ctx, channel, "membership", "")
	if err != nil {
		t.Fatalf("membership tab through /browse: %.300v", err)
	}
	t.Logf("membership tab through /browse: %d items, more pages %t", len(page.Items), page.Continuation != "")
	if access && len(vids) > 0 && len(page.Items) == 0 {
		t.Error("the page lists members-only videos but the /browse reader read none")
	}
}
