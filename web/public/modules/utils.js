/**
 * Shared utility functions for the Moombox dashboard.
 */

/**
 * The one collator for case-insensitive name order: the Tasks list's title
 * sort and the filter bar's channel list. String.localeCompare(b, undefined,
 * { sensitivity: "base" }) gives the same order but builds a collator on
 * every call, which made a 3,000-row sort cost about twenty times this one.
 *
 * Built on the first comparison, not when the module loads: the Go tests
 * that run this file (utilsVM, internal/web/routes) use a runtime with no
 * Intl, and a load-time `new Intl.Collator` failed every one of them.
 * `compare` reads no `this`, so it can be passed straight to Array.sort.
 */
let nameCollator = null;
export const NAME_COLLATOR = {
  compare(a, b) {
    if (!nameCollator) nameCollator = new Intl.Collator(undefined, { sensitivity: "base" });
    return nameCollator.compare(a, b);
  },
};

/**
 * Format seconds into H:MM:SS or M:SS timestamp.
 */
export function formatTimestamp(seconds) {
  if (seconds == null || !isFinite(seconds)) return "0:00";
  if (seconds < 0) seconds = 0;
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  const s = Math.floor(seconds % 60);
  if (h > 0) return `${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
  return `${m}:${String(s).padStart(2, "0")}`;
}

/**
 * Format bytes into human-readable size (e.g. 1.5MB).
 */
export function formatBytes(bytes) {
  if (bytes == null || !isFinite(bytes) || bytes < 0) bytes = 0;
  if (bytes < 1024) return `${Math.round(bytes)}B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)}KB`;
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(1)}MB`;
  if (bytes < 1024 * 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024 * 1024)).toFixed(1)}GB`;
  return `${(bytes / (1024 * 1024 * 1024 * 1024)).toFixed(1)}TB`;
}

/**
 * Format total seconds into human-readable duration (e.g. 2h 15m 30s).
 */
export function formatDurationSeconds(totalSeconds) {
  if (totalSeconds == null || !isFinite(totalSeconds) || totalSeconds < 0) totalSeconds = 0;
  const total = Math.floor(totalSeconds);
  const hours = Math.floor(total / 3600);
  const minutes = Math.floor((total % 3600) / 60);
  const seconds = total % 60;
  if (hours > 0) return `${hours}h ${minutes}m ${seconds}s`;
  if (minutes > 0) return `${minutes}m ${seconds}s`;
  return `${seconds}s`;
}

/**
 * Format an ISO date string as relative time (e.g. "5m ago").
 */
export function formatRelativeTime(isoDate) {
  const date = new Date(isoDate);
  if (isNaN(date.getTime())) return "unknown";
  const now = new Date();
  const diffMs = now - date;
  const diffSecs = Math.floor(diffMs / 1000);

  if (diffSecs <= 0) return "just now";
  if (diffSecs < 60) return `${diffSecs}s ago`;
  const diffMins = Math.floor(diffSecs / 60);
  if (diffMins < 60) return `${diffMins}m ago`;
  const diffHours = Math.floor(diffMins / 60);
  if (diffHours < 24) return `${diffHours}h ago`;
  const diffDays = Math.floor(diffHours / 24);
  return `${diffDays}d ago`;
}

/**
 * play() returns a promise that rejects on autoplay refusal or when the source
 * changes before playback starts (AbortError on rapid cross-segment seeks).
 * Nothing needs to react — the user gets the native controls either way — so
 * the rejection is swallowed instead of surfacing as console noise.
 */
export function safePlay(media) {
  const p = media && media.play ? media.play() : undefined;
  if (p && typeof p.catch === "function") p.catch(() => {});
}

/**
 * Check if a keyboard event originates from inside an input-like element.
 * Uses composedPath() to traverse shadow DOM boundaries (Shoelace components
 * render native <input> elements inside their shadow roots).
 */
export function isTypingInInput(e) {
  for (const el of e.composedPath()) {
    if (!(el instanceof HTMLElement)) continue;
    const tag = el.tagName;
    // An sl-select only "types" while its listbox is open (keyboard-navigating
    // options); closed, it is just a focused control and shortcuts should work.
    // Defensive rather than load-bearing: Shoelace's combobox already stops
    // propagation for every key but Tab while its listbox is open, so those
    // keystrokes do not reach a document-level shortcut handler anyway. The
    // branch states the intent and survives a Shoelace change that stops doing
    // that; it is not what prevents a key from acting twice today.
    if (tag === "SL-SELECT") return el.open === true;
    if (tag === "INPUT" || tag === "TEXTAREA" ||
        tag === "SL-INPUT" || tag === "SL-TEXTAREA") return true;
    if (el.contentEditable === "true") return true;
  }
  return false;
}

/**
 * Format milliseconds to H:MM:SS or M:SS (used in player chat timestamps).
 * Supports negative offsets.
 */
export function formatMsToTime(ms) {
  if (ms == null || !isFinite(ms)) return "0:00";
  const negative = ms < 0;
  const absTotalSec = Math.floor(Math.abs(ms) / 1000);
  const h = Math.floor(absTotalSec / 3600);
  const m = Math.floor((absTotalSec % 3600) / 60);
  const s = absTotalSec % 60;

  const prefix = negative ? "-" : "";
  if (h > 0) {
    return `${prefix}${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
  }
  return `${prefix}${m}:${String(s).padStart(2, "0")}`;
}

/**
 * Read the server's own message off a failed response.
 *
 * Every /api handler emits {"error": "..."} through jsonError, and `data.error`
 * is the established render idiom across this frontend — but four cookie-setup
 * call sites threw the body away and substituted `HTTP ${status}`, so a 422
 * naming the exact file that could not be read arrived as "HTTP 422" and a 424
 * meaning "no supported browser installed" arrived as "HTTP 424". The server
 * had simply never been asked.
 *
 * Falls back to the status line when the body is absent, empty, not JSON, or
 * carries no `error` — a status code is a poor message, but an empty one is
 * worse.
 */
export async function serverErrorMessage(response) {
  try {
    const data = await response.json();
    if (data && typeof data.error === "string" && data.error !== "") return data.error;
  } catch {
    // Not JSON, or an empty body. Fall through to the status line.
  }
  return `HTTP ${response.status}`;
}

/**
 * What a browser-path validation attempt means for the save in progress.
 *
 * THREE outcomes, and the middle one is the whole point. The save used to have
 * two: `await resp.json()` with no `ok` check, then `if (!validateResult.valid)`
 * — so a 429 off the heavy rate limiter, a 400, or a proxy's HTML error page all
 * produced an object with no `valid` key, rendered as "Invalid browser:
 * undefined", and RETURNED. Every unrelated setting the user had just edited in
 * the same form went with it. "The server could not check the path" is not
 * "the path is wrong", and it must not cost the user their other edits.
 *
 * `block` is reserved for the one answer that earns it: the server ran the check
 * and said no. Everything else — unreachable, non-200, unparseable, or a 200
 * carrying no verdict — warns and lets the save through.
 *
 * Letting it through is not unguarded, but it is not equivalent either, and the
 * difference is worth stating exactly. PUT /api/config runs
 * ValidateBrowserPathQuick on browser_path and rejects the save with a field
 * error, so a path that is missing, relative, not a regular file, not
 * executable, or of an unknown browser type still cannot be stored. What the
 * backstop does NOT run is the `--version` probe this endpoint adds — so a real
 * executable that is not actually that browser CAN now be stored when the
 * pre-check could not run. That failure surfaces later as a legible refresh
 * error; the alternative cost the user every other edit in the form.
 *
 * Written as a pure function over `{reached, body, detail}` so it can be RUN in
 * a test — saveConfig is DOM-coupled and cannot be. The comparison against
 * `valid` is POSITIVE in both directions (`=== false` blocks, `=== true`
 * passes); a `!body.valid` shorthand would fold the missing-key case back into
 * the blocking arm, which is the defect this exists to remove.
 */
export function browserPathValidationOutcome({ reached = false, body = null, detail = "" } = {}) {
  if (!reached) {
    return {
      block: false,
      variant: "warning",
      message: `Could not check the browser path (${detail || "no answer from the server"}). Saving anyway — the server runs its own check on the path when it stores it.`,
    };
  }
  if (body && body.valid === false) {
    return {
      block: true,
      variant: "danger",
      message: `Invalid browser: ${body.error || "the server did not say why"}`,
    };
  }
  if (body && body.valid === true) {
    return { block: false, variant: "success", message: "Path validated." };
  }
  return {
    block: false,
    variant: "warning",
    message: "Could not check the browser path (the server answered without a verdict). Saving anyway — the server runs its own check on the path when it stores it.",
  };
}

/**
 * Word the toast for a platform an interactive cookie setup ACCEPTED.
 *
 * Accepted is not verified. FinishSetup takes a sign-in the user just
 * completed even when the site could not be reached to confirm it — a 429 or a
 * DNS blip is not evidence against a login that happened thirty seconds ago —
 * and the response says so in `youtubeVerification` / `twitchVerification`.
 * Reporting that middle state as "configured" claims a check that never
 * happened.
 *
 * The comparison is POSITIVE — `=== "unknown"`, never `!== "ok"` — and that is
 * load-bearing. Against an older binary that emits neither field the value is
 * undefined, which matches neither arm, so this degrades to the unqualified
 * success copy those users already see. Written the other way round, a missing
 * field would hedge about every setup against every older build.
 *
 * The "failed" arm is unreachable while acceptance requires ok-or-attempted-
 * unknown; it is spelled out so a future change to that predicate shows up as
 * wrong copy instead of a conclusive failure worded as an inconclusive one.
 */
export function cookieSetupAcceptedToast(platformLabel, verification) {
  if (verification === "unknown") {
    return {
      message: `${platformLabel} cookies saved, but Moombox could not establish whether they work — nothing has been concluded about them`,
      variant: "warning",
    };
  }
  if (verification === "failed") {
    return { message: `${platformLabel} cookies saved, but auth verification failed`, variant: "danger" };
  }
  return { message: `${platformLabel} cookies configured`, variant: "success" };
}

/**
 * Word the inline result for a finish that accepted NEITHER platform.
 *
 * This branch used to render `data.error || "No login detected. Try again."`,
 * and `data.error` never exists on a 200 — the fallback was doing all the work,
 * for two outcomes that need different advice.
 *
 * "unknown" here means credentials WERE extracted and the check never left the
 * process: the jar could not produce a cookie header or a SAPISIDHASH. A login
 * was detected; it just did not yield anything that can sign a request, so
 * "no login detected" sends the user looking for the wrong thing. An empty
 * profile reports "failed" for both platforms and still gets the original line.
 */
export function cookieSetupRejectedMessage(verification) {
  if (verification === "unknown") {
    return "Cookies were saved, but Moombox could not establish whether they authenticate — " +
      "they cannot form a signed-in request. Try signing in again.";
  }
  return "No login detected. Try again.";
}

/**
 * Word the toast for a platform whose pasted rows were REJECTED and given back.
 *
 * The state every other field in the payload misreports. After a rollback the
 * platform authenticates and its verification reads "ok" — truthfully, because
 * the previous credentials are in force and they work — so
 * cookieSetupAcceptedToast would say "YouTube cookies configured" in green over
 * a paste Moombox threw out, and the operator would go away believing the
 * import landed.
 *
 * TWO ARMS, on whether the RESTORED credentials then verified — a rollback
 * re-checks what it kept, and that check can come back not-accepted, which is
 * what a session expiring mid-import looks like. Saying "Moombox kept the
 * working ones it already had" about credentials that do not work is the same
 * false reassurance this helper exists to stop, one step further along; and
 * that platform still needs its own sentence, because the inline rejection
 * message only renders when NEITHER platform was accepted. One truthful
 * sentence per platform, whatever the sibling did.
 *
 * Warning for the kept arm: nothing is broken. The session that was working
 * before the paste is still working, which is the whole point of the rollback;
 * what failed is the credential they supplied. Danger for the other: this
 * platform has no working credential at all now, and the next move is a fresh
 * export from a browser that is still signed in.
 */
export function cookieImportRolledBackToast(platformLabel, restoredVerified) {
  if (!restoredVerified) {
    return {
      message: `${platformLabel} cookies were not accepted, and the ones Moombox put back do not authenticate either — sign in again and export a fresh file`,
      variant: "danger",
    };
  }
  return {
    message: `${platformLabel} cookies were not accepted — they did not authenticate, so Moombox kept the working ones it already had`,
    variant: "warning",
  };
}

