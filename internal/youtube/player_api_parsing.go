package youtube

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// VideoIDMismatchError reports a player response whose videoDetails.videoId is
// not the video that was asked for. yt-dlp calls this an "invalid player
// response" (_video.py:3022-3026) and its only attested cause is a blocked or
// rate-limited source IP being served a SUBSTITUTE video
// (TeamNewPipe/NewPipe#8713). It is returned rather than logged because the
// cascade's error handling is what skips the client.
type VideoIDMismatchError struct {
	Requested string
	Got       string
}

func (e *VideoIDMismatchError) Error() string {
	return fmt.Sprintf("player response is for video %q, not %q (YouTube served a substitute — the source IP may be rate-limited or blocked)",
		capSubstituteID(e.Got), e.Requested)
}

// substituteIDDisplayRunes bounds how much of a wire-supplied video id is
// rendered. A real one is 11 characters; 32 leaves room for a shape nobody has
// seen yet while keeping the line readable.
const substituteIDDisplayRunes = 32

// capSubstituteID bounds a video id for DISPLAY. Got comes straight off the
// wire, so it is as long as YouTube (or whatever answered for it) cares to
// make it: a 14,000-byte id rendered a 22-kilobyte error string, which reaches
// the job's `error` column through `full fetch failed: %w` and the IP-block
// verdict's log field (close-review Finding 4). The cut is on a RUNE boundary
// so %q still produces valid UTF-8; the field itself is never modified,
// because a caller comparing ids must see what actually arrived.
func capSubstituteID(id string) string {
	if utf8.RuneCountInString(id) <= substituteIDDisplayRunes {
		return id
	}
	return string([]rune(id)[:substituteIDDisplayRunes]) + "…"
}

// ErrAllClientsMismatched is upstream's terminal verdict when nothing survived
// the check: `raise ExtractorError('All player responses are invalid. Your IP
// is likely being blocked by Youtube')` (_video.py:3181-3187).
var ErrAllClientsMismatched = errors.New("every Innertube client returned a player response for a different video — this IP is likely being blocked by YouTube")

func (p *PlayerAPI) parsePlayerResponse(ctx context.Context, data map[string]any, playerURL string, ytcfg *YtcfgData, requestedVideoID string) (*VideoInfo, error) {
	videoDetails, _ := data["videoDetails"].(map[string]any)

	// yt-dlp's _invalid_player_response (_video.py:3022-3026, applied to the
	// watch page's own response at :3038 and per client at :3122): "YouTube
	// may return a different video player response than expected." Taking a
	// substitute's response would hand this job the substitute's status AND
	// formats — the waiting-room probe reads a VOD substitute as "became VOD"
	// and the orchestrator archives the wrong video.
	//
	// An ABSENT or EMPTY videoId is ACCEPTED, and that MATCHES upstream rather
	// than diverging from it: _invalid_player_response returns the *id*, not a
	// bool, and both call sites test that return for TRUTHINESS —
	// `if pr_id := self._invalid_player_response(pr, video_id):` (:3122) and
	// `if initial_pr and not self._invalid_player_response(...)` (:3038) — so
	// a None or "" id leaves the response in `prs`. Go has no truthiness, so
	// the rule is spelled out here: only a NON-EMPTY id that differs is a
	// substitute.
	//
	// It is load-bearing, not incidental. TV is this cascade's playability
	// AUTHORITY and several of its refusals arrive as a playabilityStatus with
	// no videoDetails at all; rejecting those would discard the verdict every
	// downstream error string is built from.
	if got := getStr(videoDetails, "videoId"); got != "" && got != requestedVideoID {
		return nil, &VideoIDMismatchError{Requested: requestedVideoID, Got: got}
	}

	streamingData, _ := data["streamingData"].(map[string]any)
	playabilityStatus, _ := data["playabilityStatus"].(map[string]any)
	microformat, _ := getNestedMap(data, "microformat", "playerMicroformatRenderer")

	// Parse playability
	playErr, playReason := parsePlayabilityStatus(playabilityStatus)

	// Parse formats. Cipher decryption is deferred to post-selection by
	// the worker strategies (Stage 3 of the cipher pipeline rework) — see
	// docs/plans/cipher-pipeline-rework.md. The returned formats may
	// carry EncryptedSig populated and a raw `url=` value in URL; the
	// strategy resolves them via cipher.ResolveFormatURL right before
	// constructing SegmentDownloaders.
	formats, formatDiag := p.parseFormats(ctx, streamingData)
	langs := noteAudioLanguages(streamingData)
	extractionStateFrom(ctx).noteAudioLanguages(langs)
	stretch, keywordsStated := stretchedRatio(videoDetails)
	extractionStateFrom(ctx).noteStretch(stretch, keywordsStated)
	latencyClass, latencyAsked := readLatencyClass(videoDetails)
	extractionStateFrom(ctx).noteLatencyClass(latencyClass, latencyAsked)

	// The response's pre-roll ad wait (playbackAvailableAt), stamped on every
	// format it yields and on each manifest it carries, so that whichever of
	// them a download ends up fetching — after the dedup, a shadow swap or a
	// manifest adoption — carries this response's own instant.
	availableAt := p.playbackAvailableAt(ctx, data, requestedVideoID)
	for i := range formats {
		formats[i].AvailableAt = availableAt
	}
	// Whether a download waits for it at all is upstream's live_status, read
	// off its own values (playbackLiveFlags): this response's, and noted for
	// the extraction's verdict, which finishExtraction stamps over it.
	liveFlags := readPlaybackLiveFlags(videoDetails, microformat)
	extractionStateFrom(ctx).notePlaybackLive(liveFlags)

	// Stream classification. hasFormats asks whether the response CARRIED
	// formats, not whether any survived the parse: a response whose formats
	// are all DRM still proves the broadcast has media, and classifying on the
	// post-filter count turns a finished stream into `upcoming` — a stall the
	// single-client ProbeVideoStatusAuthenticated path never recovers from,
	// for exactly the accounts the tv-client DRM experiment hits.
	//
	// URL-less entries count for the same reason and by the same argument: a
	// client YouTube has forced onto SABR returns a full format list with the
	// per-format URLs stripped, so the response proves the media exists just
	// as loudly, and nothing about "this client cannot fetch it" makes a
	// finished broadcast upcoming.
	streamStatus := classifyStream(videoDetails, playabilityStatus, microformat,
		len(formats) > 0 || formatDiag.DRMSkipped > 0 || formatDiag.URLlessFormats > 0)

	// Metadata
	title := getStr(videoDetails, "title")
	channelName := getStr(videoDetails, "author")
	channelID := getStr(videoDetails, "channelId")
	description := getStr(videoDetails, "shortDescription")

	if title == "" && ytcfg != nil {
		title = ytcfg.Title
	}
	if channelName == "" && ytcfg != nil {
		channelName = ytcfg.Author
	}
	if channelID == "" && ytcfg != nil {
		channelID = ytcfg.ChannelID
	}
	if description == "" && ytcfg != nil {
		description = ytcfg.Description
	}
	if title == "" {
		title = UnknownTitleSentinel
	}
	if channelName == "" {
		channelName = UnknownChannelSentinel
	}

	// Thumbnail
	thumbnailURL := ""
	if ytcfg != nil {
		thumbnailURL = ytcfg.ThumbnailURL
	}
	if thumbs, ok := getNestedSlice(videoDetails, "thumbnail", "thumbnails"); ok && len(thumbs) > 0 {
		if last, ok := thumbs[len(thumbs)-1].(map[string]any); ok {
			if u, ok := last["url"].(string); ok {
				thumbnailURL = u
			}
		}
	}

	// Scheduled start time. Refused is any verdict but OK — the same line the
	// worker's playability check draws, which fails the job on every other
	// verdict, "unknown" included (an UNPLAYABLE or ERROR status whose reason
	// matched nothing is still a refusal).
	refused := playErr != PlayabilityOK
	scheduledStartTime := extractScheduledStartTime(microformat, playabilityStatus, streamStatus != StreamUpcoming && !refused)

	// Published date (spec §12) — status-aware, deliberately independent of
	// extractScheduledStartTime above (see extractPublishedAt doc comment).
	publishedAt, publishedPrecision := extractPublishedAt(streamStatus, microformat)

	// Length
	var lengthSeconds *int
	if n := broadcastLength(videoDetails); n > 0 {
		lengthSeconds = &n
	}

	// Renditions encoded short, held against this response's own length: the
	// stamp rides each copy through the dedup, which no later stage that
	// knows the length could reach.
	if damaged := markDamagedFormats(formats, videoDurationSeconds(videoDetails, microformat)); len(damaged) > 0 {
		p.reportDamagedFormats(ctx, damaged)
	}

	// End timestamp
	endTimestamp := ""
	if lbd, ok := getNestedMap(microformat, "liveBroadcastDetails"); ok {
		endTimestamp = getStr(lbd, "endTimestamp")
	}

	ended, endWeak, onAir := broadcastEnded(videoDetails, playabilityStatus, microformat)

	info := &VideoInfo{
		Title:              title,
		ChannelName:        channelName,
		ChannelID:          channelID,
		Description:        description,
		ThumbnailURL:       thumbnailURL,
		Formats:            formats,
		PlayerURL:          playerURL,
		BroadcastEnded:     ended,
		BroadcastEndWeak:   endWeak,
		BroadcastOnAir:     onAir,
		IsPremiere:         isPremiereForDisplay(videoDetails, playabilityStatus, microformat),
		LengthSeconds:      lengthSeconds,
		EndTimestamp:       endTimestamp,
		ScheduledStartTime: scheduledStartTime,
		UploadDate:         microformatUploadDate(microformat),
		DashManifestURL:    getStr(streamingData, "dashManifestUrl"),
		HlsManifestURL:     getStr(streamingData, "hlsManifestUrl"),
		PlayabilityError:   playErr,
		PlayabilityReason:  playReason,
		PublishedAt:        publishedAt,
		PublishedPrecision: publishedPrecision,
		FormatDiag:         formatDiag,
		PlaybackWaitExempt: liveFlags.exempt(),
		AudioLanguages:     langs,
		StretchedRatio:     stretch,
		LatencyClass:       latencyClass,
		LatencyClassAsked:  latencyAsked,
	}
	info.SetStatus(streamStatus)
	if info.DashManifestURL != "" {
		info.DashManifestAvailableAt = availableAt
		info.DashManifestPlayerURL = playerURL
	}
	if info.HlsManifestURL != "" {
		info.HlsManifestAvailableAt = availableAt
		info.HlsManifestPlayerURL = playerURL
	}
	// Each format is solved by the player its client's call went out on
	// (Format.PlayerURL).
	for i := range info.Formats {
		info.Formats[i].PlayerURL = playerURL
	}
	info.liveFlagsStated = statusLiveFlagsStated(videoDetails, microformat)
	info.PlayabilityStatus = getStr(playabilityStatus, "status")
	// Only while the verdict is the sign-in one: a private video ANDROID_VR
	// refuses in the same words (its messages[] say private) is private, and
	// no client serves it.
	info.signInGated = playErr == PlayabilityLoginRequired && isSignInGate(playabilityStatus)
	return info, nil
}

