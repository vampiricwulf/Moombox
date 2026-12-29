// How both scripts are bundled, as far as they have that in common.
import path from "node:path";
import * as esbuild from "esbuild";

/**
 * Returns the text of the bundle, and the files that are in it, relative to
 * jspage/. What esbuild only warns about is an error here: most of its warnings
 * say that something will not work when it runs.
 */
export async function bundle(entry, options) {
  const { outputFiles, metafile, warnings } = await esbuild.build({
    entryPoints: [entry],
    absWorkingDir: path.dirname(import.meta.dirname),
    bundle: true,
    platform: "neutral",
    minify: true,
    legalComments: "none",
    metafile: true,
    write: false,
    logLevel: "silent", // errors are thrown
    ...options,
  });
  if (warnings.length > 0) throw new Error((await esbuild.formatMessages(warnings, { kind: "warning" })).join(""));
  const [{ inputs }] = Object.values(metafile.outputs);
  return { text: outputFiles[0].text, files: Object.keys(inputs).filter((file) => inputs[file].bytesInOutput > 0) };
}
