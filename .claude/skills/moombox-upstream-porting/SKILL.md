---
name: moombox-upstream-porting
description: Use when analyzing upstream changes from yt-dlp, ejs, or BgUtils references, when updating ejs, jsdom or the script engine, or when YouTube or Twitch extraction breaks — covers finding out what broke, change analysis, correlation, Go adaptation, the update procedures, and the docs/spec/upstream-ports.md ledger of where the last review left off (read first, update last)
---

# Upstream Porting

Moombox tracks upstream repos in `references/` (gitignored) for YouTube/Twitch extraction logic. When extraction breaks or upstream updates, follow this workflow.

**Start and finish with the ledger: `docs/spec/upstream-ports.md`.** It records the last upstream commit reviewed in each repo, the last Moombox commit that ported upstream work, the vendored pins, and the upstream items that were reviewed but left open. Read it before Step 1 so the review starts where the last one stopped, not where the local clone last pulled. Update it in Step 7 at the end of every review, including one that ports nothing. A cloud session has no clones in `references/`: the ledger's URLs and SHAs are how it finds what is new.

## When YouTube Breaks Something

YouTube can break three things, and each has a different upstream. Find out which one it is first:

| What | Moombox shows | Ask today's YouTube | Upstream |
|---|---|---|---|
| **Signatures and `n`:** the video player has a new shape | "YouTube signatures failing" | `bash .github/scripts/live-tests.sh cipher` | ejs |
| **PO tokens:** BotGuard, or what it wants to see | "YouTube tokens failing" | `bash .github/scripts/live-tests.sh --video <ID of a live video> tokens` | BgUtils, bgutil-ytdlp-pot-provider, jsdom |
| **Extraction:** the API, a client, a login | jobs fail with YouTube's own words, or formats are missing | `bash .github/scripts/live-tests.sh youtube` | yt-dlp |

Run each check once and work on from what it shows. On 2026-12-17 about a dozen runs in two hours brought YouTube's bot check on the owner's address (operations.md § Test Workflow).

- *Media links are refused (403), and there is no warning:* a signature or an `n` is wrong, a token is not accepted, or the links of one client need a token and Moombox sends none. Run all three checks, because each shows something else:
  - `youtube` fetches the beginning of a link, from a client that needs no token by our own list, and logs the client, the status and whether the link needed a solver. If it did and is refused, the signature or the `n` is wrong, or this client needs a token by now. `port-verify` does the same for every such client, and names the player of each.
  - `cipher` only compares the port with ejs and fetches no link. That the two agree does not make them right: on 2026-12-10 YouTube refused an `n` that was solved on the script of the player's other family (`internal/cipher/player_url.go`).
  - `tokens` shows whether YouTube accepts our tokens.

  A client that needs a token was the cause for web_creator (`e96ce68b`) and web_embedded (`96e79e46`). Compare yt-dlp's `GVS_PO_TOKEN_POLICY` (`extractor/youtube/_base.py`) with `GvsTokenRequired` (`internal/youtube/types.go`).
- *"YouTube helper failing":* the first two together. The cause is then most likely on that PC, where no script worker can be started. The lines with `[YouTubeHelper]` in the log say why.

**Signatures.** Moombox has two solvers, the Go port of ejs and behind it ejs itself. Each tries a player's main script first and then its tv script. The log says how far they got, and names the player.

