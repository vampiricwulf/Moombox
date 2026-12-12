# Chat for Twitch gap-fill stretches — design

Status: designed 2026-12-11. The owner asked for it ("Yes, design it") and said to build it once the design is finished, then release ("bump patch version, tag, and push"). The calls marked **(call)** are Claude's, made without a question to the owner.

## Intent

A live Twitch capture now recovers the stretches it missed (the opening, ad breaks, outages) from the archive VOD, as separate parts. Those parts have no chat. The VOD carries a chat replay, so a recovered stretch can carry the chat viewers saw during it. The owner noticed the chat is visible in VODs and asked whether the missed chat can be grabbed too.

Success: a recovered part plays in the dashboard's player with the chat of its stretch beside it, as a captured part does.

## Measured (2026-12-11, anonymous, read-only)

- Twitch serves chat replay for a VOD that is still recording. Comments were served at offsets 0, 3500 and 17000 on three live channels, the last within two minutes of the live edge.
- A replay comment's `id` is the live IRC message's `id` tag: 135 of 136 messages recorded over 45 s on a busy channel were found in the replay. The missing one was probably deleted by a moderator.
- Comment offsets (`contentOffsetSeconds`) are whole seconds on the VOD's timeline, 0.7–1.7 s behind (sent time − stream `createdAt`).
- Anonymous paging by cursor is refused on any VOD, recording or finished: the second page answers `failed integrity check` with `comments: null`. Paging by offset is served. A page holds 39–59 comments. On the biggest channel live at the time, one page covered about 17 s.

## Finding: the existing VOD chat download stops after one page

`VodChatDownloader` pages by cursor. Anonymously, its second page is refused. `parseGQLBody` (`internal/twitch/api.go`) turns the refusal into a plain `gql error (…): failed integrity check`, which `VodChatDownloader` treats as transient. It retries and, after five errors, fails with "too many VOD chat errors" (`vod_chat.go:339`). A Twitch VOD job without a signed-in Twitch session therefore archives about 50 comments of its chat and ends incomplete. Nobody has measured the signed-in answer.

This design fixes that bug too, because the stretch fetch needs the same paging **(call)**.

## Goals

- Every recovered stretch gets a chat file, whether it was fetched early or after the stream: `<partBase>.chat.json` beside the part, recorded on its segment row, like a captured part's chat.
- Fetch a stretch's chat in the same look that fetches its video, while the stream is live. Chat then survives the VOD being deleted, as the video now does.
- Page past the first page whether or not a Twitch session is signed in. This applies to the stretch fetch and to `VodChatDownloader`.

## Non-goals

- Chat for jobs finished before this change.
- Removing replay comments that the live capture also recorded. **(call)** A message IRC received during an ad or an outage sits in a neighbouring part's chat file, at a time that part's video does not show. Removing it from the recovered stretch would leave a viewer of that stretch without it. The replay is kept whole. The duplicate copy in the neighbour's file is left where it is, unchanged.
- A separate chat progress line in either UI. "N of M spans fetched" still counts video.

## Anti-goals

- Chat never delays or blocks adding a stretch's video. A stretch whose chat failed or is partial is added with what was fetched, or without chat.
- No chat is fetched for a job that does not capture chat (`[downloader] download_chat` off when the capture started).
- No database write of the job happens inside the guarded download window (`beginGapDownload` to `end()`). A write there lets a Delete deadlock on its own download (Task 6 review).

## Approaches

1. **One range fetch in `internal/twitch`, shared paging (chosen).** A plain function fetches the comments between two VOD offsets into a chat file. It writes nothing to the database and calls no job callbacks. The worker calls it per stretch. `VodChatDownloader` and the range fetch share one paging step, which tries the cursor and falls back to the offset on an integrity refusal.
2. **Reuse `VodChatDownloader` per stretch with start and end options.** It brings its resume sidecar and progress callbacks. Those callbacks write job progress, which is unsafe inside the guarded window, and its whole-VOD resume logic does not fit a range.
3. **Fetch chat only when the stretch is added.** Simpler, but chat is lost when the VOD is deleted before the stream ends, unlike the video.

## Design

### Paging (fixes both fetches)

One paging step is used by both `VodChatDownloader` and the range fetch.

- Ask by cursor while cursors are answered.
- `parseGQLBody` recognises the refusal and returns a typed `ErrIntegrityRefused`. It matches on `extensions.code` `IntegrityCheckFailed` or, failing that, on the message `failed integrity check`. On that error, the paging step switches to offset paging for the rest of the run and logs this once at Info.
- With offset paging, the next request asks for the last comment's offset when that is past the current one. Otherwise it asks for the current offset + 1 s, and the rest of that second is skipped. Comments already seen are dropped by `id`.
- The number of seconds skipped this way is logged once at the end of the run. A second holding more than one page is rare: one page covered about 17 s on the busiest channel.
- `ErrVodCommentsMissing` keeps its meaning: null comments with no error.

### Range fetch

`twitch.FetchVodChatRange(ctx, api, opts) (count int, err error)` writes a standard `TwitchChatData` file. Its options are:

- the VOD id, channel login, channel display name and channel id;
- `FromSec` and `ToSec`, VOD offsets;
- the path to write;
- the base: the VOD offset that is time 0 of the part;
- `RecordingStart`, the part's wall-clock start;
- the auth-token func;
- the emote resolver.

Each message is placed as follows:

