# Twitch gap-fill while the stream is live

Status: approved by the owner on 2026-12-10 (approach B). Amended the same day, while the
plan was written: stretches are placed by the video's own timestamps instead of Twitch's
elapsed-time tag, which measurement showed is wrong after an ad (see Measured). The owner
approved the amendment on 2026-12-11. It changes three behaviours:

- The after-stream fill now also refuses a VOD whose timestamps do not line up with the
  recording. Today only its length is checked, so a false alarm would lose a recovery.
- A hole is cut 2 s early, where today it is 1 s.
- The early fetch reads the recording's first timestamp while the file is still growing.

## Intent

A live Twitch capture can lack its opening (it joined late) and later stretches
(a restart, an outage, a skipped ad break). Today the gap-fill fetches them from the
broadcast's archive VOD only once the broadcast is over and the VOD is final. If the
streamer deletes the VOD first, the footage is lost, although it could have been
downloaded while the stream was live.

The change: fetch each missing stretch as soon as both of its ends are known, keep it in
staging, and add it to the job when the capture finishes.

## Goals

- The opening starts downloading soon after recording does; a later hole, soon after
  recording resumes.
- Footage fetched before the VOD disappears is never lost with it, even if only part of
  a stretch was fetched.
- Stretches are placed by the video's own timestamps rather than the stream's listed
  start time. This also corrects today's after-stream fill.
- Whatever the early fetch does not get is still filled after the stream, as today.

## Non-goals

- Joining recovered footage into the main file. Recovered stretches stay separate
  `<name> - recoveredN.mp4` parts (owner decision PR-R5).
- Recording from the VOD instead of live.
- The tail after an outage that outlasts the broadcast. Its end is unknown until the
  broadcast is over, so it stays an after-stream fill.
- Channels that keep no VOD, or whose VOD this login cannot watch.
- A setting. The gap-fill is always on today, and so is this.

## What must never happen

- The early fetch delays, stops or fails the live capture.
- Recorded footage is modified, or a recovered stretch is added twice.
- A Finished job's staging is deleted while it holds fetched footage that was not added.
  (A failed or cancelled job's staging keeps today's rules, recorded media included.)
- Footage from the wrong place in the stream, or from another broadcast, is added.

## Measured on 2026-12-10

Anonymous, read-only, the top 12 live channels and then the top 30.

- In the top 30, 24 had a readable growing VOD, 4 had none and 2 refused access. In the
  top 12, each of the 10 readable VODs listed segment 0 onward, served its first
  segment, and ran 2 to 13 s behind live.
- A growing VOD's playlist is `#EXT-X-PLAYLIST-TYPE:EVENT` without `#EXT-X-ENDLIST`,
  mostly in 10 s segments. Some carry `#EXT-X-PROGRAM-DATE-TIME`, some do not.
- **Video timestamps are the reliable clock.** On 7 streams the same decoded frame was
  found in a live segment and in the VOD, an exact picture match each time. Its timestamp
  was the same in both to within 0.01 s, with or without an ad earlier in the session.
- Twitch's other clocks are not reliable. `#EXT-X-TWITCH-ELAPSED-SECS` matched the VOD on
  the 3 sessions without an ad, and was 0.24 or 1.75 s off on the 4 that opened with one.
  The error stays after the ad has gone. `#EXT-X-PROGRAM-DATE-TIME` was up to 1.77 s off on
  those.
- Most streams' timestamps start near the same value (62 to 66 s), so timestamps alone do
  not identify a broadcast.
- The VOD starts later than the stream's `createdAt`: by 1.7 to 5.9 s on the 16 sessions
  without an ad.

The last point is a defect in today's fill, which treats `createdAt` as VOD offset 0
(`twitchGapFiller.fill`). It is read from the code and these numbers, not seen in a job:
a mid-stream cut starts that much too late, so it can miss the first seconds of the hole;
and the 5 s drift check (`gapFillDriftLimit`) can refuse a sound VOD whose start offset
alone is over 5 s, as 1 of the 16 was.

Not measured: what the timestamps do when a broadcaster reconnects mid-stream. Every
stretch is therefore aligned next to where it is cut, and one that does not align is left
to the after-stream fill.

## Approaches

| | What | Trade-off |
|---|---|---|
| A | Fetch only the opening early | Smallest; later holes still depend on the VOD surviving |
| **B** | **Fetch every gap as it closes** | **Slightly more than A; covers nearly everything. Chosen.** |
| C | Record the VOD, as yt-dlp's `--live-from-start` does | One file, but nothing on channels without VODs, and no live copy as a safety net |

