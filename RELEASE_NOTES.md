**Fixed: YouTube live-edge recordings had no sound.** From this version on, Moombox records the sound of these recordings: it downloads YouTube's separate audio track alongside the picture and joins the two, and a recording that still ends up without sound is flagged **No audio** instead of finishing silently. Recordings that YouTube served from its live-edge HLS playlist could be silent before this. That mostly affects recordings that v2.9.8 to v2.9.10 made of long-running (24/7) streams without a signed-in session, and can also affect any recording made when Moombox had to start at the live edge, signed in or not: no PO token, a player whose challenges could not be solved, DRM, or a stream whose start YouTube no longer kept. In those cases YouTube sends the picture and the sound as separate tracks, and those versions recorded only the picture; earlier versions recorded this playlist the same way. To check an older recording, run `ffprobe <file>` and look for an `Audio:` stream; the **No audio** flag is only set on recordings this version finishes, so older ones are not marked. A silent recording cannot be repaired, because the sound was never downloaded. A capture that is still running when you update is split at the moment the new version takes over: the part recorded before the update is kept as a silent file beside the archive, with `.restart-` and a number in its name, and the archive has sound from that point on.

**After you update (no downgrade).** The database moves to schema v31. Once this version has opened it, older versions refuse to start on it. If you might want to go back, stop Moombox and copy the database file (`moombox.db` by default) before you update.

**After you update (chat offsets).** Chat used to play late on a recording that joined a stream partway through (a 24/7 stream, DRM, no PO token). If you set a chat offset by hand on such a recording, it was making up for that delay. Chat is now placed correctly, so the same offset now makes chat early by the same amount. Clear it with the **✕** beside the offset box. An offset you set yourself is always kept. A YouTube recording with no offset now plays with a suggested one (see below); type `0` if you want none.

**After you update (Delete).** Delete still leaves a job's files on disk, listed under **Orphaned** (TUI: `A O`). It now also leaves a history entry for more kinds of job:
- every YouTube job. The entry holds its video back even while the stream is upcoming or live.
- a Twitch VOD or broadcast you added by URL.
- a Twitch channel job that had to wait for its broadcast.

The monitors do not pick those videos up again. To archive one again, remove its entry under **Orphaned History Entries** on the same tab. A YouTube job deleted before this update holds back only its finished video.

**After you update (Linux, yt-dlp plugin).** For a systemd install, add `KillMode=mixed` under `[Service]` and run `systemctl daemon-reload`. Stopping the service then signals Moombox, not FFmpeg. If you use the yt-dlp plugin, it now shows as Outdated: click **Update** on its dashboard card, or use `E Y` in the TUI.

## Features

