package youtube

import (
	"context"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/constants"
)

// kidsRefusedBody is what visionos and android_vr answer a "made for kids"
// video with: neither serves one (yt-dlp says so above each client).
const kidsRefusedBody = `{
	"playabilityStatus": {"status": "UNPLAYABLE", "reason": "This video is not available"},
	"videoDetails": {"videoId": "test1234567", "title": "t", "author": "a"}
}`

// noFormatsOKBody is a playable answer with nothing to download.
const noFormatsOKBody = `{
	"playabilityStatus": {"status": "OK"},
	"videoDetails": {"videoId": "test1234567", "title": "t", "author": "a"},
	"streamingData": {}
}`

// TestMadeForKidsFallsBackToIOSProducer is yt-dlp 7940e14e3 (#17866): a
// video the watch page calls "made for kids", refused UNPLAYABLE (or ERROR)
// by the cookieless clients, is asked of ios_producer, and of web_embedded
// when that has nothing either. A page that does not say so asks neither,
// and neither does a refusal that is not UNPLAYABLE or ERROR.
//
// Mutants: the page's word ignored (the "page does not say so" row asks
// ios_producer); the refusal's status ignored (the sign-in row asks it);
// ios_producer's answer not returned (the first row's formats are not its);
// web_embedded not asked behind an empty ios_producer; web_embedded asked
// where ios_producer served the video.
func TestMadeForKidsFallsBackToIOSProducer(t *testing.T) {
	const (
		tv, vision, vr = "7", "101", "28"
		ios, embedded  = "92", "56"
	)
	if constants.IOSProducerClient.ClientID != ios {
		t.Fatalf("ios_producer's client id is %q, want yt-dlp's 92", constants.IOSProducerClient.ClientID)
	}
	signIn := `{"playabilityStatus": {"status": "LOGIN_REQUIRED", "reason": "Sign in to confirm you’re not a bot"}, "videoDetails": {"videoId": "test1234567", "title": "t", "author": "a"}}`
	for _, tc := range []struct {
		name         string
		kidsPage     bool
		responses    map[string]string
		wantIOS      int
		wantEmbedded int
		wantSource   string
	}{
		{
			name: "refused, page says made for kids: ios_producer serves it", kidsPage: true,
			responses: map[string]string{tv: noFormatsOKBody, vision: kidsRefusedBody, vr: kidsRefusedBody},
			wantIOS:   1, wantSource: "ios_producer",
		},
		{
			name: "ios_producer has nothing: web_embedded is asked", kidsPage: true,
			responses: map[string]string{tv: noFormatsOKBody, vision: kidsRefusedBody, vr: kidsRefusedBody, ios: kidsRefusedBody},
			wantIOS:   1, wantEmbedded: 1, wantSource: "web_embedded",
		},
		{
			name:      "page does not say so: neither is asked",
			responses: map[string]string{tv: noFormatsOKBody, vision: kidsRefusedBody, vr: kidsRefusedBody},
		},
		{
			name: "another refusal: neither is asked", kidsPage: true,
			responses: map[string]string{tv: noFormatsOKBody, vision: signIn, vr: signIn},
		},
		{
			name: "visionos serves it: neither is asked", kidsPage: true,
			responses:  map[string]string{tv: noFormatsOKBody},
			wantSource: "visionos",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := fetchWatchPage
			fetchWatchPage = func(context.Context, string, string) (*WatchPageResult, error) {
				return &WatchPageResult{Ytcfg: DefaultYtcfg(), MadeForKids: tc.kidsPage}, nil
			}
			t.Cleanup(func() { fetchWatchPage = orig })
			stubEmbedPage(t)
			tr := serveBodies(t, tc.responses)
			info, err := newRetryTestAPI().GetVideoInfoPublic(context.Background(), "test1234567")
			if err != nil {
				t.Fatalf("GetVideoInfoPublic: %v", err)
			}
			if n := len(tr.of(ios)); n != tc.wantIOS {
				t.Errorf("ios_producer asked %d times, want %d", n, tc.wantIOS)
			}
			if n := len(tr.of(embedded)); n != tc.wantEmbedded {
				t.Errorf("web_embedded asked %d times, want %d", n, tc.wantEmbedded)
			}
			if tc.wantSource == "" {
				return
			}
			if len(info.Formats) == 0 {
				t.Fatalf("no formats; want %s's", tc.wantSource)
			}
			for _, f := range info.Formats {
				if f.Source != tc.wantSource {
					t.Errorf("itag %d served from %q, want %q", f.Itag, f.Source, tc.wantSource)
				}
			}
		})
	}
}

// TestWatchPageReadsMadeForKids: the page's own text is the flag.
func TestWatchPageReadsMadeForKids(t *testing.T) {
	for body, want := range map[string]bool{
		`<html>"text":"This video is made for kids"</html>`: true,
		`<html>nothing of the sort</html>`:                  false,
	} {
		stubPageGet(t, body)
		wp, err := FetchWatchPage(context.Background(), "test1234567", "")
		if err != nil {
			t.Fatalf("FetchWatchPage: %v", err)
		}
		if wp.MadeForKids != want {
			t.Errorf("MadeForKids = %v for %q, want %v", wp.MadeForKids, body, want)
		}
	}
}
