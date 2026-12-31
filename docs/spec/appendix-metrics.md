# Appendix: Project Metrics

> **Last verified:** 2026-12-30
>
> Every figure on this page was taken that day. Lines and files are counted over the tracked files, with the two commands below, and the versions are those of `go.mod`.
>
> These metrics are volatile — they drift as development continues. Update this file periodically.
>
> Regenerate the table and the totals with:
> ```bash
> # per-package source lines / file counts
> git ls-files 'internal/*.go' | xargs wc -l | awk '$2 != "total" {
>   d = $2; sub(/\/[^\/]*$/, "", d); n[d]
>   if ($2 ~ /_test\.go$/) t[d]++; else { s[d]++; l[d] += $1 }
> } END { for (d in n) printf "%-34s %6d lines %3d src %3d test\n", d, l[d], s[d], t[d] }' | sort -k2 -rn
>
> # the totals: lines and files
> for t in cmd internal tools; do for want in -v -e; do
>   files=$(git ls-files "$t/*.go" | grep -v '^internal/docs/doc\.go$' | grep $want '_test\.go$')
>   printf "%-9s %-6s %7s lines %5s files\n" $t "$([ $want = -e ] && echo tests)" \
>     "$(echo "$files" | tr '\n' '\0' | xargs -0 cat | wc -l)" "$(echo "$files" | wc -l)"
> done; done
> git ls-files web/public | grep -v /vendor/ | tr '\n' '\0' | xargs -0 cat | wc -l
> ```

## Runtime

- **Go version:** 1.27 (`toolchain go1.27.5`)
- **Module path:** github.com/vampiricwulf/Moombox
- **Database schema version:** 31
- **Default port:** 774

## Test Baseline

- **Packages:** 52 in `go list ./...`, 50 of them with test files; the other two have none (`web`, `internal/ffmpegtest`). The 50 is counted from the tree, not read from a `go test -count=1 ./...` run.
- **Browser detection table:** `knownBrowsers` (`internal/cookies/autocookies_detect.go`) has **10 entries** — four Gecko, six Chromium. The full table with type keys is in [data-and-storage.md](data-and-storage.md) § Cookies.

## Key Dependencies

| Library | Version | Purpose |
|---------|---------|---------|
| go-chi/chi/v5 | v5.5.0 | HTTP router |
| charm.land/bubbletea/v2 | v2.1.1 | TUI framework |
| charm.land/bubbles/v2 | v2.2.1 | TUI components |
| charm.land/huh/v2 | v2.0.3 | TUI forms |
| charm.land/lipgloss/v2 | v2.1.0 | TUI styling |
| charm.land/glamour/v2 | v2.0.1 | Markdown rendering (release notes) |
| modernc.org/libquickjs | v0.14.0 | The script worker's engine (QuickJS translated to Go) |
| dop251/goja | v0.0.0-20261125 (`5e92a7e2`) | The JavaScript parser of the port of ejs; in tests also the engine for the dashboard's modules |
| modernc.org/sqlite | v1.62.0 | SQLite driver |
| coder/websocket | v1.8.15 | WebSocket (was nhooyr.io/websocket — upstream moved) |
| BurntSushi/toml | v1.6.0 | Config parsing |

## Script Worker

Measured on 2026-12-30 with the program of 2.11.0 on the owner's Windows PC, signed out: a stream that had been live for two hours, recorded at 360p for 20 minutes from its beginning, with one segment forced to count as refused after 37 s; then three tokens and a video of ten minutes. Memory is the private working set.

| What | Moombox | Script worker |
|---|---|---|
| Idle, before anything was downloaded | 19 MB | none |
| While the stream was recorded, median and highest | 39 / 49 MB | none / 219 MB |
| Idle after the recording | 46 MB | none |
| Three tokens | 46 MB | 49 MB |
| The video, highest | 64 MB | 60 MB |

- The 219 MB are the second opinion after the refused link (platform-services.md § The Second Opinion): ejs prepared that day's player in 8.8 s. The Go port takes 73 MB and 0.6 s for the same one, and a player that is known 29 MB and 0.06 s.
- The first token took 0.59 s from a cold start, the next ones less than 5 ms.
- One second after the refusal the recording had a new link. The file had 7,942 s without a gap.

## Package Scale

