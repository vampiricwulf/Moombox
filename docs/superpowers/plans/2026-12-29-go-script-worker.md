# The Go Script Worker Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Moombox makes YouTube tokens and solves signatures with a hidden copy of itself that runs only while a script has to run. Node, the goja solver and the goja token code are gone.

**Architecture:** A worker mode of the `moombox` executable runs scripts on QuickJS (translated to Go) and answers over stdin and stdout. The daemon starts it on demand (`internal/jshost`), makes every network request, keeps every file and decides. The solver (`internal/cipher`), the token maker (`internal/potoken`) and the watch that notices failures (`internal/ythelper`) sit on top.

**Tech Stack:** Go 1.27.5 without CGo; `modernc.org/libquickjs` v0.14.0 on `modernc.org/libc` v1.80.1; goja's parser only; jsdom 31.3.0, esbuild 0.28.2 and yt-dlp's ejs at build time only; `testing/synctest`.

**Spec:** `docs/superpowers/specs/2026-12-28-go-script-worker-design.md`, approved 2026-12-29. Its numbers and calls are binding. Where this plan or a file list disagrees with it, the spec wins.

## Global Constraints

- Windows x64, Linux x64 and Linux arm64 all build with `CGO_ENABLED=0`. `modernc.org/libc` stays at v1.80.1, the version SQLite pins (CI checks this), and `modernc.org/libquickjs` at v0.14.0.
- The worker opens no network connection and no file and reads no settings. Script from the network never runs in the main program.
- An idle worker is never reported, logged above Debug or treated as a fault. Nothing starts a worker except work and the checks of Task 14.
- Exit codes, the update's file swap and the launcher do not change.
- Every number, name and text in the spec is used exactly: 30 s idle, 128 and 256 MB, the step limits, the waiting rule, 2 h / one minute / 10 min for homepage data, and the table of warnings.
- Log lines never hold a token, an integrity token, a page challenge, visitor data, an address or a media URL. A player ID and counts are fine.
- CLAUDE.md applies in full. In particular: the anonymous logger interface, inline panic recovery in every goroutine, no FSM framework, one Go rule per derived state with a shared fixture for its JavaScript mirror, and documentation before the branch merges (Task 17). A task that deletes a file or a setting fixes in its own commit whatever `go test ./internal/docs/` then reports.
- Tests check behaviour. No test restates a constant or checks that a word appears in a source file (owner ruling R-P1), except the existing pin tests this plan names.
- Time in tests comes from `testing/synctest` wherever no real process is involved.
- `go vet ./...` stays clean. To turn an address of C memory into a pointer, use `*(*unsafe.Pointer)(unsafe.Pointer(&addr))`.
- Tests that load the page skip under `-race` (it is about 30 times slower there). Use a `raceEnabled` constant from build-tagged test files, as `internal/tui` does.
- The prototype is reference material, not approved code: `git show research/token-runtime:<path>`. Each task writes its code anew, test first.
- Third-party code: QuickJS (MIT), `modernc.org` (BSD-3), jsdom and ejs only. TubeHaus, YMusicV4 and the yt-dlp forks are GPL or AGPL: never copy from them.
- The spec and this plan are committed on `main` first. Work then happens on branch `feat/go-script-worker`, made with `bash .github/scripts/new-worktree.sh feat/go-script-worker`. On Windows set `GOTMPDIR` as CLAUDE.md says, and run one `go test ./...` at a time.
- The branch merges to `main` once, after Task 17, with `local-gate.sh --full` green. Pushing, tagging and releasing are the owner's.

## Review Focus

1. **Many jobs asking at the same moment**, as after a restart with ten recordings: one worker, one homepage load and one token run serve them all. (Tasks 5 and 10)
2. **A PC that slept for hours:** homepage data is judged by the clock on the wall, so data from before the sleep is not taken for fresh. (Task 10)
3. **No usable cache folder**, as in a read-only container: solving works, nothing is kept on disk, and nothing is logged above Debug more than once. (Tasks 6 and 7)
4. **An install path with spaces and letters like ü:** the worker starts. (Task 5)
5. **Two Moombox versions on one PC sharing the cache folder:** neither deletes or uses the other's compiled players. (Task 6)

## File structure

| New | What it is responsible for |
|---|---|
| `internal/jsengine/` | One QuickJS engine: run, limit, stop, compile, load compiled code |
| `jspage/` | The npm project that bundles jsdom and ejs. Only for people who update them |
| `tools/jspage-compile/` | Compiles both bundles and writes the committed results |
| `internal/jsassets/` | The committed results and the record of what they were built from |
| `internal/jsworker/` | The worker's side: page, players, request loop |
| `internal/jsworker/wire/` | Messages and limits both sides share |
| `internal/jshost/` | Moombox's side: start, route, limit, end the worker |
| `internal/botguard/` | Reading YouTube's homepage, and the rule for which script may be fetched |
| `internal/potoken/` | Making tokens: homepage data, routes, reuse |
| `internal/cipher/` | Gains `player_body.go`, `compiled_store.go`, `worker_solver.go`, `second_opinion.go`; loses its sidecar and goja halves |
| `internal/ythelper/` | Notices when tokens or signatures keep failing |
| `cmd/moombox/youtube_helper.go`, `helper_alerts.go` | Wiring, the checks, the webhooks |

---

### Task 1: The engine

**Files:** Create `internal/jsengine/engine.go`, `compile.go`, `engine_test.go`. Modify `go.mod`, `go.sum`.

**Interfaces — Produces:**

```go
const Version = "libquickjs v0.14.0" // compiled code is good for this engine only

var (
	ErrStopped = errors.New("the script was stopped at its time limit")
	ErrMemory  = errors.New("the script reached its memory limit")
)

type Engine struct{ /* ... */ } // one goroutine at a time; only Stop may come from another

func New(memoryLimit int) (*Engine, error)
func (e *Engine) Close()
func (e *Engine) SetLimit(d time.Duration)              // for every later call; 0 means none
func (e *Engine) Stop()                                 // the running call ends with ErrStopped
func (e *Engine) Eval(src string) (string, error)       // String(result)
func (e *Engine) RunJobs() error                        // promise jobs, until none is left
func (e *Engine) Define(name string, fn func(arg string) string) error
func (e *Engine) RunCompiled(r io.Reader, size int) error

type Strip int
const (
	KeepSource  Strip = 0
	StripSource Strip = 1
	StripAll    Strip = 3
)
func Compile(src string, strip Strip) ([]byte, error) // always in an engine of its own
```

- [ ] **Step 1: Write the failing tests** in `engine_test.go`:
  - `TestEval`: `Eval("1+1")` is `"2"`; `Eval("null.x")` fails with an error containing `TypeError`.
  - `TestTheLimitStopsAnEndlessLoop`: with `SetLimit(200*time.Millisecond)`, `Eval("for(;;){}")` and `Eval("try{for(;;){}}finally{}")` return `ErrStopped` within 2 s, and `Eval("1")` works afterwards.
  - `TestStopFromAnotherGoroutine`: no limit; `Stop` after 100 ms ends the loop with `ErrStopped`.
  - `TestTheMemoryLimit`: `New(16<<20)`; `Eval("var a=[];for(;;)a.push(new Array(1000).fill(1))")` returns `ErrMemory`, and `Close` returns.
  - `TestRunawayRecursion`: `Eval("(function f(){f()})()")` returns an error containing `stack overflow`; the process lives.
  - `TestScriptsReachNothing`: `typeof` is `undefined` for `std`, `os`, `require`, `process`, `fetch`, `print`, `console`, `setTimeout`, `__loadScript`; a promise from `import('std')` rejects.
  - `TestDefine`: with `Define("greet", func(a string) string { return "hi " + a })`, `Eval("greet('ü\\u0000x')")` is `"hi ü\x00x"`. A 1 MB non-ASCII argument comes back whole.
  - `TestRunJobs`: `Promise.resolve().then(function(){globalThis.a=1})` has no effect until `RunJobs`.
  - `TestCompiledCode`: code compiled by `Compile("globalThis.f=function f(x){return x+1}", s)` runs through `RunCompiled`, and `f(1)` is `"2"` for all three `Strip` values. `f.toString()` contains `x+1` only for `KeepSource`. Two compilations give equal bytes.
  - `TestJulyKeepsItsSummerOffset`: `-new Date(2026,6,1).getTimezoneOffset()*60` equals the offset `time.Date(2026, 7, 1, 0, 0, 0, 0, time.Local).Zone()` reports; the same for 1 January. On Linux run it again in a child process with `TZ=America/Los_Angeles`.
