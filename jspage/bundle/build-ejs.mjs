// Bundles the half of yt-dlp's ejs that prepares a player. The script defines
// globalThis.ejsPrepare: see ejs.js.
import path from "node:path";
import { bundle } from "./bundle.mjs";
import { requireNoGaps } from "./gaps.mjs";

const here = import.meta.dirname;

// internal/jsassets names this folder as well, to notice when ejs has changed.
export const ejsFolder = path.join(here, "..", "..", "bgutil-sidecar", "vendor", "ejs");

/** Returns the script, and the files that are in it, relative to jspage/. */
export async function bundleEjs(entry = path.join(here, "ejs.js")) {
  const { text, files } = await bundle(entry, {
    // An alias is looked up from jspage/. Without one, ejs would get its two
    // packages from whichever node_modules is nearest to its own folder.
    alias: { ejs: ejsFolder, meriyah: "meriyah", astring: "astring" },
    format: "iife",
    target: "node20",
  });
  await requireNoGaps(text, "ejs");
  return { script: text, files };
}
