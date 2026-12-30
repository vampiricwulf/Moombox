import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { isDeepStrictEqual } from "node:util";

/**
 * Stops the build unless the packages in node_modules are those that
 * package.json and package-lock.json name. The scripts would be made from old
 * packages, and the record in internal/jsassets would say from the new ones.
 */
export function requireInstalled(folder) {
  const read = (file) => JSON.parse(readFileSync(path.join(folder, file), "utf8"));
  const { "": root, ...wanted } = read("package-lock.json").packages;
  const { dependencies, devDependencies } = read("package.json");
  if (!isDeepStrictEqual([root.dependencies, root.devDependencies], [dependencies, devDependencies])) {
    throw new Error("package.json and package-lock.json name different packages: run npm install --ignore-scripts");
  }

  // npm notes here what it has installed.
  const note = "node_modules/.package-lock.json";
  const installed = existsSync(path.join(folder, note)) ? read(note).packages : {};
  const wrong = [];
  for (const [name, { version, optional }] of Object.entries(wanted)) {
    const found = installed[name]?.version;
    if (found === version || (optional && !found)) continue; // optional: for another system
    wrong.push(`${name} is ${found ?? "missing"}, package-lock.json wants ${version}`);
  }
  if (wrong.length > 0) throw new Error(`run npm ci --ignore-scripts first:\n  ${wrong.join("\n  ")}`);
}
