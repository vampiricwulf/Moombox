// Builds the two scripts in internal/jsassets: jsdom, the page that BotGuard runs
// in, and the half of yt-dlp's ejs that prepares a player. Then it writes
// THIRD-PARTY-NOTICES.txt.
//
//   npm ci --ignore-scripts && node build.mjs
//
// It needs Go too, because tools/jspage-compile compiles the scripts with the
// engine that go.mod names. What it writes is committed, and is the same on every
// system.
import { execFileSync } from "node:child_process";
import { readdirSync, readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { bundleEjs, ejsFolder } from "./bundle/build-ejs.mjs";
import { bundleJsdom } from "./bundle/build-jsdom.mjs";
import { requireInstalled } from "./bundle/installed.mjs";

const here = import.meta.dirname;

const title = ({ name, version }) => (version ? `${name} ${version}` : name);
const byTitle = (a, b) => (title(a) < title(b) ? -1 : 1);

/** The npm packages that files come from. */
function npmPackages(files) {
  const folders = files.flatMap((file) => file.match(/^.*node_modules\/(?:@[^/]+\/)?[^/]+/) ?? []);
  return [...new Set(folders)].map((relative) => {
    const folder = path.join(here, relative);
    const { name, version } = JSON.parse(readFileSync(path.join(folder, "package.json"), "utf8"));
    return { name, version, folder };
  }).sort(byTitle);
}

/**
 * The modules of modernc.org in the engine, whatever system it is built for.
 * Without their versions: SQLite moves some of them every few weeks, and then
 * this file would have to be written again for nothing.
 */
function engineModules() {
  const modules = new Map();
  const format = "{{with .Module}}{{.Path}}\t{{.Dir}}{{end}}";
  for (const [GOOS, GOARCH] of [["windows", "amd64"], ["linux", "amd64"], ["linux", "arm64"]]) {
    const list = execFileSync("go", ["list", "-deps", "-f", format, "../internal/jsengine"], {
      cwd: here,
      encoding: "utf8",
      env: { ...process.env, GOOS, GOARCH },
    });
    for (const line of list.split("\n")) {
      const [name, folder] = line.trim().split("\t");
      if (name.startsWith("modernc.org/")) modules.set(name, { name, folder });
    }
  }
  return [...modules.values()].sort(byTitle);
}

/** What the licence files of a package say. Those of its tests and its logo do not count. */
function licence(folder) {
  const files = readdirSync(folder).filter((file) => /^licen[cs]e/i.test(file) && !/test262|logo/i.test(file)).sort();
  if (files.length === 0) throw new Error(`${folder} has no licence file`);
  const texts = files.map((file) => readFileSync(path.join(folder, file), "utf8").replaceAll("\r\n", "\n"));
  return texts.map((text) => text.replace(/^\n+/, "").trimEnd()).join("\n\n");
}

function notices(groups) {
  const rule = "-".repeat(80);
  return [
    "Third-party code in the two scripts that Moombox runs for YouTube, and in the\n" +
      "engine that runs them, as far as that comes from modernc.org. jspage/build.mjs\n" +
      "writes this file.",
    "The other Go modules of Moombox and of the engine are not in here. go.mod lists\n" +
      "them, and the version of every one.",
    ...groups.map(([what, packages]) => [`${what}:`, ...packages.map((p) => `  ${title(p)}`)].join("\n")),
    ...groups.flatMap(([, packages]) => packages).map((p) => `${rule}\n${title(p)}\n${rule}\n\n${licence(p.folder)}`),
  ].join("\n\n") + "\n";
}

requireInstalled(here);
const page = await bundleJsdom();
const pagePackages = npmPackages(page.files);
const ejs = await bundleEjs();
const ejsVersion = readFileSync(path.join(ejsFolder, "VERSION"), "utf8").trim();

execFileSync("go", ["run", "../tools/jspage-compile"], {
  cwd: here,
  input: JSON.stringify({
    page: { version: pagePackages.find((p) => p.name === "jsdom").version, script: page.script },
    ejs: { version: ejsVersion, script: ejs.script },
  }),
  stdio: ["pipe", "inherit", "inherit"],
});

writeFileSync(path.join(here, "THIRD-PARTY-NOTICES.txt"), notices([
  ["The page, internal/jsassets/page.qbc.gz", pagePackages],
  ["The solver, internal/jsassets/ejs.qbc.gz", [
    { name: "ejs", version: ejsVersion, folder: ejsFolder },
    ...npmPackages(ejs.files),
  ]],
  ["The engine, QuickJS translated to Go", engineModules()],
]));
