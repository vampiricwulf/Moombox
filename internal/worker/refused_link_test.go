package worker

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// recordingMaker is a token maker that records what it was told, in order. The tests
// about refused links put it behind a real provider: the recovery reaches the caches
// only through that (asPotProvider), never through a fake minter.
type recordingMaker struct {
	mu    sync.Mutex
	calls []string
}

func (m *recordingMaker) note(call string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, call)
}

func (m *recordingMaker) told() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

func (m *recordingMaker) Mint(_ context.Context, binding string, fresh bool) (string, error) {
	call := "mint " + binding
	if fresh {
		call += " fresh"
	}
	m.note(call)
	return "token-for-" + binding, nil
}
func (m *recordingMaker) LinkRefused()      { m.note("link refused") }
func (m *recordingMaker) Drop()             { m.note("drop") }
func (m *recordingMaker) HoldsMinter() bool { return false }
func (m *recordingMaker) CanStart() bool    { return true }

// refreshesMintNothing gives the whole-file refreshes of a test a minter that takes the
// reports of refused links and must not be asked for a token: the streams under test
// carry none.
func refreshesMintNothing(t *testing.T) {
	t.Helper()
	orig := vodRefreshMinter
	vodRefreshMinter = func(*bgutils.PotProvider) gvsTokenMinter {
		return &fakePotProvider{generate: func(context.Context, string, bool) (string, error) {
			t.Error("the refresh of a stream that carries no token asked for one")
			return "", nil
		}}
	}
	t.Cleanup(func() { vodRefreshMinter = orig })
}

// askForAnotherVideo asks for the token of a recording that is not the one refused.
func askForAnotherVideo(t *testing.T, pot *bgutils.PotProvider) {
	t.Helper()
	if tok, err := pot.GeneratePoTokenString(context.Background(), "another-video", false); err != nil || tok != "token-for-another-video" {
		t.Fatalf("the other video's token = %q, %v", tok, err)
	}
}

// TestARefusedVideoLinkIsReported: the whole-file refresh answers a chunk that the
// origin refused, so it says so to the token maker, and before it asks for a token: that
// one is then made from scratch. It says so for every refused link, also for a stream
// that carries no token, because what is used up is what every token is made from. And
// the finished token of another video is still handed out afterwards.
//
// Mutants: the report dropped from refreshVodURL; made after the mint; made only for a
// stream that mints; the refresh dropping the caches (the other video's token is made
// again).
func TestARefusedVideoLinkIsReported(t *testing.T) {
	const player = "https://www.youtube.com/s/player/abcd1234/player_ias.vflset/en_US/base.js"
	const old, renewed = "http://cdn.invalid/videoplayback?expire=1&id=o-A&itag=137&clen=1000",
		"http://cdn.invalid/videoplayback?expire=2&id=o-B&itag=137&clen=1000"
	for _, tc := range []struct {
		name, source string
		want         []string
	}{
		{"a stream that carries a token", "web_creator", []string{"mint another-video", "link refused", "mint vodpot fresh"}},
		{"a stream that carries none", "tv_auth", []string{"mint another-video", "link refused"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubRefreshVideoInfo(t, func() *youtube.VideoInfo {
				return &youtube.VideoInfo{PlayerURL: player,
					Formats: []youtube.Format{{Itag: 137, URL: renewed, ContentLength: "1000", Source: tc.source}}}
			})
			maker := &recordingMaker{}
			pot := bgutils.NewPotProvider(maker, discardLogger{})
			askForAnotherVideo(t, pot)
			job, _ := vodPotJob(t)
			job.YT = youtube.NewService(nil, &discardLogger{})
			st := newVodRefreshState(nil, youtube.Format{Itag: 137, URL: old, ContentLength: "1000", Source: tc.source}, old)

			if got, _ := refreshVodURL(context.Background(), job, player, st, stubCipherSolver{}, nil, pot, "vodpot", "VOD video"); got != renewed {
				t.Errorf("refreshVodURL = %q, want the renewed URL", got)
			}
			askForAnotherVideo(t, pot)
			if got := maker.told(); !slices.Equal(got, tc.want) {
				t.Errorf("the maker was told %q, want %q", got, tc.want)
			}
		})
	}
}

// TestARoutineRenewalIsNot: a live capture renews its link before that expires. Nothing
// was refused, so the maker is told nothing but to make the new token, and no finished
// token goes. The recovery from a 403 runs the same code: it reports the refused link
// first, and then has the provider let everything go.
//
// Mutants: renewGvsCredentials calling invalidate403Caches whatever recovering says (the
// first row); invalidate403Caches not reporting the link, or reporting it after the
// caches are gone (the second).
func TestARoutineRenewalIsNot(t *testing.T) {
	for _, tc := range []struct {
		name       string
		recovering bool
		want       []string
	}{
		{"a routine renewal", false, []string{"mint another-video", "mint vd-123 fresh"}},
		{"the recovery from a 403", true, []string{"mint another-video", "link refused", "drop", "mint vd-123 fresh", "mint another-video"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maker := &recordingMaker{}
			pot := bgutils.NewPotProvider(maker, discardLogger{})
			askForAnotherVideo(t, pot)
			job := &JobContext{Job: &database.Job{ID: "test-job", VideoID: "vid1"}, YT: youtube.NewService(nil, &discardLogger{}), Logger: discardLogger{}}
			info := &youtube.VideoInfo{Formats: []youtube.Format{{Itag: 140, URL: "https://setup.invalid/videoplayback?id=1", Source: "web_creator"}}}

			if _, tok := renewGvsCredentials(context.Background(), job, info, 140, nil, nil, pot, "vd-123", "test", tc.recovering); tok != "token-for-vd-123" {
				t.Errorf("token = %q, want the new one", tok)
			}
			askForAnotherVideo(t, pot)
			if got := maker.told(); !slices.Equal(got, tc.want) {
				t.Errorf("the maker was told %q, want %q", got, tc.want)
			}
		})
	}
}
