---
name: moombox-upstream-porting
description: Use when analyzing upstream changes from yt-dlp, ejs, or BgUtils references, or when YouTube or Twitch extraction breaks — covers change analysis, correlation, Go adaptation, and the docs/spec/upstream-ports.md ledger of where the last review left off (read first, update last)
---

# Upstream Porting

Moombox tracks upstream repos in `references/` (gitignored) for YouTube/Twitch extraction logic. When extraction breaks or upstream updates, follow this workflow.

**Start and finish with the ledger: `docs/spec/upstream-ports.md`.** It records the last upstream commit reviewed in each repo, the last Moombox commit that ported upstream work, the vendored pins, and the upstream items that were reviewed but left open. Read it before Step 1 so the review starts where the last one stopped, not where the local clone last pulled. Update it in Step 7 at the end of every review, including one that ports nothing. A cloud session has no `references/`: the ledger's clone URLs and SHAs are how it finds what is new.

## Upstream Sources

| Repo | Tracks | Maps To |
|------|--------|---------|
| **yt-dlp** | YouTube extraction, format selection, auth, HLS/DASH, Twitch extractor | `internal/youtube/`, `internal/twitch/`, `internal/engine/` |
| **ejs** | YouTube signature cipher, n-challenge solving | `bgutil-sidecar/vendor/ejs/` (primary) + `internal/cipher/` (fallback) |
| **BgUtils** | BotGuard protocol, PO token generation | `bgutil-sidecar/` via `bgutils-js` npm dep (primary) + `internal/bgutils/` (fallback) |

Supporting repos: `bgutil-ytdlp-pot-provider` (PO token plugin), `moonarchive` (segment strategies), `chatterino7` (Twitch chat/emotes), `moombox` (original Python version).

## Vendored Sources (sidecar)

Moombox vendors two upstream JS libraries into the BotGuard sidecar:

| Source | Vendored At | How | Pin Mechanism |
|---|---|---|---|
| **yt-dlp/ejs** | `bgutil-sidecar/vendor/ejs/` | Source files copied in (Unlicense, public-domain) | `bgutil-sidecar/vendor/ejs/VERSION` (commit SHA) |
| **bgutils-js** | `bgutil-sidecar/node_modules/bgutils-js` | npm dep | `bgutil-sidecar/package.json` (exact version) |

The sidecar's V8 path is the **primary** cipher (ejs) and BotGuard (bgutils-js) implementation in v2.6.16+. The Go-side `internal/cipher/` and `internal/bgutils/` packages are the **fallback** when the sidecar is disabled or down — they reimplement the same algorithms in goja. `internal/cipher/extractor.go` is a Go port of the vendored ejs solver itself (owner ruling RV-12), pinned by `ejsPortVersion`.

**Dual-update obligation:** When upstream ships a fix:
- **ejs fix** → re-vendor `bgutil-sidecar/vendor/ejs/` to the new commit, bump `VERSION`, run `node build.mjs` to regenerate the bundle, **and port the same change into `internal/cipher/extractor.go`** (a standing cost the owner accepted, RV-12): move `ejsPortVersion` to the new pin, add upstream's new test pairs to `internal/cipher/ejs_vectors.json`, and pass `TestEjsPortVectors` (`internal/jsworker/vectors_test.go`). Goja is the last solver asked, for an n and a signature alike, after the sidecar on the main and the tv variant, the sig spec and the sidecar's readiness grace (`compositeSolver`, the one place that decides the order).
- **bgutils-js fix** → bump pin in `bgutil-sidecar/package.json`, run `npm install`, run `node build.mjs`. Consider porting to `internal/bgutils/botguard.go` and friends.
- **yt-dlp fix** → port to `internal/youtube/` or `internal/twitch/`. No sidecar mirror.

## File Mappings

### yt-dlp → Moombox
yt-dlp paths are under `yt_dlp/` in the upstream repo. The YouTube extractor is a package, `extractor/youtube/` — there is no `extractor/youtube.py` any more.

