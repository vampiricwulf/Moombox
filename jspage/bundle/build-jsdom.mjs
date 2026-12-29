// Bundles jsdom into the script of the page that BotGuard runs in. It defines
// globalThis.__JSDOM and globalThis.__VC, jsdom's VirtualConsole.
//
// The engine that runs it has the language and nothing else: no module of Node,
// no URL, no timer. jsdom's own files stay as npm installs them. The files in
// stubs/ stand in for Node and the network, those in cuts/ for parts of jsdom's
// packages that the page never reaches.
import { existsSync } from "node:fs";
import { isBuiltin } from "node:module";
import path from "node:path";
import { parseScript } from "meriyah";
import { bundle } from "./bundle.mjs";
import { cuts } from "./cuts.mjs";
import { requireNoGaps } from "./gaps.mjs";
import { parts, splice } from "./syntax.mjs";

const here = import.meta.dirname;

const stub = (name) => path.join(here, "stubs", `${name}.js`);

// Stubs that are not called like what they stand in for.
const otherNames = { "util/types": "util", "@napi-rs/canvas": "canvas" };

/** Our file for something that a package asks for, if we have one. */
function standIn(name) {
  if (Object.hasOwn(cuts, name)) return path.join(here, "cuts", cuts[name]);
  if (!isBuiltin(name) && name !== "undici" && name !== "@napi-rs/canvas") return undefined;
  const module = name.replace(/^node:/, "");
  const file = stub(otherNames[module] ?? module);
  return existsSync(file) ? file : undefined;
}

/** Puts our files in the place of modules. asked gets to know which file asks for which. */
const replace = (asked) => ({
  name: "replace",
  setup(build) {
    build.onResolve({ filter: /.*/ }, ({ path: name, importer }) => {
      const ours = standIn(name);
      if (ours) {
        if (!asked.has(importer)) asked.set(importer, new Map());
        asked.get(importer).set(name, ours);
        return { path: ours };
      }
      if (!isBuiltin(name)) return undefined; // esbuild finds it
      return { errors: [{ text: `${name} is a module of Node and has no stub in bundle/stubs: see README.md` }] };
    });
  },
});

// What the page's script asks for and nobody provides, with the reason why that
// does no harm. A test fails when one of these is no longer needed.
export const exceptions = [
  // jsdom's requestInterceptor, which is for programs that use jsdom
  "Request",
  "Response",
  "node:stream Readable.fromWeb",
  // a request for a data: address, which fails like every other request
  "node:stream Readable.from",
  // two classes of @exodus/bytes that jsdom does not offer
  "TransformStream",
];

/** Where functions of a script say "use strict". */
function directives(script) {
  const found = [];
  (function visit(node) {
    if (node.directive === "use strict") found.push(node);
    parts(node).forEach(visit);
  })(parseScript(script, { directives: true, ranges: true }));
  return found;
}

/**
 * Refuses a script unless it says "use strict" exactly once. The engine copies
 * the rest of the script for each function that does.
 */
export function requireOneDirective(script) {
  const { length } = directives(script);
  if (length !== 1) throw new Error(`the script says "use strict" ${length} times, not once`);
}

/**
 * Makes code one strict function, so that jsdom's modules need not say it each.
 * The few that did not are strict now, too.
 */
function wrap(code) {
  const body = splice(code, directives(code)).trimEnd();
  // An opening parenthesis in place of the ! would make the engine read ahead to
  // the closing one, in case an arrow function begins here.
  return `!function(){"use strict";${body}}();\n`;
}

/** Returns the script, and the files that are in it, relative to jspage/. */
export async function bundleJsdom(entry = path.join(here, "page.mjs"), excepted = exceptions) {
  const asked = new Map();
  const { text, files } = await bundle(entry, {
    plugins: [replace(asked)],
    inject: [stub("_globals"), stub("_url")],
    define: {
      "global": "globalThis",
      "require.resolve": "$resolve",
      "Error.captureStackTrace": "$captureStackTrace",
    },
    mainFields: ["main"],
    format: "esm",
    target: "es2023",
    charset: "utf8",
    // A script on the page can read the names of its classes. esbuild would keep
    // them with static blocks, which take the engine four times as long to compile.
    keepNames: true,
    supported: { "class-static-blocks": false },
  });
  const script = wrap(text);
  requireOneDirective(script);
  await requireNoGaps(script, "page", { asked, exceptions: excepted });
  return { script, files };
}
