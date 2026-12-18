package youtube

import (
	"context"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// TestOneSignedOutVisitor: under the live port check's helper, a second
// signed-out page fetch carries the cookies the first one's reply set, a
// cookie the request already names is not sent twice, and a fetch that
// carries a session gets none of them.
func TestOneSignedOutVisitor(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	n := 0
	servePagesInBubble(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Cookie"))
		n++
		if n == 1 {
			w.Header().Add("Set-Cookie", "VISITOR_INFO1_LIVE=first; Path=/")
			w.Header().Add("Set-Cookie", "YSC=y1; Path=/")
		} else {
			w.Header().Add("Set-Cookie", "VISITOR_INFO1_LIVE=later; Path=/")
		}
		mu.Unlock()
		_, _ = io.WriteString(w, "<html></html>")
	}), 0)
	oneSignedOutVisitor(t)

	get := func(cookie string) {
		t.Helper()
		_, _, err := fetchYouTubePage(context.Background(), "page", "https://www.youtube.com/x", time.Second,
			map[string]string{"Cookie": cookie}, utils.MaxFetchBodySize)
		if err != nil {
			t.Fatal(err)
		}
	}
	pair := constants.SignedOutYouTubePageCookie
	get(pair)
	get(pair)
	get(pair + "; YSC=own")
	get("SAPISID=s; LOGIN_INFO=l")

	want := []string{
		pair,
		pair + "; VISITOR_INFO1_LIVE=first; YSC=y1",
		pair + "; YSC=own; VISITOR_INFO1_LIVE=first",
		"SAPISID=s; LOGIN_INFO=l",
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != len(want) {
		t.Fatalf("fetches seen: %d, want %d", len(seen), len(want))
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("fetch %d Cookie = %q, want %q", i+1, seen[i], want[i])
		}
	}
}