- **YouTube recordings get a suggested chat offset.** Moombox stores the stream's latency setting (Normal, Low or Ultra low) when it records or downloads it. For a recording with no offset set, the player uses a typical viewer delay for that setting: 20 s, 7 s or 4 s on live recordings made with this version. Older recordings and VOD downloads get 15 s, 2 s or 0 s, because their chat already sits a few seconds later. The suggestion appears in the offset box. A number you type replaces it and is never changed; emptying the box or clicking **✕** brings the suggestion back. Twitch recordings, uploads that were never streams, and streams with no stated setting get no suggestion. Job details in both UIs have a **Latency** row.
- **Older YouTube recordings get their latency setting in the background.** Starting 5 minutes after Moombox starts, it asks YouTube about one recording a minute, only while online. It pauses during a YouTube rate limit and while a capture is starting. A recording YouTube does not answer is asked again later, up to three tries per start. Turn this off with `monitors.latency_backfill` (default on, no restart needed), under Settings → Monitors in both UIs. The line under the switch shows its state, such as `212 of 540 recordings done` or `caught up (540 recordings)`. The log gets a `latency backfill:` line each time it changes state.
- **Chat now lines up with YouTube recordings that start at the live edge.** Such a recording joins the stream partway through. Its chat used to play late by the whole time the stream had been live, so on a long stream no chat showed at all. A live recording now stores when its first segment reached YouTube, and the player places chat by that time. Older recordings are corrected using their join point.
- **A finished YouTube live recording with no sound is flagged No audio** when the stream offered sound but the archive has no audio stream. The dashboard shows a muted-speaker mark and a badge. The TUI shows a `no audio` tag and an *Audio* line. The job log gets a warning that names the part of a split archive. The job still finishes. Reinitialize clears the flag, and Mux checks again.
- **Signatures are solved without the BotGuard sidecar.** The in-process solver is now a Go port of the solver the sidecar uses. With `bgutils.use_sidecar = false`, or with the sidecar down, signatures and `n` are still solved and formats are picked as usual. Moombox falls back to formats that need no player JavaScript only for a player neither solver can handle, and the job log then warns that *some formats may be missing*. PO tokens still need the sidecar.
- **A running trim can be stopped.** In the dashboard, the trim's row has a Stop button. In the TUI, press `S` in the trim dialog's progress step; `A T` brings that step back after Esc. Stopping removes the partial clip and sends no Trim Failed. Once the clip is being saved, a stop is refused.
- **Importing a Moombox archive zip brings back its extras:** thumbnail, description, chapters and each chat's raw file. Any file left out is named with the reason, as a warning in both UIs.
- **The yt-dlp plugin card flags an outdated plugin** with an Outdated badge and an Update button. The TUI's `E Y` shows it too.

## Improvements

- **Signature and n solves try harder before giving up.** If a solve fails on a player's main file, the sidecar retries it on the player's TV file, and the in-process solver is asked last, for signatures too. Each step is logged once per player as a warning. A player that cannot be solved or prepared is set aside for ten minutes, instead of being fetched or parsed again for every solve. An in-process compile is limited to 120 seconds.
- **An update keeps the previous binary until the new version has started properly once.** This covers a new version that is stopped, closed or reports a startup error in its first seconds, and a machine that shuts down during the restart. In those cases the next start counts as the first one again, and Moombox rolls back if the new version then crashes quickly. If Moombox cannot start the new version's process at all, it exits, keeps the previous binary at `.old`, and tries again on the next start, without a rollback. On Windows, when you update from 2.9.10 or earlier, a stop or close in the new version's first seconds is not yet covered, because the old launcher watches that start. A startup error is covered.
- **Archive imports are checked before anything is uploaded.** Both UIs refuse a file over the 500 MB limit as soon as you choose it. The server refuses an archive if the output volume lacks room for its unpacked size plus 256 MB, or if the import would reach `disk.disk_critical_percent`. The message names both sizes.
- **Twitch backlog VODs and swept clips wait out Twitch server errors**, long rate limits and a refused access token. The row goes back to Queued and is retried later, up to three times, instead of going straight to Error. A video you add by hand still ends in Error.
- **Turning Twitch clip archiving back on starts fresh.** It picks up the last week of clips, not everything posted while it was off.
- **A cancelled or failed YouTube job no longer costs a probe on every feed cycle.** "Video found" is logged only when a job is added.
- **A channel tab that lists only live or upcoming streams no longer counts as a failed scan.** A tab that really fails twice in a row is retried about an hour later instead of on every feed check. Asking for more (a wider archive window, the members-only tab) or a manual rescan scans at once.
- **Discord:**
  - A rate limit of up to 60 seconds is waited out instead of dropping the notification.
  - Authentication Required alerts are batched on edit-in-place targets too.
  - The log line for a failed notification names the event, the title and `target=#N`.
- **Error messages say what happened.**
  - A dashboard port that cannot be bound now says whether it is in use or refused. A refusal names `CAP_NET_BIND_SERVICE` or a `network.port` of 1024 and up.
  - "Another moombox instance is already running" appears only when one really is.
  - On Linux, browser login with no display is refused straight away.
