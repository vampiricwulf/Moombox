// Two lines of the job details the operator could not see before: a live
// YouTube capture that recorded from the live edge, and why (owner decision
// PR-R2), and a Finished live Twitch job's archive-VOD gap-fill — pending,
// filled or kept (owner decision PR-R5). The TUI's twins are liveEdgeLine and
// gapFillLine (internal/tui/job_details.go).
//
// Same jsdom probe as app.test.mjs for the DOM suites; the pure lines run
// everywhere.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

import { liveEdgeText, gapFillText } from "../public/modules/utils.js";

let jsdomMissing = null;
try {
  await import("jsdom");
} catch (e) {
  if (e.code !== "ERR_MODULE_NOT_FOUND") throw e;
  jsdomMissing = `jsdom not installed — run \`npm ci\` in web/tests (${e.code})`;
}
const harness = jsdomMissing ? null : await import("./helpers/app-dom.mjs");
const inputs = jsdomMissing ? null : await import("./fixtures/app-render-inputs.mjs");
const skip = jsdomMissing || false;

after(() => harness?.teardownAll());

// The line is one sentence in two languages: the Go half of this fixture is
// internal/tui TestGapFillLineParity.
const GAP_FILL_PARITY = JSON.parse(readFileSync(new URL("./fixtures/gap-fill-line-parity.json", import.meta.url), "utf8"));

// Mutants: the fetching state left out (a running capture shows no line); the
// total or the done count swapped; "span" plural for one; a fetching state with
// nothing wanted drawn.
test("gapFillText matches Go over the fixture", () => {
  assert.ok(GAP_FILL_PARITY.cases.length >= 10);
  for (const c of GAP_FILL_PARITY.cases) {
    assert.equal(gapFillText({ gapFill: c.gapFill }), c.want, c.name);
  }
});

const REASON = "the stream had been live longer than YouTube keeps its segments (~120 h)";

// Mutants: the join left out ("…segments (~120 h)" alone with a known
// join); a join of 0 still drawn (a Resume that recorded from the start
// again claims a late start).
test("liveEdgeText names the reason and the join point", () => {
  assert.equal(liveEdgeText({}), "");
  assert.equal(liveEdgeText({ liveEdgeReason: REASON }), `Recorded from the live edge: ${REASON}`);
  assert.equal(liveEdgeText({ liveEdgeReason: REASON, joinOffsetSeconds: 5025 }),
    `Recorded from the live edge: ${REASON}, joined 1:23:45 in`);
  assert.equal(liveEdgeText({ liveEdgeReason: REASON, joinOffsetSeconds: 0 }), "");
});

// Mutants: the pending state without its spans or deadline; the kept state
// without its reason; a state the API never sends drawn as something.
test("gapFillText words each gap-fill state", () => {
  assert.equal(gapFillText({}), "");
  const pending = gapFillText({ gapFill: { state: "pending", spans: 2, until: "2026-11-07T10:00:00Z" } });
  assert.match(pending, /^Gap-fill pending: 2 spans, until .+$/);
  assert.equal(gapFillText({ gapFill: { state: "pending", spans: 1, reason: "the VOD is not published yet" } }),
    "Gap-fill pending: 1 span (the VOD is not published yet)");
  assert.equal(gapFillText({ gapFill: { state: "filled", spans: 3 } }), "Gap-fill: filled 3 spans");
  assert.equal(gapFillText({ gapFill: { state: "kept", reason: "the archive VOD was deleted" } }),
    "Gap-fill: kept as recorded: the archive VOD was deleted");
  assert.equal(gapFillText({ gapFill: { state: "other" } }), "");
});

const live = (over = {}) => ({ ...inputs.JOBS.Finished, id: "job-1", incompleteTail: false, ...over });
const field = (h, name) => h.el("job-details-content").querySelector(`[data-field="${name}"]`)?.textContent ?? null;

// The details dialog draws the late-start line, and a job_update that sets
// or clears the reason while it is open adds or removes it.
//
// Mutants: the row left out of renderJobDetails; updateJobDetails not
// syncing it (the row never appears, or outlives its reason).
test("the details dialog shows a live-edge start and follows it", { skip }, async () => {
  const h = await harness.makeApp();
  h.app.details.renderJobDetails(live({ liveEdgeReason: REASON, joinOffsetSeconds: 90 }));
  assert.equal(field(h, "live-edge"), `Recorded from the live edge: ${REASON}, joined 1:30 in`);

  h.app.details.renderJobDetails(live());
  assert.equal(field(h, "live-edge"), null);
  h.app.details.updateJobDetails(live({ liveEdgeReason: REASON }));
  assert.equal(field(h, "live-edge"), `Recorded from the live edge: ${REASON}`);
  h.app.details.updateJobDetails(live());
  assert.equal(field(h, "live-edge"), null);
});

