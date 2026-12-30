package worker

import (
	"context"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// TestRefreshGvsCredentialsRunsTheURLHalfAfterAMintThatFailed pins the call
// site's half of the waiting rule (owner ruling: "don't wait when time is
// short"). The 403 recovery's mint runs under the refresh's own deadline,
// which is at most 45 s away (credentialRefreshTimeoutFor): too near to wait
// for a script worker while none can be started (jshost.MayWait). Such a mint
// fails at once, and the recovery then re-fetches the player response under
// that same context and installs the fresh URL. The minter here is a fake
// that fails at once.
//
// Mutants: a mint given no deadline, or one a minute away or more (it would
// wait for a worker); a mint given a context of its own that the URL half
// does not share, or a refresh that gives up when the mint fails (the
// re-fetch never runs).
func TestRefreshGvsCredentialsRunsTheURLHalfAfterAMintThatFailed(t *testing.T) {
	var mintDeadline time.Time
	fake := &fakePotProvider{generate: func(ctx context.Context, _ string, _ bool) (string, error) {
		if jshost.MayWait(ctx) {
			t.Error("the mint's context lets it wait for a script worker while none can be started")
		}
		mintDeadline, _ = ctx.Deadline()
		return "", jshost.ErrUnavailable
	}}

	refetched := false
	orig := refreshVideoInfo
	refreshVideoInfo = func(_ *youtube.Service, ctx context.Context, _ string) (*youtube.VideoInfo, error) {
		refetched = true
		if err := ctx.Err(); err != nil {
			t.Errorf("the player response re-fetch got a dead context (%v) after the mint failed", err)
		}
		if dl, ok := ctx.Deadline(); !ok || !dl.Equal(mintDeadline) {
			t.Errorf("the re-fetch's deadline = %v (set: %v), want the mint's own %v: the two share one budget", dl, ok, mintDeadline)
		}
		return &youtube.VideoInfo{
			PlayerURL:      "https://www.youtube.com/s/player/deadbeef/player.js",
			GvsBinding:     "vd-123",
			GvsBindingKind: youtube.BindingVisitorData,
			Formats:        []youtube.Format{{Itag: 140, URL: "https://fresh.invalid/videoplayback?id=2&n=abc123", Source: "web_creator"}},
		}, nil
	}
	t.Cleanup(func() { refreshVideoInfo = orig })

	solver := &orderedSolver{onN: func(context.Context, string, string) (string, error) { return "decrypted-n", nil }}
	job := &JobContext{Job: &database.Job{ID: "test-job", VideoID: "vid1"}, YT: youtube.NewService(nil, &discardLogger{}), Logger: &discardLogger{}}
	videoInfo := &youtube.VideoInfo{
		PlayerURL: "https://www.youtube.com/s/player/deadbeef/player.js",
		Formats:   []youtube.Format{{Itag: 140, URL: "https://setup.invalid/videoplayback?id=1&n=abc123", Source: "web_creator"}},
	}

	// A parent with no deadline: the mint's deadline is the refresh's own.
	baseURL, token := refreshGvsCredentials(context.Background(), job, videoInfo, 140, solver, &linkHolder{}, fake, "vd-123", "test")

	if !refetched {
		t.Fatal("the player response was not re-fetched after the mint failed; the URL half must still run")
	}
	if token != "" {
		t.Errorf("token = %q, want none: the mint failed", token)
	}
	if baseURL == "" {
		t.Error("no fresh URL was installed; the URL half ran on a live context and should have resolved it")
	}
}
