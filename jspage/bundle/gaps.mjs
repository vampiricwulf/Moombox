// Finds what a script needs and nobody provides. Such a thing is undefined, which
// shows only when something on the page gets that far:
//
//   - a global name that neither the engine nor the script itself defines,
//   - a member of a replaced module that our file in stubs/ or cuts/ lacks.
//
// What the code tests with typeof is no gap, because it can do without.
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";
import * as esbuild from "esbuild";
import { parse, parts, splice } from "./syntax.mjs";

const project = path.dirname(import.meta.dirname);
const require = createRequire(import.meta.url);

const mark = "$undeclared$";

/**
 * Calls use(path, tested) wherever code uses one of the names that it does not
 * declare. path is the name with the members that are taken from it, such as
 * ["util", "types", "isArrayBuffer"]. tested are the paths that a condition
 * around that place tests with typeof.
 *
 * esbuild knows what is declared where: its define replaces only the other names.
 */
async function eachUse(code, names, use) {
  const { code: marked } = await esbuild.transform(code, {
    define: Object.fromEntries(Array.from(names, (name) => [name, mark + name])),
    minifySyntax: true, // makes a condition of "if (typeof x === 'undefined') return;"
    logLevel: "silent",
  });

  function pathOf(node) {
    if (node.type === "Identifier" && node.name.startsWith(mark)) return [node.name.slice(mark.length)];
    if (node.type !== "MemberExpression") return undefined;
    const member = node.computed ? node.property.value : node.property.name;
    const object = typeof member === "string" ? pathOf(node.object) : undefined;
    return object && [...object, member];
  }
  const testedPath = (node) => (node.type === "UnaryExpression" && node.operator === "typeof" ? pathOf(node.argument) : undefined);
  const testedIn = (node) => (testedPath(node) ? [String(testedPath(node))] : parts(node).flatMap(testedIn));

  (function visit(node, tested) {
    if (testedPath(node)) return;
    if (pathOf(node)) {
      use(pathOf(node), tested);
      return;
    }
    const condition = { IfStatement: node.test, ConditionalExpression: node.test, LogicalExpression: node.left }[node.type];
    const known = condition ? [...tested, ...testedIn(condition)] : tested;
    for (const part of parts(node)) visit(part, part === condition ? tested : known);
  })(parse(marked), []);
}

let engines;
/** The global names of an engine, from the engine itself. */
function engineNames(engine) {
  engines ??= JSON.parse(execFileSync("go", ["run", "../tools/jspage-compile", "names"], { cwd: project, encoding: "utf8" }));
  return engines[engine];
}

async function missingNames(script, engine) {
  const defined = new Set(engineNames(engine));
  const names = new Set();
  (function visit(node) {
    if (node.type === "Identifier") names.add(node.name);
    if (node.type === "AssignmentExpression" && node.left.object?.name === "globalThis") defined.add(node.left.property.name);
    parts(node).forEach(visit);
  })(parse(script));

  const missing = new Set();
  await eachUse(script, names.difference(defined), ([name], tested) => {
    if (!tested.includes(name)) missing.add(name);
  });
  return missing;
}

/** What our file for a module exports. */
function exportsOf(file) {
  // crypto.js takes two functions from the host as it loads, and canvas.js throws
  // like a package that is not installed.
  globalThis.__host ??= new Proxy({}, { get: () => () => {} });
  try {
    return require(file);
  } catch {
    return undefined;
  }
}

/** What a file takes from replaced modules in vain. ours has our file for each module. */
async function missingMembers(file, ours) {
  const code = readFileSync(file, "utf8");

  // Where the file declares a name for a module or for a member of one, the
  // declaration is cut out. Then every use of the name is one of an undeclared
  // name, and meanings has what it stands for: ["node:util", "types"].
  const meanings = new Map();
  const pieces = [];

  /** ["node:fs", "promises"] for the expression require("node:fs").promises */
  function meaningOf(node) {
    if (node?.type === "MemberExpression" && !node.computed) {
      const object = meaningOf(node.object);
      return object && [...object, node.property.name];
    }
    if (node?.type !== "CallExpression") return undefined;
    const [argument] = node.arguments;
    if (node.callee.name === "require") return ours.has(argument?.value) ? [argument.value] : undefined;
    return meaningOf(argument); // compiled packages have __toESM(require("node:url"))
  }
  function declare(pattern, meaning) {
    if (pattern.type === "Identifier") meanings.set(pattern.name, meaning);
    if (pattern.type !== "ObjectPattern") return;
    for (const { key, value } of pattern.properties) if (value) declare(value, [...meaning, key.name ?? key.value]);
  }
  (function visit(node) {
    const { type, start, end } = node;
    if (type === "ImportDeclaration" && ours.has(node.source.value)) {
      for (const { local, imported } of node.specifiers) {
        meanings.set(local.name, imported ? [node.source.value, imported.name ?? imported.value] : [node.source.value]);
      }
      pieces.push({ start, end });
    } else if (type === "VariableDeclarator" && meaningOf(node.init)) {
      declare(node.id, meaningOf(node.init));
      pieces.push({ start, end, text: `$cut${start} = 0` });
    } else if (type === "CallExpression" && meaningOf(node)) {
      meanings.set(`$module${start}`, meaningOf(node));
      pieces.push({ start, end, text: `$module${start}` });
    } else {
      parts(node).forEach(visit);
    }
  })(parse(code, { ranges: true }));

  const missing = new Set();
  await eachUse(splice(code, pieces), meanings.keys(), ([name, ...members], tested) => {
    const [module, ...inner] = meanings.get(name);
    const taken = [...inner, ...members];
    if (taken.length === 0) return;
    let value = exportsOf(ours.get(module));
    const found = [];
    for (const [i, member] of taken.entries()) {
      if (member === "default" && value?.default === undefined) continue; // the module itself
      found.push(member);
      value = value?.[member];
      if (value !== undefined) continue;
      const written = [name, ...members.slice(0, Math.max(0, i + 1 - inner.length))]; // as the code has it
      if (!tested.includes(String(written))) missing.add(`${module} ${found.join(".")}`);
      return;
    }
  });
  return missing;
}

/**
 * Stops the build if a script has a gap that is not among the exceptions. engine
 * is "page" or "ejs", after the script that runs in it. asked says which modules
 * each bundled file asks for, and which of our files it gets.
 */
export async function requireNoGaps(script, engine, { asked = new Map(), exceptions = [] } = {}) {
  const gaps = [];
  for (const name of await missingNames(script, engine)) if (!exceptions.includes(name)) gaps.push(name);
  for (const [file, ours] of asked) {
    for (const member of await missingMembers(file, ours)) {
      if (!exceptions.includes(member)) gaps.push(`${member}, in ${path.relative(project, file).replaceAll("\\", "/")}`);
    }
  }
  if (gaps.length > 0) throw new Error(`nobody provides what the script needs (see README.md):\n  ${gaps.join("\n  ")}`);
}