// The gap-fill arrives only on the enriched GET /api/jobs/{id}: the dialog
// draws it once that answers, and keeps it across the raw rows a WS update
// brings.
//
// Mutants: _fetchStagingFields not reading gapFill (no row); the row not
// synced when the fetch lands; _preserveStagingFields dropping it.
test("the details dialog shows the gap-fill the enriched job carries", { skip }, async () => {
  const job = live({ id: "tw-1", platform: "twitch" });
  const h = await harness.makeApp({
    routes: { "GET /api/jobs/:id": () => ({ ...job, gapFill: { state: "kept", spans: 0, reason: "no archive VOD" } }) },
  });
  h.app.jobs = [job];
  h.app.selectedJobId = "tw-1";
  h.el("details-dialog").open = true;
  h.app.details.renderJobDetails(job);
  await h.app.details._fetchStagingFields("tw-1");
  assert.equal(field(h, "gap-fill"), "Gap-fill: kept as recorded: no archive VOD");

  // A WS row is raw: no gapFill key at all.
  const { gapFill: _computed, ...raw } = h.app.jobs[0];
  assert.ok(_computed, "premise lost: the fetch did not store the gap-fill on the row");
  h.app.details._preserveStagingFields(h.app.jobs, [raw]);
  assert.deepEqual(raw.gapFill, { state: "kept", spans: 0, reason: "no archive VOD" });
});

// A pending gap-fill moves on while the dialog is open: a job_update for the
// open job asks the enriched job again, and the row shows what it answers.
//
// Mutant: updateJobDetails not re-fetching (the row stays pending).
test("the details dialog follows a pending gap-fill to its end", { skip }, async () => {
  const job = live({ id: "tw-2", platform: "twitch" });
  let state = { state: "pending", spans: 2 };
  const h = await harness.makeApp({ routes: { "GET /api/jobs/:id": () => ({ ...job, gapFill: state }) } });
  h.app.jobs = [job];
  h.app.selectedJobId = "tw-2";
  h.el("details-dialog").open = true;
  h.app.details.renderJobDetails(job);
  await h.app.details._fetchStagingFields("tw-2");
  assert.equal(field(h, "gap-fill"), "Gap-fill pending: 2 spans");

  state = { state: "filled", spans: 2 };
  const { gapFill: _pending, ...raw } = h.app.jobs[0];
  h.app.details._preserveStagingFields(h.app.jobs, [raw]);
  h.app.jobs = [raw];
  // The open's ask is under the ten-second limit: a frame inside it asks
  // nothing, one after it does.
  h.app.details.updateJobDetails(raw);
  await h.flush();
  assert.equal(field(h, "gap-fill"), "Gap-fill pending: 2 spans");
  const realNow = Date.now;
  Date.now = () => realNow() + 11_000;
  try {
    h.app.details.updateJobDetails(raw);
    await h.flush();
  } finally {
    Date.now = realNow;
  }
  assert.equal(field(h, "gap-fill"), gapFillText({ gapFill: state }));
});

// A pending plan's refresh is under the same limit as a fetching one.
//
// Mutant: the pending branch asking on every update again.
test("the details dialog asks a pending gap-fill at most every ten seconds", { skip }, async () => {
  const job = live({ id: "tw-4", platform: "twitch" });
  let asks = 0;
  const h = await harness.makeApp({ routes: { "GET /api/jobs/:id": () => { asks++; return { ...job, gapFill: { state: "pending", spans: 1 } }; } } });
  h.app.jobs = [job];
  h.app.selectedJobId = "tw-4";
  h.el("details-dialog").open = true;
  h.app.details.renderJobDetails(job);
  await h.app.details._fetchStagingFields("tw-4");
  for (let i = 0; i < 50; i++) {
    const { gapFill: _g, ...raw } = h.app.jobs[0];
    h.app.details._preserveStagingFields(h.app.jobs, [raw]);
    h.app.jobs = [raw];
    h.app.details.updateJobDetails(raw);
  }
  await h.flush();
  assert.equal(asks, 1);
});