- `offsetMs` is (comment offset − base) × 1000.
- `timestampMs` is the VOD's start plus the comment offset, as VOD chat does today.
- The file carries the `utf16` emote-offset marker and is built by the same edge-to-message conversion `VodChatDownloader` uses (extracted, not copied).

Precision is about 1 s, the grid Twitch's replay uses. The video's placement is exact; chat is not, and the docs say so.

The fetch stops at the first comment past `ToSec`. It writes to a temporary file and renames it into place, so a file under its name is complete. A run that fails writes nothing and is retried whole on the next look. A stretch's chat is small (minutes of comments), so resuming mid-range is not worth a sidecar **(call)**.

### When stretches get chat

- **File name:** a stretch's chat is `gapfill/<n>/comments.json`. It is never named `chat.json`, because `findKeptChatCapture` (`orchestrator_mux.go`) and `isChatCaptureFile` (`worker.go`) treat any `chat.json` in staging as the live chat capture.
- **What is fetched:** chat is fetched for the part of the stretch whose video is fetched, from `VodFromSec` to `NextSec`, not only once the stretch is complete. A stretch that is never completed, because its VOD was deleted or it was added partly fetched, still carries the chat of what it holds. The span record gains `ChatToSec`, the VOD offset the file covers. Each fetch rewrites the file whole; a stretch's chat is a few minutes of comments.
- **Early (while live):** a look fetches chat for every span whose `ChatToSec` is behind its `NextSec`. That includes spans whose video is complete, which `remainingSpans` does not list, so the look walks those too.
  - It runs under the capture's own context, like the video. That context is cancelled (`stop()`) before the capture's staging is touched, so nothing is written after a reset or Delete has removed staging.
  - A failed chat fetch logs at Warn, counts no attempt or cut failure, and does not arm the backoff by itself. The fetcher retries it on its next look, whatever starts that look: a new part, a video retry, or another span's progress.
- **After the stream (`finishStaged`):** before the claim, any span whose chat is behind its video gets one try.
  - The try runs under `beginGapDownload`, against whatever VOD the lookup answers. It does not wait for the VOD to be final: `readyVod`'s wait is for video only.
  - When every stretch's video is already staged, that try is the only work before the claim.
  - If the VOD lookup fails or finds no VOD, the try is skipped and the stretch is added with what it has.
- **Fill's cut (no staging, today's after-stream path):** each recovered part gets its chat in the same pass, from the same ready VOD.
- **Whether the job captures chat:** this is recorded when the capture starts. `wanted.json` and the plan gain `Chat bool` (`json:"chat,omitempty"`), from `[downloader] download_chat`. A plan written before this change has no such field. It counts as chat on when any of the job's segments has a `ChatFile`, and as chat off otherwise.
- **When the VOD is gone or the job is chat-off:** the stretch is added with whatever chat it has, or none. The job log names it.
- **Refused segments:** the builder measures with ffprobe whether a part muxed with `MuxCopy` keeps a refused segment's time as a gap.
  - If it does, a comment's placement is offset − base.
  - If the timeline closes up, comments inside a refused range are dropped, and each later comment moves back by the refused seconds before it.
  - A test pins whichever rule matches the measurement.

### Adding

`addStaged` and fill's cut copy the stretch's chat beside the part as `<partBase>.chat.json` and set `Segment.ChatFile`, as `muxSegment` does for a captured part. The part's `ChatFile` is recorded in the same transaction (`ReplaceJobSegmentsWithGapFillIf`).

The job's `chat_file` and `chat_filename` do not move **(call)**. They stay on the recorded footage, as `output_file` does (owner decision PR-R5); the gap-fill commit writes neither today.

Commit recovery (`recoverCommit`) copies a part's chat beside it when the chat is missing. Removal (`removeAddedSpans`) removes `comments.json` with the rest of the span directory.

### UI and docs

- **No new controls.** The player already reads per-part chat.
- **Docs:** `docs-site` Twitch guide says recovered stretches carry their chat, on the replay's 1 s grid, and that VOD chat now downloads in full without a signed-in Twitch session.
- **Spec:** `architecture.md` records the measurements and the paging rule.

### Tests (the builder chooses names)

- **Paging:**
  - an integrity refusal switches to offset paging and the run completes;
  - a saturated second is skipped and counted;
  - duplicates across the switch are dropped;
  - `VodChatDownloader` gets past page 1 against a fake that refuses cursors.
- **Range fetch:**
  - offsets are rebased to the part;
  - the fetch stops past `ToSec`;
  - a failure leaves no file.
- **Early fetch:**
  - a stretch's chat lands beside its media, including for a partly fetched stretch;
  - a complete stretch whose chat failed gets its chat on a later look;
  - `comments.json` is never taken for the live chat capture by `findKeptChatCapture` or `keepOnlyChatCapture`;
  - a failed chat fetch does not stop the video from being added, and does not make the add wait for a final VOD;
  - a legacy plan with no `chat` field follows its segments' chat files;
  - chat-off fetches nothing;
  - an interrupted chat fetch writes nothing after staging was removed.
- **Adding:** the part's `ChatFile` is recorded in the same transaction, and a crash between mux and commit adds the chat once.
- **Live test:** `TestLiveTwitchVodChatPagesPastTheFirstPage` in the twitch group, run anonymously by the runner. On the live channel's recording VOD, the paging step reaches more than two pages past offset 0 and the offsets increase. It logs counts only.

## Left to the builder

- File names inside `internal/twitch` and `internal/worker`.
- The exact `Chat` field encoding in `span.json`.
- How the extracted edge-to-message conversion is shared.