Source lines exclude `_test.go` files; the test-file count is listed separately. Line counts are rounded to the nearest 10. `internal/docs` is excluded from the Package Scale rows and the internal/ Totals because it carries no production code — its only non-test file is `doc.go`, a 5-line package comment that exists so the spec-citation test beside it is reachable by `go test ./...`.

| Package | Source Lines | Src Files | Test Files | Description |
|---------|-------------|-----------|------------|-------------|
| worker/ | ~47,440 | 98 | 265 | Download orchestration, strategies, queue, quality monitor, disk-full gate, channel removal |
| tui/ | ~35,210 | 73 | 189 | 2-over-1 panel layout, overlays, chord system |
| cookies/ | ~20,160 | 46 | 114 | Cookie jar, refresh, auto-cookie (Firefox/Chromium), Job Object |
| engine/ | ~13,340 | 29 | 92 | Segment downloader (DASH/HLS/VOD), manifest, resume, eviction probe, reorder budget |
| web/routes/ | ~12,550 | 31 | 117 | REST handlers (jobs, config, stats, output, staging, cookies, import) |
| youtube/ | ~11,690 | 23 | 62 | YouTube service, player API, format selector, membership tab |
| twitch/ | ~10,240 | 18 | 64 | Twitch GQL API, auth, HLS, IRC chat, VOD chat, emotes |
| monitor/ | ~7,080 | 13 | 33 | Feed (RSS), DECAPI, Twitch monitors, archive scheduling, backfill |
| database/ | ~6,180 | 11 | 33 | SQLite/WAL, migrations, synchronous writes, pub/sub |
| notifications/ | ~5,870 | 13 | 32 | Manager + Discord webhook, batching, edit-mode message ids |
| web/ | ~5,530 | 13 | 35 | chi router, WebSocket, auth, middleware, embed, folder-open composer |
| cipher/ | ~5,070 | 19 | 24 | YouTube's players: their scripts and the compiled ones on disk, the Go port of ejs, and the solver that has them answer signatures and `n` in the script worker |
| utils/ | ~4,420 | 29 | 34 | HTTP helpers, formatters, YouTube URL parsing, JSON, DACL, resolution cap, canonical paths |
| chat/ | ~4,320 | 4 | 29 | YouTube live chat downloader (polling + batching) |
| config/ | ~3,450 | 9 | 32 | TOML config, FlexDuration, channel terms, migrations |
| updater/ | ~1,450 | 5 | 9 | GitHub release checker, self-updater, Ed25519, signed release manifest |
| logger/ | ~1,270 | 4 | 5 | slog wrapper, file rotation, ring buffer, pub/sub |
| jshost/ | ~1,130 | 9 | 7 | Starts the script worker, gives it requests and ends it |
| cookies/dpapi/ | ~1,110 | 6 | 9 | Windows DPAPI decryption for browser cookie stores |
| jsworker/ | ~1,010 | 8 | 8 | What runs in the script worker: BotGuard's page, and players that are prepared, loaded and asked |
| potoken/ | ~1,000 | 3 | 5 | Makes PO tokens: YouTube's homepage, BotGuard in the script worker, the two routes to an integrity token |
| connectivity/ | ~710 | 4 | 6 | Reachability monitor; gates stream-end verdicts during outages |
| jsengine/ | ~680 | 4 | 2 | QuickJS, with limits on time and memory |
| ythelper/ | ~660 | 2 | 1 | The watch over YouTube tokens and signatures, and the one rule for its warning |
| constants/ | ~610 | 1 | 2 | Hardcoded values (client configs, UAs, URLs) |
| jobstate/ | ~600 | 9 | 6 | Derived job sub-states both UIs show — the pending automatic action (the one Twitch auto-retry predicate), the wait-line marker, a Queued row's admission hold by the scheduler's precedence; imports only `database`, mirrored by utils.js against a shared table |
| redact/ | ~580 | 4 | 4 | One redaction rule per kind of secret for error text, log lines and notifications — a media URL's credentials (a googlevideo URL's client IP, signatures and GVS PO token in both its URL forms; the playback session a Twitch weaver playlist's or edge segment's path spells), a credential inside a URL |
| bgutils/ | ~530 | 3 | 11 | Hands out PO tokens and keeps the finished ones (`PotProvider`) |
| jobfilter/ | ~520 | 2 | 6 | Dashboard filter language (Go twin of `filter-parser.js`/`filter-engine.js`), used by the TUI's `/` filter box |
| botguard/ | ~420 | 2 | 2 | Reads what a page of YouTube's has for BotGuard, and decides which script may be fetched and run |
| ytdlpplugin/ | ~410 | 1 | 2 | yt-dlp PO-token plugin status/install — shared by the dashboard's Integrations card and the TUI's E Y overlay |
| disk/ | ~410 | 9 | 6 | Disk space queries: kernel32 on Windows, statfs on Linux |
| childproc/ | ~380 | 4 | 4 | FFmpeg, ffprobe and the script worker, started tied to the process that runs them (Pdeathsig on a locked thread on Linux, a kill-on-close Job Object of the child's own on Windows) |
| jsworker/wire/ | ~370 | 2 | 2 | The messages between Moombox and the script worker |
| httpx/ | ~310 | 2 | 4 | Shared keep-alive-tuned http.Client/Transport shapes, and why a request failed in words without an address (`Plain`) |
| treeguard/ | ~200 | 1 | 1 | Test-only: every tested package's `TestMain` runs through `Run`, which fails a run that leaves files in the package directory |
| keepawake/ | ~180 | 3 | 2 | Asks Windows not to sleep on its idle timer while a capture or mux is running (`downloader.keep_awake`); a no-op on Linux. |
| notifications/notificationtest/ | ~180 | 1 | 2 | Shared fakes for the notification manager's tests |
| httpx/httpxtest/ | ~160 | 2 | 2 | Test-only: an http.Client that serves a handler in the test's own process, so a request can run inside a `testing/synctest` bubble (the updater's stall tests, the engine's idle-deadline and ceiling tests) |
| jobverbs/ | ~120 | 1 | 1 | One status predicate per job verb (Cancel, Resume, Reinitialize, Mux, Delete, Watched, Trim, chapter import) — called by the REST routes, the TUI and the worker; imports only `database` |
| jsassets/ | ~100 | 1 | 1 | jsdom and ejs as compiled code, which `jspage/` builds |
| ffmpegtest/ | ~100 | 1 | 0 | Test-only: the stand-in FFmpeg of the trim tests in `worker` and `web/routes` and of the worker tests that hold a mux open — the test binary run again as the encoder (`RunIfStandIn` first in `TestMain`), so the tests that stop a running trim run on Windows too |
| stats/ | ~80 | 1 | 2 | Figures shared by the Web Stats tab and the TUI's E T overlay — job aggregates, disk reading |
| webtest/ | ~70 | 1 | 2 | Shared goja harness for evaluating shipped Web UI JS (`settings.js`) from Go tests |
| sqliteuri/ | ~30 | 1 | 2 | The `file:` URI every SQLite open goes through — the job database and the browsers' cookie databases |
| goja/ | ~20 | 1 | 2 | Test-only: runs the dashboard's modules in Go tests |

### Totals

- **cmd/:** ~15,760 lines across 49 source files (48 in `cmd/moombox` — entry/launcher/adapters/wiring — plus the sign tool), plus 150 test files (~25,470 lines)
- **internal/ packages:** ~207,970 lines across 527 source files in 46 packages
- **Test code:** ~331,350 lines across 1,278 test files under `internal/` (`internal/docs`'s 5 included)
- **tools/:** ~1,110 lines across 7 source files, plus 4 test files (~1,000 lines): `jspage-compile` (makes the files in `internal/jsassets`), `live-tests` (the live test runner's helper)
- **Frontend:** ~29,360 lines across 29 files (~1,250 KB) — `app.js`, `boot-theme.js`, `favicon.svg`, `index.html`, `login.html`, `login.js`, `moombox.css`, plus 22 ES modules under `web/public/modules/` (`chapter-import.js`, `chat-timeline.js`, `cookie-setup-session.js`, `files.js`, `filter-bar.js`, `filter-engine.js`, `filter-parser.js`, `imports.js`, `job-details.js`, `log-panel.js`, `logout.js`, `nico-geometry.js`, `nico-lanes.js`, `nico-scheduler.js`, `player.js`, `segments.js`, `settings.js`, `setup.js`, `stats.js`, `trimmer.js`, `update-indicator.js`, `utils.js`)

## Entry Points

- `cmd/moombox/main.go` — Launcher/supervisor, application and script worker, which are the same program
- `cmd/sign/main.go` — CI signing tool (Ed25519)
