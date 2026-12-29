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
- `THIRD-PARTY-NOTICES.txt`: the licences of everything in the scripts and in the engine.

The same sources give the same files on every system. If something in here changes and the command was not run, `go test ./internal/jsassets/` fails and says so.

## Updating

Make the change and run the command. Then run `npm test` in this folder and `go test ./internal/js...` in the one above.

| Update | Change |
|---|---|
| jsdom | Its version in `package.json`, exact. Then `npm install --ignore-scripts` for the lock file. |
| ejs | The vendored files (`build.mjs` names the folder), with the commit in `VERSION`. `meriyah` and `astring` in `package.json` must have the versions that ejs's own `package.json` names. |
| The engine | `modernc.org/libquickjs` in `go.mod`, and `Version` in `internal/jsengine`. Compiled code is good for one version of the engine only, and the engine does not check. |

`bundle/ejs.js` is all that we add to ejs. It also supplies `structuredClone`, which meriyah calls and the engine lacks.

## Stubs: what stands in for Node

The engine knows the language and nothing else: no modules of Node, no `URL`, no timers. jsdom expects all of them. For each module of Node that it asks for, `bundle/stubs` has a file of that name. Two packages are replaced in the same way: `undici`, jsdom's way to the network, and `@napi-rs/canvas`.

Most stubs are thin, because the page loads nothing, reads no file and runs no `<script>`. They refuse, or merely exist. Those that do some work are `events.js` and `stream.js`, through which the HTML parser gets its text, and `buffer.js`, `crypto.js` and `util.js`. A few offer more than this version of jsdom takes.

`_globals.js` and `_url.js` hold the names that Node has on its global object, such as `process` and `setTimeout`. The build ties them to jsdom inside the bundle, so a script on the page does not see them. What the bundle cannot do by itself it takes from `globalThis.__host`. The worker's `host.js` defines that before the page runs, with:

- `setTimeout`, `clearTimeout`, `setInterval`, `clearInterval`, `queueMicrotask`
- `TextEncoder`, `TextDecoder`, `atob`, `btoa`, `performance`, `console`
- `randomBytes(n)`, which returns a `Uint8Array`, and `randomUUID()`

### When the build stops at a module without a stub

```
node_modules/jsdom/lib/api.js:2:19: ERROR: [plugin: replace] node:dns is a module of Node and has no stub in bundle/stubs: see README.md
```

1. Open the file that the message names, and see what it does with the module.
2. Add `bundle/stubs/dns.js` with the members that it uses. If the page never calls them, let them throw. If they run while jsdom loads, return something that lets it go on.
3. If the file belongs to a package that the page has no use for, cut the package instead: with a small file in `bundle/cuts` that has the same exports, and a line in `bundle/cuts.mjs`.

The build cannot see a new member of a module that has a stub already. It would be `undefined`, and fail only when a script gets that far. So compare what jsdom takes from Node before and after the update:

```bash
grep -rnE 'require\("(node:|undici)' node_modules/jsdom/lib
```

### When a test says that nothing asks for a stub or a cut

jsdom no longer uses it. Delete the file, and for a cut its line in `bundle/cuts.mjs`.

## Cuts: what is left out

Four parts of jsdom's packages are replaced by the small files in `bundle/cuts`. The page loads a third faster for it and takes 4 MB less, and BotGuard gave the same answers with the cuts as without.

| Cut | Package | What works differently | Why the page does not need it |
|---|---|---|---|
| numbers | `decimal.js` | The steps of `<input type=number>` are ordinary numbers, rounded to 12 digits. | It has no such field. |
| xml | `saxes`, `character-entities` | Every XML text counts as broken. | It is HTML, which has a parser of its own. |
| domains | `tldts`, `tr46` | A cookie's domain is the last two labels of the host name, or three as in `example.co.uk`. A host name beyond ASCII is invalid. | Its address is `www.youtube.com`. |
| encodings | the character tables in `@exodus/bytes` | Decoding GBK, GB18030, Big5, EUC-JP, ISO-2022-JP, Shift_JIS or EUC-KR throws. | It is UTF-8. |

## What the build must keep

- **One `"use strict"` for the whole page.** The engine copies the rest of the script for every function that has its own, and each of jsdom's modules does. `build-jsdom.mjs` removes them all, puts one at the top, and refuses a script with more.
- **No text of functions in the compiled files,** which `tools/jspage-compile` sees to. With it the page would be four times the size.
- **The names of classes,** because a script on the page can read them.