- *A warning says that yt-dlp's solver is used.* Downloads work, and only the port has a gap. Mend it in `internal/cipher/extractor.go` and raise `ejsPortRevision`.
- *A warning says that nobody can solve the player.* Look for a repair, in this order:
  1. ejs has one, in a commit after our pin. Take it in by [the quick way](#the-quick-way).
  2. yt-dlp takes another script of that player (`_DEFAULT_PLAYER_JS_VARIANT_OVERRIDES` in its `_video.py`). That is one line in `variantOverrides` (`internal/cipher/player_url.go`).
  3. Nobody has one yet. Read the open issues and pull requests of [ejs](https://github.com/yt-dlp/ejs/issues) and [yt-dlp](https://github.com/yt-dlp/yt-dlp/issues); only read, never write there. Then mend the port ahead of ejs (`internal/cipher/extractor.go`) and raise `ejsPortRevision`. The port is asked first, so a release with that alone repairs Moombox. The player's script is at `https://www.youtube.com/s/player/<id>/player_ias.vflset/en_US/base.js`. If the ID in the log ends in `-tcl`, leave that out and take `player_ias_tcl.vflset`.

     At the end run `TestEjsPortVectors` over fetched players (step 4 of [the proper way](#the-proper-way)), and then the check `youtube`. ejs cannot confirm the answer here, so only a link that YouTube serves shows that it is right. A wrong answer is worse than none: formats that nobody can solve are left out, but a wrong answer makes links that are refused. Note the change in the ledger as an open item, because the repair that ejs gets later can be another one.

**Tokens.** The live test names the step that failed.

- *The homepage cannot be read, or its challenge is refused:* `internal/botguard/page.go` reads the page, and `internal/botguard/rule.go` decides which script may run. The reason names a refused host. Read security.md § Script from the Network before you let another one in.
- *BotGuard fails on the page:* the page is not good enough any more. See what bgutil-ytdlp-pot-provider has changed on its page, and try a [newer jsdom](#updating-jsdom).
- *No integrity token comes:* the two routes to one are in `internal/potoken/routes.go`.
- *YouTube does not accept the token:* every step worked, and still YouTube does not believe the page. No code of ours can tell why. The issues of the provider and of BgUtils are the best source.

A repair reaches users with the next release, and the owner decides when that is.

## Upstream Sources

| Repo | Tracks | Here |
|------|--------|---------|
| **yt-dlp** | YouTube extraction, format selection, auth, HLS/DASH, Twitch extractor | `internal/youtube/`, `internal/twitch/`, `internal/engine/` |
| **ejs** | YouTube signature cipher, n-challenge solving | twice: unchanged in `jspage/vendor/ejs/`, and ported to Go in `internal/cipher/extractor.go` |
| **BgUtils**, bgutil-ytdlp-pot-provider | BotGuard protocol, PO token generation | our own code follows them: `internal/potoken/`, `internal/botguard/`, `internal/jsworker/page/` |
| **jsdom** | the page that BotGuard runs on | `jspage/package.json` |
| **QuickJS**, as `modernc.org/libquickjs` | the engine that all of these scripts run on | `go.mod`, `internal/jsengine/` |

Supporting repos: `moonarchive` (segment strategies), `chatterino7` (Twitch chat/emotes), `moombox` (original Python version).

YouTube's scripts run in the *script worker*, one more process of Moombox (`internal/jshost` starts it, `internal/jsworker` is what it does). jsdom and ejs come compiled in `internal/jsassets`, and `jspage/` builds those files (`jspage/README.md`). That takes Node; building Moombox does not. All versions are in upstream-ports.md § Vendored pins.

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
| `extractor/youtube/_base.py` (`GVS_PO_TOKEN_POLICY` in `INNERTUBE_CLIENTS`) | `GvsTokenRequired` and `GvsTokenMandatory` in `internal/youtube/types.go` | The clients whose media links need a PO token |
| `extractor/youtube/_base.py` (SAPISID hash), `cookies.py` | `internal/youtube/auth.go` | Cookie auth: the SAPISID authorization header |
| `extractor/youtube/pot/` | `internal/youtube/pot_binding.go`, `internal/bgutils/pot_provider.go` | What a PO token is made for, and how long it is kept |
| `extractor/youtube/jsc/` | `internal/cipher/` | How ejs is asked (what ejs does is in the next table) |
| `extractor/twitch.py` | `internal/twitch/api.go` | GQL API, stream/VOD info |
| `extractor/twitch.py` | `internal/twitch/hls.go` | HLS playlist parsing |
| `extractor/twitch.py` | `internal/twitch/auth.go` | OAuth token handling |
| `downloader/` | `internal/engine/downloader.go` | Segment download strategies |
| `downloader/` | `internal/engine/manifest.go` | DASH manifest parsing |

### ejs → Moombox
| ejs Component | The Go port | What It Covers |
|---------------|-------------|----------------|
| `preprocessPlayer`, `modifyPlayer`, `getSolutions`, `multiTry` (`solvers.ts`), `extract` and the pool matchers (`nsig.ts`), `setupNodes` (`setup.ts`) | `internal/cipher/extractor.go` | Prepares a player: each function names the ejs one it mirrors, on goja's parser and syntax tree |
| `getFromPrepared` (`solvers.ts`) | `compilePlayer` in `internal/jsworker/players.go` | Has the prepared player answer. This half of ejs is not in the program, so ours serves both solvers |
| Upstream test pairs (`src/yt/solver/test/tests.ts`) | `internal/cipher/ejs_vectors.json`, `TestEjsPortVectors` in `internal/jsworker/vectors_test.go` | The port's gate. `TestEjsVectors` beside it asks ejs itself |

### BgUtils → Moombox
The table is in upstream-ports.md § Vendored pins ("What of BgUtils is still ours"). See [Following BgUtils](#following-bgutils).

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

**No clones yet (cloud session, worktree, fresh machine):** the script makes all seven first, more than 100 MB. If you need only one or two, clone them with `git clone --filter=blob:none <url>` from the ledger's table into a scratch directory (never into the repo), then run the same `log <sha>..HEAD`.

### Step 2: Triage yt-dlp Changes
Focus on: `yt_dlp/extractor/youtube/` (a package: `_video.py`, `_base.py`, `pot/`, `jsc/`), `yt_dlp/extractor/twitch.py`, `yt_dlp/networking/`, `yt_dlp/utils/`, `yt_dlp/downloader/`

**Priority:** Auth/cookie changes > format selection > extraction logic > download strategies

### Step 3: Triage ejs Changes
Focus on `src/yt/solver/` and `src/utils.ts`: how the player is matched, taken apart and put together again. Changes to CI and packaging need nothing here, and new test pairs come in with the port.

**How cipher works:** ejs parses the player, drops the side-effect statements, finds the URL-builder function by AST shape and appends `_result.n` / `_result.sig`; the prepared player is then run and its two functions called. The Go port does the same steps, so an ejs change is a change to both: see [Updating vendored ejs](#updating-vendored-ejs).

### Step 4: Triage BgUtils Changes
Focus on how BotGuard is called, the request for an integrity token (address, headers, User-Agent), and in bgutil-ytdlp-pot-provider on the page and on where the challenge comes from. What of it we follow is in upstream-ports.md § Vendored pins.

Look at the script engine in every review as well, because no service reports its flaws. How is in upstream-ports.md § The script engine's open flaws.

### Step 5: Correlate Changes
Changes often cascade:
- **YouTube new player** → ejs updates its solver → yt-dlp updates its pin of ejs, or asks for another script of that player → take in both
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
3. **Vendored pins:** refresh them if ejs, the port, jsdom or the engine moved, and *The script engine's open flaws* with them.
4. **Open upstream items:** add every relevant commit you did not port, with its Moombox exposure and why it is waiting. Remove the ones now ported or rejected.
5. **Port log:** add one row per porting commit, newest first.
6. **Reviewed, no action:** replace the section with this review's skipped commits and a one-line reason for each.

Commit the ledger in the same commit as the port when there is one, or in a `docs(spec): upstream review <date>` commit when there is not. The porting commit's hash is not known until it is committed, so write the port first, then the ledger in a follow-up commit (or amend the ledger in, while that commit is still HEAD and unpushed). Run `go test ./internal/docs/` afterwards: the ledger is in the citation check, so a path or symbol it names must exist.

## Porting Considerations

- **Python → Go**: Translate dict comprehensions, regex groups, dynamic typing to idiomatic Go with proper error handling
- **Python regex**: Go `regexp` doesn't support lookahead/lookbehind — rewrite patterns
- **Script engine:** it knows the language and nothing else, no timers, no `URL`, no modules of Node. What a page has beyond that is in `internal/jsworker/page/host.js` and `jspage/bundle/stubs`.
- **Never parse a player in the main program:** the port's parser can be made to take gigabytes. It runs in the script worker, whose memory is limited.
- **No CGo**: All solutions must be pure Go

## Common Mistakes

- Trusting `update-all.sh`'s "new commits" (the pull delta) as the review range instead of the range from the ledger's *Last reviewed* SHA, which its "since last review" line reports
- Finishing a review without updating `docs/spec/upstream-ports.md`, or moving a SHA past a relevant commit without listing it under *Open upstream items*
- Porting yt-dlp cipher changes without checking ejs — ejs is often more current for cipher/n-challenge
- Ignoring BgUtils when yt-dlp auth changes — PO token flow may have changed too
- Translating Python regex directly — Go `regexp` doesn't support lookahead/lookbehind
- Not testing with both authenticated and unauthenticated flows after porting auth changes
- Changing the vendored ejs by hand. It is upstream's, unchanged; what we add to it is `jspage/bundle/ejs.js`
- Moving `ejsPortVersion` without running `TestEjsPortVectors` over fetched players: with one player at hand it passes, too
- Changing something in `jspage/` without building it. `go test ./internal/jsassets/` fails then
- Changing the text in `compilePlayer` without raising `PlayerFormat` (`internal/jsworker/wire/requests.go`), or the messages without raising their number (`internal/jsworker/wire/frame.go`). These two are raised by hand. Without that, players from before the change, or a worker of another release, pass for the new kind

## Update Procedures

### Updating vendored ejs

The Go port answers first, because it is ten times as fast. ejs answers what the port cannot. So a new ejs can go in at once, and the port can follow in its own time.

#### The quick way

For the day when YouTube has broken the player and upstream has repaired ejs:

```bash
# In the root of the repository. In a worktree the first line clones the repositories (more than 100 MB)
bash references/update-all.sh
git -C references/ejs log --oneline "$(cat jspage/vendor/ejs/VERSION)..origin/main"
new=$(git -C references/ejs rev-parse origin/main)      # or the commit that you want

# 1. Take over its files and its commit
for f in $(git ls-files jspage/vendor/ejs | grep -v '/VERSION$'); do
  git -C references/ejs show "$new:${f#jspage/vendor/ejs/}" > "$f"
done
echo "$new" > jspage/vendor/ejs/VERSION

# 2. Are its meriyah and astring ours? If not, set them in jspage/package.json,
#    and run `npm install --ignore-scripts` there
git -C references/ejs show "$new:package.json" | grep -E '"(astring|meriyah)"'
grep -E '"(astring|meriyah)"' jspage/package.json

# 3. Build the files that ship (Node 22 or later, and Go; on Windows set GOTMPDIR first)
(cd jspage && npm ci --ignore-scripts && node build.mjs && npm test)

# 4. The port has not followed yet: say so, and why
printf '%s\n%s\n' "$new" "<what upstream has repaired>" > internal/cipher/ejs_ahead.txt

# 5. Check
go test ./internal/cipher/ ./internal/js...
bash .github/scripts/live-tests.sh cipher    # does ejs solve today's player?
bash .github/scripts/live-tests.sh youtube   # does YouTube serve a link with its answer?
```

- If the build cannot find an import, upstream has a new file. Take it over as well. A file that is empty now is one that upstream no longer has: delete it.
- `cipher` has the port and ejs solve today's player. What counts now is that ejs does; the port still fails.
- If ejs still cannot do it, look where upstream's repair is. Of ejs the program has only `preprocessPlayer`, the half that prepares a player. A repair in `getFromPrepared` or in `main.ts` has to go into our own `compilePlayer` (`internal/jsworker/players.go`), and `PlayerFormat` (`internal/jsworker/wire/requests.go`) goes up with it.
- If the port does not fail but answers wrongly, `youtube` is refused although the new ejs is right, because the port is asked first. Only the running program asks ejs for a second opinion, a minute after the first refused link, and goes on with ejs if the two differ. So mend the port before the release, or accept that each new player begins with refused links.
- Commit all that has changed: `jspage/`, `internal/jsassets/`, the note, and the ledger with the new pin and an open item for the port.

#### The proper way

1. See what has changed since the version that the port mirrors: `git -C references/ejs diff <ejsPortVersion> <new> -- src`. Port it to `internal/cipher/extractor.go`.
2. Set `ejsPortVersion` to the new commit and `ejsPortRevision` to 1. Players that the old port prepared are then prepared again.
3. Add upstream's new test pairs to `internal/cipher/ejs_vectors.json`. A Node script can import `tests.ts` and write the JSON; signatures are in hex there.
4. Pass the gate on real players, and look at today's:

   ```bash
   bash .github/scripts/fetch-ejs-vector-players.sh main tv es6 tcl    # with no names all of them, which is a lot
   go test -count=1 -timeout 30m -v -run TestEjsPortVectors ./internal/jsworker/
   bash .github/scripts/live-tests.sh cipher
   ```

5. Delete the note `ejs_ahead.txt`, if there is one. `go test ./internal/cipher/` asks for that.

### Updating jsdom

1. Set its version in `jspage/package.json`, exact, and run `npm install --ignore-scripts` in `jspage/`. A pull request by Dependabot has done this much and no more: do the rest on its branch.
2. In `jspage/`: `npm ci --ignore-scripts && node build.mjs && npm test`. A build that stops says what is missing, and `jspage/README.md` says what to do about it ("When the build stops").
3. `go test ./internal/js...`
4. Prove it: `bash .github/scripts/live-tests.sh --video <ID of a live video> tokens` makes tokens and shows whether YouTube accepts them. Nothing else shows whether the page is still good enough.

   Saved challenges, if the owner has kept them, show within a minute and without the network whether a change of ours broke something: `MOOMBOX_BOTGUARD_POOL=<main checkout>/.superpowers/botguard-challenges go test ./internal/jsworker/`. The folder may not be there. They are from December 2026 and say nothing about today's BotGuard. They hold the owner's address: never print, copy or share them.
5. Commit `jspage/` and `internal/jsassets/` together, and the ledger with the new pin.

### Updating the engine

1. See which `modernc.org/libc` the new version wants, before you take it:

   ```bash
   go list -m -versions modernc.org/libquickjs
   grep 'modernc.org/libc ' "$(go list -m -f '{{.GoMod}}' modernc.org/libquickjs@<version>)"
   ```

   If that is newer than ours, stop: SQLite decides libc, so the engine waits for SQLite (upstream-ports.md § Vendored pins). `go get` would raise libc without a word, and CI fails then.
2. `go get modernc.org/libquickjs@<version> && go mod tidy`
3. Set `Version` in `internal/jsengine/engine.go`. Compiled players are good for one engine only. They carry this name, so those of the old engine count as missing.
4. Build and prove it as for jsdom, steps 2 to 4. Run `TestEjsPortVectors` over fetched players, too.
5. If the new engine has `Intl` (`typeof Intl`), a page shows more of its time zone than before. Then prove it once more in the zone that a container has: `TZ=UTC bash .github/scripts/live-tests.sh --video <ID of a live video> tokens`. Tokens from Node, which has `Intl`, were refused there.
6. Update the ledger: the pin, and *The script engine's open flaws*.

### Other updates that reach the scripts

- **esbuild** (`jspage/package.json`) puts the page's script together, so a new one changes the page. It needs all that a new jsdom needs, steps 2 to 5 there. Dependabot proposes it, too.
- **`modernc.org/sqlite`** brings the engine a new libc. Set `modernc.org/libc` to the version that it names. If that is past 1.82.9, scripts on Windows are an hour off in summer, and CI does not notice, because it runs in UTC. `go test ./internal/jsengine/` does, on a Windows PC whose zone has summer time. Then either SQLite waits, and its own fixes with it, or the engine gets a private copy of its modules with the old libc (the end of upstream-ports.md § The script engine's open flaws). A new libc can also change what the engine calculates, so run `bash .github/scripts/live-tests.sh --video <ID of a live video> tokens` once in any case.
- **`github.com/dop251/goja`** is the parser of the Go port. Run `TestEjsPortVectors` over fetched players, as in step 4 of [the proper way](#the-proper-way).

### Following BgUtils

Moombox takes no package of it. Port a change by hand to the file that the ledger names, then prove it as in [Updating jsdom](#updating-jsdom), step 4. How BotGuard is called, and with what headers Google is asked, is part of what YouTube judges. So a small change can spoil every token, and only the live check shows it.

## What Checks What

| Command | Shows | Needs |
|---|---|---|
| `go test ./internal/cipher/` | the port mirrors the vendored ejs, or a note says why not | nothing |
| `go test ./internal/jsassets/` | the compiled files are made from what is in `jspage/` | nothing |
| `go test ./internal/jsworker/` | ejs and the port prepare a real player, and its answers are right | for the player: `bash .github/scripts/fetch-cipher-fixture.sh` |
| `npm test` in `jspage/` | the build works, and stops when something is missing | `npm ci --ignore-scripts` there, and Go |
| `go test -count=1 -timeout 30m -v -run TestEjsPortVectors ./internal/jsworker/` | the port gives upstream's answers for every player at hand | the players, by `fetch-ejs-vector-players.sh` |
| `MOOMBOX_EJS_VECTORS_ALL=1 go test -count=1 -timeout 30m -v -run TestEjsVectors ./internal/jsworker/` | ejs itself does, on our engine | the same, and about 10 s for each |
| `MOOMBOX_BOTGUARD_POOL=<folder> go test ./internal/jsworker/` | our page still does what it did in December 2026 | the saved challenges, if there are any ([Updating jsdom](#updating-jsdom), step 4) |
| `bash .github/scripts/live-tests.sh --video <ID of a live video> tokens` | YouTube accepts our tokens, by both routes | the network, signed out |
| `bash .github/scripts/live-tests.sh cipher` | the port and ejs solve today's player, and agree. YouTube is not asked whether they are right | the network |
| `bash .github/scripts/live-tests.sh youtube` | extraction works today, and YouTube serves a link with our signature and `n` | the network, and the owner's session |
| `bash .github/scripts/live-tests.sh twitch` | extraction from Twitch works today | the same |
| `bash .github/scripts/live-tests.sh port-verify` | every client that is asked still answers, and serves a link if it needs no token; run it once after a client port | the same, and FFmpeg |
| `bash .github/scripts/local-gate.sh` | what CI's lint job checks, the libc pin among it | about a minute |
| `go test ./internal/docs/` | what the ledger and this skill name exists | nothing |
