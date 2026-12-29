// The character tables of @exodus/bytes for GBK, GB18030, Big5, EUC-JP,
// ISO-2022-JP, Shift_JIS and EUC-KR. TextDecoder knows these names and fails when
// it has to decode one. It decodes all others.
module.exports = () => {
  throw new Error("multi-byte encodings were cut from this build");
};
