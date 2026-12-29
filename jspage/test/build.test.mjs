// What the build promises about the page's script, before it is compiled.
//
//   npm ci --ignore-scripts && npm test
import assert from "node:assert/strict";
import { readdirSync } from "node:fs";
import path from "node:path";
import { test } from "node:test";
import { parseScript } from "meriyah";
import { bundleJsdom, requireOneDirective } from "../bundle/build-jsdom.mjs";

const bundle = path.join(import.meta.dirname, "..", "bundle");

test('the finished page says "use strict" once, at its top', async () => {
  const { script } = await bundleJsdom();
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

test("a module of Node without a stub stops the build, which names it", async () => {
  await assert.rejects(bundleJsdom('import "node:dns";'), /node:dns/);
  // esbuild itself lets a require pass that it cannot follow, if it is in a try.
  await assert.rejects(bundleJsdom('try { require("dns/promises"); } catch {}'), /dns\/promises/);
});

// A stub or cut that nothing asks for any more is to be deleted.
test("the page uses every stub and every cut", async () => {
  const { files } = await bundleJsdom();
  for (const folder of ["stubs", "cuts"]) {
    for (const file of readdirSync(path.join(bundle, folder))) {
      assert.ok(files.includes(`bundle/${folder}/${file}`), `nothing asks for ${folder}/${file}`);
    }
  }
});
