**Updating from 2.10.0** needs nothing: there is no database or config change. If you are updating from 2.9.10 or earlier, read the [2.10.0 notes](https://github.com/vampiricwulf/Moombox/releases/tag/v2.10.0) first. That version moves the database to a schema older versions refuse to open, and has a few steps to do after the update.

## Improvements

- **YouTube downloads follow YouTube's latest player change**, as yt-dlp does. YouTube now serves its player JavaScript in two families, and a video's links only work when they are solved with the same family they were requested on. Moombox now keeps track of which player each format came from and solves it with that one.
- **Signed-in YouTube downloads ask a different TV client first** (`tv_downgraded`), the one yt-dlp now leads with. Downloads without cookies still start with the same client as before.
- **The formats on the watch page itself are kept** when that page uses the new player family. They used to be dropped.

## Bug Fixes

- **Without cookies, a video YouTube answers with only "Please sign in" is now also tried through the embedded player** before Moombox gives up on it.

## Internal

- The browser version Moombox reports to YouTube is now drawn from Chrome 152 to 158, matching yt-dlp.
- The parser for JavaScript data on YouTube pages ends a line comment at any kind of line break.
- The signature solver is tested against six more YouTube players.
