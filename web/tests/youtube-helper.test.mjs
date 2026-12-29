// The dashboard's warning that YouTube tokens or signatures cannot be made:
// which warning a status calls for, how the status bar words it, and that it
// comes and goes with the status on an open page.
//
// One rule, two languages: Go's ythelper.Status.Warning and utils.js
// youtubeHelperWarning, compared over fixtures/youtube-helper-parity.json (the
// Go half is in internal/ythelper). That the warning is no button is in
// a11y-controls.test.mjs, and what a late answer may draw in
// status-changed.test.mjs.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { formatAttemptTime, youtubeHelperWarning } from "../public/modules/utils.js";

let jsdomMissing = null;
try {
  await import("jsdom");
} catch (e) {
  if (e.code !== "ERR_MODULE_NOT_FOUND") throw e;
  jsdomMissing = `jsdom not installed — run \`npm ci\` in web/tests (${e.code})`;
}
const harness = jsdomMissing ? null : await import("./helpers/app-dom.mjs");
const skip = jsdomMissing || false;

after(() => harness?.teardownAll());

const PARITY = JSON.parse(readFileSync(new URL("./fixtures/youtube-helper-parity.json", import.meta.url), "utf8"));

test("youtubeHelperWarning matches Go over the fixture", () => {
  assert.ok(PARITY.cases.length >= 6);
  for (const c of PARITY.cases) {
    assert.equal(youtubeHelperWarning(c.status), c.warning, c.name);
  }
});

const WELL = { failing: false };
/** A state that fails for `reason` and is checked again `minutes` after the harness's now. */
const failing = (reason, minutes) => ({
  failing: true,
  reason,
  since: new Date(harness.NOW - 120000).toISOString(),
  nextCheck: new Date(harness.NOW + minutes * 60000).toISOString(),
});
/** A state that has failed once: it has a reason and a next check, but is no warning yet. */
const failedOnce = (reason, minutes) => ({ ...failing(reason, minutes), failing: false });
/** The clock time `minutes` after the harness's now, as the dashboard words one. */
const clock = (minutes) => formatAttemptTime(harness.NOW + minutes * 60000, harness.NOW);

/**
 * One open dashboard. show(status) has GET /api/status answer `status`, reads
 * it, and gives back what the warnings list then holds: [label, hover lines]
 * for each.
 */
async function openDashboard() {
  let answer = {};
  const h = await harness.makeApp({ routes: { "GET /api/status": () => answer } });
  const show = async (status) => {
    answer = status;
    await h.app.loadStatus();
    return [...h.el("status-warnings").children].map((el) => [el.textContent, el.title.split("\n")]);
  };
  return { h, show };
}

const SOME_SUFFER = "Some YouTube downloads, such as members-only and age-restricted videos, may fail until this clears.";
const MOST_SUFFER = "Most YouTube downloads may fail or use lower quality until this clears.";

// Mutants: the labels or sentences of two warnings swapped; one reason given
// for two that differ, or the same one twice; the later of two checks named;
// the reason or the check of a state that does not fail given as well.
test("each warning says what suffers, why, and when Moombox checks again", { skip }, async () => {
  const { show } = await openDashboard();

  assert.deepEqual(await show({ youtubeHelper: { tokens: failing("no answer", 5), signatures: failedOnce("no solver answers", 1) } }), [
    ["YouTube tokens failing", [SOME_SUFFER, "Reason: no answer", `Moombox checks again at ${clock(5)}.`]],
  ]);
  assert.deepEqual(await show({ youtubeHelper: { tokens: WELL, signatures: failing("no solver answers for player 0004de42", 5) } }), [
    ["YouTube signatures failing", [MOST_SUFFER, "Reason: no solver answers for player 0004de42", `Moombox checks again at ${clock(5)}.`]],
  ]);
  assert.deepEqual(await show({ youtubeHelper: { tokens: failing("no worker can be started", 30), signatures: failing("no worker can be started", 5) } }), [
    ["YouTube helper failing", [MOST_SUFFER, "Reason: no worker can be started", `Moombox checks again at ${clock(5)}.`]],
  ]);
  assert.deepEqual(await show({ youtubeHelper: { tokens: failing("no answer", 5), signatures: failing("no solver answers", 30) } }), [
    ["YouTube helper failing", [MOST_SUFFER, "Tokens: no answer", "Signatures: no solver answers", `Moombox checks again at ${clock(5)}.`]],
  ]);
});

