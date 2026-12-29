// Defines ejsPrepare(player), the first half of yt-dlp's ejs: it returns the text
// of a YouTube player changed so that the player, when it runs, leaves its solvers
// in _result. ejs would run the player at once, but the engine that this runs in
// has no Date, and players need one.

// meriyah, the parser of ejs, copies the name in {n} with structuredClone, which
// the engine lacks. What it copies is one flat object.
globalThis.structuredClone ??= (node) => ({ ...node });

// Not an import, because imports run before the line above.
globalThis.ejsPrepare = require("ejs/src/yt/solver/solvers.ts").preprocessPlayer;