/**
 * How long the abort-path probe may take before it gives up.
 *
 * BOUNDED ON PURPOSE, and the bound is the point. The branch that calls this
 * exists precisely because the server did not answer within 60 s — so an
 * unbounded fetch there would leave the user with no alert, no recovery
 * buttons and a countdown still on screen, all stuck behind the await, in
 * exactly the situation where the server is the thing that is wedged.
 *
 * Unrelated to the 60 s finish cap, which must not move: the server-side setup
 * grace window is priced against that constant.
 */
const COOKIE_SETUP_PROBE_TIMEOUT_MS = 5000;

/**
 * Ask the server what became of the interactive setup.
 *
 *   ok          — false when the probe itself could not answer. "We do not
 *                 know" is the one thing the abort path must not round to a
 *                 conclusion, so it is a field rather than a missing value.
 *   inProgress  — is the setup slot still held?
 *   lastError   — the message the finish recorded, or null.
 *   lastRefresh — the server-side RFC3339 stamp a successful finish writes
 *                 (autocookies.go:1055, immediately before its final cleanup;
 *                 every FinishSetup failure path returns before that line).
 *
 * lastRefresh is NOT written only by a finish, and it would be wrong to reason
 * about the comparison as though it were. Three writers exist: the successful
 * finish; a refresh pass that actually renewed (:1910); and the sidecar restore
 * at construction (:368). What makes the comparison safe is not exclusivity of
 * the field but MUTUAL EXCLUSION OF THE WRITERS — StartSetup refuses to start
 * while `s.refresh.held()` (autocookies_setup.go:59) and RefreshCookiesDetailed
 * declines while `setupInProgressLocked()` (autocookies_refresh.go:119) — so no
 * refresh can stamp between the baseline and the probe for as long as the
 * setup holds the slot. The residual window is between the finish's own cleanup and this probe, which is the same
 * window the lastError arm hedges its attribution for.
 *
 * Never throws, so a caller may hold the promise unawaited. That licence is
 * load-bearing (the baseline probe is held unawaited) and is pinned by a
 * behaviour test, not by the shape of this catch.
 *
 * The last two fields are what make the "already finished" verdict honest.
 * `setupInProgress` alone cannot say WHICH conclusion was reached: cleanup()
 * runs on every failure path too, including the 422 that deliberately refuses
 * to write cookies.txt — so a report built on it announces "your cookies were
 * saved" in exactly the case where the code guaranteed they were not.
 */
export async function cookieSetupProbe() {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), COOKIE_SETUP_PROBE_TIMEOUT_MS);
  const unknown = { ok: false, inProgress: false, lastError: null, lastRefresh: null };
  try {
    const response = await fetch("/api/cookies/auto-status", { signal: controller.signal });
    if (!response.ok) return unknown;
    const status = await response.json();
    return {
      ok: true,
      inProgress: !!status.setupInProgress,
      lastError: typeof status.lastError === "string" && status.lastError !== "" ? status.lastError : null,
      lastRefresh: typeof status.lastRefresh === "string" ? status.lastRefresh : null,
    };
  } catch {
    return unknown;
  } finally {
    clearTimeout(timer);
  }
}

/**
 * Did a successful finish land between the two probes?
 *
 * Compared server stamp against server stamp — the baseline is read from the
 * same endpoint before the finish starts — so no browser/server clock skew can
 * turn an old stamp into a fresh one.
 *
 * Both "no stamp now" and "no trustworthy baseline" answer false. Without a
 * baseline the server may have carried that stamp all along, and the cost of
 * the two directions is not symmetric: falsely claiming a save sends the user
 * away believing they are signed in.
 */
function cookieSetupRefreshAdvanced(baseline, probe) {
  if (!probe.lastRefresh) return false;
  if (!baseline || !baseline.ok) return false;
  return probe.lastRefresh !== baseline.lastRefresh;
}

/**
 * Word the alert shown when the client stops waiting for a finish.
 *
 * The old copy asserted "Cookie extraction timed out" — a claim this side
 * cannot make. FinishSetup writes the merged cookies.txt and reloads the jar
 * BEFORE it verifies, so the 60 s abort can fire over work that has already
 * committed, and telling the user it timed out invites them to redo a sign-in
 * that succeeded.
 *
 * FIVE arms, because a freed setup slot is not one outcome. In descending
 * order of what the server actually told us:
 *
 *   - the probe could not answer → say only that.
 *   - the slot is still held → the finish is still running.
 *   - it recorded an error → say what it said. This is the 422 that refused to
 *     overwrite an unreadable cookies.txt, and the empty profile that found no
 *     login, both of which free the slot exactly like a success does.
 *   - it stamped a new lastRefresh → the finish completed and committed.
 *   - neither → the slot is free and nothing was recorded. Reached by the
 *     MkdirAll, atomic-write and jar-reload returns (the three that cleanup
 *     without a setError), by both early returns — no setup in progress, and
 *     cancelled — and by the SERVER-SIDE REAP of an abandoned setup, which on
 *     this path is not exotic: the grace window and the client cap are both
 *     60 s. None of them saved anything, so none may claim a save.
 *
 * `wizard` adds the one thing the setup wizard cannot do on this path: it
 * cannot mark a platform configured, because nothing here says WHICH platform
 * the completed finish accepted, and cookieYTDone/cookieTWDone are the sole
 * source of the active_platforms the wizard is about to write. Inferring it
 * from /api/status would read the answer off RefreshService's own check — a
 * different mechanism — so the alert says so instead of guessing.
 *
 * The 60 s cap is NOT the thing to change here: the server-side setup grace
 * window is priced against that exact constant, so raising it to buy a slow
 * finish more time would silently break a cross-language relationship. Report
 * what the server says instead.
 */
export function cookieSetupAbortReport(probe, baseline, { wizard = false } = {}) {
  if (!probe.ok) {
    return {
      message: "Moombox stopped waiting after 60 seconds and could not reach the server to find out whether " +
        "the setup finished. The browser window may still be open.",
      variant: "warning",
      icon: "question-circle",
    };
  }
  if (probe.inProgress) {
    return {
      message: "Moombox stopped waiting after 60 seconds. The server is still working on this setup, " +
        "and the browser window may still be open.",
      variant: "warning",
      icon: "clock",
    };
  }
  if (probe.lastError) {
    // Deliberately not attributed to "this setup". The slot is free by the
    // time we ask, so in principle the periodic refresh could have recorded
    // the message in between — reporting it as the last thing recorded is true
    // either way, and is the sentence that actually helps.
    return {
      message: "Moombox stopped waiting after 60 seconds. The setup is no longer running, and the last " +
        `thing the server recorded was: ${probe.lastError}`,
      variant: "danger",
      icon: "exclamation-octagon",
    };
  }
  if (cookieSetupRefreshAdvanced(baseline, probe)) {
    return {
      message: "Moombox stopped waiting after 60 seconds, but the server had already finished this setup — " +
        "the cookies it extracted were saved." +
        (wizard
          ? " This wizard cannot tell which platform it accepted, so it will not mark one as configured " +
            "here — press Try Again, or set cookies up from Settings once setup is done."
          : " Check the cookie status, and try again only if it still shows no sign-in."),
      variant: "primary",
      icon: "info-circle",
    };
  }
  return {
    message: "Moombox stopped waiting after 60 seconds. The setup is no longer running on the server, but it " +
      "recorded neither a result nor an error — nothing may have been saved. Check the cookie status " +
      "before signing in again.",
    variant: "warning",
    icon: "question-circle",
  };
}

/**
 * How each platform words the state "this install was never configured".
 *
 * The asymmetry is deliberate and predates this helper: YouTube without cookies
 * is a warning, because almost everything Moombox does with YouTube wants them;
 * Twitch without cookies is the ordinary anonymous mode and gets the neutral
 * "off" dot. Keeping it as data is what lets one function serve both badges.
 */
const COOKIE_INDICATOR_PLATFORMS = {
  youtube: {
    name: "YouTube",
    code: "YT",
    absent: { className: "indicator-warn", title: "YouTube: No cookies" },
    // Which key of the platform's status payload carries WHY an inconclusive
    // check could not conclude. See CookieStatusPayload / TwitchAuthStatus-
    // Payload in internal/web/routes/cookies.go — the two halves land on
    // differently-named keys because they come off one AuthStatus.
    errorKey: "youtubeError",
  },
  twitch: {
    name: "Twitch",
    code: "TW",
    absent: { className: "indicator-off", title: "Twitch: Anonymous" },
    errorKey: "twitchError",
  },
};

/**
 * The job status a park lands on. database.StatusCookies in Go
 * (internal/database/types.go); app.js carries its own copies for the action
 * sets. Pinned against the Go constant by
 * TestParkedCookiePlatformsAttributesToTheRightPlatform.
 */
const PARKED_JOB_STATUS = "COOKIES?";

/**
 * Which platforms have at least one job parked in COOKIES?, as
 * {youtube, twitch}.
 *
 * THE WEB HALF of the TUI's parkedCookieJobs (internal/tui/status_bar.go),
 * ported deliberately rather than re-derived, so the two dashboards attribute
 * the same alarm to the same platform:
 *
 *   - PER PLATFORM. A single unfiltered flag is what the TUI shipped first, and
 *     it reddened YouTube for a parked TWITCH job — an alarm pointed at the
 *     platform that was fine, which sends the operator to re-export credentials
 *     that were never the problem.
 *   - An ABSENT platform counts as YouTube, matching the TUI and matching every
 *     other platform test in app.js (`job.platform === "twitch"`, everything
 *     else is YouTube). Pre-Twitch rows really do carry "", and the importer
 *     backfills exactly "youtube" when it meets one.
 *   - NO ParkReason FILTER, also matching the TUI. Membership, dead
 *     credentials and the pre-v18 zero value all escalate, because in all three
 *     the remedy is credentials of some kind. What the red badge means is "a
 *     download stopped for want of usable credentials", not "your cookies
 *     expired"; the job row's own progress text carries the difference.
 *
 * Pure over the jobs already in memory — no fetch — and it stops as soon as
 * both platforms are seen, because it runs on every job event.
 */
export function parkedCookiePlatforms(jobs) {
  const parked = { youtube: false, twitch: false };
  for (const job of jobs || []) {
    if (job?.status !== PARKED_JOB_STATUS) continue;
    if (job.platform === "twitch") parked.twitch = true;
    else parked.youtube = true;
    if (parked.youtube && parked.twitch) break;
  }
  return parked;
}

/**
 * Decide the dashboard indicator for one platform: {className, title}.
 *
 * FOUR states where there were three, and the new one is the whole point. The
 * old chain ended `else -> "Not verified"`, in red, which is what a transient
 * network fault rendered as: the server reports `authenticated: false` for a
 * check that could not reach the site, exactly as it does for one the site
 * rejected, and the badge could not tell them apart. `verification` is the
 * field that can — "ok", "failed" or "unknown" — and only "failed" is a
 * conclusion about the credentials.
 *
 * TWO PROPERTIES CARRY THE ADDITIVE CONTRACT, and both are about a NEWER
 * FRONTEND AGAINST AN OLDER BINARY, which emits neither `verification` nor (on
 * the Twitch side) `found`:
 *
 *   - the comparison is POSITIVE (`=== "unknown"`). Written as `!== "ok"` a
 *     missing field would hedge about every platform on every older build.
 *   - `authenticated` is tested BEFORE `found`. Twitch's payload carried no
 *     `found` key at all until this arc, so an older binary leaves it
 *     undefined; ordering the absence test first would render a working,
 *     authenticated Twitch session as "Anonymous".
 *
 * The relogin arm stays first, and it is the caller's flag to compute because it
 * arrives on a different key of the status payload than the per-platform check
 * result the rest of this function reads — NOT because the caller filters it.
 * It used to be conjoined with the auto_enabled config flag at the call site,
 * and that gate is gone: "a human must sign in again" is exactly as true, and
 * exactly as actionable, for an install that maintains cookies.txt by hand. Do
 * not reintroduce it here or there — the TUI has never had one, and the two
 * surfaces are supposed to agree. See updateStatusBar in app.js.
 *
 * `parked` (a job stopped in COOKIES? for want of usable credentials) comes
 * from the caller because it is computed from the job list rather than from
 * the status payload; see parkedCookiePlatforms. `status.fileError` means
 * cookies.txt is PRESENT and could not be read, which the `!found` arm used to
 * render as never-configured.
 *
 * ONE PRECEDENCE, THE TUI'S (owner ruling R-D4): COOKIE_BADGE_PRECEDENCE,
 * compared with tui.CookieBadgePrecedence by cmd/moombox's parity test. The
 * check alone decides one of fileUnreadable / rejected / unknown / none / ok —
 * cmd/moombox cookieBadgeFor's ladder, `authenticated` first, so an unreadable
 * file under a jar that still authenticates stays green — and relogin and
 * parked are laid over it in the list's order. Relogin first; then an
 * unreadable cookies.txt, ABOVE a parked job: it explains the park, and it is
 * the one remedy the parked arm would send the operator away from. The
 * dashboard used to rank parked above it, so the same state read "YT?" in
 * the TUI and red "download stopped for want of credentials" here. Parked
 * outranks a healthy check: a park is evidence from a real download attempt,
 * and it outranks a check that merely asked.
 *
 * key at all and both titles degrade to exactly today's sentence.
 */
