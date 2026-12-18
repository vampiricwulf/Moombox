**Updating from 2.10.2** needs nothing: there is no database or config change. If you are updating from 2.9.10 or earlier, read the [2.10.0 notes](https://github.com/vampiricwulf/Moombox/releases/tag/v2.10.0) first. That version moves the database to a schema older versions refuse to open, and has a few steps to do after the update.

## Improvements

- **YouTube extraction now follows yt-dlp's current client choices.** Signed in, Moombox asks the downgraded TV client and takes the web answer from the watch page itself, with other clients asked only when those fall short. Signed out, it asks the visionOS client beside the TV client on every video.
- Each YouTube client is now asked with the player, version and browser identity its own page states, with the built-in values as the fallback.
- A made-for-kids video that the usual signed-out clients refuse is now fetched through two further clients.
- A live stream whose first answer has no HLS playlist gets one from a further client.
- A video that offers only an HLS playlist and no separate video and audio files is now downloaded from that playlist.

## Bug Fixes

- **Age-restricted videos download again without a signed-in YouTube session.** YouTube refused the embedded-player request for every video ("This video is unavailable. Error code: 152 - 18"), so a signed-out age-restricted video had nothing to download from.
- The built-in fallback solver now handles YouTube player 75013312, which the sidecar already did.

## Internal

- A new opt-in live test group, `port-verify`, checks both YouTube cascades and four end-to-end downloads against YouTube after a client port.
- The live-test runner can rerun a single subtest (`--run <test>/<subtest>`), and the port check makes its signed-out requests as one visitor.
