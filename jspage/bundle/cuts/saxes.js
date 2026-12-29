// saxes: the XML parser. DOMParser answers every XML text with a <parsererror>
// document, as it does for one that is broken. HTML has a parser of its own.
class SaxesParser {
  constructor() {
    this.ENTITIES = {};
  }
  on() {}
  write() {
    throw new Error("XML parsing was cut from this build");
  }
  close() {}
}
module.exports = { SaxesParser };