| yt-dlp Path | Moombox File | What It Covers |
|-------------|-------------|----------------|
| `extractor/youtube/_video.py` | `internal/youtube/player_api.go`, `internal/youtube/player_api_parsing.go` | Innertube API, format parsing |
| `extractor/youtube/_video.py` | `internal/youtube/format_selector.go` | Format selection algorithm |
| `extractor/youtube/_video.py` | `internal/youtube/watch_page.go` | Watch page scraping, visitor data |
| `extractor/youtube/_base.py` (`INNERTUBE_CLIENTS`) | `internal/constants/constants.go` (the client configs), `internal/youtube/player_api_strategy.go` (which client is asked, in what order), `internal/youtube/live_hls_client.go` (the live stream's extra client) | Client selection: TV, WEB, WEB_EMBEDDED_PLAYER, WEB_CREATOR, VISIONOS, ANDROID_VR, IOS_PRODUCER, ANDROID, MWEB |
| `extractor/youtube/_base.py` (`_download_ytcfg`, `_extract_context`, `_extract_client_version`), `_video.py` (`_extract_player_url`, `_construct_player_url`) | `internal/youtube/client_config.go`, `internal/youtube/player_url.go`, `internal/cipher/player_family.go` | Per-client config pages: each client's player, STS, context and version; the variant families |
| `extractor/youtube/_base.py` (SAPISID hash), `cookies.py` | `internal/youtube/auth.go` | Cookie auth: the SAPISID authorization header |
| `extractor/youtube/pot/` | `internal/youtube/pot_binding.go`, `internal/bgutils/pot_provider.go` | PO token policy and providers |
| `extractor/youtube/jsc/` | `bgutil-sidecar/vendor/ejs/`, `internal/cipher/` | Signature and n-challenge solving (see the ejs table) |
| `extractor/twitch.py` | `internal/twitch/api.go` | GQL API, stream/VOD info |
| `extractor/twitch.py` | `internal/twitch/hls.go` | HLS playlist parsing |
| `extractor/twitch.py` | `internal/twitch/auth.go` | OAuth token handling |
| `downloader/` | `internal/engine/downloader.go` | Segment download strategies |
| `downloader/` | `internal/engine/manifest.go` | DASH manifest parsing |

### ejs → Moombox
| ejs Component | Sidecar File | Fallback (Goja) | What It Covers |
|---------------|-------------|----------------|----------------|
| `preprocessPlayer`, `modifyPlayer`, `getSolutions`, `multiTry` (`solvers.ts`), `extract` and the pool matchers (`nsig.ts`), `setupNodes` (`setup.ts`) | `bgutil-sidecar/vendor/ejs/` (bundled via esbuild) | `internal/cipher/extractor.go` | The Go port: each function named after the ejs one it mirrors, on goja's parser and AST |
| `getFromPrepared` | `bgutil-sidecar/vendor/ejs/` (bundled via esbuild) | `internal/cipher/solver.go` | Runs the prepared player in a bare goja runtime, 10-slot LRU cache (`solverCacheSize`) |
| Upstream test pairs (`src/yt/solver/test/tests.ts`) | — | `internal/cipher/ejs_vectors.json`, `TestEjsPortVectors` in `internal/jsworker/vectors_test.go` | The port's gate, on the script worker's engine; `TestEjsVectors` beside it asks ejs itself; bodies from `.github/scripts/fetch-ejs-vector-players.sh` |

The sidecar runs ejs in V8 (Node.js). The `internal/cipher/` goja implementation is the fallback path when `use_sidecar = false` or the sidecar process is down. Vendored source pinned to commit SHA in `bgutil-sidecar/vendor/ejs/VERSION`.

### BgUtils → Moombox
| BgUtils Component | Sidecar | Fallback (Goja) | What It Covers |
|--------------------|---------|----------------|----------------|
| Challenge handling | `bgutils-js` npm dep in `bgutil-sidecar/` | `internal/bgutils/challenge.go` | Challenge descrambling |
| BotGuard runtime | `bgutils-js` npm dep in `bgutil-sidecar/` | `internal/bgutils/botguard.go` | Goja VM execution |
| Token minting | `bgutils-js` npm dep in `bgutil-sidecar/` | `internal/bgutils/webpo_minter.go` | PO token generation |

The sidecar uses `bgutils-js` (the consumable npm package from LuanRT/BgUtils) running in Node.js. The `internal/bgutils/` goja implementation is the fallback. npm pin in `bgutil-sidecar/package.json`.

## Analysis Workflow

### Step 0: Read the Ledger
Open `docs/spec/upstream-ports.md`. Take each repo's *Last reviewed* SHA as the start of the range, and re-check *Open upstream items*: upstream may have changed one since, or a later commit may make it urgent.

### Step 1: Pull Upstream
```bash
bash references/update-all.sh        # Summary of new commits per repo
bash references/update-all.sh --diff  # File-level diffs (limited to 500 lines per repo)
```

The script's "new commits" are only those since the local clone's last pull; if a run pulled without reviewing, they will not match the ledger's range. Its "since last review" line counts the commits after the ledger SHA and prints the command that lists them. Review that range, and run the command yourself when the line says the SHA was not found:

```bash
git -C references/yt-dlp log --oneline <last-reviewed-sha>..HEAD
```

A repo the script marks FETCH FAILED or PULL FAILED was not updated (offline, a diverged clone, a dirty tree); fix that before reading its range.

**No `references/` (cloud session, fresh machine):** clone the repos you need with `git clone --filter=blob:none <url>` from the ledger's table into a scratch directory (never into the repo), then run the same `log <sha>..HEAD`.

### Step 2: Triage yt-dlp Changes
Focus on: `yt_dlp/extractor/youtube/` (a package: `_video.py`, `_base.py`, `pot/`, `jsc/`), `yt_dlp/extractor/twitch.py`, `yt_dlp/networking/`, `yt_dlp/utils/`, `yt_dlp/downloader/`

**Priority:** Auth/cookie changes > format selection > extraction logic > download strategies

### Step 3: Triage ejs Changes
Focus on cipher algorithm changes, n-challenge solver updates, new transform functions.

**How cipher works:** ejs parses the player, drops the side-effect statements, finds the URL-builder function by AST shape and appends `_result.n` / `_result.sig`; the prepared player is then run and its two functions called. The sidecar runs ejs itself in V8; the goja fallback runs the Go port of the same steps (`internal/cipher/extractor.go`), so an ejs change is a change to both.

### Step 4: Triage BgUtils Changes
Focus on BotGuard script/protocol, PO token generation, challenge format, integrity token requirements.

### Step 5: Correlate Changes
Changes often cascade:
- **YouTube new challenge** → ejs updates cipher → yt-dlp updates extraction → port both
- **Auth flow changes** → yt-dlp updates cookies/auth → BgUtils may update PO token → port both
- **New format types** → yt-dlp adds extractor logic → may need new engine support

### Step 6: Prioritize
1. **Breaking** — extraction fails, auth broken, cipher outdated (port immediately)
2. **Security/auth** — cookie handling, token generation (port soon)
3. **Format/quality** — new resolutions, codecs (port when convenient)
4. **Optimization** — download strategies, retry logic (port if beneficial)

### Step 7: Update the Ledger
Before finishing, every time (a review that ports nothing still moves the SHAs), edit `docs/spec/upstream-ports.md`:

1. **Last review:** today's date. If anything was ported, the porting commit's hash, the upstream commit it ports, and the files it touched.
2. **Upstream repos:** set each repo's *Last reviewed* SHA and commit date to the HEAD you triaged (`git rev-parse HEAD`, `git log -1 --format=%cs`). Move a SHA only past commits you actually looked at.
3. **Vendored pins:** refresh them if ejs or bgutils-js was re-vendored.
4. **Open upstream items:** add every relevant commit you did not port, with its Moombox exposure and why it is waiting. Remove the ones now ported or rejected.
5. **Port log:** add one row per porting commit, newest first.
6. **Reviewed, no action:** replace the section with this review's skipped commits and a one-line reason for each.

Commit the ledger in the same commit as the port when there is one, or in a `docs(spec): upstream review <date>` commit when there is not. The porting commit's hash is not known until it is committed, so write the port first, then the ledger in a follow-up commit (or amend the ledger in, while that commit is still HEAD and unpushed). Run `go test ./internal/docs/` afterwards: the ledger is in the citation check, so a path or symbol it names must exist.

## Porting Considerations

- **Python → Go**: Translate dict comprehensions, regex groups, dynamic typing to idiomatic Go with proper error handling
- **Python regex**: Go `regexp` doesn't support lookahead/lookbehind — rewrite patterns
- **Goja VM constraints**: No WebAssembly, no native crypto — shimmed via `internal/goja/` (minimal DOM, TextEncoder, timers)
- **VM memory**: BotGuard and cipher VMs hold multi-MB JavaScript runtimes. A BotGuard minter is cleaned up when its token's TTL runs out (`internal/bgutils/pot_provider.go`). The cipher cache has no idle eviction (evaluated and declined): only the LRU cap bounds it. Cipher caps the LRU at 10 VMs (`solverCacheSize`, `internal/cipher/solver.go`) — ~30-50 MB each, so ~500 MB worst case. It was 3 until 2026-04; multi-channel monitoring routinely holds 4+ active player URLs and the smaller cap caused constant re-compiles.
- **No CGo**: All solutions must be pure Go

## Common Mistakes

- Trusting `update-all.sh`'s "new commits" (the pull delta) as the review range instead of the range from the ledger's *Last reviewed* SHA, which its "since last review" line reports
- Finishing a review without updating `docs/spec/upstream-ports.md`, or moving a SHA past a relevant commit without listing it under *Open upstream items*

- Porting yt-dlp cipher changes without checking ejs — ejs is often more current for cipher/n-challenge
- Ignoring BgUtils when yt-dlp auth changes — PO token flow may have changed too
- Translating Python regex directly — Go `regexp` doesn't support lookahead/lookbehind
- Not testing with both authenticated and unauthenticated flows after porting auth changes
- Re-vendoring ejs without porting the change to `internal/cipher/extractor.go` and moving `ejsPortVersion` (`TestEjsPortPinMatchesVendoredEjs` fails), or moving the pin without running `TestEjsPortVectors` over fetched bodies
- Forgetting to bump `bgutil-sidecar/vendor/ejs/VERSION` after re-vendoring ejs source files

## Vendored-Source Update Procedures

### Updating vendored ejs

```bash
# 1. Update upstream cache and inspect changes:
bash references/update-all.sh           # see what's new in references/ejs/
cd references/ejs && git log --oneline   # check current upstream HEAD

# 2. Re-vendor the source files matching `bgutil-sidecar/vendor/ejs/`:
cd D:/Git/Moombox
cp references/ejs/src/yt/solver/solvers.ts bgutil-sidecar/vendor/ejs/src/yt/solver/
cp references/ejs/src/yt/solver/nsig.ts    bgutil-sidecar/vendor/ejs/src/yt/solver/
cp references/ejs/src/yt/solver/setup.ts   bgutil-sidecar/vendor/ejs/src/yt/solver/
cp references/ejs/src/yt/solver/main.ts    bgutil-sidecar/vendor/ejs/src/yt/solver/
cp references/ejs/src/types.ts             bgutil-sidecar/vendor/ejs/src/
cp references/ejs/src/utils.ts             bgutil-sidecar/vendor/ejs/src/
cp references/ejs/LICENSE                  bgutil-sidecar/vendor/ejs/

# 3. Update the SHA pin:
(cd references/ejs && git rev-parse HEAD) > bgutil-sidecar/vendor/ejs/VERSION

# 4. Lockstep meriyah/astring versions if upstream changed them:
diff <(cd references/ejs && cat package.json) <(cat bgutil-sidecar/package.json)
# If meriyah or astring versions differ, update bgutil-sidecar/package.json
# to match exactly, then `cd bgutil-sidecar && npm install`.

# 5. Rebuild the sidecar:
cd bgutil-sidecar && node build.mjs

# 6. Port the same change into the Go port (internal/cipher/extractor.go),
#    move ejsPortVersion to the new VERSION, and add upstream's new test
#    pairs to internal/cipher/ejs_vectors.json (a node script can import
#    tests.ts directly and write the JSON; sig pairs are hex in tests.ts).

# 7. Run the cipher test suite and the port's gate over the vector bodies:
cd D:/Git/Moombox && go test -count=1 ./internal/cipher/...
bash .github/scripts/fetch-ejs-vector-players.sh main tv es6 tcl   # or no args for all, ~800 MB
go test -count=1 -timeout 30m -v -run TestEjsPortVectors ./internal/jsworker/
MOOMBOX_LIVE_CIPHER_TEST=1 go test -count=1 -timeout 180s -run "TestSidecarSolver" ./internal/cipher/...
#    TestSidecarSolverGojaParity compares the port with the sidecar's ejs on
#    every testdata fixture, for n and for signatures ('%' and the synthetic
#    sig-spec challenge included).
```

### Updating bgutils-js

```bash
# 1. Check upstream:
bash references/update-all.sh   # references/BgUtils gets pulled

# 2. Bump the npm pin:
# Edit bgutil-sidecar/package.json — change the bgutils-js version.
# Match upstream as closely as possible; pin exactly if upstream is
# pre-1.0 (current pin: see the ledger, docs/spec/upstream-ports.md).

cd bgutil-sidecar && npm install
cd .. && cd bgutil-sidecar && node build.mjs

# 3. Run BotGuard test suite:
cd D:/Git/Moombox && go test -count=1 ./internal/bgutils/...
# Live sidecar checks (all should pass; -run is an RE2 regex, so a bare |):
MOOMBOX_LIVE_BG_TEST=1 go test -count=1 -timeout 180s -run "TestSidecarLive|TestSidecarFallsBackOnDeath" ./internal/bgutils/...
# Live goja check, its own knob: EXPECTED TO FAIL while BotGuard's program
# aborts under goja's incomplete DOM stand-in (owner ruling RV-14). Run it when porting protocol changes into step 4.
MOOMBOX_LIVE_GOJA_TEST=1 go test -count=1 -timeout 180s -run TestBotGuardLive ./internal/bgutils/

# 4. Port equivalent changes to internal/bgutils/{botguard,webpo_client,
#    webpo_minter}.go if the BotGuard protocol changed. The goja
#    fallback path needs to track bgutils-js's protocol changes
#    independently of the sidecar's version pin.
```