// extractScheduledStartTime tries multiple sources for the scheduled start time.
//
// The two schedule sources always count. The microformat's uploadDate /
// publishDate counts only when begun is true — the response shows a stream
// that is live or finished, or a plain video. For an upcoming stream it is
// when the broadcast was created, not when it starts, and taking it made an
// unscheduled stream look scheduled — a "Starts At" in the past on the
// discovery embed, and a start time in the row the probe cadence and
// reschedule detection then read. yt-dlp goes further and never takes it as a
// start at all (release_timestamp is liveBroadcastDetails.startTimestamp
// alone); it is kept for a stream that has begun only because a plain video
// has no other date, and changing the live and finished paths is out of this
// rule's scope. Such a stream's broadcast usually carries its real start in
// startTimestamp, which wins above; one that does not still takes the upload
// date, as it always has, and the worker's "now" fallback only fills a row
// with nothing at all.
//
// A REFUSED response (members-only, sign-in, age gate) has not begun either,
// as far as anyone can tell: it carries too little to classify, and reads as
// not_a_stream whatever it really is.
func extractScheduledStartTime(microformat, playabilityStatus map[string]any, begun bool) string {
	// liveBroadcastDetails.startTimestamp
	if lbd, ok := getNestedMap(microformat, "liveBroadcastDetails"); ok {
		if ts := getStr(lbd, "startTimestamp"); ts != "" {
			return ts
		}
	}

	// liveStreamability epoch
	if epoch := getDeepStr(playabilityStatus, "liveStreamability", "liveStreamabilityRenderer", "offlineSlate", "liveStreamOfflineSlateRenderer", "scheduledStartTime"); epoch != "" {
		if ts, err := strconv.ParseInt(epoch, 10, 64); err == nil {
			return time.Unix(ts, 0).UTC().Format(time.RFC3339)
		}
	}

	// Fallback to uploadDate / publishDate from microformat — only once the
	// stream has begun (see above).
	if !begun {
		return ""
	}
	return microformatUploadDate(microformat)
}

// microformatUploadDate is the microformat's uploadDate, or its publishDate,
// as YouTube gives it: when the video was created. For an upcoming broadcast
// that is when it was set up, not when it starts.
func microformatUploadDate(microformat map[string]any) string {
	if ud := getStr(microformat, "uploadDate"); ud != "" {
		return ud
	}
	return getStr(microformat, "publishDate")
}

// extractPublishedAt returns the probe's authoritative publish date for the
// feed-history ladder (spec §12). Status-aware: liveBroadcastDetails.
// startTimestamp is a REAL broadcast start only for past streams
// (vod/post_live) — for upcoming it is the FUTURE schedule and must never
// feed the result, so upcoming/live are deliberately absent from the switch
// below. The microformat uploadDate/publishDate fallback (precision "day")
// covers the normal plain-vod case, since an ended stream WITH an
// endTimestamp classifies post_live instead of vod. The liveStreamability
// epoch that extractScheduledStartTime falls back to is never consulted
// here — deliberately NOT reusing extractScheduledStartTime, which
// conflates a future scheduled start with a publish date.
//
// Every returned timestamp is Z-normalized (RFC3339 UTC). YouTube emits
// startTimestamp with a "+00:00" offset and microformat dates with local
// offsets ("-07:00"), but every consumer compares this value
// LEXICOGRAPHICALLY against a Z-format cutoff (the archive window re-check,
// the walk's exhaustion math, DECAPI's window check) and stores it into
// feed_items.published, whose contract is "RFC3339 UTC — lexicographic order
// IS chronological order". An offset-bearing string mis-compares by hours at
// every window boundary, and once stored at started/day rank it can never be
// corrected (rank ties don't overwrite) — so normalization happens HERE, at
// the one producer. An unparseable startTimestamp is treated as no-date
// (fall through to the microformat date) rather than passed through.
func extractPublishedAt(status StreamStatus, microformat map[string]any) (ts, precision string) {
	switch status {
	case StreamVOD, StreamPostLive:
		if lbd, ok := getNestedMap(microformat, "liveBroadcastDetails"); ok {
			if v := getStr(lbd, "startTimestamp"); v != "" {
				if t, err := time.Parse(time.RFC3339, v); err == nil {
					return t.UTC().Format(time.RFC3339), "started"
				}
			}
		}
		if v := microformatDate(microformat); v != "" {
			return v, "day"
		}
	case StreamNotAStream:
		if v := microformatDate(microformat); v != "" {
			return v, "day"
		}
	}
	return "", ""
}

