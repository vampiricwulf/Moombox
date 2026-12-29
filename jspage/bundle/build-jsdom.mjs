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
import * as esbuild from "esbuild";
import { parseScript } from "meriyah";
import { cuts } from "./cuts.mjs";

const here = import.meta.dirname;

const page = `
  import { JSDOM, VirtualConsole } from "jsdom";
  globalThis.__JSDOM = JSDOM;
  globalThis.__VC = VirtualConsole;
`;

const stub = (name) => path.join(here, "stubs", `${name}.js`);

const replace = {
  name: "replace",
  setup(build) {
    build.onResolve({ filter: /.*/ }, ({ path: name }) => {
      if (Object.hasOwn(cuts, name)) return { path: path.join(here, "cuts", cuts[name]) };
      if (name === "undici") return { path: stub("undici") };
      if (name === "@napi-rs/canvas") return { path: stub("canvas") };
      if (!isBuiltin(name)) return undefined; // esbuild finds it
      const module = name.replace(/^node:/, "").split("/")[0];
      if (existsSync(stub(module))) return { path: stub(module) };
      return { errors: [{ text: `${name} is a module of Node and has no stub in bundle/stubs: see README.md` }] };
    });
  },
};

/** Where functions of a script say "use strict". */
function directives(script) {
  const found = [];
  (function visit(node) {
    if (node.directive === "use strict") found.push(node);
    for (const child of Object.values(node)) if (child !== null && typeof child === "object") visit(child);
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
  let body = "";
  let at = 0;
  for (const { start, end } of directives(code)) {
    body += code.slice(at, start);
    at = end;
  }
  // An opening parenthesis in place of the ! would make the engine read ahead to
  // the closing one, in case an arrow function begins here.
  return `!function(){"use strict";${body}${code.slice(at).trimEnd()}}();\n`;
}

/** The files that a bundle consists of, relative to jspage/. */
export function filesIn(metafile) {
  const [{ inputs }] = Object.values(metafile.outputs);
  return Object.keys(inputs).filter((file) => inputs[file].bytesInOutput > 0);
}

export async function bundleJsdom(entry = page) {
  const { outputFiles, metafile } = await esbuild.build({
    stdin: { contents: entry, resolveDir: here, sourcefile: "page.mjs" },
    absWorkingDir: path.dirname(here),
    plugins: [replace],
    inject: [stub("_globals"), stub("_url")],
    define: {
      "global": "globalThis",
      "require.resolve": "$resolve",
      "Error.captureStackTrace": "$captureStackTrace",
    },
    bundle: true,
    platform: "neutral",
    mainFields: ["main"],
    format: "esm",
    target: "es2023",
    charset: "utf8",
    minify: true,
    legalComments: "none",
    // A script on the page can read the names of its classes. esbuild would keep
    // them with static blocks, which take the engine four times as long to compile.
    keepNames: true,
    supported: { "class-static-blocks": false },
    metafile: true,
    write: false,
    logLevel: "silent", // what goes wrong is thrown
  });
  const script = wrap(outputFiles[0].text);
  requireOneDirective(script);
  return { script, files: filesIn(metafile) };
}