- **A silent VM can no longer stall the BotGuard sidecar.** The snapshot, minter creation and mint each time out after 10 seconds. Every in-process JavaScript run has a call-depth limit, so a runaway recursion fails in milliseconds instead of growing past 300 MB.
- **More secrets are kept off the disk and out of the log:**
  - The cookie temp file is restricted before anything is written to it.
  - On Windows, the TLS key Moombox generates is restricted to its owner.
  - A failed config save leaves no copy of your settings behind.
  - A Twitch clip's signed URL is logged without its query values.
- **Dashboard:** batch actions name the first reason a job was refused. **TUI:** a batch Cancel runs in the background with "Cancelling N jobs...", and control characters in titles and channel names are drawn as spaces.
- **Refused cross-site requests are logged at most five a minute**, with the rest counted in one "suppressed N more" line.
- **`[POT] mint` log lines show the integrity token's length (`itBytes`)**, and each minted player token gets its own line. No token is printed.

## Bug Fixes

- **Live-edge YouTube HLS recordings have sound again.** YouTube's live playlist carries the sound as a separate track beside a picture-only stream, and Moombox recorded only the picture. It now records both and joins them in the archive. The job log's *selected HLS variant* line says whether the audio is *in the variant* or a *separate rendition*, and `audio_only` records that audio track. If a restart finds only one half staged, it sets that half aside and starts both together.
- **Signature and n solves work again on YouTube's current players**; the bundled solver is updated. A watch page that serves the tcl player variant no longer adds formats that cannot be unlocked.
- **A finalize no longer loses a recording.**
  - If writing the Finished status fails, it is retried. If it still fails, the job ends in Error with staging kept, pointing at Mux. Before, staging was deleted.
  - A mux, part recovery, set-aside copy or part merge cut short by a shutdown leaves the job Muxing, and it runs again at the next start.
  - A job deleted during its finalize no longer leaves its recording in staging.
- **A restarted YouTube live capture that picks a different quality starts a new part** instead of appending to the staged file and corrupting it.
- **A deleted job is not archived again.**
  - A deleted YouTube job's stream is no longer found again while it is upcoming or live.
  - Deleting a Twitch job you added no longer lets the monitors start a second job for its broadcast. The same holds after a Cancel.
  - A waiting `moombox add` Twitch job claims its channel's broadcast, instead of the monitor recording it a second time.
  - A reinitialized Twitch job is judged by the broadcast it now records.
- **Output directories:** quoted paths and a real `..` path step are refused wherever a directory is saved, instead of failing at mux. A `..` inside a folder name, such as "Wait.. what", is allowed.
- **Removing the dashboard password switches access to local-only only from External**, so it no longer locks out every client on LAN or Docker.
- **A stream whose title contains an age phrase is dated correctly**, so a title like "...from 3 years ago" no longer drops it out of the archive window.
- **A topic channel's backlog scan reads past the first page.**
- **The yt-dlp plugin over HTTPS no longer goes through a system proxy.**
- Deleting a job stops its running trim and sends no Trim Failed. Saving chapters over an imported chapter list that cannot be read is refused instead of losing the original.
- Dashboard:
  - A change to the active cookie platforms reaches every open tab.
  - An orphaned history entry links to the right site.
  - A picker change made while the player rebuilds is kept, and a second seek while a part loads keeps its target.
  - Chat overlay messages pause while the video buffers, and a message whose emotes have not loaded still reaches the left edge.
  - YouTube chat replays show emoji images again.
- TUI: the channel editors check the output directory again after the channel ID lookup, and the field of a refused import can be typed in again.
- A cookie browser path named like an archive import's file, or linking to one, is refused on every platform, with the reason.

## Internal

- A live test runner (`.github/scripts/live-tests.sh`) runs the network tests against a real session with one command and writes a redacted log. A cookie export saved under another name can no longer be committed.
- The in-process solver is checked against upstream's test vectors and against the sidecar on today's player. The old pattern extractor is gone.
- The trim, mux and cancel tests that hold FFmpeg open now run on Windows too.
- goja moved to a newer master that includes a fix for detached TypedArray buffers; regexp2 is at v2.13.2.
- Unused DASH timeline code was removed, and the operator docs were brought in line with current behaviour.