// microformatDate returns the microformat upload/publish date, preferring
// uploadDate. microformat is already the unwrapped playerMicroformatRenderer
// map (same shape classifyStream and extractScheduledStartTime consume).
//
// A bare YYYY-MM-DD is normalized to <date>T23:59:59Z — the NEWEST instant
// consistent with the imprecise value. The ladder compares timestamps
// lexically, and a bare date would compare as midnight (the OLDEST instant),
// excluding boundary items in exactly the direction the spec §12 skew-new
// rule forbids ("nothing is excluded on a date we have not verified").
// Values with a time component (some microformat dates are full RFC3339
// with a local offset, e.g. "-07:00") are converted to UTC for the same
// lexicographic seam — see extractPublishedAt's doc comment. Anything that
// parses as neither is no-date (""): garbage stored at 'day' rank would
// sort nonsensically forever.
func microformatDate(microformat map[string]any) string {
	v := microformatUploadDate(microformat)
	if _, err := time.Parse(time.DateOnly, v); err == nil {
		return v + "T23:59:59Z"
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return ""
}

// extractionStateKey is the context key for extractionState. Its own unexported
// type, so no other package can collide with it.
type extractionStateKey struct{}

// extractionState is the scratch one extraction — one GetVideoInfo* cascade —
// carries across the several player responses it parses. It rides the context
// because the parse path (doRetryRequest → parsePlayerResponse → parseFormats)
// is entered from every fetchWith* helper, and the context is the only
// per-extraction value all of them already thread; the alternative is a new
// parameter on eight call sites that do nothing with it.
//
// The fields are atomic although a cascade runs its clients sequentially
// today: the guarantee "no fetch is in a goroutine" is one a later arc can
// quietly invalidate by parallelising the client sweep, and an unsynchronised
// write would then be a data race that -race only catches if that path happens
// to be exercised. Three words buy the class away.
type extractionState struct {
	drmWarned atomic.Bool
	// damagedWarned is drmWarned's twin for the damaged-rendition report
	// (reportDamagedFormats).
	damagedWarned atomic.Bool
	// drmSkipped accumulates every response's DRM drop count, and
	// collapsedRenditions holds the pool's own collapse count. They are what
	// finishExtraction stamps onto the VideoInfo the cascade returns; see
	// FormatDiag for why one is a sum and the other is not.
	drmSkipped          atomic.Int64
	collapsedRenditions atomic.Int64
	// live is the first statement of each value upstream's live_status reads
	// for the pre-roll wait, over every response parsed so far
	// (notePlaybackLive); finishExtraction stamps its verdict as
	// VideoInfo.PlaybackWaitExempt. Three values, not one word, so a mutex
	// rather than an atomic.
	liveMu sync.Mutex
	live   playbackLiveFlags
	// jsl is the extraction's JS-less ranking state (challenge_free.go).
	jsl jslessState
	// watchPageCookies is the cookies the signed-out cascade's watch page
	// set (WatchPageResult.setCookies), for its embed page fetch.
	watchPageCookies atomic.Pointer[string]
	// langs is the extraction's language_map, each language the first a
	// parsed response stated (noteAudioLanguages); finishExtraction stamps
	// it as VideoInfo.AudioLanguages.
	langsMu sync.Mutex
	langs   AudioLanguages
	// stretch is the yt:stretch ratio of the first parsed response that
	// stated videoDetails.keywords (stretchStated), upstream's
	// get_first(video_details, 'keywords'); under langsMu.
	stretch       float64
	stretchStated bool
	// latencyClass is videoDetails.latencyClass of the first parsed
	// response that carried videoDetails (latencyAsked); under langsMu.
	latencyClass string
	latencyAsked bool
	// madeForKids is the watch page's own word that the video is made for
	// kids (WatchPageResult.MadeForKids), and kidsFallback that the
	// cookieless chain asked ios_producer on it (tryCookielessFallbacks).
	madeForKids  atomic.Bool
	kidsFallback atomic.Bool
	// sawLive is set once any parsed response states isLive or isLiveNow
	// true: upstream's test for the live muxed-HLS client (1cc573c4f), an
	// `any` over every response where the pre-roll verdict above is the
	// first statement.
	sawLive atomic.Bool
}

// noteStretch records a response's yt:stretch ratio when it is the first to
// state keywords. Nil outside a cascade.
func (s *extractionState) noteStretch(ratio float64, stated bool) {
	if s == nil || !stated {
		return
	}
	s.langsMu.Lock()
	defer s.langsMu.Unlock()
	if !s.stretchStated {
		s.stretch, s.stretchStated = ratio, true
	}
}

// stretchedRatio is the extraction's yt:stretch ratio and whether any
// response stated keywords at all.
func (s *extractionState) stretchedRatio() (float64, bool) {
	if s == nil {
		return 0, false
	}
	s.langsMu.Lock()
	defer s.langsMu.Unlock()
	return s.stretch, s.stretchStated
}

// noteLatencyClass records a response's latencyClass when it is the first
// to carry videoDetails, or the first to name a class after earlier ones
// that carried videoDetails without one (a refusal can carry the title and
// channel and no class, and a later client's real class must not be lost to
// it). Nil outside a cascade.
func (s *extractionState) noteLatencyClass(class string, asked bool) {
	if s == nil || !asked {
		return
	}
	s.langsMu.Lock()
	defer s.langsMu.Unlock()
	if !s.latencyAsked || (s.latencyClass == "" && class != "") {
		s.latencyClass, s.latencyAsked = class, true
	}
}

// latency is the extraction's latencyClass and whether any response carried
// videoDetails at all.
func (s *extractionState) latency() (string, bool) {
	if s == nil {
		return "", false
	}
	s.langsMu.Lock()
	defer s.langsMu.Unlock()
	return s.latencyClass, s.latencyAsked
}

// readLatencyClass is videoDetails.latencyClass
// (MDE_STREAM_OPTIMIZATIONS_RENDERER_LATENCY_NORMAL, _LOW or _ULTRA_LOW: the
// broadcast's latency setting, owner ruling RV-19), and whether the response
// carried videoDetails at all, which is what makes a missing class an answer
// ("YouTube would not say") rather than no answer. Every client that returned
// videoDetails gave the same class in the 2026-11-27 research, an ended
// stream's included; yt-dlp reads none of it.
func readLatencyClass(videoDetails map[string]any) (class string, asked bool) {
	if len(videoDetails) == 0 {
		return "", false
	}
	return getStr(videoDetails, "latencyClass"), true
}

// stretchRegex is upstream's `(\d+)\s*:\s*(\d+)` search in a yt:stretch
// keyword (_video.py:4093).
var stretchRegex = regexp.MustCompile(`(\d+)\s*:\s*(\d+)`)

// stretchedRatio reads videoDetails.keywords for `yt:stretch=W:H` as
// _real_extract does (_video.py:4087-4101): the first keyword starting with
// it whose W and H both parse and are above 0 gives W/H; a malformed one is
// passed over for the next. stated reports whether the response carried a
// keywords list at all. Upstream also reads og:video:tag off the watch page
// when no response states keywords; Moombox's watch page reaches this parse
// as its ytInitialPlayerResponse, whose videoDetails carry the same list.
func stretchedRatio(videoDetails map[string]any) (ratio float64, stated bool) {
	keywords, ok := videoDetails["keywords"].([]any)
	if !ok {
		return 0, false
	}
	for _, k := range keywords {
		kw, _ := k.(string)
		if !strings.HasPrefix(kw, "yt:stretch=") {
			continue
		}
		m := stretchRegex.FindStringSubmatch(kw)
		if m == nil {
			continue
		}
		w, errW := strconv.ParseFloat(m[1], 64)
		h, errH := strconv.ParseFloat(m[2], 64)
		if errW == nil && errH == nil && w > 0 && h > 0 {
			return w / h, true
		}
	}
	return 0, true
}

// noteAudioLanguages folds one response's languages into the extraction's.
// Nil outside a cascade.
func (s *extractionState) noteAudioLanguages(l AudioLanguages) {
	if s == nil {
		return
	}
	s.langsMu.Lock()
	defer s.langsMu.Unlock()
	s.langs.merge(l)
}

// audioLanguages is the extraction's language_map so far.
func (s *extractionState) audioLanguages() AudioLanguages {
	if s == nil {
		return AudioLanguages{}
	}
	s.langsMu.Lock()
	defer s.langsMu.Unlock()
	return s.langs
}

// noteAudioLanguages is one response's language_map, read from every entry
// of its adaptiveFormats and formats — the URL-less ones a client YouTube
// forced onto SABR lists, and DRM ones, included — before parseFormats drops
// anything. yt-dlp registers the original and default languages from a
// URL-less format for exactly this reason (_video.py:3528-3531, #14883): a
// SABR-forced VOD's only fetchable media can be an HLS master with one
// pre-merged variant per audio track, and its HTTPS formats are then the only
// record of which track is the original. parseFormats discarded a URL-less
// entry whole, its audioTrack with it.
func noteAudioLanguages(streamingData map[string]any) AudioLanguages {
	var l AudioLanguages
	for _, key := range []string{"adaptiveFormats", "formats"} {
		arr, _ := streamingData[key].([]any)
		for _, item := range arr {
			f, _ := item.(map[string]any)
			if at, ok := f["audioTrack"].(map[string]any); ok {
				l.note(getStr(at, "id"), getStr(at, "displayName"), getBool(at, "audioIsDefault"))
			}
		}
	}
	return l
}

// withExtractionState opens one extraction's scratch. Called once at the head
// of each cascade; every player response parsed under the returned context
// then shares the same state.
func withExtractionState(ctx context.Context) context.Context {
	return context.WithValue(ctx, extractionStateKey{}, &extractionState{})
}

// extractionStateFrom returns this extraction's state, or nil when the caller
// is not inside a cascade — a direct parse, as several tests make.
func extractionStateFrom(ctx context.Context) *extractionState {
	s, _ := ctx.Value(extractionStateKey{}).(*extractionState)
	return s
}

// firstDRMReport reports whether this extraction has yet to log the DRM-skip
// warning, recording that it now has. Nil (no cascade) reports every time,
// which is the plain per-call behaviour a direct parseFormats caller expects.
func (s *extractionState) firstDRMReport() bool {
	return s == nil || s.drmWarned.CompareAndSwap(false, true)
}

// addDRMSkipped folds one response's DRM drop count into the extraction's
// running total. Nil outside a cascade — a probe keeps nothing across calls.
func (s *extractionState) addDRMSkipped(n int) {
	if s != nil && n > 0 {
		s.drmSkipped.Add(int64(n))
	}
}

// noteCollapsedRenditions records the POOL's collapse count. Stored rather
// than added: each cascade return path deduplicates the pool exactly once, so
// the last value written is the pool that was actually returned.
func (s *extractionState) noteCollapsedRenditions(n int) {
	if s != nil {
		s.collapsedRenditions.Store(int64(n))
	}
}

// poolCounts returns the two extraction-wide FormatDiag figures. Zero outside
// a cascade, where the caller keeps its own per-response numbers.
func (s *extractionState) poolCounts() (drmSkipped, collapsedRenditions int) {
	if s == nil {
		return 0, 0
	}
	return int(s.drmSkipped.Load()), int(s.collapsedRenditions.Load())
}

// playerCallScopeKey is the context key for playerCallScope — its own
// unexported type, so no other package can collide with it.
type playerCallScopeKey struct{}

// playerCallScope describes the ONE player call whose response is being
// parsed: which client answered it, and whether the call was a probe. It rides
// the context for the same reason extractionState does — the parse path is
// entered from every fetchWith* helper and the context is the only value all
// of them already thread.
//
// probeOnly is the audience rule for the DRM report. The quality monitor and
// the members-only waiting-room poll probe every 30 s, and an account in the
// tv-client DRM experiment gets DRM formats in nearly every one of those
// responses — a Warn there is a permanent wall at the default log level for a
// fact the operator was already told once. Probes report at Debug; real
// extractions keep upstream's once-per-run Warn.
type playerCallScope struct {
	client    string
	probeOnly bool
}

// clientName is the label the DRM report names. "unknown" covers a direct
// parse with no fetch helper above it (several tests), which upstream cannot
// have because every response it parses came from a named client.
func (s playerCallScope) clientName() string {
	if s.client == "" {
		return "unknown"
	}
	return s.client
}

// withPlayerClient names the client whose response the parse below is about.
func withPlayerClient(ctx context.Context, client string) context.Context {
	sc := playerCallScopeFrom(ctx)
	sc.client = client
	return context.WithValue(ctx, playerCallScopeKey{}, sc)
}

// withProbeOnlyCall marks the call below as a probe. Applied to the context
// handed to ONE fetch, never to a cascade's own context.
func withProbeOnlyCall(ctx context.Context) context.Context {
	sc := playerCallScopeFrom(ctx)
	sc.probeOnly = true
	return context.WithValue(ctx, playerCallScopeKey{}, sc)
}

// playerCallScopeFrom returns the scope of the call being parsed, or the zero
// scope when the caller set none.
func playerCallScopeFrom(ctx context.Context) playerCallScope {
	sc, _ := ctx.Value(playerCallScopeKey{}).(playerCallScope)
	return sc
}

// parseFormats extracts format metadata + raw stream URLs from a
// streamingData map. Cipher decryption (sig + n) is intentionally NOT
// performed here — strategies do it post-selection via
// cipher.ResolveFormatURL on the chosen format(s) only. This avoids
// the 7-26 cipher calls per stream setup that the previous
// parseFormatsWithCipher implementation paid even though most formats
// were discarded by selection.
//
// For sigCipher entries, the raw `url=` part of the cipher string is
// stored in Format.URL and the `s` / `sp` parts in EncryptedSig /
// SigKey. For direct entries, Format.URL holds the inline URL and
// EncryptedSig is empty. Selection still uses Format.URL != "" as
// the "format has a URL" signal — we always set URL to something
// fetchable-after-resolve.
//
// ctx carries the extraction's scratch state (see extractionState): the
// DRM-skip warning is reported once per extraction, not once per response.
// It also carries the call's scope (see playerCallScope) — which client
// answered, and whether this was a probe rather than an extraction.
//
// The second return is what this response's format list LOST (see FormatDiag).
// Callers need the DRM half because "this response carried no formats" and
// "every format it carried was DRM" are different facts: classification reads
// the first, and only the unfiltered count can tell it apart from an empty
// streamingData.
func (p *PlayerAPI) parseFormats(ctx context.Context, streamingData map[string]any) ([]Format, FormatDiag) {
	var diag FormatDiag
	if streamingData == nil {
		return nil, diag
	}

	// A client YouTube has forced onto SABR advertises the one URL it will
	// serve media from and strips the per-format ones. Counting the two
	// together is what tells that apart from an empty streamingData
	// (_video.py:3527-3548 reports the same pair of signals).
	diag.SabrForced = getStr(streamingData, "serverAbrStreamingUrl") != ""

	var formats []Format
	// adaptiveFormats is iterated first so that when an itag appears in both
	// arrays the DASH/adaptive entry lands in the pool first and wins the
	// same-auth-level tiebreak in deduplicateFormats. adaptiveFormats carry
	// contentLength + clean byte ranges and are the preferred source for
	// live→post-live transitions where formats[] can temporarily point at
	// muxed URLs that 404 once the broadcast wraps up.
	for _, key := range []string{"adaptiveFormats", "formats"} {
		arr, ok := streamingData[key].([]any)
		if !ok {
			continue
		}
		for _, item := range arr {
			f, ok := item.(map[string]any)
			if !ok {
				continue
			}

			// DRM formats are dropped rather than ranked. yt-dlp reports them
			// as skipped (_video.py:3418-3428 — an account-level experiment
			// applies DRM to ALL videos on the tv client, issue #12563) and
			// YoutubeDL.py:2930 filters them out, because muxing encrypted
			// samples produces an unplayable archive. Dropping here rather
			// than in the selector means a clean same-itag format from
			// another client still wins the dedup tie it used to LOSE.
			if drm, ok := f["drmFamilies"].([]any); ok && len(drm) > 0 {
				diag.DRMSkipped++
				continue
			}

			formatURL := getStr(f, "url")
			sigCipher := getStr(f, "signatureCipher")
			var encSig, sigKey string

			// Handle signatureCipher (entry without direct URL) by parsing
			// out the raw URL + sig material; defer the actual sig
			// decryption to the strategy's post-selection resolve step.
			if formatURL == "" && sigCipher != "" {
				params, parseErr := url.ParseQuery(sigCipher)
				if parseErr != nil {
					p.logger.Debug("[PlayerApi] Failed to parse signatureCipher",
						slog.String("error", parseErr.Error()))
					diag.URLlessFormats++
					continue
				}
				formatURL = params.Get("url")
				encSig = params.Get("s")
				sigKey = params.Get("sp")
				if sigKey == "" {
					sigKey = "signature"
				}
				if formatURL == "" || encSig == "" {
					diag.URLlessFormats++
					continue
				}
			}

			// No url and no usable signatureCipher: nothing fetchable. This is
			// the arm a SABR-forced client lands every one of its formats on.
			if formatURL == "" {
				diag.URLlessFormats++
				continue
			}

			format := Format{
				Itag:         getInt(f, "itag"),
				URL:          formatURL,
				MimeType:     getStr(f, "mimeType"),
				Bitrate:      getInt(f, "bitrate"),
				EncryptedSig: encSig,
				SigKey:       sigKey,
			}

			if w := getInt(f, "width"); w > 0 {
				format.Width = &w
			}
			if h := getInt(f, "height"); h > 0 {
				format.Height = &h
			}
			// A frame rate of 1 or less is not one: yt-dlp keeps fps only
			// above 1 — "For some formats, fps is wrongly returned as 1"
			// (_video.py:3463, 97afb093d). Kept, a 1 won the selector's FPS
			// rung under prefer_60fps=false (lower wins) ahead of the codec,
			// and the live paths' fpsPreference took it for a 30 fps-class
			// rate. Unstated, the VOD selector reads it as 30 and the live
			// ones as unknown; formatToDashStreamInfo copies this field, so
			// the manifestless DASH pool gets the same floor.
			if fps := getInt(f, "fps"); fps > 1 {
				format.Fps = &fps
			}

			format.ContentLength = getStr(f, "contentLength")
			format.QualityLabel = getStr(f, "qualityLabel")
			format.AudioQuality = getStr(f, "audioQuality")
			format.AudioSampleRate = getStr(f, "audioSampleRate")
			format.AudioChannels = getInt(f, "audioChannels")
			if td := getInt(f, "targetDurationSec"); td > 0 {
				format.TargetDurationSec = td
			}
			// upstream's `fmt_stream.get('type') == 'FORMAT_STREAM_TYPE_OTF'`
			// (_video.py:3506), the one value of the field it reads.
			format.IsOTF = getStr(f, "type") == "FORMAT_STREAM_TYPE_OTF"

			if at, ok := f["audioTrack"].(map[string]any); ok {
				format.AudioTrackID = getStr(at, "id")
				format.AudioTrackName = getStr(at, "displayName")
				format.AudioIsDefault = getBool(at, "audioIsDefault")
			}
			format.IsDrc = getBool(f, "isDrc")
			// The length of media this format serves, which markDamagedFormats
			// holds against the video's. A decimal string on the wire, like
			// contentLength; one that does not parse is unstated, never
			// damaged.
			if ms, err := strconv.ParseInt(getStr(f, "approxDurationMs"), 10, 64); err == nil && ms >= 0 {
				format.ApproxDurationMs = &ms
			}

			formats = append(formats, format)
		}
	}
	if diag.DRMSkipped > 0 {
		st := extractionStateFrom(ctx)
		st.addDRMSkipped(diag.DRMSkipped)
		scope := playerCallScopeFrom(ctx)
		const drmNote = "a YouTube account experiment applies DRM to all videos on the tv client — yt-dlp issue #12563"
		switch {
		case scope.probeOnly:
			// A probe is not an extraction. The quality monitor and the
			// members-only waiting-room poll run one of these every 30 s for
			// the whole life of a waiting stream, so the same Warn the
			// extraction path prints once would be a permanent wall here —
			// for a fact the operator was already told by the extraction that
			// set the job up. Recorded, not shouted.
			p.logger.Debug("[PlayerApi] skipped DRM-protected formats (probe)",
				"client", scope.clientName(), "count", diag.DRMSkipped, "note", drmNote)
		case st.firstDRMReport():
			// Warn, not Debug: upstream reports this with report_warning
			// (_video.py:3420-3428, only_once=True), and a silently
			// DRM-stripped format pool is exactly the state an operator needs
			// told about — it is the difference between "this video has no
			// 1080p" and "this ACCOUNT gets no 1080p". The count is per
			// response; the LINE is once per extraction, as upstream's
			// only_once is once per run. The client is named because
			// upstream's message embeds client_name and because the whole
			// point of the diagnosis is that it is the TV client doing it.
			p.logger.Warn("[PlayerApi] skipped DRM-protected formats",
				"client", scope.clientName(), "count", diag.DRMSkipped, "note", drmNote)
		}
	}
	// Beside the DRM count, the other thing this response loses on the way to
	// the consumers: the alternate audio renditions deduplicateFormats will
	// collapse away, one per itag beyond the preferred one. Nothing downstream
	// can see them once the pool is built, so the diagnosis is recorded here.
	// Silent on an ordinary response, which carries no track fields at all.
	if collapsible := countCollapsibleRenditions(formats); collapsible > 0 {
		p.logger.Debug("[PlayerApi] response carries alternate audio renditions",
			"collapsed", collapsible,
			"note", "dubbed and DRC renditions; the pool keeps one per itag — the original-language, non-DRC one")
	}
	return formats, diag
}

// countCollapsibleRenditions counts the track-carrying entries that will lose
// their itag to a preferred sibling: for each itag, every rendition beyond the
// first. Only entries with a track id or a DRC flag are counted, so an
// ordinary response — where an itag can still appear in both adaptiveFormats
// and formats — reports nothing.
func countCollapsibleRenditions(formats []Format) int {
	seen := map[int]bool{}
	collapsible := 0
	for i := range formats {
		f := &formats[i]
		if f.AudioTrackID == "" && !f.IsDrc {
			continue
		}
		if seen[f.Itag] {
			collapsible++
			continue
		}
		seen[f.Itag] = true
	}
	return collapsible
}

// isUpcomingFromPlayability returns true when YouTube's playabilityStatus
// indicates the stream is scheduled but not yet live. statusCode is the raw
// `status` field; reasonLower must already be lower-cased. Shared between
// parsePlayabilityStatus (which suppresses the "error" classification for
// these) and classifyStream (which routes them to StreamUpcoming).
func isUpcomingFromPlayability(statusCode, reasonLower string) bool {
	return statusCode == "LIVE_STREAM_OFFLINE" ||
		(statusCode == "UNPLAYABLE" && strings.Contains(reasonLower, "live event will begin"))
}

// ageGateReasons are yt-dlp's AGE_GATE_REASONS reason substrings
// (_video.py:2900-2903, the reason substrings on 2901). They are the
// load-bearing half of the match: upstream's status entries in the same tuple
// are lower-case and are substring-matched against the raw upper-case
// `status`, so upstream in practice detects an age gate through the REASON
// text.
var ageGateReasons = []string{"confirm your age", "age-restricted", "inappropriate"}

// isAgeGateReason reports whether a playability reason (already lower-cased)
// names an age gate.
func isAgeGateReason(reasonLower string) bool {
	for _, r := range ageGateReasons {
		if strings.Contains(reasonLower, r) {
			return true
		}
	}
	return false
}

// hasDesktopLegacyAgeGate mirrors upstream's first test,
// `traverse_obj(player_response, ('playabilityStatus',
// 'desktopLegacyAgeGateReason'))` (_video.py:2896-2897) — a TRUTHINESS test,
// so a key present but zero/empty/false is not an age gate.
//
// Every shape encoding/json can produce for an `any` is spelled out, including
// the two containers: Python calls an empty dict or list falsy, so a
// `desktopLegacyAgeGateReason` of `{}` or `[]` is NOT a gate. Only an
// unreachable type reaches the default arm.
func hasDesktopLegacyAgeGate(status map[string]any) bool {
	switch v := status["desktopLegacyAgeGateReason"].(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case map[string]any:
		return len(v) > 0
	case []any:
		return len(v) > 0
	default:
		return true
	}
}

// playabilityText is what a playabilityStatus says about itself, read the way
// yt-dlp reads it when a video yields no formats (_video.py:4048-4070 at
// b77c9304e):
//
//   - reason is what the job's error and the log quote. The error screen's
//     errorScreen.playerErrorMessageRenderer.reason (simpleText or runs) comes
//     first, ahead of the status's own `reason`; then the first entry of
//     `messages`, where some clients put the reason instead (Moombox's, not
//     upstream's); then the interstitial's title,
//     errorScreen.playerInterstitialRenderer.content.interstitialViewModel
//     .title.content (a51ef56c0, #17884). The subreason is appended when it
//     says something the reason does not, and a sign-in reason loses the
//     "This helps protect our community. Learn more" tail upstream strips.
//   - subreason is the renderer's subreason, else the interstitial's
//     description, cleaned of markup as upstream's clean_html cleans it — on
//     its own for the geo test upstream makes on it (isGeoSubreason).
//   - match is the lower-cased text every keyword rule reads: the reason,
//     plus the status's own `reason` and every `messages` entry wherever the
//     renderer displaced them. A superset of what the rules read before the
//     renderer was read at all, so no shape they matched can stop matching —
//     a waiting room whose "live event will begin" sits in `reason` is
//     upcoming even under a renderer reason that says something else — while
//     what the renderer adds, a "your country" subreason or a "try again
//     later" behind a "Video unavailable", is matched too.
//
// parsePlayabilityStatus and classifyStream both read it through
// readPlayabilityText, so the two see the same text: a waiting room whose
// "live event will begin" sits only in messages[] is upcoming to both, not an
// error to one and not_a_stream to the other.
type playabilityText struct {
	reason, subreason, match string
}

// signInBoilerplate is the tail upstream's remove_end strips from a sign-in
// reason (_video.py:4072). It is the subreason of YouTube's bot check ("Sign
// in to confirm you're not a bot"), which the reason now carries.
const signInBoilerplate = "This helps protect our community. Learn more"

// CaptchaChallengeNote is the sentence yt-dlp appends to the reason of a
// response that carries a captcha challenge (f484c5159, #12939). The reason
// parsePlayabilityStatus returns for one ends with it, which is how the
// worker words the verdict apart from a rate limit's.
const CaptchaChallengeNote = "YouTube is requiring a captcha challenge before playback"

// geoSubreasonPrefix is the subreason upstream raises geo-restricted on
// whatever the status says (_video.py:4061), compared lower-cased here.
const geoSubreasonPrefix = "the uploader has not made this video available in your country"

func readPlayabilityText(status map[string]any) playabilityText {
	pemr, _ := getNestedMap(status, "errorScreen", "playerErrorMessageRenderer")
	ivm, _ := getNestedMap(status, "errorScreen", "playerInterstitialRenderer", "content", "interstitialViewModel")
	own := getStr(status, "reason")
	var messages []string
	if msgs, ok := status["messages"].([]any); ok {
		for _, m := range msgs {
			if s, ok := m.(string); ok && s != "" {
				messages = append(messages, s)
			}
		}
	}

	reason := innertubeText(pemr["reason"])
	if reason == "" {
		reason = own
	}
	if reason == "" && len(messages) > 0 {
		reason = messages[0]
	}
	if reason == "" {
		reason = getDeepStr(ivm, "title", "content")
	}
	subreason := cleanHTMLText(innertubeText(pemr["subreason"]))
	if subreason == "" {
		subreason = cleanHTMLText(getDeepStr(ivm, "description", "content"))
	}
	if subreason != "" && subreason != reason {
		// Upstream's `reason += f'. {subreason}'`, without the doubled period
		// a reason that already ends in one would get, and without the
		// leading ". " an empty reason would.
		if reason == "" {
			reason = subreason
		} else {
			reason = strings.TrimSuffix(strings.TrimSpace(reason), ".") + ". " + subreason
		}
	}
	if strings.Contains(strings.ToLower(reason), "sign in") {
		reason = strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(reason, signInBoilerplate)), ".")
	}

	match := reason
	for _, s := range append([]string{own}, messages...) {
		if s != "" && !strings.Contains(match, s) {
			match += "\n" + s
		}
	}
	return playabilityText{reason: reason, subreason: subreason, match: strings.ToLower(match)}
}