// A capture's list of wanted stretches appears minutes in: a Downloading
// job whose first answer carried no gap-fill is asked again, under the limit.
//
// Mutants: a null gap-fill never re-asked; asked on every frame.
test("the details dialog finds a gap-fill that appears while recording", { skip }, async () => {
  const job = { ...inputs.JOBS.Downloading, id: "tw-5", platform: "twitch" };
  let asks = 0;
  let answer = null;
  const h = await harness.makeApp({ routes: { "GET /api/jobs/:id": () => { asks++; return { ...job, gapFill: answer }; } } });
  const realNow = Date.now;
  let clock = 2_000_000;
  Date.now = () => clock;
  try {
    h.app.jobs = [job];
    h.app.selectedJobId = "tw-5";
    h.el("details-dialog").open = true;
    h.app.details.renderJobDetails(job);
    await h.app.details._fetchStagingFields("tw-5");
    assert.equal(field(h, "gap-fill"), null);
    const frame = () => {
      const { gapFill: _g, ...raw } = h.app.jobs[0];
      h.app.details._preserveStagingFields(h.app.jobs, [raw]);
      h.app.jobs = [raw];
      h.app.details.updateJobDetails(raw);
    };
    for (let i = 0; i < 50; i++) { clock += 100; frame(); }
    await h.flush();
    assert.equal(asks, 1, "frames inside ten seconds asked again");
    answer = { state: "fetching", spans: 1, done: 0 };
    clock += 6_000;
    frame();
    await h.flush();
    assert.equal(asks, 2);
    assert.equal(field(h, "gap-fill"), "Gap-fill: 0 of 1 span fetched");
  } finally {
    Date.now = realNow;
  }
});

// The latency row (owner ruling RV-19): latencyText's value under
// "Latency:", drawn at open and gained or dropped by a live update.
//
// Mutants: the row left out of renderJobDetails; updateJobDetails not
// syncing it.
test("the details dialog shows the latency mode and its suggested chat offset", { skip }, async () => {
  const h = await harness.makeApp();
  h.app.details.renderJobDetails(live({ latencyMode: "normal" }));
  assert.equal(field(h, "latency"), "Normal latency, suggested chat offset 15 s");

  h.app.details.renderJobDetails(live());
  assert.equal(field(h, "latency"), null);
  h.app.details.updateJobDetails(live({ latencyMode: "low", mediaStartTime: "2026-11-27T22:56:50Z" }));
  assert.equal(field(h, "latency"), "Low latency, suggested chat offset 7 s");
  h.app.details.updateJobDetails(live({ latencyMode: "unstated" }));
  assert.equal(field(h, "latency"), "Not stated by YouTube");
});

// While the capture records, the enriched job's fetching state moves with
// every stretch fetched, but only GET /api/jobs/{id} reads it off the disk and
// progress updates arrive many times a second: the dialog asks again at most
// once per ten seconds for the same job and status, and at once for a new
// status.
//
// Mutants: no re-ask while fetching (the count never moves); a re-ask on every
// update (a disk read per progress frame); the limit keyed on the job alone
// (a status change waits out the ten seconds); the open's own fetch not
// counted (a second ask at once).
test("the details dialog re-asks a fetching gap-fill at most every ten seconds", { skip }, async () => {
  const job = { ...inputs.JOBS.Downloading, id: "tw-3", platform: "twitch" };
  let asks = 0;
  let state = { state: "fetching", spans: 2, done: 0 };
  const h = await harness.makeApp({ routes: { "GET /api/jobs/:id": () => { asks++; return { ...job, gapFill: state }; } } });
  const realNow = Date.now;
  let clock = 1_000_000;
  Date.now = () => clock;
  try {
    h.app.jobs = [job];
    h.app.selectedJobId = "tw-3";
    h.el("details-dialog").open = true;
    h.app.details.renderJobDetails(job);
    await h.app.details._fetchStagingFields("tw-3");
    assert.equal(asks, 1);
    assert.equal(field(h, "gap-fill"), "Gap-fill: 0 of 2 spans fetched");

    const progress = () => {
      const { gapFill: _kept, ...raw } = h.app.jobs[0];
      h.app.details._preserveStagingFields(h.app.jobs, [raw]);
      h.app.jobs = [raw];
      h.app.details.updateJobDetails(raw);
    };
    for (let i = 0; i < 50; i++) { clock += 100; progress(); }
    await h.flush();
    assert.equal(asks, 1, "five seconds of progress frames asked again");

    state = { state: "fetching", spans: 2, done: 1 };
    clock += 6_000;
    progress();
    await h.flush();
    assert.equal(asks, 2);
    assert.equal(field(h, "gap-fill"), "Gap-fill: 1 of 2 spans fetched");
    for (let i = 0; i < 50; i++) { clock += 100; progress(); }
    await h.flush();
    assert.equal(asks, 2, "a second ask inside ten seconds of the last");

    // A new status asks at once, outside the limit.
    state = { state: "filled", spans: 2 };
    const { gapFill: _f, ...raw } = h.app.jobs[0];
    h.app.details._preserveStagingFields(h.app.jobs, [raw]);
    raw.status = "Finished";
    raw.watched = false;
    h.app.jobs = [raw];
    h.app.details.updateJobDetails(raw);
    await h.flush();
    assert.equal(asks, 3);
    assert.equal(field(h, "gap-fill"), "Gap-fill: filled 2 spans");
  } finally {
    Date.now = realNow;
  }
});
