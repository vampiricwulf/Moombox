# syntax=docker/dockerfile:1

# Moombox container image — two stages:
#
#   1. build    (golang) Cross-compiles the moombox binary for the target
#                        platform.
#   2. runtime  (debian) ffmpeg + CA certs + the binary + an entrypoint
#                        that seeds a Docker-appropriate config.toml.
#
# Stage 1 runs on the build host's native architecture ($BUILDPLATFORM) —
# Go cross-compiles without emulation (CGO_ENABLED=0). Only the small
# runtime stage runs under emulation for foreign-arch builds.
#
# The binary is static and would run on any base. The base is Debian for
# what stands beside it: FFmpeg and ffprobe from one package, and the tools
# that the entrypoint and the healthcheck call. The healthcheck needs bash
# (it opens /dev/tcp), and operators have it in their own copies of
# docker-compose.yml: on a base without bash, their containers would turn
# unhealthy.
#
#   docker build -t moombox .
#   docker build --platform linux/arm64 -t moombox:arm64 .

# ── Stage 1: Go build ────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

# VERSION/COMMIT default to empty: the binary then reports the version
# hardcoded in cmd/moombox/main.go. CI overrides both from the git tag.
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=
ARG COMMIT=
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w${VERSION:+ -X main.version=$VERSION}${COMMIT:+ -X main.commit=$COMMIT}" \
    -o /out/moombox ./cmd/moombox

# ── Stage 2: Runtime ─────────────────────────────────────────────────────
FROM debian:bookworm-slim

# The apt options change nothing on a healthy mirror. Without them apt gives
# up only on total silence and never tries a failed download again, and this
# runs once per architecture, the arm64 one under emulation: a mirror that
# trickled bytes once hung a CI run for 22 minutes (see ci.yml).
RUN apt-get -o Acquire::Retries=3 -o Acquire::http::Timeout=30 update \
    && apt-get -o Acquire::Retries=3 -o Acquire::http::Timeout=30 install -y --no-install-recommends ffmpeg ca-certificates tzdata \
    && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/moombox /usr/local/bin/moombox
COPY --chmod=755 docker/entrypoint.sh /usr/local/bin/moombox-entrypoint

# /data holds everything: config.toml, database, logs, staging, finished
# downloads, and the compiled YouTube players (HOME=/data → /data/.cache).
# Mount a volume here. World-writable so `user:` overrides work without a
# chown.
RUN mkdir -p /data && chmod 777 /data
WORKDIR /data

# HOME=/data puts the compiled YouTube players on the volume, so a recreated
# container finds them instead of compiling them again. A `user:` override
# needs it too: Moombox takes its single-instance lock under HOME, which
# Docker sets to / for a user the image does not know. MOOMBOX_NO_TUI
# keeps the app headless even when the container is started with a TTY.
ENV HOME=/data \
    MOOMBOX_NO_TUI=1

EXPOSE 774

ENTRYPOINT ["/usr/local/bin/moombox-entrypoint"]
