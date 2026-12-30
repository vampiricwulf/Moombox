// Opens a page of YouTube without content, once jsdom is loaded, and puts on the
// global object what a script of a page expects there. What the scripts before it
// left there for each other goes.
(function (global) {
  const { window } = new global.__JSDOM(
    '<!DOCTYPE html><html lang="en"><head><title></title></head><body></body></html>',
    {
      url: "https://www.youtube.com/",
      referrer: "https://www.youtube.com/",
      virtualConsole: new global.__VC(), // to which nobody listens
    },
  );
  delete global.__JSDOM;
  delete global.__VC;
  delete global.__host;
  const { navigator, document, location, origin } = window;
  Object.assign(global, { navigator, window, document, location, origin });
})(globalThis);
