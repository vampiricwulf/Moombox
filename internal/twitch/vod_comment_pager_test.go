package twitch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestParseGQLBodyIntegrityRefusal pins how parseGQLBody names Twitch's
// refusal of anonymous cursor paging (measured 2026-12-11): by its extensions
// code, or failing that by its exact message. PersistedQueryNotFound keeps its
// own identity.
//
// Mutant: dropping the extensions-code match, or the message match.
func TestParseGQLBodyIntegrityRefusal(t *testing.T) {
	api := NewAPI(&testLogger{})
	cases := []struct {
		name string
		body string
		want error
	}{
		{"code and message",
			`{"errors":[{"message":"failed integrity check","path":["video","comments"],"extensions":{"code":"IntegrityCheckFailed"}}],"data":{"video":{"id":"1","comments":null}}}`,
			ErrIntegrityRefused},
		{"message only",
			`{"errors":[{"message":"failed integrity check","path":["video","comments"]}],"data":{"video":{"id":"1","comments":null}}}`,
			ErrIntegrityRefused},
		{"code only",
			`{"errors":[{"message":"something else","extensions":{"code":"IntegrityCheckFailed"}}],"data":null}`,
			ErrIntegrityRefused},
		{"persisted query",
			`{"errors":[{"message":"PersistedQueryNotFound"}]}`,
			ErrPersistedQueryNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := api.parseGQLBody("VideoCommentsByOffsetOrCursor", []byte(c.body))
			if !errors.Is(err, c.want) {
				t.Fatalf("parseGQLBody = %v, want an error that is %v", err, c.want)
			}
		})
	}
	// Another GQL error is neither.
	_, err := api.parseGQLBody("op", []byte(`{"errors":[{"message":"service timeout"}]}`))
	if err == nil || errors.Is(err, ErrIntegrityRefused) || errors.Is(err, ErrPersistedQueryNotFound) {
		t.Fatalf("an unrelated GQL error = %v, want a plain error", err)
	}
}

// fakeComment is one comment of a fake VOD: its id and whole-second offset.
type fakeComment struct {
	id  string
	off float64
}

// fakeVod is a vodCommentPage over a list of comments sorted by offset. An
// offset request answers the first pageSize comments at or after that offset;
// a cursor ("k<index>") request answers the pageSize comments after that index,
// or refuses when refuseCursor is set, or once refuseAfter (> 0) cursor
// requests have been answered. Every request is recorded.
type fakeVod struct {
	comments       []fakeComment
	pageSize       int
	refuseCursor   bool
	refuseAfter    int
	cursorAnswered int
	asked          []string
}

func (f *fakeVod) page(_ context.Context, offsetSec float64, cursor string) ([]VodCommentEdge, bool, error) {
	start := len(f.comments)
	if cursor != "" {
		f.asked = append(f.asked, "cursor:"+cursor)
		if f.refuseCursor || (f.refuseAfter > 0 && f.cursorAnswered >= f.refuseAfter) {
			return nil, false, fmt.Errorf("gql error (VideoCommentsByOffsetOrCursor): %w", ErrIntegrityRefused)
		}
		f.cursorAnswered++
		var idx int
		if _, err := fmt.Sscanf(cursor, "k%d", &idx); err != nil {
			return nil, false, fmt.Errorf("fake: unrecognised cursor %q", cursor)
		}
		start = idx + 1
	} else {
		f.asked = append(f.asked, fmt.Sprintf("offset:%v", offsetSec))
		for i, c := range f.comments {
			if c.off >= offsetSec {
				start = i
				break
			}
		}
	}
	end := min(start+f.pageSize, len(f.comments))
	var edges []VodCommentEdge
	for i := start; i < end; i++ {
		edges = append(edges, VodCommentEdge{
			ID:                   f.comments[i].id,
			Cursor:               fmt.Sprintf("k%d", i),
			ContentOffsetSeconds: f.comments[i].off,
		})
	}
	return edges, end < len(f.comments), nil
}

// drainPager calls next until done or error, collecting ids. It gives up after
// a bounded number of calls so a pager that never ends fails instead of hanging.
func drainPager(t *testing.T, p *vodCommentPager) []string {
	t.Helper()
	var ids []string
	for range 100 {
		edges, done, err := p.next(context.Background())
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		for _, e := range edges {
			ids = append(ids, e.ID)
		}
		if done {
			return ids
		}
	}
	t.Fatal("the pager did not end within 100 pages")
	return nil
}

