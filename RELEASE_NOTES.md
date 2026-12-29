**Updating from 2.10.3** needs nothing: there is no database or config change. If you are updating from 2.9.10 or earlier, read the [2.10.0 notes](https://github.com/vampiricwulf/Moombox/releases/tag/v2.10.0) first. That version moves the database to a schema older versions refuse to open, and has a few steps to do after the update.

## Bug Fixes

- **YouTube no longer refuses most of the PO tokens Moombox makes.** The built-in sidecar let YouTube's bot check see that it was running in Node instead of a browser page. Tokens were still issued, but YouTube then refused the media. This affected downloads that need a token, mainly signed-out ones when YouTube's TV client can't serve the video.
- **The same tokens were also refused on a machine or container running in UTC**, which is Docker's default. The sidecar now uses a fixed time zone of its own. Your `TZ` setting still decides the times in file names and logs. Both fixes were checked signed out, on live streams, on Windows, including a start in UTC. Linux and Docker run the same code but weren't checked separately.
- When the internet connection drops during a recording, the 30-second quality check now gives up at once and tries again next time. It used to spend about 80 seconds asking every YouTube client.
- **Security updates.** Moombox is now built with Go 1.27.5, which fixes six problems in Go's HTTP, form and JSON code. Most of them let crafted data use too much memory or CPU (GO-2026-7037, 7038, 7039, 7049, 7051 and 7052). `golang.org/x/net` moves to 0.65.0. In the sidecar, the Node runtime moves to 24.24.0, the December security release, and the HTML parser `parse5` to 8.1.1, which closes a denial-of-service advisory (GHSA-wp8c-jm64-5g84).

## Internal

- New tests check what the sidecar shows YouTube's bot check: the browser page's own details, and a time zone that is never level with UTC.
- CI allows 12 minutes for its race tests instead of 7, because a slow runner could cut off a healthy run.
- Dependencies: jsdom 31.3.0 in the sidecar and the dashboard tests, and `golang.org/x/crypto` 0.62.0, `x/sys` 0.51.0 and `x/text` 0.45.0.
