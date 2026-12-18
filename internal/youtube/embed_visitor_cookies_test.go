package youtube

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/constants"
)

// TestWatchPageKeepsTheCookiesItsReplySet: the cookies a watch page's reply
// sets are kept on the result, as a browser's or yt-dlp's jar would hold
// them for the next request: every one the reply sets, save the consent and
// language pair the request already states and a cookie the reply clears.
// With the visitor cookie alone the embed page is served to a new visitor
// (measured 2026-12-17), so nothing is filtered by name.
func TestWatchPageKeepsTheCookiesItsReplySet(t *testing.T) {
	servePagesInBubble(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, c := range []string{
			"VISITOR_INFO1_LIVE=vis1; Domain=.youtube.com; Path=/; Secure; HttpOnly",
			"YSC=ysc1; Domain=.youtube.com; Path=/; Secure; HttpOnly",
			"PREF=f4=4000000; Domain=.youtube.com; Path=/",
			"SOCS=CAA; Domain=.youtube.com; Path=/",
			"GONE=; Domain=.youtube.com; Path=/; Max-Age=0",
			"__Secure-ROLLOUT_TOKEN=rt1; Domain=youtube.com; Path=/; Secure",
		} {
			w.Header().Add("Set-Cookie", c)
		}
		_, _ = io.WriteString(w, `<html><script>ytcfg.set({"VISITOR_DATA":"watch-visitor"});</script></html>`)
	}), 0)
	wp, err := FetchWatchPage(context.Background(), "test1234567", constants.SignedOutYouTubePageCookie)
	if err != nil {
		t.Fatalf("FetchWatchPage: %v", err)
	}
	if want := "VISITOR_INFO1_LIVE=vis1; YSC=ysc1; __Secure-ROLLOUT_TOKEN=rt1"; wp.setCookies != want {
		t.Errorf("kept %q, want %q", wp.setCookies, want)
	}
}

// TestSignedOutEmbedPageIsReadAsTheWatchPagesVisitor: a signed-out
// extraction fetches the embed page with the cookies its watch page's reply
// set beside the consent pair, so YouTube serves both pages to one visitor,
// as it does to yt-dlp, whose jar carries them (measured 2026-12-17: with
// them the embed page states the watch page's visitor, without them a new
// one). A signed-in jar sends its session, as before, and none of a page's
// own.
//
// Mutants: the cookies not carried, or never noted by the cascade (the
// header is the consent pair alone); carried into a signed-in fetch (the
// last check).
func TestSignedOutEmbedPageIsReadAsTheWatchPagesVisitor(t *testing.T) {
	const pageSet = "VISITOR_INFO1_LIVE=vis1; YSC=ysc1"
	var mu sync.Mutex
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Header.Get("Cookie")
		mu.Unlock()
		_, _ = io.WriteString(w, `<html><script>ytcfg.set({"WEB_PLAYER_CONTEXT_CONFIGS":{"WEB_PLAYER_CONTEXT_CONFIG_ID_EMBEDDED_PLAYER":{"encryptedHostFlags":"`+embedPageFlags+`"}}});</script></html>`)
	}))
	t.Cleanup(srv.Close)
	orig := constants.YouTubeURLs.Embed
	constants.YouTubeURLs.Embed = srv.URL + "/embed"
	t.Cleanup(func() { constants.YouTubeURLs.Embed = orig })

	var pr map[string]any
	if err := json.Unmarshal([]byte(ageRestrictedBody), &pr); err != nil {
		t.Fatal(err)
	}
	origWP := fetchWatchPage
	fetchWatchPage = func(context.Context, string, string) (*WatchPageResult, error) {
		return &WatchPageResult{Ytcfg: DefaultYtcfg(), PlayerResponse: pr, setCookies: pageSet}, nil
	}
	t.Cleanup(func() { fetchWatchPage = origWP })
	serveAgeGate(t, nil)

	_, _ = newRetryTestAPI().GetVideoInfoPublic(context.Background(), "test1234567")
	mu.Lock()
	sent := got
	mu.Unlock()
	if want := constants.SignedOutYouTubePageCookie + "; " + pageSet; sent != want {
		t.Errorf("embed page Cookie = %q, want %q", sent, want)
	}

	jar, _ := loadAccountJar(t, accountCookies("a"))
	in := NewPlayerAPI(NewAuth(jar, noopLogger{}), noopLogger{})
	ctx := withExtractionState(context.Background())
	extractionStateFrom(ctx).noteWatchPageCookies(pageSet)
	if h := in.embedPageCookieHeader(ctx); h != in.auth.PageCookieHeader() {
		t.Errorf("a signed-in embed page fetch does not send the jar's page cookies alone (%d bytes against %d)", len(h), len(in.auth.PageCookieHeader()))
	}
}