## Design

### 1. Placing a stretch

- A part's **start timestamp** is that of the first video packet in its staged file, or the
  first audio packet for an audio-only capture. It is read with ffprobe when the plan is
  built, and by the early fetcher when it needs it, and kept in the plan.
- To place a part in the VOD: take the approximate offset, its wall-clock start minus
  `createdAt`; read the start timestamp of the VOD segment there; the exact offset is that
  segment's offset plus the difference of the two timestamps. The difference allows for the
  MPEG-TS wrap at 2^33 / 90000 s (26.5 hours).
- The result is confirmed against the VOD segment it lands in, within 0.5 s. An exact
  offset more than 10 s from the approximate one, or one that is not confirmed, means the
  VOD is **misaligned** for that part.
- A hole ends at the next part's exact start. It begins at the previous part's exact start
  plus the length it recorded, less 2 s, since that length comes from date-times. The
  opening begins at VOD offset 0.
- A part with no readable start timestamp (an older plan, staging already gone) is placed
  as it is today, and gets no early fetch.
- The after-stream length and drift checks keep their limits, but measure from the exact
  offsets where they are known. A misaligned VOD is kept out of the after-stream fill too,
  and the job's gap-fill line says so.

### 2. The early fetcher

One goroutine per live Twitch capture, started by `ExecuteTwitch` and stopped, and
waited for, before its finalize. It has its own panic recovery.

**What to fetch.** When a part records its first segment, and when a capture resumes, the wanted
spans are recomputed with the existing `gapSpansFor` over the parts' coverage, with the
tail closed. The existing thresholds apply: an opening over 1 minute, a hole over 3 s,
and ad breaks only where `twitch_gap_fill_ad_breaks` is on. What is left to fetch is each
hole minus what staging already holds of it, so a hole that grew is extended. Nothing
already fetched is discarded: an ad break fetched before the setting was turned off is
still added.

**Finding the VOD.** `ArchiveVodBetween`, then `GetVodInfo` and `GetVodHLSPlaylist`. If
none is listed or it cannot be read: again after 1 minute, doubling to 15 minutes, for as
long as the capture runs. A subscriber-only refusal is treated the same way.

**Trusting it.** Two checks, both before a span's first segment is fetched and once the
VOD reaches past the span's end. Their result is stored with the span.

1. *It is this broadcast's VOD.* Twitch reports it as still recording, and its length is
   within 60 s of the time since `createdAt` (2 to 13 s behind was measured). The timestamps
   alone cannot show this: most streams measured start at nearly the same value.
2. *Its timeline has not slipped.* The part after the gap, and for a hole the part before
   it, align with the VOD as section 1 describes.

A VOD that fails either is not used early; the after-stream fill judges it by today's
checks. Footage that passed stays trusted whatever becomes of the VOD.

**Rendition.** The one the capture is recording when the span closes, chosen as the fill
does now: by name, else the same selection rule.

**Fetching.** One span at a time, oldest first, one segment at a time, with the fill's
existing retry and refusal rules. It waits while the device is offline, or while the
staging volume is at `disk_critical`. A playlist or segment refusal refetches the VOD's
playlist once before it counts, because the URLs expire. A failure is logged and retried
on the same 1-to-15-minute backoff. No failure reaches the capture.

Unlike the after-stream fill, the early fetch never skips a segment Twitch refuses: on a
growing or just-deleted VOD that may mean "not yet" or "gone". The span stops there,
stays partial and is tried again. Only the after-stream fill, reading a final VOD, skips
refused segments as today.

### 3. What staging holds

`<staging>/gapfill/<n>/` per span: the media file and a small JSON record with the span's
wall times, VOD range, kind, VOD ID, rendition, the next segment to fetch, seconds
muted, the result of the two checks, and whether it is complete. Media is flushed before
the record is written; on restart the file is cut back to the length the record names. A resumed
capture of the same broadcast continues from it. A record whose broadcast start differs
from the job's is ignored.

The directory is neither a `seg_N` part nor root media, so part discovery, the Mux verb
and resume must not see it. Tests pin that. Reinitialize deletes it with the rest of
staging.

### 4. Finishing

1. The finalize stops the fetcher and builds the plan as today. Each planned span is
   matched with its staged footage: complete, partial or none.
2. The plan is written to `gapfill/plan.json` before the mux, and to `twitch_gap_fills`
   once the job is Finished, as today.
