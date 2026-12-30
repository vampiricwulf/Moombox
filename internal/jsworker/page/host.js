// The first script in a page's engine, which knows the language and nothing else.
// This one adds what every browser offers beside a document: timers, a clock,
// encoders. They are as simple as the page can do with. jsdom gets the same in
// globalThis.__host, and there what it needs of Node; jspage/README.md lists it
// under "Stubs".
//
// The worker provides __now(), the milliseconds since the page opened, and
// __randomHex(n), n random bytes. Both speak text.
//
// Google's script looks closely at the page that it runs on. The names here, their
// order and what kind of functions they are belong to a page whose tokens YouTube
// accepts. A script can read the text of its functions too, so what there is to say
// about them stands outside.
(function (global) {
  const { __now, __randomHex } = global;
  delete global.__now;
  delete global.__randomHex;
  const now = () => Number(__now());
  const randomBytes = (count) => Uint8Array.fromHex(__randomHex(count));

  // ---- Timers

  const timers = new Map(); // by id
  let lastTimer = 0;

  function addTimer(callback, delay, args, repeats) {
    delay = Number(delay) || 0;
    const timer = { id: ++lastTimer, callback, args, due: now() + delay, every: repeats ? Math.max(1, delay) : 0 };
    timers.set(timer.id, timer);
    return timer.id;
  }

  // Runs the timers that are due, the longest due first, save those that one of the
  // others has cleared. Returns in how many milliseconds the next one is due, which
  // is Infinity if there is none, or 0 if any has run, because it can have led to
  // more. The worker runs all promise jobs before and after.
  function runTimers() {
    const time = now();
    const all = [...timers.values()].sort((a, b) => a.due - b.due || a.id - b.id);
    const due = all.filter((timer) => timer.due <= time);
    for (const timer of due) {
      if (!timers.has(timer.id)) continue;
      if (timer.every) timer.due = time + timer.every;
      else timers.delete(timer.id);
      if (typeof timer.callback === "function") timer.callback.apply(global, timer.args);
    }
    if (due.length > 0) return 0;
    return all.length > 0 ? Math.ceil(all[0].due - time) : Infinity;
  }

  function setTimeout(callback, delay, ...args) {
    return addTimer(callback, delay, args, false);
  }
  function setInterval(callback, delay, ...args) {
    return addTimer(callback, delay, args, true);
  }
  function clearTimeout(id) {
    timers.delete(id);
  }
  function clearInterval(id) {
    timers.delete(id);
  }
  function queueMicrotask(callback) {
    Promise.resolve().then(callback);
  }

  // ---- Encoders, for UTF-8 only. A binary string has one character for each byte.

  const toBinary = (bytes) => {
    let text = "";
    for (const byte of bytes) text += String.fromCharCode(byte);
    return text;
  };
  const fromBinary = (text) => Uint8Array.from(text, (character) => character.charCodeAt(0));
  const invalidCharacter = (action) => {
    const error = new Error(`The string to be ${action} contains invalid characters.`);
    error.name = "InvalidCharacterError";
    return error;
  };

  class TextEncoder {
    encode(text = "") {
      return fromBinary(unescape(encodeURIComponent(String(text).toWellFormed())));
    }
  }
  class TextDecoder {
    decode(bytes) {
      if (!bytes) return "";
      const binary = toBinary(bytes instanceof ArrayBuffer ? new Uint8Array(bytes) : bytes);
      try {
        return decodeURIComponent(escape(binary));
      } catch {
        return binary;
      }
    }
  }
  function btoa(text) {
    text = String(text);
    if (/[^\0-\xff]/.test(text)) throw invalidCharacter("encoded");
    return fromBinary(text).toBase64();
  }
  function atob(text) {
    try {
      return toBinary(Uint8Array.fromBase64(String(text)));
    } catch {
      throw invalidCharacter("decoded");
    }
  }

  // ---- The rest

  const opened = Date.now() - now();
  class Performance {
    now() {
      return now();
    }
    get timeOrigin() {
      return opened;
    }
  }
  function structuredClone(value) {
    return JSON.parse(JSON.stringify(value));
  }
  const nop = function () {};
  const console = { log: nop, warn: nop, error: nop, info: nop, debug: nop };

  const offered = {
    setTimeout, setInterval, clearTimeout, clearInterval, queueMicrotask,
    TextEncoder, TextDecoder, btoa, atob,
    Performance, performance: new Performance(), structuredClone, console,
  };
  for (const [name, value] of Object.entries(offered)) {
    Object.defineProperty(global, name, { value, writable: true, enumerable: false, configurable: true });
  }

  // Through this object the worker drives the page; run.js adds to it. A symbol
  // clashes with no name of a script's own, and does not show among the names.
  Object.defineProperty(global, Symbol.for("mb"), { value: { runTimers }, writable: true, configurable: true });

  const randomUUID = () => {
    const bytes = randomBytes(16);
    bytes[6] = (bytes[6] & 0x0f) | 0x40; // version 4: random
    bytes[8] = (bytes[8] & 0x3f) | 0x80; // of the usual variant
    return bytes.toHex().replace(/^(.{8})(.{4})(.{4})(.{4})/, "$1-$2-$3-$4-");
  };
  // page.js takes this away.
  Object.defineProperty(global, "__host", { value: { ...offered, randomBytes, randomUUID }, configurable: true });
})(globalThis);
