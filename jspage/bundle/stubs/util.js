// node:util and node:util/types. jsdom asks whether a value is a buffer or an
// error, whatever window made it, and prints values into its error messages.
const inspect = (x) => {
  try {
    return String((x && x.stack) || x);
  } catch (e) {
    return "?";
  }
};
const tag = (x) => Object.prototype.toString.call(x).slice(8, -1);
const types = {
  isArrayBuffer: (x) => {
    try {
      Object.getOwnPropertyDescriptor(ArrayBuffer.prototype, "byteLength").get.call(x);
      return true;
    } catch (e) {
      return false;
    }
  },
  isUint8Array: (x) => tag(x) === "Uint8Array",
  isProxy: () => false,
  isNativeError: (x) => x instanceof Error || tag(x) === "Error",
};
module.exports = {
  inspect: Object.assign(inspect, { custom: Symbol.for("nodejs.util.inspect.custom") }),
  types,
  ...types,
  deprecate: (f) => f,
  inherits() {},
  promisify: (f) => f,
};
