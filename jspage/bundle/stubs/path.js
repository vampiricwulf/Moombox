// node:path, for JSDOM.fromFile, which the page does not use.
module.exports = {
  resolve: (...a) => a.join("/"),
  join: (...a) => a.join("/"),
  extname: (p) => /\.[^./]*$/.exec(p)?.[0] ?? "",
};
