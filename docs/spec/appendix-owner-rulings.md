# Appendix: Owner Rulings Cited in Code

## Scope

Code comments, tests and the other spec documents cite owner rulings by short ids such as `O-M` or `R3`. The ids on this page were defined in chain design specs that are no longer in the tree: once a chain was merged its design spec was removed, and git history is the archive. Each entry gives the ruling in one or two sentences, so a reader who meets the id in a comment can tell what was decided. Where another spec document describes the behaviour in full, the entry names it.

To read a removed design spec, ask git for it at the last release that held it:

```
git show d9bbbc83:docs/superpowers/specs/2026-09-17-sweep2-fix-chain-design.md
```

`d9bbbc83` is v2.9.8. All eight removed specs are at that commit under `docs/superpowers/specs/`, and their file names are given with each section below.

Several ids are reused between chains (`R1`, `R3`, `Q5`, `Q6`). A citation in code normally carries the date or the chain's name; when it does not, the subject tells which ruling is meant.

Ids of the form `WEB-6`, `CORE-2`, `MON-4`, `TOOL-18` or `T2-18` are not rulings. They name rows of the sweep reports, which were never tracked, and a comment that cites one states its reason itself. Rulings from later chains (`R-D2`, `R-I1`, `PR-M1`, `CI-4` and the like) are explained where the behaviour is documented, in the other spec documents and in CLAUDE.md.

Three more series look like the ids here and are not on this page. `Q1` to `Q13` cited in `internal/cookies` and in the cookie code of `cmd/moombox` are the cookie remediation's rulings of 2026-08-29, summarised in `docs/superpowers/plans/2026-08-29-cookie-remediation-field-test-plan.md`. `reports/<pkg>.md Qn` names a row of an audit report, and `Arc 10 R4` or `R5` names a row of that arc's ledger; neither is a ruling, and neither file was ever tracked.

## Improvement chain, 2026-09-04

`2026-09-04-improvement-chain-design.md`. The owner answered thirteen questions, Q1 to Q13. Four are cited:

- **Q4** — the Issues filter bucket is Error, Cancelled and COOKIES?; the Finished bucket is Finished only. Both UIs.
- **Q5** — the TUI shows a `COOKIES?` job as "Auth Required", as the Web UI does.
- **Q6** — logout is a status-bar icon beside the theme toggle, shown only when auth is on and the session is authenticated.
- **Q8** — the `pot_provider_url` setting was removed rather than wired to an external PO-token provider.

## Sweep fix chain, 2026-09-15

`2026-09-15-sweep-fix-chain-design.md`.

- **R1 (2026-09-15)** — the attestation-challenge plumbing that nothing used was deleted: the `challenge` parameters of the player API fetchers and the uncalled `GeneratePlayerPoToken`. The `challenge` of the sidecar's protocol, which it left in place, went with Node (SW-1).
- **R2 (2026-09-15)** — `-movflags faststart` stays on the mux.
- **R3 (2026-09-15)** — the TUI hides Delete (`A D`) for an active job; the chord carries the Web's delete statuses (Finished, Error, Cancelled, COOKIES?).

## Post-chain follow-ups, 2026-09-15

`2026-09-15-post-chain-followups-design.md`.

- **O1** — a Twitch IRC `RECONNECT` no longer ends chat capture: the session reconnects without spending the reconnect budget.
- **O2** — `chat_status` comes from the chat downloader's outcome, not from the message count; a stalled VOD chat reads `incomplete`, not finished.
- **O3** — two web origin fixes. **O3a**: on an external or public install the same-host origin rule compares against the configured public host or the certificate's names, not a header the caller controls. **O3b**: the WebSocket origin check reads `X-Forwarded-Host` only from a trusted proxy and matches the port as the CSRF check does. See security.md.
- **O4** — the HLS live loop finalizes cleanly on a confirmed "ended" from any of its three end-verdict sites.
- **O5** — `/` and `/index.html` serve the cache-busted index copy with `no-cache` and an ETag, as the SPA fallback does.

## Sweep 2 fix chain, 2026-09-17

`2026-09-17-sweep2-fix-chain-design.md`, § 0. The ids run O-A to O-AA; the ones cited in the tree:

