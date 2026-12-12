package twitch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

type rangeComment struct {
	id  string
	off float64
}

// rangeReply renders one GQL comments page of the given comments.
func rangeReply(cs []rangeComment, hasNext bool) string {
	edges := []map[string]any{}
	for _, c := range cs {
		edges = append(edges, map[string]any{
			"cursor": "cur-" + c.id,
			"node": map[string]any{
				"id":                   c.id,
				"contentOffsetSeconds": c.off,
				"commenter":            map[string]any{"displayName": "Viewer", "id": "u1", "login": "viewer"},
				"message": map[string]any{
					"fragments":  []map[string]any{{"text": "hi " + c.id}},
					"userBadges": []map[string]any{},
					"userColor":  nil,
				},
			},
		})
	}
	body, err := json.Marshal(map[string]any{
		"data": map[string]any{"video": map[string]any{"id": "v1", "comments": map[string]any{
			"edges":    edges,
			"pageInfo": map[string]any{"hasNextPage": hasNext},
		}}},
	})
	if err != nil {
		panic(err)
	}
	return string(body)
}

// installRangeStub serves a VOD the way anonymous Twitch does: cursors are
// refused, an offset request gets the first pageSize comments at or after
// (offset - slack). handler, when set, may override request n (1-based) with
// its own status and body; ok=false falls through to the normal answer. It
// returns the request offsets seen.
func installRangeStub(t *testing.T, comments []rangeComment, pageSize int, slack float64,
	handler func(n int, off float64) (status int, body string, ok bool)) *[]float64 {
	t.Helper()
	var mu sync.Mutex
	asked := []float64{}
	prev := twitchHTTPClient
	t.Cleanup(func() { twitchHTTPClient = prev })
	respond := func(req *http.Request, status int, body string) *http.Response {
		h := make(http.Header)
		h.Set("Content-Type", "application/json")
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader([]byte(body))), Request: req}
	}
	twitchHTTPClient = &http.Client{Transport: probeRoundTripper(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		var q struct {
			Variables struct {
				ContentOffsetSeconds *float64 `json:"contentOffsetSeconds"`
				Cursor               *string  `json:"cursor"`
			} `json:"variables"`
		}
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		if q.Variables.Cursor != nil && *q.Variables.Cursor != "" {
			return respond(req, 200, `{"errors":[{"message":"failed integrity check","extensions":{"code":"IntegrityCheckFailed"}}],"data":{"video":{"id":"v1","comments":null}}}`), nil
		}
		if q.Variables.ContentOffsetSeconds == nil {
			return nil, fmt.Errorf("stub: no offset and no cursor")
		}
		off := *q.Variables.ContentOffsetSeconds
		asked = append(asked, off)
		if len(asked) > 60 {
			return nil, fmt.Errorf("stub: more than 60 requests")
		}
		if handler != nil {
			if status, body, ok := handler(len(asked), off); ok {
				return respond(req, status, body), nil
			}
		}
		var page []rangeComment
		start := len(comments)
		for i, c := range comments {
			if c.off >= off-slack {
				start = i
				break
			}
		}
		end := min(start+pageSize, len(comments))
		page = comments[start:end]
		return respond(req, 200, rangeReply(page, end < len(comments))), nil
	})}
	return &asked
}

func noBackoff(t *testing.T) {
	t.Helper()
	prev := vodChatErrorBackoff
	vodChatErrorBackoff = 0
	prevGQL := gqlBaseRetryDelay
	gqlBaseRetryDelay = 0
	t.Cleanup(func() { vodChatErrorBackoff = prev; gqlBaseRetryDelay = prevGQL })
}

func readRangeFile(t *testing.T, path string) TwitchChatData {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read chat file: %v", err)
	}
	var d TwitchChatData
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("parse chat file: %v", err)
	}
	return d
}

