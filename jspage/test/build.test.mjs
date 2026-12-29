// What the build promises about the two scripts, before they are compiled.
//
//   npm ci --ignore-scripts && npm test
//
// It needs Go too, which knows what the engine defines.
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { test } from "node:test";
import vm from "node:vm";
import { parseScript } from "meriyah";
import { bundleEjs } from "../bundle/build-ejs.mjs";
import { bundleJsdom, exceptions, requireOneDirective } from "../bundle/build-jsdom.mjs";
import { requireInstalled } from "../bundle/installed.mjs";

const project = path.join(import.meta.dirname, "..");

let finished;
const page = () => (finished ??= bundleJsdom());

/** A folder with these files, gone when the test ends. */
function folderWith(t, files) {
  const folder = mkdtempSync(path.join(tmpdir(), "jspage-"));
  t.after(() => rmSync(folder, { recursive: true }));
  for (const [name, text] of Object.entries(files)) {
    mkdirSync(path.dirname(path.join(folder, name)), { recursive: true });
    writeFileSync(path.join(folder, name), text);
  }
  return folder;
}

/** A file to bundle. */
const file = (t, text) => path.join(folderWith(t, { "entry.js": text }), "entry.js");

test('the finished page says "use strict" once, at its top', async () => {
  const { script } = await page();
  assert.ok(script.startsWith('!function(){"use strict";'), script.slice(0, 80));
  let count = 0;
  (function visit(node) {
    if (node.type === "ExpressionStatement" && node.expression.value === "use strict") count++;
    for (const child of Object.values(node)) if (child !== null && typeof child === "object") visit(child);
  })(parseScript(script));
  assert.equal(count, 1);
});

test('a script that says "use strict" twice, or not at all, is refused', () => {
  requireOneDirective('!function(){"use strict";var a="use strict"}();');
  for (const script of [
    '!function(){"use strict";(function(){"use strict"})()}();',
    "!function(){\"use strict\";(()=>{'use strict'})()}();",
    "!function(){}();",
  ]) assert.throws(() => requireOneDirective(script), /use strict/, script);
});

test('with a "use strict" goes nothing else', async (t) => {
  // meriyah lists the body of this loop before its head.
  const { script } = await bundleJsdom(file(t, `
    for (const key in (function () { "use strict"; return { a: 1 }; })()) {
      globalThis.found = (function () { "use strict"; return key; })();
    }
  `));
  const context = vm.createContext({ __host: { TextEncoder, TextDecoder } });
  vm.runInContext(script, context);
  assert.equal(context.found, "a");
});

test("a module of Node without a stub stops the build, which names it", async (t) => {
  await assert.rejects(bundleJsdom(file(t, 'import "node:dns";')), /node:dns/);
  // esbuild itself lets a require pass that it cannot follow, if it is in a try.
  await assert.rejects(bundleJsdom(file(t, 'try { require("dns/promises"); } catch {}')), /dns\/promises/);
  // There are stubs for node:stream and node:fs, which are other modules.
  await assert.rejects(bundleJsdom(file(t, 'import "node:stream/web";')), /node:stream\/web/);
  await assert.rejects(bundleJsdom(file(t, 'import "node:fs/promises";')), /node:fs\/promises/);
});

test("what esbuild warns about stops the build", async (t) => {
  const code = "globalThis.f = (x) => x === NaN;";
  await assert.rejects(bundleJsdom(file(t, code)), /NaN/);
  await assert.rejects(bundleEjs(file(t, code)), /NaN/);
});

test("a global name that nobody defines stops the build, which names it", async (t) => {
  await assert.rejects(bundleJsdom(file(t, "globalThis.f = () => structuredClone({});")), /structuredClone/);
  // The engine that runs ejs has no Date.
  const dates = "globalThis.f = () => new Date();";
  await bundleJsdom(file(t, dates));
  await assert.rejects(bundleEjs(file(t, dates)), /\bDate\b/);
  // What the script defines is there, and so is what a stub provides.
  await bundleJsdom(file(t, "globalThis.wait = () => {}; globalThis.f = (Buffer) => setTimeout(() => wait(Buffer));"));
});