export function cookieIndicatorState(platform, status, reloginRequired, parked, nowMs = Date.now()) {
  const meta = COOKIE_INDICATOR_PLATFORMS[platform];
  const state = cookieBadgeState(cookieCheckState(status), !!reloginRequired, !!parked);
  if (cookieFlickering(status, reloginRequired, parked, nowMs)) {
    return { className: "indicator-warn", title: `${meta.name}: ${sessionHealthText(status, nowMs)}` };
  }
  const reason = status?.[meta.errorKey];
  const cause = reason ? ` (${reason})` : "";
  switch (state) {
    case "checking":
      return { className: "indicator-checking", title: `${meta.name}: Checking cookies…` };
    case "relogin":
      return { className: "indicator-error", title: `${meta.name}: Re-login required` };
    case "fileUnreadable":
      return { className: "indicator-error", title: `${meta.name}: cookies.txt could not be read (${status.fileError})` };
    case "parked":
      return { className: "indicator-error", title: `${meta.name}: A download stopped for want of usable credentials` };
    case "rejected":
      return { className: "indicator-error", title: `${meta.name}: Not authenticated${cause}` };
    case "unknown":
      return {
        className: "indicator-warn",
        title: `${meta.name}: Cookies saved — Moombox could not establish whether they work${cause}`,
      };
    case "none":
      return meta.absent;
  }
  return { className: "indicator-ok", title: `${meta.name}: Authenticated` };
}

/**
 * COOKIE_BADGE_PRECEDENCE is the cookie badge's one written precedence (owner
 * ruling R-D4), the TUI's: tui.CookieBadgePrecedence, which renderCookieStatus
 * (internal/tui/status_bar.go) follows. Parked and rejected render alike in the
 * TUI and sit side by side. cmd/moombox's parity test compares the two lists.
 *
 * "checking" is first (owner ruling R-H2): until the first auth check of the
 * server process has answered, the status says nothing, so the badge shows
 * neither the no-cookies nor the re-login state, whatever else holds.
 */
export const COOKIE_BADGE_PRECEDENCE = ["checking", "relogin", "fileUnreadable", "parked", "rejected", "unknown", "none", "ok"];

/**
 * cookieCheckState is what the auth check alone says, the dashboard's twin of
 * cmd/moombox cookieBadgeFor: "ok" when authenticated (first, so an older
 * binary's Twitch payload, which has no `found`, still reads as signed in,
 * and an unreadable file under a jar that still authenticates stays green),
 * then "fileUnreadable", "none" (no cookies), "unknown" (inconclusive) and
 * "rejected" (cookies the site refused). `fileError` and `verification` are
 * additive keys an older binary omits; their arms then never fire.
 *
 * "checking" comes before all of them (cookieCheckPending): the first auth
 * check of the server process has not answered, and every other key is then
 * a zero value that says nothing.
 * @param {object|null|undefined} status
 * @returns {"checking"|"ok"|"fileUnreadable"|"none"|"unknown"|"rejected"}
 */
export function cookieCheckState(status) {
  if (cookieCheckPending(status)) return "checking";
  if (status?.authenticated) return "ok";
  if (status?.fileError) return "fileUnreadable";
  if (!status?.found) return "none";
  if (status?.verification === "unknown") return "unknown";
  return "rejected";
}

/**
 * cookieCheckPending says the first cookie auth check of the server process
 * has not finished, for any of the status payloads given (`cookieStatus`,
 * `twitchAuthStatus`). The dashboard is served before that check answers
 * (owner ruling R-H2). It is the twin of Go's cookies.AuthStatus.Unchecked,
 * which cmd/moombox cookieBadgesFor reads for the TUI; the two are compared
 * over web/tests/fixtures/cookie-check-parity.json.
 *
 * POSITIVE on `checked === false`: an older binary sends no `checked` key, and
 * a missing status is not a pending one, so both read as checked and the
 * dashboard behaves as it always did.
 *
 * While it holds, nothing may be shown or decided as "no cookies" or
 * "re-login required": the badge reads "checking" (cookieCheckState), the
 * re-login warnings are held back, and app.js asks /api/status again shortly.
 * @param {...(object|null|undefined)} statuses
 * @returns {boolean}
 */
export function cookieCheckPending(...statuses) {
  return statuses.some((s) => s?.checked === false);
}

/**
 * cookieIndicatorText is the text inside a platform's pill: its code ("YT",
 * "TW"), with an ellipsis while the first cookie check is pending ("YT…", the
 * TUI's short form of the same state). The pending state must not depend on
 * a tooltip, a colour or a pulse: a phone has no hover, and the pulse is off
 * under prefers-reduced-motion. "checking" is first in
 * COOKIE_BADGE_PRECEDENCE, so the check's state alone decides it.
 * @param {"youtube"|"twitch"} platform
 * @param {object|null|undefined} status
 * @returns {string}
 */
export function cookieIndicatorText(platform, status, flickering = false) {
  const code = COOKIE_INDICATOR_PLATFORMS[platform].code;
  if (flickering) return `${code}~`;
  return cookieCheckState(status) === "checking" ? `${code}…` : code;
}

/**
 * SESSION_QUIET_RESET_MS is how long after a page last rendered signed out the
 * session still reads as flickering: Go's livenessQuietReset (24 h), which is
 * also when the recovery back-off starts over.
 */
export const SESSION_QUIET_RESET_MS = 24 * 60 * 60 * 1000;

/**
 * sessionHealth is the dashboard's twin of Go's cookies.SessionHealthOf (owner
 * ruling KA-4), compared with it over
 * web/tests/fixtures/session-health-parity.json. It is derived on every draw
 * from the platform's status payload and never stored:
 *
 *   - "relogin": the API check concluded the stored cookies are refused.
 *   - "flickering": a page rendered signed out less than 24 h ago and the API
 *     check has not failed. Moombox keeps working and retries on its own
 *     back-off; there is nothing for the operator to do.
 *   - "ok": neither.
 *
 * `pageSignedOutAt` is an additive key: an older binary omits it and every
 * session then reads "ok" or "relogin", as before.
 * @param {object|null|undefined} status cookieStatus or twitchAuthStatus
 * @param {number} nowMs
 * @returns {"ok"|"flickering"|"relogin"}
 */
export function sessionHealth(status, nowMs) {
  if (status?.found && status?.verification === "failed") return "relogin";
  const signedOut = Date.parse(status?.pageSignedOutAt || "");
  if (!Number.isNaN(signedOut) && nowMs - signedOut < SESSION_QUIET_RESET_MS) return "flickering";
  return "ok";
}

/**
 * cookieFlickering says the pill shows the flickering state: the badge would
 * otherwise read healthy (COOKIE_BADGE_PRECEDENCE's "ok") and sessionHealth is
 * "flickering". Every other badge state already says something the operator
 * should act on or wait for, and keeps its own text.
 * @returns {boolean}
 */
export function cookieFlickering(status, reloginRequired, parked, nowMs = Date.now()) {
  return cookieBadgeState(cookieCheckState(status), !!reloginRequired, !!parked) === "ok"
    && sessionHealth(status, nowMs) === "flickering";
}

/**
 * sessionHealthText is the sentence for the flickering state, with the time
 * of the next automatic attempt (`nextRecoveryAt`, the end of the current
 * back-off window). A signed-out page asks for the attempt, so once the
 * window is over the next one comes with the next such page.
 * @returns {string}
 */
export function sessionHealthText(status, nowMs) {
  const next = Date.parse(status?.nextRecoveryAt || "");
  const when = !Number.isNaN(next) && next > nowMs
    ? `no automatic attempt before ${formatAttemptTime(next, nowMs)}`
    : "next automatic attempt when a page next renders signed out";
  return `Signed in, but pages are intermittently signed out; ${when}`;
}

/**
 * sessionHealthLines is the flickering state as visible text for the Settings
 * cookie block: one line for each active platform whose pill reads "YT~" /
 * "TW~", the platform's name and sessionHealthText's sentence with the time
 * of the next automatic attempt. The pill has room for the short form only,
 * and its tooltip is out of reach on a phone. Empty when no platform
 * flickers. Worked out on every draw from the status payload, never stored.
 * @param {Array<{platform: string, status: object, relogin: boolean, parked: boolean, active: boolean}>} platforms
 * @param {number} nowMs
 * @returns {string[]}
 */
export function sessionHealthLines(platforms, nowMs = Date.now()) {
  const lines = [];
  for (const p of platforms) {
    if (!p.active || !cookieFlickering(p.status, p.relogin, p.parked, nowMs)) continue;
    lines.push(`${COOKIE_INDICATOR_PLATFORMS[p.platform].name}: ${sessionHealthText(p.status, nowMs)}`);
  }
  return lines;
}

/**
 * RENEWAL_GROUP_LABELS names the census groups of `renewalCensus` (Go's
 * cookies.CensusGroup) the way Go's censusGroupLabel does.
 */
const RENEWAL_GROUP_LABELS = {
  sid: "SID family",
  sidcc: "SIDCC",
  psidts: "PSIDTS pair",
  login_info: "LOGIN_INFO",
  google_account: "Google account",
  twitch: "Twitch auth-token",
};

/** renewalSpan words a length of time in ms the way Go's renewalSpan does. */
function renewalSpan(ms) {
  const MIN = 60 * 1000;
  const HOUR = 60 * MIN;
  if (ms < MIN) return "under a minute";
  if (ms < HOUR) return `${Math.floor(ms / MIN)} min`;
  if (ms < 48 * HOUR) return `${Math.floor(ms / HOUR)} h`;
  return `${Math.floor(ms / (24 * HOUR))} d`;
}

/**
 * renewalLine is the dashboard's twin of Go's cookies.RenewalLine (owner
 * ruling KA-5), compared with it over
 * web/tests/fixtures/renewal-line-parity.json: when a YouTube reply last
 * renewed a cookie, what the last browser pass renewed, and when the next
 * daily visit is due. It reads three additive keys of
 * GET /api/cookies/auto-status (`replyRenewedAt`, `renewalCensus`,
 * `nextVisitDue`), which carry names and times only. "" when none is set, as
 * from an older binary.
 * @param {object|null|undefined} status the auto-status payload
 * @param {number} nowMs
 * @returns {string}
 */
export function renewalLine(status, nowMs) {
  const ago = (ms) => `${renewalSpan(Math.max(nowMs - ms, 0))} ago`;
  const label = (group) => RENEWAL_GROUP_LABELS[group] || String(group);
  const parts = [];

  const reply = Date.parse(status?.replyRenewedAt || "");
  if (!Number.isNaN(reply)) parts.push(`YouTube replies renewed cookies ${ago(reply)}`);

  const census = status?.renewalCensus;
  const at = Date.parse(census?.at || "");
  if (census && !Number.isNaN(at)) {
    let part = `browser pass ${ago(at)}`;
    if (!census.stamped) {
      part += ", what it renewed is unknown";
    } else {
      const groups = Array.isArray(census.groups) ? census.groups : [];
      const renewed = groups.filter((g) => g.renewed?.length > 0).map((g) => label(g.group));
      part += renewed.length ? ` renewed ${renewed.join(", ")}` : " renewed nothing";
      let oldest = null;
      let oldestAt = NaN;
      for (const g of groups) {
        const t = Date.parse(g.renewedAt || "");
        if (!Number.isNaN(t) && (oldest === null || t < oldestAt)) {
          oldest = g;
          oldestAt = t;
        }
      }
      if (oldest && oldestAt < at) part += ` (oldest: ${label(oldest.group)}, ${ago(oldestAt)})`;
    }
    parts.push(part);
  }

  const due = Date.parse(status?.nextVisitDue || "");
  if (!Number.isNaN(due)) {
    parts.push(due > nowMs ? `next daily visit in ${renewalSpan(due - nowMs)}` : "daily visit due");
  }
  return parts.length ? `Renewal: ${parts.join("; ")}` : "";
}