// innertubeText reads an Innertube text object — {"simpleText": …} or
// {"runs": [{"text": …}, …]}, joined — as upstream's _get_text does
// (_base.py:1189-1208). "" for anything else.
func innertubeText(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	if s := getStr(m, "simpleText"); s != "" {
		return s
	}
	runs, _ := m["runs"].([]any)
	var b strings.Builder
	for _, run := range runs {
		if rm, ok := run.(map[string]any); ok {
			b.WriteString(getStr(rm, "text"))
		}
	}
	return b.String()
}

// htmlTagRe matches a markup tag, as upstream's clean_html strips them.
var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

// cleanHTMLText is upstream's clean_html (utils/_utils.py:526-539) for a
// one-line message: tags stripped, entities unescaped, every run of
// whitespace one space. Upstream turns a <br> or a paragraph break into a
// newline; the reason here goes into a single-line job error and log record,
// so it becomes a space like the rest.
func cleanHTMLText(s string) string {
	if s == "" {
		return ""
	}
	return strings.Join(strings.Fields(html.UnescapeString(htmlTagRe.ReplaceAllString(s, " "))), " ")
}

// isGeoSubreason reports whether a subreason is the one upstream raises
// geo-restricted on (_video.py:4061-4066).
func isGeoSubreason(subreason string) bool {
	return strings.HasPrefix(strings.ToLower(subreason), geoSubreasonPrefix)
}

