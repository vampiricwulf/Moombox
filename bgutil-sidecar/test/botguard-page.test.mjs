// What BotGuard's snapshot reads of the process it runs in, beyond the JSDOM
// page itself.
//
// Run with:  cd bgutil-sidecar && npm test
//
// A token can mint normally and still be refused: BotGuard reports on the
// realm it ran in, and googlevideo answers 403 for a token minted in one
// YouTube does not take for a browser. Two things Node brings along did that
// (measured on live media, 2026-12-28): a navigator of its own, and the host's
// time zone where that is at UTC's offset, as in a container with no TZ.
// Whether a token is honoured cannot be tested offline; what BotGuard is shown
// can.
//
// The zone is set to UTC here, before server.js is loaded, so the test does
// not depend on the machine: most have a zone that hides the fault. Importing
// server.js runs its JSDOM bootstrap and starts its stdin loop: the resumed
// stdin keeps the process alive, and npm test's --test-force-exit ends it
// (see minter-keying.test.mjs).

import { test, afterEach } from "node:test";
import assert from "node:assert/strict";

// Noon UTC on a winter and a summer day: a zone such as Europe/London is at
// zero offset in one of them only.
const WINTER = Date.UTC(2026, 0, 15, 12);
const SUMMER = Date.UTC(2026, 6, 15, 12);

process.env.TZ = "UTC";
const hostOffsets = [WINTER, SUMMER].map((t) => new Date(t).getTimezoneOffset());

process.stdin.resume();
const { installDomGlobals } = await import("../src/server.js");

afterEach(() => {
    installDomGlobals();
});

function assertJsdomNavigator() {
    assert.equal(globalThis.navigator, globalThis.window.navigator, "globalThis.navigator must be the JSDOM page's own");
}

// Mutant: navigator defined only where globalThis has none, which is nowhere
// since Node 21 (BotGuard reads Node's own).
test("BotGuard is shown the JSDOM page's navigator, not Node's", () => {
    assertJsdomNavigator();
});

// Mutant: navigator installed once at bootstrap and left out of
// installDomGlobals, which generateMinter runs before every
// BotGuardClient.create.
test("installDomGlobals puts the JSDOM navigator back", () => {
    Object.defineProperty(globalThis, "navigator", { value: { userAgent: "Node.js/24" }, configurable: true, writable: true });
    installDomGlobals();
    assertJsdomNavigator();
});

// Mutants: the zone left as the host has it; the zone set only where the host
// names none (an operator's TZ=UTC or TZ=Europe/London would stay); a zone
// that is at zero offset for part of the year.
test("BotGuard is shown a time zone that is never at UTC's offset, on a host in UTC", () => {
    assert.deepEqual(hostOffsets, [0, 0], "the test must start from a host in UTC");
    assert.notEqual(new Date(WINTER).getTimezoneOffset(), 0, "zero offset in winter");
    assert.notEqual(new Date(SUMMER).getTimezoneOffset(), 0, "zero offset in summer");
    assert.notEqual(Intl.DateTimeFormat().resolvedOptions().timeZone, "UTC", "Intl must agree with Date");
});