/**
 * latencyBackfillLine is the dashboard's twin of Go's
 * worker.LatencyBackfillLine (owner ruling RV-20), compared with it over
 * web/tests/fixtures/latency-backfill-line-parity.json: the one line beside
 * the monitors.latency_backfill switch in Settings, from the status object
 * of initial_state, the latency_backfill frame and GET /api/latency-backfill
 * ({state, pause, until, done, total}). A rate-limit pause's end is worded
 * as a wall-clock time in the zone utcOffsetMinutes east of UTC. "" for no
 * status, or a state this build does not know.
 * @param {object|null|undefined} status
 * @param {number} utcOffsetMinutes
 * @returns {string}
 */
export function latencyBackfillLine(status, utcOffsetMinutes) {
  if (!status) return "";
  const done = Number(status.done) || 0;
  const total = Number(status.total) || 0;
  const noun = total === 1 ? "recording" : "recordings";
  const counts = total > 0 ? `${done} of ${total} ${noun} done` : "";
  const withCounts = (head) => (counts ? `${head} (${counts})` : head);
  switch (status.state) {
    case "off":
      return withCounts("off");
    case "waiting":
      return withCounts("waiting to start");
    case "running":
      return counts || "running";
    case "paused":
      switch (status.pause) {
        case "offline":
          return withCounts("paused: offline");
        case "capture_live":
          return withCounts("paused: a capture is starting");
        case "rate_limit": {
          const until = Date.parse(status.until || "");
          if (Number.isNaN(until)) return withCounts("paused: YouTube rate limit");
          const at = new Date(until + utcOffsetMinutes * 60000);
          const hhmm = `${String(at.getUTCHours()).padStart(2, "0")}:${String(at.getUTCMinutes()).padStart(2, "0")}`;
          return withCounts(`paused: YouTube rate limit until ${hhmm}`);
        }
      }
      return withCounts("paused");
    case "caught_up": {
      if (total === 0) return "caught up (no recordings to ask about)";
      if (done >= total) return `caught up (${total} ${noun})`;
      return `caught up (${counts}; ${total - done} not answered yet)`;
    }
  }
  return "";
}

/**
 * formatClockTime is a local wall-clock time, "14:05", for a timestamp in ms.
 */
