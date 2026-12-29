// The character tables of @exodus/bytes for Shift_JIS, EUC-JP, EUC-KR, Big5 and
// GB18030. TextDecoder still knows their names and fails when it has to decode
// one. UTF-8, UTF-16 and the single-byte encodings work as before.
module.exports = () => {
  throw new Error("multi-byte encodings were cut from this build");
};
