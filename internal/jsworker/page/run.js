// Runs BotGuard on the page. The worker puts the challenge into the object that
// host.js made and evaluates this script, which starts BotGuard. Then it calls
// answer once, and token for each token. Google's script is called as bgutils-js
// calls it (its BotGuardClient and WebPoMinter, https://github.com/LuanRT/BgUtils,
// MIT).
//
// BotGuard reads who calls it, and its answer holds that list. With the functions
// here it is the list that it had on the page whose tokens YouTube accepted, but
// for lines and columns: each of BotGuard's functions is called by one function
// without a name, which the worker's script or a promise calls. So nothing may come
// in between, and an async function would.
(function (global) {
  const driver = global[Symbol.for("mb")];
  const { interpreter, globalName, program, ytcfg, binding: answerFor } = driver.challenge;
  delete driver.challenge;

  // Has the worker wait for a step. It runs the page until over is true. result
  // then returns the text that the step gave, or throws what it failed with.
  function waitFor(step) {
    driver.over = false;
    step.then(
      (text) => {
        driver.result = () => text;
        driver.over = true;
      },
      (error) => {
        driver.result = () => {
          throw error;
        };
        driver.over = true;
      },
    );
  }

  let takeSnapshot; // BotGuard gives this one when it has started
  const signals = []; // and puts what makes token functions here when it answers

  // Has BotGuard look at the page. What it answers goes to Google.
  driver.answer = () => {
    const { promise, resolve } = Promise.withResolvers();
    takeSnapshot(
      function (snapshot) {
        resolve(snapshot);
      },
      [answerFor ?? undefined, undefined, signals, undefined],
    );
    waitFor(
      promise.then((text) => {
        if (typeof text !== "string" || text === "") throw "no answer";
        if (typeof signals[0] !== "function") throw "no token function";
        return text;
      }),
    );
  };

  let makeToken; // the function for one integrity token, or a promise of it
  let madeFor; // that integrity token

  // Makes a token with the integrity token that Google gave for the answer.
  driver.token = (integrityToken, binding) => {
    if (madeFor !== integrityToken) {
      // Google writes base64 in several ways.
      const base64 = integrityToken.replaceAll("-", "+").replaceAll("_", "/").replace(/[=.]+$/, "");
      makeToken = signals[0](Uint8Array.fromBase64(base64));
      madeFor = integrityToken;
    }
    waitFor(
      Promise.resolve(makeToken)
        .then((make) => make(new TextEncoder().encode(binding)))
        .then((token) => {
          if (!token?.length) throw "no token";
          return token.toBase64({ alphabet: "base64url" });
        }),
    );
  };

  // The start: Google's script makes a global object, whose function a loads the
  // program of the challenge and then hands over four functions.
  const started = Promise.withResolvers();
  waitFor(started.promise);
  const nop = function () {};
  global.yt = { config_: ytcfg };
  global.window.yt = global.yt;
  new Function(interpreter)();
  global[globalName].a(
    program,
    function (snapshot, shutdown, passEvent, checkCamera) {
      takeSnapshot = snapshot;
      started.resolve("");
    },
    true,
    undefined, // the element that a user acts on
    nop, // is told how long things took
    [[], []],
    undefined,
    false,
    [nop, nop, nop, nop, nop], // are told of events, errors and sizes
  );
})(globalThis);