- **O-A** — a VOD job waits for chat paging to finish before finalizing, after releasing its download slot; live jobs keep the two-minute cut. See architecture.md.
- **O-B** — on restart, a job found in Muxing muxes what is staged and never re-downloads. A non-empty staged media file is not truncated unless the caller asked to discard it.
- **O-C** — a Twitch broadcast is confirmed ended only on two stream-info samples about 5 s apart; an unknown verdict is re-checked once and otherwise ends in Error with staging kept.
- **O-D** — a cookie import claims the refresh slot; while a refresh pass runs it answers 409 "refresh in progress". There is still no lock over `cookies.txt`. See data-and-storage.md.
- **O-E** — `DownloadWorker.Stop` cancels in-flight background and final muxes; the restarted process re-muxes partial part files.
- **O-F** — a lifecycle slot is taken only when the job should download; the wait phase holds none. See architecture.md.
- **O-G** — the output file is synced immediately before each resume-position save.
- **O-H** — the 30 s quality monitor probes auth-walled streams with one TV-with-cookies call, and runs the full extraction cascade only when that returns nothing selectable. See architecture.md.
- **O-I** — waiting-room polls reuse the first ANDROID_VR result and skip the cookieless clients when TV says the stream is upcoming and playable. See platform-services.md.
- **O-J** — disabling a channel pauses its queued backlog: it resolves to 0 archive slots. See architecture.md.
- **O-K** — SUPERSEDED on 2026-11-19. It limited the lockdown of the cookie file's (and the config file's) parent folder to a dedicated directory. The ruling that replaced it: Moombox sets permissions on the files it writes and on a folder at the moment Moombox itself creates it; it never changes the permissions of a folder that already existed. See data-and-storage.md.
- **O-L** — the cookie import and finish handlers set `Content-Length` before writing their answer. See data-and-storage.md.
- **O-M** — Ctrl+C always quits the TUI: `handleKey` checks it ahead of every overlay.
- **O-N** — the TLS scheme-sniffing accept loop retries temporary accept errors with a capped backoff; a web server that dies late does not take the process down.
- **O-O** — progress ticks travel as the slim `job_progress` WebSocket frame, merged client-side; `job_update` carries everything else; the cadence is unchanged. See user-interfaces.md.
- **O-Q** — two timing constants became test seams (the browser launch-window kill budget, the engine's fast delays); production values are unchanged.
- **O-R** — probe-only WEB-family player calls skip the PLAYER PO token; download calls keep it. See platform-services.md.
- **O-S** — `twitch.tv/membership` is not requested in the IRC capability request. See platform-services.md.
- **O-V** — rejected: Esc on the FFmpeg-not-found overlay keeps quitting, because muxing needs FFmpeg.
- **O-W** — `O C` adds a `clip.exe` fallback on a local Windows console and words the OSC 52 result as "sent", not "copied". See user-interfaces.md.
- **O-X** — the task list pages with PgUp, PgDn, Home and End.
- **O-Y** — an explicit `-config` path is authoritative: no fall-through search. See data-and-storage.md.
- **O-Z** — the citation test in `internal/docs` covers SPEC.md and CLAUDE.md as well as the deep-dive documents.
- **O-AA** — an archive import whose chat metadata carries an invalid video id falls back to a generated `imp_` id, and each extracted path is checked against the output directory first.

## Post-sweep-2 follow-ups, 2026-09-24

`2026-09-24-post-sweep2-followups-design.md`, and `2026-09-24-followup-residuals-design.md` for the four residual items that followed (it defines no ids).

- **R1** — `max_video_resolution` compares the shorter frame dimension, so `2160` means 4K in either orientation. **R1 format**: the key stays an integer, `0` means unbounded, and the Settings picker only maps presets to numbers. See platform-services.md.
- **R2** — among renditions of the chosen size Twitch ranks AV1, then HEVC, then H.264 (later amended by D-Y2). See platform-services.md.
- **R3 (2026-09-24)** — caps whose values were chosen for arm's memory, the reorder budgets among them, apply their low defaults on arm64 only. See data-and-storage.md.
- **D-1** — both UIs list a job's set-aside recordings and kept chat sidecars and offer Recover, which muxes each aside into its own output beside the archive. See user-interfaces.md (`A S`, `POST /api/jobs/{id}/recover-asides`).
- **W R-3** — both folder-open paths quote the directory on Windows, so a path containing `=` opens. See user-interfaces.md.
- **C L17** — the schema-downgrade refusal names the rollback artifacts after the running binary.

## TUI 120 fps and chat cards, 2026-09-25

`2026-09-25-tui-120fps-and-chat-cards-design.md`.

- **F1** — the TUI renders at 120 fps, and the engine's progress gate is the setting `downloader.progress_interval_ms` (16 ms by default). See data-and-storage.md.
- **K1 to K4** — the player's sidebar chat draws YouTube Super Chats as two-part cards (K1), memberships as green cards (K2) and Twitch sub, gift, raid and cheer messages as notices with Twitch's cheer colours (K3). Sidebar only: the video overlay keeps plain scrolling text (K4). See user-interfaces.md.

## Discord webhooks, 2026-09-27

`2026-09-27-discord-webhooks-design.md`. `N1`, `N2a`, `N2b` and `N3` in comments are that chain's arcs (delivery core, producers, config and batching, lifecycle messages), not rulings. The owner's rulings:

- **Q1/Q2** — edit-in-place is opt-in per target, and message ids are stored per job per target so a restart keeps editing the same message.
- **Q3** — found and added events within 5 s per target are batched into one message of up to 10 embeds.
- **Q5 (2026-09-27)** — each target has `mention` and `mention_events`; the default events are `error`, `auth`, `disk_critical`, `update_failed`, `crash_recovered` and `sidecar_down`. That last one keeps its name and means since SW-3 that YouTube tokens, signatures or both keep failing.
- **Q6 (2026-09-27)** — with `network.public_url` set, a job embed's title links to the dashboard job.

See operations.md § Notifications (Discord Webhooks).

## YouTube session keep-alive, 2026-11-13

No design spec was ever in the tree for this one: the owner's rulings were the brief. Its ids are written `KA-1` to `KA-7` so they cannot be taken for the chat-card rulings `K1` to `K4` above. The goal the owner gave: keep the cookies alive without the operator doing anything after the first sign-in.

- **KA-1** — every youtube.com reply to a request that carried the session offers its `Set-Cookie` headers to one helper, `CookieJar.OfferYouTubeReply`. A tracked name with a value on a 2xx reply that was not read as signed out is kept, in the jar at once and in `cookies.txt` within a minute. A deletion is never applied; one that names an auth cookie is logged.
- **KA-2** — a browser pass's merge still lets the profile win by name, except for a name a reply renewed after the pass began; the rollback does not restore a value older than such a renewal.
- **KA-3** — a refresh pass runs at least once a day whether or not a job is active (the daily visit), beside the unchanged `refresh_interval` tick.
- **KA-4** — the recovery back-off resets only after 24 h with no signed-out page, six spaced signed-out pages in a row fire inside an escalated window, only an operator's gesture clears the escalation, a page-triggered pass does not log "succeeded", and each platform has a derived session health (`ok`, `flickering`, `relogin`; `cookies.SessionHealthOf`) shown in both UIs.
- **KA-5** — each browser pass logs a renewal census by cookie name, and the auto-cookie status carries the renewal facts as machine fields.
- **KA-6** — the segment downloader sends no session cookies to `googlevideo.com` hosts, with one retry with them after a 403.
- **KA-7 (2026-11-14)** — about the plain `SIDCC` cookie, which YouTube renews on every page reply and Moombox neither sent nor kept: "Do what yt-dlp does." Then: "We don't need to match yt-dlp cookies exactly if we need the extra cookies for login retention." yt-dlp has no list of cookie names, so a row `www.youtube.com` is sent is kept by `Load`, sent in the `Cookie` header, written by the browser export and renewed from a signed-in reply under any name (`wwwYouTubeRow`). yt-dlp is the floor: everything Moombox sent or kept before is still sent and kept.

See data-and-storage.md § Refresh Service, platform-services.md and user-interfaces.md.

Where the build departs from the wording of a ruling, on purpose:

- **KA-1, the Warn is throttled.** The ruling asks for one Warn for a cleared auth cookie. A dead session draws the same deletion on about a thousand requests a day, so the line is logged at most once an hour for one cookie, endpoint and client (`renewalWarnEvery`).
- **KA-1, one reply is not offered.** The guide POST of the verify path (`CheckYouTubeAuth`) judges a pass's merged cookies and must not also write the jar it is judging.
- **KA-1, unchanged re-sends are not renewals.** A reply that re-sends the value the jar holds, with an expiry less than a day later, is not kept or written (`renewalExpirySlack`). The ruling's flush is "when something changed".
- **KA-1, SIDCC was not kept; KA-7 keeps it.** Until KA-7 only names the jar tracked were kept, and the unprefixed `SIDCC` was not one of them.
- **KA-7, the path is `/`.** yt-dlp sends a cookie on a narrower path to that path only. The jar keeps one row per name and sends it to every youtube.com path, so the any-name rule takes rows on `/` alone, and a reply's `Set-Cookie` under such a name must state `Path=/`. This is narrower than yt-dlp in one case: a `Set-Cookie` with no `Path=` from a root-path request gets path `/` in yt-dlp's jar and is sent everywhere; Moombox does not keep it. A renewal is never written into a narrower-path row of the name.
- **KA-7, the name is a cookie token.** A name with a separator or a control character in it is not kept under the any-name rule: it is written into the `Cookie` header as it is.
- **KA-7, an expired row kept only for its scope is not sent.** `Load` keeps it, as it keeps every row; the header leaves it out, as it already leaves out an expired SOCS and as yt-dlp does. The rows kept by name are sent expired or not, as before.
- **KA-7, where Moombox still differs from yt-dlp, on purpose.** It sends a google.com auth row to youtube.com when the jar has no youtube.com row of that name, and an essential name from a YouTube host `www` is not under; it sends expired rows it keeps by name; it puts `SOCS=CAI` and the English `PREF` on HTML pages only; it never applies a deletion (KA-1); it keeps nothing from a reply read as signed out; when a google.com auth row outside the essential list and a youtube.com row share a name, it sends the google.com row, as it did before, where yt-dlp sends the youtube.com one. The table is in data-and-storage.md § Cookie Jar.
- **KA-7, a row kept only for its scope never displaces a row kept by name.** Not in the jar (`youTubeRowRank`) and not in the browser export, where it is written beside a Twitch or google.com row that has its name.
- **KA-7, a row a reply creates is written Secure when the `Set-Cookie` said so.** Before, only a `__Secure-` name was; plain `SIDCC` would have been written as sendable over http.
- **KA-7, an expired row a reply sets again is renewed.** A reply that re-sends the value the jar holds is not a renewal within a day (KA-1 above), except when the held row has expired and the reply gives it a live expiry (`changedRenewals`). Without that a short-lived cookie YouTube sets under a constant value stopped being sent after its first expiry.
- **KA-7, an unscoped `Set-Cookie` stays on `www.youtube.com`'s side.** Under a name kept only for its scope it is not written into a row of a YouTube host `www` is not under (`music.youtube.com`); that row keeps its value and the `.youtube.com` row is added. SOCS and the names kept by name are matched as before.
- **KA-7, on upgrade (for the release notes).** A `cookies.txt` an earlier cookie-file import wrote holds every row of the pasted file, including youtube.com rows the old `Load` never read and nothing has refreshed since, possibly from an older session than the file's auth rows. This build loads and sends each such unexpired row from its first request, until YouTube or the next browser pass replaces it. yt-dlp reading the same file sends the same rows.
- **KA-7, open for the owner: session cookies kept only for their scope are never removed.** The merge prunes only rows with a past expiry, the renewal store never applies a deletion (KA-1), and an expiry-0 row is kept and sent for ever. Before KA-7 that was bounded by the essential names; now any youtube.com session cookie a browser read or a reply ever brought stays in `cookies.txt` and in every `Cookie` header after the browser has dropped it. yt-dlp with a cookie file keeps such a row too, but it applies deletions. No such cookie is known today, and the header is never cut. A bound would be: in `mergeBrowserCookies`, drop an existing row that is kept only for its scope, session-scoped, and absent from an export that did read YouTube rows. It is not built, because it would send less than yt-dlp does from the same file.
- **KA-7 and KA-6.** The retry to a media host after a 403 sends the rows the jar keeps by name, which is what it sent before KA-7, and none of the rows kept only for their scope.
- **KA-4, the run is six and spaced.** The ruling first said three consecutive signed-out page verdicts; the run is six (`livenessDeadRun`), because a flicker at the 26% signed-out share of the October 2026 log would complete three by chance several times a day. The membership probe delivers one verdict a channel within seconds, so three channels would complete the run in one feed cycle; the run counts verdicts at least 5 minutes apart (`livenessRunSpacing`). It also counts from the last recovery a page verdict fired, fires once per stretch of signed-out pages, and stands down on the base window and for a recovery the API check decided. Both numbers were set by the orchestrating session on 2026-11-13 and reported to the owner.
- **KA-6, the retry does not prove its cause.** A media 403 that would have cleared on any second ask looks the same as one that needed the cookies. The cookies stay on for the rest of that download either way, and the Warn says what happened without naming a cause.

## Improvement sweep 3, 2026-11-25

No design spec was ever in the tree for this one: the owner's rulings were the brief. Its ids are written `R3-1` and on, so they cannot be taken for the `R3` of the earlier chains above. All seventeen are listed, cited in the tree or not.

- **R3-1** — a refused Finished write is retried a few times over a few seconds; still refused, the job ends in Error naming the archive and pointing at Mux, with staging kept and no Finished notification; a row that is gone ends as cancelled. See architecture.md § DownloadOrchestrator.
- **R3-2** — a tab item's age text is matched only as a whole string value, and an age that is not recognised reads as "now", so the item is probed rather than dated out. See platform-services.md § Channel Membership Tab.
- **R3-3** — a tab page whose items all carry live or upcoming markers is not a parser failure; repeated parser failures on the same tab back off to about one retry an hour, with the error state still shown. Since the review round of 2026-11-26, a config change that asks more of the channel ends that wait. See architecture.md § 13. Feed Monitor.
- **R3-4** — the continuation token is also read from its `commandExecutorCommand` wrapping; a continuation item that cannot be read logs a Warn and the scan finishes there. See architecture.md § 13. Feed Monitor.
- **R3-5** — `browser_path` is refused by file name on every platform: any ending an import can write. There is no folder rule. See security.md § Paths Moombox Executes.
- **R3-6** — a generated TLS key is restricted when it is created, and an existing key is restricted again at startup when the certificate is Moombox's own self-signed one. An operator's own key or certificate is never touched. See security.md § Private key permissions.
- **R3-7** — CSRF refusals are logged at Warn under one per-minute budget for the whole server; the ones past it are counted into a single "suppressed N more" line. See security.md § 6. CSRFMiddleware.
- **R3-8** — the documented systemd unit uses `KillMode=mixed`, and a mux that fails while the worker is already shutting down leaves the row Muxing for the next start's re-mux, by one predicate on every mux failure path. See architecture.md § Panic Recovery Patterns.
- **R3-9** — AMENDED on 2026-12-28 by SW-2: goja compiles nothing any more, and the 10 minutes now count for each way to solve a player. The ruling was: a goja player compile is given 120 s, and a player whose compile ran out of it is refused for 10 minutes. See platform-services.md § The Four Ways to an Answer.
- **R3-10** — an update that was applied and never booted, whose first boot dies quickly, is rolled back automatically, only when the breadcrumb names this binary's version, and with `.old` itself as the artifact. See operations.md § Automatic Rollback.
- **R3-11** — the yt-dlp plugin's HTTPS flavour bypasses proxies, and a generated plugin carries a version marker, so both UIs show an older installed file as outdated. See user-interfaces.md § `GET /api/ytdlp-plugin/status`.
- **R3-12** — deleting a job stops its running trim without a Trim Failed notification, and both UIs have a Stop control for a running trim. See architecture.md § 11. Trim Service.
- **R3-13** — a port that cannot be bound for lack of permission got its own wording, naming the capability and `network.port` 1024 or above; nothing else changed, and there is no fallback to an unprivileged port of Moombox's choosing. See security.md § Port.
- **R3-14** — `fonts.gstatic.com` went back into the CSP's `img-src`, after it was confirmed in a real archived YouTube chat file (standard emoji are stored as images on that host). See security.md § Directive Rationale.
- **R3-15** — a batch Cancel (`A X` over a selection) runs off the TUI update loop under the shared job-verb busy state, and while it runs a new Resume, Reinitialize or Cancel is refused with a line saying Cancel is still running. A single-job Cancel stays synchronous, and the `A R` staging probe stays where it is. See user-interfaces.md § The Chord System.
- **R3-16** — `local-gate.sh --full` fails its frontend gate when `web/tests` has no jsdom, since the DOM suites would otherwise skip and pass. No spec page covers it; CLAUDE.md, under Local verification, does.
- **R3-17** — CI downloads the pinned real player and runs the tests that need it; a failed download is a warning and a skip, never a red run, and the local gate prints SKIP when the fixture is missing. See operations.md § Test Workflow.

## Improvement sweep 4, 2026-11-25

As for sweep 3, the owner's rulings were the brief and no design spec was in the tree. All fourteen are listed.

- **R4-1** — a restarted YouTube live capture that chose another rendition than its staged part splits into a new part, as a mid-run quality change does; it never appends and never stops the job. The chosen itag is saved so a missing sidecar is covered too. See architecture.md § DownloadOrchestrator.
- **R4-2** — removing the dashboard password resets network access to Localhost Only from External or Public only, as the TUI does; LAN is left alone. See security.md § The three interactive blocks.
- **R4-3** — deleting a YouTube job whose stream is upcoming or live stops its re-detection: the history row the Delete leaves blocks it until the entry is removed in the Orphaned tab. History rows written by skip and give-up paths, which never had a job, still do not block. See data-and-storage.md § Auxiliary Data Operations.
- **R4-4** — any existing YouTube row other than Finished counts as handled for upcoming and live re-detection: no probe and no Info lines. Finished stays eligible for the incomplete-tail resume, and "Video found" is logged at Info only when the job was actually added. See architecture.md § 13. Feed Monitor.
- **R4-5** — a Twitch GQL 5xx or a 429 with a long Retry-After on a swept clip or a Twitch backlog VOD takes the backlog requeue (5, 10, 20 minutes; 3 retries), as a YouTube backlog VOD does. See architecture.md § Backlog Scheduler.
- **R4-6** — turning clip archiving back on, after an opt-out, a disable or a removal, is a fresh opt-in: the sweep looks back one week, as a restart does. See platform-services.md § Twitch Clips.
- **R4-7** — on Linux a browser login is refused up front when `DISPLAY` and `WAYLAND_DISPLAY` are both empty, in both UIs, and a browser that exits before CDP opens says so instead of timing out after 15 s. Nothing is decided from Firefox's exit code. See data-and-storage.md § Chromium (opt-in fallback).
- **R4-8** — a failed notification delivery logs the event, the title and the target as its 1-based position in `[[notifications]]` (`target=#2` in the log line), never the URL or the token. See operations.md § Dispatch Behavior.
- **R4-9** — a Discord 429 whose Retry-After is 60 s or less is waited out; a longer, missing or malformed one still drops the message. The 30 s cap of the bucket wait and of the give-up arming is unchanged. See operations.md § Dispatch Behavior.
- **R4-10** — per-job Authentication Required alerts are batched (a 5 s window, one ping) on edit-in-place targets too; job lifecycle messages keep editing in place. See operations.md § Delivery Modes.
- **R4-11** — the archive import answers 507 when the output volume lacks room or the import would cross `disk_critical`, through the helper the re-mux room check uses; a volume that cannot be read passes. See user-interfaces.md § `POST /api/import`.
- **R4-12** — importing a Moombox archive zip restores its same-stem sidecars (thumbnail, description, raw chat, chapter list) beside the archive and uses them on the row. See user-interfaces.md § `POST /api/import`.
- **R4-13** — the unused DASH timeline fields, `CalculateSegmentRange` and their tests were deleted. No page describes it: the code is gone.
- **R4-14** — a YouTube VOD or OTF download (no parts) that restarts with another rendition sets the old partial file aside as `<file>.restart-<ts>`, muxes it beside the archive, and downloads again from segment 0. See architecture.md § DownloadOrchestrator.

## Review fix round, 2026-11-26

The review of sweeps 3 and 4 ended in seventeen more rulings, again with no design spec in the tree, the PO token research that followed it added an eighteenth (RV-18, 2026-11-27), the latency research a nineteenth (RV-19, 2026-11-27), and the owner's two questions about its backfill a twentieth (RV-20, 2026-11-27).

- **RV-1** — a part mux, a set-aside mux or a same-format merge cut short by the shutdown leaves the row Muxing, so the next start finishes it: only when one of them actually failed and the worker is stopping. A finalize that completed inside the stop wait still finishes. A single-file job's set-aside copy is covered too (RV-7). See architecture.md § Panic Recovery Patterns.
- **RV-2** — on a startup-armed boot (an update applied and never booted), a failure to start the child is not a failed boot: the launcher reports the error and exits, keeps `.old`, and writes no rollback and no skip mark, so the next start tries the new release again. A child that ran and died quickly still rolls back (R3-10). See operations.md § Automatic Rollback.
- **RV-3** — a Twitch VOD or live broadcast added by a single URL gets its processing-history row at the add, as a pasted clip does, so its Delete leaves an Orphaned entry that holds it back from the backlog and the live monitor until the entry is removed. A channel add whose broadcast the add did not learn (offline or unreachable at the add, and every `moombox add <channel>`) writes no row at the add: its job ID is a key no monitor reads. A row whose key is the broadcast live at the add keeps that key when, re-initialised, it records a later one. RV-6 covers both at the Delete. See platform-services.md § Twitch Clips.
- **RV-4** — this page carries one entry for every sweep-3 and sweep-4 ruling and for RV-1 to RV-20, each naming the page that explains it.
- **RV-5** — the trim stop and delete-mid-trim tests run on Windows too: their stand-in FFmpeg is the test binary run again (`internal/ffmpegtest`), the same on every platform. See appendix-metrics.md § Package Scale.
- **RV-6** — the gap RV-3 left is closed at the Delete. A manually added Twitch job keeps the stream ID of the broadcast it records on its row (`jobs.twitch_stream_id`, schema v29, refreshed when a re-initialised row records a later one), and the operator's Delete writes the history row `tw_<stream id>` in the same transaction, so the Orphaned entry holds that broadcast back from the live monitor until it is removed. It covers the add of an offline or unreachable channel, every `moombox add <channel>` and a re-initialised broadcast add. No history row is written while the job exists, a job that never recorded a broadcast leaves nothing, and a row whose capture last started before v29 behaves as before. See platform-services.md § Twitch Clips.
- **RV-7** — RV-1 covers a single-file job too: a set-aside recording's copy that failed while the worker is stopping leaves the row Muxing with nothing written, and the next start runs the copy and the mux again. See architecture.md § Panic Recovery Patterns.
- **RV-8** — the Twitch live monitor stands aside for a broadcast that a manually added job names (`jobs.twitch_stream_id`) while that row is active or Cancelled; a Finished or Errored row holds nothing, so the monitor may still record the rest of the broadcast with a job of its own. It closes the seconds between the Cancel a Delete starts with and the history row it leaves (RV-6), and a plain Cancel no longer lets the monitor record the broadcast again. See architecture.md § 15. Twitch Monitor.
- **RV-9** — a backed-off channel whose new request no longer includes any tab that failed (membership turned off or no longer eligible, with membership the only failing tab) stops waiting: it is scanned on the next sweep. A request that still includes the failing tab waits out the hour as before (R3-3). See architecture.md § 13. Feed Monitor.
- **RV-10** — on Windows, a start that follows an update's first boot which never reached its started milestone (it exited 3, or was stopped or quit before it) is treated like an update applied and never booted (R3-10): the launcher leaves the `~` image on its way out, the next start renames it back to `.old`, and the automatic rollback stays armed until the new release has started properly once. RV-2 still applies on that boot. Linux already kept `.old`. See operations.md § Automatic Rollback.
- **RV-11** — AMENDED on 2026-12-28 by SW-2: main before tv stays, and what comes last is no longer goja but ejs itself, behind the Go port. The ruling was: Moombox stays on the main player variant; upstream's move to `tv` (yt-dlp `fa9a87158`) is not followed. The solve order for a signature and for an n is the sidecar on the main body, then the sidecar on the tv body of the same player, then goja last ("Goja from every attempt never works, so it should always be a last line of defense"). The tv body is fetched outside the shared player cache, whose key is the player id alone, so an upgrade never serves a cached main body as tv. With it: one Warn per player when a solve leaves main for tv and one when it falls to goja, a failed player evicted and refetched once per ten minutes instead of once per solve, the `tcl` media drop logged at Info, and a `tcl` page also known by its player path. See platform-services.md § The Four Ways to an Answer.
- **RV-12** — AMENDED on 2026-12-28 by SW-2: the port works in the script worker, what it prepares runs on QuickJS instead of goja, it is asked first instead of last, and a newer ejs can ship before the port follows (upstream-ports.md § An ejs ahead of the port). The ruling was: the goja fallback's regex extractor is replaced by a Go port of the vendored ejs solver (`internal/cipher/extractor.go`, pinned by `ejsPortVersion` to the VERSION file in `bgutil-sidecar/vendor/ejs/`), run on goja; a signature, alone or in a batch, falls through to goja last, after the sidecar on the main and the tv body, the learned sig spec and the sidecar's readiness grace, and the composite solver is the one place that decides that order. Standing cost accepted: every ejs bump needs the port updated, gated by upstream's test vectors (`TestEjsPortVectors`). See platform-services.md § Preparing a Player and § The Four Ways to an Answer.
- **RV-13** — AMENDED on 2026-12-28 by SW-2: goja runs scripts in tests only, and the program keeps no more of it than its parser, for the port of ejs. The ruling was: goja moves to upstream master (`5e92a7e2`) and regexp2 to v2.13.2, in a commit of its own with the cipher parity tests run before and after; and every goja runtime gets a call-stack limit, one constant (`MaxCallStackSize`, 10,000) set by the one constructor every runtime comes from (`NewPlainRuntime`, `internal/goja`). JavaScript `try/catch` does not see the abort. See platform-services.md § Preparing a Player.
- **RV-14** — SETTLED on 2026-12-28 by SW-2: the goja BotGuard path is deleted. The ruling was: the goja BotGuard path is neither built out nor removed until the owner has run an acceptance test: does YouTube accept a goja-minted token on a premiere or on a signed-in web-family VOD. Meanwhile the docs stop saying that a timing check rejects goja: the 2026-11 research found the cause in the DOM stand-in, which has no `iframe.contentWindow` and answers most of the DOM probes a challenge draws at random wrongly, so BotGuard's program aborts and no integrity token is issued. See platform-services.md § BotGuard / PO Token.
- **RV-15** — the live tests run with the owner's session and no special settings: one command (`bash .github/scripts/live-tests.sh`) sets every `MOOMBOX_LIVE_*` switch and runs them, and Claude runs it. The cookie source (the real install's `cookies.txt`, read-only) is opened only by the test programs, from a private temp copy deleted afterwards; no agent opens, prints, greps or copies it, nothing is written back to the install, renewals a test receives are dropped, and every other file of the install stays off limits. See operations.md § Test Workflow.
- **RV-16** — AMENDED on 2026-12-28 by SW-2: nobody solves outside the script worker any more, so a player counts as unsolvable while no worker can be started, but not because none runs at the moment. The ruling was: "If it works, then we shouldn't treat them as unsolvable": a sidecar outage alone no longer makes the player's JS challenges unsolvable, since goja's port of ejs (RV-12) answers signatures and n. Extraction ranks for a download without player JS (visionos first, the "some formats may be missing" Warn) only when no solver can answer the player it runs on: the sidecar disabled or down AND goja refusing that player — a body it could not prepare, a compile that ran out of time, or an n it answered with no answer, within ten minutes — or no player URL to solve with (`cipher` `ChallengesSolvable`, asked after `resolvePlayerURL`). Goja stays the last solver asked (RV-11); no PO token is minted without the sidecar either way. See platform-services.md § JS-less Ranking and § Can the Challenges Be Solved?
- **RV-17** — the Twitch live monitor stands aside for a channel that any waiting manually added job is watching, as it did for a `tw_manual_` row alone: a `moombox add <login>` row (the bare login) and a broadcast add re-initialised to wait for the next broadcast claim it too (`ManualTwitchJobs`, read by `manualJobClaims`), so the broadcast is archived once, by the manual job; a manually added VOD or clip claims nothing. See architecture.md § 15. Twitch Monitor.
- **RV-18** — the lines stay. There are two routes to an integrity token now, each with a length of its own, so "longer than usual" holds only among tokens of one route. The decision that the last sentence waits for is SW-2 (2026-12-28), and the goja path is deleted. The ruling was: every `[POT]` line that reports a minted PO token carries `itBytes`, the byte length of the integrity token it was minted from, beside `tokenLength`: the worker's GVS mint lines, the refreshes' re-mints, and a `[POT] mint` line the provider logs for every token it mints (player and GVS, sidecar and goja, cache-bypassing re-mints included). It is read from the token's own field-6 framing and the binding it was minted under, never by assuming a video-ID binding, and only lengths are logged. Field data only: a longer-than-usual value was correlated with refused tokens in the 2026-11-26/27 research, and nothing re-mints or selects on it, or acts on the HLS offer. The goja BotGuard path is kept as it is, documented as non-functional (honoured 0 of about 60 in the research), pending a decision. See platform-services.md § Mint provenance logging.
- **RV-19** — chat lines up with a late-joined YouTube capture, and a suggested chat offset comes from the broadcast's latency mode. Alignment: each live YouTube archive stores the wall clock of its file's 0:00 (`media_start_time`, the first segment's Ingestion-Walltime or PROGRAM-DATE-TIME), and the player places chat by it; an older late-joined row adds its join offset instead. The suggestion: "Apply it by default": a YouTube recording with a known latency mode (`latency_mode`, read from `videoDetails.latencyClass`) and no operator offset plays with it, the box shows it as suggested and always holds the whole offset, an operator's value (0 included, `chat_offset_set`) always wins and is never changed, and clearing it returns to the suggestion. Built-in values, one per mode: Normal 20, Low 7, Ultra low 4 s on an anchored row, 15, 2, 0 s on one placed by the start time; typical, not measured; Twitch none (`jobstate.SuggestedChatOffset`). Both job details show the mode and the suggestion. Older recordings are backfilled in the background, one request a minute, holding for an outage, a rate limit and a starting capture, a private or deleted video stored as unstated (architecture.md § Latency-Mode Backfill). See user-interfaces.md § Web UI Architecture and data-and-storage.md § latency_mode and § media_start_time.
- **RV-20** — "Add the off switch for the latency backfill": `monitors.latency_backfill`, default on, beside `monitors.membership_discovery` and shaped like it, hot-reloaded. Off stops only the background walk, before its next request, and keeps its saved rate-limit hold; a new capture still stores its mode and the player still suggests. "How do I know if it ran?": "Log lines plus a status line": an Info line each time the walk enters a state (started with how many are left, each pause with its reason, resumed, caught up with what it filled, switched off or on), never while the state lasts, and one derived status line beside the switch in Settings in both UIs ("212 of 540 recordings done", "paused: YouTube rate limit until 14:05", "caught up (540 recordings)", "off"), one Go function mirrored in JS over a parity fixture. See architecture.md § Latency-Mode Backfill and user-interfaces.md § Module/Overlay Feature Mapping.

## The script worker, 2026-12-28

`2026-12-28-go-script-worker-design.md`, which is newer than v2.9.8: `git show fb2cb3dc:docs/superpowers/specs/2026-12-28-go-script-worker-design.md` reads it. The final review came after that and added four things that only platform-services.md has: Moombox checks tokens and signatures after a start only where something is recorded from YouTube, it waits longer from one useless homepage to the next, a worker that the system does not end is an outage, and on Linux the worker goes first when memory runs out. YouTube hands out two scripts that have to be run, BotGuard for PO tokens and its video player for signatures and `n`. A Node process ran them all the time; the script worker, a hidden extra copy of Moombox, runs them only while there is something to run. The owner decided four things. The design has them as 1 to 4 under "Decided by the owner", and their ids were given here.

- **SW-1** — one release: Node goes completely, no release carries both, and there is no switch back. Not chosen: two releases with Node as a hidden way back in the first, and Node staying the default for one more release.
- **SW-2** — yt-dlp's own ejs, unchanged and on the same engine, is the slow safety net behind the Go port of it. When YouTube breaks the port and yt-dlp has repaired ejs, a release with their file repairs Moombox. goja's solver and its token code are deleted: that solver ran the same port, so both would have failed together. Not chosen: goja as the last resort, and no safety net. See platform-services.md § Preparing a Player, and upstream-ports.md § An ejs ahead of the port.
- **SW-3** — a warning names what suffers: tokens, signatures or both. It comes after three failures in a row, Moombox checks again by itself every few minutes, and the event names `sidecar_down` and `sidecar_restored` stay valid, so that nobody's notification settings break. Not chosen: one general warning, and none at all. See operations.md § Notifications (Discord Webhooks) and user-interfaces.md.
- **SW-4** — `bgutils.use_sidecar`, `memory.sidecar_soft_limit_mb` and `memory.sidecar_hard_limit_mb` are removed, with nothing in their place. A file that still has them loads. Not chosen: an on/off switch under a clearer name. See data-and-storage.md § File Search Order (Retired keys).

The terminal's narrow label for a failure of both is `HLP`. The owner had approved `YT`, but a red `YT` already means that YouTube's cookies were rejected.

Four decisions of earlier chains that have no entry of their own on this page:

- **R2-O1** ended with Node (SW-1): the weekly scan failed when Node had a newer security release than the one in the program. No vulnerability service covers the new engine, so each upstream review looks at it by hand (upstream-ports.md § The script engine's open flaws).
- **PR-R3 and R-F1** hold on, for the script worker. While none can be started, a signature or a token waits up to 60 s, counted from the beginning of the outage, and after that only for a start that is under way. A caller that has less than 60 s left gets its error at once (`MayWait`, `internal/jshost/errors.go`).
- **D21** has nothing left to do: the page's globals were saved and restored around every ejs call, because both shared one Node. Every page and every player has an engine of its own now.