test("a member that a stub or a cut does not have stops the build, which names it", async (t) => {
  for (const [code, member] of [
    ['const nodeCrypto = require("node:crypto"); globalThis.f = () => nodeCrypto.webcrypto.subtle;', "node:crypto webcrypto"],
    ['const { stat } = require("node:fs").promises; globalThis.f = () => stat("x");', "node:fs promises.stat"],
    ['const { types: { isMap: is } } = require("node:util"); globalThis.f = () => is({});', "node:util types.isMap"],
    ['globalThis.f = () => require("node:os").arch();', "node:os arch"],
    ['import { Readable as R } from "node:stream"; globalThis.f = () => R.toWeb();', "node:stream Readable.toWeb"],
    ['import * as url from "node:url"; globalThis.f = () => url.format("x");', "node:url format"],
    ['const path = helper(require("node:path"), 1); globalThis.f = () => path.default.sep; function helper(x) { return { default: x }; }', "node:path sep"],
    ['const { getPublicSuffix } = require("tldts"); globalThis.f = () => getPublicSuffix("x");', "tldts getPublicSuffix"],
  ]) {
    await assert.rejects(bundleJsdom(file(t, code)), ({ message }) => message.includes(member) && message.includes("entry.js"), code);
  }
  // Another variable of the same name is not the module.
  await bundleJsdom(file(t, 'const os = require("node:os"); globalThis.f = () => os.cpus(); globalThis.g = (os) => os.arch();'));
});

test("what a typeof asks about may be missing", async (t) => {
  for (const code of [
    'globalThis.f = () => (typeof Buffer === "undefined" ? 0 : Buffer.from(""));',
    'const c = require("node:crypto"); globalThis.f = () => typeof c.hash === "function" && c.hash("x");',
    'const c = require("node:crypto"); globalThis.f = (g) => { if (typeof c.hash !== "function") return; g(); c.hash("x"); };',
  ]) await bundleJsdom(file(t, code));
  const elsewhere = 'globalThis.f = () => typeof Buffer === "undefined"; globalThis.g = () => Buffer.from("");';
  await assert.rejects(bundleJsdom(file(t, elsewhere)), /Buffer/);
});

test("today's scripts lack the exceptions and nothing else", async () => {
  await bundleEjs();
  await assert.rejects(bundleJsdom(undefined, []), ({ message }) => {
    const gaps = message.split("\n").slice(1).map((line) => line.trim().replace(/, in .*/, ""));
    assert.deepEqual([...new Set(gaps)].sort(), exceptions.toSorted());
    return true;
  });
});

// A stub or cut that nothing asks for any more is to be deleted.
test("the page uses every stub and every cut", async () => {
  const { files } = await page();
  for (const folder of ["bundle/stubs", "bundle/cuts"]) {
    for (const entry of readdirSync(path.join(project, folder), { recursive: true, withFileTypes: true })) {
      if (!entry.isFile()) continue;
      const name = path.relative(project, path.join(entry.parentPath, entry.name)).replaceAll("\\", "/");
      assert.ok(files.includes(name), `nothing asks for ${name}`);
    }
  }
});

test("packages other than those of the lock file stop the build", (t) => {
  const jsdom = (version) => ({ "node_modules/jsdom": { version } });
  const folder = (installed, wanted = "2.0.0") => folderWith(t, {
    "package.json": JSON.stringify({ dependencies: { jsdom: wanted } }),
    "package-lock.json": JSON.stringify({ packages: {
      "": { dependencies: { jsdom: "2.0.0" } },
      ...jsdom("2.0.0"),
      "node_modules/for-another-system": { version: "1.0.0", optional: true },
    } }),
    "node_modules/.package-lock.json": JSON.stringify({ packages: installed }),
  });
  requireInstalled(project);
  requireInstalled(folder(jsdom("2.0.0")));
  assert.throws(() => requireInstalled(folder(jsdom("1.0.0"))), /jsdom.*1\.0\.0/);
  assert.throws(() => requireInstalled(folder({})), /jsdom/);
  assert.throws(() => requireInstalled(folder(jsdom("2.0.0"), "3.0.0")), /package\.json/);
});

// SQLite moves modernc.org/libc every few weeks. That must not need this build.
test("the notices name Go modules without their versions", () => {
  const notices = readFileSync(path.join(project, "THIRD-PARTY-NOTICES.txt"), "utf8");
  assert.match(notices, /^modernc\.org\/libc$/m);
  assert.doesNotMatch(notices, /^\s*modernc\.org\/\S+ v\d/m);
});