func TestVodChatRangeRebasesToThePart(t *testing.T) {
	installRangeStub(t, []rangeComment{{"a", 99}, {"b", 100}, {"c", 130}, {"d", 160}}, 50, 5, nil)
	out := filepath.Join(t.TempDir(), "comments.json")
	start := time.Date(2026, 12, 11, 10, 0, 0, 123456789, time.UTC)
	n, err := FetchVodChatRange(context.Background(), NewAPI(&testLogger{}), VodChatRangeOptions{
		VodID: "v1", ChannelLogin: "chan", ChannelName: "Chan",
		FromSec: 100, ToSec: 160, BaseSec: 100, VodStartMs: 1_000_000,
		RecordingStart: start, OutputPath: out,
	}, &testLogger{})
	if err != nil || n != 2 {
		t.Fatalf("FetchVodChatRange = %d, %v; want 2, nil", n, err)
	}
	d := readRangeFile(t, out)
	if len(d.Messages) != 2 || d.MessageCount != 2 {
		t.Fatalf("file holds %d messages (messageCount %d), want 2", len(d.Messages), d.MessageCount)
	}
	if d.Messages[0].OffsetMs != 0 || d.Messages[1].OffsetMs != 30000 {
		t.Errorf("offsetMs = %d, %d; want 0, 30000", d.Messages[0].OffsetMs, d.Messages[1].OffsetMs)
	}
	if d.Messages[0].TimestampMs != 1_000_000+100_000 || d.Messages[1].TimestampMs != 1_000_000+130_000 {
		t.Errorf("timestampMs = %d, %d", d.Messages[0].TimestampMs, d.Messages[1].TimestampMs)
	}
	if d.RecordingStartTime != start.Format(time.RFC3339Nano) {
		t.Errorf("recordingStartTime = %q, want %q", d.RecordingStartTime, start.Format(time.RFC3339Nano))
	}
	if d.EmoteOffsets != "utf16" {
		t.Errorf("emoteOffsets = %q, want utf16", d.EmoteOffsets)
	}
	if d.StreamID != "v1" || d.ChannelLogin != "chan" || d.Platform != "twitch" {
		t.Errorf("header = %+v", d)
	}
}

func TestVodChatRangeStopsPastTheEnd(t *testing.T) {
	cs := []rangeComment{{"a", 100}, {"b", 110}, {"c", 120}, {"d", 170}, {"e", 180}, {"f", 190}}
	asked := installRangeStub(t, cs, 2, 0, nil)
	out := filepath.Join(t.TempDir(), "comments.json")
	n, err := FetchVodChatRange(context.Background(), NewAPI(&testLogger{}), VodChatRangeOptions{
		VodID: "v1", FromSec: 100, ToSec: 150, BaseSec: 100, OutputPath: out,
	}, &testLogger{})
	if err != nil || n != 3 {
		t.Fatalf("FetchVodChatRange = %d, %v; want 3, nil", n, err)
	}
	// Pages: [a b], [b c], [c d]. d is past ToSec: no fourth request.
	if want := []float64{100, 110, 120}; !slices.Equal(*asked, want) {
		t.Errorf("requests at %v, want %v", *asked, want)
	}
	var ids []string
	for _, m := range readRangeFile(t, out).Messages {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []string{"a", "b", "c"}) {
		t.Errorf("ids = %v", ids)
	}
}

func TestVodChatRangeFailureLeavesNoFile(t *testing.T) {
	noBackoff(t)
	cs := []rangeComment{{"a", 100}, {"b", 110}, {"c", 120}, {"d", 130}}
	installRangeStub(t, cs, 2, 0, func(n int, off float64) (int, string, bool) {
		if n >= 2 {
			return 500, "boom", true
		}
		return 0, "", false
	})
	out := filepath.Join(t.TempDir(), "comments.json")
	n, err := FetchVodChatRange(context.Background(), NewAPI(&testLogger{}), VodChatRangeOptions{
		VodID: "v1", FromSec: 100, ToSec: 500, OutputPath: out,
	}, &testLogger{})
	if err == nil {
		t.Fatalf("FetchVodChatRange = %d, nil; want an error", n)
	}
	if _, serr := os.Stat(out); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("OutputPath exists after a failed fetch: %v", serr)
	}
	if left, _ := filepath.Glob(out + "*"); len(left) != 0 {
		t.Errorf("files left behind: %v", left)
	}
}

func TestVodChatRangeRetriesATransientPageError(t *testing.T) {
	noBackoff(t)
	cs := []rangeComment{{"a", 100}, {"b", 110}, {"c", 120}}
	failed := 0
	installRangeStub(t, cs, 2, 0, func(n int, off float64) (int, string, bool) {
		if n >= 2 && failed < 4 { // exhausts the API's own 4 attempts, so the range fetch must retry
			failed++
			return 500, "boom", true
		}
		return 0, "", false
	})
	out := filepath.Join(t.TempDir(), "comments.json")
	n, err := FetchVodChatRange(context.Background(), NewAPI(&testLogger{}), VodChatRangeOptions{
		VodID: "v1", FromSec: 100, ToSec: 500, OutputPath: out,
	}, &testLogger{})
	if err != nil || n != 3 {
		t.Fatalf("FetchVodChatRange = %d, %v; want 3, nil (failed %d)", n, err, failed)
	}
}