// The server leaves out what it does not know, and the time of a check that
// has to wait (offline, a rate-limit hold) passes without one.
// Mutants: "Reason: undefined"; "NaN:NaN", or a time that has passed, given as
// the next check.
test("a warning without a reason or a time ahead says what it can", { skip }, async () => {
  const { show } = await openDashboard();
  const byItself = "Moombox checks again by itself.";

  assert.deepEqual(await show({ youtubeHelper: { tokens: { failing: true }, signatures: WELL } }), [
    ["YouTube tokens failing", [SOME_SUFFER, byItself]],
  ]);
  assert.deepEqual(await show({ youtubeHelper: { tokens: failing("no answer", -90), signatures: { failing: true } } }), [
    ["YouTube helper failing", [MOST_SUFFER, "Tokens: no answer", byItself]],
  ]);
});

// A check that is due waits while Moombox is offline or on a rate-limit hold,
// and no frame says so: an open page has to see for itself that the time it
// names has passed.
// Mutants: no timer, so that the time stays on the page for good; one that is
// armed for the first of two checks only.
test("a time that passes on the open page is not named any longer", { skip }, async () => {
  const { h, show } = await openDashboard();
  const lastLine = () => h.el("status-warnings").firstElementChild.title.split("\n").at(-1);
  const frozenNow = Date.now;
  let now = harness.NOW;
  const wait = (seconds) => { now += seconds * 1000; h.advance(seconds * 1000); };
  Date.now = () => now;
  try {
    await show({ youtubeHelper: { tokens: failing("no answer", 5), signatures: failing("no solver answers", 30) } });
    wait(4 * 60);
    assert.equal(lastLine(), `Moombox checks again at ${clock(5)}.`);
    wait(61);
    assert.equal(lastLine(), `Moombox checks again at ${clock(30)}.`, "the first of the two times has passed");
    wait(25 * 60);
    assert.equal(lastLine(), "Moombox checks again by itself.", "both times have passed");
  } finally {
    Date.now = frozenNow;
  }
});

// A reason is an error's text, made from what YouTube and its scripts answer.
// Mutants: the item built with innerHTML; the reason escaped on its way into
// a property, which would show the escapes.
test("a reason with markup in it stays text", { skip }, async () => {
  const { h, show } = await openDashboard();
  const reason = `"><img src=x onerror="alert(1)"> & <b>no</b> answer`;

  const [[label, hover]] = await show({ youtubeHelper: { tokens: failing(reason, 5), signatures: WELL } });

  assert.equal(label, "YouTube tokens failing");
  assert.equal(hover[1], `Reason: ${reason}`);
  assert.equal(h.document.querySelector("#status-bar img, #status-bar b"), null, "the reason became elements of the page");
});

// Mutants: an alarm that is only ever raised, or raised once; a first failure,
// or an answer without the field, read as a fault; the collapsed icon, which
// stands for the list on a phone, left behind.
test("the warning comes and goes with the status, on the same open page", { skip }, async () => {
  const { h, show } = await openDashboard();
  const labels = async (status) => (await show(status)).map(([label]) => label);
  const icon = h.el("status-warnings-icon");
  const down = { youtubeHelper: { tokens: failing("no answer", 5), signatures: WELL } };

  assert.deepEqual(await labels({ youtubeHelper: { tokens: failedOnce("no answer", 1), signatures: WELL } }), []);

  assert.deepEqual(await labels(down), ["YouTube tokens failing"]);
  assert.ok(icon.classList.contains("active"), "the collapsed icon does not stand for the warning");
  assert.equal(icon.title, "YouTube tokens failing");

  assert.deepEqual(await labels({ youtubeHelper: { tokens: WELL, signatures: WELL } }), [], "the warning outlived the failure");
  assert.ok(!icon.classList.contains("active"), "the collapsed icon outlived the warning");
  assert.equal(icon.title, "");

  assert.deepEqual(await labels(down), ["YouTube tokens failing"], "a second failure is not shown");
  assert.deepEqual(await labels({}), [], "a status without the field has no opinion");
});
