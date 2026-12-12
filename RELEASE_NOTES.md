**Updating from 2.10.1** needs nothing: there is no database or config change. If you are updating from 2.9.10 or earlier, read the [2.10.0 notes](https://github.com/vampiricwulf/Moombox/releases/tag/v2.10.0) first. That version moves the database to a schema older versions refuse to open, and has a few steps to do after the update.

## Features

- **Twitch gap-fill now works while the stream is still live.** When a live Twitch capture misses a stretch (a late start, a dropped connection, a restart), Moombox fetches that stretch from the channel's archive VOD while the stream is still going, instead of waiting until the end, when the VOD may already be gone. Every missed stretch is fetched, and each is added to the job as a part once the stream ends. The dashboard and the TUI show the gap-fill's progress during the recording.
- **Recovered stretches carry their chat.** Each stretch the gap-fill recovers now gets the chat replay for that time, saved beside its part and shown in the player like recorded chat. A stretch that was only partly recovered gets the chat for the part it holds.

## Improvements

- Gap-fill stretches are placed by their video timestamps, so a recovered part lines up with the recording around it.
- A segment the VOD refuses no longer blocks the gap-fill; the rest of the stretch is still fetched. When a refused segment leaves a hole of 10 seconds or more, the chat after it moves back to match the video.
- Mux, Reinitialize and Delete stop a running gap-fill download first, and Recover keeps footage fetched early on a job that ended in Error or was cancelled.

## Bug Fixes

- **Twitch VOD chat now downloads in full without a signed-in Twitch session.** Twitch now refuses anonymous page-by-page chat requests, so VOD chat stopped after about 50 comments. Moombox now asks for chat by time position instead.
- A re-mux of a finished Twitch job no longer moves the job's main chat file onto a recovered part.
## Internal

- New live tests check that a Twitch live segment lines up with its growing VOD, and that VOD chat paging continues past the first page.
- Gap-fill staging records its plan and commit, so a crash at any step neither loses nor duplicates footage or chat.
- If you go back to an older version mid-stream, the gap-fill progress line disappears until the stream ends; nothing is lost.
