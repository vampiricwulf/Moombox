// The global URL. tough-cookie takes the page's address apart with it, and
// without it document.cookie throws. It has a file of its own because whatwg-url
// needs the names in _globals.js while it loads.
export { URL, URLSearchParams } from "whatwg-url";