// hasCaptchaChallenge mirrors upstream's
// `get_first(playability_statuses, ('errorScreen', 'playerCaptchaViewModel',
// {dict}))` (_video.py:4075) — a truthiness test, so an empty object is not
// a challenge.
func hasCaptchaChallenge(status map[string]any) bool {
	vm, ok := getNestedMap(status, "errorScreen", "playerCaptchaViewModel")
	return ok && len(vm) > 0
}

// withSentence appends sentence to reason as upstream's `reason += '. …'`
// does, minus a doubled period.
func withSentence(reason, sentence string) string {
	reason = strings.TrimSuffix(strings.TrimSpace(reason), ".")
	if reason == "" {
		return sentence
	}
	return reason + ". " + sentence
}

// isSignInGate is yt-dlp's _is_gated_community (29fd6035d, #18188): the
// player response refuses with LOGIN_REQUIRED and the reason exactly "Please
// sign in". That is another refusal than "Sign in to confirm you're not a
// bot" (an IP verdict no client gets around) and than the age gate, and
// web_embedded serves some of the videos it is put on without a session.
// The reason is read as YouTube stated it, not through readPlayabilityText:
// upstream compares the bare field.
func isSignInGate(status map[string]any) bool {
	return getStr(status, "status") == "LOGIN_REQUIRED" && getStr(status, "reason") == "Please sign in"
}

