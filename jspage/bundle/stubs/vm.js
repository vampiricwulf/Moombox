// node:vm. jsdom runs a page's own <script> elements with it, and only when it is
// told to (runScripts). The page has none: the worker runs Google's script itself.
const no = () => {
  throw new Error("vm: not in this host");
};
module.exports = {
  createContext: no,
  runInContext: no,
  isContext: () => false,
  Script: class {},
  constants: { DONT_CONTEXTIFY: Symbol("d") },
};
