# CLAUDE.md

Control prompts for Claude Code. For architecture, design, and implementation details, consult `SPEC.md` and `docs/spec/`.

## What This Is

Moombox is a YouTube/Twitch live stream archiver written in Go — single binary. Windows x64 + Linux x64 + Linux arm64 supported. Pragmatic parity: core download pipeline / web dashboard / TUI / script worker work identically across platforms; Windows-specific features (UAC elevation, DPAPI cookie reading) degrade gracefully on Linux with clear UI messaging. Feature work, bug fixes, and improvements are the primary focus. See `SPEC.md` for full project specification.

## Working Style

When implementing features, fixes, or non-trivial changes, ask questions about design decisions and intent before diving in using the AskUserQuestion tool. Don't assume — clarify the "why" and preferred approach so the implementation matches what's actually wanted. This applies to naming, placement, scope, UX behavior, architectural choices, and aesthetic preferences (even for trivial changes). Ask questions one at a time with suggested answers rather than batching. Always use AskUserQuestion — never inline questions into regular text output.

## Build & Test

```bash
go build ./...                                      # Build all packages
go build -o moombox.exe ./cmd/moombox               # Build binary
go test ./...                                       # Run all tests
go test -v ./internal/engine/...                    # Single package
go test -v -run TestParseDash ./internal/engine/... # Single test
go vet ./...                                        # Static analysis
```

### Local verification

```bash
bash .github/scripts/local-gate.sh            # --quick: what CI's lint job checks, no tests (about a minute)
bash .github/scripts/local-gate.sh --full     # adds the node suites, go test ./... and a race run
bash .github/scripts/new-worktree.sh <branch> # .worktrees/<branch> with the cipher fixtures and web/tests deps
```

`local-gate.sh` runs on the tree you are in, prints one PASS/FAIL line per gate and exits non-zero on a failure. `--full` fails its frontend gate when `web/tests/node_modules` has no jsdom (`npm ci` in `web/tests`), since the DOM suites would otherwise skip and pass. Run one `--full` (or one `go test ./...`) at a time on a machine. On Windows every `go test` needs a `GOTMPDIR` outside `%TEMP%` (Defender quarantines test binaries built there) spelled with backslashes (tests that compare paths fail on a forward-slash temp root): from Git Bash, `export GOTMPDIR="$(cygpath -w <main checkout>/.superpowers/gotmp)"`. Both scripts set it when it is unset. `t.TempDir` directories land in `GOTMPDIR` too, beside the build directories, and a killed or crashed run leaves them there; nothing is deleted unless you run `local-gate.sh --prune-gotmp`, which removes those two kinds of directory only (while no go command is running in any worktree) and lists whatever else it found. Put your own scratch files in your session's scratch directory, never in `.superpowers/gotmp`. Node suites: `NO_COLOR=1`, and `npm test` in `web/tests` or `jspage`. `jspage` needs `npm ci --ignore-scripts` first; without it `--full` only prints SKIP for its two gates and does not fail.