func parsePlayabilityStatus(status map[string]any) (PlayabilityError, string) {
	if status == nil {
		return PlayabilityUnknown, ""
	}

	statusCode := getStr(status, "status")
	text := readPlayabilityText(status)
	reason := text.reason

	reasonLower := text.match

	// Upcoming indicators are not errors. The same check is duplicated in
	// classifyStream — keep both call sites going through the helper, and
	// both reading the reason through readPlayabilityText, so a reason-string
	// change only has to be edited in one place (audit D1).
	if isUpcomingFromPlayability(statusCode, reasonLower) {
		return PlayabilityOK, ""
	}

	// Age gates, ported from _is_agegated (_video.py:2894-2904). This runs
	// BEFORE the status switch because the shapes it catches are spread across
	// three different status codes (AGE_CHECK_REQUIRED, UNPLAYABLE,
	// LOGIN_REQUIRED) — and AFTER the upcoming check, because a waiting room
	// is not an error and must never be classified as one.
	//
	// `status == "OK"` is excluded for that same reason: a response YouTube
	// says is PLAYABLE is not an error either, and every shape this block
	// exists to catch is non-OK. Without the exclusion an OK response that
	// merely carries desktopLegacyAgeGateReason or an age-flavoured reason
	// would classify age_restricted, and checkPlayability
	// (internal/worker/stream_processor.go) aborts the job on every non-ok
	// verdict — with the notification SUPPRESSED for age_restricted. Upstream
	// cannot hit this: its _is_agegated only ever appends clients
	// (_video.py:3157-3175), it never overrides a playability verdict.
	//
	// It cannot steal a members-only verdict either: none of the three
	// substrings appears in YouTube's membership reason text, which says "Join
	// this channel to get access to members-only content".
	if statusCode != "OK" && (hasDesktopLegacyAgeGate(status) || isAgeGateReason(reasonLower)) {
		return PlayabilityAgeRestricted, reason
	}

	// The refusals upstream reads off the error screen ahead of any status
	// (_video.py:4061-4081 at b77c9304e), off OK for the age gates' reason:
	// upstream reads them only off a response that yielded no formats, and
	// one YouTube calls playable is not refused. Below the age gates, which
	// lead to the web_embedded retry a terminal or transient verdict would
	// skip; upstream's client selection makes that retry before this code
	// runs at all.
	//
	// The geo subreason first, as upstream raises geo-restricted before it
	// looks at anything else: the status beside it is often ERROR, whose arm
	// below called the "Video unavailable" reason unavailable, so the job's
	// error never named the country restriction a proxy elsewhere would get
	// past (G47).
	//
	// Then the session's two refusals, which the worker waits out instead of
	// ending the job on (PlayabilityRateLimited). Never for a reason that
	// asks to sign in, which upstream's first arm claims for its login hint
	// — the bot check ("Sign in to confirm you're not a bot") is a cookie
	// problem, COOKIES?'s to report — then a captcha challenge, then a
	// reason saying "try again later". Upstream matches the rate limit on
	// "This content isn't available, try again later" verbatim; matched here
	// case-insensitively on its tail, anywhere in the text, so a typographic
	// apostrophe or a rewording of the head cannot turn it back into the
	// unknown verdict that ended a backlog in Error while the limit lasted
	// (G7). Before the status switch, too: behind a "Video unavailable"
	// reason it would read unavailable, and the waiting loop gives up on
	// that (isTerminalPlayability).
	if statusCode != "OK" {
		if isGeoSubreason(text.subreason) {
			return PlayabilityRegionBlocked, reason
		}
		if !strings.Contains(reasonLower, "sign in") {
			if hasCaptchaChallenge(status) {
				return PlayabilityRateLimited, withSentence(reason, CaptchaChallengeNote)
			}
			if strings.Contains(reasonLower, "try again later") {
				return PlayabilityRateLimited, reason
			}
		}
	}

	switch statusCode {
	case "OK":
		return PlayabilityOK, ""
	case "LOGIN_REQUIRED":
		if strings.Contains(reasonLower, "member") || strings.Contains(reasonLower, "join") {
			return PlayabilityMembersOnly, reason
		}
		// YouTube refuses a private video with this status, in words a sign-in
		// wall never uses, and ANDROID_VR puts them only in messages[], which
		// reasonLower reads. It has to read private here: no sign-in fixes it for
		// a session the owner has not shared it with, and login_required kept the
		// waiting loop fetching a stream made private for as long as it ran
		// (isTerminalPlayability, internal/worker). Below the member check, as in
		// the UNPLAYABLE arm.
		if strings.Contains(reasonLower, "private") {
			return PlayabilityPrivate, reason
		}
		return PlayabilityLoginRequired, reason
	case "UNPLAYABLE":
		if strings.Contains(reasonLower, "member") {
			return PlayabilityMembersOnly, reason
		}
		if strings.Contains(reasonLower, "private") {
			return PlayabilityPrivate, reason
		}
		if strings.Contains(reasonLower, "country") || strings.Contains(reasonLower, "region") || strings.Contains(reasonLower, "not available in your") {
			return PlayabilityRegionBlocked, reason
		}
		if strings.Contains(reasonLower, "unavailable") {
			return PlayabilityUnavailable, reason
		}
		return PlayabilityUnknown, reason
	case "AGE_VERIFICATION_REQUIRED", "AGE_CHECK_REQUIRED":
		return PlayabilityAgeRestricted, reason
	case "ERROR":
		if strings.Contains(reasonLower, "private") || strings.Contains(reasonLower, "unavailable") {
			return PlayabilityUnavailable, reason
		}
		return PlayabilityUnknown, reason
	default:
		return PlayabilityUnknown, reason
	}
}

// broadcastLength is videoDetails.lengthSeconds, or 0 when it is absent or
// unparseable. YouTube reports 0 for an upcoming or live broadcast.
func broadcastLength(videoDetails map[string]any) int {
	n, err := strconv.Atoi(getStr(videoDetails, "lengthSeconds"))
	if err != nil {
		return 0
	}
	return n
}

// broadcastEnded reports whether a broadcast or premiere is over, read off
// its own flags and never off whether formats came back (VideoInfo.
// BroadcastEnded), and how much that verdict can be trusted. Once the
// response says it is neither live nor upcoming, any one of these is enough:
//
//   - microformat liveBroadcastDetails.endTimestamp, which WEB-family
//     clients send and ANDROID_VR and TV never do — STRONG;
//   - videoDetails.isPostLiveDvr, yt-dlp's first live_status rule — on a
//     stream whose recording is not available, the only flag besides
//     length — STRONG;
//   - liveStreamability's displayEndscreen, which a playable ended stream and
//     a finished premiere carry and a live or upcoming one does not — WEAK;
//   - a positive lengthSeconds on live content. YouTube reports 0 for an
//     upcoming or live broadcast, and a refused answer (the age gate,
//     members-only) carries nothing else. Live content only: an ordinary
//     upload has a length too — WEAK.
//
// Each was read off ANDROID_VR's live answers for every state on 2026-10-15
// (TestBroadcastEnded). The two weak ones are weak because their safety
// rests on answers nobody has captured: a refused answer for an age-gated
// stream that is live NOW (does it say isLive, or only state a length?), a
// scheduled stream with a positive length and no isUpcoming. weak is true
// when only they say ended (VideoInfo.BroadcastEndWeak), and the monitors
// then confirm the end before they trust it (monitor.ConfirmEndFunc).
//
// onAir is the guard itself — the response's own flags say live now or
// upcoming (VideoInfo.BroadcastOnAir). It is not "not ended": a refused
// answer that says neither is neither, and the monitors' end check reads
// that difference.
func broadcastEnded(videoDetails, playabilityStatus, microformat map[string]any) (ended, weak, onAir bool) {
	isLive, _ := videoDetails["isLive"].(bool)
	isUpcoming, _ := videoDetails["isUpcoming"].(bool)
	lbd, _ := microformat["liveBroadcastDetails"].(map[string]any)
	if now, _ := lbd["isLiveNow"].(bool); now {
		isLive = true
	}
	status := getStr(playabilityStatus, "status")
	reason := readPlayabilityText(playabilityStatus).match
	if isLive || isUpcoming || isUpcomingFromPlayability(status, reason) {
		return false, false, true
	}
	if getStr(lbd, "endTimestamp") != "" {
		return true, false, false
	}
	// The raw flag, an end signal of its own — not VideoInfo.IsPostLiveDVR,
	// which classifyStream derives from the microformat's end (see VideoInfo).
	if postLive, _ := videoDetails["isPostLiveDvr"].(bool); postLive {
		return true, false, false
	}
	if ls, ok := getNestedMap(playabilityStatus, "liveStreamability", "liveStreamabilityRenderer"); ok {
		if endscreen, _ := ls["displayEndscreen"].(bool); endscreen {
			return true, true, false
		}
	}
	isLiveContent, _ := videoDetails["isLiveContent"].(bool)
	if isLiveContent && broadcastLength(videoDetails) > 0 {
		return true, true, false
	}
	return false, false, false
}

