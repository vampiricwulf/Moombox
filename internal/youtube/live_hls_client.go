package youtube

import (
	"context"

	"github.com/vampiricwulf/Moombox/internal/constants"
)

// addLiveHLSClient is finishExtraction's live step, yt-dlp 1cc573c4f
// (#18251, "Try to get muxed m3u8 formats for livestreams"): once any player
// response of the extraction says the video is live (isLive, or the
// microformat's isLiveNow), upstream asks one more client for its HLS
// formats — android when no session is signed in, mweb when one is and a JS
// runtime can solve its player. Its default clients can leave a live stream
// with split adaptive formats alone, or, signed in, with none at all (#16862,
// #17486).
//
// Here the two cascades stand for the two cases: the public one asks
// android, the authenticated one mweb (not while no player JS challenge can
// be solved, extractionState.jsLess — upstream's is_jsc_enabled). The answer
// is taken for its HLS master, which becomes the extraction's, under its
// client's label and pre-roll instant like any adopted manifest. mweb's
// formats join the pool behind every other client's (AuthLevelMWeb), a
// web-family copy like any other. android's https and DASH formats do not:
// their GVS token policy is required-unless-player-token, for a client no
// provider here mints for, and upstream skips them as missing a token; its
// HLS policy is recommended only, so the master rides bare (GvsTokenRequired
// answers false for "android").
//
// Narrower than upstream in one respect: the client is asked only while the
// extraction holds no HLS master. Upstream pools every client's HLS formats
// and lets the format sort choose; an extraction here carries one master, so
// a second would be fetched and dropped — on every refresh of a live capture,
// which re-extracts on each stall, quality check and credential renewal.
//
// The extra call is not in the mismatch tally: the extraction's verdicts
// were reached before it, and a client appended for its formats alone must
// not turn a stream the cascade answered into an IP block or an exhaustion.
func (p *PlayerAPI) addLiveHLSClient(ctx context.Context, info *VideoInfo, wp *WatchPageResult, videoID string) {
	st := extractionStateFrom(ctx)
	if info == nil || st == nil || !st.sawLive.Load() || info.HlsManifestURL != "" {
		return
	}
	var (
		answer *VideoInfo
		err    error
		label  string
	)
	if wp != nil && wp.Credentialed {
		if st.jsLess() {
			return
		}
		label = "mweb"
		answer, err = p.fetchWithClient(ctx, videoID, constants.MWebClient, wp.Ytcfg, p.extractSTS(ctx, wp.Ytcfg))
	} else {
		label = "android"
		vd := ""
		if wp != nil && wp.Ytcfg != nil {
			vd = wp.Ytcfg.VisitorData
		}
		answer, err = p.fetchWithCookielessClient(ctx, videoID, vd, constants.AndroidClient)
	}
	if err != nil || answer == nil {
		p.logger.Debug("[PlayerApi] live HLS client failed", "videoID", videoID, "client", label, "error", errText(err))
		return
	}
	stampManifestSources(answer, label)
	p.logger.Debug("[PlayerApi] live HLS client result",
		"client", label,
		"formats", len(answer.Formats),
		"hlsManifestUrl", answer.HlsManifestURL != "",
		"streamStatus", answer.StreamStatus,
		"playability", string(answer.PlayabilityError))
	if label == "mweb" && len(answer.Formats) > 0 {
		var extra []Format
		collectFormats(&extra, answer.Formats, label, AuthLevelMWeb)
		info.Formats = MergeFormatPool(ctx, info.Formats, extra)
		info.FormatDiag.DRMSkipped, info.FormatDiag.CollapsedRenditions = st.poolCounts()
	}
	if answer.PlayabilityError != PlayabilityOK || answer.HlsManifestURL == "" {
		return
	}
	p.logger.Info("[PlayerApi] Got HLS manifest URL from the live HLS client", "videoID", videoID, "client", label)
	info.HlsManifestURL, info.HlsManifestSource, info.HlsManifestAvailableAt = answer.HlsManifestURL, label, answer.HlsManifestAvailableAt
	info.HlsManifestPlayerURL = answer.HlsManifestPlayerURL
}
