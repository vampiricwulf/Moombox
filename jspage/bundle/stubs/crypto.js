// node:crypto, for the page's window.crypto. The two functions are taken now,
// because the host object is gone when a script asks for random numbers.
const { randomBytes, randomUUID } = globalThis.__host;
module.exports = {
  randomFillSync: (a) => {
    new Uint8Array(a.buffer, a.byteOffset, a.byteLength).set(randomBytes(a.byteLength));
    return a;
  },
  randomUUID,
};
