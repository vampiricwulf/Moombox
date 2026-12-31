**Node.js is gone from Moombox.** It used to run all the time to deal with YouTube's two scripts: the bot check behind PO tokens, and the video player behind signatures. Moombox now runs them in the *YouTube helper*, one more copy of itself that starts when a script has to run and ends 30 seconds after its last task. The Windows program shrinks from 84 to 43 MB, and the Docker download from 269 to 221 MB.

**Updating from 2.10.4** needs nothing, and there is no database change, so you can go back. This is what you will notice; the [guide](https://vampiricwulf.github.io/Moombox/getting-started/updating/#coming-from-2104-or-earlier) has the details:

- For moments there is one more `moombox` process. That is the helper, and normal.
- The first start deletes Node's unpacked files (`Moombox/sidecar` in your cache folder, 110 to 150 MB).
- `bgutils.use_sidecar`, `memory.sidecar_soft_limit_mb` and `memory.sidecar_hard_limit_mb` are gone. A `config.toml` that still has them loads all the same. If you had set `use_sidecar = false`, Moombox makes PO tokens again, which no longer costs memory between downloads.
- `GET /api/status` has `youtubeHelper` instead of `botguardSidecar`.

If you are updating from 2.9.10 or earlier, read the [2.10.0 notes](https://github.com/vampiricwulf/Moombox/releases/tag/v2.10.0) first: that version moves the database to a schema older versions refuse to open, and has a few steps to do after the update.

## Features

- **Moombox notices by itself when YouTube tokens or signatures fail, and says which.** The one warning about the sidecar has become three: *YouTube Tokens Failing*, *YouTube Signatures Failing* and, for both, *YouTube Helper Failing*. Each names the reason, in both UIs, in the log and in the notification. Moombox checks again every few minutes and takes the warning back when things work again. A minute after a start it checks both once, if you record from YouTube. The notification events keep their names, `sidecar_down` and `sidecar_restored`, so your filters and mentions go on working. A [table in the guide](https://vampiricwulf.github.io/Moombox/help/troubleshooting/#what-the-reason-means) says what each reason means and what to do.
- **Two solvers for signatures.** Moombox's own prepares a new player version in about a second. If YouTube changes the player so that it cannot, yt-dlp's solver takes over. It needs 10 to 25 seconds on a fast PC, longer on a small board, and only once per player version.
- **Two ways to make a PO token.** If YouTube refuses the tokens of one, Moombox changes to the other by itself, and a line in the log says so.

## Improvements

- **Less memory.** Between tasks the helper is gone and takes nothing. In a measured session on Windows with one 360p download at a time, Moombox was at 46 MB after a recording; 2.10.4 with its sidecar was at 78 MB after a shorter one. While the helper works, both together take up to about 120 MB. When yt-dlp's solver has to prepare a player, it is up to about 265 MB for some seconds, where 2.10.4 went up to 396 MB.
- **A refused link costs less.** When YouTube refuses a link with HTTP 403, the recording goes on with a new link and, where one is needed, a new token, without preparing the player again. A link that has simply come to the end of its life (about six hours) no longer counts as refused, so a long recording does not take the tokens from all others any more.
- **Queued videos wait when the helper cannot start.** They go back to the queue for 5, 10 and 20 minutes before they end in Error, as with a full disk.
- **The player scripts from YouTube are kept in your own cache folder** (`Moombox/players`), not in the system's shared temporary folder.
- **When memory runs out on Linux, the system ends the helper first** and not Moombox with its recordings. If you limit a container's memory, give it at least 512 MB.
- **On a phone, a tap on the warning triangle shows what is wrong.**
- **PO tokens use your proxy like everything else,** `socks5://` proxies included. `NODE_EXTRA_CA_CERTS` has no effect any more.
- On Linux, Moombox no longer needs glibc.

## Bug Fixes

- After a link was refused and no new one could be had, a recording could go back to the link it had started with, which had often run out by then.
- When YouTube refused a playlist or manifest right at the start of a download, the retry could take the same refused token for up to six hours.
- `/get_pot` wrote the visitor data of a signed-out yt-dlp into the log. It writes only its length now.
- Error texts about failed connections hold no addresses, and they name the proxy when it is the one that refuses.

## Internal

- The script engine is QuickJS, translated to Go (`modernc.org/libquickjs`), with a page made of jsdom. Script from the network runs only in the helper, which opens no file and no network connection and has limits on time and memory. goja is used in tests only, but for its parser.
- Building Moombox needs Go alone. The two scripts that it brings along are committed as compiled code; `jspage/README.md` says how to update them.
- CI, the release pipeline and the Docker image no longer fetch or build Node.
