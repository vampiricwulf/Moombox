// Parts of jsdom's packages that the page never reaches: what a package asks for,
// and the file in cuts/ that it gets instead. README.md says why each is safe.
export const cuts = {
  // numbers
  "decimal.js": "decimal.js",
  // xml
  "saxes": "saxes.js",
  "character-entities": "character-entities.js",
  // domains
  "tldts": "tldts.js",
  "tr46": "tr46.js",
  // encodings
  "./multi-byte.encodings.cjs": "multi-byte.js",
};
