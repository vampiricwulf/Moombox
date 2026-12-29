// undici, jsdom's way to the network, which the page does not have. A request is
// refused, and a socket fails the way it does without a connection.
class D {
  constructor() {}
  compose() {
    return this;
  }
  close() {}
  destroy() {}
  dispatch() {
    throw new Error("network: not in this host");
  }
}
class N extends D {}
class WebSocket {
  constructor(url) {
    this.url = url;
    this.readyState = 0;
    this.bufferedAmount = 0;
    this.extensions = "";
    this.protocol = "";
    this.binaryType = "blob";
    this._l = [];
    Promise.resolve().then(() => {
      this.readyState = 3;
      this._fire("error", {});
      this._fire("close", { wasClean: false, code: 1006, reason: "" });
    });
  }
  addEventListener(t, f) {
    this._l.push([t, f]);
  }
  _fire(t, e) {
    for (const [n, f] of this._l) if (n === t) f(Object.assign({ type: t }, e));
  }
  send() {}
  close() {}
}
Object.assign(WebSocket.prototype, { CONNECTING: 0, OPEN: 1, CLOSING: 2, CLOSED: 3 });
module.exports = {
  Dispatcher: D,
  Agent: N,
  Client: N,
  Pool: N,
  ProxyAgent: N,
  DecoratorHandler: class {},
  interceptors: new Proxy({}, { get: () => () => (x) => x }),
  getGlobalDispatcher: () => new N(),
  setGlobalDispatcher() {},
  request() {
    throw new Error("network");
  },
  fetch() {
    throw new Error("network");
  },
  WebSocket,
  Headers: class {},
  Request: class {},
  Response: class {},
  errors: {},
  util: {},
  cacheStores: { MemoryCacheStore: class {} },
};
