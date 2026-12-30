# Building Moombox from Source

This document covers prerequisites and build commands for Moombox on Windows and Linux.

## Prerequisites

- **Go 1.27+** — https://go.dev/dl/ (go.mod carries `toolchain go1.27.5`; any Go ≥ 1.21 auto-downloads it)
- **FFmpeg** — only required at runtime, not at build time

That is all: a fresh checkout builds with `go build` and no other step. Node.js is needed only to [update jsdom, ejs or the script engine](#updating-jsdom-ejs-or-the-script-engine) and to run the node test suites.

## Build Commands

### Windows x64 (native)

```bash
go build -o Moombox.exe ./cmd/moombox
```

With version info (release builds):
```bash
go build -ldflags "-s -w -X main.version=X.Y.Z -X main.commit=$(git rev-parse --short HEAD)" -o Moombox.exe ./cmd/moombox
```

### Linux x64 (cross-compile or native)

```bash
GOOS=linux GOARCH=amd64 go build -o moombox-linux-amd64 ./cmd/moombox
```

### Linux arm64 (cross-compile)

```bash
GOOS=linux GOARCH=arm64 go build -o moombox-linux-arm64 ./cmd/moombox
```

Cross-compiling Linux binaries from a Windows dev box uses the same env vars — Go handles the toolchain transparently because Moombox uses `CGO_ENABLED=0`.

### Docker image

The `Dockerfile` cross-compiles the binary inside the image build — no local Go toolchain needed:

```bash
docker build -t moombox .
docker build --platform linux/arm64 -t moombox:arm64 .   # cross-build via buildx
```

The runtime stage is Debian with FFmpeg installed, and an entrypoint that seeds a container-appropriate `config.toml` (`network_access = "lan"`, all state under `/data`) on first run. See `docker-compose.yml` for the recommended run configuration.

## Windows Resource Embedding (optional)

Moombox.exe ships with an embedded icon, manifest, and version info on Windows. CI generates these at build time via `go-winres`. For local Windows builds with the icon:

```bash
go install github.com/tc-hib/go-winres@latest
cd cmd/moombox
go-winres make --arch amd64
cd ../..
go build -o Moombox.exe ./cmd/moombox
```

The generated `.syso` files are gitignored. Skipping this step produces a working `Moombox.exe` without the embedded icon/version info.

## Updating jsdom, ejs or the script engine

Moombox runs two bundled scripts for YouTube: jsdom, the page that Google's token check runs on, and yt-dlp's ejs, the safety net behind Moombox's own signature solver. The npm project in `jspage/` turns them into the compiled files in `internal/jsassets/`. Those are committed, which is why an ordinary build needs neither that folder nor Node.js.

After a change in `jspage/`, make them again. This needs Node.js 22 or later beside Go:

```bash
cd jspage
npm ci --ignore-scripts && node build.mjs
```

Commit every file it writes. `go test ./internal/jsassets/` fails when the committed files no longer match their sources, and CI builds them from scratch and compares.

For a new version of the script engine (`modernc.org/libquickjs`), change two things first: the version in `go.mod`, and `Version` in `internal/jsengine/engine.go`. Moombox keeps compiled players on its users' disks, and goes by `Version` when it decides whether the engine can still load them. Then make the files as above, and run `go test ./internal/js...`. It fails when the two versions differ.

`jspage/README.md` describes each kind of update, and what to check after it.

## Signing Releases

Release artifacts are signed with Ed25519 via `cmd/sign`. CI runs this with the private key stored as a GitHub Actions secret (`SIGNING_KEY`). The corresponding public key is hex-embedded in `internal/updater/signing.go` and verifies updates at runtime.

To sign a binary locally (for testing):
```bash
SIGNING_KEY=<hex-encoded-private-key> go run ./cmd/sign Moombox.exe
# Produces Moombox.exe.sig (64-byte Ed25519 signature)
```

To generate a new key pair (for setting up a fresh signing chain):
```bash
go run ./cmd/sign -genkey -out keys.txt
# Writes keys.txt (mode 0600), prints the public key and where the private key goes
```

## Tests

```bash
go test ./...                                       # all tests
go test -v ./internal/engine/...                    # one package, verbose
go test -v -run TestParseDash ./internal/engine/... # one test
go vet ./...                                        # static analysis
```

`bash .github/scripts/local-gate.sh` runs the checks of CI's lint job on the tree you are in (`--full` adds the node suites, the whole Go suite and a race run), and `bash .github/scripts/new-worktree.sh <branch>` makes a git worktree that already has the real YouTube player some tests read and the frontend's test packages. On Windows, go test needs `GOTMPDIR` set to a directory outside `%TEMP%`, spelled with backslashes; both scripts set it when it is unset, and the header of `local-gate.sh` says why. `t.TempDir` makes its directories in `GOTMPDIR` too, beside the go command's build directories, and a run that is killed leaves both behind: `bash .github/scripts/local-gate.sh --prune-gotmp` removes them (run it only while no go command is running in any worktree) and lists every other entry it left. Keep scratch files of your own out of that directory.

go test runs each package's tests in the package's own directory, so a test that writes to a relative path (a config built from `config.Defaults()`, whose `./output` and `./staging` a handler then creates; a file named without a directory; `C:\Moombox\staging`, which is only a relative name on Linux) writes beside the source. Every tested package's `TestMain` runs its tests through `treeguard.Run` (`internal/treeguard/treeguard.go`), which fails the run and names what it left when anything new is in the package directory afterwards; write such files under `t.TempDir()`. The leftovers are kept for inspection, so it is the first run after a leak appears that fails. `TestEveryTestedPackageRunsTheGuard` fails a tested package that has no such `TestMain`, so a new package needs one too: `func TestMain(m *testing.M) { os.Exit(treeguard.Run(m)) }`.

## CI Workflows

- **`.github/workflows/release.yml`** — runs on tag push (`v*`). Runs the test suite on the tagged commit beside the build, reported in the same run but gating nothing, and builds and signs all three platforms, creates a GitHub release with the matching assets and a body listing all download links, and publishes the Docker image. Run it by hand ("Run workflow") for a dry run: every step runs and nothing is published (the image is not pushed; the release upload goes to a draft the job deletes). A tag must equal the version in `cmd/moombox/main.go` or the release fails.
- **`.github/workflows/ci.yml`** — runs on every PR/push to `main` (and by hand), as parallel jobs: `lint` (gofmt, `go mod tidy -diff`, vet for linux/amd64, windows/amd64 and linux/arm64, staticcheck for linux and windows, build and the cross-builds), `js` (the node suites of `jspage/` and of the frontend, and a build of `jspage/` from scratch, which has to give the committed files), and the Go test suite in three flavours — linux, race and windows — each split by package into shards that `.github/scripts/test-shard.sh` defines. `bash .github/scripts/test-shard.sh <flavour>/<shard>` (e.g. `race/worker`) prints the packages one shard runs. Also the test job release.yml runs beside each release.
- **`.github/workflows/vuln-scan.yml`** — weekly, and on manual dispatch: `govulncheck` over the Go module for linux and for windows, and `npm audit` over both npm projects (`jspage/` and `web/tests/`).
- **`.github/workflows/docker-publish.yml`** — called by release.yml on a tag, or run by manual dispatch. Builds the linux/amd64 image first and starts it once (`.github/scripts/image-smoke.sh`: `--version` through the entrypoint on an empty `/data`), then builds the multi-arch (linux/amd64 + linux/arm64) Docker image and pushes it to `ghcr.io/vampiricwulf/moombox` (release tags → `X.Y.Z`, `X.Y`, `latest`; manual dispatch on `main` → `edge`). Only a tag push or a run on `main` pushes; a manual run on a tag only builds — but that holds only for tags newer than `v2.9.9`, because a manual run on a tag uses that tag's copy of the workflow.

## Profiling

For memory or CPU investigations, set `MOOMBOX_PPROF=1` before launching. Moombox then exposes the standard Go `net/http/pprof` endpoints on `localhost:6060` (loopback-only). Off by default with zero overhead when unset.

```bash
MOOMBOX_PPROF=1 ./moombox-linux-amd64
# In another terminal:
go tool pprof http://localhost:6060/debug/pprof/heap     # live heap
go tool pprof http://localhost:6060/debug/pprof/profile  # 30s CPU profile
```