3. `decideStagingCleanup` gains a keep for staged gap footage, ahead of the two expiring
   keeps. It never expires. The caller prunes such a directory to `gapfill/` (and the
   chat capture when that is incomplete). Media covered by another keep is not pruned.
4. The sweep is woken after the staging cleanup has run, not before it as today, so the
   two never work on the directory at once. Complete spans need no request to Twitch. If every span
   is complete, they are muxed beside the archive and added at once, whether or not the
   VOD still exists.
5. A partial span continues from where it stopped, and a missing one is cut as today,
   both under the existing 24-hour wait.
6. Parts are added in **one commit**, once every span is complete, or the wait is over,
   or the VOD is found unusable. At that point everything staged is added, since it
   passed both checks when fetched; a partial span is added as the stretch it
   holds. One commit keeps today's part numbering rules; the cost
   is that a fetched opening can wait up to 24 hours beside an unfinished tail.
7. `gapfill/` is deleted after the commit, and the staging directory with it if nothing
   else keeps it.

**When adding fails.** A full disk, or the device being offline, never ends a plan that has
staged footage: it stays due, looked at every 3 hours at most. If one span fails to mux on
three looks with disk space available, the others are added without it once the 24 hours
are over. The plan then settles, the failed span's footage stays in staging, and the job's
gap-fill line names the folder. A look that panics settles the plan the same way.

**Sharing staging.** Muxing and adding the spans takes the job's staging claim. Downloading
does not, since it can run for hours: Mux, Reinitialize or Delete stops the download, waits
for its file to close, and goes ahead. The next look continues if the job still has the
plan.

**Crashes.** At boot, a Finished job with `gapfill/plan.json` and no plan row gets the row
from the file. A job stopped during its final mux is re-muxed at boot as today, and that
re-mux takes its plan from the same file; it clears an old plan row only when there is no
file. A commit first checks whether the job already has a recovered part for that
span, so a crash between adding the parts and recording the outcome adds nothing twice.

**Mux of a failed or cancelled capture.** Takes the same path and finds the same staged
spans. A Cancel stops the fetcher; its later Mux still fills the opening and holes only
(owner decision FQ-2).

### 5. What the operator sees

- Job details in both UIs show the existing gap-fill line while the capture runs:
  *Gap-fill: 1 of 2 spans fetched*. It is derived from the staging records, not stored,
  as a new `fetching` value of `GapFillState.State`. No line appears when nothing is
  missing.
- After finishing, today's lines stay. A partly recovered span is named in the reason.
- The job's log has one Info line when a span starts, when it completes, and when the
  early fetch gives way to the after-stream fill, with the reason.

### 6. Compatibility

No schema version: the plan is JSON, and its new fields are optional. Plans and staging
from an older build keep working as they do now. Moving back to an older build leaves
`gapfill/` unread; that build may delete it with staging, which is the old behaviour.

## Tests

- Alignment: exact placement where the VOD starts 5.9 s after `createdAt` and where the
  date-times are 1.8 s off after an ad; the 26.5-hour wrap; an audio-only capture; a
  misaligned VOD; a part with no readable timestamp.
- The drift check accepts a sound VOD that starts 5.9 s late. It fails on today's code.
- Fetcher: opening and later holes; VOD absent then listed; a VOD whose timeline slipped; the
  previous broadcast's VOD with matching timestamps; a refused segment leaving the span partial;
  offline and full-disk waits; resume after a kill mid-segment; a panic; the capture
  finishing normally while every VOD request fails.
- Finish: VOD deleted with complete, partial and no staged footage; one commit; no
  duplicates after a crash at each step, the final mux included; one span that never
  muxes; Mux and Reinitialize arriving mid-download; the Mux path; Cancel; Reinitialize.
- Staging: every reader that lists staging ignores `gapfill/`; for a Finished job,
  cleanup, the boot sweep and the orphan sweep keep it while it holds footage.
- UI: the `fetching` line in Go and JS, over one shared fixture.
- Live, in `live-tests.sh`'s twitch group: a live segment of a channel aligned against its
  growing VOD.

## Documentation

`architecture.md` § Twitch Archive-VOD Gap-Fill, `data-and-storage.md` (staging layout and
plan fields), `user-interfaces.md`, the Twitch guide and the `twitch_gap_fill_ad_breaks`
entry in `docs-site`, and the port ledger's note on `--live-from-start`.

## Left to the builder

File and function names, the record's exact fields, log wording, and the order of work,
except that section 1 comes first: it stands alone and fixes today's fill.
