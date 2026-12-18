package youtube

import (
	"context"
	"net/http"
	"slices"
	"testing"
)

// visionosExtraBody is adequateOKBody's two streams and one more, 251, that
// only this client lists.
const visionosExtraBody = `{
	"playabilityStatus": {"status": "OK"},
	"videoDetails": {"videoId": "test1234567", "title": "t", "author": "a"},
	"streamingData": {"adaptiveFormats": [
		{"itag": 299, "url": "https://visionos.example/v", "mimeType": "video/mp4; codecs=\"avc1.64002a\"", "width": 1920, "height": 1080},
		{"itag": 140, "url": "https://visionos.example/a", "mimeType": "audio/mp4; codecs=\"mp4a.40.2\""},
		{"itag": 251, "url": "https://visionos.example/o", "mimeType": "audio/webm; codecs=\"opus\""}
	]}
}`

// TestPublicCascadeAsksVisionOSBesideTV: the signed-out cascade asks visionos
// on every extraction, as yt-dlp's _DEFAULT_CLIENTS (tv_samsung, visionos,
// web) does, and not only when TV came back short. Its copies stay in the
// last-resort tier: TV keeps the streams both list, visionos adds the one
// only it has. android_vr is still asked only when the chain runs.
func TestPublicCascadeAsksVisionOSBesideTV(t *testing.T) {
	stubWatchPage(t)
	tr := &clientKeyedTransport{responses: map[string]struct {
		status int
		body   string
	}{
		"7":   {http.StatusOK, adequateOKBody},
		"101": {http.StatusOK, visionosExtraBody},
		"28":  {http.StatusOK, adequateOKBody},
	}}
	orig := apiClient
	apiClient = &http.Client{Transport: tr}
	t.Cleanup(func() { apiClient = orig })

	info, err := newRetryTestAPI().GetVideoInfoPublic(context.Background(), "test1234567")
	if err != nil {
		t.Fatalf("GetVideoInfoPublic: %v", err)
	}
	if want := []string{"7", "101"}; !slices.Equal(tr.calls, want) {
		t.Fatalf("player calls = %v, want %v", tr.calls, want)
	}
	src := map[int]string{}
	for _, f := range info.Formats {
		src[f.Itag] = f.Source
	}
	if src[299] != "tv_public" || src[140] != "tv_public" {
		t.Errorf("streams TV lists came from %q and %q, want tv_public for both", src[299], src[140])
	}
	if src[251] != "visionos" {
		t.Errorf("the stream only visionos lists came from %q, want visionos", src[251])
	}
}

// TestPublicCascadeAsksVisionOSOnce: with TV short of formats the chain runs,
// and it takes the answer the cascade already has instead of asking visionos
// again.
func TestPublicCascadeAsksVisionOSOnce(t *testing.T) {
	stubWatchPage(t)
	tr := &clientKeyedTransport{responses: map[string]struct {
		status int
		body   string
	}{
		"7":   {http.StatusOK, audioOnlyOKBody},
		"101": {http.StatusOK, visionosExtraBody},
		"28":  {http.StatusOK, adequateOKBody},
	}}
	orig := apiClient
	apiClient = &http.Client{Transport: tr}
	t.Cleanup(func() { apiClient = orig })

	info, err := newRetryTestAPI().GetVideoInfoPublic(context.Background(), "test1234567")
	if err != nil {
		t.Fatalf("GetVideoInfoPublic: %v", err)
	}
	n := 0
	for _, c := range tr.calls {
		if c == "101" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("visionos asked %d times (calls %v), want once", n, tr.calls)
	}
	seen := map[int]int{}
	for _, f := range info.Formats {
		seen[f.Itag]++
	}
	if seen[299] != 1 || seen[251] != 1 {
		t.Errorf("visionos's formats in the result: 299 x%d, 251 x%d, want one of each", seen[299], seen[251])
	}
}
