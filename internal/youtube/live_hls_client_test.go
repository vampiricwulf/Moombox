package youtube

import (
	"context"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/constants"
)

// TestLiveExtractionAsksAnHLSClient is yt-dlp 1cc573c4f (#18251): a live
// stream's extraction asks one more client for its HLS master — android
// signed out, mweb signed in — and that master becomes the extraction's,
// under its client's label. mweb's formats join the pool behind the others';
// android's are left out (no token can be minted for them). A stream that is
// not live asks neither, and a live one that already has a master asks
// neither.
//
// Mutants: the step not run (no call, no master); the cascades swapped
// (android asked with a session); android's formats pooled; the master
// adopted without its label (its token policy would be read off ""); the
// client asked for a VOD, or over a master the extraction already has.
func TestLiveExtractionAsksAnHLSClient(t *testing.T) {
	const (
		tv, web       = "7", "1"
		android, mweb = "3", "2"
		liveHLS       = "https://m.example/live.m3u8"
		tvHLS         = "https://m.example/tv.m3u8"
	)
	if constants.AndroidClient.ClientID != android || constants.MWebClient.ClientID != mweb {
		t.Fatalf("client ids: android %q, mweb %q; want yt-dlp's 3 and 2", constants.AndroidClient.ClientID, constants.MWebClient.ClientID)
	}
	// The extra client's own formats: an itag no other client returns.
	extra := `{
		"playabilityStatus": {"status": "OK"},
		"videoDetails": {"videoId": "test1234567", "title": "t", "author": "a", "isLive": true, "isLiveContent": true},
		"streamingData": {"hlsManifestUrl": "` + liveHLS + `", "adaptiveFormats": [
			{"itag": 136, "url": "https://example.com/extra", "mimeType": "video/mp4; codecs=\"avc1.4d401f\"", "width": 1280, "height": 720}
		]}
	}`
	for _, tc := range []struct {
		name          string
		authenticated bool
		tvBody        string
		wantClient    string // "" when neither may be asked
		wantHLS       string
		wantHLSSource string
		want136       string // the source itag 136 is pooled from, "" for absent
	}{
		{name: "signed out, live, no master: android", tvBody: srcBody(true, "adequate", "", ""),
			wantClient: android, wantHLS: liveHLS, wantHLSSource: "android"},
		{name: "signed in, live, no master: mweb", authenticated: true, tvBody: srcBody(true, "adequate", "", ""),
			wantClient: mweb, wantHLS: liveHLS, wantHLSSource: "mweb", want136: "mweb"},
		{name: "signed out, live with a master: not asked", tvBody: srcBody(true, "adequate", "", tvHLS),
			wantHLS: tvHLS, wantHLSSource: "tv_public"},
		{name: "signed in, live with a master: not asked", authenticated: true, tvBody: srcBody(true, "adequate", "", tvHLS),
			wantHLS: tvHLS, wantHLSSource: "tv_auth"},
		{name: "signed out, not live: not asked", tvBody: srcBody(false, "whole", "", "")},
		{name: "signed in, not live: not asked", authenticated: true, tvBody: srcBody(false, "whole", "", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubWatchPage(t)
			// web answers as tv does, so the signed-in rows' web_safari call
			// brings no master of its own.
			tr := serveBodies(t, map[string]string{tv: tc.tvBody, web: tc.tvBody, android: extra, mweb: extra,
				"28": srcBody(true, "adequate", "", "")})
			p := newRetryTestAPI()
			get := p.GetVideoInfoPublic
			if tc.authenticated {
				get = p.GetVideoInfoAuthenticated
			}
			info, err := get(context.Background(), "test1234567")
			if err != nil {
				t.Fatalf("extraction: %v", err)
			}
			for _, c := range []string{android, mweb} {
				want := 0
				if c == tc.wantClient {
					want = 1
				}
				if n := len(tr.of(c)); n != want {
					t.Errorf("client %s asked %d times, want %d", c, n, want)
				}
			}
			if info.HlsManifestURL != tc.wantHLS || info.HlsManifestSource != tc.wantHLSSource {
				t.Errorf("HLS = (%q, %q), want (%q, %q)", info.HlsManifestURL, info.HlsManifestSource, tc.wantHLS, tc.wantHLSSource)
			}
			got136 := ""
			for _, f := range info.Formats {
				if f.Itag == 136 {
					got136 = f.Source
				}
			}
			if got136 != tc.want136 {
				t.Errorf("itag 136 pooled from %q, want %q", got136, tc.want136)
			}
		})
	}
	if GvsTokenRequired("android") || !GvsTokenRequired("mweb") || GvsTokenRequired("ios_producer") {
		t.Error("GVS token policy: android and ios_producer take none, mweb takes the web family's")
	}
}
