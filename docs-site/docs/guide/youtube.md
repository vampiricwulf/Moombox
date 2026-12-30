# YouTube

This page explains how Moombox archives YouTube: how it finds videos, how it
records a live stream from its very first second, what it does with
scheduled streams, premieres, finished broadcasts and members-only content,
how it picks a quality, and how it copes with the obstacles YouTube puts in
the way — PO tokens, player JavaScript challenges, rate limits, captchas and
blocked IP addresses.

You do not need any of this to get started: add a channel, and Moombox does
the rest. Read on when you want to know why a job is waiting, why a recording
started late, or what a warning in the log means.

## How YouTube videos become jobs

A YouTube job is created in one of these ways:

| Source | What it finds |
|---|---|
| **Feed monitor** | Each enabled YouTube channel's RSS feed, checked every [`monitors.feed_check_interval`](../configuration/monitors.md#monitorsfeed_check_interval). The main discovery path. |
| **DecAPI monitor** | The newest video of every enabled YouTube channel, asked of the third-party service DecAPI (`decapi.me`). A second, faster look that catches a stream the RSS feed has not listed yet. See [`monitors.decapi_check_interval`](../configuration/monitors.md#monitorsdecapi_check_interval). |
| **Members tab** | With YouTube login cookies and [`monitors.membership_discovery`](../configuration/monitors.md#monitorsmembership_discovery) on, each channel's members-only tab. RSS and DecAPI never list members-only videos, so this is the only way Moombox finds them on its own. |
| **Feed history backfill** | When you add a channel (or force it with **Re-scan Feed History**, TUI ++r++ ++b++), Moombox scans the channel's Videos, Live and (with membership discovery) Members tabs back to the archive window, because the RSS feed only ever shows the newest ~15 entries. The Shorts tab is never scanned, so older Shorts are never backfilled: only a new Short that appears in the RSS feed can be archived, and only with `include_non_live_content` on. |
| **By hand** | **Add Video** in the dashboard, ++a++ ++a++ in the terminal UI, or `moombox add` on the command line. |

By default a channel only records live and upcoming streams (premieres that
have not aired yet included). Uploads, finished premieres and broadcasts that
ended before Moombox saw them are only archived when the channel has
[`include_non_live_content`](../configuration/channels.md#channelsinclude_non_live_content)
turned on. A channel's title filter
([`terms`](../configuration/channels.md#channelsterms)) applies to everything
the monitors find for it.
See [Channels](channels.md) for the whole monitoring picture.

The dashboard's **Add Video** box accepts a bare 11-character video ID or any
of these URL forms: `youtube.com/watch?v=…`, `youtu.be/…`,
`youtube.com/live/…`, `youtube.com/shorts/…`, `youtube.com/embed/…` and
`youtube.com/v/…`.

!!! tip "Pick formats or a section by hand"
    In **Add Video**, tick **Advanced** after pasting a YouTube URL. Moombox
    looks the video up and offers a **Video Format** and an **Audio Format**
    list (each can be left on *Auto (best quality)*, or set to *None* for an
    audio-only or video-only file), plus **Start Time** and **End Time** to
    download only part of the video (`HH:MM:SS`, `MM:SS` or seconds; invalid
    input downloads the whole video). The Advanced panel only works for
    YouTube; for a Twitch URL it shows nothing. The choices you made are
    shown in the job's details.

## Scheduled streams and premieres

A stream that has been announced but has not started is an `Upcoming` job.
While it waits, Moombox:

- **Polls the stream's status** with a light request that needs no cookies.
  How often depends on how far away the scheduled start is:

    | Time until scheduled start | Poll interval |
    |---|---|
    | 1 hour or more | about every 10 minutes |
    | under 1 hour | about every 5 minutes |
    | under 5 minutes, or no scheduled start known | about every 30 seconds |

    Each interval gets a little random jitter so requests do not line up.
- **Makes a full look-up every 30 minutes**, picking up a changed title,
  thumbnail or description at no extra cost.
- **Watches for a new start time.** A rescheduled stream sends a
  *Rescheduled* notification.
- **Records the waiting-room chat.** With
  [`downloader.download_chat`](../configuration/downloader.md#downloaderdownload_chat)
  on, the chat is captured from before the stream starts.
- **Checks early when chat bursts.** 30 or more chat messages within 15
  seconds usually means the stream just went live, so Moombox polls at once
  instead of waiting for the next tick.
- **Switches to a signed-in poll** when the stream turns out to be
  members-only, login-only or age-restricted and you have YouTube cookies,
  since the cookie-less poll can no longer see it.

When the poll reports the stream live, Moombox confirms it with a full
look-up, moves the job to `Live` and starts recording.

A waiting job gives up only on a definitive answer: 10 such failed polls in a
row, or a look-up that says the video was made private or removed (`Error`,
*stream unavailable: …*). Network errors, rate limits, YouTube's bot wall and
other temporary refusals never count toward giving up, so a stream scheduled
days ahead survives outages.

**Premieres** are handled exactly like scheduled streams while they wait. The
*Found* notification's text starts with *Upcoming premiere: …* or
*Premiering: …* (instead of *Upcoming: …* or *Live: …*) so you can tell them
from ordinary streams.

## Recording a live stream

### From the very first second

YouTube keeps every segment of a live broadcast available for roughly 120
hours. Moombox uses that: a live capture always starts at the **first
segment of the broadcast**, not at the moment Moombox noticed the stream. A
stream found an hour late, or a Moombox that was started mid-broadcast, still
produces a complete recording.

When a capture starts far behind the live edge, Moombox catches up quickly:
once it is about 40 segments behind, it switches to downloading segments in
parallel with
[`downloader.segment_workers`](../configuration/downloader.md#downloadersegment_workers)
workers, writes them in order, and falls back to one-at-a-time downloading
when it is close to the live edge again. Out-of-order segments wait in a memory buffer bounded
by [`downloader.reorder_buffer_mb`](../configuration/downloader.md#downloaderreorder_buffer_mb)
and [`downloader.reorder_budget_mb`](../configuration/downloader.md#downloaderreorder_budget_mb).

A live broadcast never waits for a download slot.
[`downloader.num_parallel_downloads`](../configuration/downloader.md#downloadernum_parallel_downloads)
only limits VODs, so a busy backlog can never cost you a live stream.

While recording, the job's progress reads like `(V: 1234 A: 1234 C: 5678)`:
video segments, audio segments and chat messages so far.

### When the recording starts at the live edge instead

A few situations make a from-the-start capture impossible. Moombox then
records YouTube's live HLS playlist, which only reaches back a short way, and
the job says so in both UIs as **Recorded from the live edge: *reason*,
joined H:MM:SS in**, and a *Recording From the Live Edge* notification is sent
(the **Live Edge Start** event; see [Notifications](notifications.md)). The
reasons are:

| Reason shown | What happened |
|---|---|
| the stream had been live longer than YouTube keeps its segments (~120 h) | A marathon stream more than 118 hours old when the capture started. |
| the stream's start was already gone from YouTube's ~120 h window | YouTube had already dropped the opening. |
| every DASH format of a kind the job needs was DRM-protected | Only DRM-protected video or audio was on offer. |
| every DASH format of a kind the job needs was DRM-protected, and a post-live stream's HLS holds only its last ~2 h | The same, for a broadcast that had just ended: YouTube's HLS copy of a post-live stream covers only its last two hours or so. |
| no GVS token could be minted for the from-start formats (missing_pot) | The from-start formats need a PO token and none could be made (see [PO tokens](#po-tokens-and-the-youtube-helper)). |
| the player's JS challenges could not be solved and no split pair that needs none was left | See [Signature and n-parameter challenges](#signature-and-n-parameter-challenges). |

Such a recording starts wherever the capture joined, often far into the
broadcast (on a 24/7 stream, months). The [player](player.md#chat-replay)
lines its chat up with the recording by the time its first segment reached
YouTube, so the chat appears where it was sent. Earlier versions put that chat
late by the whole time the stream had been live, so on a long stream no chat
appeared at all; a recording made before the fix is corrected by its join
point. If you had re-timed such a recording's chat by hand with the
player's chat offset to make up for the old placement, that offset now moves
the chat too early by the same amount: clear it (the **✕** beside the offset
box) and the corrected placement takes over.

The playlist reaches back about an hour before the moment the capture
started, but chat is recorded only from that moment, so the first hour or so
of such a recording has no chat.

YouTube serves this playlist with the sound in a separate audio track
beside the picture. Moombox records both and joins them in the archive. The
job log's *selected HLS variant* line says where the audio comes from
(*in the variant* or *separate rendition*), and a finished archive that has
no sound although the stream offered some is flagged **No audio** (see
[Jobs](jobs.md#no-audio)).

!!! warning "Live-edge recordings made by v2.9.8 to v2.9.10"
    Recordings of long-running (24/7) YouTube streams made by v2.9.8 to
    v2.9.10 without a signed-in session may have no audio track: those
    versions recorded only the picture of this playlist. To check one, open it
    in a player and look for an audio track, or run
    `ffprobe <file>` and look for an `Audio:` stream. Such a recording
    cannot be repaired after the fact: the sound was never downloaded.

    A recording still in progress when you upgrade is split where the new
    version takes over: what was recorded before is kept as a silent file
    beside the archive (its name ends in `.restart-` and a number), and the
    archive itself has sound from that point on.

If the live HLS playlist is DRM-protected too, there is nothing Moombox can
record: see [Streams Moombox cannot record (DRM)](#streams-moombox-cannot-record-drm).

### Quality changes mid-stream

Every 30 seconds Moombox checks which qualities the stream currently offers.
If the best available quality changes (a streamer switches from 720p to
1080p, say), the current part is closed and muxed, and recording continues at
the new quality in a new part. The result is several files named
`… - part1.mp4`, `… - part2.mp4` and so on, with a *Quality Split*
notification. A change that comes less than 10 seconds into a part is
ignored. At the end, neighbouring parts whose streams turn out to be
identical are joined back into one file, and a job that ends with a single
part loses the `- part1` suffix.

A segment YouTube keeps refusing while the stream moves on is skipped the
same way: the part closes at the hole and the next part starts just after it.

A restart can split a recording too. If Moombox restarts during a live
stream and now picks a different format than the one it was recording (you
changed the quality settings before restarting, say, or YouTube no longer
offers the old one), the part recorded so far is closed and muxed as it is,
and recording continues in the new format in a new part. Two formats are
never mixed in one file. The *Quality Split* notification is sent only when
the resolution changed.

A video download that restarts in a different format keeps what it had
downloaded as a set-aside file (muxed to its own file beside the archive)
and downloads the video again from the start in the new format.

### Interruptions and the end of a stream

- **Stalls.** When no new segment arrives, Moombox shows *Waiting for next
  segment…* and checks every 30 seconds whether the stream has ended. If
  nothing arrives for
  [`downloader.maximum_timeout`](../configuration/downloader.md#downloadermaximum_timeout)
  (10 minutes by default), the recording is finalized even if YouTube still
  calls it live.
- **Interrupted broadcasts.** When the streamer's connection drops but YouTube
  says the broadcast may resume, the job shows *Stream interrupted - waiting
  for resume… (12m 30s)* for up to
  [`downloader.interruption_timeout`](../configuration/downloader.md#downloaderinterruption_timeout).
  If it does not come back, the archive is finalized and marked **Incomplete
  tail**; **Resume** (or the monitor seeing the same broadcast live again)
  can still add the missing end. See [Jobs](jobs.md).
- **Confirming the end.** When the downloaders stop, Moombox asks YouTube
  whether the stream really ended (*Verifying stream ended…*). If YouTube
  still says it is live, Moombox keeps trying for about half an hour (checks
  every 5 minutes) before it accepts the end, so a brief CDN hiccup never
  cuts a recording short.
- **Losing the network.** A connectivity outage pauses the job rather than
  ending it (*Waiting for network connectivity…*); see
  [Network, disk and memory settings](../configuration/disk-memory-connectivity.md).

YouTube's download URLs expire after about six hours. Moombox fetches fresh
ones when YouTube refuses an expired link, and for some live formats renews
them ahead of time, so long streams keep recording.

### Restarts and set-aside recordings

Moombox saves a live capture's position regularly. If Moombox is restarted
(or crashes) during a stream, the job picks up where the staged files end and
carries on.

Sometimes a capture cannot be continued — its resume data is missing or does
not match what YouTube now serves. Moombox then **never overwrites** the
footage already on disk. It renames the staged recording to
`<name>.restart-<timestamp>`, logs a warning (*Staged recording set aside for
a fresh start*), and starts a fresh capture from the beginning of the
broadcast. Because the fresh capture starts at the first segment too, the two
overlap: the set-aside recording is never merged into the archive.

- When the job finishes, every set-aside recording is muxed into its own file
  beside the archive, named `<archive name>.restart-<timestamp>.mp4`.
- If that did not happen (the job ended in `Error` or was cancelled, or the
  mux failed), the job's details show **Set-aside Recordings (N)** with each
  recording's time and size, and a **Recover** button. In the terminal UI the
  same action is ++a++ ++s++ (*Recover Set-aside Recordings*, confirm-gated).
  Recover muxes each one into its own file and, if a chat capture was kept,
  places it beside the first. It is offered only when the job is not active.
- Staging that still holds a set-aside recording is protected from the
  automatic cleanup. If such a folder ever shows up on the dashboard's
  **Orphaned** tab, its row lists the set-aside recordings, and deleting it
  warns that captured footage is deleted too (see
  [Storage](storage.md#orphaned-files)).

### After the broadcast: post-live and VODs

If a broadcast has already ended when Moombox gets to it, YouTube serves it
in one of two shapes:

- **Post-live** — YouTube has not finished processing the recording yet.
  Moombox downloads the segments directly from the start.
- **VOD** — a finished broadcast, a premiere or an ordinary upload, served
  as a normal video. Moombox downloads the whole file in chunks, retrying
  each chunk on errors and fetching a fresh URL if the old one expires
  mid-download.

A VOD waits for a free slot under
[`downloader.num_parallel_downloads`](../configuration/downloader.md#downloadernum_parallel_downloads)
and shows *Waiting for a download slot…* meanwhile. If its look-up is more
than an hour old when the slot frees, it is looked up again first.

Older videos found by the archive window or the backfill are **backlog**:
they start as `Queued` and are let in a few at a time per channel
([`monitors.archive_slots`](../configuration/monitors.md#monitorsarchive_slots)).
See [Jobs](jobs.md).

A live job that was split into parts and is only restarted after the
broadcast has ended comes back as a VOD and downloads the complete recording
from the start; once that is done it becomes the archive, and the earlier
parts are kept beside it as `.restart-` files.

### The pre-roll ad wait

When Moombox downloads a VOD (a finished broadcast or an upload — never a
live or post-live capture) and YouTube's answer includes a pre-roll ad, which
happens for a signed-in account without YouTube Premium, every media URL in
it is refused until the ad could have been skipped. Moombox waits that out
before its first request, showing *Waiting out YouTube's pre-roll ad… (12s
left)*. It is a few seconds and needs nothing from you.

## Quality selection

What Moombox records is decided, in order, by:

1. **An intact rendition first.** A rendition YouTube encoded much shorter
   than the video (its track would stop partway) is used only if nothing else
   exists.
2. **Resolution**, measured on the frame's shorter edge, capped by
   [`downloader.max_video_resolution`](../configuration/downloader.md#downloadermax_video_resolution)
   (2160 by default). The largest size at or under the cap wins; if nothing is
   that small, the closest one above it.
3. **The channel's or job's quality preference**
   ([`channels[].quality_preference`](../configuration/channels.md#channelsquality_preference)),
   for example `1080p60` or `audio_only`, applied within the cap.
4. **Frame rate** — 60 fps over 30 fps at the same size when
   [`downloader.prefer_60fps`](../configuration/downloader.md#downloaderprefer_60fps)
   is on (the default).
5. **Dynamic range** — HDR over SDR with
   [`downloader.prefer_hdr`](../configuration/downloader.md#downloaderprefer_hdr)
   (the default); SDR first without it. Dolby Vision ranks last either way.
6. **Premium renditions** (YouTube's higher-bitrate "Premium" copies, only
   offered to a signed-in Premium account) over ordinary ones.
7. **Codec** — AV1, then VP9 HDR, VP9, HEVC, H.264, VP8.
8. **Bitrate.**

Audio is ranked on its own: the original-language track first, then
YouTube's audio-quality grade, the number of channels, the codec (Opus, then
AAC, then the surround codecs) and bitrate. A 5.1 surround track therefore
beats stereo when YouTube offers one; most browsers cannot play E-AC-3 or
AC-3, which the dashboard player tells you about (VLC or mpv play it).

The job's details list each recorded part with its resolution.

Some old uploads (mostly from before 2012) store 4:3 frames that YouTube
stretches to 16:9 on playback, marked by a `yt:stretch=16:9` keyword. Moombox
muxes such a video with the display aspect the keyword asks for, as yt-dlp
does, so the archive plays at the intended shape rather than squeezed. The
ratio is kept with the staged files, so a later **Mux** or a re-mux after a
restart applies it too. The video stream itself is not re-encoded.

## Live chat

With [`downloader.download_chat`](../configuration/downloader.md#downloaderdownload_chat)
on (the default), Moombox saves the chat of every YouTube job:

- **Live streams** — from the waiting room onward. Moombox switches from
  YouTube's filtered *Top chat* view to the unfiltered *Live chat* view when
  YouTube offers it.
- **Finished broadcasts** — the chat replay. After the video has finished
  downloading, the job may wait a while longer for the replay to finish
  paging; it gives back its download slot meanwhile.

The chat is written to `<name>.chat.json` beside the archive. Deleted,
retracted and replaced messages are kept with a marker rather than removed,
and every chat event that is not a message (banners, polls, tickers and
moderation actions) goes to `<name>.chat.raw.jsonl`. The chat capture
survives a restart. The dashboard player replays it next to the video; see
[Player and chat replay](player.md).

## Members-only, private and age-restricted videos

These need YouTube login cookies; see [Cookies](cookies.md).

| YouTube's refusal | Where the job ends | What to do |
|---|---|---|
| Members-only, request not signed in | `COOKIES?` — *Member-only: … the request was not signed in* | Provide fresh cookies. The job resumes on its own once YouTube sign-in works again. |
| Members-only, signed in but not a member | `COOKIES?` — *Member-only: … most likely this account is not a member of this channel* | Export cookies from the account that holds the membership. Refreshing the same cookies cannot help, so Moombox does not try; the job resumes when the cookies belong to a different account. |
| Login required | `COOKIES?` — *Login required: …* | Provide working cookies. |
| Private, while your cookies look dead | `COOKIES?` — *Private video: … they look dead* | Re-export cookies if this account was granted access. |
| Age restricted | `Error` — *Age restricted: … (cookies from an age-verified account would allow this)*. No error notification is sent, so the job's error text is the only sign. | Use cookies from an age-verified account, then Reinitialize the job. |
| Private or removed | `Error` | Nothing; the video is gone. |

A backlog VOD parked in `COOKIES?` goes back to `Queued` when the cookies are
fixed, so it is paced like the rest of the backlog. Members-only streams are
otherwise recorded exactly like public ones, chat included.

### Streams Moombox cannot record (DRM)

When every format a job needs is DRM-protected, Moombox first falls back to
YouTube's HLS playlist (see
[the live-edge reasons](#when-the-recording-starts-at-the-live-edge-instead)).
If that playlist is encrypted as well — or a VOD's HLS playlist is refused as
encrypted, or a live playlist turns encrypted mid-stream — the job ends in
`Error` with text starting *DRM-protected; Moombox cannot record it: …*
(*…; the HLS fallback is DRM-protected too: …* when the fallback was tried).
No cookie, retry, Reinitialize or quality change helps; Moombox does not
decrypt DRM.

## PO tokens and the YouTube helper

YouTube increasingly asks the web player to prove it is a real browser. The
proof is a **PO token** ("proof of origin"), produced by Google's BotGuard
challenge, and YouTube requires it on the video-stream URLs of many formats.
A request without one is refused.

Moombox makes real PO tokens by itself. For that, and to answer YouTube's
[player challenges](#signature-and-n-parameter-challenges), it has to run
scripts that YouTube sends. They run in the **YouTube helper**: one more copy
of Moombox, which starts when there is something to run and ends by itself
about 30 seconds after its last task. There is nothing to install, to switch
on or to set.

- **In the task manager** you see one more `moombox` process while the helper
  works. That is normal. If you record from YouTube, it also appears about a
  minute after every start, when Moombox tries out tokens and signatures once,
  so that a problem shows before the next stream and not during it.
- **Memory.** The helper takes memory only while it runs. Between downloads it
  is gone. Rough figures are under
  [Memory](../configuration/disk-memory-connectivity.md#memory).
- **Closed off.** YouTube's scripts run in the helper and nowhere else. It
  opens no files and no network connections: Moombox fetches what the scripts
  need and hands it over. Your cookies are not among that, so the helper never
  sees your login.
- **Network.** The requests for tokens therefore go through the same
  [proxy](../configuration/network.md#outbound-proxy) as everything else, so
  tokens come from the same address as the downloads.
- **Caching.** A token is reused for up to six hours for the same video
  binding, so the helper is needed rarely.
- **The token endpoint.** The same tokens can be handed to yt-dlp; see
  [yt-dlp plugin](ytdlp-plugin.md).

### When tokens or signatures fail

A single failure is no warning yet. Moombox tries again by itself after 30
seconds, and once more a minute later. If both tries fail too, about a minute
and a half after the first failure, a warning appears in both UIs and a
notification is sent:

| What fails | Dashboard | Terminal UI (narrow) | Notification | What suffers |
|---|---|---|---|---|
| PO tokens | **YouTube tokens failing** | `TOKENS FAILING` (`POT`) | *YouTube Tokens Failing* | Some YouTube downloads, such as members-only and age-restricted videos, may fail. |
| Signatures, `n` included | **YouTube signatures failing** | `SIGS FAILING` (`SIG`) | *YouTube Signatures Failing* | Most YouTube downloads may fail or use lower quality. |
| Both | **YouTube helper failing** | `HELPER DOWN` (`HLP`) | *YouTube Helper Failing* | Most YouTube downloads may fail or use lower quality. |

- **The reason** is in the hover text of the dashboard's warning (on a phone,
  tap the **⚠**), in the notification and in the log. The notification has it
  in the field **Reason** or, if both fail for different reasons, in
  **Reason (tokens)** and **Reason (signatures)**.
- **Moombox checks again by itself**, every 5 minutes and, after the first
  hour, every 30 minutes. The dashboard's hover text says when the next check
  is due. As soon as one succeeds the warning goes, and *YouTube Tokens
  Working Again*, *YouTube Signatures Working Again* or *YouTube Helper
  Working Again* is sent.
- **The notifications** belong to the events `sidecar_down` (the warnings,
  which ping your mention by default) and `sidecar_restored` (the all-clears,
  no ping); see [Notifications](notifications.md#system).
- **While Moombox is offline** or waits out a
  [rate limit or a captcha](#rate-limits-and-captchas), it runs no checks and
  raises no such warning. Those have messages of their own. The exception is a
  captcha or a rate limit on YouTube's homepage alone, which Moombox needs to
  make tokens. Nothing else would tell you about that, so the token warning
  does, and gives it as the reason.

Moombox works around the missing pieces where it can. If YouTube offers a copy
of the video that needs neither a token nor the player JavaScript, Moombox
records that one: for a VOD it looks the video up again without cookies; a
live capture falls back to formats that need neither, and if there are none,
to the live HLS playlist (recorded from the live edge). Some qualities may be
missing then.

If there is no such copy, the job fails and stays in `Error`. Once the warning
has gone, **Resume** keeps what was already recorded and continues, for example
with a stream that still runs. **Reinitialize** discards it and starts over, so
use that only if nothing was recorded (see [Jobs](jobs.md#error)). A backlog VOD
does not fail at once when the helper cannot be started: it goes back to
`Queued` and is [retried up to three times](jobs.md#backlog-retries).

If the helper cannot be started at all, a download first waits for it, for a
minute or a little more. The job's log says which path it took and why.

What you can do about a warning that stays depends on the reason:
[Troubleshooting](../help/troubleshooting.md#what-the-reason-means) has a table
of what they mean.

## Signature and n-parameter challenges

YouTube scrambles many stream URLs: a **signature** that must be unscrambled
and an **`n` parameter** that must be answered by running code from YouTube's
player JavaScript. A URL with either one unanswered is refused.

Moombox downloads the player script, prepares it, and solves both kinds of
challenge with it in the [YouTube helper](#po-tokens-and-the-youtube-helper).
The prepared script is kept, so that the next download with the same player
version starts faster:

- It is in `Moombox/players` in your cache folder:
  `%LOCALAPPDATA%\Moombox\players` on Windows, `~/.cache/Moombox/players` on
  Linux (or under `$XDG_CACHE_HOME`), `/data/.cache/Moombox/players` in the
  Docker image.
- The folder takes about 10 MB for each player version, so some tens of MB.
  Moombox deletes the files it has not used for 7 days. If you delete them
  yourself, it makes them again.
- Once a day while a player is in use, and after YouTube has refused a link,
  Moombox asks YouTube whether the script has changed.
- Without a cache folder it can write to, Moombox works too, but it has to
  prepare the script again each time the helper starts. On a small board that
  is slow.

The script as YouTube sent it is kept in the same place, in the folder
`player_cache`, and is deleted after a day without use. Without a cache folder
that Moombox can write to, it is under `yt-cipher` in the system temp folder.

YouTube publishes each player version as several files. Moombox solves with
the main one or, if that does not work, with the TV file of the same version.
Behind its own solver stands yt-dlp's, unchanged, as the safety net. It is
asked when Moombox's own finds no answer in either file, and it is slow: a new
player version takes it 10 to 25 seconds on a fast PC, and longer on a small
board. Moombox logs a warning, once per player version, when it has to use the
TV file or yt-dlp's solver. Downloads carry on, and there is nothing to do.

Two more things help to get the answers right:

- The first signature of each length a player produces teaches Moombox that
  player's scrambling pattern. It keeps the pattern on disk and can use it
  even while the helper cannot run.
- When YouTube refuses a link, yt-dlp's solver checks Moombox's answers in the
  background, once per player version. If they differ, Moombox uses yt-dlp's
  from then on. Meanwhile the helper keeps one processor core busy, for 10 to
  25 seconds on a fast PC and longer on a small board.

A URL whose `n` no solver can answer is never sent. When the challenges
cannot be solved at all — a new player version no solver understands yet, or
a player script that cannot be downloaded — Moombox drops every format that
needs them and uses the ones that do not (log line *the player's JS challenges
cannot be solved — dropping every format that needs them*). For a live capture
that means the formats that need no player JavaScript, recorded from the
start, or failing those, the live HLS playlist. If this happens in the middle
of a live recording, the part so far is kept as its own file and recording
continues in a new part on the fallback path. A job for which no format is
left ends in `Error`. As long as the challenges cannot be solved, new jobs
prefer formats that need no player JavaScript from the outset, and the job's
log warns that some formats may be missing.

!!! tip
    A new YouTube player version can occasionally break challenge solving
    until Moombox is updated. Meanwhile Moombox records what YouTube also
    offers without challenges, and other jobs fail. Check for an update (see
    [Updating](../getting-started/updating.md)).

## Rate limits and captchas

YouTube sometimes refuses a session with *This content isn't available, try
again later*, or answers every request with HTTP 429. That is a rate limit,
which YouTube says lasts up to an hour. Moombox waits it out instead of
failing jobs:

- **The job's error text** words it the way yt-dlp does, for example *… Your
  account has been rate-limited by YouTube for up to an hour* (signed in) or
  *… The current session has been rate-limited …* (not signed in).
- **Backlog pauses for an hour.** The first refusal stops the scheduler from
  admitting any YouTube backlog video for an hour, and a backlog VOD that was
  refused goes back to `Queued` for that hour without using up its retries.
  The hold survives a Moombox restart.
- **Other jobs wait in place.** A live stream, a newly published video or a
  video you added keeps its status and tries again every 30 minutes, showing
  *Rate-limited by YouTube; fetching again… (24m 0s left)*.
- **A stream about to go live** keeps polling and recording its chat; a
  go-live confirmation YouTube refused is retried 2, 5, 10 and 20 minutes
  after the first refusal, then every 30 minutes.
- **Giving up.** A job ends in `Error` (the message ends *(gave up after 24
  hours of refusals)*) only once its refusals have gone on for 24 hours **and**
  it has been refused at least 3 times. Refusals only count once the stream is
  live or over; while a stream is still upcoming they cost it nothing. Any
  answered request ends the spell.

**Captchas** are handled the same way, with the line *YouTube asks for a
captcha… (24m 0s left)*. A captcha only passes when someone solves it, so
Moombox sends one *YouTube Captcha Required* notification per spell (not one
per job) and *YouTube Captcha Cleared* when requests succeed again. Solve it
by opening YouTube in a browser signed in with the same account as your
cookies. These notifications use the *Captcha Required* event, which does not
ping your mention unless you add it; see [Notifications](notifications.md).

!!! tip "Fewer requests"
    If rate limits are frequent, set
    [`monitors.probe_cooldown`](../configuration/monitors.md#monitorsprobe_cooldown)
    to stop the monitors re-checking the same videos every cycle, and
    consider fewer [archive slots](../configuration/monitors.md#monitorsarchive_slots)
    so the backlog runs slower.

## The substitute video: blocked IP addresses

When YouTube blocks an IP address, it sometimes answers a request for one
video with the player data of a **different** video. Moombox checks every
answer against the video it asked for and never records a substitute.

When every client it tried was answered with a substitute, the look-up fails
with *every Innertube client returned a player response for a different video
— this IP is likely being blocked by YouTube*, and the log names the
substitute video. Then:

- a stream still waiting to go live keeps waiting — the refusal does not
  count toward giving up;
- a backlog VOD goes back to `Queued` and is retried up to three times
  (after 5, 10 and 20 minutes) before it ends in `Error`;
- any other job ends in `Error`;
- a running recording's 30-second quality check simply skips that tick
  instead of asking YouTube again and again.

A substitution also counts as "the network works", so it never makes Moombox
think it is offline. Moombox cannot get around an IP block; it passes when
YouTube lifts it, or when Moombox connects from a different address.

## Related settings

| Setting | What it changes |
|---|---|
| [`downloader.max_video_resolution`](../configuration/downloader.md#downloadermax_video_resolution) | Resolution cap |
| [`downloader.prefer_60fps`](../configuration/downloader.md#downloaderprefer_60fps), [`downloader.prefer_hdr`](../configuration/downloader.md#downloaderprefer_hdr) | Frame rate and HDR preference |
| [`channels[].quality_preference`](../configuration/channels.md#channelsquality_preference) | Per-channel quality |
| [`downloader.download_chat`](../configuration/downloader.md#downloaderdownload_chat) | Chat capture |
| [`downloader.segment_workers`](../configuration/downloader.md#downloadersegment_workers) | Catch-up speed |
| [`downloader.maximum_timeout`](../configuration/downloader.md#downloadermaximum_timeout), [`downloader.interruption_timeout`](../configuration/downloader.md#downloaderinterruption_timeout) | Stalls and interruptions |
| [`monitors.membership_discovery`](../configuration/monitors.md#monitorsmembership_discovery) | Members-only discovery |
| [`monitors.latency_backfill`](../configuration/monitors.md#monitorslatency_backfill) | Asking YouTube the latency setting of old recordings |
| [`monitors.decapi_check_interval`](../configuration/monitors.md#monitorsdecapi_check_interval) | DecAPI polling |