Live tests (network, the owner's session): `bash .github/scripts/live-tests.sh` runs them all (`all`: youtube, twitch, cipher); a group narrows it (`youtube-auth` is the quick session check; opt-in are `tokens`, signed out and with `--video <ID of a live video>`: does YouTube accept our PO tokens, and `port-verify`, the check after a client port), with `--run <re>` (`<re>/<sub>` for one subtest alone), `--worktree <dir>`, `--twitch-channel <login>` (`--list` for the tests). Make a live run only when something is in question, the smallest one that answers it (`--run`), and once: never again after a change to a test's own code, or just to see it pass. After a 429 or a captcha nobody asks YouTube again that day. One run at a time. It sets every `MOOMBOX_LIVE_*` switch itself and prints a session line (signed in, Premium) and one PASS/FAIL/SKIP line per test; the redacted log lands in `.superpowers/live-logs/`. The cookie source is named in the main checkout's `.superpowers/live-tests.env` (`MOOMBOX_LIVE_COOKIE_SOURCE=`, default `D:/Moombox/cookies.txt`). That file is READ-ONLY and is NEVER displayed, grepped, hashed or copied by hand: only the runner's helper (`tools/live-tests`) reads it, into private copies it deletes, and nothing else under `D:/Moombox` is touched. Details: `docs/spec/operations.md` § Test Workflow.

Building needs Go alone. Runtime requires FFmpeg on PATH.

### CI

`.github/workflows/ci.yml` runs on every push to main and every PR as parallel jobs: `lint` (gofmt, `go mod tidy -diff`, vet and builds for all three platforms, staticcheck, the pin checks), `js` (the node suites of `jspage` and `web/tests`, and a build of `jspage` that has to give the committed files) and `go test -count=1` in three flavours — linux, race and windows — each split by package into shards. `bash .github/scripts/test-shard.sh <flavour>/<shard>` (e.g. `race/worker`) prints the packages one shard runs; a package no shard names runs in its flavour's `rest`, and `test-shard.sh --check` fails when the shards and the workflow's matrix disagree. Some tests read a real YouTube player, the gitignored `internal/cipher/testdata/player_cb017549.js`, and skip without it (the ejs port's vector gate in `internal/jsworker` among them); `bash .github/scripts/fetch-cipher-fixture.sh` downloads it, and CI does so in the linux and windows shards that need it, where a failed download is a warning. A test that reads it must know `MOOMBOX_REQUIRE_CIPHER_FIXTURE`, which turns its skip into a failure. `.github/workflows/release.yml` runs on tag push: it builds and signs all 3 platform binaries, writes and signs the release manifest (`moombox-manifest.json`; the self-update refuses a release without one), reads `RELEASE_NOTES.md` for the release body and publishes the Docker image. It runs `ci.yml` beside the release, gating nothing. Running release.yml by hand ("Run workflow") is a dry run — every job, nothing published — and is the only way to exercise that pipeline before a tag. Details: `docs/spec/operations.md` § CI Pipeline.

### Profiling (pprof)

For memory/CPU/goroutine investigations, run the binary with `MOOMBOX_PPROF=1` in the environment. The child process binds the standard `net/http/pprof` handlers on `localhost:6060` (loopback-only, no auth). Disabled by default — adds zero overhead when the env var is unset.

```powershell
$env:MOOMBOX_PPROF = "1"
.\moombox.exe
# In another terminal:
go tool pprof http://localhost:6060/debug/pprof/heap     # live heap
go tool pprof http://localhost:6060/debug/pprof/allocs   # cumulative allocs since start
go tool pprof http://localhost:6060/debug/pprof/profile  # 30s CPU profile
curl http://localhost:6060/debug/pprof/goroutine?debug=2 # goroutine dump (text)
```

Diff two snapshots to isolate growth from steady-state heap:
```powershell
Invoke-WebRequest http://localhost:6060/debug/pprof/heap -OutFile heap-t0.pprof
# wait N minutes
Invoke-WebRequest http://localhost:6060/debug/pprof/heap -OutFile heap-t1.pprof
go tool pprof -inuse_space -base heap-t0.pprof heap-t1.pprof
# (pprof) top 30 -cum
```

### YouTube's scripts and ours (`jspage/`)

BotGuard (PO tokens) and YouTube's player (signatures, n) run in the **script worker** and nowhere else: one more copy of Moombox, started for a request and gone after 30 s without work (`internal/jshost`, `internal/jsworker`; `docs/spec/platform-services.md` § The Script Worker). The main program must not even parse a player: one can be written so that the parser takes gigabytes, and only the worker has a limit for that.

When YouTube refuses a link, call `reportRefusedLink` in `internal/worker`, for every refusal, and never `PotProvider.LinkRefused` by itself. It tells the token provider and the player that had a part in the link, and it leaves out a link at the end of its life (about six hours) on its own, because a report costs every job its tokens (`docs/spec/platform-services.md` § After a Refused Link).

The two scripts that Moombox brings along, jsdom and yt-dlp's ejs, are committed as compiled code in `internal/jsassets`, so neither a build nor a worktree needs Node. After a change in `jspage/`, run `npm ci --ignore-scripts && node build.mjs` there (it runs Go, so on Windows it needs `GOTMPDIR` too) and commit every file it writes. For a new engine, move `modernc.org/libquickjs` in `go.mod` **and** `Version` in `internal/jsengine` first, and then build: the build repeats what `Version` says, and by it compiled players on users' disks are kept or made anew. Then run all of `go test ./internal/js...`, because only `TestVersionIsTheEngineLinkedIn` notices a forgotten `Version`. Three more numbers move by hand, and no test notices a forgotten one: `ejsPortRevision` (`internal/cipher/extractor.go`) when the port prepares a player differently, `PlayerFormat` (`internal/jsworker/wire/requests.go`) when what stands around a compiled player changes, and `messages` (`internal/jsworker/wire/frame.go`) when the worker's messages do. The steps for each kind of update: `jspage/README.md`. A change to what BotGuard sees of its page (`jspage/`, `internal/jsworker/page/`, the engine) can cost every token, and only `live-tests.sh tokens` shows it.

### Windows resource embedding

Exe icon and version info via `.syso` files from `cmd/moombox/winres/`. CI generates at build time — none committed. Local builds with icon: `go install github.com/tc-hib/go-winres@latest && cd cmd/moombox && go-winres make`.

## Critical Patterns

These patterns MUST be followed exactly. Deviating will break things.

### Logger interface
```go
logger interface {
    Debug(msg string, args ...any)
    Info(msg string, args ...any)
    Warn(msg string, args ...any)
    Error(msg string, args ...any)
}
```
Anonymous interface repeated in every struct — intentional for loose coupling. **Do not extract to a named interface.**

### Database partial updates
```go
db.UpdateJobFields(jobID, map[string]any{
    "status":   database.StatusDownloading,
    "progress": "(V: 1234/1300 A: 1234/1300 C: 5678)",
})
```
Dynamically builds SET clauses. Auto-updates `updated_at`. Triggers `OnJobUpdate` subscribers. Returns `*Job`.

A status transition decided on a status read earlier must not be written unconditionally — it overwrites whatever landed in between (an operator's Cancel). Use `db.UpdateJobFieldsIf(jobID, expected, fields)` (applies only while the status is still `expected`), `db.UpdateJobFieldsIfIn(jobID, []JobStatus{...}, fields)` (only while it is one of the set), `db.UpdateJobFieldsUnless(jobID, unwanted, fields)` (only while it is not `unwanted`), or `db.UpdateJobFieldsUnlessTerminal(jobID, fields)` (only while it is none of `Finished`, `Error`, `Cancelled`); each returns whether the write applied, and notifies subscribers only when it did.

### Job status lifecycle
`Upcoming` → `Live` → `Downloading` → `Muxing` → `Finished`
Queued rows (YouTube backlog VODs, the Twitch VOD backlog and pasted Twitch listings, and the Twitch clip sweep's clips; YouTube live/upcoming and newly published videos never wait in `Queued`) are admitted to `Upcoming` by the worker's per-channel archive-slots scheduler, which admits none while offline, no YouTube row for an hour after a YouTube rate-limit verdict (`Scheduler.holdForRateLimit`), and none from the moment the output volume (or the staging volume, when it is a different one) reaches `disk_critical_percent` until usage is back 2 points below it (`config.DiskRecoveryMargin`); both holds, and an open `disk_critical` alert, outlive a restart in `open-alerts.json`. A backlog VOD YouTube rate-limits goes back to `Queued` for that hour, outside its retry budget; a YouTube job's spell of rate-limit refusals ends in `Error` once it has lasted 24 h with at least 3 refusals, counted only once the stream is live or over (`rateLimitCap`). A backlog VOD parked in `COOKIES?` returns to `Queued` (its feed row or not — a removed channel's kept backlog is admitted under the global `archive_slots`), not `Upcoming`, so a cookie repair re-admits it through the same pacing. A job parked on its credentials (`park_reason` `auth` or none) is resumed by either credential edge and by any refresh, import or setup that ends with its platform verified (`resumeAfterCookieGesture`), within 3 automatic retries (`jobstate.MaxCookieAutoRetries`, in worker memory; reset 24 h after the last, by a run that passes the playability check, and by the operator's Delete, Cancel, Resume or Reinitialize). With none left it stays in `COOKIES?` and asks for no refresh.
Error paths: any → `Error`, `Cancelled`, or `COOKIES?`. Two automatic ways out of `Error`, both the Twitch monitor's and never both for one row: a Twitch job that found its channel offline (`park_reason` `twitch_offline`, the offline flap; the error text `TwitchOfflineErrMsg` routes nothing; a row from before the reason existed is given it by `Open`'s backfill, `backfillTwitchOfflineParkReasons`, and nothing reads it by its text — owner ruling R-I1) or never reached Twitch (`twitch_unreachable`) before any segment was downloaded is re-initialised to `Upcoming` when the monitor finds the same broadcast live, within `MaxTwitchAutoRetries` (`jobstate.TwitchAutoRetryPending` → `AutoReinitializeJob`); and a live Twitch capture that stopped with its broadcast's end unconfirmed (`park_reason` `twitch_end_unconfirmed`; a row holds one park reason, so `jobstate.TwitchAutoRetryPending` never takes it) is muxed once the Twitch monitor confirms the broadcast over, exactly as the Mux action would, once.

`JobStatus` is `type JobStatus string`. Timestamps are ISO 8601 strings. Optional numerics use pointers.

### State machines
Moombox has no FSM framework, and none should be added. Its states stay explicit by following six rules:
1. **Closed vocabularies are named string types with constants.** Define each in the lowest package that owns it, and keep its DB and wire bytes unchanged (`database.ChatStatus`, `monitor.BackfillState`, `youtube.StreamStatus`).
2. **Each rule has exactly one Go predicate.** "Is verb V legal for this job" lives in `internal/jobverbs`. Derived job facts (pending auto-action, wait line, admission holds, awaiting processing) live in `internal/jobstate`. Routes, the TUI and the worker all call these predicates. The JS mirrors each one, and a test checks the JS against `web/tests/fixtures/job-state-parity.json`. A derived channel fact follows the same rule from `internal/monitor`: `monitor.ChannelFailing` (a channel both Settings lists flag as failing) against `channel-failing-parity.json`. A derived session fact follows the same rule from `internal/cookies`: `cookies.SessionHealthOf` against `session-health-parity.json`, and `cookies.RenewalLine` against `renewal-line-parity.json`. So does the YouTube helper's warning from `internal/ythelper`: `ythelper.Status.Warning` against `youtube-helper-parity.json`. Keep status-only predicates separate from disk-fact probes.
3. **A decision based on an earlier read is written conditionally, with the `UpdateJobFieldsIf*` family.** Irreversible side effects run only after that write has applied: claim the status first, then `RemoveAll`. A refused write returns a typed error (`worker.ErrNotAllowed`, `ErrStagingBusy`, `ErrResetPending`). Routes map it to 409, and the TUI shows it on its feedback line.
4. **Per-job exclusive work on staging goes through the one staging-claim registry** (`DownloadWorker.stagingClaims`), which names the op holding it. Slots are owned by a holder identity, never by a bare jobID bool.
5. **A sub-state that changes what the operator should do is derived, never persisted, and shown in both UIs.** Examples: a pending auto-action, a wait reason, an admission hold, retry n of 3.
6. **Each in-flight UI flow has one phase or busy field with a single writer.** Late answers are dropped by an epoch or generation check: the TUI release-notes `Epoch`, `_gen` in `cookie-setup-session.js`.

### TUI chord system
`buildMenuItems()` in `internal/tui/app_actions.go` = single source of truth for chords, action menu, hints, and help. `dispatchAction(chord, job)` = unified handler. Adding a chord: one entry in `buildMenuItems()` + one case in `dispatchAction()`. A chord that opens an overlay also sets `ActionMenuItem.Opens`, and every chord is classified in `chordCompact` (`app_compact_test.go`). Adding a PREFIX touches six closed lists as well: the prefix `case` in `app_keys.go`, `chordFeedback`'s label switch and `feedbackColor`'s chord-yellow prefixes (`app_actions.go`, `app_layout.go`), `categoryHelpTitles`/`categoryOrder` in `help.go`, the `named`/`bare` hint lists in `status_bar.go`, and the `Category` comment in `action_menu.go`. Adding an OVERLAY touches three places: an `overlayRegistry` entry (`internal/tui/overlays.go`), its key handler (`overlay_keys.go`), and a row in `overlayCases` (`overlay_order_test.go`). An overlay also needs a `title`, a `heldEsc` func unless its Esc always closes it, and rows in `overlayWheel` and `overlayLiveProgress` (`overlay_order_test.go`) and `heldEscBase` (`app_compact_test.go`). Which layout a terminal size gets (normal at 60x20 and up, compact down to 30x6, too small below) comes only from `layoutModeFor` / `App.layoutMode()` in `internal/tui/app_compact.go`. A new overlay states its bare answer: the `bare` field of its registry entry (nil when it needs 60x20, else the smallest terminal its border-less form draws in) and the matching column of `overlayCases`; what an overlay does below 60x20 (drawn bare, or refused and held with its size named) comes only from `overlayDrawFor` / `overlayOpensHere` in `internal/tui/overlay_bare.go`. An overlay whose bare form draws from 30x6 in every state is never held: it has no `heldEsc` func and no `heldEscBase` row.

Prefixes: **A** (Action), **R** (Request), **O** (Open), **E** (Extras), **Q** (Quit). Single keys: **F** (Filter), **M** (Menu), **`** (Settings), **?** (Help), **/** (Tasks: the dashboard's filter language; log panel and the `O L` Job Log overlay: text search with n/N), **c** (Clear log view — log panel only), **PgUp/PgDn** (page scroll), **Home/End** (Tasks: first/last row), **Space** (Tasks: select or unselect the row), **Ctrl+A** (Tasks: select every row shown; Esc is the only way to clear a selection), **Ctrl+C** (quit immediately — checked ahead of every overlay, so nothing can swallow it). Confirm chords require a third keypress within 3s.

What each chord does is in `docs/spec/user-interfaces.md` § The Chord System, the complete catalog; read it before changing a chord, and update it with the change. Rulings that bind chord code: `A I` (Reinitialize) is confirm-gated and its confirm line comes from `worker.PreviewReinitialize`, the same preflight the dashboard reads at `GET /api/jobs/{id}/reinitialize/preview` (owner decision PR-M1), naming what the reset deletes, the automatic mux or retry it cancels (`jobstate.PendingAutoAction`, owner ruling R-D2) and the single-file archive the job already has, which the reset renames aside where it is, after its claim, as `<stem>.restart-<unix ts>.mp4` with an `.owner` marker naming the job (`setArchiveAside`, owner ruling R2-W1b; no column holds it). `A C` (Import Chapters, owner decision CI-4: the TUI has the same import and restore as the Web dialog, through the same `ChapterService`) takes complete Finished jobs only. `A S` (Recover Set-aside Recordings) is its own verb, never a widening of `A M`/`/mux`, and the two share a per-job staging claim so neither can run while the other does. `E I` (Import Cookie File) shows and logs the path only, never the file.

### Config migrations
`migrateOldFormat()` in `internal/config/config.go` handles backward compat — migrates flat fields into current sections, converts legacy flags. Non-destructive (only applies when new section doesn't exist). Add migration logic for any renamed/relocated fields.

### API route prefix
All REST endpoints use `/api/` (no version). Route registration and frontend fetch calls must stay in sync.

### Panic recovery
All goroutines MUST have inline `defer func() { if r := recover(); ... }()`. HTTP: `RecoveryMiddleware`, plus `outermostRecovery` around the whole server handler for what runs ahead of it. DB callbacks: `safeCallJobUpdate`/`safeCallJobsChange`.

### Docs site (GitHub Pages)
`docs-site/` is the user documentation site (MkDocs Material), published to GitHub Pages by `.github/workflows/docs-pages.yml` on pushes to main that touch it; pull requests build it with `mkdocs build --strict`. It is for operators, not developers — `SPEC.md` stays the developer reference. A change an operator would notice (a setting, a chord, a status, a dashboard control, a job action) updates the matching page in the same change. Every `config.toml` key has a heading under `docs-site/docs/configuration/`, enforced by `internal/docs/settings_reference_test.go`. Style and the settings-heading format: `docs-site/CONTRIBUTING-DOCS.md`.

### Web UI embedding
Static assets in `web/public/`, embedded via `go:embed` in `web/embed.go`. Changes require `go build`.

## References

The local `references/` folder (gitignored) contains upstream repos:
- **`yt-dlp`** — YouTube format/cipher/extraction, Twitch extractor, PO tokens, cookies
- **`BgUtils`** — how Google's BotGuard is called and tokens are minted; no package of it is used, a few files of ours follow it (`docs/spec/upstream-ports.md` § Vendored pins)
- **`ejs`** — yt-dlp's solver of signatures and n; ported to Go in `internal/cipher/`, and vendored in `jspage/vendor/ejs/` (pinned via `VERSION`) as the safety net
- **`chatterino7`** — Twitch chat (IRC, emotes, badges)
- `bgutil-ytdlp-pot-provider` — yt-dlp PO token plugin (GPL: read it, never copy from it)
- `moonarchive` — Python stream archiver (segment strategies)
- `moombox` — original Python moombox

Run `bash references/update-all.sh` to pull upstream and see relevant changes. Use `--diff` for verbose diffs. `docs/spec/upstream-ports.md` records where the last upstream review left off: the last-reviewed SHA in each repo, the last porting commit, and the open items. It is read first and updated last by the `moombox-upstream-porting` skill, and it carries clone URLs for sessions that have no `references/`.

**Upstream is read-only. Never open a pull request, issue, discussion or comment on any upstream repo, and never push to one.** yt-dlp in particular refuses AI-generated contributions (https://github.com/yt-dlp/yt-dlp/blob/master/.NO_AI/README.md). Upstream work is ported into Moombox only; a bug found in upstream code is recorded under *Open upstream items* in `docs/spec/upstream-ports.md` for the owner, not reported upstream.

## Release Process

1. **Generate `RELEASE_NOTES.md`** — `git log --oneline <prev-tag>..HEAD`, group by Features/Improvements/Bug Fixes/Internal (skip empty). No heading.
2. **Bump version** in `cmd/moombox/main.go` (`version = "x.y.z"`).
3. **Commit** both together: `chore: bump version to x.y.z — short summary`.
4. **Tag** (`git tag vx.y.z`) and **push** (`git push && git push origin vx.y.z`).

CI reads `RELEASE_NOTES.md` from the repo.
