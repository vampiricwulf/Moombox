package youtube

import (
	"context"
	"testing"
)

// sabrOnlyWithHLS is what a session YouTube forces onto SABR answers a
// Safari-identity web client with: the muxed 360p itag 18 alone with a URL,
// and the pre-merged HLS master.
func sabrOnlyWithHLS(hls string) string {
	return `{
		"playabilityStatus": {"status": "OK"},
		"videoDetails": {"videoId": "test1234567", "title": "t", "author": "a"},
		"streamingData": {"hlsManifestUrl": "` + hls + `",
			"formats": [{"itag": 18, "url": "https://example.com/18", "contentLength": "1000", "mimeType": "video/mp4; codecs=\"avc1.42001E, mp4a.40.2\"", "width": 640, "height": 360}],
			"adaptiveFormats": [{"itag": 299, "mimeType": "video/mp4; codecs=\"avc1.64002a\"", "width": 1920, "height": 1080}]}
	}`
}

// TestSafariIdentityHLSMasterIsKept is the extraction half of yt-dlp
// c7fb478d2 (#17684, for #17666). web_embedded answered with SABR alone
// still carries the HLS master its Safari identity is asked for; the gate's
// retry returns that answer although its https formats are not adequate, so
// the worker can route it to the HLS strategy. And web_safari's master is
// the signed-in extraction's where TV returned none, on whichever answer the
// extraction ends.
//
// Mutants: embeddedUsable requiring adequate formats (the age-gate rows end
// on the refusal); the web master not adopted (no master on the TV row), or
// lost when the extraction ends on web_creator's answer.
func TestSafariIdentityHLSMasterIsKept(t *testing.T) {
	const embHLS, webHLS = "https://m.example/emb.m3u8", "https://m.example/safari.m3u8"
	for _, tc := range []struct {
		name          string
		authenticated bool
		responses     map[string]string
		wantHLS       string
		wantSource    string
	}{
		{name: "public age gate: web_embedded SABR-only with a master",
			responses: map[string]string{"7": ageRestrictedBody, "56": sabrOnlyWithHLS(embHLS)},
			wantHLS:   embHLS, wantSource: "web_embedded"},
		{name: "signed-in age gate: web_embedded SABR-only with a master", authenticated: true,
			responses: map[string]string{"7": ageRestrictedBody, "1": ageRestrictedBody, "56": sabrOnlyWithHLS(embHLS)},
			wantHLS:   embHLS, wantSource: "web_embedded"},
		{name: "signed in: web_safari's master beside TV's formats", authenticated: true,
			responses: map[string]string{"7": srcBody(false, "whole", "", ""), "1": sabrOnlyWithHLS(webHLS)},
			wantHLS:   webHLS, wantSource: "web_safari"},
		{name: "signed in, TV without formats: the master survives onto web_creator's answer", authenticated: true,
			responses: map[string]string{"7": srcBody(false, "none", "", ""), "1": sabrOnlyWithHLS(webHLS), "62": srcBody(false, "whole", "", "")},
			wantHLS:   webHLS, wantSource: "web_safari"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubWatchPage(t)
			stubEmbedPage(t)
			serveBodies(t, tc.responses)
			p := newRetryTestAPI()
			get := p.GetVideoInfoPublic
			if tc.authenticated {
				get = p.GetVideoInfoAuthenticated
			}
			info, err := get(context.Background(), "test1234567")
			if err != nil {
				t.Fatalf("extraction: %v", err)
			}
			if info.PlayabilityError != PlayabilityOK {
				t.Errorf("playability %q, want the playable answer", info.PlayabilityError)
			}
			if info.HlsManifestURL != tc.wantHLS || info.HlsManifestSource != tc.wantSource {
				t.Errorf("HLS = (%q, %q), want (%q, %q)", info.HlsManifestURL, info.HlsManifestSource, tc.wantHLS, tc.wantSource)
			}
		})
	}
}