export function formatClockTime(ms) {
  const d = new Date(ms);
  return `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
}

/**
 * formatAttemptTime is formatClockTime for a time ahead, with the weekday in
 * front ("Sat 14:05") when it falls on another local day than nowMs: a
 * back-off window can be a day long, and a bare clock time would then read
 * as today's. The TUI's attemptClock words it the same way.
 */
export function formatAttemptTime(ms, nowMs) {
  const d = new Date(ms);
  const now = new Date(nowMs);
  const sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
  const clock = formatClockTime(ms);
  return sameDay ? clock : `${["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"][d.getDay()]} ${clock}`;
}

/**
 * cookieBadgeState lays relogin and parked over the check's state by
 * COOKIE_BADGE_PRECEDENCE: the first state on the list that holds.
 * @param {string} check cookieCheckState's answer
 * @param {boolean} relogin
 * @param {boolean} parked
 * @returns {string}
 */
export function cookieBadgeState(check, relogin, parked) {
  for (const s of COOKIE_BADGE_PRECEDENCE) {
    if (s === "relogin" ? relogin : s === "parked" ? parked : check === s) return s;
  }
  return check;
}

/**
 * Word the toast for a manual cookie recheck: {message, variant}.
 *
 * THE SAME GESTURE AS THE TUI'S R C CHORD, and it was answering it
 * differently. This toast said "Cookies refreshed successfully" or "Cookie
 * check completed", keyed on `data.success` — which is
 * `youtubeAuthenticated || twitchAuthenticated`, and therefore false for a
 * check that never reached the site. So the one gesture whose entire purpose
 * is "tell me what my credentials are doing" answered with a sentence that
 * named neither the platform nor the finding, in the arc that taught every
 * other surface to say exactly that.
 *
 * `message` is deliberately NOT worded here. It is rendered by
 * cookies.RecheckReport in Go and reproduced below character for character,
 * pinned by a test that runs this function and compares against the Go output
 * — the same discipline RefreshDeclinedCauses is held to, because "the two
 * UIs answer the same question the same way" is a property that decays the
 * moment one side is edited alone.
 *
 * `variant` is web-only (Shoelace has no counterpart in the TUI) and ranks
 * the outcomes: a conclusive failure is the thing to act on, so it outranks a
 * check that concluded nothing, which in turn outranks a clean pass.
 *
 * The `default` arm is the additive contract, and it degrades to the
 * UNQUALIFIED legacy copy rather than to the hedged one — same rule
 * cookieIndicatorState follows. An older binary emits no `verification` at
 * all, and hedging about every recheck on every older build would be a new
 * wrong answer in place of the old one.
 */
export function cookieRecheckToast(activePlatforms, cookieStatus, twitchAuthStatus, success) {
  // The legacy two-arm copy, reached only where this function cannot word a
  // truthful answer. Written once so the fallback cannot drift from itself.
  const legacy = () => ({
    message: success ? "Cookies refreshed successfully" : "Cookie check completed",
    variant: success ? "success" : "primary",
  });

  // MISSING is not EMPTY. An absent activePlatforms means we do not know which
  // platforms are configured; an empty one means none are, and only the second
  // may be reported as such.
  if (!activePlatforms) return legacy();

  const rows = [
    ["youtube", "YouTube", cookieStatus],
    ["twitch", "Twitch", twitchAuthStatus],
  ].filter(([key]) => activePlatforms[key] === true);

  const parts = [];
  let failed = false;
  let unestablished = false;
  for (const [, label, status] of rows) {
    switch (status?.verification) {
      case "ok":
        parts.push(`${label} OK`);
        break;
      case "failed":
        parts.push(`${label} not authenticated`);
        failed = true;
        break;
      case "unknown":
        parts.push(`${label} — could not establish`);
        unestablished = true;
        break;
      default:
        return legacy();
    }
  }

  if (parts.length === 0) {
    return { message: "Cookies: no platforms configured", variant: "neutral" };
  }
  return {
    message: "Cookies: " + parts.join(", "),
    variant: failed ? "danger" : unestablished ? "warning" : "success",
  };
}

/**
 * cookieRefreshPreflightToast is the sentence the dashboard shows BEFORE a
 * manual browser-cookie refresh runs (shift+click on the header, or the
 * Settings page's "Refresh cookies from browser profile" button).
 *
 * The default sentence is a claim only one of the two acquisition modes can
 * support. Under "profile" the server never launches anything — saying
 * "browser" would describe a mechanism the operator switched off, the same
 * unearned cause as telling a gated operator to install a browser they already
 * have. The server still decides; this only names what it will decide.
 *
 * Lives here rather than in app.js so it can be executed in Go tests. The
 * TUI's twin is cookieRefreshFeedback in internal/tui/app_actions.go, and the
 * two are pinned to the same sentences by exact equality
 * (TestRefreshPreflightSentenceAgreesAcrossSurfaces); unlike the rung-3 pair
 * they name no per-surface affordance, so they do not diverge. An absent mode
 * (an older binary that has no cookies.acquisition) reads as auto.
 */
export function cookieRefreshPreflightToast(acquisition) {
  return acquisition === "profile"
    ? "Importing cookies from the browser profile..."
    : "Running browser cookie refresh...";
}

/**
 * cookieRefreshMechanismLabel is the SUBJECT of every post-flight toast the
 * manual refresh renders: the mechanism that actually ran.
 *
 * cookieRefreshPreflightToast above names what WILL run, from the mode, because
 * before the pass that is all there is. Afterwards the server knows better —
 * `mechanism` on the /api/cookies/auto-refresh payload is the path the pass
 * chose — and the two disagree wherever the HOST decides rather than the
 * setting: a machine with no browser installed imports in "auto" mode and
 * always has. Every result toast said "Browser cookie refresh ..." after such
 * an import, which is why this reads the payload first.
 *
 * The mode is the fallback, not the source, and it covers two cases with one
 * rule: a pass that declined before choosing sends an empty `mechanism`, and an
 * OLDER binary sends no such key at all. Both land here, and both get the
 * sentence the pre-flight toast already used.
 *
 * The TUI's twin is cookieRefreshMechanismLabel in internal/tui/app_actions.go;
 * the two are pinned to identical output by exact equality
 * (TestRefreshPostflightMechanismAgreesAcrossSurfaces).
 */
export function cookieRefreshMechanismLabel(mechanism, acquisition) {
  if (mechanism === "profile-import") return "Browser-profile cookie import";
  if (mechanism === "browser") return "Browser cookie refresh";
  return acquisition === "profile"
    ? "Browser-profile cookie import"
    : "Browser cookie refresh";
}

/**
 * Is the viewer sitting AT the host, as far as the page can tell?
 *
 * A strict SUBSET of what the server's isLoopback accepts
 * (internal/web/middleware.go: net.ParseIP(ip).IsLoopback() plus the literal
 * "localhost", so all of 127.0.0.0/8 and every spelling of ::1). The four below
 * are the ones a browser actually puts in location.hostname; anything else a
 * local viewer might have typed — 127.0.0.2, 127.1, foo.localhost — misses, and
 * a miss errs toward "you are remote", which costs that viewer one extra step
 * in a panel that holds both controls. Widen it only in that direction.
 *
 * ADVISORY ONLY. The server refuses the cookie setup trio from anywhere but
 * loopback (requireLoopbackForBrowserSetup, internal/web/routes/cookies.go);
 * this exists so the UI can say so BEFORE the click rather than surfacing a 403
 * afterwards.
 *
 * @param {string} hostname - location.hostname of the page making the request
 * @returns {boolean}
 */
export function viewerIsAtTheHost(hostname) {
  return hostname === "localhost" || hostname === "127.0.0.1" ||
    hostname === "::1" || hostname === "[::1]";
}

/**
 * Where the header's "Re-login" warning should take the operator.
 *
 * Two remedies exist and only one of them works from everywhere. The
 * interactive browser login opens a REAL headed browser ON THE HOST; the import
 * needs no browser and works from wherever the dashboard is being read.
 *
 * TWO conditions, and the first outranks the second:
 *
 * 1. The viewer has to be AT the host, or a window opening there is no remedy —
 *    they would click, see nothing, and have no way to learn that a browser is
 *    waiting on a screen they cannot see. Since 2026-09-17 the server refuses
 *    them too — the cookie setup trio is loopback-gated alongside
 *    /api/setup/complete — so this predicate is no longer the only thing
 *    between a remote click and a browser window on someone else's screen. It
 *    is still the same shape as the server's IsLoopbackRequest deliberately, so
 *    the two read "local" the same way and the UI routes the viewer BEFORE the
 *    403 rather than after it.
 * 2. The host has to HAVE a browser. /api/cookies/auto-status answers that, and
 *    the container case is its empty answer.
 *
 * Everything else goes to the import panel, including an unreadable status. The
 * asymmetry is deliberate: that panel holds BOTH controls, so a local operator
 * who lands there loses one click, while a remote or container operator sent to
 * the wizard loses the only route they have.
 *
 * @param {{availableBrowsers?: Array}|null|undefined} status - GET /api/cookies/auto-status
 * @param {string} hostname - location.hostname of the page making the request
 * @returns {"wizard"|"import"}
 */
export function reloginPromptTarget(status, hostname) {
  // One expression, two callers: the Settings panel's "Set up" buttons ask the
  // same question before they POST. A miss errs toward "import" here, which
  // costs a local viewer one click in a panel that holds both controls.
  const atTheHost = viewerIsAtTheHost(hostname);
  if (!atTheHost) return "import";
  const available = status && Array.isArray(status.availableBrowsers) ? status.availableBrowsers.length : 0;
  return available > 0 ? "wizard" : "import";
}

/**
 * Apply the per-channel override inputs to a channel payload. A blank input
 * (undefined number / empty string) clears the key so the server falls back
 * to the global value; a present value is validated against the same bounds
 * config.Validate uses for the globals. Returns { channel, error }. Keys the
 * dialog does not show (the retired num_desc_lookbehind) ride through as given.
 */
export function applyChannelOverrides(channel, { outputDirectory, archiveWindowDays, archiveSlots }) {
  const out = { ...channel };
  const setInt = (key, value, label, min, max) => {
    if (value === undefined || value === null || value === "") {
      delete out[key];
      return null;
    }
    if (!Number.isInteger(value) || value < min || value > max) {
      return `${label} must be a whole number ${min}-${max} (blank = use the global/default value)`;
    }
    out[key] = value;
    return null;
  };
  const err =
    setInt("archive_window_days", archiveWindowDays, "Archive window", 1, 3650) ||
    setInt("archive_slots", archiveSlots, "Archive slots", 1, 100);
  if (err) return { channel, error: err };
  const dir = (outputDirectory || "").trim();
  if (dir) out.output_directory = dir; else delete out.output_directory;
  return { channel: out, error: null };
}

/**
 * How many jobs a process restart interrupts: the ones downloading, live or
 * muxing. "Queued" and "Upcoming" are absent: nothing of theirs is running
 * yet. The dashboard's one copy of the rule the TUI holds as
 * activeDownloadCount (internal/tui/app.go); the status bar's active count
 * and every restart warning read it.
 */
export function activeDownloadCount(jobs) {
  return (jobs || []).filter(
    (j) => j.status === "Downloading" || j.status === "Live" || j.status === "Muxing",
  ).length;
}

/**
 * The sentence every restart prompt shows while downloads are active, or ""
 * when none are. `restart` names what restarts ("update restart" from the
 * update dialog, "restart" from Settings), so the wording has one home.
 */
export function activeDownloadsRestartWarning(count, restart = "restart") {
  if (!(count > 0)) return "";
  const noun = count === 1 ? "download is" : "downloads are";
  return `${count} ${noun} active — the ${restart} interrupts them, and live segments during the ~30s gap may be lost (Twitch especially).`;
}

/**
 * Job-status action sets — the dashboard's copy of which statuses each
 * quick action targets, read by the details dialog (job-details.js), the job
 * cards, and the batch action bar (app.js). Each mirrors a Go predicate in
 * internal/jobverbs (Cancellable, ReinitializableStatus, MuxableStatus less its
 * Finished arm, DeletableStatus, ResumableStatus less its incomplete-tail arm),
 * which the REST routes, the TUI and the worker verbs call; cmd/moombox's
 * TestVerbStatusSetsMatchTheDashboard compares the two over every JobStatus.
 */
export const CANCEL_STATUSES = new Set(["Downloading", "Live", "Upcoming", "Queued", "Muxing", "COOKIES?"]);
export const REINIT_STATUSES = new Set(["Error", "Cancelled", "COOKIES?"]);
export const MUX_STATUSES = new Set(["Cancelled", "Error"]);
export const DELETE_STATUSES = new Set(["Finished", "Error", "Cancelled", "COOKIES?"]);

// Equal to REINIT_STATUSES today by coincidence, not by contract — resume
// preserves staging, reinitialize deletes it; keep them separately gated.
export const RESUMABLE_STATUSES = new Set(["Cancelled", "Error", "COOKIES?"]);

// The arms beside the sets: statuses a verb accepts only with a row fact.
// Resume a Finished job only when its tail is incomplete (canResumeJob); Mux
// one only while a part its finalize could not mux is staged (the server's
// unmuxedParts, job-details.js); import chapters into one only when its tail
// is complete (chapterImportAllowed). Go: jobverbs.ResumableStatus,
// MuxNeedsUnmuxedParts, ChapterImportableStatus — compared by the same test.
export const RESUME_TAIL_STATUSES = new Set(["Finished"]);
export const MUX_PARTS_STATUSES = new Set(["Finished"]);
export const CHAPTER_IMPORT_STATUSES = new Set(["Finished"]);

// Mark watched / unwatched (the batch bar, app.js) and Trim (the details
// dialog, with an archive file) act on a Finished job only. Go:
// jobverbs.WatchableStatus, TrimmableStatus. Resume is a YouTube verb
// (canResumeJob); Go: jobverbs.ResumeSupported.
export const WATCHED_STATUSES = new Set(["Finished"]);
export const TRIM_STATUSES = new Set(["Finished"]);
export const RESUME_PLATFORMS = new Set(["youtube"]);

// ── Chat status ──────────────────────────────────────────────────────────────
// The badge variant for each chat_status a job row can carry — Go's
// database.ChatStatus, the closed set the worker writes ("" draws no badge).
// cmd/moombox's TestChatStatusSetMatchesTheDashboard compares the keys with
// database.ChatStatuses. "error" is not a value: nothing writes it.
export const CHAT_STATUS_VARIANTS = Object.freeze({
  pending: "neutral",
  downloading: "primary",
  unavailable: "neutral",
  finished: "success",
  incomplete: "warning",
});

/** The details badge variant for a chat_status; neutral for anything else. */
export function chatStatusVariant(status) {
  return Object.hasOwn(CHAT_STATUS_VARIANTS, status) ? CHAT_STATUS_VARIANTS[status] : "neutral";
}

// ── Backfill scan state ──────────────────────────────────────────────────────
// The "state" of a backfill_status frame: Go's monitor.BackfillState (and the
// TUI's mirror), compared by cmd/moombox's TestBackfillStatesMatchAcrossLayers.
export const BACKFILL_STATE = Object.freeze({
  SCANNING: "scanning",
  DONE: "done",
  ERROR: "error",
  IDLE: "idle",
});

/**
 * Whether a channel's backfill state is kept in app.backfillStatus: a scan in
 * flight, or one that failed and the next sweep retries. Go:
 * monitor.BackfillState.Retained, which decides the server's snapshot.
 */
export function isBackfillRetained(state) {
  return state === BACKFILL_STATE.SCANNING || state === BACKFILL_STATE.ERROR;
}

// ── Failing channels ─────────────────────────────────────────────────────────
// Owner ruling R-H1: a channel is flagged in the Settings channel list once
// EVERY monitor covering it has failed CHANNEL_FAILING_STREAK or more checks
// in a row, and the flag clears on the next success. The Discord alert (20
// checks) is separate. Derived on every read from the `channelMonitors`
// object (GET /api/status, the initial_state and channel_monitors frames),
// never stored.

/** Go: monitor.FailingStreak. */
export const CHANNEL_FAILING_STREAK = 3;

/**
 * channelFailing is Go's monitor.ChannelFailing: `covering` holds one health
 * entry per monitor that tracks the channel, and the channel is failing when
 * there is at least one and each has CHANNEL_FAILING_STREAK or more
 * consecutive failed checks. A monitor that still reaches the channel vouches
 * for it; one that has not checked it has no entry and says nothing. The two
 * are compared over web/tests/fixtures/channel-failing-parity.json.
 * @param {Array<{consecutiveErrors?: number}>|null|undefined} covering
 * @returns {boolean}
 */
export function channelFailing(covering) {
  if (!Array.isArray(covering) || covering.length === 0) return false;
  return covering.every((h) => (Number(h?.consecutiveErrors) || 0) >= CHANNEL_FAILING_STREAK);
}

/**
 * failingChannels is Go's monitor.FailingChannels: one platform's monitor
 * lists in, the failing channels out by ID. The entry kept for a channel is
 * its most recently checked one (a later list wins a tie), so the error shown
 * is the newest.
 * @param {Array<Array<object>>|null|undefined} monitors
 * @returns {Object<string, object>}
 */
export function failingChannels(monitors) {
  const covering = new Map();
  for (const list of Array.isArray(monitors) ? monitors : []) {
    for (const h of Array.isArray(list) ? list : []) {
      if (!h || typeof h.channelId !== "string") continue;
      if (!covering.has(h.channelId)) covering.set(h.channelId, []);
      covering.get(h.channelId).push(h);
    }
  }
  const out = {};
  for (const [id, entries] of covering) {
    if (!channelFailing(entries)) continue;
    let shown = entries[0];
    for (const h of entries.slice(1)) {
      if ((h.lastCheckedAt || 0) >= (shown.lastCheckedAt || 0)) shown = h;
    }
    out[id] = shown;
  }
  return out;
}

/**
 * failingChannel is Go's monitor.ChannelMonitors.Failing: the entry to show
 * for a failing channel, or null. Any platform but "twitch" is YouTube. An
 * older binary sends no channelMonitors, and nothing is then flagged.
 * @param {{youtube?: Array, twitch?: Array}|null|undefined} channelMonitors
 * @param {string|undefined} platform
 * @param {string} channelId
 * @returns {object|null}
 */
export function failingChannel(channelMonitors, platform, channelId) {
  const lists = platform === "twitch" ? channelMonitors?.twitch : channelMonitors?.youtube;
  const found = failingChannels(lists);
  return Object.hasOwn(found, channelId) ? found[channelId] : null;
}

// ── The YouTube helper ───────────────────────────────────────────────────────
// Whether YouTube tokens and signatures can still be made, from the
// `youtubeHelper` field of GET /api/status: {tokens, signatures}, each
// {failing, reason, since, nextCheck}. Derived on every draw, never stored.

/**
 * youtubeHelperWarning is Go's ythelper.Status.Warning, compared with it over
 * web/tests/fixtures/youtube-helper-parity.json: which warning a status calls
 * for. A server that does not send the field has no opinion, which is no
 * warning.
 * @param {object|null|undefined} status what GET /api/status answers
 * @returns {""|"tokens"|"signatures"|"both"}
 */
export function youtubeHelperWarning(status) {
  const tokens = status?.youtubeHelper?.tokens?.failing === true;
  const signatures = status?.youtubeHelper?.signatures?.failing === true;
  if (tokens && signatures) return "both";
  if (tokens) return "tokens";
  return signatures ? "signatures" : "";
}

/** What suffers without signatures: the webhooks say it in the same words. */
const WITHOUT_SIGNATURES = "Most YouTube downloads may fail or use lower quality until this clears.";

/** Each warning's label in the status bar, and what suffers while it stands. */
const YOUTUBE_HELPER_WARNINGS = Object.freeze({
  tokens: {
    label: "YouTube tokens failing",
    suffers: "Some YouTube downloads, such as members-only and age-restricted videos, may fail until this clears.",
  },
  signatures: { label: "YouTube signatures failing", suffers: WITHOUT_SIGNATURES },
  both: { label: "YouTube helper failing", suffers: WITHOUT_SIGNATURES },
});

/**
 * youtubeHelperAlert is the warning as the status bar shows it, null for
 * none: its label, and a hover text of one line each for what suffers, the
 * reason, and when Moombox checks again. With both failing that is each
 * reason, once if they are the same, and the earlier check. A check that is
 * due but has to wait (offline, a rate-limit hold) leaves a time behind that
 * has passed, so only a time ahead is given. checkAt is the time given, in
 * ms: once it has passed the text is out of date. null when none is given.
 *
 * A reason is an error's text and comes from outside: insert the hover text as
 * text, never as markup.
 * @param {object|null|undefined} status what GET /api/status answers
 * @param {number} [nowMs]
 * @returns {{label: string, title: string, checkAt: number|null}|null}
 */
export function youtubeHelperAlert(status, nowMs = Date.now()) {
  const warning = youtubeHelperWarning(status);
  if (!warning) return null;
  const { label, suffers } = YOUTUBE_HELPER_WARNINGS[warning];
  const helper = status.youtubeHelper;
  const failing = warning === "both" ? [helper.tokens, helper.signatures] : [helper[warning]];

  const lines = [suffers];
  // Two different reasons need a name each; one, or one shared by both, does not.
  const reasons = [...new Set(failing.map((state) => state.reason))];
  const names = reasons.length > 1 ? ["Tokens", "Signatures"] : ["Reason"];
  names.forEach((name, i) => {
    if (reasons[i]) lines.push(`${name}: ${reasons[i]}`);
  });
  const checks = failing.map((state) => Date.parse(state.nextCheck || "")).filter((ms) => ms > nowMs);
  const checkAt = checks.length ? Math.min(...checks) : null;
  lines.push(checkAt
    ? `Moombox checks again at ${formatAttemptTime(checkAt, nowMs)}.`
    : "Moombox checks again by itself.");
  return { label, title: lines.join("\n"), checkAt };
}

/**
 * warningText is a status bar warning as one text, for where neither its label
 * nor its hover text can be seen: each line of the two becomes a sentence.
 * Insert it as text, like the title that it is made of.
 * @param {{label: string, title: string}} warning
 * @returns {string}
 */
export function warningText({ label, title }) {
  return [label, ...title.split("\n")].map((line) => (/[.!?…]$/.test(line) ? line : `${line}.`)).join(" ");
}

// ── Channel removal ──────────────────────────────────────────────────────────
// Removing a channel asks what to do with its jobs (W25-09, owner decision).
// The confirmation counts them — GET /api/config/channels/{id}/removal — and
// offers "Remove channel, keep its N jobs" (the default), "Remove channel and
// delete its N pending jobs" (only when there are any) and Cancel; the choice
// rides the DELETE as ?jobs=keep or ?jobs=delete. "Pending" is the Queued,
// Upcoming and COOKIES? rows, less any whose staging holds footage, which
// neither choice deletes and the prompt names; active downloads are never
// touched. A Twitch channel's jobs are counted by the login their URL names,
// and none of them is pending (worker.SummarizeChannelRemoval). The dialog itself is SettingsController.chooseChannelRemoval; the
// TUI's Settings → Channels delete asks the same question
// (internal/tui/settings_channels.go).

const countOf = (n, one, many) => `${n} ${n === 1 ? one : many}`;

/**
 * The confirmation's text for removing `name`, from the removal summary the
 * server answered — `{total, pending, footage: [{id, title, status}], active}`
 * — or null when it could not be read: the prompt then offers keep and
 * Cancel only, since a delete it cannot count is not one to offer.
 * @returns {{message: string, keepLabel: string, deleteLabel: string|null}}
 */
export function channelRemovalPrompt(name, summary) {
  const lines = [`Remove "${name}" from the monitored channels?`];
  if (!summary) {
    lines.push("Its jobs could not be counted, so all of them will be kept.");
    return { message: lines.join("\n\n"), keepLabel: "Remove channel, keep its jobs", deleteLabel: null };
  }
  const total = summary.total ?? 0;
  const pending = summary.pending ?? 0;
  const footage = summary.footage ?? [];
  const active = summary.active ?? 0;
  // A zero is no proof the channel has none: a YouTube row from before jobs
  // carried their channel's ID, or one added by hand, is never counted — and
  // never deleted either, which is the one thing the zero can promise.
  lines.push(total ? `It has ${countOf(total, "job", "jobs")}.` : "No job will be deleted.");
  if (footage.length) {
    // The first three titles and a count of the rest.
    const names = footage.slice(0, 3).map((f) => `"${f.title || f.id}"`);
    if (footage.length > 3) names.push(`and ${footage.length - 3} more`);
    lines.push(`${countOf(footage.length, "parked recording", "parked recordings")} with footage will be kept either way: ${names.join(", ")}.`);
  }
  if (active) {
    lines.push(`${countOf(active, "download", "downloads")} in progress ${active === 1 ? "is" : "are"} not affected.`);
  }
  return {
    message: lines.join("\n\n"),
    keepLabel: total ? `Remove channel, keep its ${countOf(total, "job", "jobs")}` : "Remove channel",
    deleteLabel: pending ? `Remove channel and delete its ${countOf(pending, "pending job", "pending jobs")}` : null,
  };
}

/**
 * The toast once the DELETE succeeded: `choice` is what was asked, `data`
 * the response body — `{jobsDeleted, footageKept}` for a delete.
 */
export function channelRemovedToast(choice, summary, data) {
  if (choice === "delete") {
    const kept = data?.footageKept?.length ?? 0;
    let msg = `Channel removed; ${countOf(data?.jobsDeleted ?? 0, "pending job", "pending jobs")} deleted`;
    if (kept) msg += `, ${countOf(kept, "parked recording", "parked recordings")} with footage kept`;
    return msg;
  }
  if (!summary) return "Channel removed; its jobs were kept";
  const total = summary.total ?? 0;
  return total ? `Channel removed; its ${countOf(total, "job", "jobs")} ${total === 1 ? "was" : "were"} kept` : "Channel removed";
}

/**
 * Whether a job can be resumed (staging preserved, continue where it stopped).
 * One rule for the details button, the batch bar, and the batch action: the
 * status must be resumable — or Finished with an incomplete tail — AND the job
 * must be a YouTube job with staging on disk. The server enforces the same
 * three conditions (jobs.go resume route); this keeps the UI from offering
 * what the server will refuse.
 *
 * `hasStaging` is on every list row that passes the status and platform
 * arms below (the server's worker.ListJob applies the same two, owner
 * decision PE-5 as ruling R-B2 narrowed it) and on the details view's
 * fetched job, whatever its status; a row without
 * it (`undefined`) is unknown, and by default passes through to the server's
 * check — only a known `false` excludes.
 *
 * `requireKnownStaging` inverts that tolerance where staging must be known:
 * the details view renders before _fetchStagingFields resolves, so
 * pass-through would flash the button and leave it showing when the fetch
 * fails, and the row's inline icon is Resume only over staging the server
 * reported. There, staging must be exactly `true`.
 */
export function canResumeJob(job, { requireKnownStaging = false } = {}) {
  const statusOk = RESUMABLE_STATUSES.has(job.status) || (RESUME_TAIL_STATUSES.has(job.status) && !!job.incompleteTail);
  const stagingOk = requireKnownStaging ? job.hasStaging === true : job.hasStaging !== false;
  return statusOk && RESUME_PLATFORMS.has(job.platform) && stagingOk;
}

/**
 * liveEdgeText is the job-details line for a live YouTube capture that
 * recorded from the live edge instead of the broadcast's start (owner
 * decision PR-R2): "Recorded from the live edge: <reason>, joined 1:23:45 in"
 * from the row's liveEdgeReason and joinOffsetSeconds, without the join when
 * it is not known yet (the finalize writes it). "" for a capture with no
 * reason, and for one whose archive records from 0 after all — a Resume
 * that recorded from the start again. The TUI's twin is liveEdgeLine
 * (internal/tui/job_details.go).
 * @param {{liveEdgeReason?: string, joinOffsetSeconds?: number|null}} job
 * @returns {string}
 */
export function liveEdgeText(job) {
  const reason = job?.liveEdgeReason;
  if (!reason) return "";
  const join = job.joinOffsetSeconds;
  if (join === 0) return "";
  const joined = typeof join === "number" && join > 0 ? `, joined ${formatTimestamp(join)} in` : "";
  return `Recorded from the live edge: ${reason}${joined}`;
}

/**
 * setAsideArchiveText is the job-details line for an archive a Reinitialize
 * of the job set aside (owner ruling R2-W1b), from the job API's
 * setAsideArchives field (worker.SetAsideArchive): the file and that it is
 * kept. The TUI's twin is setAsideArchiveLine (internal/tui/job_details.go).
 * @param {{name?: string, size?: number}} archive
 * @returns {string}
 */
export function setAsideArchiveText(archive) {
  return `${archive.name || ""} (${formatBytes(archive.size)}, kept, never replaced)`;
}

/**
 * unusedRecordingText is the job-details line for a recording a Finished
 * job's staging still holds that the archive was not made from (owner ruling
 * R-E1), from the job API's unusedRootRecording field
 * (worker.UnusedRecording). The TUI's twin is unusedRecordingLine
 * (internal/tui/job_details.go).
 * @param {{name?: string, size?: number}} kept
 * @returns {string}
 */
export function unusedRecordingText(kept) {
  return `Kept recording not in the archive: ${kept.name || ""} (${formatBytes(kept.size)})`;
}

/**
 * gapFillText is the job-details line for a live Twitch job's archive-VOD
 * gap-fill (owner decision PR-R5), from the job API's gapFill field
 * (worker.GapFillState): "Gap-fill: 1 of 2 spans fetched" while the capture
 * records, then "Gap-fill pending: 2 spans, until <time>"
 * while it waits (with why, when a look said), then "Filled 2 spans" or
 * "Kept as recorded: <reason>". "" for a job with none. until renders in the
 * viewer's locale, as the dialog's other timestamps do. The TUI's twin is
 * gapFillLine (internal/tui/job_details.go); web/tests/fixtures/
 * gap-fill-line-parity.json checks the two.
 * @param {{gapFill?: {state: string, spans?: number, done?: number, until?: string, reason?: string}}} job
 * @returns {string}
 */
export function gapFillText(job) {
  const g = job?.gapFill;
  if (!g || !g.state) return "";
  const spans = Number(g.spans) || 0;
  const n = `${spans} span${spans === 1 ? "" : "s"}`;
  switch (g.state) {
    case "fetching":
      if (spans === 0) return "";
      return `Gap-fill: ${Number(g.done) || 0} of ${n} fetched`;
    case "pending": {
      const until = g.until && !isNaN(Date.parse(g.until)) ? `, until ${new Date(g.until).toLocaleString()}` : "";
      return `Gap-fill pending: ${n}${until}${g.reason ? ` (${g.reason})` : ""}`;
    }
    case "filled":
      return `Gap-fill: filled ${n}${g.reason ? ` — ${g.reason}` : ""}`;
    case "kept":
      return `Gap-fill: kept as recorded${g.reason ? `: ${g.reason}` : ""}`;
  }
  return "";
}

/**
 * The MIME type a browser's canPlayType is asked about for an archive audio
 * codec as ffprobe names it (GET /api/jobs/{id}/audio-info), and the label
 * the notice names it by. A codec not listed is not judged: no notice.
 */
const AUDIO_CODECS = {
  aac: { mime: 'audio/mp4; codecs="mp4a.40.2"', label: "AAC" },
  opus: { mime: 'audio/mp4; codecs="opus"', label: "Opus" },
  eac3: { mime: 'audio/mp4; codecs="ec-3"', label: "E-AC-3" },
  ac3: { mime: 'audio/mp4; codecs="ac-3"', label: "AC-3" },
  mp3: { mime: "audio/mpeg", label: "MP3" },
  flac: { mime: 'audio/mp4; codecs="flac"', label: "FLAC" },
};

/**
 * unplayableAudioText is the player's notice for an archive whose audio the
 * browser cannot play (owner decision PR-R7): Moombox keeps yt-dlp's audio
 * ranking, which puts a 5.1 E-AC-3 track above stereo Opus and AAC, and most
 * Chrome and Firefox builds cannot decode it, so the archive played in
 * silence with nothing saying why. "" when the codec is unknown or canPlay
 * — the video element's canPlayType — answers anything but "".
 * @param {{codec?: string, channels?: number}} info
 * @param {(mime: string) => string} canPlay
 * @returns {string}
 */
export function unplayableAudioText(info, canPlay) {
  const known = AUDIO_CODECS[info?.codec];
  if (!known || canPlay(known.mime) !== "") return "";
  const ch = Number(info.channels) || 0;
  const layout = { 1: "mono", 2: "stereo", 6: "5.1", 8: "7.1" }[ch] || (ch > 0 ? `${ch} channels` : "");
  const what = layout ? `${known.label}, ${layout}` : known.label;
  return `This archive's audio (${what}) can't play in this browser; the file is fine. Open it in VLC or mpv.`;
}

/**
 * WAIT_MARKER is what marks a progress line as a wait ("<label>... (<tail>)")
 * rather than a delivery counter: jobstate.WaitMarker, which every Go writer
 * of a wait line builds through jobstate.WaitLine. cmd/moombox's job-state
 * parity test compares the two.
 */
export const WAIT_MARKER = "... (";

/**
 * isWaitLine is jobstate.IsWaitLine: the line carries WAIT_MARKER and closes
 * its tail. The TUI's task list reads the same predicate.
 * @param {unknown} s
 * @returns {boolean}
 */
export function isWaitLine(s) {
  return typeof s === "string" && s.includes(WAIT_MARKER) && s.endsWith(")");
}

/**
 * isAwaitingProcessing reports whether an Upcoming row is a VOD the scheduler
 * or a creator handed to stream processing, not a broadcast being waited for:
 * a row stream processing has called a VOD (isVod), or a backlog row
 * (queue_priority 1 of a channel — worker.CookieResumeStatus's rule) the
 * archive-slots scheduler admitted, whose isVod is written only once its
 * processing starts. Such a row has no stream to wait for, and read
 * "Waiting for stream..." (owner ruling R-D1). jobstate.AwaitingProcessing
 * is the Go twin the TUI's details pane reads; cmd/moombox's job-state parity
 * test runs both over the same table.
 * @param {object} job
 * @returns {boolean}
 */
export function isAwaitingProcessing(job) {
  return !!job && (job.isVod === true || (job.queuePriority === 1 && !!job.channelId));
}

/**
 * The suggested chat offsets in seconds, jobstate's constants (owner ruling
 * RV-19): the typical delay a viewer of each YouTube latency mode watched
 * behind ingest (measured head lag plus up to one segment plus the
 * player's readahead, about 15-25 / 5-9 / 3-6 s, the figures chosen inside
 * those ranges; typical, not measured per recording). INGEST for a recording placed on its file-zero wall clock
 * (mediaStartTime), START for one placed by the broadcast's start, which
 * already sits about 5 s behind ingest. cmd/moombox's parity test pins each
 * to the Go value.
 */
export const SUGGESTED_CHAT_OFFSET_INGEST_NORMAL = 20;
export const SUGGESTED_CHAT_OFFSET_INGEST_LOW = 7;
export const SUGGESTED_CHAT_OFFSET_INGEST_ULTRA_LOW = 4;
export const SUGGESTED_CHAT_OFFSET_START_NORMAL = 15;
export const SUGGESTED_CHAT_OFFSET_START_LOW = 2;
export const SUGGESTED_CHAT_OFFSET_START_ULTRA_LOW = 0;

/** database.LatencyMode.Label for the three modes YouTube names. */
export const LATENCY_MODE_LABELS = Object.freeze({
  normal: "Normal latency",
  low: "Low latency",
  ultra_low: "Ultra low latency",
});

/**
 * suggestedChatOffset is jobstate.SuggestedChatOffset: the chat offset the
 * player applies to a YouTube recording with a known latency mode whose
 * operator has set none. Returns { seconds, known, basis }; known is false
 * (seconds 0, basis "") for Twitch and for a mode not known. Ultra low on the
 * start basis is a KNOWN 0: test `known`, never the seconds' truthiness.
 * A positive offset shows chat sooner. Parity table: job-state-parity.json.
 * @param {object} job
 * @returns {{seconds: number, known: boolean, basis: string}}
 */
export function suggestedChatOffset(job) {
  const none = { seconds: 0, known: false, basis: "" };
  if (!job || job.platform === "twitch") return none;
  const mode = job.latencyMode;
  if (!Object.hasOwn(LATENCY_MODE_LABELS, mode || "")) return none;
  if (job.mediaStartTime) {
    if (mode === "normal") return { seconds: SUGGESTED_CHAT_OFFSET_INGEST_NORMAL, known: true, basis: "ingest" };
    if (mode === "low") return { seconds: SUGGESTED_CHAT_OFFSET_INGEST_LOW, known: true, basis: "ingest" };
    return { seconds: SUGGESTED_CHAT_OFFSET_INGEST_ULTRA_LOW, known: true, basis: "ingest" };
  }
  if (mode === "normal") return { seconds: SUGGESTED_CHAT_OFFSET_START_NORMAL, known: true, basis: "start" };
  if (mode === "low") return { seconds: SUGGESTED_CHAT_OFFSET_START_LOW, known: true, basis: "start" };
  return { seconds: SUGGESTED_CHAT_OFFSET_START_ULTRA_LOW, known: true, basis: "start" };
}

/**
 * latencyText is jobstate.LatencyLine, the job-details line for a YouTube
 * job's latency mode and its suggested chat offset; "" for none, and for a
 * VOD stored as unstated (an upload the backfill asked about: never a
 * stream).
 * @param {object} job
 * @returns {string}
 */
export function latencyText(job) {
  if (!job || job.platform === "twitch") return "";
  if (job.latencyMode === "unstated") return job.isVod ? "" : "Not stated by YouTube";
  const s = suggestedChatOffset(job);
  if (!s.known) return "";
  return `${LATENCY_MODE_LABELS[job.latencyMode]}, suggested chat offset ${s.seconds} s`;
}

/**
 * hasOperatorChatOffset is jobstate.HasOperatorChatOffset: the operator
 * saved a chat offset (chatOffsetSet, a 0 included), or a non-zero one was
 * saved before the flag existed. An operator's offset always wins over the
 * suggested one.
 * @param {{chatOffset?: number, chatOffsetSet?: boolean}} job
 * @returns {boolean}
 */
export function hasOperatorChatOffset(job) {
  return !!job && (job.chatOffsetSet === true || (typeof job.chatOffset === "number" && job.chatOffset !== 0));
}

/**
 * HOLD_PRECEDENCE is jobstate.HoldPrecedence: the order a Queued row's hold
 * reason is chosen in, the order the scheduler's admission sweep returns
 * early in (owner ruling R-D3). cmd/moombox's job-state parity test compares
 * the two lists, and runs queuedHold's Go twin over the same table.
 */
export const HOLD_PRECEDENCE = ["offline", "disk", "rate_limit", "retry"];

/**
 * queuedHold is jobstate.AdmissionHolds.For: why the archive-slots scheduler
 * is not admitting a Queued row at `now`, from the admissionHolds snapshot
 * (GET /api/status, the initial_state and admission_holds frames). A row
 * that is not Queued, or no snapshot, holds nothing; a hold whose time has
 * passed holds nothing either.
 * @param {{offline?: boolean, diskHeld?: boolean, rateLimitedUntil?: string,
 *          jobs?: Object<string, {attempt: number, of: number, until: string}>}|null} holds
 * @param {object} job
 * @param {number} [now] epoch milliseconds
 * @returns {{reason: string, until?: string, attempt?: number, of?: number}}
 */
export function queuedHold(holds, job, now = Date.now()) {
  if (!holds || !job || job.status !== "Queued") return { reason: "" };
  const before = (t) => !!t && now < Date.parse(t);
  const own = holds.jobs?.[job.id];
  const hasOwn = !!own && before(own.until);
  for (const r of HOLD_PRECEDENCE) {
    switch (r) {
      case "offline":
        if (holds.offline) return { reason: "offline" };
        break;
      case "disk":
        if (holds.diskHeld) return { reason: "disk" };
        break;
      case "rate_limit":
        if (job.platform !== "twitch" && before(holds.rateLimitedUntil)) return { reason: "rate_limit", until: holds.rateLimitedUntil };
        if (hasOwn && !own.attempt) return { reason: "rate_limit", until: own.until };
        break;
      case "retry":
        if (hasOwn && own.attempt > 0) return { reason: "retry", until: own.until, attempt: own.attempt, of: own.of };
        break;
    }
  }
  return { reason: "" };
}

/**
 * queuedHoldText is jobstate.QueuedHold.Text: a Queued row's line, in the
 * TUI's words. Times are the viewer's wall clock, HH:MM.
 * @param {{reason: string, until?: string, attempt?: number, of?: number}} hold
 * @returns {string}
 */
export function queuedHoldText(hold) {
  const hhmm = (t) => {
    const d = new Date(t);
    return `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
  };
  switch (hold?.reason) {
    case "offline": return "Held: offline";
    case "disk": return "Held: disk full";
    case "rate_limit": return `Held: YouTube rate limit until ${hhmm(hold.until)}`;
    case "retry": return `Retry ${hold.attempt} of ${hold.of} at ${hhmm(hold.until)}`;
  }
  return "Waiting in queue...";
}