// TestPagerFallsBackToOffsetOnIntegrityRefusal: page 1 by offset (offsets 0,
// 1, 2), the cursor request is refused, and the pager pages on by offset —
// 2 → 2, 3, 4; 4 → 4, 5, 6 — dropping the overlap by id.
//
// Mutants: not switching on the refusal (next returns the error); paging
// by offset from the start (no cursor request is ever made); dropping the
// dedup (c2 and c4 twice); cursor() still returning the refused cursor.
func TestPagerFallsBackToOffsetOnIntegrityRefusal(t *testing.T) {
	f := &fakeVod{pageSize: 3, refuseCursor: true}
	for i := range 7 {
		f.comments = append(f.comments, fakeComment{id: fmt.Sprintf("c%d", i), off: float64(i)})
	}
	// The overlap seconds 2 and 4 are answered again by the offset pages.
	rl := &renderingLogger{}
	p := newVodCommentPager(f.page, 0, "", rl)

	ids := drainPager(t, p)

	want := []string{"c0", "c1", "c2", "c3", "c4", "c5", "c6"}
	if !slices.Equal(ids, want) {
		t.Errorf("ids = %v, want each of %v exactly once", ids, want)
	}
	wantAsked := []string{"offset:0", "cursor:k2", "offset:2", "offset:4"}
	if !slices.Equal(f.asked, wantAsked) {
		t.Errorf("requests = %v, want %v", f.asked, wantAsked)
	}
	if p.cursor() != "" {
		t.Errorf("cursor() = %q after offset paging began, want \"\"", p.cursor())
	}
	if n := strings.Count(rl.allLines(), "INFO [TwitchVodChat] cursor paging refused; paging by offset"); n != 1 {
		t.Errorf("the switch was logged %d times at Info, want once (log: %q)", n, rl.allLines())
	}
}

// TestPagerSkipsASaturatedSecond: in offset mode a page whose every edge sits
// on the current second cannot advance by its last offset, so the next request
// asks for the next second and the skip is counted. The pager starts from a
// saved (refused) cursor and falls back to its saved offset, 7.
//
// Mutants: re-asking offset 7 (the loop never advances); not counting the skip.
func TestPagerSkipsASaturatedSecond(t *testing.T) {
	f := &fakeVod{pageSize: 3, refuseCursor: true, comments: []fakeComment{
		{"a", 7}, {"b", 7}, {"c", 7}, {"d", 7}, {"e", 8}, {"f", 9},
	}}
	p := newVodCommentPager(f.page, 7, "stale", &testLogger{})

	ids := drainPager(t, p)

	wantAsked := []string{"cursor:stale", "offset:7", "offset:8"}
	if !slices.Equal(f.asked, wantAsked) {
		t.Errorf("requests = %v, want %v", f.asked, wantAsked)
	}
	if got := p.skippedSeconds(); got != 1 {
		t.Errorf("skippedSeconds() = %d, want 1", got)
	}
	// "d" is the rest of second 7 the skip gave up.
	if want := []string{"a", "b", "c", "e", "f"}; !slices.Equal(ids, want) {
		t.Errorf("ids = %v, want %v", ids, want)
	}
}

// TestPagerKeepsCursorWhenAnswered: while cursors are answered the pager pages
// by cursor only, after entering by offset.
//
// Mutant: switching to offset paging without a refusal.
func TestPagerKeepsCursorWhenAnswered(t *testing.T) {
	f := &fakeVod{pageSize: 3}
	for i := range 8 {
		f.comments = append(f.comments, fakeComment{id: fmt.Sprintf("c%d", i), off: float64(i / 3)})
	}
	p := newVodCommentPager(f.page, 0, "", &testLogger{})

	ids := drainPager(t, p)

	wantAsked := []string{"offset:0", "cursor:k2", "cursor:k5"}
	if !slices.Equal(f.asked, wantAsked) {
		t.Errorf("requests = %v, want %v", f.asked, wantAsked)
	}
	if len(ids) != 8 {
		t.Errorf("got %d ids, want 8: %v", len(ids), ids)
	}
	if p.skippedSeconds() != 0 {
		t.Errorf("skippedSeconds() = %d, want 0", p.skippedSeconds())
	}
}

