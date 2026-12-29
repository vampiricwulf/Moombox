// decimal.js: exact decimals. jsdom uses them for every <input> that has steps,
// from numbers to dates. Here they are ordinary numbers, rounded to 12 digits so
// that 0.1 + 0.2 is still 0.3. A longer number loses its last ones, and so does a
// date and time with milliseconds.
const num = (x) => (x instanceof Decimal ? x.n : Number(x));
const tidy = (x) => Number(x.toPrecision(12));
class Decimal {
  constructor(x) {
    this.n = num(x);
  }
  static add(a, b) {
    return new Decimal(a).add(b);
  }
  static mul(a, b) {
    return new Decimal(tidy(num(a) * num(b)));
  }
  add(b) {
    return new Decimal(tidy(this.n + num(b)));
  }
  minus(b) {
    return new Decimal(tidy(this.n - num(b)));
  }
  neg() {
    return new Decimal(-this.n);
  }
  modulo(b) {
    const q = tidy(this.n / num(b));
    return new Decimal(tidy((q - Math.trunc(q)) * num(b)));
  }
  toNearest(b, mode) {
    const q = tidy(this.n / num(b));
    return new Decimal(
      tidy((mode === Decimal.ROUND_UP ? Math.sign(q) * Math.ceil(Math.abs(q)) : Math.trunc(q)) * num(b)),
    );
  }
  isZero() {
    return this.n === 0;
  }
  lt(b) {
    return this.n < num(b);
  }
  gt(b) {
    return this.n > num(b);
  }
  toNumber() {
    return this.n;
  }
}
Decimal.ROUND_UP = 0;
Decimal.ROUND_DOWN = 1;
module.exports = Decimal;
