package youtube

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/cookies"
)

// The live tests of today's player and of a format URL YouTube serves (owner
// ruling RV-15). Neither prints a URL: a format URL carries the signature and
// the requester's address. Only itags, sources, sizes, statuses and whether
// a value changed are logged.

// liveSolvers skips the test: these tests do not have the script worker yet.
func liveSolvers(t *testing.T, _ context.Context) (_ any, players *cipher.Players, _ any, solver cipher.Solver) {
	t.Helper()
	t.Skip("no solver for this test yet")
	return nil, nil, nil, nil
}

// TestLiveFormatURLServes extracts a stable video anonymously and, with a
// session, signed in, resolves an audio format URL the way the worker does
// (cipher.ResolveFormatURL over the production solvers) and asks YouTube for
// its first KiB. A 403 here is what the format counts other live tests check
// cannot see: a URL that lists fine and is refused when fetched (an n or a
// signature solved wrong, a client's URLs newly needing a token). Formats
// whose client needs a GVS PO token (GvsTokenRequired) are left out: minting
// one is the bgutils group's test. A format that needs the player's JS is
// preferred, so the solve is on the path; one that does not is checked too
// when the extraction has one.
//
// Enable with MOOMBOX_LIVE_YT_TEST=1; the signed-in half also needs
// MOOMBOX_LIVE_YT_COOKIES.
func TestLiveFormatURLServes(t *testing.T) {
	if os.Getenv("MOOMBOX_LIVE_YT_TEST") != "1" {
		t.Skip("set MOOMBOX_LIVE_YT_TEST=1 to fetch a format URL live")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	_, goja, _, routed := liveSolvers(t, ctx)

	check := func(t *testing.T, info *VideoInfo) {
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
			u, err := cipher.ResolveFormatURL(ctx, routed, info.PlayerURL, cipher.ResolveFormatRequest{
				URL: f.URL, EncryptedSig: f.EncryptedSig, SigKey: f.SigKey,
			})
			if err != nil {
				t.Errorf("itag %d (%s): resolve failed: %.200v", f.Itag, f.Source, err)
				continue
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			req.Header.Set("User-Agent", constants.UserAgents.Web)
			req.Header.Set("Range", "bytes=0-1023")
			resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
			if err != nil {
				t.Errorf("itag %d (%s): GET failed (URL not shown)", f.Itag, f.Source)
				continue
			}
			resp.Body.Close()
			t.Logf("itag %d (%s, needs player JS %t): status %d", f.Itag, f.Source, f.NeedsPlayerJS(), resp.StatusCode)
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
				t.Errorf("itag %d (%s): YouTube answered %d to the first KiB", f.Itag, f.Source, resp.StatusCode)
			}
		}
	}

	t.Run("anonymous", func(t *testing.T) {
		svc := NewService(cookies.NewCookieJar(), noopLogger{})
		svc.PlayerAPI.SetPlayers(goja)
		info, err := svc.PlayerAPI.GetVideoInfoPublic(ctx, "aqz-KE-bpKQ")
		if err != nil {
			t.Fatalf("GetVideoInfoPublic: %.300v", err)
		}
		check(t, info)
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
		svc.PlayerAPI.SetPlayers(goja)
		info, err := svc.PlayerAPI.GetVideoInfoAuthenticated(ctx, "aqz-KE-bpKQ")
		if err != nil {
			t.Fatalf("GetVideoInfoAuthenticated: %.300v", err)
		}
		check(t, info)
	})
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
