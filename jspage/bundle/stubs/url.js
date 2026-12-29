// node:url, for file: addresses only. The page's URL is whatwg-url's.
module.exports = {
  pathToFileURL: (p) => ({ href: "file:///" + p }),
  fileURLToPath: (u) => String(u),
};
