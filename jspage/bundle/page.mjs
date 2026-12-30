// The page's script, before the build: it leaves jsdom where the worker's page.js
// picks it up.
import { JSDOM, VirtualConsole } from "jsdom";

globalThis.__JSDOM = JSDOM;
globalThis.__VC = VirtualConsole;
