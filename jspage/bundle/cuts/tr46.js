// tr46: host names beyond ASCII. An address with one counts as invalid. An ASCII
// name, even one with xn--, whatwg-url accepts by itself and asks here only for
// the sake of its warnings.
exports.toASCII = (domain) => {
  const d = String(domain).toLowerCase();
  return /[^\x00-\x7f]/.test(d) || /(^|\.)xn--/.test(d) ? null : d;
};
exports.toUnicode = (domain) => ({ domain: String(domain).toLowerCase(), error: false });
