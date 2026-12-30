# Security

## Scope

This document defines the security architecture of Moombox's HTTP server, authentication system, authorization model, and binary update verification. It covers the middleware stack, CSRF protection, session management, IP-based access control, client-IP resolution behind trusted reverse proxies, the passwordless-external-access policy, rate limiting, Content Security Policy, TLS configuration, Ed25519 update signing, the browser-profile-directory guard and its read-only boundary, the scripts that Moombox runs for YouTube, and panic recovery requirements. Every security-relevant decision and its rationale is documented here so that an AI or developer can understand and maintain the security posture without guessing.

## Rules and Constraints

These are hard rules. They are not guidelines, suggestions, or aspirations. An AI assisting with Moombox development must follow these without exception:

- **Middleware order is critical and MUST be maintained.** The middleware chain is applied in this exact order: RequestID, Drain, Recovery, IPGate, HostGate, CORS, SecurityHeaders, CSRF, MaxBodySize, Compression, Auth. (`chimiddleware.RequestID` runs first so recovery/log lines can be correlated to a request; `DrainMiddleware` sits ahead of `RecoveryMiddleware` so its shutdown 503 cannot be disturbed by a panic in a later middleware. The nine security-relevant middlewares from Recovery onward are documented individually below. IPGate and HostGate run ahead of CSRF because CSRF logs every refused origin: a peer the IP gate refuses must not be able to fill the log, and every dashboard it is broadcast to, with lines it chose.) Reordering can create security vulnerabilities (e.g., moving Auth before IPGate would break local-network trust; moving CSRF after Auth would leave authenticated routes unprotected against cross-site request forgery).
- **CSRF uses Origin/Referer validation, NOT CSRF tokens.** Moombox does not generate or validate CSRF tokens. It validates the Origin or Referer header on mutating requests (POST, PUT, DELETE) against the configured network_access level. This is sufficient because the server controls CORS preflight responses and does not grant cross-origin access to untrusted origins.
- **TUI bypasses CSRF via the X-Internal-Token header.** The TUI is a same-process client that cannot send Origin/Referer headers. It sends a 16-byte random hex token (generated at server startup) in the `X-Internal-Token` header. The comparison uses `crypto/subtle.ConstantTimeCompare` to prevent timing side-channels.
- **Loopback and private IPs skip authentication.** Requests from 127.0.0.1, ::1, and private IP ranges (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7, link-local addresses — plus 100.64.0.0/10 under `lan` only, see [Private IP Detection](#private-ip-detection)) bypass the AuthMiddleware entirely. Authentication is only enforced for external (non-local, non-LAN) clients when a password is configured.
- **Ed25519 signature verification before binary swap.** Self-updates download the release's signed manifest, a new binary and its `.sig` file. The manifest's signature, the binary's signature and the binary's SHA-256 against the manifest are all verified against the embedded Ed25519 public key before any file rename operations occur. Any failure aborts the update, and a release with no manifest is refused for auto-update (see [Release Manifest](#release-manifest)).
- **X-Forwarded-For is ignored unless the direct peer is a declared trusted proxy.** `ExtractIP` never reads proxy headers — it is `net.SplitHostPort(r.RemoteAddr)` and nothing else. Every trust decision instead calls `EffectiveClientIP(store, r)`, which returns `ExtractIP(r)` unless the *direct peer* matches an entry in `network.trusted_proxies`; only then does it walk `X-Forwarded-For` right-to-left past trusted hops (rightmost-untrusted). `trusted_proxies` is empty by default, so the default posture is identical to never trusting the header. A client-forged `X-Forwarded-For` never matters: either the peer is untrusted and the header is ignored, or a trusted proxy appended the real address to the right of the forgery. See "Client IP Resolution and Trusted Proxies" below.
- **Loopback-gated endpoints always use the direct peer address.** `LoopbackOnly`, `IsLoopbackRequest`, first-time password setup, the setup wizard, and the four cookie auto-setup endpoints call `ExtractIP` directly and MUST continue to. "Arrived over this machine's loopback interface" is a physical-access signal, and no forwarded header may ever confer it.
- **All goroutines must have panic recovery.** Every goroutine in the application — HTTP handlers, background workers, database callbacks, monitor callbacks — must include a `defer func() { if r := recover(); r != nil { ... } }()` block. A panic in one subsystem must never crash the application. This is enforced at multiple layers: RecoveryMiddleware for HTTP, `safeCallJobUpdate`/`safeCallJobsChange` for database subscribers, and inline defers for all other goroutines.
- **Script from the network runs in the script worker and nowhere else.** The main program never runs any, and BotGuard's script is not even fetched before `canonicalizeChallenge` (`internal/botguard/rule.go`) has accepted its address. No part of that rule may be relaxed. See [Script from the Network](#script-from-the-network).
- **Twitch GQL response bodies never reach a log line or an error string.** `gqlRequest` (`internal/twitch/api.go`) reports a failed Twitch GQL call by status code and body SIZE — `gqlBodySize` (`internal/twitch/api.go`) renders `"<n>-byte body"`, never the bytes — at all five failure arms, and its retry line logs `op`/`attempt`/`delay`/`prev_status`, never the previous error. The reason is concrete: an intermediary's error page can echo the request's `Authorization: OAuth …` header, and Moombox fans log lines out over the WebSocket to the dashboard and the TUI. The message prefixes are load-bearing and unchanged: `classifyProbeErr` (`internal/worker/probe_classify.go`) reads `http 5`/`http 4` out of `gql http <code> (` positionally, and the auth arm's `gql auth failure (<code>) (` deliberately contains neither substring, which is what keeps a 401 in the network (keep-waiting) class. This rule is scoped to GQL on purpose: `FetchHLSMasterPlaylist` (`internal/twitch/hls.go`) deliberately carries what an HLS playlist error body says in its returned error — a different, non-GQL response, kept for yt-dlp parity so subscriber-only/geoblocked/other failures stay distinguishable — and is not a violation of this bullet; do not remove it on the theory that this rule covers it.

  It carries it through `usherErrorText`: a JSON body is rendered as yt-dlp's `error_code: error` from its first entry, with the entry's `url` never shown, and only a non-JSON body keeps a bounded prefix, passed through `redact.MediaText` (see "Usher Errors" in `platform-services.md`). Nor is the 200 path: `parseGQLBody` (`internal/twitch/api.go`) renders only the modelled `errors[0].message` field decoded from Twitch's own JSON error envelope (into `gql error`, `gql batch error` and one partial-failure `Warn`), never the raw bytes — a body that is not JSON fails `json.Unmarshal`, and the decoder's own error carries at most one character of it.

---

## Middleware Stack

The middleware chain is applied in `NewServer()` in `internal/web/server.go`. The order is load-bearing — each middleware depends on the ones before it having already executed, and moving any middleware out of position can create security gaps.

Two non-security middlewares run ahead of everything numbered below: `chimiddleware.RequestID`, then `s.DrainMiddleware` (which short-circuits with 503 once `StartDrain` is called, and is placed before `RecoveryMiddleware` so a later panic cannot disturb that path). The numbering below starts at `RecoveryMiddleware` and covers the security-relevant chain.

### 1. RecoveryMiddleware

**Purpose:** Catches panics in HTTP handlers and returns a structured 500 response instead of crashing the server process.

**Behavior:**
- Wraps the `http.ResponseWriter` in a `recoveryWriter` that tracks whether headers have already been sent to the client.
- If a panic occurs and headers have not been sent, it writes a `500 Internal Server Error` JSON response: `{"error":"Internal server error"}`.
- If headers have already been sent (partial response written), it cannot write a new status code — the connection is effectively broken, but the server survives.
- Logs the panic value, the method, the request path (never the query string), the peer, the request ID and the stack that panicked at Error level. The stack is one line of `function (file:line)` frames, innermost first and at most 32 of them, built from program counters rather than `debug.Stack`, which prints each frame's raw argument words — the one part of a trace that comes from the request rather than the code.

**Why it is first of these:** it catches panics raised anywhere downstream — every numbered middleware below it, plus the handler — with the request ID on its line. `RequestID` and `Drain` run ahead of it and sit outside that cover by design (see the note above), as does the WebSocket upgrade, which `interceptUpgrades` takes ahead of the router: `HandleUpgrade`'s own recover stands in there (see [Recovery Layers](#recovery-layers)). A panic in any of those, or in `interceptUpgrades`' own gates, reaches `outermostRecovery`, the server's outermost handler (`serverHandler`): it logs the panic as this middleware does, without a request ID (`RequestID`, inside it, need not have run), and answers the same 500 when nothing has reached the client, or hands the panic back to `net/http` as `http.ErrAbortHandler`, which drops the connection without a report of its own, when something has. Before it such a panic was logged nowhere: `net/http` recovers it per-connection and writes its report to the server's `ErrorLog`, which Moombox discards (see [HTTP Server Hardening](#http-server-hardening)), and the client saw an aborted connection.

**Source:** `RecoveryMiddleware` in `internal/web/server.go`.

### 2. IPGateMiddleware

**Purpose:** Restricts HTTP access based on the `network_access` configuration level and the client's IP address.

**Behavior by network_access level:**
- `external` / `public`: All IPs allowed.
- `lan`: Only loopback (127.0.0.1, ::1) and private IPs (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7, link-local unicast, and — on this mode only — the 100.64.0.0/10 shared address space Tailscale uses). External IPs receive `403 Forbidden`.
- `localhost` (or unset default): Only loopback IPs. Everything else receives `403 Forbidden`.

**IP extraction:** Uses `EffectiveClientIP(store, r)` — the direct peer address unless that peer is listed in `network.trusted_proxies`, in which case the rightmost-untrusted `X-Forwarded-For` hop. With the default empty `trusted_proxies` this is exactly `ExtractIP(r)`. The shared helper `ipAllowedByNetworkAccess` applies the policy for every branch, so the routed chain and the WebSocket upgrade path (which bypasses the router entirely — see `Server.Start` in `internal/web/server.go`) cannot drift apart.

**Private IP detection:** The `isPrivateIP` function checks against pre-parsed CIDR blocks (parsed once at package init to avoid per-request overhead) and also treats `IsLinkLocalUnicast()` addresses (fe80::/10 IPv6, 169.254.0.0/16 IPv4) as private, since phones on LAN often connect via IPv6 link-local. The gate reads it through `isLocalIPFor`/`isPrivateIPFor`, which add 100.64.0.0/10 on `lan` — see [Private IP Detection](#private-ip-detection).

**Additional route-level gating:** The `LoopbackOnly` middleware is applied to specific routes (`/get_pot`, `/invalidate_caches`, `/invalidate_it`) that must only be accessible from the local machine regardless of `network_access` config. Four more routes are gated INLINE in their handlers, in the first-run wizard's shape rather than through the middleware: `POST /api/cookies/auto-setup/start`, `/finish`, `/cancel` and `/abandon` (`requireLoopbackForBrowserSetup`, `internal/web/routes/cookies.go`). The first three open, finish and close a headed browser window on the host's screen, and under `network_access = "lan"` nothing else would stop a LAN device from putting one on a screen it cannot see. They answer **403** rather than the wizard's 401 because `app.js` reloads the page on any 401 outside `/api/auth/`, and the refusal names `POST /api/cookies/import` — which stays open to any authenticated client by owner ruling — as the remedy that works from anywhere. `/abandon` opens nothing and is gated for the opposite reason: it RELEASES. Where `setupBrowserGone` cannot answer (a failed job creation or assign, an unadopted Linux process group, an unreadable `/proc`, darwin, the fallback build) it clears the setup slot, so one unauthenticated LAN POST destroyed a sign-in the host operator was in the middle of. It is free to gate because the beacon only ever fires from a tab that completed a `/start`, which is itself loopback-only.

**Source:** `IPGateMiddleware`, `ipAllowedByNetworkAccess`, `LoopbackOnly`, `ExtractIP`, `EffectiveClientIP`, `isPrivateIP`, `isLoopback` in `internal/web/middleware.go`.

### 3. HostGateMiddleware

**Purpose:** On `localhost` and `lan` (and the unset default), refuses a request whose `Host` names something the origin policy would not admit — the DNS-rebinding read path.

**Why it exists:** CSRF and the WebSocket upgrade refuse a mutating request or an upgrade whose `Origin` is a DNS name on these modes, but a GET carries no Origin check. A page on `attacker.example` whose name was rebound to `127.0.0.1` (or a LAN address) could `fetch("/api/config")` same-origin, and the server — seeing a loopback or private peer, which skips authentication — answered it: notification webhook URLs, channels, job lists, logs and recordings. The browser cannot hide the `Host` it was told to use, so the `Host` (the effective one: `X-Forwarded-Host` from a trusted proxy, else `r.Host`) is held to the same rule `isAllowedOrigin` applies to an `Origin`: a loopback literal or `localhost` (plus, on `lan`, a private literal), or a LITERAL certificate SAN. That is exactly the set these modes already require for the dashboard's own POSTs and socket (see CORSMiddleware above), so no working access path is lost; an install reached by a DNS name needs a certificate naming it, or access by IP / `localhost`. A refusal is `403 {"error":"Forbidden: unrecognized host — …"}`.

**On `external` / `public`:** those modes are meant to be reached by DNS names, so only the peers that skip authentication — loopback and private, by `EffectiveClientIP` — are held to a host rule (`externalHostRefused`): a DNS-name `Host` must be a certificate SAN — a wildcard SAN covering it counts, as it does for these modes' `Origin` check (`hostInSANs` with wildcards allowed), so a page loaded by a name the certificate covers can also read what it may already drive — `localhost`, or the host of `network.public_url`; an IP literal always passes, since a rebinding attack arrives under a DNS name. The certificate attestation on `Origin` never engages for a GET, so without this a page rebound to the server's LAN address read `/api/config` — notification webhook tokens included — from a LAN browser, the peer skipping the password. A public peer is not the rebinding victim and is not checked. The WebSocket upgrade, which bypasses the router's chain, applies the same rule (`interceptUpgrades`, `internal/web/server.go`). A request with no `Host` at all (HTTP/1.0) passes; a browser always sends one.

**Source:** `HostGateMiddleware` in `internal/web/middleware.go`.

### 4. CORSMiddleware

**Purpose:** Validates `Origin` headers on cross-origin requests and sets appropriate CORS response headers based on the `network_access` configuration.

**Behavior:**
- If an `Origin` header is present and the origin is allowed (determined by `isAllowedOrigin` against the `network_access` config), it sets:
  - `Access-Control-Allow-Origin` to the requesting origin (not `*`).
  - `Access-Control-Allow-Methods`: GET, POST, PUT, DELETE, OPTIONS.
  - `Access-Control-Allow-Headers`: Content-Type, Authorization, X-Requested-With.
  - `Access-Control-Allow-Credentials`: true.
  - `Access-Control-Max-Age`: 86400 (24 hours).
- OPTIONS preflight requests receive a `204 No Content` if the origin is allowed, or `403 Forbidden` if not.
- Origin validation uses `url.Parse` for proper URL parsing — no substring matching.

**Origin allowance rules by network_access level:**
- `localhost`: Only loopback IPs and `localhost` — on the port the dashboard is served on (the port rule below).
- `lan`: Loopback + `localhost` + private IPs — on the port the dashboard is served on (the port rule below).
- `external` / `public`: **Only an origin that names the request's own host.** The Origin (or Referer) authority is compared against `r.Host` — or against `X-Forwarded-Host` when the direct peer is listed in `network.trusted_proxies`, the same trust rule `EffectiveClientIP` applies. Hosts must match; ports must match as well once either side writes one, each defaulted from its own scheme (the request's scheme comes from `r.TLS`, or from `X-Forwarded-Proto` when `trust_forwarded_proto` is on). Two portless authorities compare by host alone, so a TLS-terminating reverse proxy that forwards the client's `Host` verbatim needs no extra configuration. See `sameSiteOrigin` in `internal/web/middleware.go`.

  **Certificate attestation.** When a TLS certificate is loaded and it is not the placeholder Moombox generates for itself, the origin's host must ALSO appear among that certificate's SANs — `identityHosts` and `hostInSANs` in `internal/web/middleware.go`, sourced from `IdentitySANs` in `internal/web/tls.go`. This is an additional requirement on top of the same-host comparison, not a substitute for it, and it is what refuses a DNS-rebinding page: such a page controls both `Host` and its own `Origin`, so the same-host comparison alone compares two values the attacker chose, but `attacker.dns` appears in no certificate Moombox holds. Moombox's own self-signed certificate is deliberately excluded — its SANs are `localhost`, `127.0.0.1`, `::1` and whatever interface addresses the machine had at first start, which name the machine rather than the address an operator points a browser at, so treating them as an allowlist would refuse every external install reached by a DNS name or a NATed public address.

  An install with no certificate, or with only the placeholder, is not narrowed by it. A `*.` SAN matches one label — but only here, on `external`/`public`, where the same-host comparison above already pins the origin's host first, so the wildcard can only NARROW which same-host requests still pass. The `localhost` and `lan` policies (and the unset default) gain the SAN list as a widening only, and admit a LITERAL SAN name alone, never a wildcard: those arms have no host comparison in front of them, so a wildcard there would let any sibling of an operator's wildcard certificate — a stale or attacker-registered subdomain under `*.example.com` — act as an allowed cross-origin request against a loopback-only install. An install holding a real (literal) certificate for its own hostname keeps the WebSocket it has today either way; see `hostInSANs` in `internal/web/middleware.go`.

  **Operator consequence:** once a non-placeholder certificate is loaded, reaching the dashboard by a name or address that certificate does NOT attest is refused on `external`/`public` — the same `403 {"error":"Forbidden: invalid origin"}` as any other mismatched origin. The fix is to add that name to the certificate's SANs; a certless or placeholder-only install is unaffected, because the self-signed placeholder never narrows this check. On `localhost`/`lan`, an install reached by a DNS name needs an operator certificate whose SANs name it, or access by IP / `localhost`; since the upgrade shares the decision, that applies to the WebSocket as well as to POSTs — and, through HostGateMiddleware, to every request.

  **Not covered:** a rebinding attacker who also controls DNS for a name the certificate attests. **Residual:** a proxy listed in `network.trusted_proxies` that does not itself set or overwrite `X-Forwarded-Host` lets its peer choose the host the Origin is compared against. A browser cannot reach that path — `X-Forwarded-Host` is not a CORS-safelisted request header, so setting it cross-origin needs a preflight this server refuses — and a non-browser client that can set arbitrary headers could already pass the check by sending `Origin` equal to the request's `Host`. Configure the proxy to set the header; do not rely on its absence.
- Default (unset): Same as `localhost`.

**The port rule on `localhost` / `lan` (and the unset default).** The IP class names a machine, not a program: trusted on any port, a loopback or private origin would let a page any other service on a trusted address serves — a dev server on `127.0.0.1:3000`, a router or NAS admin page on the LAN — pass CSRF, be echoed by CORS with credentials, and open the WebSocket. The origin (or Referer) must therefore ALSO name a port this deployment answers on (`originPortServed`): the port the request was addressed to — the effective host's, so `X-Forwarded-Host` from a proxy listed in `network.trusted_proxies` still decides, exactly as on `external`/`public` — or the port of `network.public_url`. Both sides of the request-port comparison are defaulted from their own scheme and compared exactly, so a portless authority names its scheme's default port and no other: a router admin page at `http://192.168.1.1` (80) is not a dashboard Moombox serves over TLS on 443, and a page at `https://127.0.0.1` (443) is not one addressed on plain 80.

`sameSiteOrigin`'s two-portless leniency (`samePort`) applies only when Moombox cannot know the browser's scheme (`browserSchemeUnknown`): the direct peer is listed in `network.trusted_proxies`, the hop to Moombox is plain HTTP, and `trust_forwarded_proto` is off. That is a listed TLS-terminating proxy on 443 forwarding the browser's portless `Host`, which keeps working. An unlisted proxy doing the same looks exactly like a browser that connected on plain 80 and is refused: list it, turn `trust_forwarded_proto` on (its `X-Forwarded-Proto: https` then names 443), or set `network.public_url`. Applied to every request, the leniency would let a page at `http://192.168.1.1` pass against a dashboard on 443 — the other-service case this rule exists to close. `public_url` is the operator's statement of scheme and port and is compared defaulted, with no leniency — `https://192.168.1.5` admits 443 and nothing else. Only the port is added: the origin's host is still judged by IP class, so `http://localhost:774` and `http://127.0.0.1:774` are interchangeable against a dashboard on `:774`.

The certificate-SAN widening is held to the same port. The dashboard's own fetches and socket, the TUI (internal token, no Origin), the yt-dlp plugin (no Origin) and a reverse proxy that passes on the port the browser used — in the `Host` it forwards, or in `X-Forwarded-Host` when it is listed in `network.trusted_proxies` — are unaffected. Caddy and Traefik forward the browser's own `Host` by default. Refused by this rule, each until `network.public_url` names the address the browser types or the proxy is reconfigured: a proxy on a non-default port that does not pass that port on — one that rewrites `Host` to the upstream's and sets no `X-Forwarded-Host` or is not listed, and a listed one whose `X-Forwarded-Host` is portless, which is nginx's `$host` (`$http_host` or `$host:$server_port` carries the port) — and an unlisted TLS-terminating proxy on 443 forwarding a portless `Host` with `trust_forwarded_proto` off (above). A listed proxy's forwarded host is the authority the browser addressed; Moombox cannot recover a port the proxy dropped, and accepting any port there would reopen the rule for every other service on a trusted address. `HostGateMiddleware` compares the `Host` with itself, so the rule is a no-op there.

**Source:** `CORSMiddleware`, `isAllowedOrigin`, `originPortServed` and `browserSchemeUnknown` in `internal/web/middleware.go`.

### 5. SecurityHeaders

**Purpose:** Sets hardened HTTP response headers on every response to mitigate common web attacks.

**Headers set:**
- `X-Frame-Options: DENY` — Prevents the page from being embedded in iframes (clickjacking protection).
- `X-Content-Type-Options: nosniff` — Prevents MIME type sniffing.
- `Referrer-Policy: no-referrer` — Prevents the browser from sending the Referer header on navigation.
- `Permissions-Policy` — Disables sensitive browser APIs: accelerometer, camera, geolocation, gyroscope, microphone. Allows autoplay(self), clipboard-write(self), encrypted-media(self), picture-in-picture(self).
- `Content-Security-Policy` — Full CSP documented in the Content Security Policy section below.

**Source:** `SecurityHeaders` in `internal/web/middleware.go`.

### 6. CSRFMiddleware

**Purpose:** Prevents cross-site request forgery on mutating requests (POST, PUT, DELETE).

**Behavior — step by step:**
1. **Safe methods pass through.** GET, HEAD, and OPTIONS requests are never subject to CSRF validation. The six GET routes whose handler acts rather than reads — `GET /api/formats/{videoId}` (a YouTube extraction with the operator's cookies), `GET /api/ffmpeg/check` and `GET /api/setup/status` (each spawns the configured ffmpeg through the same 10-second `CheckFFmpegCached`; the setup wizard and the dashboard's boot fetch the latter same-origin) `GET /api/update/release-notes` (fetches from GitHub), `GET /api/jobs/{id}/audio-info` (spawns ffprobe on every call) and `GET /api/files/orphaned` (walks the whole output tree on every call) — are wrapped in `RefuseCrossSite` instead, which answers `403 Forbidden: cross-site request` when the browser marks the request `Sec-Fetch-Site: cross-site`: an `<img>` on any page open in the operator's browser could otherwise fire them at a loopback dashboard and spend the format picker's shared limiter budget (the refusal runs ahead of that limiter). Only browsers set the header, and only on a request another site's page started, so the dashboard's own fetches (`same-origin`), a second local dashboard (`same-site` — ports do not split a site), a typed URL (`none`) and every non-browser client pass. Reads are deliberately left unwrapped: no CORS is granted, so another site cannot see the answer, and an embedded thumbnail or a linked recording stays usable.
2. **Loopback-only routes are exempt — for a caller that names no origin.** The paths `/get_pot`, `/invalidate_caches`, and `/invalidate_it` are called by external Python scripts (yt-dlp) that send neither Origin nor Referer, and are protected by `LoopbackOnly` at the route level. A request to them that DOES carry an Origin or Referer takes the normal check: a browser always sends Origin on a POST, no-cors included, and `LoopbackOnly` does not stop a page open in the operator's own browser from POSTing to `127.0.0.1` cross-site. Exempt by path alone, such a page could drop the PO-token caches at will (both invalidate routes are unthrottled) or spend the 10/min `/get_pot` budget the yt-dlp plugin shares.
3. **Internal token bypass.** If the request includes an `X-Internal-Token` header whose value matches the server's startup-generated token (compared with `crypto/subtle.ConstantTimeCompare`), the request passes through. This is safe because browsers cannot set custom headers on cross-origin requests without a CORS preflight, which the server does not grant to untrusted origins.
4. **Origin/Referer required on mutating requests.** Any POST/PUT/DELETE (and other mutating method) must present either an allowed `Origin`/`Referer` header or the internal token. If neither is present, the request is rejected with `403 Forbidden: missing origin` regardless of `network_access`. Localhost / LAN access does not bypass this check: a bypass would let any local process or same-origin browser tab call state-changing endpoints (`/api/restart`, `/api/auth/set-password`, `/api/jobs/{id}/open-folder`) without browser context. Non-browser local CLIs should supply the internal token, or set `Origin` to the **same authority the request's own `Host` carries**. Under `external` / `public` the origin must name the request's own host and the same-host arm does not fold `localhost` to loopback, so a client dialling `127.0.0.1:774` sends `Host: 127.0.0.1:774` and must send `Origin: http://127.0.0.1:774` — `http://localhost:774` is refused there. On `localhost` / `lan`, where the check is an IP-class test plus the port rule, either spelling passes — on the port the request reached.
5. **Origin/Referer validation.** When a header is present, it is validated against the `network_access` config using `isAllowedOrigin`. If the origin is not allowed, the request is rejected with `403 Forbidden: invalid origin`. A refusal logs one `CSRF: origin refused` line naming the origin and the authority it was compared against, both clipped by `clipForLog` (`internal/web/middleware.go`) before they reach the dashboard's log panel. The line runs under one global budget (owner ruling R3-7, `refusalLogBudget`): the first `csrfRefusalLogBudget` (5) refusals of each minute log one line each, and the rest are counted and reported as one `CSRF: origin refused: suppressed N more in the last minute` line when the minute ends (by a timer, or by the next refusal if that comes first). The budget has no per-address key: the middleware runs after the IP and Host gates but ahead of authentication, so on `external`/`public` (and from any LAN peer on `lan`) any peer can trigger the line without logging in, a per-address budget would give each rotated IPv6 address a fresh allowance, and behind an unlisted reverse proxy every client shares one address anyway. The budget decides only what is logged; every refused request is still answered 403.

**Source:** `CSRFMiddleware` in `internal/web/middleware.go`.

### 7. MaxBodySize

**Purpose:** Limits the request body size on mutating requests (POST, PUT, DELETE) to prevent abuse and resource exhaustion.

**Behavior:**
- Default limit: 1 MB (1 << 20 bytes), applied to all mutating requests.
- GET, HEAD, and OPTIONS requests are not limited.
- Wraps `r.Body` with `http.MaxBytesReader`, which returns a `413 Request Entity Too Large` error when the limit is exceeded.
- Individual endpoints can override the limit by wrapping `req.Body` with their own `http.MaxBytesReader`. The import endpoint overrides to 500 MB.

**Source:** `MaxBodySize` in `internal/web/middleware.go`.

### 8. CompressionMiddleware

**Purpose:** Applies gzip compression to responses larger than 1 KB to reduce bandwidth usage.

**Behavior:**
- Only compresses if the client sends `Accept-Encoding: gzip`.
- Skips WebSocket upgrade requests (detected by `Upgrade` header).
- Skips video streaming endpoints (`/api/jobs/*/video`) to avoid buffering large media.
- Uses a buffered approach: accumulates response bytes until the 1 KB threshold is reached, then switches to gzip. Responses under 1 KB are sent uncompressed (the overhead of gzip headers would negate the savings).
- Implements `http.Flusher`, `http.Hijacker`, `http.Pusher`, and `Unwrap()` for compatibility with downstream code that expects these interfaces.
- Skips bodies that are already compressed: any response whose `Content-Type` starts with `image/` or
  `video/`, and any response whose handler set its own `Content-Encoding` (double-encoding would be
  undecodable). Checked at the 1 KB threshold rather than up front, because a handler sets its
  `Content-Type` while it writes. See `skipCompression` in `internal/web/server.go`.
- Reuses `*gzip.Writer` instances from a `sync.Pool` rather than allocating one per response.
- Leaves the response uncommitted when the handler panics before anything reached the wire. Committing it on the way out — the default 200 plus whatever the handler had buffered — made RecoveryMiddleware, which sits outside it, find headers sent and skip its 500, so every browser (all of them offer gzip) got an empty or half-written success instead of the error.

**Source:** `CompressionMiddleware` and `gzipResponseWriter` in `internal/web/server.go`.

### 9. AuthMiddleware

**Purpose:** Enforces authentication for external (non-local, non-LAN) clients when a password is configured. Applied last in the chain so that route-level middleware can execute first.

**Note on registration:** AuthMiddleware is registered separately from the other middleware — it is added via `s.r.Use(webServer.AuthMiddleware)` in `initServices` (`cmd/moombox/services.go`) after the server is constructed, because it requires the AuthService to be wired up first. Despite this, it is the last middleware in the chain.

**Behavior — step by step:**
1. Resolve the client IP via `EffectiveClientIP(s.configStore, r)`.
2. If the IP is loopback or private: skip auth, serve the request.
3. If `IsAuthRequired` returns false (network_access is neither `external` nor `public`, or no password hash is configured): skip auth.
4. If the request path is a public endpoint (`/api/auth/login`, `/api/auth/status`, `/ping`, `/favicon.svg`, `/login.html`, and the two credential-free scripts the login page loads, `/boot-theme.js` and `/login.js`): skip auth.
5. Check the `moombox_session` cookie. If valid (exists in the in-memory session map and not expired): serve the request — and when `ValidateSessionAndSlide` just renewed the session (see Session Management), re-issue the cookie with a fresh `Max-Age`.
6. Fallback: check the `moombox_client` cookie. If the `ClientTokenCheck` callback validates the persistent client token: issue a fresh session cookie and serve the request.
7. If unauthenticated:
   - API requests (`/api/*`): return `401 {"error":"Authentication required"}`.
   - Browser requests: serve `login.html` inline (preserves the URL bar instead of redirecting).

**Source:** `AuthMiddleware` in `internal/web/server.go`.

---

## CSRF Protection

Moombox uses Origin/Referer header validation rather than CSRF tokens. This decision is deliberate — CSRF tokens require server-side state management and careful integration with every form and AJAX call. Origin/Referer validation provides equivalent protection with less implementation complexity, given that:

1. The server controls CORS preflight responses and never grants `Access-Control-Allow-Origin` to untrusted origins.
2. Browsers reliably send the `Origin` header on cross-origin POST/PUT/DELETE requests.
3. The only clients that legitimately omit `Origin` are same-process clients (TUI), which authenticate via the internal token.

That equivalence holds on every policy. On `localhost` and `lan`, `isAllowedOrigin` (`internal/web/middleware.go`) admits only loopback, `localhost` and — for `lan` — private-IP origins, and only on the port the request was addressed to or `network.public_url`'s (the port rule, § 4. CORSMiddleware). On `external` / `public` there is no IP class left to test (every address is admissible), so the check becomes `sameSiteOrigin`: the origin must name the host the request was addressed to. Without the same-host test on `external` / `public`, `SameSite=Lax` on `moombox_session` would cover the session-riding case but nothing for a loopback or private-IP client of such an install, which `AuthMiddleware` waives before it reads any policy and `ipAllowedByNetworkAccess` admits: any page open in a LAN browser could POST `/api/restart` or delete a job, and, were CORS to reflect its origin with `Allow-Credentials: true`, read the answers too. Both halves refuse: `CORSMiddleware` reflects an origin only when `isAllowedOrigin` admits it, and the preflight branch reuses that one decision instead of recomputing it.

**Operator consequence:** a reverse proxy must forward the client's `Host` verbatim; otherwise the dashboard's own posts are refused with `403 Forbidden: invalid origin`. Listing the proxy in `network.trusted_proxies` so its `X-Forwarded-Host` is read is not a workaround — it is the alternative. The WebSocket upgrade makes the SAME decision through the same helper: `WebSocketHub.OriginCheck` (`internal/web/websocket.go`) is wired by `NewServer` to `originAllowed` (`internal/web/middleware.go`), so a proxy listed in `network.trusted_proxies` satisfies the upgrade exactly as it satisfies CSRF and CORS, and ports are compared exactly rather than wildcarded. The check runs before `websocket.Accept`, which is then given `InsecureSkipVerify` — the library's own check accepts `Origin == Host` unconditionally, which is the pair a DNS-rebinding page controls, and matches ports with `path.Match`. An upgrade carrying no `Origin` header at all is accepted: browsers always send one, and non-browser clients never do.

### Exemptions

Three categories of requests are exempt from CSRF validation:

**Safe HTTP methods:** GET, HEAD, and OPTIONS never modify state and are always exempt.

**Loopback-only routes:** `/get_pot`, `/invalidate_caches`, `/invalidate_it` are exempt when the request carries no Origin and no Referer, because they are called by yt-dlp Python scripts that send no browser headers. These routes enforce `LoopbackOnly` at the route level, so nothing outside the local machine reaches them; a request that names an origin — a browser page, which can reach loopback — is checked like any other (rule 2 above).

**Internal token bypass:** The TUI sends `X-Internal-Token` on every request via a custom `net/http.RoundTripper`. The CSRF middleware allows the request if the token matches (constant-time comparison). This is safe because browsers cannot set custom headers on cross-origin requests without a successful CORS preflight, and the server never grants preflight to untrusted origins.

### Missing Origin Handling

A mutating request that reaches the Origin check with neither an `Origin` nor a `Referer` header is rejected with `403 {"error":"Forbidden: missing origin"}` — **unconditionally**, regardless of `network_access`. The middleware does read the `network_access` value beforehand, but only the later `isAllowedOrigin` comparison consults it; the missing-header branch never does. This matches step 4 of CSRFMiddleware above.

There is no localhost/LAN exemption. Allowing missing-Origin requests from local and LAN clients would let any local process or same-origin browser tab call `/api/restart`, `/api/auth/set-password`, or `/api/jobs/{id}/open-folder` with no proof of browser context. That bypass **must not be reintroduced** (audit `reports/web.md` C-1/C-5/C-8).

The only ways a mutating request reaches a handler without an Origin/Referer header are the two exemptions listed above, both of which short-circuit before the check: a matching `X-Internal-Token` (same-process TUI), or one of the three POT endpoints (`/get_pot`, `/invalidate_caches`, `/invalidate_it`, each `LoopbackOnly` at the route level) called with no Origin and no Referer. Non-browser local CLIs must therefore send the internal token, or set `Origin` to the **same authority the request's own `Host` carries** — the rule step 4 above states in full (under `localhost` / `lan` the check is an IP-class test plus the port rule, so either spelling of loopback passes on the port the request reached; under `external` / `public` the origin must name the request's own host exactly).

---

## Authentication

### Password Hashing

**Algorithm:** scrypt with parameters N=16384, r=8, p=1, keyLen=64, saltLen=16. These are standard scrypt parameters that provide strong protection against brute-force attacks while remaining fast enough for interactive login (typically under 100ms on modern hardware).

**Hash format:** `scrypt:<salt_hex>:<hash_hex>` — stored in the TOML config file under `[network] password_hash`.

**Auto-hashing:** On startup, if the config contains a plaintext password (detected by checking if the value does not match the `scrypt:*:*` format via `IsScryptHash`), the server automatically hashes it with scrypt and writes the hash back to the config (`hashPlaintextPassword`, `cmd/moombox/services.go`). This allows users to set passwords in plaintext for convenience, with automatic conversion to a secure hash. A plaintext password longer than the login accepts (see [Password rules](#password-rules)) is hashed all the same — left as plaintext it could not be verified at all, not even as the current password of a change — and the boot warns that the login will refuse it, in the words every interactive surface refuses it with.

**Verification:** Uses `crypto/subtle.ConstantTimeCompare` to compare the computed hash against the stored hash, preventing timing side-channel attacks. A password that fails as typed and starts or ends with whitespace is checked once more, trimmed — see [Password rules](#password-rules).

**Source:** `HashPassword`, `VerifyPassword`, `IsScryptHash` in `internal/web/auth.go`.

### Password rules

**Length: 8 to 128 bytes, everywhere.** Every surface that sets the dashboard password — both first-run wizards (`POST /api/setup/complete`, the TUI's `finishAdvancedSetup`), `POST /api/auth/set-password`, and TUI Settings → Security — refuses one shorter than `PasswordMinLen` or longer than `PasswordMaxLen` with the same two messages, `Password must be at least 8 characters` and `Password too long (max 128 characters)` (`PasswordLengthError`, `internal/config/password.go`; the dashboard's twin is `passwordLengthError` in `web/public/modules/utils.js`, which the wizard and Settings check before posting). `POST /api/auth/login` and `POST /api/auth/remove-password` refuse a password over the maximum with the second message. The length is bytes of UTF-8, as the login has always counted it. Checking only the minimum (or nothing) on any one surface would let a long pasted passphrase set a password the remote dashboard could never be logged into.

**Whitespace: no surface trims a password** (owner decision, W26-09). What is typed is what is stored and what is checked — in both first-run wizards, `POST /api/auth/set-password` and the dashboard's Set Password, TUI Settings → Security, the login, and the boot-time hashing of a plaintext `password_hash`. A password that starts or ends with whitespace is accepted, never refused, and every surface that sets one warns while it is typed: `This password starts or ends with a space. It is kept as typed.` (`PasswordOuterSpaceWarning` / `PasswordHasOuterSpace`, `internal/config/password.go`; the dashboard's `PASSWORD_OUTER_SPACE_WARNING` and `bindPasswordSpaceWarning` in `web/public/modules/utils.js` put it in the input's help text, the TUI wizard under its Network step and Settings → Security under Set Password). A surface that trimmed while the login and the password changes did not would set a password, typed with a stray space at either end, that could not be logged in with, changed or removed from either UI.

For the installs those wizards set up, **every check of the password also accepts the trimmed form** of a typed password that fails as typed and starts or ends with whitespace (`VerifyPassword`, `internal/web/auth.go` — the login, set-password's and remove-password's current password, and TUI Settings → Security through `OnVerifyPassword` all verify through it). Never the reverse: a password stored with its spaces is not matched by the bare word. The second check costs one more scrypt, only for a password with outer whitespace, which the operator typing it already knows.

### Session Management

**Token generation:** 32 random bytes from `crypto/rand`, hex-encoded to produce a 64-character string.

**Storage:** In-memory `map[string]sessionEntry` protected by `sync.RWMutex`. Sessions are NOT persisted to the database — they are lost on restart, requiring re-authentication. This is intentional: session persistence would add complexity without meaningful benefit, since persistent client tokens (below) handle the "remember me" use case.

**TTL:** 24 hours (`sessionTTL`), sliding. `ValidateSessionAndSlide` — the check the middleware runs on every request — resets the session's `createdAt` once it is more than half elapsed (`sessionSlideThreshold`, 12 hours), and the middleware then re-issues the cookie with a fresh `Max-Age` so the browser does not drop it before the server would. An active session therefore never expires; an idle one expires 24 hours after its last renewal. The plain `ValidateSession` (no renewal) remains for the `/api/auth/*` routes, which only need the answer.

**Cleanup:** A background goroutine runs every hour (`sessionCleanup = 1 * time.Hour`) and evicts all sessions whose creation time is older than 24 hours.

**Cookie properties:**
- Name: `moombox_session`
- Path: `/`
- MaxAge: 86400 (24 hours)
- HttpOnly: true (inaccessible to JavaScript)
- Secure: true when the request is secure (`IsRequestSecure`): TLS is active, or `trust_forwarded_proto` is on and the request carries `X-Forwarded-Proto: https`
- SameSite: Lax

**Source:** `CreateSession`, `ValidateSession`, `ValidateSessionAndSlide`, `SetSessionCookie`, `evictExpired` in `internal/web/auth.go`; the slide-and-reissue call site is `AuthMiddleware` in `internal/web/server.go`.

### Client Token Persistence

Client tokens provide a "remember this browser" mechanism for remote clients, surviving server restarts (unlike in-memory sessions).

**Token generation:** 32 random bytes, hex-encoded (64 chars) — same as session tokens.

**Token hashing:** `<salt_hex>:<hash_hex>` (note: no `scrypt:` prefix, unlike password hashes). Uses the same scrypt parameters as password hashing.

**Token prefix:** The first 8 hex characters of the raw token are stored in the database as an indexed column. This allows efficient lookup: the server finds candidate rows by prefix, then verifies the full hash. This avoids scanning all client tokens on every request.

**Rotation:** When a user re-logs in from the same browser, the old client token is revoked and a new one is issued. This limits the window of exposure if a token is compromised.

**Metadata tracking:** Each client token record stores a label (browser/OS user-agent string), the client's IP address, and a timestamp.

**Cookie properties:**
- Name: `moombox_client`
- Long-lived (persists across browser sessions)

**Auth flow integration:** When the `moombox_session` cookie is missing or invalid, the AuthMiddleware falls back to checking the `moombox_client` cookie. If the client token is valid, a fresh session is issued (new `moombox_session` cookie set on the response) and the request proceeds.

**Expiry is enforced on the server.** `network.client_token_ttl_days` sets the cookie's `Max-Age`, but that is the client's to ignore, so the same TTL is checked against the row's `created_at` in `clientTokenFor` (`cmd/moombox/ws_wiring.go`), the one check the HTTP fallback and the WebSocket upgrade share. An expired token is refused and its row deleted; an unreadable `created_at` counts as expired.

**Revoking a token ends sessions and sockets.** A session carries no link to the token that minted it, an active session never expires, and a WebSocket's credential is checked only at the upgrade. Deleting the row alone therefore left a tab that was open on the revoked device with full API access and a live socket. So wherever a token stops being good — `DELETE /api/client-tokens/{id}`, the TUI's revoke (`A K`), and the expiry branch of `clientTokenFor` — every session is ended (`InvalidateAllSessions`) and every socket whose upgrade had to authenticate is closed (`WebSocketHub.CloseAuthenticated`, `internal/web/websocket.go`; `endRemoteSessions`, `cmd/moombox/ws_wiring.go`). `POST /api/auth/logout` closes the same sockets when it ended a session or a client token (a call that held neither closes none), without ending any other session: a second tab of the browser that logged out would otherwise keep its socket. A browser whose own token is still good notices nothing: the client-token fallback hands it a fresh session on its next request, and its socket reconnects and passes `AuthCheck` by the same cookie. The revoked device has neither. A request or an upgrade caught part-way through authenticating on the dead token does not slip past: the HTTP fallback reads the token row again after it mints the session and drops the session when the row is gone (`sessionForClientToken`), and the hub refuses to register a socket whose `AuthCheck` ran before `CloseAuthenticated` (its `authGen` counter), closing it so the browser reconnects through `AuthCheck`. The one browser this does log out is one that holds a session and no token: a login whose token could not be stored (`AddClientToken` failed), or a browser that dropped its `moombox_client` cookie. It logs in again. A loopback or other local peer holds no session and its socket never authenticated, so it is never logged out or disconnected.

**A password change does the same, and more.** `POST /api/auth/set-password`, `POST /api/auth/remove-password` and TUI Settings → Security (`OnPasswordChanged`, `passwordChanged` in `cmd/moombox/ws_wiring.go`) delete every client token first, then end the sessions, then close the authenticated sockets, so every remote browser logs in again with the new password. The order matters: a token still in the table when the sessions are cleared would mint a fresh one on its next request. `set-password` keeps the caller's own session, and its socket reconnects on that. Since the caller's client token went with the rest, it is issued a new one in the same response (`issueClientToken`, `internal/web/routes/auth.go`, the block login uses): a browser holding a session and no token would be logged out by the next revoke or expiry of any other device's token. The TUI used to change the password and leave tokens, sessions and sockets as they were.

Expiry is noticed only when the expired token is presented. A device that keeps one session sliding past its token's TTL is not cut off by the TTL alone; it is by a revoke, a password change or a restart.

**Source:** `GenerateToken`, `TokenPrefix`, `HashToken`, `VerifyToken` in `internal/web/auth.go`. Client token database storage in `internal/database/`.

### Auth Flow Summary

For every incoming request:

1. Resolve the client IP with `EffectiveClientIP` — `RemoteAddr` unless the peer is a declared trusted proxy.
2. If IP is loopback (127.0.0.1, ::1) or private (LAN ranges): **skip auth entirely**.
3. If `network_access` is neither `external` nor `public`, or no password hash is configured: **skip auth**.
4. If the path is a public endpoint (login, status, ping, favicon, the login page and its two scripts): **skip auth**.
5. Check `moombox_session` cookie → validate against in-memory session map → if valid: **authenticated**.
6. Check `moombox_client` cookie → validate via `ClientTokenCheck` callback → if valid: issue fresh session, **authenticated**.
7. Otherwise: **unauthenticated**. API paths get `401 JSON`. Browser paths get `login.html` served inline.

---

## Authorization (IP-Based Access Control)

Moombox does not have role-based access control or user accounts. Authorization is binary: you either have full access or no access. The access decision is based entirely on the client's effective IP address and the `network_access` configuration.

### network_access Levels

| Level | Who can connect | Auth required? | Settable from a UI? |
|-------|----------------|----------------|---------------------|
| `localhost` (default) | Loopback only (127.0.0.1, ::1) | Never | Yes |
| `lan` | Loopback + private IPs (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7, link-local, and 100.64.0.0/10 on this mode only) | Never | Yes |
| `external` | Any IP | Yes, if password configured | Yes (password required first) |
| `public` | Any IP — identical to `external` | Yes, if password configured | **No — config file only** |

**Key behaviors:**
- Loopback and private IPs are always trusted regardless of the `network_access` setting. Even at `external` level, a request from 192.168.1.100 skips authentication. The one mode-dependent range is 100.64.0.0/10: private on `lan`, public — so asked for the password — on `external`/`public`.
- Authentication is enforced when `network_access` is `external` **or** `public` AND a `password_hash` is configured — `IsAuthRequired` in `internal/web/auth.go` treats the two identically, as does every other runtime consumer (the IP gate, the bind-address switch, the plain-HTTP warning). `public` is a label for "this deployment sits behind an authenticating reverse proxy", not a distinct policy.
- The IP gate (middleware layer 5) rejects connections from disallowed IP ranges before they reach the auth layer. This means that at `localhost` level, a request from an external IP never reaches the auth check — it is rejected at the network level.

### The `public` alias

`public` is a config-file-level synonym for `external`. It is honored at runtime, and `validateOrNormalize` in `internal/config/config.go` lists it among the valid values, so a hand-edited `network_access = "public"` passes validation and persists rather than being reset to the `localhost` default on load.

The value is deliberately **not** offered as an input anywhere:
- The web UI's Network Access dropdown and the TUI's cycle field list only `localhost`/`lan`/`external`.
- `validateConfigUpdates` in `internal/web/routes/config_routes.go` rejects `"public"` with a 400, which also covers `POST /api/setup/complete` (it runs the same validator).

That rejection is load-bearing rather than cosmetic. The `PUT /api/config` password guard checks `v == "external"` alone, so widening the accepted enum without widening that guard would reopen passwordless external access through the API.

Because a `public` value has no matching `<sl-option>`, Shoelace resolves the dropdown's `.value` to `""`. The Settings page detects that, explains it in the field's help text, and omits `network_access` from the save payload entirely — both `validateConfigUpdates` and `applyConfigUpdates` skip absent network keys, so the stored `public` survives and every *other* setting on the page stays savable (`web/public/modules/settings.js`).

### Private IP Detection

The `isPrivateIP` function uses pre-parsed CIDR blocks (allocated once at package init) to check if an IP falls within private ranges:

- `10.0.0.0/8` — Class A private
- `172.16.0.0/12` — Class B private
- `192.168.0.0/16` — Class C private
- `fc00::/7` — IPv6 unique local addresses
- `IsLinkLocalUnicast()` — fe80::/10 (IPv6) and 169.254.0.0/16 (IPv4) link-local addresses, included because mobile devices on LAN frequently connect via IPv6 link-local

The address is parsed by `parseIPLiteral`, which takes an IPv6 zone: an accepted link-local peer is spelled with the interface it arrived on (`fe80::1%eth0`), and `net.ParseIP`, which refuses a zone, read it as no address, so `lan` refused the very clients the link-local rule is for. An IPv4-mapped address is judged as its IPv4 address. `isLoopback`, `isPrivateIPFor` and the trusted-proxy match parse the same way.

**100.64.0.0/10 on `lan`.** The RFC 6598 shared address space — the carrier-grade-NAT range Tailscale numbers its nodes from — is private under `lan` and under no other mode. Every decision that classes a peer or an origin reads the mode-aware form, `isPrivateIPFor(ip, networkAccess)` (and `isLocalIPFor`, loopback or that): the IP gate (`ipAllowedByNetworkAccess`), the `lan` arm of `isAllowedOrigin` (so the Origin check and `HostGateMiddleware`), and the auth waivers — `AuthMiddleware`, `IsLocalOrPrivateRequest` (the set-password / remove-password gates) and the WebSocket upgrade (`WebSocketHub.LocalPeer`, wired by `NewServer`). A tailnet client therefore reaches a `lan` dashboard exactly as a LAN client does, and the dashboard can be opened at its `100.x.y.z` address. Only `lan`, because the same range is what some ISPs hand their customers: on a host behind such an ISP's NAT, its other customers can arrive from it. Under `lan` that is the boundary the operator chose — the mode trusts whatever network the host sits on — but under `external`/`public` it would waive the password for strangers, so there a 100.64.0.0/10 peer is a public one: it is asked for the password, and `externalHostRefused` does not engage for it. Tailscale's IPv6 addresses (`fd7a:115c:a1e0::/48`) are inside `fc00::/7` and were private on every mode already.

Loopback detection uses Go's `net.IP.IsLoopback()`, which covers both 127.0.0.0/8 (IPv4) and ::1 (IPv6), plus the string `"localhost"` as a fallback.

---

## Client IP Resolution and Trusted Proxies

### The problem

Every trust decision in Moombox — the `network_access` IP gate, the auth skip for loopback/private clients, rate-limit bucket keys — is a function of the client's IP. Put any reverse proxy in front of the process and that IP becomes the *proxy's* address, which is private or loopback and therefore trusted by every one of those decisions. Without a way to look past it, an internet client forwarded by nginx passes the `lan` gate and skips authentication entirely. `trusted_proxies` is the mechanism that resolves the real client instead.

### Configuration

| Setting | Type | Default | Restart? |
|---------|------|---------|----------|
| `network.trusted_proxies` | list of bare IPs or CIDRs (`"172.18.0.2"`, `"10.0.0.0/8"`) | `[]` — empty, feature off | **No** — applies immediately |

Empty is off, and off is exactly the behavior that existed before the setting: neither `X-Forwarded-For` nor `X-Forwarded-Host` is ever read.

The setting is hot-reloadable and deliberately absent from both restart-required lists (`restartRequiredKeys` in `internal/tui/settings.go`, `RESTART_REQUIRED_FIELDS` in `web/public/modules/settings.js`). `loadTrustedProxies` re-reads the config store on every request and rebuilds its parsed `[]*net.IPNet` only when the joined raw value changes, so a save takes effect on the next request with no restart hook and no per-request CIDR parsing.

Exposed in `config.example.toml`, `PUT /api/config` (`network.trusted_proxies`), the web UI's Network settings (`cfg-trusted-proxies`), and the TUI's Network section (comma-separated text field). Entries must parse as an IP or a CIDR: `validateOrNormalize` reports invalid entries and `Normalize` drops them; `validateConfigUpdates` returns a 400 field error; the TUI validates before saving, because `config.Save` refuses a config carrying an unparseable entry and the save would otherwise be silently lost behind a "Saved" message.

### Algorithm — `EffectiveClientIP`

`EffectiveClientIP(store, r)` in `internal/web/middleware.go`:

1. `direct := ExtractIP(r)` — the peer address from `RemoteAddr`.
2. If `direct` is not inside any `trusted_proxies` entry: **return `direct`**. The header is not read.
3. Read `X-Forwarded-For` with `Header.Values` and concatenate **all** of its field lines in wire order — RFC 7230 §3.2.2 makes repeated field lines exactly equivalent to one comma-joined line. If the header is absent: return `direct`.
4. Otherwise walk the joined value **right to left**, canonicalizing each entry, and return the first hop that is not itself a trusted proxy (rightmost-untrusted).
5. If every listed hop is a trusted proxy, the connection originated inside the trusted set (health checks, proxy self-calls) — return `direct`.

Right-to-left is what makes a forged header harmless. A client can prepend anything it likes to `X-Forwarded-For`; the trusted proxy appends the address it actually saw to the right of that forgery, and the walk stops there.

Concatenating rather than calling `Header.Get` is load-bearing, not tidiness: `Get` returns only the **first** field line and Go never joins repeated headers, while a proxy is free to append by adding a second `X-Forwarded-For` line instead of extending the first — HAProxy's `option forwardfor` does, which is why its own documentation tells operators to use the last occurrence of the header. Reading only the first line there would hand the walk the client's forged entry, never show it the address the proxy actually observed, and fail **open** through the IP gate and the auth skip.

### Fail-closed handling of non-IP entries

`canonicalizeForwardedIP` strips whitespace, an optional port, IPv6 brackets, and zone suffixes, then re-renders a parseable address in canonical form. Entries that parse as neither IPv4 nor IPv6 are returned trimmed-but-verbatim, which preserves their diagnostic value in log lines while guaranteeing that `isLoopback`/`isPrivateIP` both reject them — an unparseable value therefore fails **closed**, treated as a non-local client, rather than falling back to the proxy's own private address.

One string breaks that guarantee on its own: `isLoopback` deliberately resolves the bare hostname `"localhost"` to loopback (load-bearing for the `isAllowedOrigin` checks). A forwarded entry spelling `localhost` would therefore be classified as loopback despite parsing as no IP. `namesTrustedClass` catches exactly that case and the value is returned prefixed as `invalid-localhost`, which spells no trusted class and parses as no IP. The invariant to preserve when touching this code: **`canonicalizeForwardedIP`'s result must never name a trusted class unless it is a genuine, parseable IP in that class.**

### Where it is used

Every trust decision that is a function of the CLIENT IP routes through `EffectiveClientIP`. One decision is not: the Origin comparison needs the DIRECT peer, not the resolved client, so `effectiveRequestHost` applies the `trusted_proxies` test itself and reads `X-Forwarded-Host` rather than going through `EffectiveClientIP`, and `browserSchemeUnknown` applies the same direct-peer test to decide whether a portless `Host` may stand for either default port (the port rule, § 4. CORSMiddleware). They are the setting's second consumer.

| Decision point | Source |
|----------------|--------|
| `network_access` IP gate (all branches) | `ipAllowedByNetworkAccess`, `internal/web/middleware.go` |
| WebSocket upgrade gate (bypasses the router chain) | `interceptUpgrades` (installed by `Server.Start`), `internal/web/server.go` |
| WebSocket auth-skip check | `WebSocketHub.HandleUpgrade` via `hub.ClientIP`, `internal/web/websocket.go` |
| Auth skip for loopback/private clients | `Server.AuthMiddleware`, `internal/web/server.go` |
| Auth-endpoint local check | `IsLocalOrPrivateRequest`, `internal/web/middleware.go` |
| Rate limiters — API, POT, login, password | `RateLimiter.ClientIP` wired in `initServices`, `cmd/moombox/services.go` |
| Rate limiter — import | `ImportRoutes`, `internal/web/routes/import_routes.go` |
| Login/password audit log lines, client-token labels and `LastIP` | `internal/web/routes/auth.go`, `cmd/moombox/ws_wiring.go` |
| Origin comparison — the host on `external` / `public`, the port on `localhost` / `lan` — reads `X-Forwarded-Host`, deliberately NOT via `EffectiveClientIP` | `effectiveRequestHost`, `internal/web/middleware.go` |
| Port rule's two-portless leniency on `localhost` / `lan` — direct peer only | `browserSchemeUnknown`, `internal/web/middleware.go` |

Keying rate limiters by the effective IP matters as much as the gate: without it, a reverse proxy collapses every remote client into one bucket, and a single attacker could exhaust the 5/min login budget for everyone behind the proxy.

### What stays on the direct peer address

`LoopbackOnly`, `IsLoopbackRequest`, the first-time branch of `POST /api/auth/set-password` (no existing hash and no session), the setup wizard (`POST /api/setup/complete`) and the four cookie auto-setup endpoints (`requireLoopbackForBrowserSetup`, `internal/web/routes/cookies.go`) all call `ExtractIP` and ignore `trusted_proxies` entirely. "Arrived over this machine's loopback interface" is a proof-of-physical-access signal; a forwarded header must never be able to confer it.

A corollary in the other direction, stated because it is the one that bites operationally: any reverse proxy that runs **on the Moombox host** presents a loopback peer of its own, so every client that can reach such a proxy is admitted to every one of these gates — independently of `trusted_proxies`, which these gates never consult, so declaring the proxy there changes nothing either way. Bind the proxy's upstream to a non-loopback address, or accept that the proxy's reach is the gate's reach. This is a deliberate, SHARED invariant: it holds identically for the wizard, `LoopbackOnly`, the first-time password branch and the auto-setup quartet, and changing it would mean changing `IsLoopbackRequest` for all of them at once.

Note the distinction inside `/api/auth/set-password`: the outer "session or local client" gate uses `IsLocalOrPrivateRequest` (trusted-proxy aware, matching AuthMiddleware's trust policy), while the stricter first-time branch drops to `IsLoopbackRequest`. Only the branch with no proof-of-access signal is loopback-gated.

### Operational guidance

- **Declare the narrowest range that works** — ideally the single proxy IP, not a `/16`. Anything inside a declared range is trusted to state who the client is, *including claiming a loopback address* (`X-Forwarded-For: 127.0.0.1` from a trusted peer resolves to loopback and skips auth). That is inherent to trusting a subnet, not a defect in the walk.
- **The proxy must append to (or replace) `X-Forwarded-For` — never forward the client's header unchanged.** The rightmost-untrusted walk is safe *because* the trusted proxy writes the address it actually saw to the right of anything the client sent. A proxy that passes the client's header through verbatim makes the client's forgery the rightmost entry, and the walk returns it — silently reopening the exact bypass this feature closes. Use nginx's `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;` (append) or `$remote_addr` (replace); Caddy and Traefik append by default. *How* the proxy appends does not matter — extending the existing field line (nginx, Caddy, Traefik, `httputil.ReverseProxy`) and emitting a second one (HAProxy's `option forwardfor`) are equivalent, because step 3 joins every line first. A bare pass-through is the only broken configuration.
- **The proxy must be the only route to the port.** If the port is also directly reachable, a client that can connect from inside the trusted range sets its own effective IP, and a `public` deployment loses the proxy's authentication altogether. Bind the publish to `127.0.0.1`, or keep the port unpublished and share a Docker network with the proxy.
- Pair it with `trust_forwarded_proto = true` when the proxy terminates TLS, so session cookies get the `Secure` flag even though Moombox itself sees plain HTTP.

---

## Passwordless External Access (block set, warn boot)

`network_access = external`/`public` with an empty `password_hash` means the dashboard accepts every IP that can reach the port, unauthenticated. The policy is **block set, warn boot**: interactive surfaces refuse to create the state, but a config file that already has it still boots.

### The three interactive blocks

| Surface | Behavior | Source |
|---------|----------|--------|
| TUI Settings | `applyValues` refuses the save with "Password required for external access. Set password in Network section." | `SettingsModel.applyValues`, `internal/tui/settings.go` |
| Config API (`PUT /api/config`) — the path the web dashboard's Settings page saves through | 400 "A password must be set before enabling external access." | `internal/web/routes/config_routes.go` |
| Setup wizard (`POST /api/setup/complete`) | 400 "A password (min 8 characters) is required for external access." | `internal/web/routes/setup_routes.go` |

The reverse direction is closed too: removing the dashboard password resets `network_access` in the same write. `POST /api/auth/remove-password` and the TUI's `handleRemovePassword` both set it to `localhost` only when `config.IsExternalAccess` holds (owner ruling R4-2), and the route answers `networkAccessChanged` with whether it did. On `lan` the password guards nothing (`IsAuthRequired`), and a reset there answered 403 to every LAN client at once, the caller included, which on Docker is every client. `IsExternalAccess` covers the `public` alias (`internal/config/network_access.go`, the one alias check the web middleware, auth, the boot warnings, the config and setup API guards and the TUI share).

Note also that the config API has no `password_hash` key at all (`applyConfigUpdates` does not read one, and `NetworkConfig.PasswordHash` is tagged `json:"-"`), so the hash can only be changed through the dedicated auth endpoints.

### Why it is not a hard failure

Reaching the state therefore takes a config file that already carries the combination — normally a hand-edited `config.toml`, or a legacy config with `allow_lan = true` + `allow_external = true` and no password, which `migrateOldFormat` converts to `network_access = "external"` on load. Refusing to boot on it would break a live deployment that is legitimately fronted by an authenticating reverse proxy, and Moombox cannot verify from the inside whether such a proxy exists. So it warns, loudly and persistently, and starts.

### The four warn surfaces

| Surface | Behavior | Source |
|---------|----------|--------|
| Startup log | `Warn`: `[WebServer] SECURITY: network_access is "…" with NO dashboard password …` | `Server.Start`, `internal/web/server.go` |
| API | `passwordlessExternal: true` on `GET /api/auth/status` — one of AuthMiddleware's public, unauthenticated paths, so it is readable even before login | `AuthRoutes`, `internal/web/routes/auth.go` |
| Web UI | Persistent red banner above the tab strip; set on load by `checkSecurityBanner` (`web/public/app.js`) and re-synced by `loadSecurityStatus` whenever the Settings Security section refreshes | `#security-banner` in `web/public/index.html`, `.security-banner` in `web/public/moombox.css` |
| TUI | Persistent red banner above the panels, alongside the restart banner; `recalcLayout` subtracts its rendered height so the frame never overflows | `securityBannerText` / `securityBanner`, `internal/tui/app_layout.go` |

Both banners read the live config, so fixing the config clears them without a restart. Note that the `passwordlessExternal` flag reports state; it is not a gate, and nothing in the request path consults it.

---

## Docker Source-IP Caveats

Moombox's IP-based access control is only as good as the source address the container observes. Containerized deployments change that address in ways worth stating explicitly. None of the items below are in-app behavior — they are properties of the Docker network stack that the `lan` filter inherits.

**Linux bridge, IPv4.** Docker's iptables DNAT rules preserve the original IPv4 source address for traffic arriving from other hosts, so the `lan` filter judges the actual client. Connections that originate on the Docker host itself go through `docker-proxy` and arrive as the bridge gateway address — private, but never loopback. This is why the seeded container config uses `network_access = "lan"` rather than the `localhost` default: with `localhost`, the server would bind `127.0.0.1` and nothing through a published port could reach it.

**Docker Desktop (Windows/macOS)** proxies all inbound connections through its VM, so Moombox sees *every* client as the private gateway address. The `lan` filter cannot distinguish clients at all there, and the port publish is the only effective exposure control.

**Published ports bypass host firewalls.** Docker inserts its own DNAT rules on Linux, so `ufw`/`firewalld` rules do not cover a published port. Restrict the publish itself (`127.0.0.1:774:774`) rather than relying on a host firewall.

**IPv6.** The listener is dual-stack (see [Binding](#binding)): on `lan`, inside the container, it accepts IPv6 as well as IPv4, and judges an IPv6 client by the `network_access` filter on its real address. Docker's userland proxy, however, accepts IPv6 connections to a published port and re-originates them from the bridge gateway's **private IPv4** address — which would make an internet IPv6 client indistinguishable from a LAN client to the `lan` filter. `docker-compose.yml` therefore declares an IPv6-enabled network so that, on Docker Engine 27+ (where ip6tables is on by default for such networks), inbound IPv6 is DNATed to the container instead of being re-originated by the proxy, and keeps its source address.

The result is that the filter judges the real IPv6 client. On `lan` a ULA (`fc00::/7`) or link-local (`fe80::/10`) client is private and admitted; a global-unicast one — an internet client, and also a LAN client whose IPv6 address is a global one, as SLAAC usually hands out — is not, and gets **403 Forbidden** (the IP gate), not a refused connection. Browsers do not fall back to IPv4 after a 403, so a dual-stack hostname whose AAAA record the browser prefers fails for such a client as an AAAA-only one does. Reach the dashboard over the host's IPv4 address (or an IPv4-only name); publishing as `0.0.0.0:774:774` stops the port accepting IPv6 in the first place.

Two limits worth recording. On Docker Engine < 27, ip6tables is off by default, the userland proxy still handles IPv6, and the misclassification above persists silently — nothing in Moombox can detect it. And on a host with IPv6 disabled in-kernel, `docker compose up` fails to *create* the network rather than degrading; the recovery is to delete the `networks:` block, or set `enable_ipv6: false` and drop the `ipam:` subnet with it, accepting that the hole reopens on that host. The compose file's own comments carry both, and are the reference wording.

The classifiers (`internal/web/middleware.go`, through `parseIPLiteral`) read every IPv6 shape a peer, a forwarded hop, a Host or an Origin can take: `::1` is loopback; an IPv4-mapped address (`::ffff:a.b.c.d`) is judged as its IPv4 address; `fc00::/7` and `fe80::/10` are private; a link-local peer's zone — Go reports an accepted link-local peer as `fe80::1%eth0`, which `net.ParseIP` refuses, so such a peer would otherwise be read as no address and refused on `lan` — is dropped; anything else, global unicast included, is public. The same reading serves the IP gate, the Host and Origin checks and every auth waiver.

**Status:** the Docker half of the IPv6 behavior above is derived from the binding code, Go's socket choice and Docker's documented networking model. No Docker daemon has exercised it; the verification gate is `docker compose up -d` on a daemon-equipped host.

---

## Rate Limiting

### Algorithm

Sliding window per-IP rate limiting, implemented entirely in-memory. Each IP address has an array of request timestamps. When a new request arrives, expired timestamps (outside the window) are filtered out. If the remaining count meets or exceeds the limit, the request is rejected.

The bucket key is the **effective** client IP. Each limiter carries a `ClientIP func(*http.Request) string` hook wired to `EffectiveClientIP`; when it is nil the limiter falls back to the raw peer address. Without the hook, a reverse proxy would collapse every remote client into a single bucket and one attacker could exhaust the login budget for everyone behind it. A **global IPv6** address is then masked to its `/64` (`bucketKey`, `internal/web/rate_limiter.go`): a subscriber is handed a whole `/64`, so keyed by the full address an attacker could rotate through it for a fresh bucket per request (five scrypt-verified login guesses per address) and churn past the entry cap. LAN IPv6 (ULA, link-local, loopback) and IPv4 stay exact, so devices on one home subnet never share a bucket.

### Memory Bounds

The rate limiter caps total per-IP entries at 10,000 (`maxRateLimiterEntries`). When this limit is exceeded, the oldest entry is evicted. This prevents an attacker from consuming unbounded memory by making requests from many distinct IPs.

A cleanup goroutine runs every 60 seconds and purges all expired entries from the map.

### Response on Rate Limit

When a request is rate-limited:
- HTTP status: `429 Too Many Requests`
- `Retry-After` header: number of seconds until the oldest request in the window expires (plus 1 second of buffer)
- JSON body: `{"error":"Too many requests, please try again later","retryAfter":N}`

### Per-Route Limits

All rate limiters use a 60-second sliding window. The limit constants live in `cmd/moombox/main.go`; the limiters are constructed and given their `ClientIP` hook in `initServices` (`cmd/moombox/services.go`), except the import limiter, which is created inside `ImportRoutes`:

| Route | Limit | Window | Purpose |
|-------|-------|--------|---------|
| Login (`/api/auth/login`) | 5 | 60s | Brute-force protection |
| Password set/remove | 3 | 60s | Prevents rapid password changes |
| POT generation (`/get_pot`) | 10 | 60s | Limits BotGuard work: without a finished token at hand, a run in the script worker and requests to YouTube and Google |
| Import (`/api/import`) | 5 | 60s | Limits resource-intensive archive imports |
| API general | 20 | 60s | One shared limiter on the routes that cost something per call: `POST /api/jobs`, the FFmpeg check/install POSTs, the cookie "heavy" group, `GET /api/formats/{id}` (a YouTube extraction), `POST /api/resolve-channel` (a youtube.com fetch with retries), the same fetch when `POST /api/config/channels` or `PUT /api/config` carries a channel URL or `@handle` to resolve, and `POST /api/jobs/{id}/trims` (an FFmpeg process). Not every API route — cheap reads stay unlimited |

**Source:** `internal/web/rate_limiter.go`, limit constants in `cmd/moombox/main.go`, instantiation and `ClientIP` wiring in `cmd/moombox/services.go` and `internal/web/routes/import_routes.go`.

---

## Paths Moombox Executes

Two configurable paths name a program Moombox runs: `paths.ffmpeg_path` (`-version` on `POST /api/ffmpeg/check`, then every mux) and `cookies.browser_path` (`--version` on `POST /api/auto-cookies/validate-browser-path`, then every browser refresh). Any client the IP gate admits can set them, and one of those clients can also PLANT bytes on the host: `POST /api/import` writes an upload under the output directory as `<title> [<id>].<ext>`, and Windows' `CreateProcess` runs a PE whatever its extension. So:

- **FFmpeg:** the executable must be named `ffmpeg` or `ffmpeg.exe` (case-insensitive; `ffmpegPathError`, `internal/web/routes/config_routes.go`), read with one matching pair of surrounding quotes off — a quoted path is refused for its quotes (`newQuotedPathErrors`), not as a program of another name. Checked before the check route spawns anything, and on `PUT /api/config` / the setup wizard whenever the value CHANGES — an API client's full-body save sends the stored path back (the dashboard's did, before it sent only the fields it edited), and a path stored before the rule must not make unrelated saves fail. An import can never carry that name.
- **Browser:** on every platform the file name must not end in a name an import writes (`importWrittenSuffix`, `ImportWrittenSuffixes` in `internal/cookies/browser_validate.go`: the import's video extensions `.mp4` `.mkv` `.webm` `.ts`, its `.chat.json`, the sidecars it restores (`importSidecarSuffixes`, owner ruling R4-12: `.chat.raw.jsonl` `.chapters.json` `.description` `.jpg` `.webp` `.png`), the `.partial` an entry is extracted to and the `.zip` an upload is spooled to; lower-cased as the import folds an extension), checked before the file is looked at (owner ruling R3-5). Because `os.Stat` and the `--version` exec follow links, the same rule is applied to the file the path leads to (`filepath.EvalSymlinks`), and a path whose target cannot be resolved is refused: on Linux a client needs no symlink of its own, since `/proc/self/fd/<N>` and `/dev/fd/<N>` name every file Moombox holds open, an archive the client is downloading included. `TestImportNamesAreRefusedAsBrowsers` (`internal/web/routes/import_guards_test.go`) pins that list equal to the import's own, so a new import extension cannot drift past it. Then on Windows the path must end in `.exe`, and on Unix it must have an executable bit (both in `ValidateBrowserPathQuick`). The import sets `0644`, but a filesystem without POSIX modes (CIFS without unix extensions, exFAT/vfat, ntfs-3g, a Docker Desktop bind mount) ignores the mode and reports the executable bit on every file, so on Unix the mode check alone does not stop a planted upload; the name rule does. The rule refuses names, not folders: a rule refusing paths under the output or staging directory was rejected, because the same client can move `paths.output_directory` and then name the old location. A basename ALLOWLIST was rejected too: browser executable names vary too much across distributions and packagings. The refusal list is the opposite, a closed set of names only an import produces, which no real browser carries.

## Browser Profile Directory Guard

`cookies.browser_profile_dir` is operator-supplied and reaches two very different kinds of code, so it has two verdicts.

**The launch boundary.** `validateBrowserProfileDirForLaunch` (`internal/cookies/autocookies_browser_resolve.go`) refuses a directory inside a real installed browser's profile tree, matched case-insensitively on the absolute path with separators normalised to `/`, so one list covers the Windows `%AppData%` trees, the Linux dotfile, snap and flatpak trees, and the macOS Library trees. Its threat is a hostile config — or a compromised `PUT /api/config` write — pointing the auto-cookie service at the operator's daily-driver profile and driving a headless browser against it, which would exfiltrate the live session through the `cookies.txt` export. The verdict is computed once, in `NewAutoCookieService`, and is consulted at all four subprocess-launching sites unconditionally and in every acquisition mode. Nothing lifts it. The verdict is REPORTED separately from where it is computed, and at the level the acquisition mode earns: `AutoCookieService.LogProfileDirVerdict`, called once from `cmd/moombox/services.go` after `AcquisitionMode` is wired, logs the refusal at ERROR under `"auto"` (a browser refresh the operator expects will silently not happen) and one INFO under `"profile"` (nothing was going to launch, and the read-only import below runs regardless).

The constructor cannot make that choice — it runs before the callback exists — which is why it computes the verdict silently. `dangerousProfilePathSubstrings` carries all three OS families: 18 Windows `%LocalAppData%`/`%AppData%` shapes, 16 Linux `~/.mozilla`, `~/.config` and dotfile shapes (snap's `~/snap/firefox/common` tree matches through the same `~/.mozilla` path, and snap Chromium — Ubuntu's default since 20.04 — has its own `~/snap/chromium/common/chromium/` entry, the one snap layout with no `.config` tree to catch it), five flatpak `~/.var/app` sandboxes, and seven macOS `~/Library/Application Support` shapes — 46 entries, every one written with `/` separators, which is all the case-insensitive match against the absolute path with `\` normalised to `/` needs to serve every OS. A Linux desktop operator who genuinely wants Moombox to read their real profile is not refused outright: the read boundary below lifts on `cookies.acquisition = "profile"`, which is the opt-in that case has always needed. What stays refused, on every OS, is LAUNCHING a browser against it.

**The read boundary.** The browser-free import launches nothing. `snapshotFirefoxCookieDB` copies `cookies.sqlite` together with its `-wal` sidecar into a `0700` temp directory and opens the COPY `mode=ro`, so SQLite never writes into the user's profile — not even the WAL-index recovery a read-write open performs. That is the same line `internal/cookies/dpapi/dpapi.go` already draws. The residual risk on this path is therefore not corruption but **exfiltration**: imported cookies land in `cookies.txt`, so a config write alone would start harvesting the operator's signed-in session. So the relaxation is an explicit opt-in, `cookies.acquisition = "profile"`, exactly as `cookies.dpapi_fallback` is for the DPAPI read — and not a blanket "reads are safe" exemption. With the default mode the two read-only sites (`importProfileCookies`, `decideStartupSeed`) refuse with `ErrProfileDirNotOptedIn`, whose message names the setting rather than claiming a launch was refused. (`importProfileCookies` returns that error, so the manual refresh answers 422 with the sentence; `decideStartupSeed` stands down on it as its `autoImportNotConfigured` verdict — a Debug line — so the boot path never renders it.)

## Script from the Network

YouTube hands out two scripts that Moombox has to run: BotGuard's, by Google, for PO tokens, and its own video player, for signatures and `n`. Their makers change them whenever they like, so neither can be compared with a known digest. An address decides what runs, and HTTPS vouches for what comes from it. A player can also come from the disk, where Moombox has put it before.

### Which scripts run

**BotGuard's script** is named by YouTube's homepage, and `canonicalizeChallenge` (`internal/botguard/rule.go`) decides whether it may be fetched. The page itself cannot be believed: it carries titles and descriptions as their authors wrote them, and such a text can look exactly like YouTube's own challenge. The rule:

- **Host:** one of eight, compared as a whole (`allowedInterpreterHosts`): `www.google.com`, `google.com`, `www.gstatic.com`, `ssl.gstatic.com`, `gstatic.com`, `s.ytimg.com`, `www.youtube.com`, `youtube.com`. No suffix and no pattern will do: anybody can put a file on `storage.googleapis.com`, and `google.com.se` belongs to somebody else. Only ASCII counts, because `s.ytİmg.com` is another domain and becomes `s.ytimg.com` in lower case.
- **Path:** a static file that ends in `.js` (`staticScriptPathRe`), with no query, no fragment and no percent escape. The right host alone is not enough: `www.google.com` has addresses that send back, as script, what stands in their query.
- **Challenge:** rebuilt from the three fields that are needed (the program, the name of the global variable, the address), so that nobody further on can read something else out of the same text.
- **Script in the page itself** (`interpreterJavascript`) is refused. It has no origin to check.
- **Redirects** are not followed, and only status 200 counts, because the rule has judged one address and no other. That part is the fetching client's (`ownClient`, `internal/potoken/homepage.go`).

The reason names a refused host, so that a new one of Google's can be added on purpose. A forged challenge that names a genuine script gets past all this. It costs the token and does no other harm.

**The player** comes from `https://www.youtube.com/s/player/<id>/`. A page gives the ID and says which of two families it is; the rest of the address is in the code (`playerVariantURL` and `familyVariantPath`, `internal/cipher/player_url.go`). Redirects are followed here (`playerHTTPClient`, `internal/cipher/player_cache.go`), so whatever YouTube itself points to would run.

**A copy on the disk** takes its place at times. `PlayerCache` (`internal/cipher/player_cache.go`) keeps a player's main script, as YouTube sent it last, in `Moombox/players/player_cache` in the user's own cache folder, created like the folder of the compiled players (see below). If the system names no cache folder, or Moombox cannot write there, it is in the temporary one. On Linux that belongs to all users, and Moombox uses a folder that is there as it is. So somebody else can have made it first, and can put a script into it. The copy runs when YouTube says that it is still the current one, and when YouTube cannot be reached or answers with an error, but only within a day after YouTube has last confirmed it. The digest beside it shows damage, and not intent.

No endpoint of Moombox takes a script or a challenge.

### Where they run

In the script worker, one more process of the same program, which `internal/jshost` starts and `internal/childproc` ties to Moombox. For the main program these scripts are text. `main` looks for the worker's argument in its first statement, ahead of flags, settings, locks and files. The worker opens no connection and none of Moombox's files: its work comes through stdin, and its answers go to stdout. (Watched on Linux on 2026-12-29, while it made a token and solved a player: no socket, and of files only the time zone and what Go reads about the machine.)

- **What a script can reach.** Every page and every player has an engine of its own (`internal/jsengine`). That knows the language and nothing else: no modules, no files, no network, not even timers. The rest of a page comes with Moombox: `internal/jsworker/page/host.js`, and jsdom, whose ways to files and to the network are stubs that refuse (`jspage/bundle/stubs`). What Go gives a script is the clock, random bytes and its own input, all as text.
- **What a script gets to see.** BotGuard's: the settings and the challenge of a homepage that was loaded without a session, an integrity token, and what a token is for: a video, a visitor, the account's data sync ID, or whatever a program on this PC has asked for at `/get_pot`. The page is empty, and none of YouTube's HTML gets into it. The player: signatures and `n` values. No request to the worker carries a cookie or one of Moombox's settings.
- **What a script can use up.** Each step has a time limit, from 10 s for a token to 5 minutes for a preparation by ejs (`Limit`, `internal/jsworker/wire/requests.go`). The engine cannot stop in the middle of one of its own functions, so Moombox kills a worker that has not answered 5 s after the limit (`graceTime`, `internal/jshost/host.go`). Each engine has 128 MB, and the one that runs yt-dlp's ejs 512 MB. The frames of nested calls count too, although they come straight from the system: a few hundred bytes of script can ask for gigabytes of them (`frameRoom`, `internal/jsengine/engine.go`). But an engine looks at them only every 100 steps, so between two looks a script can have more for a moment; one hostile page was seen to bring the worker to 803 MB on Windows. And the Go code that reads scripts, the port of ejs above all, is in no engine. So the worker also watches itself ten times a second, and ends when Go has taken more than 512 MB or the whole process more than 1 GB (`watchMemory`, `internal/jsworker/memory.go`). What counts for the process is the most that it has ever had, so that nothing is missed between two looks: on Windows the memory that Windows has promised to it, used or not, and on Linux what is in RAM. The Linux figure begins with Moombox's own peak, and if this is above 1 GB, it is the limit.
- **What gets through.** A message is one line of at most 1 MB with at most two attachments of 32 MB each (`internal/jsworker/wire/frame.go`). Moombox ends a worker that sends more than that, or something that is no message.

### What the main program believes

An answer is data. In the main program none of it is run, or used as the name of a host, a file or a command.

- **A token** is taken as it is. It goes into player requests, and into media addresses behind `pot=` (`applyPoTokenQuery`, `internal/engine/downloader_fetch.go`) or `/pot/`, where nothing escapes it.
- **The answer to a signature or an `n`** is refused if it is empty, and that to an `n` also if it ends in its own challenge (`checkNResult`, `internal/cipher/resolve_url.go`). It is escaped in a query, but not in the path of a manifest (`RoutedDecryptNInURL`, `internal/cipher/decrypt.go`). Like a token it stands behind the host, so a wrong one can spoil a request, but not send it somewhere else.
- **A compiled player** goes into a file, and only a worker ever loads it (`internal/cipher/compiled_store.go`). The engine runs compiled code without checking it, so a file counts only while its SHA-256 is right. The folder is created for its owner alone; on Windows it has the permissions of the user's cache folder instead (`MkdirOwnerOnly`, `internal/utils/mkdir_owner.go`).
- **The text of an error** can come from a script, and it gets into the log and into warnings. So `NewError` (`internal/jsworker/wire/requests.go`) makes one line of at most 300 characters of it, without any word of 32 characters or more that could be a token. The worker does that to its errors. The main program does it again to whatever a worker says, because a script can have taken that one over. Only the stacks of a crash keep their words and lose no more than what a terminal would obey.

### What this does not protect against

- **A script that breaks out of its engine.** The operating system puts no sandbox around the worker. It runs as the same user with the same rights, and it inherits Moombox's environment, all but a few names (`environment`, `internal/jshost/start.go`), so also the password of a proxy that is set there. The engine is QuickJS translated from C, with C's memory errors, and a script that can use one of them can do whatever the user can. The known ones are in upstream-ports.md § The script engine's open flaws. A process of its own protects recordings from a script that hangs or crashes, not the PC from one that breaks out.
- **What YouTube and Google send.** A script that somebody has exchanged on their servers runs like the genuine one.
- **A worker that a script has taken over.** It can give any answer, and hand back compiled code of its own making. Moombox keeps that on disk under a right digest, and later workers run it.
- **Somebody who can write into the user's folders,** or into the temporary one while the scripts are there (above). They can put a script of their own in the place of a player, raw or compiled, with a digest that is right, and the next worker runs it.

---

## Content Security Policy

The CSP is set via the `Content-Security-Policy` header in `SecurityHeaders` middleware. It defines what resources the browser is allowed to load:

```
default-src 'self'
script-src 'self' https://cdn.jsdelivr.net
style-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net
font-src 'self' https://cdn.jsdelivr.net
img-src 'self' data: https://i.ytimg.com https://yt3.ggpht.com https://*.jtvnw.net https://*.ttvnw.net https://cdn.betterttv.net https://cdn.7tv.app https://cdn.frankerfacez.com https://cdn.jsdelivr.net https://fonts.gstatic.com
connect-src 'self' ws: wss: https://cdn.jsdelivr.net data:
frame-src https://www.youtube-nocookie.com https://player.twitch.tv
object-src 'none'
base-uri 'self'
form-action 'self'
```

### Directive Rationale

- **`script-src` has no `'unsafe-inline'`** — the dashboard and the login page load every script from a file (`/app.js`, `/boot-theme.js`, `/login.js`, and Shoelace's autoloader from the CDN), so the policy needs neither a nonce nor a hash. It was carried for five inline blocks that have since moved to files; every `innerHTML` sink is escaped, and this is the second line of defence if one ever is not. `/boot-theme.js` and `/login.js` are on `AuthMiddleware`'s unauthenticated allow-list (`internal/web/server.go`) because the login page has to be able to load them.
- **`style-src 'unsafe-inline'`** — Required for Shoelace's shadow DOM styling and dynamically generated styles.
- **`https://cdn.jsdelivr.net`** — Shoelace v2.16 is loaded from jsDelivr CDN (scripts, styles, fonts, icons).
- **`img-src` domains** — YouTube thumbnails (`i.ytimg.com`, `yt3.ggpht.com`), Twitch images (`*.jtvnw.net`, `*.ttvnw.net`), and Shoelace icons (`cdn.jsdelivr.net`). `cdn.betterttv.net`, `cdn.7tv.app`, and `cdn.frankerfacez.com` are admitted because the chat replay renders BTTV/7TV/FFZ emotes as `<img>` tags sourced from those CDNs. `fonts.gstatic.com` is admitted because YouTube chat replays store standard emoji as Noto Emoji images on that host (`emojiUrl` in a `.chat.json`, e.g. `https://fonts.gstatic.com/s/e/notoemoji/15.1/1f525/72.png`, recorded by `internal/chat/api.go`); without it the browser refuses them and the replay shows the system glyph. The `data:` scheme is needed for inline SVG and base64-encoded images.
- **`connect-src ws: wss:`** — WebSocket connections for real-time job updates. The schemes are unrestricted because the server may be accessed on any host/port combination.
- **`frame-src`** — Allows embedding YouTube (privacy-enhanced mode) and Twitch player iframes for stream preview.
- **`object-src 'none'`** — Blocks all plugin content (Flash, Java, etc.).
- **`base-uri 'self'`** — Prevents base tag injection attacks.
- **`form-action 'self'`** — Prevents forms from submitting to external URLs.

**Source:** `SecurityHeaders` in `internal/web/middleware.go`.

---

## TLS Support

Moombox supports HTTPS with automatic self-signed certificate generation.

### Configuration

Three TOML config fields control TLS:
- `https_enabled` (bool) — Enables HTTPS. Default: false.
- `tls_cert_path` (string) — Path to the TLS certificate file. Default: `./moombox.crt`.
- `tls_key_path` (string) — Path to the TLS private key file. Default: `./moombox.key`.

### Behavior

- If `https_enabled` is true and the specified cert/key files exist, they are loaded.
- If `https_enabled` is true and the files do NOT exist, a self-signed certificate is auto-generated and written to the configured paths. The generated certificate includes SANs (Subject Alternative Names) appropriate for the `network_access` level — localhost for local access, or the machine's IP addresses for LAN/external.
- The server wraps its TCP listener with `tls.NewListener` using the loaded TLS config.

### Private key permissions

The generated private key is a secret file Moombox writes, so it is restricted like `cookies.txt` and `config.toml` (the rule "The files are restricted on every write, whatever the folder" in `data-and-storage.md`): `generateSelfSignedCert` creates it 0600 and calls `utils.RestrictFileToOwner` on it while it is still empty, before the key is written. On Windows that is a protected DACL for the account the process runs as, SYSTEM and Administrators; elsewhere it does nothing. A failure is logged at Warn (the TLS logger has no Debug) and does not stop HTTPS. This applies wherever the pair is generated, a configured path included: the file is one Moombox has just written.

An EXISTING key is restricted again once per start, in `Server.Start`'s HTTPS branch (`restrictOwnGeneratedKey`, `internal/web/tls.go`), only when it is Moombox's own generated key (owner ruling R3-6, 2026-11-25). Versions up to 2.9.10 wrote the key without the Windows restriction, so it kept its folder's inherited permissions. "Moombox's own" is recognised by two tests, both required, and a file that fails either is left exactly as it is:

1. **Default paths.** `tls_cert_path` and `tls_key_path` are both empty in the configuration. A path the operator wrote is the operator's, even when it spells the default `./moombox.key`, and even when the certificate there is one Moombox generated.
2. **The generator's certificate.** The certificate in use carries every mark of the generator's template (`isOwnGeneratedCert`): a single certificate with no chain; subject and issuer identical and holding nothing but `CN=Moombox`; an ECDSA P-256 key that signed the certificate itself; not a CA; key usage digital signature only and extended key usage server auth only; `localhost` as its one DNS name; a validity of exactly the generator's ten years. This is stricter on purpose than the Common Name test that keeps the placeholder's SANs out of the origin check: here the answer changes a file. The template has been the same since HTTPS was added (v2.0.5), so every key Moombox ever generated is matched.

Only the key file is changed, and only when it is a regular file: never the certificate, never a link, never a folder. The redirect's load-only path and the certificate hot reload never restrict anything. An operator's own certificate and key are never touched at any path.

### Cross-Scheme Redirect

Both protocols share the single configured port. A protocol splitter (`internal/web/listener_mux.go`) sniffs each accepted connection's first byte (TLS handshakes start with `0x16`) and answers mismatched-scheme requests with a `307` to the same host/port/path on the correct scheme:

- `https_enabled = true`: plain `http://` requests redirect to `https://`.
- `https_enabled = false`: `https://` requests redirect to `http://` — only when a certificate pair exists on disk (typically left from an earlier HTTPS run) so the TLS handshake can be terminated; the cert is load-only here, never generated. Without one, TLS connections close as they otherwise would.

`307` (temporary, method-preserving) is deliberate: browsers cache permanent redirects, and toggling `https_enabled` later would otherwise trap clients in a cached cross-scheme loop. The https→http redirect also carries `Strict-Transport-Security: max-age=0`: with HTTPS on, every response pins the host for a year, and a browser that trusted the certificate would otherwise keep upgrading `http://` to `https://` after HTTPS is turned off, looping against this very redirect. Served over TLS, the header clears the pin before the browser follows.

The redirects are answered by a second, minimal `http.Server` on the splitter's mismatched-scheme branch (`serveSchemeRedirect`, built by `schemeRedirectServer`). Its `ErrorLog` is discarded as the main server's is, so its handler sits inside the same `outermostRecovery` (see [Recovery Layers](#recovery-layers)): a panic there is logged and answered with a 500, not left to `net/http`'s recover to drop the connection unreported.

### Binding

The server binds to different addresses based on `network_access`:
- `localhost` (or unset): binds to `127.0.0.1`.
- `lan`, `external`, or `public`: binds to `0.0.0.0`.

`127.0.0.1` is IPv4 loopback alone: on `localhost` nothing serves `::1`, and a browser that tries it first falls back to `127.0.0.1`. `0.0.0.0` is not IPv4-only: `net.Listen("tcp", "0.0.0.0:774")` — network `"tcp"`, not `"tcp4"` — takes the unspecified address as a wildcard and, wherever the kernel can do IPv6, opens one AF_INET6 socket on `[::]:774` with `IPV6_V6ONLY` off (Go sets it off itself, on Linux and Windows alike, so the `net.ipv6.bindv6only` sysctl does not change it). **On `lan`, `external` and `public` Moombox listens dual-stack**: IPv6 clients connect, and an IPv4 client arrives through the same socket as an IPv4-mapped address that Go reports as plain IPv4. Only a kernel without IPv6 (booted with `ipv6.disable=1`) gets an AF_INET socket instead. Every client, IPv6 ones included, is then judged by the `network_access` filter on its real address — see [Private IP Detection](#private-ip-detection) and the IPv6 paragraph of [Docker Source-IP Caveats](#docker-source-ip-caveats).

### Port

Default port is 774. If the port cannot be bound (any `net.Listen` error, not only a taken port: a configured 1014-1023 refused for permission still reaches an unprivileged port this way), the server probes ports 775 through 784 sequentially, reusing the same host, so a fallback port is dual-stack or loopback-only exactly as the configured one would have been. The first available port is used, and the actual port is logged. It is this run's port only: the config keeps the configured one, and the TUI and the yt-dlp plugin writer read the bound port from the server (`currentWebPort` in `cmd/moombox/routes_wiring.go`).

The configured port's own error picks the words of the Warn before the probe and of the error when all eleven fail (`listenNearby`, `classifyBindError`, `bindError`, `internal/web/bind_errors.go`), and that error is the one wrapped. A taken port (EADDRINUSE; WSAEADDRINUSE on Windows, which `syscall.EADDRINUSE` does not match there) reads `port N (and nearby ports) already in use`; permission denied (`os.ErrPermission`: on Linux, a port below 1024 without `CAP_NET_BIND_SERVICE`) reads `cannot bind port N: permission denied` and names the capability and `network.port` 1024 or above; anything else reads `could not bind port N (or the ten after it)`. Owner ruling R3-13: wording only, no fallback to an unprivileged port. The exit code (3, headless) and the TUI-only path are unchanged.

### Security Warning

If `network_access` is `external` or `public` with a password configured but HTTPS is NOT enabled, the server logs a warning:

> External access with authentication over plain HTTP — session cookies are not encrypted. Consider setting https_enabled = true or using a reverse proxy with HTTPS.

This warns that session cookies are transmitted in cleartext, making them vulnerable to network sniffing. The complementary case — `external`/`public` with *no* password — is the separate, louder warning documented in "Passwordless External Access" above. The two conditions are mutually exclusive by construction (one requires a password hash, the other requires its absence), so only one can fire per boot.

**Source:** `LoadOrGenerateTLSConfig` in `internal/web/tls.go`, TLS setup in `internal/web/server.go`.

---

## Updater Signing (Ed25519)

### Overview

Moombox self-updates are cryptographically signed to prevent binary tampering. The signing uses Ed25519 (a high-performance elliptic curve signature scheme with 128-bit security).

### Key Material

- **Public key** (embedded in binary): `71ce2f926296a552950faa1fd7d3e89574e14ec353aa253f2577f6883fdf51eb` (32 bytes, hex-encoded).
- **Private key**: Stored as a GitHub Actions secret (`SIGNING_KEY`). Never embedded in the binary or committed to the repository.
- **Signing tool**: `cmd/sign/main.go` — a standalone CLI tool used only in CI to sign the release binaries and to write and sign the release manifest (`-manifest`).

### Signature Format

- Signature file extension: `.sig`
- Contents: Raw 64-byte Ed25519 signature (not PEM, not base64 — raw bytes).
- Signed data: The entire file contents — each binary, and the release manifest (`moombox-manifest.json` → `moombox-manifest.json.sig`).

### Release Manifest

A binary's signature says only that the key signed those bytes. A validly signed OLDER binary, or another platform's, therefore verified against its own `.sig` as well as the right one did, and anyone able to answer the update check short of holding the key — a compromised GitHub account, a tampered response — could serve either under a newer tag. The manifest binds bytes to a release.

`release.yml` writes one per release (`go run ./cmd/sign -manifest -version "$VERSION" -tag "$RELEASE_TAG"`, after the three binaries are signed) and signs it with the same key, with the same self-check against the embedded public key; a dry run writes and signs one too, for its `-dryrun` version and draft tag. It is JSON (`Manifest`, `internal/updater/manifest.go`):

```json
{
  "version": "2.9.0",
  "tag": "v2.9.0",
  "platforms": {
    "linux/amd64":   { "asset": "moombox-linux-amd64", "sha256": "<64 hex>" },
    "linux/arm64":   { "asset": "moombox-linux-arm64", "sha256": "<64 hex>" },
    "windows/amd64": { "asset": "Moombox.exe",         "sha256": "<64 hex>" }
  }
}
```

`BuildManifest` hashes every platform `releaseAssetMap` lists and fails when one is missing; `cmd/sign` reads what it wrote back through `ParseManifest` — the parser installs run — before signing. The per-binary `.sig` assets are still published: installs that predate the manifest verify only them.

`ApplyUpdate` (`verifiedManifestEntry`, then the hash check after the binary's signature) refuses unless:

1. the release publishes `moombox-manifest.json` and its `.sig` — a release without them is still OFFERED (the check reports it and its notes) but its apply is refused. A release at or past `FirstManifestVersion` (below) — every release a binary carrying this check is offered — is published with the signed manifest, so the refusal is a failure naming the missing asset and advises no manual install: installed by hand, that binary would fail the running-binary verify below for the same missing assets, and the advice would send the operator round the binding check. Only a release before it, which never had a manifest, is refused with an error telling the operator to update manually from the release page;
2. the manifest (at most 64 KiB, checked before it is read) carries a valid signature by the embedded key;
3. its `version` and `tag` are exactly the release being applied;
4. that version is newer than the running one (`CompareVersions`, the ordering the check uses);
5. it has an entry for the running `GOOS/GOARCH`, naming the asset the updater downloads there;
6. the downloaded binary's own signature verifies, AND its SHA-256 equals that entry's.

The manifest is fetched first, so a release it refuses costs no binary download.

**The running binary.** `VerifyCurrentSignature` (`POST /api/update/verify`, `R S`) holds the running binary to the release tagged with the running version the same way: its own `.sig`, then the manifest's signature, its `version`/`tag` naming exactly the running release, the running platform's entry naming the asset the updater downloads there, and that entry's SHA-256 equalling the running binary's (`verifyRunningAgainstManifest`, `internal/updater/manifest.go`; there is no newer-than check, since the release checked is the running one).

The manifest is the binding check from `FirstManifestVersion` on (`internal/updater/manifest.go`): the first release cut by the manifest pipeline. v2.8.10 was the last release cut before it and v2.9.0 the first cut by it, so the constant is 2.9.0. Every release at or past it is published with the manifest, so for a running version at or past it a release that publishes no `moombox-manifest.json`, or publishes it without its `.sig`, **fails** the verify — `422` from the route, red in both UIs, the reason naming the missing asset — since deleting those assets would otherwise be all it took to pass another release's validly signed binary. The comparison is on MAJOR.MINOR.PATCH, so a pre-release of it (`2.9.0-rc.1`, cut by the same pipeline) is held to the manifest too, and a version that does not parse is held to it. A release before it never had a manifest and is verified by its `.sig` alone, and the answer says so: the route returns `manifest: false` beside `verified: true`, and both UIs report a signature-only check in the warning colour rather than the full check's green.

**Not covered:** whoever holds the signing key can sign any manifest. A release before `FirstManifestVersion` has no manifest to hold its binary to, so the verify action can only report a signature-only check there, and a binary of another release that the key signed still passes it (an apply of a release without a manifest is refused outright). From `FirstManifestVersion` on, a release whose manifest assets were removed fails the verify rather than reading as one that never had them. A `FirstManifestVersion` left above the release that first ships the manifest would reopen that gap for the releases between; the step test above is what stops it.

### Verification Flow

1. Download the manifest and its `.sig`; verify the signature (below) and the manifest's claims (above).
2. Download the binary and its `.sig`.
3. Read the binary file into memory and the `.sig` file (must be exactly 64 bytes); decode the embedded public key from hex.
4. Call `ed25519.Verify(publicKey, binaryContents, signature)`.
5. Hash the binary with SHA-256 and compare with the manifest's entry for this platform.
6. If any step fails: abort the update, delete the downloads, do not modify the running binary.
7. If all succeed: proceed with the binary swap.

### Binary Swap

The update process keeps the running binary at `<path>.old` and places the new one at `<path>`:

1. Write the new binary to `<path>.new`.
2. Keep the current binary at `<path>.old` — a hard link on Linux; on Windows, which cannot overwrite a running executable, a rename of `<path>` itself.
3. Rename `<path>.new` to `<path>`. On Linux this replaces `<path>` in one step, so the path is never empty; on Windows it fills the name step 2 freed.

If the rename fails at step 3, the running binary is still at `<path>` on Linux (the link is removed); on Windows the `.old` file is renamed back to restore the original binary. After a successful swap, the application exits with code 42, and the launcher/supervisor respawns using the new binary.

**Source:** `VerifySignature`, `SignBinary` in `internal/updater/signing.go`; `Manifest`, `BuildManifest`, `ParseManifest` and `verifiedManifestEntry` in `internal/updater/manifest.go`. Binary swap logic in `internal/updater/`.

---

## Internal Token (TUI to Server Communication)

### Problem

The TUI runs in the same process as the HTTP server. It communicates with the server via HTTP requests to `localhost`. Because these are programmatic HTTP requests (not browser requests), they do not include Origin or Referer headers, which the CSRF middleware requires for validation.

### Solution

At server startup, 16 random bytes are generated from `crypto/rand` and hex-encoded to produce a 32-character string. This is the internal token.

**Generation:** `NewServer()` in `internal/web/server.go`.

**Distribution:** The server exposes the token via `server.InternalToken()`. The TUI retrieves it during initialization and installs a custom `net/http.RoundTripper` that adds `X-Internal-Token: <token>` to every outgoing HTTP request.

**Validation:** The CSRF middleware checks for this header on every mutating request. If present, it compares the value against the stored token using `crypto/subtle.ConstantTimeCompare`. A match bypasses all other CSRF checks.

**WebSocket:** Not involved. The TUI never opens a WebSocket — it receives its live updates over in-process Go channels fed by the database subscriptions (see user-interfaces.md) — and the upgrade path in `internal/web/websocket.go` does not consult the internal token; an upgrade with no `Origin` header is simply accepted by the origin check.

**Auth bypass:** Because the TUI connects from loopback (127.0.0.1), it also skips the AuthMiddleware. The internal token is specifically for CSRF bypass, not authentication.

**Security properties:**
- The token is unique per server startup. Restarting the server invalidates all previous tokens.
- The token never leaves the process boundary (it is never logged, never sent to external services, never written to disk).
- Constant-time comparison prevents timing side-channel attacks.
- Browsers cannot set the `X-Internal-Token` header cross-origin without a successful CORS preflight, which the server does not grant to untrusted origins.

**Source:** Token generation in `NewServer()` (`internal/web/server.go`), header constant `InternalTokenHeader` in `internal/web/server.go`, CSRF bypass in `CSRFMiddleware` (`internal/web/middleware.go`).

---

## Panic Recovery

Panic recovery is a hard requirement across the entire application. A panic in one subsystem — a malformed API response, an unexpected nil pointer, a failed type assertion — must never crash the process or affect other subsystems.

### Recovery Layers

**HTTP handlers:** `RecoveryMiddleware` (middleware layer 1) catches panics in any HTTP handler or downstream middleware. Returns 500 JSON if headers have not been sent. The WebSocket upgrade is the exception: `interceptUpgrades` (`Server.Start`'s handler) takes it ahead of the router, so `HandleUpgrade` carries its own recover, which logs the panic with the stack that raised it — the same one-line `panicStack` RecoveryMiddleware logs — removes a client it had already registered, and answers 500 when the upgrade had not yet been accepted. A panic in `interceptUpgrades`' own gates, or in `RequestID` or `Drain`, is caught by `outermostRecovery` (`internal/web/server.go`), the handler `Server.Start` hands `http.Server` (`serverHandler`): it logs the panic with the same one-line `panicStack` (no request ID — `RequestID` is inside it) and answers 500 when nothing was written, or re-panics `http.ErrAbortHandler` when something was, so `net/http` drops the connection without a report of its own. A handler's own deliberate `http.ErrAbortHandler` passes through it unlogged. The cross-scheme redirect server (`serveSchemeRedirect`), which has no middleware chain of its own, has its handler inside `outermostRecovery` too.

**Database subscriber callbacks:** The database package wraps all subscriber notifications in `safeCallJobUpdate` and `safeCallJobsChange`. If a subscriber callback panics, the panic is logged and the remaining subscribers still receive their notifications. The database update pipeline continues uninterrupted.

**All other goroutines:** Every `go func()` in the codebase must include a `defer func() { if r := recover(); r != nil { ... } }()` at the top of the function body. This includes:
- Download workers and segment downloaders.
- Chat downloaders.
- Monitor polling loops (RSS, DECAPI, Twitch).
- WebSocket broadcast goroutines.
- Session cleanup goroutines.
- Rate limiter cleanup goroutines.
- Quality monitor goroutines.
- FFmpeg mux goroutines.
- Any other background goroutine.

### What Recovery Does

When a panic is recovered:
1. The panic value and (where available) the stack trace are logged at Error level.
2. The goroutine exits cleanly (returns from the function).
3. The application continues running.
4. If the panicking goroutine was critical (e.g., a download worker), the job enters an error state and the user is notified via the UI and optional Discord webhook.

### What Recovery Does NOT Do

Recovery does not retry the failed operation. It does not restart the goroutine. It logs the failure and exits. Higher-level systems (the worker, the orchestrator, the launcher/supervisor) handle retry and restart decisions.

---

## HTTP Server Hardening

Beyond the middleware stack, the HTTP server itself is configured with security-conscious timeouts:

- **ReadHeaderTimeout:** 30 seconds. Protects against slowloris attacks (where an attacker sends headers very slowly to tie up connections). The deadline is cleared after headers are read so that long-running requests (WebSocket, video streaming) are not affected.
- **Request body deadline:** 60 seconds (`bodyReadTimeout`). The server sets no `ReadTimeout`, which would cut long handlers and streams, so without this a peer that sent its headers and then stalled mid-body held a socket and a goroutine for as long as it liked, including through `net/http`'s own drain of a body the handler never read (the 401 an unauthenticated request gets). `bodyReadDeadline` (`internal/web/body_deadline.go`) is the server's outermost handler after `outermostRecovery`, ahead of the host gate, CSRF and auth: any request with a body (a non-zero `Content-Length`, or chunked) gets a read deadline on its connection 60 seconds after its headers. A request with no body gets none, and the deadline is cleared when the body reaches its end, so a long-running handler's request context is never cancelled by it. A WebSocket upgrade is a GET with no body, so it gets none either and the socket is never cut; the `Upgrade` header alone exempts nothing: a request that carries it together with a body is answered `400` with the JSON error body, deadline armed, and never reaches the upgrade handler. `POST /api/import` uploads archives of up to 500 MB: there the 60 seconds bound each read rather than the whole body, so a slow link that keeps sending is never cut off and only a stall is.
- **WriteTimeout:** 0 (disabled). Required for WebSocket connections and video streaming endpoints, which can run indefinitely.
- **IdleTimeout:** 120 seconds. Closes idle keep-alive connections after 2 minutes.
- **ErrorLog:** Redirected to `io.Discard`. HTTP server internal errors (broken pipe, connection reset) are suppressed from stdout/stderr. Meaningful errors are routed through the application's structured logger via middleware. That includes `net/http`'s report of a panic that escaped every recover, which is why the server's handler is wrapped in `outermostRecovery`: no panic reaches `net/http`'s recover except the `http.ErrAbortHandler` it hands back, which `net/http` does not report (see [RecoveryMiddleware](#1-recoverymiddleware)).

**Source:** `http.Server` configuration in `Start()` in `internal/web/server.go`.

---

## Cross-References

- **[architecture.md](architecture.md)** — Panic recovery patterns in the concurrency model, process model (launcher/supervisor), service initialization order that determines when security services start.
- **[user-interfaces.md](user-interfaces.md)** — Internal token usage by the TUI, WebSocket authentication, how the TUI's custom RoundTripper works.
- **[operations.md](operations.md)** — Ed25519 signing in the release process, binary swap mechanism during updates, CI signing workflow.
- **[data-and-storage.md](data-and-storage.md)** — Client token storage in the database (`client_tokens` table, schema v6), password hash storage in the TOML config file.
- **[operations.md](operations.md#docker-image)** — Docker image build, entrypoint config seeding, and the compose network.
- **[`README.md`](../../README.md#remote-access)** — Operator-facing "Remote Access" guide: VPN (and why a Tailscale `100.64.0.0/10` address is private on `lan` only), reverse proxy, direct exposure, and the Docker caveats in practical form.
- **Source: [`internal/web/middleware.go`](../../internal/web/middleware.go)** — CORS, SecurityHeaders, CSRF, IPGate, MaxBodySize, LoopbackOnly, ExtractIP, EffectiveClientIP, canonicalizeForwardedIP, loadTrustedProxies, isPrivateIP, isLoopback.
- **Source: [`internal/config/types.go`](../../internal/config/types.go)** — `NetworkConfig`, including `TrustedProxies` and `TrustForwardedProto`.
- **Source: [`docker-compose.yml`](../../docker-compose.yml)** — IPv6-enabled network, port-publish guidance, Docker Desktop caveat. Its comments are the reference wording for the IPv6 behavior.
- **Source: [`internal/web/auth.go`](../../internal/web/auth.go)** — AuthService, password hashing, session management, client token helpers, SetSessionCookie.
- **Source: [`internal/web/server.go`](../../internal/web/server.go)** — Server struct, NewServer (middleware registration + internal token generation), AuthMiddleware, RecoveryMiddleware, CompressionMiddleware, HTTP server config.
- **Source: [`internal/web/rate_limiter.go`](../../internal/web/rate_limiter.go)** — RateLimiter struct, sliding window algorithm, cleanup goroutine.
- **Source: [`internal/web/tls.go`](../../internal/web/tls.go)** — LoadOrGenerateTLSConfig, self-signed certificate generation.
- **Source: [`internal/botguard/rule.go`](../../internal/botguard/rule.go)** — the rule for BotGuard's script: hosts, path, the rebuilt challenge.
- **Source: [`internal/jshost/start.go`](../../internal/jshost/start.go)** — how the script worker is started, what it inherits, and what ends it.
- **Source: [`internal/updater/signing.go`](../../internal/updater/signing.go)** — Ed25519 verification and signing functions, embedded public key.
- **Source: [`internal/updater/manifest.go`](../../internal/updater/manifest.go)** — the signed release manifest: format, builder, parser, and the checks `ApplyUpdate` makes against it.
- **Source: [`cmd/moombox/main.go`](../../cmd/moombox/main.go)** — The rate-limit constants only.
- **Source: [`cmd/moombox/services.go`](../../cmd/moombox/services.go)** — `initServices`: rate limiter instantiation with per-route limits, auth service wiring, and the `AuthMiddleware` registration that closes the chain.

## Tests

The tests that pin the behaviour above, by the section they pin. Each bullet names the paragraph it belongs to when the paragraph has a bold lead.

**Rules and Constraints**

- Twitch GQL response bodies never reach a log line or an error string: Held by `TestGQLRetriedArmsNeverLogOrReturnBody` and `TestGQLUnretriedArmsCarryByteCountNotBody` (`internal/twitch/api_gql_log_hygiene_test.go`).

**3. HostGateMiddleware**

- `TestHostGateRefusesARebindingHost` and the chain-level `TestChainGatesRunBeforeCSRF`.

**4. CORSMiddleware**

- The port rule on `localhost` / `lan` (and the unset default): Pinned by the D-S7 rows of `TestIsAllowedOrigin`, `TestCSRFHoldsALocalOriginToTheServedPort` (`internal/web/middleware_test.go`) and `TestWebSocketUpgradeHoldsALoopbackOriginToItsPort` (`internal/web/websocket_origin_test.go`).

**CSRF Protection**

- `internal/web/routes/cookies_import_chain_test.go` drives the CSRF half through the real chain — the missing-origin refusal on a `public` fixture and the invalid-origin refusal on a `lan` one.
- The CORS half is pinned separately, at middleware level, by `TestCORSReflectionFollowsTheOriginPolicy` (`internal/web/middleware_test.go`).

**The `public` alias**

- `TestConfigPutRejectsPublicAsInput` and `TestSetupCompleteRejectsPublicAsInput` lock the coupling.

**Private IP Detection**

- 100.64.0.0/10 on `lan`: Pinned by `internal/web/shared_address_space_test.go`.

**Algorithm — `EffectiveClientIP`**

- `TestEffectiveClientIP`/`TestIPGateHonorsTrustedProxy` both pin the multi-line case.

**Docker Source-IP Caveats**

- Pinned by `internal/web/ipv6_classification_test.go`.

**Script from the Network**

- Which scripts run: `internal/botguard/rule_test.go` has a case for every way around the rule that has been found, and `TestTheClient` (`internal/potoken/routes_test.go`) a redirect that must not be followed.
- `main` looks for the worker's argument in its first statement: `TestTheWorkerModeComesFirst` (`cmd/moombox/worker_mode_test.go`).
- What a script can reach: `TestScriptsReachNothing` (`internal/jsengine/engine_test.go`).
- What a script can use up: `TestHostileScripts` (`internal/jshost/host_test.go`) has a real worker run one that calls itself without end and one that fills its memory. A script that never ends: `TestAScriptThatHangsIsStopped` (`internal/jsworker/page_test.go`). Nested calls: `TestTheFramesOfCallsCountAsMemory` (`internal/jsengine/engine_test.go`). Too much memory for Go: `TestAWorkerThatTakesTooMuchMemoryEndsItself` (`internal/jsworker/memory_test.go`).
- What gets through: `TestTheLimits` (`internal/jsworker/wire/frame_test.go`) and `TestWhatIsNoMessage` (`internal/jshost/host_test.go`).
- A compiled player whose digest is wrong: `TestTheCompiledStore` (`internal/cipher/compiled_store_test.go`).
- The text of an error: `TestTheTextOfAnErrorHoldsNoSecret` (`internal/jsworker/wire/requests_test.go`).
- The environment of the worker: `TestTheEnvironment` (`internal/jshost/host_test.go`).

**Release Manifest**

- Pinned by `TestApplyUpdateBindsTheBinaryToTheSignedManifest` (`internal/updater/manifest_test.go`), which serves real signatures for each refusal: no manifest, a stranger's key, an older release's manifest and binary replayed, this tag under another version, another tag, not newer, no entry, another platform's asset name, another platform's validly signed binary, an oversized manifest.
- `TestApplyUpdateRefusesAManifestReleaseWithoutItsManifest` pins item 1's two refusals, and `TestCheckForUpdateWarnsByTheReleaseItOffers` the check's matching Warn lines.
- `TestReleaseWorkflowPublishesTheSignedManifest` (`cmd/sign/main_test.go`) ties `release.yml`'s upload list and dry-run draft check to the asset names.
- `TestFirstManifestVersionKeepsStepWithTheReleases` checks it against the version `cmd/moombox/main.go` declares: the next patch while that was still 2.8.10, never past it afterwards.
- Pinned by `TestVerifyCurrentSignatureChecksTheReleaseManifest`, `TestVerifyCurrentSignatureHoldsAManifestReleaseToItsManifest` and `TestReleaseCarriesManifest` (`internal/updater/manifest_test.go`).
