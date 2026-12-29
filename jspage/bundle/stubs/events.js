// node:events. jsdom's virtual console is an emitter, and so are the streams in
// stream.js.
class EventEmitter {
  constructor() {
    this._l = new Map();
  }
  on(n, f) {
    let a = this._l.get(n);
    if (!a) this._l.set(n, (a = []));
    a.push(f);
    return this;
  }
  addListener(n, f) {
    return this.on(n, f);
  }
  once(n, f) {
    const g = (...a) => {
      this.off(n, g);
      f.apply(this, a);
    };
    return this.on(n, g);
  }
  off(n, f) {
    const a = this._l.get(n);
    if (a) {
      const i = a.indexOf(f);
      if (i >= 0) a.splice(i, 1);
    }
    return this;
  }
  removeListener(n, f) {
    return this.off(n, f);
  }
  removeAllListeners(n) {
    n === undefined ? this._l.clear() : this._l.delete(n);
    return this;
  }
  emit(n, ...a) {
    const l = this._l.get(n);
    if (!l || !l.length) return false;
    for (const f of l.slice()) f.apply(this, a);
    return true;
  }
  listenerCount(n) {
    return (this._l.get(n) || []).length;
  }
  setMaxListeners() {
    return this;
  }
}
module.exports = EventEmitter;
EventEmitter.EventEmitter = EventEmitter;