/**
 * diskGaugeLevel is the level the disk gauge and the status-bar indicator
 * draw: the reading's warnLevel, except "holding" while the backlog's disk
 * gate holds and the reading is below critical — the gate holds until usage
 * is 2 points under the threshold, so a reading back at "warn" (or even
 * "ok") still holds admission, and said only "warn" (owner ruling R-D3).
 * @param {{warnLevel?: string}|null} disk
 * @param {{diskHeld?: boolean}|null} holds
 * @returns {"ok"|"warn"|"holding"|"critical"}
 */
export function diskGaugeLevel(disk, holds) {
  const level = disk?.warnLevel || "ok";
  if (level !== "critical" && holds?.diskHeld) return "holding";
  return level;
}

/**
 * How long a job's automatic cookie retry count stands after its last retry
 * (jobstate.CookieRetryWindow, 24 hours). The shared table's boundary cases
 * hold the two sides together.
 */
export const COOKIE_RETRY_WINDOW_MS = 24 * 60 * 60 * 1000;

/**
 * cookieRetry is jobstate.AdmissionHolds.CookieRetryFor (owner ruling
 * R2-C1): the automatic cookie retries of a job parked in COOKIES? on its
 * credentials, from the admissionHolds snapshot's cookieRetries. count 0 for
 * any other row (a membership park is settled by an account change), for a
 * job that has used none, and once the window has passed since the last one.
 * @param {{cookieRetries?: Object<string, {count: number, of: number, last: string}>}|null} holds
 * @param {object} job
 * @param {number} [now] epoch milliseconds
 * @returns {{count: number, of?: number, last?: string}}
 */
