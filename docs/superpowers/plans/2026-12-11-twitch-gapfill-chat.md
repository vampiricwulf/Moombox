# Chat for Twitch Gap-Fill Stretches Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every stretch the Twitch gap-fill recovers from the archive VOD carries the chat replay of that stretch. A VOD's chat downloads in full without a signed-in Twitch session.

**Architecture:**
- One paging step in `internal/twitch` tries Twitch's cursor and falls back to offset paging when an integrity check refuses it. Both `VodChatDownloader` and a new range fetch use it.
- The range fetch writes a standard chat file for two VOD offsets and has no job side effects.
- The worker fetches a stretch's chat beside its staged video, both while live and after the stream, and records it on the recovered part's row in the same transaction as the part.

**Tech Stack:** Go 1.27, Twitch GQL (`VideoCommentsByOffsetOrCursor`), FFmpeg/ffprobe.

**Spec:** `docs/superpowers/specs/2026-12-11-twitch-gapfill-chat-design.md`. Its measurements and calls are binding. It builds on the merged early gap-fill (`docs/spec/architecture.md` § Twitch Archive-VOD Gap-Fill).

## Global Constraints

- The project's rules in CLAUDE.md all apply:
  - the anonymous logger interface;
  - inline panic recovery in every goroutine;
  - `UpdateJobFieldsIf*` for any decision written on an earlier read;
  - the one staging-claim registry;
  - docs-site and `docs/spec` updated in the same change.
- No schema version. Every new record field is `omitempty` JSON in staging files or the plan row.
- A stretch's chat file in staging is `gapfill/<n>/comments.json`, never `chat.json`.
- Chat never delays or blocks adding a stretch's video. It never makes the add wait for a final VOD, and it never counts toward the video's `Attempts` or `CutFailures`.
- No chat is fetched for a job that does not capture chat.
- No database write of the job happens between `beginGapDownload` and its `end()`.
- The job's `chat_file` and `chat_filename` never move to a recovered part.
- Log lines name counts and offsets only. Never a URL or a token.
- Comment placement: `offsetMs = (contentOffsetSeconds − base) × 1000`. `timestampMs = VOD start ms + contentOffsetSeconds × 1000`. The chat file carries `emoteOffsets: "utf16"`.
- Offset-paging fallback: after a page, the next offset is the last comment's offset when that is greater than the current one. Otherwise it is current + 1 s, which counts as one skipped second. Comments are de-duplicated by `id`.

## Review Focus

1. **A chat replay that is empty or disabled for a VOD:** the stretch is added with an empty chat file or none, and is never retried forever. A fetch that returns zero comments counts as done.
2. **A VOD deleted between the video fetch and the chat fetch:** the chat fetch fails cleanly (`ErrVodCommentsVideoGone`), and the stretch is added without chat and without waiting.
3. **A restart with `comments.json` present and `ChatToSec` stale** (crash after the rename, before the record save): the file is rewritten whole on the next try, never appended to.
4. **A busy second holding more than one page during offset paging:** the run completes and counts the skipped second; it does not stall or loop.
5. **A legacy plan row from v2.10.1 with no `chat` field:** it follows its segments' chat files.

---

### Task 1: Page past the integrity refusal

