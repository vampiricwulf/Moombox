// The global names that jsdom and its packages expect of Node. The build ties
// every free use of such a name to its export here, so none of them has to be on
// the page's global object, where a script could see it.
//
// globalThis.__host comes from the worker's host.js, which runs before the page.
// Nothing looks it up once the page has loaded, so page.js can delete it.
const host = globalThis.__host;

const later = (f, a) => {
  Promise.resolve().then(() => f(...a));
};

// jsdom puts the platform into its user agent, and lru-cache warns through
// emitWarning. The rest is there for a package that looks for it.
export const process = {
  env: {},
  version: "v24.0.0",
  versions: { node: "24.0.0" },
  platform: "linux",
  nextTick: (f, ...a) => later(f, a),
  emitWarning() {},
  on() {},
  cwd: () => "/",
};

// jsdom runs its queued tasks with this.
export const setImmediate = (f, ...a) => host.setTimeout(f, 0, ...a);

export const {
  TextEncoder,
  TextDecoder,
  performance,
  queueMicrotask,
  setTimeout,
  clearTimeout,
  setInterval,
  clearInterval,
  atob,
  btoa,
  console,
} = host;

// jsdom cancels its own loading and navigation with these two. The page's
// AbortController is another one, made by jsdom.
class Signal {
  aborted = false;
  reason = undefined;
  onabort = null;
  #listeners = new Set();
  addEventListener(type, f) {
    if (type === "abort" && f) this.#listeners.add(f);
  }
  removeEventListener(type, f) {
    this.#listeners.delete(f);
  }
  throwIfAborted() {
    if (this.aborted) throw this.reason;
  }
  static fire(s, reason) {
    if (s.aborted) return;
    s.aborted = true;
    s.reason = reason;
    const e = { type: "abort", target: s };
    if (s.onabort) s.onabort(e);
    for (const f of [...s.#listeners]) typeof f === "function" ? f.call(s, e) : f.handleEvent(e);
  }
}
export class AbortController {
  signal = new Signal();
  abort(reason = Object.assign(new Error("This operation was aborted"), { name: "AbortError" })) {
    Signal.fire(this.signal, reason);
  }
}

// Error.captureStackTrace, which V8 has and this engine lacks.
export const $captureStackTrace = (o) => {
  o.stack = new Error().stack;
};

// require.resolve. jsdom looks up the file for its synchronous XMLHttpRequest
// while it loads; that file never runs here.
export const $resolve = (x) => x;