export function cookieRetry(holds, job, now = Date.now()) {
  if (!holds || !job || job.status !== "COOKIES?" || job.parkReason === "membership") return { count: 0 };
  const r = holds.cookieRetries?.[job.id];
  if (!r || !(r.count > 0) || !(now < Date.parse(r.last) + COOKIE_RETRY_WINDOW_MS)) return { count: 0 };
  return { count: r.count, of: r.of, last: r.last };
}

/**
 * cookieRetryText is jobstate.CookieRetry.Text: the parked row's line in the
 * TUI's words, "" when the job has used no retry.
 * @param {{count: number, of?: number}} retry
 * @returns {string}
 */
export function cookieRetryText(retry) {
  if (!retry || !(retry.count > 0)) return "";
  if (retry.count >= retry.of) return `Cookie retries used up (${retry.count} of ${retry.of}): no more automatic retries`;
  return `Cookie retry ${retry.count} of ${retry.of} used`;
}

/**
 * The Twitch monitor's automatic-recovery budget, as the Go side declares it
 * (jobstate.MaxTwitchAutoRetries); the job-state parity test (cmd/moombox)
 * compares the two.
 */
export const MAX_TWITCH_AUTO_RETRIES = 2;

/**
 * pendingAutoAction is the dashboard's twin of jobstate.PendingAutoAction
 * (owner ruling R-D2): the automatic action the Twitch monitor will take for
 * an Error row — "auto_mux" once its broadcast is confirmed over (a row the
 * unconfirmed-end latch marked), "auto_retry" when it is live again (the
 * offline flap or an unreachable probe, each by its park reason, before any
 * segment, retries left) — or "" for none. The error text routes nothing (a row
 * from before the park reasons existed is given its reason when the database
 * is opened). GET /api/jobs/{id} sends the Go answer as
 * pendingAutoAction; the job list and the WebSocket send the row alone, so
 * the rows derive it here. cmd/moombox's job-state parity test runs both
 * against web/tests/fixtures/job-state-parity.json.
 * @param {object|null} job
 * @returns {"auto_mux"|"auto_retry"|""}
 */
export function pendingAutoAction(job) {
  if (!job || job.platform !== "twitch" || job.status !== "Error") return "";
  if (job.parkReason === "twitch_end_unconfirmed") return "auto_mux";
  // The monitor's recovery never re-initialises a manual add
  // (jobstate.PendingAutoAction); its end latch is still the mux's.
  if (job.manuallyAdded) return "";
  if (job.parkReason !== "twitch_offline" && job.parkReason !== "twitch_unreachable") return "";
  if (job.lastVideoSeq !== undefined && job.lastVideoSeq !== null) return "";
  return (Number(job.autoRetryCount) || 0) < MAX_TWITCH_AUTO_RETRIES ? "auto_retry" : "";
}

/**
 * pendingAutoActionText is the sentence both UIs show for a pending action
 * (jobstate.AutoAction.Text): "" for none.
 * @param {string} action
 * @returns {string}
 */
export function pendingAutoActionText(action) {
  if (action === "auto_mux") return "Muxes automatically once Twitch confirms the broadcast over, while the channel is monitored";
  if (action === "auto_retry") return "Retries automatically if the broadcast is live again, while the channel is monitored";
  return "";
}

/**
 * reinitializeDeletesText is the clause a Reinitialize confirm names what the
 * reset deletes with (owner decision PR-M1), from GET
 * /api/jobs/{id}/reinitialize/preview — or the sum of several, for a batch.
 * The Go twin is worker.ReinitializePreview.Summary, which the TUI's A I
 * confirm line reads: the same words, sizes as formatBytes writes them.
 * A preview whose job waits on an automatic action (pendingAutoMux,
 * pendingAutoRetry, owner ruling R-D2) leads with what the reset cancels:
 * "cancels the pending automatic mux, and deletes …" (first, as the TUI line
 * that is cut to the terminal's width puts it).
 * A job that already has a single-file archive names it next (existingArchives,
 * owner ruling R2-W1b): the reset renames it aside where it is,
 * "sets the existing archive (3.2GB) aside, and deletes …".
 * @param {{setAsideRecordings?: number, recordedParts?: number, recordedPartBytes?: number,
 *          stagedFiles?: number, stagedBytes?: number, importedChapters?: number,
 *          pendingAutoMux?: number, pendingAutoRetry?: number,
 *          existingArchives?: number, existingArchiveBytes?: number}} p
 * @returns {string}
 */