// TestPagerReturnsARefusedOffsetRequest: a refusal answered to an offset
// request is an error, not a reason to retry forever.
func TestPagerReturnsARefusedOffsetRequest(t *testing.T) {
	calls := 0
	refuse := func(context.Context, float64, string) ([]VodCommentEdge, bool, error) {
		calls++
		return nil, false, fmt.Errorf("wrapped: %w", ErrIntegrityRefused)
	}
	p := newVodCommentPager(refuse, 30, "stale", &testLogger{})
	if _, _, err := p.next(context.Background()); !errors.Is(err, ErrIntegrityRefused) {
		t.Fatalf("next = %v, want ErrIntegrityRefused", err)
	}
	if calls != 2 {
		t.Errorf("made %d requests, want 2 (the cursor, then the offset once)", calls)
	}
	if p.offset() != 30 || p.cursor() != "" {
		t.Errorf("position = (%v, %q), want (30, \"\")", p.offset(), p.cursor())
	}
}

// TestPagerStallsOnAnOffsetPageBehindTheAsk: in offset mode, a page whose last
// comment is BEFORE the asked offset (Twitch answered an older page) while it
// says more pages exist cannot be paged past. Read as a saturated second it
// stepped +1 s a request through the rest of the VOD — tens of thousands of
// requests on a long one — so it is a stall, with the position left at the
// ask and the page's new comments still returned.
//
// Mutant: treating last < offset as a saturated second (no error, offset 11).
func TestPagerStallsOnAnOffsetPageBehindTheAsk(t *testing.T) {
	var asked []string
	fetch := func(_ context.Context, off float64, cursor string) ([]VodCommentEdge, bool, error) {
		if cursor != "" {
			asked = append(asked, "cursor:"+cursor)
			return nil, false, fmt.Errorf("wrapped: %w", ErrIntegrityRefused)
		}
		asked = append(asked, fmt.Sprintf("offset:%v", off))
		return []VodCommentEdge{{ID: "a", ContentOffsetSeconds: 3}, {ID: "b", ContentOffsetSeconds: 4}}, true, nil
	}
	p := newVodCommentPager(fetch, 10, "stale", &testLogger{})

	edges, done, err := p.next(context.Background())
	var stall *errVodPagingStalled
	if !errors.As(err, &stall) {
		t.Fatalf("next = (%d edges, done %v, err %v), want a paging stall", len(edges), done, err)
	}
	if stall.reason != "offset page did not reach the asked offset" {
		t.Errorf("stall reason = %q", stall.reason)
	}
	if len(edges) != 2 {
		t.Errorf("returned %d edges with the stall, want the page's 2 new ones", len(edges))
	}
	if p.offset() != 10 || p.skippedSeconds() != 0 {
		t.Errorf("position = %v, skipped %d; want 10 and 0", p.offset(), p.skippedSeconds())
	}
	if want := []string{"cursor:stale", "offset:10"}; !slices.Equal(asked, want) {
		t.Errorf("requests = %v, want %v", asked, want)
	}
}

// TestPagerFallsBackAfterAnsweredCursorPages: cursors are answered for three
// pages and then refused. The offset re-read starts at the last cursor page's
// last-edge offset, and no comment repeats across the switch.
//
// Mutants: re-reading from the entry offset (offset:0) or from the next
// second; dropping the dedup.
func TestPagerFallsBackAfterAnsweredCursorPages(t *testing.T) {
	f := &fakeVod{pageSize: 3, refuseAfter: 3}
	for i := range 18 {
		f.comments = append(f.comments, fakeComment{id: fmt.Sprintf("c%d", i), off: float64(i / 2)})
	}
	p := newVodCommentPager(f.page, 0, "", &testLogger{})

	ids := drainPager(t, p)

	// The third cursor page (cursor:k8) ends on c11 at offset 5.
	wantAsked := []string{"offset:0", "cursor:k2", "cursor:k5", "cursor:k8", "cursor:k11",
		"offset:5", "offset:6", "offset:7", "offset:8"}
	if !slices.Equal(f.asked, wantAsked) {
		t.Errorf("requests = %v, want %v", f.asked, wantAsked)
	}
	want := make([]string, 18)
	for i := range want {
		want[i] = fmt.Sprintf("c%d", i)
	}
	if !slices.Equal(ids, want) {
		t.Errorf("ids = %v, want each of %v exactly once", ids, want)
	}
}
