// node:buffer. jsdom copies pieces of a style sheet through a Buffer, because V8
// would keep the whole sheet alive for each. This engine copies them anyway, so
// here the string itself will do.
class Buffer extends Uint8Array {
  static allocUnsafeSlow() {
    let s = "";
    return {
      write(v) {
        s = v;
      },
      toString() {
        return s;
      },
    };
  }
  static from(x, e) {
    if (e === "utf16le") return { toString: () => x };
    if (typeof x === "string") x = new TextEncoder().encode(x);
    const b = new Buffer(x.length);
    b.set(x);
    return b;
  }
  static isBuffer(x) {
    return x instanceof Buffer;
  }
  toString() {
    return new TextDecoder().decode(this);
  }
}
module.exports = { Buffer };