export function reinitializeDeletesText(p) {
  const n = (k) => Number(p?.[k]) || 0;
  const plural = (count, one, many) => (count === 1 ? `1 ${one}` : `${count} ${many}`);
  const parts = [];
  if (n("setAsideRecordings") > 0) parts.push(plural(n("setAsideRecordings"), "set-aside recording", "set-aside recordings"));
  if (n("recordedParts") > 0) parts.push(`${plural(n("recordedParts"), "recorded part", "recorded parts")} (${formatBytes(n("recordedPartBytes"))})`);
  if (n("stagedFiles") > 0) parts.push(`${plural(n("stagedFiles"), "staged file", "staged files")} (${formatBytes(n("stagedBytes"))})`);
  if (n("importedChapters") > 0) parts.push(plural(n("importedChapters"), "imported chapter", "imported chapters"));
  let deletes;
  if (parts.length === 0) deletes = "deletes nothing recorded";
  else if (parts.length === 1) deletes = `deletes ${parts[0]}`;
  else deletes = `deletes ${parts.slice(0, -1).join(", ")} and ${parts[parts.length - 1]}`;
  const pending = (count, one, many) => (count === 1 ? `the pending automatic ${one}` : `${count} pending automatic ${many}`);
  const cancels = [];
  if (n("pendingAutoMux") > 0) cancels.push(pending(n("pendingAutoMux"), "mux", "muxes"));
  if (n("pendingAutoRetry") > 0) cancels.push(pending(n("pendingAutoRetry"), "retry", "retries"));
  const lead = [];
  if (cancels.length) lead.push(`cancels ${cancels.join(" and ")}`);
  const archives = n("existingArchives");
  // No size when none could be read (the archive's drive cannot be reached now).
  const archiveSize = n("existingArchiveBytes") > 0 ? ` (${formatBytes(n("existingArchiveBytes"))})` : "";
  if (archives === 1) lead.push(`sets the existing archive${archiveSize} aside`);
  else if (archives > 1) lead.push(`sets ${archives} existing archives${archiveSize} aside`);
  return lead.length ? `${lead.join(", ")}, and ${deletes}` : deletes;
}

/**
 * sumReinitializePreviews adds several previews' counts, for a batch confirm.
 * @param {object[]} previews
 * @returns {object}
 */
export function sumReinitializePreviews(previews) {
  const keys = ["setAsideRecordings", "recordedParts", "recordedPartBytes", "stagedFiles", "stagedBytes", "importedChapters",
    "pendingAutoMux", "pendingAutoRetry", "existingArchives", "existingArchiveBytes"];
  const out = Object.fromEntries(keys.map((k) => [k, 0]));
  for (const p of previews) for (const k of keys) out[k] += Number(p?.[k]) || 0;
  return out;
}

/**
 * streamUrl is the JS twin of the TUI's streamURL (internal/tui/app_actions.go,
 * the O C chord): the job's own url when it has one, else derived from the
 * platform. Twitch VOD ids carry a "tw_v" prefix on the wire. A Twitch live
 * row with no url has no page: every Twitch row Moombox creates carries its
 * url, and the one that does not is an imported live capture, whose stream id
 * names no page and whose channelName is no login — the import's "Import"
 * placeholder or the chat's display name — so twitch.tv/<channelName> was
 * somebody else's channel, or none. Empty string = nothing to copy or open.
 * @param {{url?: string, videoId?: string, platform?: string, isVod?: boolean}|null} job
 * @returns {string}
 */
export function streamUrl(job) {
  if (!job) return "";
  if (job.url) return job.url;
  if (!job.videoId) return "";
  if (job.platform === "twitch") {
    return job.isVod ? "https://www.twitch.tv/videos/" + job.videoId.replace(/^tw_v/, "") : "";
  }
  return "https://www.youtube.com/watch?v=" + job.videoId;
}

/**
 * historyEntryUrl is the page an orphaned feed-history entry names, from its
 * ID alone (an entry carries no platform). History is keyed by job ID, so a
 * Twitch job leaves its "tw_" key: a VOD's "tw_v<digits>" links to its
 * twitch.tv page through streamUrl's VOD rule; a live capture's
 * "tw_<stream id>" and a clip's "tw_clip_<slug>" name no page. Any other ID
 * links to YouTube only when it is shaped like a YouTube video ID (eleven
 * characters), so an import placeholder such as "imp_0a1b2c3d" is not linked.
 * Empty string = no link.
 * @param {string} id
 * @returns {string}
 */
export function historyEntryUrl(id) {
  if (/^tw_v\d+$/.test(id || "")) return streamUrl({ videoId: id, platform: "twitch", isVod: true });
  if ((id || "").startsWith("tw_")) return "";
  if (/^[A-Za-z0-9_-]{11}$/.test(id || "")) return streamUrl({ videoId: id });
  return "";
}

/**
 * isImportPlaceholderId reports whether a videoId is the stand-in the ZIP
 * import mints when the archive carries no YouTube id: "imp_" and the eight
 * lowercase hex digits of randomHex(4) (internal/web/routes/import_routes.go).
 * Such a job's url and embed would point at a video that does not exist, so
 * the details dialog shows neither the embed nor the URL, and the task list
 * asks i.ytimg.com for no thumbnail (renderJobItem). Exactly
 * eight digits on purpose: a real YouTube id is eleven characters, so
 * "imp_" + 7 could be one and "imp_" + 8 never is.
 * @param {string|undefined} videoId
 * @returns {boolean}
 */
export function isImportPlaceholderId(videoId) {
  return /^imp_[0-9a-f]{8}$/.test(videoId || "");
}

/** Read a dotted path ("network.port") from a config object; undefined when absent. */
export function resolveConfigPath(config, path) {
  return path.split(".").reduce((o, k) => (o == null ? undefined : o[k]), config);
}

/**
 * Snapshot the values of every restart-required path for later comparison.
 * The caller passes RESTART_REQUIRED_FIELDS so the snapshot can never fall
 * behind the list the badges are drawn from — the bug this replaced kept a
 * hand-written nine-key literal and prompted for a restart on every save.
 */
export function snapshotRestartValues(config, fields) {
  const out = {};
  for (const { path } of fields) out[path] = resolveConfigPath(config, path);
  return out;
}

/**
 * Whether any restart-required path changed between two snapshots. Booleans
 * compare by truthiness (a server that omits a false field must not read as a
 * change); everything else compares as strings (arrays join with commas).
 */
export function restartValuesChanged(original, current, fields) {
  return fields.some(({ path }) => {
    const a = current[path];
    const b = original[path];
    if (typeof a === "boolean" || typeof b === "boolean") return !!a !== !!b;
    return String(a ?? "") !== String(b ?? "");
  });
}

/**
 * Decide what a channel's `terms` should be after a save of the single-line
 * terms field. The dialog can only show ONE string, so a named map like
 * {live, vod} — or any map without a `stream` key — renders blank; rebuilding
 * terms from the field would then silently replace it with nothing.
 *
 * The TUI's rule, applied here: an UNCHANGED field keeps the existing shape
 * verbatim, whatever it is. Only an edit writes through — clearing the field
 * removes terms, and a stream-keyed map has just its `stream` key rewritten so
 * sibling keys survive.
 *
 * `seedShown` is the exact string the dialog placed in the input.
 */
export function channelTermsForSave(existingTerms, seedShown, typed) {
  if (typed === seedShown) return existingTerms;
  if (typed === "") return undefined;
  if (existingTerms && typeof existingTerms === "object" && !Array.isArray(existingTerms) && existingTerms.stream !== undefined) {
    return { ...existingTerms, stream: typed };
  }
  return typed;
}

/**
 * What looks like a URL rather than a channel ID, matched against the
 * lower-cased input: a scheme, a host name leading the input, or youtube.com,
 * youtu.be or twitch.tv anywhere. The Go side's urlShapedRe
 * (internal/utils/channel.go) is the same pattern.
 */
const URL_SHAPED = /^[a-z][a-z0-9+.-]*:\/\/|^[a-z0-9-]+(\.[a-z0-9-]+)+(\/|$)|youtube\.com|youtu\.be|twitch\.tv/;

/**
 * Whether a typed channel ID has to go through /api/resolve-channel before it
 * is a channel ID: anything URL-shaped, the host compared case-insensitively
 * ("Twitch.tv/shroud" as bios write it used to be posted as the ID), or a
 * bare @handle (a YouTube handle — both channel dialogs advertise the form,
 * and posted verbatim it named no channel the monitors could poll). The Go
 * side's utils.NeedsChannelResolve is the same rule.
 */
export function needsChannelResolve(id) {
  const v = String(id ?? "").trim();
  return v.startsWith("@") || URL_SHAPED.test(v.toLowerCase());
}

/** The resolve step's refusal, worded as the server words it. */
export const NOT_A_CHANNEL_URL = "Not a YouTube or Twitch channel URL";

/** The dashboard password's two refusals, worded as the server words them. */
export const PASSWORD_TOO_SHORT = "Password must be at least 8 characters";
export const PASSWORD_TOO_LONG = "Password too long (max 128 characters)";

/**
 * The refusal for a password outside the bounds every password surface
 * shares — at least 8 and at most 128 bytes of UTF-8, as the server counts
 * them — or "" for one within them. The Go side's config.PasswordLengthError
 * (internal/config/password.go) is the same rule: setup used to accept a
 * password the login refuses as too long.
 */
export function passwordLengthError(pw) {
  const bytes = new TextEncoder().encode(String(pw ?? "")).length;
  if (bytes < 8) return PASSWORD_TOO_SHORT;
  if (bytes > 128) return PASSWORD_TOO_LONG;
  return "";
}

/**
 * The warning a form that sets the password shows while the one typed starts
 * or ends with a space — shown, never refused. The Go side's
 * config.PasswordOuterSpaceWarning is the same text.
 */
export const PASSWORD_OUTER_SPACE_WARNING = "This password starts or ends with a space. It is kept as typed.";

/**
 * Whether a password starts or ends with whitespace. No surface trims a
 * password: what is typed is what is stored and checked. The first-run wizard
 * used to trim it while the login did not, so a stray space at either end
 * made a password nobody could log in with (config.PasswordHasOuterSpace).
 */
export function passwordHasOuterSpace(pw) {
  const s = String(pw ?? "");
  return s !== s.trim();
}

/**
 * Keep a password input's help text in step with what is typed: `base` (its
 * own hint, or "") plus PASSWORD_OUTER_SPACE_WARNING while the value starts
 * or ends with a space. Returns the update, for a caller that sets the value
 * itself (no sl-input fires then).
 */
export function bindPasswordSpaceWarning(input, base = "") {
  if (!input) return () => {};
  const update = () => {
    const text = passwordHasOuterSpace(input.value)
      ? [base, PASSWORD_OUTER_SPACE_WARNING].filter(Boolean).join(" ")
      : base;
    if (text) input.setAttribute("help-text", text);
    else input.removeAttribute("help-text");
  };
  input.addEventListener("sl-input", update);
  update();
  return update;
}

/** A short success or neutral toast stays this long. */
export const TOAST_SHORT_MS = 3000;
/** A warning stays at least this long, however short it is. */
export const TOAST_WARNING_MIN_MS = 6000;
/** Reading time allowed per character of a toast's text. */
export const TOAST_MS_PER_CHAR = 60;
/** No timed toast stays longer than this. */
export const TOAST_MAX_MS = 15000;

/**
 * How long a toast stays up, in milliseconds (owner ruling R2-D3). The one
 * place that decides it: showToast in app.js reads it for every toast, and
 * the countdown bar runs for the same time.
 *
 *  - danger: Infinity. An error stays until the operator closes it.
 *  - everything else: TOAST_MS_PER_CHAR per character, never under the
 *    variant's floor (TOAST_WARNING_MIN_MS for a warning, TOAST_SHORT_MS for
 *    the rest) and never over TOAST_MAX_MS. A short success toast is 3 s as
 *    it always was; a long one of any variant gets time to be read.
 *
 * @param {string} message
 * @param {string} [variant]
 * @returns {number}
 */
export function toastDuration(message, variant = "primary") {
  if (variant === "danger") return Infinity;
  const floor = variant === "warning" ? TOAST_WARNING_MIN_MS : TOAST_SHORT_MS;
  const reading = String(message ?? "").length * TOAST_MS_PER_CHAR;
  return Math.min(TOAST_MAX_MS, Math.max(floor, reading));
}
