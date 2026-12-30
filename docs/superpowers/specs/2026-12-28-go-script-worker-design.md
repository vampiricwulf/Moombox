# The Go script worker, replacing the Node sidecar — design

Status: approved by the owner on 2026-12-29 ("Approve the design"). Written 2026-12-28. The owner chose the Go replacement, asked for a prototype first ("Research it more, build a mockup, learn as much as you can before making the full replacement"), and then said "Start the design". The calls marked **(call)** are Claude's, made without a question to the owner.

## Intent

Moombox needs JavaScript for two YouTube jobs: making PO tokens (Google's BotGuard check, run in a jsdom page) and solving signatures and `n` values (yt-dlp's ejs solver). Today a Node process does both. It runs all the time, holds 60 to 330 MB, and makes up almost half of the program file.

The owner wants the same results on demand and with less memory. The replacement is written in Go: Moombox starts a second copy of itself in a hidden mode when a script has to run, and that copy exits when it is idle. Node goes completely.

Success: every download that works today still works, on Windows x64, Linux x64 and Linux arm64, and no helper runs between jobs, apart from a short check after a start and while something is broken.

## Decided by the owner (2026-12-28)

1. **One release, Node gone.** No release carries both, and there is no switch back. Not chosen: two releases with Node as a hidden way back in the first (Claude's recommendation), and Node staying the default for one release.
2. **yt-dlp's own solver, unchanged, is the safety net** behind the Go port, on the same engine. When YouTube breaks the port and yt-dlp fixes ejs, a release with just their new file repairs Moombox (see "When ejs moves ahead of the port"). Today's goja solver goes: it runs the same port, so both would fail together. The goja token code goes too, which settles RV-14. Not chosen: keeping goja as the last resort, and having none.
3. **A warning names what is affected** (tokens, signatures, or both), after three failures in a row. Moombox checks again by itself every few minutes, and the webhook event names stay valid. Not chosen: one general warning, and none at all.
4. **`use_sidecar`, `sidecar_soft_limit_mb` and `sidecar_hard_limit_mb` are removed**, with nothing in their place. Not chosen: keeping an on/off switch under a clearer name.

## Measured (prototype, 2026-12-28)

Full numbers: `reports/Go worker prototype.md` and `.superpowers/sdd/2026-12-28-token-runtime/notes/` (both local). Prototype code: local branch `research/token-runtime`.

| Same session on Windows | Node sidecar | Go worker |
|---|---|---|
| Idle, Moombox plus helper | 78 MB | 21–31 MB |
| Highest peak | 396 MB | 101 MB |
| Token from a cold start | 1.3 s | 0.7 s with held homepage data, 1.0 s without |
| Known / new player from a cold start | 0.66 / 1.1 s | 0.06 / 0.65 s |
| `Moombox.exe` | 83.7 MB | 48.1 MB |

- 47 of 47 tokens accepted on media past 45 s, on all three platforms (ARM emulated). 256 of 256 solver answers right on 59 real players.
- **The User-Agent on Google's `GenerateIT` call is part of the verdict.** A neutral one spoiled 0 of 26 challenges, Chrome's 14 of 26. Moombox's existing Go code sends Chrome's.
- **Homepage data can be reused.** Tokens from data six to eight hours old were accepted. Another project got a captcha after five homepage loads in ten seconds.
- **The `att/get` fallback is useless.** The one token made from it was refused on 8 of 8 tries.
- **Both token routes work:** `GenerateIT`, and `att/log`, which YouTube's own page uses since December.
- **Builds repeat exactly.** The page script comes out byte-identical when built on Windows and on Linux, and compiled scripts are byte-identical on Windows, Linux x64 and arm64. The engine does not check compiled code before running it.
- The unchanged ejs solver needs 10–11 s for a new player and fits a 192 MB engine limit. A profile shows no single waste to remove.

## Goals

- Tokens and signatures as reliable as today, on all three platforms, signed out, signed in, and Premium.
- No helper process between jobs.
- On the owner's PC, in the prototype's reference session: idle at most 35 MB, peak at most 130 MB, a cold token within 1.5 s, a known player within 0.15 s, the Windows program at most 52 MB.
- `go build` needs no Node, no downloaded files and no stand-ins.

## Non-goals

- SABR, or any other new download method.
- New settings.
- Making the page look like Chrome. An odd but consistent identity was accepted; a half-true disguise costs tokens in other projects.
- A smaller Docker base image, although Node was the reason for the current one.

## Anti-goals

- An idle worker is never reported, logged or treated as a fault.
- Script from the network never runs inside the main program, and never in a process that has network or file access of its own.
- No change to exit codes, to the update's file swap, or to the launcher.
- Nothing keeps the worker alive or wakes it for housekeeping: no memory polling, no cache clearing. Besides real work, only the checks under "When something is really broken" start it.

## Approaches

How it is built. The choices about rollout, safety net, warnings and settings are above.

1. **A worker that only runs scripts (chosen, call).** Moombox does all network requests, keeps the files and decides; the worker gets scripts in and gives results back.
2. **A self-contained worker, as the prototype and the sidecar are.** Least change, since the protocol could stay. But it needs its own proxy and network code, forgets the homepage data at every exit or writes it to disk (it holds a visitor ID), and Google's script would sit in a process that can reach the network.
3. **The engine inside the main program.** No process to manage. But the engine is C memory handling translated to Go: a fault in it would end every recording, one long native call could not be stopped, and its memory would not reliably come back.

## Design

```
Moombox                                         Worker: the same program, hidden mode
  tokens    homepage, interpreter, GenerateIT     jsdom page, BotGuard, token
  players   download, STS, compiled files         prepare, compile, solve
  warnings, retries, limits                       no network, no files, no settings
        └──────────── stdin / stdout ────────────┘
      started by the first request, gone 30 s after the last answer
```

### The worker process

- **Entry.** The first statement of `main()` checks for `-js-worker <protocol>`, before flags, launcher, lock, config, database or crash capture. The argument looks like a flag on purpose: releases 2.6.0 to 2.8.10 ignore an unknown word and would start a second daemon on the same database; every release refuses an unknown flag.
- **Start.** By the first request. On Linux from `/proc/self/exe`, so a swapped file does not matter; on Windows from the program's path, tried once more after 250 ms if the file is missing (a self-update's swap leaves such a gap). Its environment is Moombox's without `_MOOMBOX_*` and `MOOMBOX_PPROF`. On Windows it gets no console window and its own process group.
- **Handshake.** Its first line states protocol and version. A worker of another release refuses to work and exits. Moombox reads that as "an update is waiting for its restart": the request holds until the restart ends it or its caller's deadline passes, so its job keeps its status and resumes afterwards. It is never a fault.
- **End.** 30 s after its last answer **(call: one fixed time; a new start costs 0.7 s at most, and the homepage data is kept)**. It also ends when its stdin closes, and with Moombox, however Moombox ends: `internal/childproc` ties it, with start and wait on one goroutine as that package asks. No worker is started once shutdown has begun.
- **At most one worker.** Inside it, tokens and solving may run side by side, each in its own engine. Pages are built one at a time, and so are players; the unchanged ejs has a place of its own beside them.
- **A death.** Opening a page and preparing a player are tried once more on a new worker, if the caller's time allows. The other requests need the page or the player that went with the worker, so their callers begin again. The first death is followed by a new start at once. While workers keep dying without having answered anything, starts wait 0.5 s, then twice as long each time, up to 30 s.
- **Waiting.** An ordinary start is always waited for. When no worker can be started, today's two rules stay as they are (PR-R3, R-F1): a caller with less than 60 s left gets the error at once, so the renewal of a refused link keeps its time for the new address; any other caller waits, up to 60 s counted once from the start of the outage, not for each request. After those 60 s it still waits for a start that is under way (30 s at most), because only a start shows whether the trouble is over.
- **Limits.** 128 MB for each engine, 512 MB for the one that runs the unchanged ejs (a player twice today's size does not fit into 256). The frames of a script's calls, which the engine itself does not count, count against its limit too. Behind that the worker watches itself: it ends when Go has taken more than 512 MB, or the whole process more than 1 GB. Time limits **(call)**: opening a page 15 s, each BotGuard step 10 s, a token 10 s, preparing with the port 60 s, with the unchanged ejs 5 min, loading or solving 20 s. Moombox kills a worker that has not answered 5 s after a limit, because one long native call cannot be stopped from inside.
- **Output.** stdout carries only the protocol. Moombox logs the worker's stderr at Debug, and at Warn when the worker died, with the reason.

### Protocol

One line of JSON per message, followed by the raw bytes of its attachments, whose lengths the line gives. Lines are limited to 1 MB and attachments to 32 MB; either side ends the connection beyond that. Requests carry a number and may be answered out of order.

| Request | In | Out |
|---|---|---|
| open page | | a page number, once `document.readyState` is `complete` |
| run BotGuard | page, `ytcfg`, program, global name, optional binding; attached: interpreter | attached: BotGuard's answer |
| make token | page, integrity token, content binding | token |
| close page | page | |
| prepare player | player, `port` or `ejs`; attached: raw player | attached: compiled player |
| load player | player; attached: compiled player | |
| solve | player, signatures, `n` values | answers, or "not loaded" |

A page or player number is only good for the worker that gave it out.

### Tokens

`bgutils.PotProvider` keeps its job: finished tokens for 6 h, joining of equal requests, the `[POT] mint` log line with the token's size (RV-18; nothing acts on it), and the yt-dlp plugin's routes, unchanged. Behind it, a new token maker replaces both the sidecar and the goja path:

1. Open a page and, at the same time, get the homepage data.
2. Run BotGuard, exchange its answer for an integrity token, make the token.
3. Keep page and integrity token for further bindings, until the worker exits, the integrity token's lifetime ends, a refused link clears it, or a token call fails.

**Homepage data** is the anonymous homepage's `ytcfg`, BotGuard program, interpreter script, page challenge and player address, held in memory only and never logged **(call)**. It is used for 2 h. After a refused link it is loaded again at the next mint, but never more than once a minute. If a load fails, the last data is used whatever its age, for `att/log` only while it is less than 2 h old: the page challenge that this route needs may expire after about two hours. When YouTube answers the homepage with a captcha or a rate limit, it is not asked again for 10 min. `att/get` is dropped.

**Identity.** Homepage, interpreter, `GenerateIT` and `att/log` are all requested with bgutils-js's neutral User-Agent and through Moombox's proxy. Only the homepage request carries cookies, the two the sidecar sends today (language and consent). A test checks that these requests carry the neutral name and not the web client's.

**Interpreter rule.** The check that decides which script may be fetched and run is ported whole: eight exact hosts, a static `.js` path, no redirects, a rebuilt challenge. Inline script was accepted only from `att/get`, so that exception goes. There is one copy of the host list, in a package that both `internal/youtube` and the token maker can import.

**Routes (call).** `GenerateIT` first. The other route takes over when the current one answers with an error or without a token, and when a link that is at least 30 s old is refused within 5 min after it got its token, if that token came by the current route; it then stays until it is refused itself. A report names the refused token, so a refusal of one from before the change does not count. So Moombox keeps working if YouTube closes either route. Each route needs its own BotGuard run, because `att/log` binds the answer to the page's challenge.

### Signatures and `n`

For one player, in this order. The first answer that passes today's checks wins (`checkNResult`: not empty, not ending with its own challenge).

| | Signature | `n` |
|---|---|---|
| 1 | Go port on the main body | the same |
| 2 | Go port on the tv body | the same |
| 3 | learned signature pattern (no script) | |
| 4 | unchanged ejs on the main body, then the tv body | the same |

- **When a solver has failed.** A time limit, or a worker that dies twice on the same player, counts as that solver failing on that player, and the next one is asked. Only when the last one has failed does the download get today's "unsolved" errors with today's consequences: a live capture may change its path for good, a video falls back to formats that need no script. A request that is only waiting never gets them.
- **Files.** The raw player, from which Moombox still reads the signature timestamp, moves from the system's temporary folder to `Moombox/players/player_cache` in the user's cache folder: the worker runs it, and on Linux the temporary folder belongs to all users. The compiled player goes to `Moombox/players` in the user's cache folder, created for the owner only, because the engine trusts compiled code and the temp folder can be shared with other users. Its header names the format, the engine version, who prepared it (port or ejs, with version), and the SHA-256 of the raw player and of the code. A file that does not match is deleted and made again. The header also keeps the player's address and `Last-Modified`. A compiled player is used without asking YouTube; once a day while it is in use, and after a refused link, Moombox asks whether the script at its address has changed, and makes it again if so. Files unused for 7 days are removed. Without a user cache folder nothing is kept on disk.
- **A preparation is not cancelled with its caller.** It runs to its end and its result is kept, so a caller with little time finds it ready on its next try.
- **What stays as it is:** one re-download per player in 10 min when a player seems broken, the memory of players whose main body cannot be solved, a 10 min refusal after a failed preparation (now kept for each solver), and learning signature patterns from verified answers.
- **When ejs moves ahead of the port.** Today a test fails unless the port mirrors the vendored ejs exactly, which would block the quick repair. The test stays, with one way past it: a short note in the repository that names the newer ejs version the port does not follow yet, and why. A repair release is then yt-dlp's new file, a rebuilt bundle and that note. Until the port has caught up, its answer tests run against the version it mirrors, and ejs answers for the players it cannot solve.
- **Solvable or not (RV-16).** An idle worker counts as able to solve. The answer is no only while the worker cannot be started, or while both solvers refuse this player.
- **Unavailable.** `ErrSidecarUnavailable` (to be renamed) keeps its meaning and its consequences. It is returned only when no worker could be started within the waiting rule above.

### After a refused link (403)

A **refused link** is a 403 for which Moombox renews a link, in live captures, manifest and HLS downloads and whole-file videos alike. The routine renewal of a healthy link is not one, and neither is a link that is refused at the end of its life, after about six hours. Today the two look the same to the token code, so the download code has to pass the reason along.

Today a 403 in a live capture or a manifest download clears tokens, visitor data, the player's files and its learned patterns; a whole-file video only asks for a fresh token and address. With the Go solver reading those files, every live recovery would download and prepare the player again, inside a limit of 10 to 45 s.

- **The player's files stay (call).** Moombox asks YouTube whether the script at the player's address has changed, one small request, and makes the player again only if it has. Once an hour at most this question is a full download, compared by bytes, because YouTube's servers have confirmed a wrong script by its date before. In May a script seemed to have changed at the same address; that was probably the mix-up of variants fixed in October (`fcc636ac`), but it was never proven, so the question is asked. Learned patterns, signature timestamp, tokens and visitor data are cleared as today.
- **For every refused link that carried a token**, videos included, the integrity token and the homepage data count as used up, under the once-a-minute rule above, and no finished token is handed out any more.
- **A second opinion, once per player and kind, signature and `n` (call).** The one new risk of the port is an answer that is wrong but looks right; the sidecar ran the real ejs and did not have it. So the first refused link whose player the port solved starts a check in the background: the unchanged ejs prepares the player and answers the same challenges. If the answers differ, its version replaces the port's for that player, and a Warn names the player. If it cannot be had, the next refused link asks again after an hour at the earliest, and never when ejs itself failed on the player. It costs about 10 s of processor time and 170 to 230 MB, once, and starts only after the recovery has ended, so that it takes nothing from the recovery's time limit on a small board.

### When something is really broken

Tokens and signatures are watched separately. A failure counts when the attempt failed for a reason that is not the caller's (cancelled, out of time), not Moombox being offline, and not a waiting update. For signatures it counts only when every solver failed. While YouTube's rate-limit hold or a captcha spell is open, nothing counts and no check runs: Moombox already shows those in their own way (a notification for the captcha, the waiting jobs' own line for the hold). Outside them, a homepage that YouTube refuses does count, with that as the reason, because nothing else would report it.

1. After a first failure Moombox tries again by itself after 30 s, and once more 60 s later. If those fail too, the warning appears.
2. While it is shown, Moombox checks every 5 min, and every 30 min after the first hour.
3. A success clears it. For signatures that means a success with the player that failed, or with one first met after it: another player being fine proves nothing.

A check is real work: a token for a throwaway binding, or the failed player asked for one signature and one `n`. **A check of both also runs a minute after every start (call)**, with the player the homepage names, in both of its script families (main and `tcl`), because Node leaves in one step: a helper that does not work on some machine should show before the next stream, not during it. It also leaves the current player compiled for the first download. It is skipped while offline and during a rate-limit hold or captcha spell.

| | Tokens | Signatures | Both |
|---|---|---|---|
| Dashboard | YouTube tokens failing | YouTube signatures failing | YouTube helper failing |
| Terminal | `TOKENS FAILING` | `SIGS FAILING` | `HELPER DOWN` |
| Terminal, narrow | `POT` | `SIG` | `HLP` (approved as `YT`, which is the badge for rejected YouTube cookies already) |
| Webhook title | YouTube Tokens Failing | YouTube Signatures Failing | YouTube Helper Failing |
| … when it clears | YouTube Tokens Working Again | YouTube Signatures Working Again | YouTube Helper Working Again |

- Which warning shows is decided by one Go rule. The dashboard mirrors it, and both are tested against one shared fixture, as `CLAUDE.md` asks for derived states.
- The dashboard's hover text gives the reason and when Moombox checks again. The webhook says what suffers: without signatures most YouTube downloads may fail or use lower quality; without tokens some may, such as members-only and age-restricted videos.
- Webhooks use the existing events `sidecar_down` and `sidecar_restored`. The dashboard's settings call them "YouTube helper failing" and "YouTube helper working again"; the terminal's list shows the plain event names, as it does today.
- `GET /api/status` gets `youtubeHelper` with `tokens` and `signatures`, each `{failing, reason, since, nextCheck}`, and loses `botguardSidecar`. A dashboard tab left open from the old version reads that as "no opinion" and stays quiet.
- Open alerts survive a restart, one flag for each of the two. An alert left open by the old version counts as the token one, so the first success closes it.

### Settings

- The three keys go on the retired list, and `bgutils` on the list of known old section names, so nobody is told they mistyped something.
- The rule that rewrites `config.toml` when `[bgutils]` is missing goes with them. Left in, it would rewrite the file at every start.
- The settings pages in both UIs, `config.example.toml`, the Docker entrypoint's seeded config and the settings reference lose them.
- The release notes say that someone who had set `use_sidecar = false` gets tokens again, and why that no longer costs memory.

### The page and its build

- **`jspage/` replaces `bgutil-sidecar/`:** the npm project with jsdom, esbuild, the replacement modules and the page scripts (recipe: `research/runtime/bundle/` on the research branch), and the vendored ejs. Only someone who updates jsdom or ejs needs Node.
- **Committed results (call):** the compiled page (1.4 MB) and the compiled ejs bundle, embedded as strings. An update adds about 1.5 MB to a repository of 27 MB. The alternative, building them each time, would keep Node as a requirement for every build.
- **Kept honest three ways.** A Go test compares a recorded hash of all inputs and the engine version with the tree, so a change without a rebuild fails. CI's `js` job builds both from scratch and compares the bytes. Another Go test loads the page and runs BotGuard's steps against a small stand-in program.
- **Engine.** `modernc.org/quickjs` v0.27.0, the version that fits SQLite's pinned `modernc.org/libc`. Compiled code is loaded from a single buffer through a small wrapper of our own around `modernc.org/libquickjs`; the prototype reached into the package by reflection, which is not carried over.
- Two rules the build must keep, each with a test: exactly one `"use strict"`, because the engine copies the rest of the script at every further one, and function source left out only when compiling the page and players, never in the engine that runs BotGuard.
- A notice file lists the licences of everything in the bundle.

### What goes

`tools/fetch-node`, `internal/bgutils/embed`, `internal/bgutils/sidecar`, `bgutil-sidecar`, the goja token path with its DOM stand-in, the goja solver (goja's parser stays, because the port uses it), the sidecar memory guard, and the Node steps in CI, the release workflow, the Dockerfile and the scripts. The full list, 254 files marked delete, change or keep, is section 6 of `notes/map_of_touchpoints.md`; where it differs from this document, this document wins.

Once the new release has started properly, at the point where it already removes the old program file, Moombox deletes the unpacked Node files, 110 to 150 MB. It deletes only `Moombox/sidecar` in the user's cache folder, because the instance lock lives beside it on Windows.

### Updates and rollback

| Situation | What happens |
|---|---|
| 2.10.4 or older updates to this release | The old launcher starts the new program as always. Exit codes, file names and the swap are untouched, and the launcher never sees a worker |
| The new release does not start and is rolled back | The old program finds its Node files, or unpacks them again. Without the three keys it uses its defaults. This design changes nothing in the database |
| A later update arrives while a worker runs | Windows allows the rename; the worker ends with Moombox, before the old file is cleaned up |
| A worker is needed between swap and restart (at most about 20 s) | Linux starts its own image. Windows starts the new release, which refuses; the request holds, and its job resumes after the restart |
| An old release is back at the path while a newer Moombox runs | It refuses the flag-shaped argument and exits |

## Proof before the release

Node leaves in one step, so all of this has to pass first. A failure stops the release. Checks 2 and 4 to 6 use local builds with the release workflow's flags. The workflow's own dry run stays as it is and runs before the tag, as always. Each check answers something that is not known yet, once; the list was longer until the owner cut it on 2026-12-29.

1. CI is green in all flavours, with the worker's tests on Windows and Linux.
2. One real session of the finished program on Windows, signed out: tokens, a player, a live recording of about 20 minutes with one forced 403 that it has to survive, and the targets under Goals. ffprobe reads the result.
3. One signed-in check: YouTube serves a link of the owner's session whose signature the new solver has solved.
4. An update from 2.10.4 on Windows and Linux, and a forced rollback. Nothing is published for it: a 2.10.4 built from its tag, changed only in its update address and signing key, updates from a local server to a build of the new release.
5. The Docker image, as its default user and with a `user:` override: a worker starts, answers and leaves, and a second container finds the prepared player again. No download.
6. A few hundred workers one after the other from one host: none left over, no growth.

That YouTube accepts the tokens of both routes was shown on 2026-12-29: 24 of 24, on Windows and Linux, with refused controls.

A run on a real ARM board is welcome but not required **(call)**.

## Tests

- **Worker:** the prototype's breakage tests become permanent (killed mid-request, endless loops, memory bombs, runaway recursion, no host access, many callers sharing one worker, another release at the path, none left after a hard kill). So do the ejs answer vectors, run on the new engine. The 59 real players stay a local check, as they are too large for CI.
- **Tokens:** the rules the sidecar's Node tests guard move to Go: response size limits, homepage parsing, the interpreter rule, step limits, one page for several bindings, a new one after a refusal. New: homepage data reuse, its one-minute limit and its use after a failed load, the choice of route, the neutral User-Agent.
- **Solver:** the order above; a damaged, foreign or outdated compiled file; the second opinion replacing a wrong answer; a preparation that outlives its caller.
- **Warnings:** an idle worker shows nothing in the status, the UIs, the webhooks and the log; the third failure raises the warning; a success clears it; an alert left open by the old version closes.
- **Time zone:** July dates keep their summer offset on Windows. A later `modernc.org/libc` is known to break this.
- **Live group:** the runner's `goja` and `pot-accept` groups become one signed-out token test on media past 45 s.

## Documents and rulings

- The operator documentation, `SPEC.md`, the spec pages, `CLAUDE.md`, `README.md`, `BUILDING.md` and the two project skills that describe the sidecar change with the code. `docs/spec/design-philosophy.md` drops its principle of one long-running helper.
- The rulings page records the owner's four decisions, what they replace (the last step of RV-11, goja as the engine of RV-12) and what they settle (RV-14).
- `docs/spec/upstream-ports.md` gains the pins for QuickJS and jsdom, and QuickJS's known open flaws. No vulnerability service covers the translated engine, so each upstream review checks it by hand.

## Order of work

1. The page project, the committed results and the engine wrapper.
2. The worker and its manager.
3. The solver.
4. Tokens.
5. Warnings, status and settings.
6. Switching over, and deleting Node and goja's part.
7. Build, CI, Docker and documents.
8. The proof.

Until step 6 the worker sits unused beside the sidecar, so `main` can be released at any time. The code is written anew, test first. The prototype branch is the reference, and is deleted once the replacement has shipped.

## Known limits

- On a board about ten times slower than the owner's PC, a cold token takes about 5 s. That fits the default 45 s for renewing a refused link, and only just the 10 s that `maximum_timeout = 30` leaves. The settings reference says so.
- Tokens were only ever tested from one address, and signed in without Premium not at all. `att/log` was only tested with fresh homepage data; the proof covers older data.
- YouTube is moving towards SABR. Tokens alone will help less over time.

## Left to the builder

- Package, type and file names, and the exact protocol fields.
- Whether the port moves out of `internal/cipher` into a package of its own.
- How the 403 is forced for the proof.