// isPremiereResponse reports whether a player response describes a premiere:
// it has a scheduled start but is not marked as live content, and either the
// playability reason says "premiere" or videoDetails says upcoming.
// classifyStream decides on it; isPremiereForDisplay widens it for display.
func isPremiereResponse(videoDetails, playabilityStatus, microformat map[string]any) bool {
	isLiveContent, _ := videoDetails["isLiveContent"].(bool)
	isUpcomingVD, _ := videoDetails["isUpcoming"].(bool)
	lbd, _ := microformat["liveBroadcastDetails"].(map[string]any)
	reason := readPlayabilityText(playabilityStatus).match
	return lbd != nil && getStr(lbd, "startTimestamp") != "" && !isLiveContent &&
		(strings.Contains(reason, "premiere") || isUpcomingVD)
}

// isPremiereForDisplay is VideoInfo.IsPremiere: isPremiereResponse, or a video
// that has broadcast details and is EXPLICITLY not live content. The second
// arm is what recognises a premiere while it plays — its response no longer
// says upcoming, and carries no "premiere" reason — and, afterwards, the
// premiere's video. A live broadcast is always live content; an ordinary
// upload has no broadcast details. Display only: classifyStream keeps the
// narrower signal it has always decided on.
func isPremiereForDisplay(videoDetails, playabilityStatus, microformat map[string]any) bool {
	isLiveContent, known := videoDetails["isLiveContent"].(bool)
	lbd, _ := microformat["liveBroadcastDetails"].(map[string]any)
	if lbd == nil || getStr(lbd, "startTimestamp") == "" || isLiveContent {
		return false
	}
	return known || isPremiereResponse(videoDetails, playabilityStatus, microformat)
}

func classifyStream(videoDetails, playabilityStatus, microformat map[string]any, hasFormats bool) StreamStatus {
	isLiveContent, _ := videoDetails["isLiveContent"].(bool)
	isLiveNow, _ := videoDetails["isLive"].(bool)
	isUpcomingVD, _ := videoDetails["isUpcoming"].(bool)

	var lbd map[string]any
	if microformat != nil {
		lbd, _ = microformat["liveBroadcastDetails"].(map[string]any)
	}

	if lbd != nil {
		if isNow, ok := lbd["isLiveNow"].(bool); ok && isNow {
			isLiveNow = true
		}
	}

	// endTimestampEnded: the microformat's liveBroadcastDetails names an
	// end and the broadcast is not live now — what makes a video with
	// formats post_live here (VideoInfo.IsPostLiveDVR). Not the raw
	// videoDetails.isPostLiveDvr flag, which broadcastEnded reads as one of
	// its own end signals: the two share a name upstream and nothing else.
	endTimestampEnded := lbd != nil && getStr(lbd, "endTimestamp") != "" && !isLiveNow

	// Check playability for upcoming
	status := getStr(playabilityStatus, "status")
	reason := readPlayabilityText(playabilityStatus).match
	isUpcomingPlayability := isUpcomingFromPlayability(status, reason)

	// playabilityStatus.liveStreamability is the renderer YouTube attaches
	// to scheduled streams that haven't gone live yet. Some probes
	// (notably ANDROID_VR on unpublished premieres) return this without
	// a full microformat or videoDetails.isUpcoming flag — the raw
	// fallthrough would misclassify those as not_a_stream and end the
	// polling cycle. Detect it independently.
	_, hasLiveStreamability := getNestedMap(playabilityStatus, "liveStreamability", "liveStreamabilityRenderer")

	isPremiere := isPremiereResponse(videoDetails, playabilityStatus, microformat)
	isPremiereNow := isPremiere && isLiveNow
	isUpcomingPremiere := isPremiere && !isLiveNow && !hasFormats

	if isUpcomingPlayability {
		return StreamUpcoming
	}
	if isUpcomingPremiere {
		return StreamUpcoming
	}
	// videoDetails.isUpcoming overrides isLive for waiting room / offline slate.
	// YouTube may set isLive=true when the scheduled time passes (serving the
	// waiting room as a "live" feed), but isUpcoming=true means the creator
	// hasn't actually started streaming yet.
	if isUpcomingVD && !hasFormats {
		return StreamUpcoming
	}
	if isLiveNow || isPremiereNow {
		return StreamLive
	}
	// From here, no formats reads upcoming — "wait" to the worker — even for
	// a broadcast that has ended and whose formats this caller may not see
	// (an age gate, a recording not available, formats withheld). Whether it
	// has ended is broadcastEnded's to say, not this function's: the monitors
	// read that, and an arm here keyed on one end signal never fired for the
	// probe that mattered.
	//
	// liveStreamability with no formats — treat as upcoming. Runs before the
	// lbd==nil && !isLiveContent shortcut so premieres that only expose the
	// renderer aren't mis-classified as not_a_stream.
	if hasLiveStreamability && !hasFormats {
		return StreamUpcoming
	}
	if lbd == nil && !isLiveContent && !isPremiere {
		return StreamNotAStream
	}
	if !hasFormats && (lbd != nil || isLiveContent) {
		return StreamUpcoming
	}
	if endTimestampEnded {
		return StreamPostLive
	}
	return StreamVOD
}

// collectFormats appends formats into pool with the given source label and
// auth level. Each format is copied into the pool rather than mutated in
// place, so the caller's slice is unaffected — important when the same
// Format slice is referenced by more than one VideoInfo (e.g. when a
// watch-page parse is shared between the public and authenticated paths).
// The shared authLevel pointer is intentional: dedup compares levels by
// value, not identity.
func collectFormats(pool *[]Format, formats []Format, source string, authLevel int) {
	level := authLevel
	for _, f := range formats {
		f.Source = source
		f.AuthLevel = &level
		*pool = append(*pool, f)
	}
}

// formatKey is yt-dlp's get_stream_id (_video.py:3396-3397): itag alone is not
// an identity. A dubbed video lists several itag-140 entries from ONE client
// differing only by audioTrack.id, and the DRC rendition of a track is a
// separate stream, not a variant — keying on itag alone kept whichever was
// listed first and silently discarded the rest.
type formatKey struct {
	itag         int
	audioTrackID string
	isDrc        bool
}

// deduplicateFormats reduces the collected pools to the format list the rest
// of Moombox sees. It runs upstream's identity first — one entry per
// (itag, audioTrack.id, isDrc), lowest auth level winning a stream that
// several clients returned — and then COLLAPSES each itag to the single
// rendition the audio-track preference would pick.
//
// That collapse is this port's one deliberate divergence from yt-dlp, which
// keeps every rendition and carries the identity into its format ids
// ("140-drc", _video.py:3450-3456). Moombox's consumers look formats up by
// itag alone — SelectBestDashStream picks among same-itag entries by
// bandwidth, and resolveFormatURLByItag returns the first entry of an itag at
// setup and on every 403 credential refresh — so leaving several renditions of
// one itag in the pool lets the live path archive a dub, or splice a second
// language into a file that is already half written. Collapsing here means
// every itag-keyed lookup resolves to exactly the rendition the selector
// prefers, on the VOD path, the manifestless DASH path and the 403 refresh
// alike, without any consumer needing to learn the 3-part identity.
//
// ctx is here for one reason: this is where the collapse actually happens, so
// it is the only place that can count it EXACTLY. Each response's own count
// (the Debug line in parseFormats) counts the copies every client returned, so
// summing those over a cascade reports one rendition several times; the figure
// recorded here is taken after the cross-client merge. finishExtraction stamps
// it onto FormatDiag.CollapsedRenditions.
//
// The winner is the lowest AuthLevel, exactly as before the shadows existed
// (save the one rule below), and it carries the lowest-AuthLevel copy (save
// the same rule) of the same stream from a client
// of the OTHER GVS token class (GvsTokenRequired), when one returned it.
// Behind a winner whose client requires the token, that is its
// TokenFreeAlternate: yt-dlp decides the token before it dedups, so a
// token-less WEB-family copy never hides the next client's; Moombox learns
// about a failed mint only at download time, and the VOD missing_pot degrade
// needs that copy to fall back to. Behind a token-free winner it is its
// TokenAlternate, the copy the VOD URL refresh's token fallback moves a
// refused token-free stream onto. A winner of either class carries the one
// shadow only, and a shadow carries none.
//
// One rule outranks the AuthLevel, for the winner and each class's shadow
// alike: a copy a whole-file GET cannot fetch loses its stream to a copy of
// it that can (the one with a contentLength). Those are yt-dlp's two https
// skips (_video.py:3492-3507), and they run before its first-seen dedup, so
// the next client's whole file is the copy upstream keeps. Before this a
// stream one client listed segmented and another as a file — a broadcast
// whose processing reached some clients first — went to whichever ranked
// higher, the tv copy over the watch page's, and the whole-file path fetched
// one fragment of it. An OTF copy (Format.IsOTF) is skipped always. A live
// adaptive one (TargetDurationSec) is skipped only when the stream needs no
// live processing: upstream keeps those for post_live and fetches them as
// fragments, first-seen as ever, and so does this — the extraction's own
// live_status verdict says which (playbackLiveFlags.exempt: post_live or
// is_live; upstream counts is_live only under --live-from-start, a
// difference that could show only where a live broadcast lists a stream as
// a file, and a broadcast still on air has no length to state). Outside a
// cascade — MergeFormatPool, the VOD missing_pot merge — no response has
// stated a verdict, and the file wins.
func deduplicateFormats(ctx context.Context, pool []Format) []Format {
	live, _ := extractionStateFrom(ctx).playbackLive()
	keepLiveAdaptive := live.exempt()
	unfetchableWhole := func(f *Format) bool {
		return f.Segmented() && (f.IsOTF || !keepLiveAdaptive)
	}
	outranks := func(f, best *Format) bool {
		if fu, bu := unfetchableWhole(f), unfetchableWhole(best); fu != bu {
			return bu
		}
		return authLevelOf(f) < authLevelOf(best)
	}
	byStream := make(map[formatKey]Format)
	// tokenFree and tokenRequiring hold, per stream, the best copy (outranks)
	// from a client of each GVS token class — the shadow a winner of the
	// other class carries (Format.TokenFreeAlternate, Format.TokenAlternate).
	// Tracked beside the winner, never in place of it: a shadow must not
	// change which copy wins. The winner is in its own class's map, so the
	// other's never hands it back as its own shadow.
	tokenFree := make(map[formatKey]Format)
	tokenRequiring := make(map[formatKey]Format)
	facts := make(map[int]streamFacts)
	for _, f := range pool {
		if f.URL == "" {
			continue
		}
		facts[f.Itag] = facts[f.Itag].note(&f)
		key := formatKey{itag: f.Itag, audioTrackID: f.AudioTrackID, isDrc: f.IsDrc}
		class := tokenFree
		if GvsTokenRequired(f.Source) {
			class = tokenRequiring
		}
		if best, ok := class[key]; !ok || outranks(&f, &best) {
			class[key] = f
		}
		existing, exists := byStream[key]
		if !exists {
			byStream[key] = f
			continue
		}
		if outranks(&f, &existing) {
			byStream[key] = f
		}
	}

	result := make([]Format, 0, len(byStream))
	for key, f := range byStream {
		facts[f.Itag].fill(&f)
		f.TokenFreeAlternate, f.TokenAlternate = nil, nil
		other, slot := tokenRequiring, &f.TokenAlternate
		if GvsTokenRequired(f.Source) {
			other, slot = tokenFree, &f.TokenFreeAlternate
		}
		if alt, ok := other[key]; ok {
			// Its own copy, with no shadow of its own: no chains.
			alt.TokenFreeAlternate, alt.TokenAlternate = nil, nil
			*slot = &alt
		}
		result = append(result, f)
	}
	// Ordered by the whole key so the output is deterministic across map
	// iterations — the itag-only sort stopped being total the moment one itag
	// could appear more than once.
	slices.SortFunc(result, func(a, b Format) int {
		if c := cmp.Compare(a.Itag, b.Itag); c != 0 {
			return c
		}
		if c := cmp.Compare(a.AudioTrackID, b.AudioTrackID); c != 0 {
			return c
		}
		return cmp.Compare(boolOrder(a.IsDrc), boolOrder(b.IsDrc))
	})
	collapsed := collapseToPreferredRendition(result)
	extractionStateFrom(ctx).noteCollapsedRenditions(len(result) - len(collapsed))
	return collapsed
}

