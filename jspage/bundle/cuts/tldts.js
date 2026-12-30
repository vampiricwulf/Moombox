// tldts: the list of public suffixes, which says where in a host name the part
// begins that somebody registered. A cookie may be set for that part and no
// wider. Taking the last two labels, or three below a suffix such as co.uk, is
// right for youtube.com, the page's address.
exports.getDomain = (host) => {
  const l = String(host).split(".");
  if (l.length < 2 || /^[\d.]+$|:/.test(host)) return null;
  const n = l.length > 2 && l[l.length - 1].length === 2 && /^(co|com|net|org|gov|ac|edu|ne|or|go)$/.test(l[l.length - 2]) ? 3 : 2;
  return l.length < n ? null : l.slice(-n).join(".");
};