**Files:**
- Modify: `internal/twitch/api.go` (`parseGQLBody`)
- Create: `internal/twitch/vod_comment_pager.go`
- Modify: `internal/twitch/vod_chat.go` (`Start`'s paging loop)
- Test: `internal/twitch/vod_comment_pager_test.go`, `internal/twitch/vod_chat_paging_test.go`

**Interfaces — Produces:**

```go
var ErrIntegrityRefused = errors.New("twitch refused the request: failed integrity check")

// vodCommentPage fetches one page: by cursor when cursor != "", else by offset.
type vodCommentPage func(ctx context.Context, offsetSec float64, cursor string) ([]VodCommentEdge, bool, error)

type vodCommentPager struct{ /* fetch, offset, cursor, byOffset, seen dedup, skipped */ }

func newVodCommentPager(fetch vodCommentPage, fromSec float64, cursor string, logger logger) *vodCommentPager
// next returns the next page's new (not yet seen) edges. done is true at the
// natural end (hasNextPage false). The paging position after the call is
// readable through offset() and cursor(); cursor() is "" once offset paging began.
func (p *vodCommentPager) next(ctx context.Context) (edges []VodCommentEdge, done bool, err error)
func (p *vodCommentPager) offset() float64
func (p *vodCommentPager) cursor() string
func (p *vodCommentPager) skippedSeconds() int
```

(`logger` here is the package's anonymous logger interface, repeated inline.)

- [ ] **Step 1: Write the failing tests.**
  - `TestParseGQLBodyIntegrityRefusal`: the body `{"errors":[{"message":"failed integrity check","path":["video","comments"],"extensions":{"code":"IntegrityCheckFailed"}}],"data":{"video":{"id":"1","comments":null}}}` returns an error that `errors.Is(err, ErrIntegrityRefused)`. The same body with only `"message":"failed integrity check"` (no extensions) does too. `PersistedQueryNotFound` still maps to `ErrPersistedQueryNotFound`.
  - `TestPagerFallsBackToOffsetOnIntegrityRefusal`: a fake page answers page 1 by offset (3 edges, offsets 0, 1, 2, hasNext true). Every cursor request returns `ErrIntegrityRefused`. Offset requests answer by offset (2 → offsets 2, 3, 4; 4 → 4, 5, 6 with hasNext false). The pager returns every id exactly once, ends `done`, and `cursor()` is "".
  - `TestPagerSkipsASaturatedSecond`: in offset mode, a page whose every edge has offset 7 when the current offset is 7. The next request asks for 8, and `skippedSeconds()` is 1.
  - `TestPagerKeepsCursorWhenAnswered`: cursors are answered, so no offset request is made after the first page.
  - `TestVodChatDownloaderPagesPastAnIntegrityRefusal`: added in `vod_chat_paging_test.go` with that file's existing fake server. The cursor request returns the refusal body, and the downloader writes every comment and completes.
- [ ] **Step 2:** Run `go test ./internal/twitch/ -run 'IntegrityRefus|Pager|PagesPast' -count=1`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement.**
  - `parseGQLBody` decodes `extensions.code`. It returns `fmt.Errorf("gql error (%s): %w", op, ErrIntegrityRefused)` on `IntegrityCheckFailed` or the exact message `failed integrity check`.
  - The pager switches to offset mode on the first `ErrIntegrityRefused` and logs once at Info: `[TwitchVodChat] cursor paging refused; paging by offset`.
  - `VodChatDownloader.Start` builds its requests through the pager and keeps its checkpoint and sidecar semantics. The checkpoint stores `p.offset()` and `p.cursor()`.
  - Its existing stall checks still apply: zero edges with hasNext, and a cursor that does not advance.
  - At the end of a run with `skippedSeconds() > 0`, it logs once at Info with the count.
- [ ] **Step 4:** Re-run Step 2's command, then `go test ./internal/twitch/ -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `fix(twitch): page a VOD's chat by offset when Twitch refuses the cursor`.

---

### Task 2: Fetch the chat between two VOD offsets

**Files:**
- Create: `internal/twitch/vod_chat_range.go`
- Modify: `internal/twitch/vod_chat.go` (use the shared conversion)
- Test: `internal/twitch/vod_chat_range_test.go`

**Interfaces — Consumes:** Task 1's pager. **Produces:**

```go
// chatMessageFromEdge is the one edge→message conversion; VodChatDownloader
// calls it with baseSec 0.
func chatMessageFromEdge(e VodCommentEdge, baseSec float64, vodStartMs int64) TwitchChatMessage

type VodChatRangeOptions struct {
	VodID, ChannelLogin, ChannelName, ChannelID string
	FromSec, ToSec float64 // VOD offsets; comments with FromSec <= offset < ToSec
	BaseSec        float64 // VOD offset that is time 0 of the part
	VodStartMs     int64
	RecordingStart time.Time // the part's wall-clock start
	OutputPath     string
	AuthToken      func() string
	Emotes         *EmoteResolver
}

// FetchVodChatRange writes the range's comments to OutputPath (temp file + rename;
// nothing under that name on error) and returns how many it wrote.
func FetchVodChatRange(ctx context.Context, api *API, opts VodChatRangeOptions, logger interface{ /* 4 methods */ }) (int, error)
```

- [ ] **Step 1: Write the failing tests.** They use the fake GQL server pattern from `vod_chat_paging_test.go`.
  - `TestVodChatRangeRebasesToThePart`: comments at offsets 99, 100, 130 and 160, with `FromSec 100`, `ToSec 160` and `BaseSec 100`. The file holds 2 messages with `offsetMs` 0 and 30000, and `timestampMs` = `VodStartMs` + 100000 and + 130000. `recordingStartTime` is `RecordingStart` in RFC3339Nano, `emoteOffsets` is `"utf16"` and `messageCount` is 2.
  - `TestVodChatRangeStopsPastTheEnd`: the server counts requests. None is made after a page whose last offset is ≥ `ToSec`.
  - `TestVodChatRangeFailureLeavesNoFile`: the second page returns HTTP 500 on every try. The error is returned and `OutputPath` does not exist.
  - `TestVodChatRangeEmptyIsDone`: zero comments. The file exists with `messageCount` 0, and count 0 with a nil error.
  - `TestVodChatRangeVodGone`: `video: null` returns an error that `errors.Is(err, ErrVodCommentsVideoGone)`, and no file is written.
- [ ] **Step 2:** Run `go test ./internal/twitch/ -run VodChatRange -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Emotes are resolved as `VodChatDownloader` does.
  - Transient page errors are retried 3 times with the existing `vodChatErrorBackoff` steps. The error is returned at once when ctx ends.
  - `VodChatDownloader` now builds each message with `chatMessageFromEdge(edge, 0, vcd.vodStartMs)`, with no behaviour change.
- [ ] **Step 4:** Re-run, then `go test ./internal/twitch/ -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(twitch): fetch a VOD's chat between two offsets`.

---

### Task 3: Fetch a stretch's chat while live

**Files:**
- Modify: `internal/worker/twitch_gapfill_staged.go` (`stagedSpan`), `twitch_gapfill_early.go` (`writeWantedSpans`, `readWantedSpans`, `look`, `startEarlyGapFetch`), `twitch_gapfill.go` (`twitchGapFiller`, `newTwitchGapFiller`, `twitchGapFillPlan`)
- Create: `internal/worker/twitch_gapfill_chat.go`
- Test: `internal/worker/twitch_gapfill_chat_test.go`

**Interfaces — Consumes:** `twitch.FetchVodChatRange`, `twitch.VodChatRangeOptions`. **Produces:**

```go
const stagedChatName = "comments.json"

// stagedSpan gains:
ChatToSec float64 `json:"chatToSec,omitempty"` // VOD offset comments.json covers to

// twitchGapFillPlan gains (nil = written before chat existed):
Chat *bool `json:"chat,omitempty"`

// twitchGapFiller gains:
vodChat func(ctx context.Context, opts twitch.VodChatRangeOptions) (int, error)

func (s *stagedSpan) chatBehind() bool // ChatToSec < NextSec - 0.01 && NextSec > VodFromSec
// fetchSpanChat rewrites s's comments.json for [VodFromSec, NextSec) with base VodFromSec,
// then saves ChatToSec = NextSec. Never called with a DB write of the job inside.
func (f *twitchGapFiller) fetchSpanChat(ctx context.Context, s *stagedSpan, vod chatVod) error
type chatVod struct{ ID, Login, Name, ChannelID string; StartMs int64; RecordingStart func(s *stagedSpan) time.Time }
func planCapturesChat(plan *twitchGapFillPlan, segs []database.Segment) bool
func writeWantedSpans(stagingDir string, spans []gapSpan, chat bool) error // wanted.json is {"spans":[...],"chat":bool}; readWantedSpans accepts the old bare array
```

- [ ] **Step 1: Measure the refused-segment rule.**
  - Build two 2 s MPEG-TS segments with ffmpeg, the second starting at PTS 6 s, so 4 s are missing. Append them to one file, mux them with `MuxCopy` as `muxStaged` does, and read the result with ffprobe (`format=start_time,duration`).
  - Record the result in the task report.
  - If the duration is about 8 s (the gap is kept), the placement stays `offset − base`. Go to Step 2.
  - If it is about 4 s (the timeline closes), `stagedSpan` also gains `Refused [][2]float64 json:"refused,omitempty"`. These are VOD-offset ranges, appended by `fetchSpan` where it records `RefusedSec`. `fetchSpanChat` then drops comments inside a range and shifts each later comment back by the refused seconds before it. Add `TestStretchChatSkipsARefusedRange` to Step 2.
- [ ] **Step 2: Write the failing tests.** They use a fake `vodChat` that records its options and writes a file.
  - `TestLiveLookFetchesChatBesideMedia`: a look that fetches a span's video to `NextSec 130` (from `VodFromSec 100`) calls `vodChat` with `FromSec 100`, `ToSec 130` and `BaseSec 100`. `gapfill/<n>/comments.json` exists, and the saved record has `ChatToSec 130`.
  - `TestPartlyFetchedStretchHasChat`: a span left incomplete at `NextSec 115` has chat to 115.
  - `TestFailedChatIsRetriedOnALaterLook`: `vodChat` fails once. The video's `Attempts` are unchanged and no backoff is armed by the chat alone. The next look, with the span's video already complete, fetches the chat, and `ChatToSec` equals `NextSec`.
  - `TestChatOffFetchesNoChat`: with `download_chat` off at capture start, `vodChat` is never called and `wanted.json` holds `"chat":false`.
  - `TestStaleChatFileIsRewrittenWhole`: `comments.json` exists from an earlier crash with `ChatToSec` 0. The next fetch replaces it and does not append.
  - `TestCommentsFileIsNotTheChatCapture`: a staging dir holding only `gapfill/1/comments.json` and no `chat.json`. `findKeptChatCapture` finds nothing. `isChatCaptureFile("comments.json")` is false.
  - `TestLegacyPlanFollowsSegmentChat`: `planCapturesChat` with `Chat nil` is true when one segment has `ChatFile` and false when none does. With `Chat` set, it follows the flag.
  - `TestStopDuringChatFetchWritesNothing`: `stop()` during a blocking `vodChat`. After `stop()` returns, no `comments.json` is created and the record is unchanged.
- [ ] **Step 3:** Run `go test ./internal/worker/ -run 'Chat|Comments|LegacyPlan' -count=1`. Expected: FAIL.
- [ ] **Step 4: Implement.**
  - **Chat setting:** `startEarlyGapFetch` reads `download_chat` from the job's config snapshot (the same source `stream_processor_twitch.go:806` uses). It passes the setting to `writeWantedSpans`, and the finalize plan records it in `Chat`.
  - **What a look walks:** after a look's video work, it walks every staged span whose `chatBehind()` is true, oldest first, including complete ones. It calls `fetchSpanChat` under the look's context, using the VOD id and metadata the look already holds.
  - **Chat failures:** a failure logs at Warn (`[TwitchGapFill] stretch chat failed; retried on the next look`, with span start, end and the error) and changes no video counter.
  - **Production wiring:** `newTwitchGapFiller` sets `vodChat` to `twitch.FetchVodChatRange` with `tw.API`, `tw.Emotes` and `tw.Auth.GetAuthToken`.
  - **Recording start:** a span's recording start is the stream start plus `VodFromSec`.
- [ ] **Step 5:** Re-run Step 3's command, then the full `go test ./internal/worker/ -count=1` and `go test -race ./internal/worker/ -run 'GapFill|Chat' -count=1`. Expected: PASS.
- [ ] **Step 6: Commit** `feat(worker): fetch a recovered stretch's chat while the stream is live`.

---

### Task 4: Add a stretch's chat with its part

**Files:**
- Modify: `internal/worker/twitch_gapfill_finish.go` (`finishStaged`, `muxStaged`, `commitStaged`, `recoverCommit`), `twitch_gapfill.go` (`fill`, `cutSpan`'s caller, `recoveredPart`, `commit`)
- Test: `internal/worker/twitch_gapfill_chat_finish_test.go`

**Interfaces — Consumes:** Task 3's `fetchSpanChat`, `planCapturesChat`, `stagedChatName`. **Produces:** `recoveredPart` gains `chat string`, the chat file to place beside the part (`""` = none). Each recovered `database.Segment` row gets `ChatFile = <outDir>/<partBase>.chat.json` when it has chat.

- [ ] **Step 1: Write the failing tests.**
  - `TestFinishTriesBehindChatWithoutWaitingForTheVod`: all video staged, one span `chatBehind`, and the VOD still recording. `finishStaged` calls `vodChat` once inside the download (`download` fake records the call order: `download` → `vodChat` → `end` → `claim`) and never calls the ready-VOD wait. The part is added.
  - `TestFinishSkipsChatWhenTheVodIsGone`: the lookup finds no VOD. `vodChat` is not called, the part is added without `ChatFile`, and the job log names it.
  - `TestStagedPartGetsItsChatFile`: after `addStaged`, the recovered segment row's `ChatFile` is `<outDir>/<partBase>.chat.json`. The file there equals the span's `comments.json`, and the job's `chat_file` is unchanged.
  - `TestCutPartGetsItsChat`: on fill's no-staging path, each recovered part's segment row has a `ChatFile` fetched with `BaseSec` equal to the part's first segment's VOD offset.
  - `TestCommitRecoveryAddsChatOnce`: a crash after the mux and before the commit (the existing `recoverCommit` test seam). The recovered row has one `ChatFile`, and the chat file exists once.
  - `TestChatFailureDoesNotBlockTheAdd`: `vodChat` always fails. The part is added and `CutFailures` is unchanged.
  - `TestRemovalTakesComments`: after `removeAddedSpans`, the span directory, `comments.json` included, is gone.
- [ ] **Step 2:** Run `go test ./internal/worker/ -run 'Finish.*Chat|PartGets|CutPartGets|AddsChatOnce|ChatFailure|RemovalTakes' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - **Before the claim:** `finishStaged` runs one chat try under the existing `beginGapDownload` guard, for spans that are `chatBehind`, against the VOD id `findVod` answers. It runs only when `planCapturesChat` is true, and it does not wait for the VOD to be final.
  - **Copying chat:** `muxStaged` and fill's cut copy the chat beside the part before the transaction. A failed copy drops the part's chat, never the part, and is logged at Warn.
  - **The transaction:** `ReplaceJobSegmentsWithGapFillIf` writes the rows with `ChatFile` set.
  - **`recoverCommit`:** it copies a missing chat beside a part it settles.
- [ ] **Step 4:** Re-run Step 2's command, then the full `go test ./internal/worker/ ./internal/database/ -count=1` and `go test -race ./internal/worker/ -run 'GapFill|Chat' -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(worker): add a recovered stretch's chat with its part`.

---

### Task 5: Live test and documentation

**Files:**
- Create: `internal/twitch/vod_chat_live_test.go`
- Modify: `.github/scripts/live-tests.sh` (group `twitch`), `tools/live-tests` (its group list and tests, if they pin it), `docs/spec/architecture.md` (§ Twitch Archive-VOD Gap-Fill, § VOD chat), `docs/spec/platform-services.md` (VOD chat paging, if described there), `docs-site/docs/guide/twitch.md`

- [ ] **Step 1: Write `TestLiveTwitchVodChatPagesPastTheFirstPage`.** Gate and skip it as `TestLiveTwitchMasterPlaylistParses` does.
  - Find the live channel's recording archive VOD, and skip with the reason when there is none.
  - Run the Task 1 pager anonymously from offset 0 for at least 3 pages.
  - Assert more than 2 pages were read, that offsets never go backwards, and that no id repeats.
  - Then run `FetchVodChatRange` for `[60, 120)` into the test's temp dir. Assert the file parses and every `offsetMs` is within `[0, 60000)`.
  - Log counts only.
- [ ] **Step 2:** Add the test to the `twitch` group and run `bash .github/scripts/live-tests.sh twitch --run TestLiveTwitchVodChatPagesPastTheFirstPage --worktree <worktree>`. Expected: PASS. On a SKIP, retry with another live channel (`--twitch-channel`).
- [ ] **Step 3: Update the documents** to say what is true now:
  - a recovered stretch carries its chat replay, placed on the replay's 1 s grid;
  - partly recovered stretches carry the chat of what they hold;
  - VOD chat downloads in full without a signed-in Twitch session;
  - the 2026-12-11 measurements, in `architecture.md`;
  - the `comments.json` staging file and the rule that it is never `chat.json`.
- [ ] **Step 4:** Run `go test ./internal/docs/ -count=1`. Expected: PASS.
- [ ] **Step 5:** Run `bash .github/scripts/local-gate.sh --full`. Expected: every gate PASS.
- [ ] **Step 6: Commit** `docs: chat for recovered Twitch stretches; VOD chat pages past the cursor refusal`.
