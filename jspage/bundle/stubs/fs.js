// node:fs. jsdom reads files for JSDOM.fromFile and for file: addresses, and the
// page has neither.
const no = () => {
  throw new Error("fs: not in this host");
};
module.exports = { promises: { readFile: no }, readFile: no, readFileSync: no, createReadStream: no, existsSync: () => false };