// streamFacts is what any client stated of an audio itag's quality and
// channels, the first statement of each kept. The selector ranks audio by
// the audioQuality ladder and channels (AudioRank), and some clients — the
// tv family's adaptiveFormats — state neither: a stream whose winning copy
// came from one would rank as "tiny" next to another itag whose winner
// stated its quality, so 251 lost to 250. The dedup fills the winner in from
// a copy that stated them. Here Moombox goes beyond upstream: yt-dlp fills
// only a manifest (HLS/DASH) format's quality from the itag's https copies
// (`itag_qualities`, _video.py:3404-3411, 3670); its https formats keep
// their own statement, and since the first client's copy wins its stream_id
// dedup (3510-3513) a tv-won copy ranks as "tiny" there. The fill is
// modelled on itag_qualities and extended to the https copies, because an
// itag's quality and channels are its encode's, the same from every client.
type streamFacts struct {
	quality  string
	channels int
}

// note folds one copy's statements in. Only an audio copy's count: an
// audioQuality on a video format is IsProgressiveFormat's mark of a muxed
// file, which must never spread to the itag's other copies.
func (s streamFacts) note(f *Format) streamFacts {
	if !f.IsAudio() {
		return s
	}
	if s.quality == "" {
		s.quality = f.AudioQuality
	}
	if s.channels == 0 {
		s.channels = f.AudioChannels
	}
	return s
}

// fill gives a format that stated no quality or channels the itag's — only
// ever an audio itag's, since note keeps nothing of a video copy.
func (s streamFacts) fill(f *Format) {
	if f.AudioQuality == "" {
		f.AudioQuality = s.quality
	}
	if f.AudioChannels == 0 {
		f.AudioChannels = s.channels
	}
}

// MergeFormatPool folds extra — formats fetched after the extraction, labelled
// with their client and AuthLevel (the VOD missing_pot re-extract's
// CookielessFormats) — into an already-deduplicated pool and deduplicates the
// union, so a WEB-family winner keeps winning and a token-free copy in extra
// becomes its TokenFreeAlternate. A shadow a pool entry already carries, of
// either kind, goes back in as a candidate of its own: the shadow is part of
// the value, not of the slice, and dedup recomputes every shadow from the
// slice it is handed.
//
// Always a fresh slice: neither input, nor the spare capacity behind pool, is
// written. ctx may carry no extraction state (the worker's does not) — the
// state's methods are nil-safe.
func MergeFormatPool(ctx context.Context, pool, extra []Format) []Format {
	union := make([]Format, 0, 2*len(pool)+len(extra))
	union = append(union, pool...)
	for i := range pool {
		for _, alt := range []*Format{pool[i].TokenFreeAlternate, pool[i].TokenAlternate} {
			if alt != nil {
				union = append(union, *alt)
			}
		}
	}
	union = append(union, extra...)
	return deduplicateFormats(ctx, union)
}

// collapseToPreferredRendition keeps one rendition per itag: an intact one
// ahead of a Damaged one, then the highest audioTrackScore (which already
// ranks a clean rendition above its DRC twin), then the existing
// lowest-auth-level tie-break. streams arrives sorted by the whole 3-part
// key, so the winners come out in ascending itag order — the same order, row
// for row, that the pre-collapse dedup produced for every response without an
// audioTrack or an isDrc flag.
//
// The damage rung leads because the selector's does (selectBestFormatsImpl):
// yt-dlp keeps every track as a format of its own and ranks ie_pref — the
// -10 a damaged one carries (_video.py:3474) — ahead of lang in its default
// sort ('hidden', 'aud_or_vid', 'hasvid', 'ie_pref', 'lang', …,
// utils/_utils.py:5363). So where every original-language copy of an itag is
// encoded short and a dub's is intact, upstream archives the dub. Ranked by
// track alone, the collapse kept the short original under each itag, the
// selector found no intact audio left to put ahead of it, and the archive's
// audio stopped partway. With the same order on both sides, the rendition the
// collapse keeps per itag is the one the selector would take from it.
//
// Video itags are untouched: they carry no track fields, so one itag can only
// hold one stream and the loop hands it straight back.
//
// A kept rendition carries its own shadow with it, of either kind (a shadow
// is part of the Format value), so the collapse needs no shadow logic of its
// own.
func collapseToPreferredRendition(streams []Format) []Format {
	preferred := make(map[int]Format, len(streams))
	order := make([]int, 0, len(streams))
	for _, f := range streams {
		best, seen := preferred[f.Itag]
		if !seen {
			preferred[f.Itag] = f
			order = append(order, f.Itag)
			continue
		}
		if f.Damaged != best.Damaged {
			if !f.Damaged {
				preferred[f.Itag] = f
			}
			continue
		}
		if fScore, bestScore := audioTrackScore(&f), audioTrackScore(&best); fScore != bestScore {
			if fScore > bestScore {
				preferred[f.Itag] = f
			}
			continue
		}
		if authLevelOf(&f) < authLevelOf(&best) {
			preferred[f.Itag] = f
		}
	}

	result := make([]Format, 0, len(order))
	for _, itag := range order {
		result = append(result, preferred[itag])
	}
	return result
}

// boolOrder gives false < true, so the clean rendition sorts before its DRC twin.
func boolOrder(b bool) int {
	if b {
		return 1
	}
	return 0
}

// --- JSON helper functions ---

func getStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func getInt(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	v, ok := m[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}

func getBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

func getNestedMap(m map[string]any, keys ...string) (map[string]any, bool) {
	current := m
	for _, key := range keys {
		if current == nil {
			return nil, false
		}
		next, ok := current[key].(map[string]any)
		if !ok {
			return nil, false
		}
		current = next
	}
	return current, true
}

func getNestedSlice(m map[string]any, keys ...string) ([]any, bool) {
	if len(keys) == 0 {
		return nil, false
	}
	// Navigate to parent
	parent := m
	for _, key := range keys[:len(keys)-1] {
		next, ok := parent[key].(map[string]any)
		if !ok {
			return nil, false
		}
		parent = next
	}
	arr, ok := parent[keys[len(keys)-1]].([]any)
	return arr, ok
}

func getDeepStr(m map[string]any, keys ...string) string {
	if len(keys) == 0 {
		return ""
	}
	parent := m
	for _, key := range keys[:len(keys)-1] {
		next, ok := parent[key].(map[string]any)
		if !ok {
			return ""
		}
		parent = next
	}
	return getStr(parent, keys[len(keys)-1])
}