- [ ] **Step 2: Run them.** `go test ./internal/jsengine/` fails: the package does not exist.
- [ ] **Step 3: Implement the package** directly on `modernc.org/libquickjs`. References: `modernc.org/quickjs` v0.27.0's `quickjs.go` for the interrupt handler, host functions and error text (BSD-3; name it in the package comment), and the prototype's `internal/jsworker/lean.go` for stripping and loading. `RunCompiled` reads into one C buffer and frees it before the code runs.
- [ ] **Step 4: Run them again,** also with `-race`, and `go vet ./internal/jsengine/`. All pass.
- [ ] **Step 5: Commit** `feat(jsengine): a small QuickJS engine with limits and compiled code`.

### Task 2: The page project and its committed results

**Files:**
- Create: `jspage/package.json`, `package-lock.json`, `build.mjs`, `README.md`, `bundle/` (from `research/runtime/bundle/` on the research branch: `build-jsdom.mjs`, `cuts.mjs`, `cuts/`, `globals.mjs`, `stubs/`), `test/build.test.mjs`, `THIRD-PARTY-NOTICES.txt`
- Create: `tools/jspage-compile/main.go`, `internal/jsassets/assets.go`, `assets_test.go`, `page.qbc.gz`, `ejs.qbc.gz`, `manifest.json`
- Modify: `.gitattributes` (`*.qbc.gz binary`), `.gitignore` (`jspage/node_modules/`)

**Interfaces:**
- Consumes: `jsengine.Compile`, `jsengine.Version`.
- Produces:

```go
package jsassets

type Info struct {
	Engine string `json:"engine"` // jsengine.Version at build time
	Jsdom  string `json:"jsdom"`
	Ejs    string `json:"ejs"`    // the vendored ejs VERSION
	Inputs string `json:"inputs"` // hash of everything the two files were built from
	PageSHA256, EjsSHA256 string
}
func Manifest() Info
func Page() (r io.Reader, size int) // needs host.js first (Task 3); defines __JSDOM and __VC
func Ejs() (r io.Reader, size int)  // defines globalThis.ejsMain
```

- [ ] **Step 1: Write the failing tests.**
  - Go, `TestTheCompiledFilesMatchTheirSources`: the hash over the tree equals `Manifest().Inputs`; `Manifest().Engine == jsengine.Version`; both unpacked files match their recorded SHA-256. The failure text says to run `npm ci --ignore-scripts && node build.mjs` in `jspage/`. The hash is SHA-256 over path, NUL, content with LF line ends, NUL, for each file in path order: `package.json`, `package-lock.json`, `build.mjs`, everything in `bundle/`, and the vendored ejs's `VERSION` and `src/`.
  - Node, `build.test.mjs`: the finished jsdom bundle holds exactly one `"use strict"` directive, and a bundle with two is refused; bundling an entry that imports `node:dns` fails and names `dns`.