func TestVodChatRangeEmptyIsDone(t *testing.T) {
	installRangeStub(t, nil, 10, 0, nil)
	out := filepath.Join(t.TempDir(), "comments.json")
	n, err := FetchVodChatRange(context.Background(), NewAPI(&testLogger{}), VodChatRangeOptions{
		VodID: "v1", FromSec: 100, ToSec: 160, OutputPath: out,
	}, &testLogger{})
	if err != nil || n != 0 {
		t.Fatalf("FetchVodChatRange = %d, %v; want 0, nil", n, err)
	}
	d := readRangeFile(t, out)
	if d.MessageCount != 0 || len(d.Messages) != 0 {
		t.Errorf("file = %+v, want no messages", d)
	}
}

func TestVodChatRangeVodGone(t *testing.T) {
	installRangeStub(t, nil, 10, 0, func(int, float64) (int, string, bool) {
		return 200, `{"data":{"video":null}}`, true
	})
	out := filepath.Join(t.TempDir(), "comments.json")
	_, err := FetchVodChatRange(context.Background(), NewAPI(&testLogger{}), VodChatRangeOptions{
		VodID: "v1", FromSec: 100, ToSec: 160, OutputPath: out,
	}, &testLogger{})
	if !errors.Is(err, ErrVodCommentsVideoGone) {
		t.Fatalf("err = %v, want ErrVodCommentsVideoGone", err)
	}
	if _, serr := os.Stat(out); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("OutputPath exists: %v", serr)
	}
}

func TestVodChatRangeStallInsideTheRangeIsAnError(t *testing.T) {
	installRangeStub(t, nil, 10, 0, func(int, float64) (int, string, bool) {
		return 200, rangeReply(nil, true), true // zero edges, hasNextPage=true
	})
	out := filepath.Join(t.TempDir(), "comments.json")
	_, err := FetchVodChatRange(context.Background(), NewAPI(&testLogger{}), VodChatRangeOptions{
		VodID: "v1", FromSec: 100, ToSec: 160, OutputPath: out,
	}, &testLogger{})
	var stall *errVodPagingStalled
	if !errors.As(err, &stall) {
		t.Fatalf("err = %v, want a paging stall", err)
	}
	if _, serr := os.Stat(out); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("OutputPath exists: %v", serr)
	}
}

func TestVodChatRangeCancelledWritesNothing(t *testing.T) {
	installRangeStub(t, []rangeComment{{"a", 100}}, 10, 0, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := filepath.Join(t.TempDir(), "comments.json")
	if _, err := FetchVodChatRange(ctx, NewAPI(&testLogger{}), VodChatRangeOptions{
		VodID: "v1", FromSec: 100, ToSec: 160, OutputPath: out,
	}, &testLogger{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, serr := os.Stat(out); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("OutputPath exists: %v", serr)
	}
}

func TestChatMessageFromEdgeRebaseKeepsMilliseconds(t *testing.T) {
	m := chatMessageFromEdge(VodCommentEdge{ID: "x", ContentOffsetSeconds: 100.3}, 100, 0)
	if m.OffsetMs != 300 {
		t.Errorf("OffsetMs = %d, want 300", m.OffsetMs)
	}
	if m := chatMessageFromEdge(VodCommentEdge{ID: "x", ContentOffsetSeconds: 100.3}, 0, 0); m.OffsetMs != 100300 {
		t.Errorf("base 0 OffsetMs = %d, want 100300", m.OffsetMs)
	}
}

func TestVodChatRangeDoesNotRetryWhatCannotRecover(t *testing.T) {
	noBackoff(t)
	refusal := `{"errors":[{"message":"failed integrity check","extensions":{"code":"IntegrityCheckFailed"}}],"data":{"video":{"id":"v1","comments":null}}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"integrity refusal", 200, refusal, ErrIntegrityRefused},
		{"auth expired", 401, `{"error":"Unauthorized"}`, ErrTwitchAuthExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := installRangeStub(t, nil, 10, 0, func(int, float64) (int, string, bool) {
				return tc.status, tc.body, true
			})
			out := filepath.Join(t.TempDir(), "comments.json")
			_, err := FetchVodChatRange(context.Background(), NewAPI(&testLogger{}), VodChatRangeOptions{
				VodID: "v1", FromSec: 100, ToSec: 160, OutputPath: out,
				AuthToken: func() string { return "tok" },
			}, &testLogger{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(*asked) != 1 {
				t.Errorf("%d requests, want 1", len(*asked))
			}
		})
	}
}
