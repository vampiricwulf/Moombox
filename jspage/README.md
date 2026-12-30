# The page project

Moombox runs two scripts of its own for YouTube:

- **the page** that Google's BotGuard runs in, which is [jsdom](https://github.com/jsdom/jsdom),
- **the solver**, the half of yt-dlp's [ejs](https://github.com/yt-dlp/ejs) that prepares a player.

This folder turns both into the compiled files in `internal/jsassets`. They are committed, so building Moombox needs neither this folder nor Node. Only an update of jsdom, ejs or the script engine does.

## The one command

```bash
npm ci --ignore-scripts && node build.mjs
```

It needs Node 22 or later, and Go. On Windows, set `GOTMPDIR` first, as `CLAUDE.md` says for `go test`.

It writes these files. Commit them all:

- `page.qbc.gz` and `ejs.qbc.gz` in `internal/jsassets`: the scripts, compiled.
- `manifest.json` in the same folder: what they were made from.
- `THIRD-PARTY-NOTICES.txt`: the licences of everything in the scripts, and of the engine's parts from modernc.org.

The same sources give the same files on every system. If something in here changes and the command was not run, `go test ./internal/jsassets/` fails and says so.

## Updating

After every update, run `npm test` in this folder and `go test ./internal/js...` in the one above. A library that is bundled has to stand under `dependencies` in `package.json`, or the weekly audit does not see it.

### jsdom

1. Set its version in `package.json`, exact. Run `npm install --ignore-scripts` for the lock file.
2. Run the command. If it stops, see [below](#when-the-build-stops).
3. Prove it: `bash .github/scripts/live-tests.sh --video <ID of a live video> tokens` makes tokens and checks that YouTube accepts them. Nothing else shows whether the page is still good enough.

   Saved BotGuard challenges, if the owner has kept them, show before that and without the network whether the update broke something: `MOOMBOX_BOTGUARD_POOL=<main checkout>/.superpowers/botguard-challenges go test ./internal/jsworker/`. They are from December 2026 and say nothing about today's BotGuard. They hold the owner's address: never print, copy or share them.

### ejs

1. Take over its files, its commit for `VERSION`, and its versions of `meriyah` and `astring`, as described in [Updating vendored ejs](../.claude/skills/moombox-upstream-porting/SKILL.md#updating-vendored-ejs). `bundle/build-ejs.mjs` names the folder.
2. Run the command.
3. Run `go test ./internal/cipher/`. `TestEjsPortPinMatchesVendoredEjs` fails until the Go port of ejs has the same change. If the new ejs has to ship before that, write `internal/cipher/ejs_ahead.txt`: the new commit on the first line, the reason below it.

`bundle/ejs.js` is all that we add to ejs.

### The engine

1. Set `modernc.org/libquickjs` in `go.mod`, and `Version` in `internal/jsengine`. `modernc.org/libc` has to stay at the version that `modernc.org/sqlite` names, which CI checks. An engine that wants a newer one has to wait for SQLite.
2. Run the command. Compiled code is good for one version of the engine only, and the engine does not check.
3. Prove it as you would a new jsdom.

## Stubs: what stands in for Node

The engine knows the language and nothing else: no modules of Node, no `URL`, no timers. jsdom expects all of them. For each module of Node that it asks for, `bundle/stubs` has a file of that name; only `node:util/types` shares one with `node:util`. Two packages are replaced in the same way: `undici`, jsdom's way to the network, and `@napi-rs/canvas`.

Most stubs are thin, because the page loads nothing, reads no file and runs no `<script>`. They refuse, or merely exist. Those that do some work are `events.js` and `stream.js`, through which the HTML parser gets its text, and `buffer.js`, `crypto.js` and `util.js`. A few offer more than this version of jsdom takes.

`_globals.js` and `_url.js` hold the names that Node has on its global object, such as `process` and `setTimeout`. The build ties them to jsdom inside the bundle, so a script on the page does not see them. What the bundle cannot do by itself it takes from `globalThis.__host`. The worker's `host.js` defines that before the page runs, with:

- `setTimeout`, `clearTimeout`, `setInterval`, `clearInterval`, `queueMicrotask`
- `TextEncoder`, `TextDecoder`, `atob`, `btoa`, `performance`, `console`
- `randomBytes(n)`, which returns a `Uint8Array`, and `randomUUID()`

## When the build stops

It stops rather than make a script that fails when BotGuard gets to the wrong place.

**`node:dns is a module of Node and has no stub`.** The message names the file that asks. See what that does with the module, and add `bundle/stubs/dns.js` with the members that it uses. If the page never calls them, let them throw. If they run while jsdom loads, return something that lets it go on. If the file belongs to a package that the page has no use for, cut the package instead: with a small file in `bundle/cuts` that has the same exports, and a line in `bundle/cuts.mjs`.

**`nobody provides what the script needs`.** It would be `undefined`.

- A name by itself, such as `structuredClone`, is a global one that the engine does not have. Add it to `bundle/stubs/_globals.js`, or for the solver to `bundle/ejs.js`. `grep -rlw structuredClone node_modules` finds who reads it.
- `node:crypto webcrypto, in node_modules/…` is a member that our file for the module lacks. Add it there.
- If no script on the page gets that far, add the line to `exceptions` in `bundle/build-jsdom.mjs`, without the file and with the reason.

**A warning of esbuild.** Most of them say that something will not work when it runs. Look at the place that it shows.

**`run npm ci --ignore-scripts first`.** `node_modules` is not what `package-lock.json` names.

The build does not see everything: not the methods of an object, such as a stream; not the members of the names in `_globals.js`, such as `process`; not what becomes of a module that a file hands on to another; and not a name that is read as `globalThis.name`, which is how code asks when it can do without. The proof above is for the rest.

**A test says that nothing asks for a stub or a cut.** First see whether the package asks by another name now: `./multi-byte.encodings.cjs`, for example, is a file inside `@exodus/bytes`, which may rename it. Then change the name in `bundle/cuts.mjs`, or the page gets what was cut. Only if nothing takes its place, delete the file, and for a cut its line.

## Cuts: what is left out

Four parts of jsdom's packages are replaced by the small files in `bundle/cuts`. The page loads a third faster for it and takes 4 MB less.

That is safe because BotGuard uses none of them: not in any of the saved challenges, and its answers were the same with the cuts as without. A script that does use one finds this:

| Cut | Package | What is different |
|---|---|---|
| numbers | `decimal.js` | An `<input>` with steps, from numbers to dates, counts with 12 digits. A date and time with milliseconds loses its last digit. |
| xml | `saxes`, `character-entities` | Every XML text counts as broken. HTML has a parser of its own. |
| domains | `tldts`, `tr46` | A cookie can be set for the last two labels of a host name, or for three as in `example.co.uk`. That is right for `www.youtube.com`, the page's address. A host name beyond ASCII is invalid. |
| encodings | the character tables in `@exodus/bytes` | Decoding GBK, GB18030, Big5, EUC-JP, ISO-2022-JP, Shift_JIS or EUC-KR throws. |

## What the build must keep

- **One `"use strict"` for the whole page.** The engine copies the rest of the script for every function that has its own, and each of jsdom's modules does. `build-jsdom.mjs` removes them all, puts one at the top, and refuses a script with more.
- **No text of functions in the compiled files,** which `tools/jspage-compile` sees to. With it the page would be four times the size.
- **The names of classes,** because a script on the page can read them.
