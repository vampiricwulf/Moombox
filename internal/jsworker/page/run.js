// Runs BotGuard on the page. The worker puts the challenge into the object that
// host.js made and evaluates this script, which starts BotGuard. Then it calls
// answer once, and token for each token. Google's script is called as bgutils-js
// calls it (its BotGuardClient and WebPoMinter, https://github.com/LuanRT/BgUtils,
// MIT).
//
// BotGuard starts in this very function, which has no name. The list of its callers
// is a part of its answer, and with this one YouTube accepts the tokens.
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

  // Has BotGuard look at the page. What it answers goes to Google.
  driver.answer = () => waitFor(answer());

  let takeSnapshot; // BotGuard gives this one when it has started
  const signals = []; // and puts what makes token functions here when it answers

  async function answer() {
    const { promise, resolve } = Promise.withResolvers();
    takeSnapshot(
      function (snapshot) {
        resolve(snapshot);
      },
      [answerFor ?? undefined, undefined, signals, undefined],
    );
    const text = await promise;
    if (typeof text !== "string" || text === "") throw "no answer";
    if (typeof signals[0] !== "function") throw "no token function";
    return text;
  }

  // Makes a token with the integrity token that Google gave for the answer.
  driver.token = (integrityToken, binding) => waitFor(token(integrityToken, binding));

  let makeToken;
  let madeFor; // the integrity token that makeToken is good for

  async function token(integrityToken, binding) {
    if (madeFor !== integrityToken) {
      // Google writes base64 in several ways.
      const base64 = integrityToken.replaceAll("-", "+").replaceAll("_", "/").replace(/[=.]+$/, "");
      makeToken = await signals[0](Uint8Array.fromBase64(base64));
      madeFor = integrityToken;
    }
    const bytes = await makeToken(new TextEncoder().encode(binding));
    if (!bytes?.length) throw "no token";
    return bytes.toBase64({ alphabet: "base64url" });
  }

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
