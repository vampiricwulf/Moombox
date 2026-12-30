// Reading and changing the code of scripts.
import { parseModule, parseScript } from "meriyah";

/** The syntax tree of a script, or of a module if it is none. */
export function parse(code, options) {
  try {
    return parseScript(code, { globalReturn: true, ...options });
  } catch {
    return parseModule(code, options);
  }
}

/** The parts of a node that are code, which the name of a property is not. */
export function parts(node) {
  if (node.type === "MetaProperty") return []; // new.target
  return Object.entries(node)
    .filter(([key, part]) => part !== null && typeof part === "object" && !(node.computed === false && (key === "key" || key === "property")))
    .map(([, part]) => part);
}

/** Replaces pieces of code, { start, end, text }. A piece without text only goes. */
export function splice(code, pieces) {
  let result = "";
  let at = 0;
  // The parser does not list everything in the order of the text.
  for (const { start, end, text = "" } of pieces.toSorted((a, b) => a.start - b.start)) {
    result += code.slice(at, start) + text;
    at = end;
  }
  return result + code.slice(at);
}