- [ ] **Step 2: Run them.** Both fail.
- [ ] **Step 3: Implement.** `node build.mjs` is the one command: it bundles jsdom with the cuts `numbers,xml,domains,encodings`, bundles ejs as one classic script with the esbuild flags `bgutil-sidecar/build.mjs` uses today, writes the notices (jsdom's bundled packages, ejs with meriyah and astring, QuickJS, the `modernc.org` packages), and runs `go run ../tools/jspage-compile`, which compiles both with `StripSource` and writes `internal/jsassets/`. The gzip header carries no name and no time. Until Task 15 the ejs source is read from `bgutil-sidecar/vendor/ejs`.
- [ ] **Step 4: Prove it repeats.** Run `node build.mjs` twice, once on Windows and once on Linux (the `golang:1.27-bookworm` image with Node 24 copied in from `node:24-bookworm-slim`); `git diff --exit-code internal/jsassets jspage` is clean both times. `go test ./internal/jsassets/` and `npm test` in `jspage/` pass.
- [ ] **Step 5: Commit** `feat(jspage): jsdom and ejs as committed, compiled scripts`.

### Task 3: Page and players inside the worker

**Files:** Create `internal/jsworker/wire/requests.go`, `internal/jsworker/page.go`, `players.go`, `page/host.js`, `page/page.js`, `page/run.js`, `testdata/synth_player.js`, `page_test.go`, `players_test.go`, `vectors_test.go`, `race_test.go`, `norace_test.go`. Modify `internal/cipher/extractor.go`.

**Interfaces:**
- Consumes: Tasks 1 and 2.
- Produces, in `internal/cipher`:

```go
func PreparePlayer(js string) (string, error) // the Go port of ejs, exported
func PortVersion() string                     // "<ejsPortVersion>-r<ejsPortRevision>"
```

- Produces, in `wire`:

```go
const (
	OpOpenPage = "page.open"; OpBotGuard = "page.botguard"; OpToken = "page.token"; OpClosePage = "page.close"
	OpPrepare = "player.prepare"; OpLoad = "player.load"; OpSolve = "player.solve"
	ByPort = "port"; ByEjs = "ejs"
)
type BotGuardIn struct { Page int; Ytcfg json.RawMessage; Program, GlobalName string; Binding json.RawMessage } // attached: interpreter
type TokenIn struct { Page int; IntegrityToken, Binding string }
type PrepareIn struct { By string }   // attached: the raw player; answer attached: the compiled one
type LoadIn struct { Player string }  // attached: the compiled player
type SolveIn struct { Player string; Sigs, Ns []string }
type SolveOut struct { Sigs, Ns map[string]string }

type Error struct { Kind, Text string } // implements error
const ( KindScript = "script"; KindTime = "time"; KindMemory = "memory"; KindNotLoaded = "not_loaded"; KindRequest = "request" )

func Limit(op, by string) time.Duration // open 15 s, botguard 2×10 s, token 10 s, prepare 60 s or 5 min, load and solve 20 s
```

- Produces, inside `jsworker` (used by Task 4): `openPage(ctx) (*page, error)`; `(*page).botGuard(ctx, wire.BotGuardIn, interpreter string) (string, error)`; `(*page).token(ctx, integrityToken, binding string) (string, error)`; `(*page).close()`; `preparePlayer(ctx, by, js string) ([]byte, error)`; `type players`, with `load(player string, compiled []byte) error` and `solve(ctx, wire.SolveIn) (wire.SolveOut, error)`.

- [ ] **Step 1: Write the failing page tests.** They use this stand-in for Google's script, with `GlobalName` `standin`:

```js
globalThis.standin={a:function(p,ready){ready(function(done,args){
  args[2].push(function(it){return function(b){return Uint8Array.from([it.length].concat(Array.from(b)))}});
  done(JSON.stringify({program:p,bind:args[0]||null,doc:typeof document.createElement,yt:!!window.yt.config_,
    src:standin.a.toString().indexOf("ready")>0}))
},function(){},function(){},function(){})}}
```

  - `TestAPageRunsBotGuardAndMakesTokens`: with program `P`, the answer is `{"program":"P","bind":null,"doc":"function","yt":true,"src":true}`; `src` proves that Google's script can still read its own source. `token(ctx, base64 of 3 bytes, "vid")` decodes (web-safe base64) to `\x03vid`. A second binding on the same page works too.
  - `TestTheBindingReachesBotGuard`: a binding `{"c":"x","e":"y"}` arrives unchanged as `bind`.
  - `TestAScriptThatNeverAnswersIsStopped`: `standin.a` that never calls `ready` gives `KindTime`. A script that answers but adds no token function gives `KindScript` and the text `no token function`.
  - `TestThePageHidesItsHelpers`: after `openPage`, no global name starts with `__`.
  - `TestSavedChallenges`: runs every file of `$MOOMBOX_BOTGUARD_POOL`; skips without it.
- [ ] **Step 2: Write the failing player tests.** `testdata/synth_player.js` is the output of `synthPlayer(builderAlr)` in `internal/cipher/extractor_test.go`.
  - `TestPortAndEjsAgree`: prepared either way, the synthetic player answers `n` `abcdef` with `fedcba_n` and signature `abcd` with `dbca`.
  - `TestSolvingAPlayerThatIsNotLoaded` gives `KindNotLoaded`. `TestAnAnswerThatIsNone`: a player whose `n` returns an empty string, a number, or a value ending in its own challenge gives `KindScript`.
  - `TestVectors` moves here from `internal/cipher/ejs_vectors_test.go`: every body present under `internal/cipher/testdata` is checked with the port on this engine; the unchanged ejs is checked on `cb017549` only, and on all with `MOOMBOX_EJS_VECTORS_ALL=1`.
- [ ] **Step 3: Run them.** They fail to compile.
- [ ] **Step 4: Implement.** Engine limits: 128 MB, and 256 MB for the unchanged ejs. The page opens in the order `host.js`, the compiled page, `page.js`, then waits for `document.readyState === "complete"` before anything else; between steps it runs promise jobs and due timers. Players are compiled with `StripAll`, never the engine that runs Google's script. Reference: `research/token-runtime:internal/jsworker/page.go`, `solve.go` and `research/runtime/bundle/page/`.
- [ ] **Step 5: Run them,** with the saved challenges: `MOOMBOX_BOTGUARD_POOL=D:/Git/Moombox/.superpowers/sdd/2026-12-28-token-runtime/pool go test ./internal/jsworker/`. All pass, 26 of 26 saved challenges.
- [ ] **Step 6: Commit** `feat(jsworker): the BotGuard page and the player solver on the Go engine`.

### Task 4: The worker process

**Files:** Create `internal/jsworker/wire/frame.go`, `frame_test.go`, `internal/jsworker/main.go`, `main_test.go`, `cmd/moombox/worker_mode_test.go`. Modify `cmd/moombox/main.go`.

**Interfaces — Produces:**

```go
package wire
const (
	Arg = "-js-worker"; Protocol = "1"; ExitOtherRelease = 9
	MaxLine = 1 << 20; MaxFile = 32 << 20
)
type Hello struct { Protocol, Version string }
type Message struct {
	ID int64; Op string; Body json.RawMessage; Err *Error; Hello *Hello
	Sizes []int      // lengths of Files, in the line
	Files [][]byte   // the raw bytes after the line; not in the JSON
}
func Write(w io.Writer, m Message) error
func Read(r *bufio.Reader) (Message, error)

package jsworker
func Requested(args []string) bool           // args[1] == wire.Arg
func Main(version string, args []string) int // the exit code
```

- [ ] **Step 1: Write the failing tests.**
  - `wire`: a message with two attachments, one empty, survives the round trip; a line over `MaxLine` and an attachment over `MaxFile` are errors and are not read into memory.
  - `jsworker`, over in-memory pipes: the first message is `Hello`; requests answer by number while a slow one runs; an unknown `Op` gives `KindRequest`; a panic inside a request becomes that request's `KindScript` error and the loop lives; a second `page.open` waits for the first and a second `player.prepare` for the first, while a page request and a player request run side by side; the loop returns when its input closes.
  - `TestAnotherProtocolIsRefused`: `Main("9.9.9", []string{"moombox", wire.Arg, "0"})` writes one `Hello` with its own protocol and returns 9.
  - `cmd/moombox`, `TestTheWorkerModeComesFirst`: parses `main.go`; the first statement of `main` is `if jsworker.Requested(os.Args) { os.Exit(jsworker.Main(version, os.Args)) }`. An order test, because every later statement would touch flags, locks or files.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement.** GC percent 50. After each finished step that held a large script, free it and call `debug.FreeOSMemory()`. stderr carries plain text lines; stdout only messages.
- [ ] **Step 4: Run them,** then by hand: `go run ./cmd/moombox -js-worker 1 < /dev/null` prints one line and exits 0, and creates no file.
- [ ] **Step 5: Commit** `feat(moombox): a hidden worker mode`.

### Task 5: Moombox's side of the worker

**Files:** Create `internal/jshost/host.go`, `start.go`, `self_linux.go`, `self_other.go`, `window_windows.go`, `window_other.go`, `host_test.go`, `testworker_test.go`.

**Interfaces:**
- Consumes: `wire`, `internal/childproc`.
- Produces:

```go
type Options struct {
	Exe    func() (string, error) // SelfPath in production
	Args   []string               // wire.Arg, wire.Protocol in production
	Idle   time.Duration          // 30 s in production
	Logger logger
}
func New(o Options) *Host
func SelfPath() (string, error)

func (h *Host) OpenPage(ctx context.Context) (PageID, error)
func (h *Host) BotGuard(ctx context.Context, p PageID, in wire.BotGuardIn, interpreter []byte) (string, error) // fills in.Page
func (h *Host) MakeToken(ctx context.Context, p PageID, integrityToken, binding string) (string, error)
func (h *Host) ClosePage(p PageID) // never starts a worker
func (h *Host) PreparePlayer(ctx context.Context, by string, raw []byte) ([]byte, error)
func (h *Host) LoadPlayer(ctx context.Context, player string, compiled []byte) error
func (h *Host) SolvePlayer(ctx context.Context, player string, sigs, ns []string) (wire.SolveOut, error)
func (h *Host) CanStart() bool // false only during an outage
func (h *Host) Running() bool
func (h *Host) Close()

var (
	ErrUnavailable = errors.New("the script worker cannot be started")
	ErrGone        = errors.New("the script worker ended")
	ErrClosed      = errors.New("the script worker is shut down")
)
```

`OpenPage` and `PreparePlayer` are tried once more by the host when their worker dies. Requests tied to a page or a loaded player return `ErrGone`; the caller starts again from the top.

- [ ] **Step 1: Write the failing tests.** `TestMain` turns the test binary into a worker when it is started with `wire.Arg` (the real one) or `-fake-worker <behaviour>` (a small Go stand-in that speaks `wire` and answers `player.solve` with `"s:"+x`).
  - `TestAWorkerComesAndGoes`: `Idle` 100 ms; nothing runs before the first call; 40 calls with pauses give 40 starts and no process left.
  - `TestManyCallersShareOneWorker`: 16 at once, one start.
  - `TestADeathIsTriedOnceMore`: a worker that dies on its first `PreparePlayer` costs the caller nothing; one that always does returns `ErrGone` after two starts. Each death logs one Warn with the last line the worker wrote to stderr; its other lines are logged at Debug. `TestAPageDiesWithItsWorker`: `BotGuard` on it gives `ErrGone`.
  - `TestARequestPastItsLimit`: a silent worker is killed 5 s after the limit (both shortened) with `KindTime`; the next call gets a new one.
  - `TestAnOutage`: with a program that exits at once, a caller with 5 s left gets `ErrUnavailable` within 100 ms once the outage has begun; one without a deadline gets it when the 60 s (shortened) since the outage's start are over; the next caller gets it at once; starts are spaced 0, 0.5, 1, 2 s; `CanStart` is false until a worker answers again.
  - `TestASlowStartIsWaitedFor`: a worker that needs 3 s to say hello serves a caller with 10 s left.
  - `TestAnotherReleaseHoldsTheRequest`: a hello with protocol `2` keeps the request until its context ends, with the context's error; `CanStart` stays true and nothing is logged above Info. A hold ends with `ErrUnavailable` after 2 min (shortened), in case the restart never comes.
  - `TestClose`: running requests end with `ErrClosed`, the process is gone, a later call starts nothing.
  - `TestNoWorkerOutlivesMoombox`: a second process starts a worker and is killed hard; the worker is gone within 3 s. Windows and Linux.
  - `TestTheEnvironment`: with `_MOOMBOX_CHILD=1` and `MOOMBOX_PPROF=1` set, the worker sees neither; `PATH` and everything else arrive unchanged.
  - `TestAnOddInstallPath`: the program copied to `Jürgen's moom box/` starts.
  - `TestHostileScripts` (the real worker, not under `-race`): Google's script replaced by `for(;;){}`, by an endless allocation and by endless recursion gives `KindTime`, `KindMemory` and `KindScript`; the same worker serves the next request.
- [ ] **Step 2: Run them.** They fail to compile.
- [ ] **Step 3: Implement.** One goroutine per worker calls `childproc`'s `Start`, reads stdout and calls `Wait`. A hello that takes longer than 30 s counts as a failed start. `SelfPath` is `/proc/self/exe` on Linux; elsewhere `os.Executable()`, asked again after 250 ms when no file is there. On Windows add `CREATE_NO_WINDOW` and `CREATE_NEW_PROCESS_GROUP`. Reference: `research/token-runtime:internal/bgutils/sidecar/ondemand.go`.
- [ ] **Step 4: Run them** on Windows with `-race -count=3`, and on Linux from a test binary built with `GOOS=linux go test -c` and run in WSL or a container. All pass, and no `jshost.test` process is left.
- [ ] **Step 5: Commit** `feat(jshost): start the script worker on demand and let it go`.

### Task 6: Player files

**Files:** Create `internal/cipher/player_body.go`, `compiled_store.go`, `player_body_test.go`, `compiled_store_test.go`. Modify `internal/cipher/player_cache.go`.

**Interfaces — Produces:**

```go
type PlayerBody struct { JS, URL, LastModified, SHA256 string }

const ( VariantMain = "main"; VariantTV = "tv" ) // main is the family's own variant (familyVariantPath)

// On *GojaResolver for now; Task 13 renames the type to Players.
func (s *GojaResolver) PlayerBody(ctx context.Context, playerID, variant string) (PlayerBody, error)
// Recheck asks YouTube whether the script at b.URL is still b.
func (s *GojaResolver) Recheck(ctx context.Context, playerID, variant string, b PlayerBody) (changed bool, err error)

type CompiledPlayer struct {
	By           string    // wire.ByPort or wire.ByEjs
	Body         PlayerBody // JS empty
	Checked      time.Time // when YouTube last confirmed the script
	Code         []byte
}
type CompiledStore struct{ /* ... */ }
func NewCompiledStore(dir string, logger logger) *CompiledStore // "" keeps nothing
func CompiledDir() string // <user cache>/Moombox/players, or ""
func (c *CompiledStore) Get(playerID, variant string) (*CompiledPlayer, bool)
func (c *CompiledStore) Put(playerID, variant string, p *CompiledPlayer)
func (c *CompiledStore) Remove(playerID, variant string)
func (c *CompiledStore) Sweep(now time.Time)
```

- [ ] **Step 1: Write the failing tests.**
  - `TestACutRawPlayerIsFetchedAgain`: `playerMeta` gains `sha256`; a raw file that does not match it is not used, and the next fetch sends no conditional headers. A file without the field, from an older version, is accepted and gets one.
  - `TestRecheck`: 304 is unchanged; 200 with the same bytes is unchanged; 200 with others is changed, and for `main` the raw cache then holds the new body; an unreachable server is an error. The tv body has its own `Last-Modified` and never touches the main one's file.
  - `TestTheCompiledStore`: what is put comes back equal; one flipped byte in header or code means "not there" and deletes the file; a file cut short does too; writing is atomic.
  - `TestTwoVersionsShareTheFolder`: two stores whose engine, port or ejs versions differ (set through an unexported constructor) each keep their own file for the same player.
  - `TestSweep`: a file last used 7 days ago goes, one used yesterday stays.
  - `TestNoFolder`: with `""` and with a folder that cannot be written, `Put` is harmless and logged once at Debug.
  - POSIX only: a folder the store creates is `0700`; an existing one keeps its mode.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement.** File name: `<playerID>-<variant>-<first 8 hex of SHA-256(jsassets.Manifest().Engine, PortVersion(), Manifest().Ejs)>.qjs`; content: one JSON line with format 1, those three versions, the fields above and the code's SHA-256, then the code. Create the folder with `utils.MkdirOwnerOnly`.
- [ ] **Step 4: Run them.** `go test ./internal/cipher/` passes.
- [ ] **Step 5: Commit** `feat(cipher): compiled players on disk, checked by hash`.

### Task 7: The solver

**Files:** Create `internal/cipher/worker_solver.go`, `worker_solver_test.go`, `worker_solver_patterns_test.go`.

**Interfaces:**
- Consumes: Task 6; `jshost.ErrUnavailable`, `jshost.ErrGone`; `wire.Error`.
- Produces:

```go
type PlayerRunner interface { // *jshost.Host
	PreparePlayer(ctx context.Context, by string, raw []byte) ([]byte, error)
	LoadPlayer(ctx context.Context, player string, compiled []byte) error
	SolvePlayer(ctx context.Context, player string, sigs, ns []string) (wire.SolveOut, error)
	CanStart() bool
}
type WorkerSolver struct{ /* ... */ } // satisfies cipher.Solver (without Batch, which Task 13 removes)
func NewWorkerSolver(run PlayerRunner, files playerFiles, store *CompiledStore, logger logger) *WorkerSolver
func (s *WorkerSolver) Sig(ctx context.Context, playerID, encryptedSig string) (string, error)
func (s *WorkerSolver) N(ctx context.Context, playerID, encryptedN string) (string, error)
func (s *WorkerSolver) ChallengesSolvable(playerURL string) bool
func (s *WorkerSolver) Check(ctx context.Context, playerURL string) error // one signature and one n
func (s *WorkerSolver) OnResult(fn func(playerID string, err error))      // every solve that asked a solver
```

`playerFiles` is what it needs of `*GojaResolver`: `PlayerBody`, `Recheck`, `sigSpec`, `putSigSpec`.

- [ ] **Step 1: Write the failing tests** with a fake runner that records its calls and a fake `playerFiles`.
  - `TestTheOrder`: with every solver failing, the prepare calls are port/main, port/tv, ejs/main, ejs/tv, for `n` and for a signature alike. With a learned pattern, a signature is answered before any ejs call.
  - `TestTheFirstAnswerWins`: port on main answers and nothing else is asked. When only tv or only ejs answers, later solves go straight there, also after a new solver starts on the same store.
  - `TestWhatCountsAsASolverFailing`: `KindScript`, `KindTime`, `KindMemory`, an answer `checkNResult` refuses, and `jshost.ErrGone` twice in a row all move on to the next solver.
  - `TestAPlayerNobodySolves`: the error is `ErrPlayerJSStale`. For 10 min nothing is prepared again, then it is. The first failure asks `Recheck` once in 10 min, and a changed script is prepared at once.
  - `TestNoWorker`: `jshost.ErrUnavailable` gives `ErrSidecarUnavailable` (after the learned pattern was tried) and marks no solver as failed. `TestAPlayerThatCannotBeFetched` gives `ErrPlayerJSFetch`.
  - `TestTheCallersOwnDeadline`: the caller gets its context's error; the preparation goes on, and the next call finds it done with one prepare in total.
  - `TestABurst`: 8 first solves at once give one prepare and one load.
  - `TestAWorkerThatLeft`: `KindNotLoaded` or `ErrGone` costs one load from the store and no prepare. With no folder it costs one prepare.
  - `TestTheDailyQuestion`: a player last confirmed over 24 h ago answers first and is asked about once, in the background. A changed script is prepared again; an unreachable YouTube changes nothing.
  - `TestChallengesSolvable`: true with nothing running; false when `CanStart` is false; false when both solvers refuse the player.
  - `worker_solver_patterns_test.go`: the behaviours `sig_spec_test.go` checks today, asked of this solver: learned once per length, kept over a restart, dropped with the player's patterns, not kept when they do not reproduce the real answer, not learned from a cancelled call.
- [ ] **Step 2: Run them.** They fail to compile.
- [ ] **Step 3: Implement.** One slot per player and variant; its content names who prepared it, so ejs is asked for a slot only while the slot is the port's. `Check` uses the synthetic signature of today's pattern learning at length 100, and `n` `abcdefghijklmnop`.
- [ ] **Step 4: Run them,** also with `-race`. All pass.
- [ ] **Step 5: Commit** `feat(cipher): a solver on the script worker, with yt-dlp's own as the safety net`.

### Task 8: Refused links, the second opinion, and an ejs ahead of the port

**Files:** Create `internal/cipher/second_opinion.go`, `second_opinion_test.go`, `ejs_pin.go`. Modify `internal/cipher/worker_solver.go`, `extractor_test.go`.

**Interfaces — Produces:**

```go
func (s *WorkerSolver) LinkRefused(playerURL string)
// checkEjsPin: the port mirrors the vendored ejs, or note (ejs_ahead.txt) names exactly the
// vendored version on its first line and gives a reason below it.
func checkEjsPin(vendored, mirrored, note string) error
```

- [ ] **Step 1: Write the failing tests** (`synctest`, fake runner):
  - `TestARefusedLinkKeepsThePlayer`: the next solve asks `Recheck` once and prepares nothing; a changed script is prepared again. The learned patterns are gone.
  - `TestTheSecondOpinion`: nothing happens for 60 s; then ejs prepares the player once and answers the last challenges the port answered (at most 4 are kept, in memory). A second refused link for that player starts none, nor does a player ejs already serves.
  - `TestADisagreement`: when ejs answers differently, later solves give ejs's answer, also from a new solver on the same store, and one Warn names the player and no challenge. When it agrees, or cannot prepare the player, nothing changes.
  - `TestCheckEjsPin`: equal and no note passes; different and no note fails; different with a note naming the vendored version and a reason passes; a note naming another version, or without a reason, fails; equal with a note left over fails and says to delete it. `TestEjsPortPinMatchesVendoredEjs` calls it with the real files, `internal/cipher/ejs_ahead.txt` being absent today.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement.** The 60 s delay stands for "after the recovery has ended": a recovery lasts 45 s at most.
- [ ] **Step 4: Run them.** All pass.
- [ ] **Step 5: Commit** `feat(cipher): keep players after a refused link and check the port once`.

### Task 9: Reading YouTube's homepage in one place

**Files:** Create `internal/botguard/page.go`, `rule.go`, `page_test.go`, `rule_test.go`. Modify `internal/youtube/watch_page.go`, `interpreter_gate_parity_test.go`, and the watch-page tests that cover the moved code.

**Interfaces — Produces:**

```go
type Page struct {
	Ytcfg          json.RawMessage
	Program        string
	GlobalName     string
	InterpreterURL string // "https://...", already checked
	Challenge      string // the page's own challenge, for att/log; "" when the page has none
	PlayerURL      string // absolute, from ytcfg's PLAYER_JS_URL
	VisitorData, ClientVersion, HL, GL string
}
func ParsePage(html []byte) (Page, error)
func ChallengeFromPage(html []byte) (canonical, reason string) // for internal/youtube's diagnostic
```

- [ ] **Step 1: Move the existing tests** of `extractAttestationChallenge` and `canonicalizeChallenge` to `internal/botguard` and add for `ParsePage`: `R` as an escaped string and as a plain object; `\u0026` in `challenge` becomes `&`; a page without `challenge` parses; a page without `ytcfg` or `ytAtN` is an error that names what is missing and quotes nothing from the page; a challenge with only inline script is refused.
- [ ] **Step 2: Run them.** They fail to compile.
- [ ] **Step 3: Implement:** move the code and its comments, change no rule. `internal/youtube` calls `ChallengeFromPage`.
- [ ] **Step 4: Run** `go test ./internal/botguard/ ./internal/youtube/`. All pass.
- [ ] **Step 5: Commit** `refactor(botguard): one place reads the challenge and decides which script may run`.

### Task 10: The token maker

**Files:** Create `internal/potoken/maker.go`, `homepage.go`, `routes.go`, `maker_test.go`, `homepage_test.go`, `routes_test.go`.

**Interfaces:**
- Consumes: `botguard.ParsePage`; `httpx.Client` (it carries Moombox's proxy).
- Produces:

```go
type ScriptHost interface { // *jshost.Host
	OpenPage(ctx context.Context) (jshost.PageID, error)
	BotGuard(ctx context.Context, p jshost.PageID, in wire.BotGuardIn, interpreter []byte) (string, error)
	MakeToken(ctx context.Context, p jshost.PageID, integrityToken, binding string) (string, error)
	ClosePage(p jshost.PageID)
}
func New(host ScriptHost, client *http.Client, logger logger) *Maker
func (m *Maker) Mint(ctx context.Context, binding string, fresh bool) (string, error)
func (m *Maker) LinkRefused()      // page, integrity token and homepage data count as used up
func (m *Maker) Drop()             // page and integrity token only
func (m *Maker) HoldsMinter() bool
func (m *Maker) PlayerURL(ctx context.Context) (string, error) // the current player, from homepage data
```

Fixed values: User-Agent `Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36(KHTML, like Gecko)`; homepage cookie `PREF=hl=en&tz=UTC; SOCS=CAI`; limits 8 s and 4 MB for the homepage, 20 MB for the interpreter, 1 MB for answers. `GenerateIT`'s address, key and request key are today's (`internal/bgutils/types.go`; Task 12 deletes them there).

- [ ] **Step 1: Write the failing tests** with a fake `ScriptHost` and a fake `http.RoundTripper` that records requests:
  - `TestAToken`: page and homepage are asked for at the same time; the `GenerateIT` body is `["O43z0dpjhgX20SCx4KAo", <answer>]`; the token comes back; the route is logged at Debug. The `[POT] mint` line with its `itBytes` stays the provider's (Task 12).
  - `TestManyBindings`: ten mints at once load one homepage, run BotGuard once, ask `GenerateIT` once and make ten tokens. A later binding uses the same page.
  - `TestHomepageData`: kept when the worker is gone (`ErrGone` leads to a new page, no new homepage); loaded again after 2 h by the wall clock (the maker reads the time through a field, and the test moves it 8 h ahead while no timer runs); after `LinkRefused` loaded again at the next mint, but five refusals within a minute cause one load.
  - `TestAFailedLoad`: a 500 or a timeout uses the last data whatever its age, by `GenerateIT` only. With no data at all the error says the homepage could not be read. A 429, or a redirect to a `/sorry/` address, stops homepage requests for 10 min.
  - `TestRoutes`: a `GenerateIT` that fails or answers without a token leads to a new BotGuard run with the binding `{"c":<page challenge>,"e":"ENGAGEMENT_TYPE_INTEGRITY_GENERATION"}` and to `att/log`, whose body holds `context.client` (clientName `WEB`, the page's version, visitor data, `DESKTOP`, hl, gl), `challenge`, `engagementType`, `webResponse` and `returnIntegrityToken: true`. After `LinkRefused` within 10 min of the last mint the other route is used; after that `GenerateIT` again. Data older than 2 h, or without a challenge, never goes to `att/log`.
  - `TestIdentity`: no request names Chrome or Firefox, or carries the web client's User-Agent; only the homepage request has a cookie; redirects are not followed.
  - `TestALostWorker`: `ErrGone` once starts over from a new page; twice is an error. A page without a token function is also tried once more.
  - `TestTheIntegrityTokensLife`: after its lifetime the next mint makes a new one. `fresh` always does, from the kept homepage data.
  - `TestTheLogKeepsSecrets`: no captured log line holds the visitor data, challenge, answer, integrity token or token used in the test.
- [ ] **Step 2: Run them.** They fail to compile.
- [ ] **Step 3: Implement.** One mint runs at a time; the others wait with their own contexts. Store load times with `Round(0)`, so sleep counts. References: `research/token-runtime:internal/jsworker/mint.go` for both requests.
- [ ] **Step 4: Run them,** also with `-race`. All pass.
- [ ] **Step 5: Commit** `feat(potoken): make PO tokens with the script worker`.

### Task 11: The watch

**Files:** Create `internal/ythelper/watch.go`, `watch_test.go`, `web/tests/fixtures/youtube-helper-parity.json`.

**Interfaces — Produces:**

```go
type Capability string
const ( Tokens Capability = "tokens"; Signatures Capability = "signatures" )

type State struct {
	Failing   bool      `json:"failing"`
	Reason    string    `json:"reason,omitempty"`
	Since     time.Time `json:"since,omitzero"`
	NextCheck time.Time `json:"nextCheck,omitzero"`
}
type Status struct { Tokens State `json:"tokens"`; Signatures State `json:"signatures"` }

type Warning string
const ( WarnNone Warning = ""; WarnTokens Warning = "tokens"; WarnSignatures Warning = "signatures"; WarnBoth Warning = "both" )
func (s Status) Warning() Warning // the one rule

type Options struct {
	Check  func(ctx context.Context, c Capability, key string) error
	Paused func() bool // offline, a rate-limit hold, or a captcha spell
	Logger logger
}
type Watch struct{ /* ... */ }
func New(o Options) *Watch
func (w *Watch) Report(c Capability, key string, err error) // key: the player; "" for tokens
func (w *Watch) Status() Status
func (w *Watch) OnChange(fn func(Status)) (remove func())
func (w *Watch) Run(ctx context.Context)
```

- [ ] **Step 1: Write the failing tests** (`synctest`):
  - `TestThreeFailures`: after a first failure the watch checks after 30 s and again 60 s later; only then is the state failing, with the last reason. A success in between ends it quietly.
  - `TestWhileFailing`: checks every 5 min, every 30 min after the first hour; the first success clears the state and stops the checks.
  - `TestWhichPlayerProvesIt`: with player A failing, a success of B, known before the failure, changes nothing; a success of A, or of C first seen after it, clears it. Checks ask for A.
  - `TestWhatDoesNotCount`: a cancelled or timed-out caller, `jshost.ErrClosed`, and anything while `Paused`. No check runs while paused; it runs when the pause ends.
  - `TestNoWorkerMeansBoth`: `jshost.ErrUnavailable` counts for tokens and signatures alike, because neither works without a worker; both start failing in one change.
  - `TestTheTwoAreSeparate` for every other error, and `TestTheWarning` over the fixture, whose cases cover none, each, both, and a status without the fields.
- [ ] **Step 2: Run them.** They fail to compile.
- [ ] **Step 3: Implement,** then run them with `-race`. All pass.
- [ ] **Step 4: Commit** `feat(ythelper): notice when YouTube tokens or signatures keep failing`.

### Task 12: Tokens move to the worker

**Files:**
- Modify: `internal/bgutils/pot_provider.go`, `types.go`; `internal/web/routes/pot_routes.go`; `internal/worker/strategies.go`, `strategy_youtube_vod_wiring.go`; `cmd/moombox/services.go`, `runstate.go`, `shutdown.go`
- Create: `cmd/moombox/youtube_helper.go`
- Delete: `internal/bgutils/botguard.go`, `challenge.go`, `webpo_client.go`, `webpo_minter.go`, and the tests of these and of the sidecar half (`botguard_live_test.go`, `botguard_snapshot_test.go`, `pot_sidecar_down_test.go`, `pot_sidecar_grace_test.go`, `sidecar_fallback_test.go`, `useragent_test.go`)

**Interfaces — Produces:**

```go
type TokenMaker interface { // *potoken.Maker
	Mint(ctx context.Context, binding string, fresh bool) (string, error)
	LinkRefused(); Drop(); HoldsMinter() bool
}
func NewPotProvider(maker TokenMaker, logger logger) *PotProvider
func (pp *PotProvider) LinkRefused()                 // no other binding's finished token is dropped
func (pp *PotProvider) OnMint(fn func(err error))    // every mint that reached the maker
```

`GeneratePoToken`, `GeneratePoTokenString`, `GeneratePoTokenSession`, `InvalidateCaches`, `InvalidateIntegrityTokens`, `GetMinterCacheKeys` (`["default"]` while a minter is held) and `Cleanup` keep their signatures. `GenerateGvsPoToken`, which nothing calls, and the challenge parameter go. `PotStats` keeps `session_hits`, `generate_errors` and `inflight_waits`, and gains `mints_ok` and `mints_failed` for the sidecar's and minters' counters.

- [ ] **Step 1: Change the tests first.** `pot_bypass_inflight`, `pot_leader_cancel`, `pot_leader_deadline`, `pot_mint_log`, `pot_provider` and `pot_provider_stats` run against a fake `TokenMaker` and keep their assertions. New:
  - `TestLinkRefusedKeepsOtherTokens`; `TestInvalidateCachesReachesTheMaker`; `TestCleanupStartsNothing`: neither calls `Mint`.
  - In `internal/worker`: `TestARefusedVideoLinkIsReported`: a whole-file refresh after a 403 calls `LinkRefused` before it asks for a token; `TestARoutineRenewalIsNot`: `renewGvsCredentials` with `recovering` false calls neither `LinkRefused` nor `InvalidateCaches`.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement.** `gvsTokenMinter` gains `LinkRefused()`. `youtube_helper.go` builds the host with `SelfPath`, `wire.Arg`, `wire.Protocol` and 30 s, and the maker on it; `shutdown.go` closes the host where the sidecar is stopped. The sidecar still solves signatures until Task 13.
- [ ] **Step 4: Run** `go test ./internal/bgutils/ ./internal/worker/ ./internal/web/... ./cmd/...`, then build and ask the running program for a token: `curl -X POST -d '{"content_binding":"test"}' http://127.0.0.1:<port>/get_pot` answers, and the worker is gone 30 s later.
- [ ] **Step 5: Commit** `feat(pot): PO tokens come from the script worker`.

### Task 13: Solving moves to the worker

**Files:**
- Modify: `internal/cipher/solver.go` (becomes `players.go`), `decrypt.go`, `resolve_url.go`, `types.go`, `errors.go`, `player_cache.go`, `sts.go`; `internal/youtube/player_api.go`, `player_api_parsing.go`, `types.go`, `challenge_free.go`; in `internal/worker`: `format_resolve.go`, `orchestrator.go`, `orchestrator_youtube.go`, `strategies.go`, `challenge_free.go`, `worker.go`, the `strategy_youtube_*.go` files; `cmd/moombox/services.go`, `youtube_helper.go`; the live tests `internal/youtube/player_live_test.go` and `internal/worker/port_e2e_live_test.go`, which start the sidecar themselves
- Delete: `internal/cipher/solver_composite.go`, `solver_sidecar.go`, `player_memory.go`, and the tests `solver_composite*`, `solver_sidecar*`, `solver_verdict`, `sidecar_grace`, `sidecar_ready`, `sig_spec`, `challenges_solvable`, `compile_timeout` and `player_cache_preprocessed`

**Interfaces — Produces:**

```go
type Players struct{ /* was GojaResolver: raw files, timestamps, learned patterns */ }
func NewPlayers(cacheDir string, logger logger) (*Players, error)
func (p *Players) GetSts(ctx context.Context, playerURL string) (string, error)
func (p *Players) LinkRefused(playerURL string) // was InvalidateSolver; keeps the raw file
func (p *Players) OnLinkRefused(fn func(playerURL string)) // the solver's LinkRefused

type Solver interface {
	Sig(ctx context.Context, playerID, encryptedSig string) (string, error)
	N(ctx context.Context, playerID, encryptedN string) (string, error)
}
func RoutedResolveURL(ctx context.Context, solver Solver, req ResolveURLRequest) (*ResolveURLResponse, error)
func RoutedDecryptNInURL(ctx context.Context, solver Solver, playerURL, rawURL string) (string, error)
func ResolveFormatURL(ctx context.Context, solver Solver, playerURL string, req ResolveFormatRequest) (string, error)
var ErrSolverUnavailable // was ErrSidecarUnavailable
```

`Batch`, `Solvers`, `DecryptSignature`, `GojaResolver.ResolveURL` and the prepared text copies go: only the package itself and one live test use them. `TestLiveCurrentPlayerSolves` now compares the port with the unchanged ejs on today's player, in both families.

- [ ] **Step 1: Change the tests first.** The tests of `decrypt`, `n_unsolved`, `resolve_format`, `resolve_no_player`, `resolve_url` and the worker package keep their assertions with the new signatures. New:
  - `TestARefusedLinkKeepsTheRawPlayer`: after `invalidate403Caches` the raw file is still there; tokens, visitor data, patterns and timestamp are gone.
  - `TestARefusedVideoLinkReachesTheSolver`: the whole-file refresh calls `Players.LinkRefused` with the format's player.
  - `TestAWaitingWorkerChangesNoPath`: a solver call that ends with its context's error is not a `systemicResolveFailure`; `ErrSolverUnavailable`, `ErrPlayerJSStale`, `ErrPlayerJSFetch` and `ErrNUnsolved` still are.
- [ ] **Step 2: Run them.** They fail to compile.
- [ ] **Step 3: Implement.** Both players and solver come from `youtube_helper.go`, and the sidecar is no longer started. `PlayerAPI.SetJSChallengeSolvable` gets `WorkerSolver.ChallengesSolvable`. The 24 h sweep also runs `CompiledStore.Sweep`. An unanswered `n` caused by the caller's own ended context is returned as that context's error, not as `ErrNUnsolved`.
- [ ] **Step 4: Run** `go build ./... && go vet ./... && go test ./internal/cipher/ ./internal/youtube/ ./internal/worker/ ./cmd/...`. All pass. Then run the program and download `https://www.youtube.com/watch?v=jNQXAC9IVRw`: it finishes, and `Moombox/players` holds a file.
- [ ] **Step 5: Commit** `feat(cipher): signatures are solved by the script worker`.

### Task 14: Warnings, status and the checks

**Files:**
- Create: `cmd/moombox/helper_alerts.go`, `helper_alerts_test.go`, `youtube_helper_test.go`, `web/tests/youtube-helper.test.mjs`
- Modify: `cmd/moombox/youtube_helper.go`, `open_alerts.go`, `status_nudge.go`, `tui_wiring.go`, `main.go`; `internal/worker/rate_limit.go`; `internal/web/routes/jobs.go`; `web/public/app.js`, `web/public/modules/utils.js`, `modules/settings.js`; `internal/tui/app.go`, `app_update.go`, `status_bar.go`; `internal/notifications/events.go` (labels only)
- Delete: `cmd/moombox/sidecar_alerts.go`, `sidecar_memory.go` and their tests, `tui_wiring_sidecar_seed_test.go` (its rule moves to `youtube_helper_test.go`: a warning that stands when the terminal starts is drawn), `web/tests/sidecar-warning.test.mjs`

**Interfaces:**
- Consumes: `ythelper`, `PotProvider.OnMint`, `WorkerSolver.OnResult`, `WorkerSolver.Check`, `Maker.PlayerURL`.
- Produces: `(*DownloadWorker).YouTubeHeld() bool` (rate-limit hold or captcha spell); `StatusRouteDeps.GetYouTubeHelper func() ythelper.Status`; `tui.HelperWarningMsg{Warning ythelper.Warning}` and `(*App).SetHelperWarning(ythelper.Warning)`; JS `youtubeHelperWarning(status)`; `openAlertsDoc.SignaturesDown bool` beside `SidecarDown`, which now means tokens.

- [ ] **Step 1: Write the failing tests.**
  - `TestTheStartCheck` (`synctest`): one minute after start, one token for a throwaway binding and one `Check` for the homepage's player in both families (main and `tcl`). None while offline or held; it runs when that ends.
  - `helper_alerts_test.go`: tokens failing sends event `sidecar_down` titled `YouTube Tokens Failing`; clearing it sends `sidecar_restored` titled `YouTube Tokens Working Again`; the same for signatures; both starting in one change send one message, `YouTube Helper Failing`, and both ending in one change `YouTube Helper Working Again`. An alert left open in the file by the old version is closed by the first token success. A restart while failing sends no second alert.
  - Route: `youtubeHelper` has `tokens` and `signatures`; `botguardSidecar` is gone.
  - Dashboard, against the parity fixture: labels `YouTube tokens failing`, `YouTube signatures failing`, `YouTube helper failing`; nothing for a status without the field; the hover text holds the reason and the time of the next check, and the reason is inserted as text.
  - Terminal: `TOKENS FAILING`, `SIGS FAILING`, `HELPER DOWN`, and `POT`, `SIG`, `HLP` when narrow; nothing when all is well.
  - `TestAnIdleWorkerIsSilent`: a start, a use and an idle exit change no status, send no frame and log nothing above Debug, except the existing `[POT] mint` line.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement.** The webhook text for signatures: `Most YouTube downloads may fail or use lower quality until this clears.` For tokens: `Some YouTube downloads, such as members-only and age-restricted videos, may fail until this clears.` Both add the field `Reason`. The two-minute memory line loses its sidecar part and asks the worker nothing. The settings label of `sidecar_down` becomes `YouTube Helper Failing`, of `sidecar_restored` `YouTube Helper Working Again`.
- [ ] **Step 4: Run** the Go tests of the changed packages and `npm test` in `web/tests` (`NO_COLOR=1`). All pass.
- [ ] **Step 5: Commit** `feat: warnings that say whether YouTube tokens or signatures are failing`.

### Task 15: Node, goja's runtime and the three settings go

**Files:**
- Delete: `internal/bgutils/embed/`, `internal/bgutils/sidecar/`, `bgutil-sidecar/` (its `vendor/ejs` moves to `jspage/vendor/ejs` with `git mv`), `tools/fetch-node/`, `tools/sidecar-sig-probe/`, `internal/constants/sidecar_version_test.go`, `internal/youtube/interpreter_gate_parity_test.go`, and from `internal/goja` everything but `runtime.go`, `timeout.go`, `runtime_stack_test.go` and `treeguard_test.go`
- Create: `cmd/moombox/node_leftovers.go`, `node_leftovers_test.go`
- Modify: `internal/config/config.go`, `types.go`; `cmd/moombox/services.go`, `main.go`, `runstate.go`, `open_alerts.go`; `internal/web/routes/config_routes.go`; `web/public/index.html`, `modules/settings.js`; `internal/tui/settings.go`, `settings_view.go`; `config.example.toml`; `docker/entrypoint.sh`; the three settings' headings under `docs-site/docs/configuration/` (a test ties each key to one); `internal/docs/citations_test.go`, `citation_allowlist.txt`; `jspage/build.mjs`; the tests of these

**Interfaces — Produces:** `func removeNodeLeftovers(userCacheDir string, logger logger)`.

- [ ] **Step 1: Write the failing tests.**
  - Settings: a file with all three keys loads without an "unknown key" warning and lists them as ignored. A file without `[bgutils]` is not rewritten at start. `[memory]` keeps `go_soft_limit_mb` and its check. The settings screens in both UIs no longer show the three.
  - `TestNodeLeftovers`: only `<cache>/Moombox/sidecar` is deleted; `Moombox/players`, a lock file in `moombox/` and anything else stay; a missing folder is no error; a failed delete is one Debug line.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement.** The three keys go on `retiredKeys`, `bgutils` on `legacyKeys`, and the `hasBgutils` check goes. `removeNodeLeftovers` is called beside `CleanupOldBinary`. Rebuild the assets, whose ejs path moved.
- [ ] **Step 4: Prove nothing is left.** `git grep -niE "node\.exe|bgutil-sidecar|use_sidecar|fetch-node|sidecar_(soft|hard)" -- '*.go' '*.js' '*.toml' '*.sh' '*.yml' Dockerfile` finds only the retired-key list, its tests and the event names. `go mod tidy -diff` is clean, `go build ./...` works in a fresh clone with no other step, and `Moombox.exe` built with the release flags is at most 52 MB.
- [ ] **Step 5: Commit** `feat!: Moombox no longer contains Node`.

### Task 16: Build, CI, Docker and scripts

**Files:** Modify `.github/workflows/ci.yml`, `release.yml`, `vuln-scan.yml`; `.github/dependabot.yml`; `Dockerfile`, `.dockerignore`, `docker-compose.yml` (comments); `.github/scripts/new-worktree.sh`, `local-gate.sh`, `test-shard.sh`, `go-cache-trim.sh`, `fetch-cipher-fixture.sh`. Delete `.github/scripts/embed-standins.sh`.

- [ ] **Step 1: CI.** The `js` job sets up Go and Node, runs `npm ci --ignore-scripts`, `npm test` and `node build.mjs` in `jspage/`, then `git diff --exit-code internal/jsassets jspage`; the frontend suite stays. Every step that fetched, cached or stood in for Node files goes from all jobs. In `test-shard.sh` the `web` shard names `internal/jshost internal/jsworker` in place of `internal/bgutils/sidecar`, and the Windows shards that need the real player fetch it for `internal/jsworker` and `internal/cipher`.
- [ ] **Step 2: The rest.** `release.yml` loses its Node steps and nothing else. The Dockerfile loses its first stage and the download; its base image and `HOME=/data` stay, with new reasons. `vuln-scan.yml` runs `npm audit --audit-level=moderate` in `jspage/` and loses the Node pin check. Dependabot watches `/jspage` (meriyah and astring still held to ejs) and ignores `modernc.org/libquickjs`, because a new engine needs newly compiled files.
- [ ] **Step 3: Verify.** `bash .github/scripts/test-shard.sh --check` passes. `bash .github/scripts/local-gate.sh --full` passes. `docker build .` works for `linux/amd64` and `linux/arm64`, and `image-smoke.sh` passes. A worktree made by `new-worktree.sh` builds and tests with nothing copied into it but the cipher fixtures.
- [ ] **Step 4: Commit** `ci: build and test without Node in the program`.

### Task 17: Documents and rulings

**Files:** `docs/spec/platform-services.md`, `operations.md`, `design-philosophy.md`, `architecture.md`, `data-and-storage.md`, `user-interfaces.md`, `upstream-ports.md`, `vision-and-purpose.md`, `security.md`, `appendix-metrics.md`, `appendix-owner-rulings.md`; `SPEC.md`, `CLAUDE.md`, `README.md`, `BUILDING.md`; under `docs-site/docs/`: `configuration/` (`index`, `disk-memory-connectivity`, `updates-bgutils-twitch`, `network`, `notifications`), `guide/` (`youtube`, `notifications`, `terminal-ui`, `web-dashboard`, `storage`, `ytdlp-plugin`), `getting-started/` (`installation`, `docker`, `updating`), `help/` (`faq`, `troubleshooting`), `reference/` (`api`, `cli`), `index`; `docs-site/mkdocs.yml`; `.claude/skills/moombox-upstream-porting/SKILL.md`, `moombox-settings/SKILL.md`.

- [ ] **Step 1: Write them.** Line references for each file: section 6.7 of `D:/Git/Moombox/.superpowers/sdd/2026-12-28-token-runtime/notes/map_of_touchpoints.md`. The rulings page records the owner's four decisions of 2026-12-28 and that they replace the last step of RV-11 and goja as RV-12's engine, and settle RV-14. `design-philosophy.md` replaces "one long-running subprocess" with "a helper process lives only while it works". `upstream-ports.md` gains the QuickJS and jsdom pins, the ejs-ahead note and how to use it, and QuickJS's open flaws from `notes/go_engines.md` section 8. The settings reference says what `maximum_timeout = 30` means on a slow board.
- [ ] **Step 2: Verify.** `go test ./internal/docs/` and `mkdocs build --strict` pass. `git grep -niE "sidecar" -- docs docs-site SPEC.md README.md BUILDING.md CLAUDE.md` finds only chat, resume and cookie sidecars, the event names, rulings, and history.
- [ ] **Step 3: Commit** `docs: the script worker`.
- [ ] **Step 4: Merge** to `main` locally with `--no-ff` after a whole-branch review and a green `local-gate.sh --full`. Do not push.

### Task 18: The live checks

**Files:** Create `internal/potoken/live_test.go`, `tools/session-report/main.go`. Create `internal/engine/forced403_on.go`, `forced403_off.go`. Modify `.github/scripts/live-tests.sh`, `tools/live-tests/`, `docs/spec/operations.md`.

- [ ] **Step 1: `TestLiveTokensAreAccepted`** (group `tokens`, signed out, needs a live video ID): makes `MOOMBOX_LIVE_TOKENS` tokens per route (default 2); on one itag 140 link past 45 s of age each token gets HTTP 200 twice, while no token and a damaged token get 403. It prints counts and sizes only. Reference: `research/token-runtime:research/runtime/cmd/accept/main.go`.
- [ ] **Step 2: The groups.** `tokens` is new; `cipher` runs `TestLiveCurrentPlayerSolves`; `bgutils`, `goja` and `pot-accept` go, and `all` is `youtube twitch tokens cipher`.
- [ ] **Step 3: `tools/session-report`** drives a built program through the prototype's session (idle, live recording, three tokens, a video) in a folder of its own and prints private memory by phase and the three cold times, on Windows and Linux. Reference: `harness/e2e_last.py` and `finalbench.py` in the research folder.
- [ ] **Step 4: A 403 on demand.** The build tag `forced403` makes `internal/engine` read one successful segment answer, the 300th of a capture, as a 403. Without the tag the hook is an empty inlined function. Only the proof uses it.
- [ ] **Step 5: Run each once.** `bash .github/scripts/live-tests.sh tokens`, then `cipher`, then the session report. All pass; the report is inside the spec's targets.
- [ ] **Step 6: Commit** `test(live): are the tokens accepted, and what does a session cost`.

### Task 19: The proof

No code. Everything runs on local builds made with `release.yml`'s flags. Record each result in `docs/spec/operations.md` under the release, with date and numbers. One failure stops the release.

- [ ] **1.** The owner pushes `main`; CI is green in all flavours.
- [ ] **2.** `live-tests.sh tokens` with `MOOMBOX_LIVE_TOKENS=5` on Windows, Linux x64 (WSL) and emulated arm64 (Docker), on two different days. Two of each five use homepage data more than an hour old. Every token is accepted.
- [ ] **3.** `live-tests.sh youtube cipher` with the owner's session.
- [ ] **4.** Signed out: a live capture of an hour with a `forced403` build, which must go on recording after its 403, and a video; both pass ffprobe. The video also in the Docker image, as its default user and with `--user 1234:1234`, twice with the same volume; the second run prepares no player.
- [ ] **5.** `tools/session-report`: idle at most 35 MB, peak at most 130 MB, cold token within 1.5 s, known player within 0.15 s, Windows program at most 52 MB.
- [ ] **6.** Update and rollback, on Windows and Linux: build v2.10.4 from its tag with only `apiBaseURL` and `updatePublicKeyHex` changed, serve it a signed manifest and a build of this release from localhost, and update. The new version runs, the old Node folder is gone, no worker is left. Then the same with a build that fails at boot: 2.10.4 comes back and works. Started with `-js-worker 1`, the released 2.10.4 and 2.8.10 exit with an error and create nothing.
- [ ] **7.** A day on Windows with a video every hour: no worker left between jobs, handles and memory of the main program steady.
- [ ] **Release notes** (for the owner's tag): Node is gone and why that is good news (memory, size, no unpacked files); the three settings are gone; whoever had `use_sidecar = false` gets YouTube tokens again, which no longer costs memory between downloads; the new warnings.
- [ ] **Finish:** delete this plan, the spec, the design's `.superpowers` kit and the branch `research/token-runtime` once the release has shipped. Tagging and releasing are the owner's.
