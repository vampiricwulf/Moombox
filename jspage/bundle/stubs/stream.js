// node:stream. jsdom's HTML parser is a Writable, and this one hands every chunk
// on at once. The others would carry what comes from the network or from a file,
// and only have to exist.
const EE = require("node:events");
class Stream extends EE {
  pipe(x) {
    return x;
  }
  destroy() {
    return this;
  }
}
class Writable extends Stream {
  constructor(o) {
    super();
    this._o = o || {};
    if (o && o.write) this._write = o.write;
    if (o && o.final) this._final = o.final;
  }
  write(c, e, cb) {
    if (typeof e === "function") {
      cb = e;
      e = undefined;
    }
    this._write(c, e || "utf8", cb || (() => {}));
    return true;
  }
  end(c, e, cb) {
    if (typeof c === "function") {
      cb = c;
      c = undefined;
    }
    if (c !== undefined && c !== null) this.write(c, e);
    const done = () => {
      this.emit("finish");
      if (cb) cb();
    };
    if (this._final) this._final(done);
    else done();
    return this;
  }
}
class Readable extends Stream {}
class Duplex extends Writable {}
class Transform extends Duplex {}
class PassThrough extends Transform {}
module.exports = { Stream, Writable, Readable, Duplex, Transform, PassThrough, pipeline() {} };
