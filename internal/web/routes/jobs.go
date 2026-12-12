// Package routes provides HTTP route handlers for the Moombox API.
package routes

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vampiricwulf/Moombox/internal/bgutils/sidecar"
	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/jobfilter"
	"github.com/vampiricwulf/Moombox/internal/jobstate"
	"github.com/vampiricwulf/Moombox/internal/jobverbs"
	"github.com/vampiricwulf/Moombox/internal/notifications"
	"github.com/vampiricwulf/Moombox/internal/twitch"
	"github.com/vampiricwulf/Moombox/internal/utils"
	"github.com/vampiricwulf/Moombox/internal/web"
	"github.com/vampiricwulf/Moombox/internal/worker"
)

// jobWithStaging wraps a Job with computed staging/segment file presence.
type jobWithStaging struct {
	*database.Job
	HasStaging  bool `json:"hasStaging"`
	HasSegments bool `json:"hasSegments"`
	// Asides and KeptChatSidecar describe what a preserved staging directory
	// is still holding — the recordings the engine set aside rather than
	// truncated, and the chat capture keepOnlyChatCapture kept. Never null:
	// the details dialog reads .length off this directly.
	Asides          []worker.Aside `json:"asides"`
	KeptChatSidecar bool           `json:"keptChatSidecar"`
	// UnmuxedParts is worker.HasUnmuxedParts for a Finished job: a split part
	// its finalize could not mux is still in staging, and Mux is offered to
	// recover it. Always false for any other status, whose Mux gate is
	// HasSegments.
	UnmuxedParts bool `json:"unmuxedParts"`
	// MuxGaps names each staged recording a mux could not carry whole — its
	// damaged bytes left out of a repaired copy, or a copy nothing could
	// check against its fragments — with its record's reason
	// (worker.ScanMuxGaps). It is what keeps a Finished job's staging, with
	// no age rule, and the only place that says so once the job's in-memory
	// log is gone. Never null.
	MuxGaps []worker.MuxGap `json:"muxGaps"`
	// GapFill is a live Twitch job's archive-VOD gap-fill (owner decisions
	// D17, PR-R5): while it records, how many missed stretches are fetched;
	// once Finished, pending with its spans and deadline, then filled or kept
	// and why (worker.TwitchGapFillStateOf). Absent for a job that has none.
	GapFill *worker.GapFillState `json:"gapFill,omitempty"`
	// UnusedRootRecording names the recording a Finished job's staging root
	// still holds that the archive was not made from (worker.ScanUnusedRoot,
	// owner ruling R-E1): file name, path and size. It keeps the staging with
	// no age rule, and the details views are the only place that says so once
	// the job's in-memory log is gone. Absent for a job that has none and for
	// every row that is not Finished. On this route only: list rows and
	// WebSocket frames never carry it.
	UnusedRootRecording *worker.UnusedRecording `json:"unusedRootRecording,omitempty"`
	// SetAsideArchives lists the archives a Reinitialize of this job set
	// aside that are still beside where the job writes
	// (worker.ScanSetAsideArchives, owner ruling R2-W1b): name, path and
	// size. Read from the disk, never stored. Never null. On this route only.
	SetAsideArchives []worker.SetAsideArchive `json:"setAsideArchives"`
	// PendingAutoAction is the automatic action the Twitch monitor will take
	// for this row (jobstate.PendingAutoAction, owner ruling R-D2):
	// "auto_mux" once the broadcast is confirmed over, "auto_retry" when it
	// is live again; absent when none. Derived from the row, never stored.
	// The job list and the WebSocket carry the row alone, so the dashboard's
	// rows derive it with utils.js pendingAutoAction, the same table.
	PendingAutoAction jobstate.AutoAction `json:"pendingAutoAction,omitempty"`
}

// enrichJob adds computed staging fields to a job response.
func enrichJob(db *database.Database, job *database.Job, stagingBase, outputDir, outputTemplate string) jobWithStaging {
	report := worker.ScanAsides(stagingBase, job.ID)
	return jobWithStaging{
		Job:             job,
		HasStaging:      worker.HasStagingFiles(stagingBase, job.ID),
		HasSegments:     worker.HasSegmentFiles(stagingBase, job.ID),
		Asides:          report.Groups,
		KeptChatSidecar: report.KeptChatSidecar,
		UnmuxedParts:    jobverbs.MuxNeedsUnmuxedParts(job.Status) && worker.HasUnmuxedParts(db, stagingBase, job.ID),
		MuxGaps:         worker.ScanMuxGaps(stagingBase, job.ID),
		GapFill:         worker.TwitchGapFillStateOf(db, job, stagingBase),

		UnusedRootRecording: worker.ScanUnusedRoot(db, stagingBase, job),
		SetAsideArchives:    worker.ScanSetAsideArchives(job, outputDir, outputTemplate),

		PendingAutoAction: jobstate.PendingAutoAction(job),
	}
}

// YouTubeMetadataFetcher provides YouTube metadata for job creation.
type YouTubeMetadataFetcher interface {
	// FetchMetadata returns basic metadata (title, channel, thumbnail) for a video ID.
	FetchMetadata(ctx context.Context, videoID string) (*YouTubeJobMetadata, error)
}

// YouTubeJobMetadata holds metadata needed for creating a YouTube job.
type YouTubeJobMetadata struct {
	Title        string
	ChannelName  string
	ChannelID    string
	ThumbnailURL string
}

// ErrTwitchChannelNotFound is what a TwitchMetadataFetcher returns (wrapped
// or bare) for a login Twitch says does not exist. The add route answers it
// with a 404 instead of creating a job (G53): a manual add of a typo'd,
// renamed or deleted login used to be accepted as a tw_manual_ job that
// waited at "Waiting for stream..." forever. yt-dlp refuses the same input at
// once with "<channel> does not exist" (twitch.py b77c9304e).
var ErrTwitchChannelNotFound = errors.New("twitch channel not found")

// TwitchMetadataFetcher provides Twitch stream/VOD metadata for job creation.
type TwitchMetadataFetcher interface {
	// FetchStreamMetadata returns metadata for a live Twitch channel.
	// Returns nil if the channel is offline, and ErrTwitchChannelNotFound if
	// the login does not resolve to a Twitch user.
	FetchStreamMetadata(ctx context.Context, login string) (*TwitchJobMetadata, error)
	// FetchVodMetadata returns metadata for a Twitch VOD.
	FetchVodMetadata(ctx context.Context, vodID string) (*TwitchJobMetadata, error)
}

// TwitchClipMetadataFetcher is the clip half of a TwitchMetadataFetcher,
// optional so a fetcher that predates clips (owner decision D26) still
// serves the other kinds: without it a clip job is created with placeholder
// metadata, which the worker's own read of the clip replaces.
type TwitchClipMetadataFetcher interface {
	// FetchClipMetadata returns metadata for a Twitch clip, and
	// twitch.ErrClipUnavailable (wrapped or bare) for a slug Twitch has no
	// clip for.
	FetchClipMetadata(ctx context.Context, slug string) (*TwitchJobMetadata, error)
}

// TwitchJobMetadata holds metadata needed for creating a Twitch job.
type TwitchJobMetadata struct {
	StreamID     string
	Title        string
	ChannelName  string
	ThumbnailURL string
	AvatarURL    string
	StartedAt    string
	GameCategory string
	IsLive       bool
	// ChannelLogin is the channel's login, when the source names one (a
	// clip's broadcaster); "" otherwise.
	ChannelLogin string
}

// filterJobsByAge splits jobs into active vs archived based on the
// hide_finished_age_days config setting, through the one shared predicate
// (jobfilter.ArchiveCutoff + jobfilter.IsArchived) that the WS broadcast
// gate, the cmd/moombox list filter, the TUI list and the Web UI's
// _evaluateArchiveBoundary also classify by. Non-finished jobs are always
// active. The boundary is EXCLUSIVE: a Finished job whose updated_at sits
// exactly on the cutoff stays active. hideAgeDays == 0 archives every
// Finished job whose updated_at is strictly in the past; < 0 never archives.
func filterJobsByAge(jobs []*database.Job, archived bool, store *config.Store) []*database.Job {
	var hideAgeDays float64
	store.Read(func(c *config.MoomboxConfig) {
		hideAgeDays = c.Monitors.HideFinishedAgeDays.Value
	})

	// Negative means never hide finished jobs — they all stay in active view
	if hideAgeDays < 0 {
		if archived {
			return nil
		}
		return jobs
	}

	cutoff := jobfilter.ArchiveCutoff(time.Now(), hideAgeDays)

	var result []*database.Job
	for _, j := range jobs {
		// jobfilter.IsArchived is false for non-Finished rows and for an
		// unparseable updated_at, which is exactly the "treat as active"
		// rule this loop applied by hand.
		if jobfilter.IsArchived(j, cutoff) == archived {
			result = append(result, j)
		}
	}
	return result
}

// effectiveStagingDir is the staging base under the store's lock.
func effectiveStagingDir(store *config.Store) string {
	var dir string
	store.Read(func(c *config.MoomboxConfig) { dir = c.Paths.EffectiveStagingDir() })
	return dir
}

// sendPaginated applies optional offset/limit pagination and writes the response.
// Matches TypeScript validateOffsetPagination: returns 400 for invalid values.
// Each row of the page is sent as worker.ListJob makes it, with hasStaging
// read from stagingBase for a row Resume can be offered on (owner decision
// PE-5, narrowed by owner ruling R-B2) — one directory read per such row of
// the page, not of the whole list.
func sendPaginated(rw http.ResponseWriter, req *http.Request, items []*database.Job, stagingBase string) {
	offsetStr := req.URL.Query().Get("offset")
	limitStr := req.URL.Query().Get("limit")
	hasPagination := offsetStr != "" || limitStr != ""

	offset := 0
	limit := len(items)
	if offsetStr != "" {
		n, err := strconv.Atoi(offsetStr)
		if err != nil || n < 0 {
			jsonError(rw, fmt.Sprintf("Invalid offset parameter (must be >= 0): %s", offsetStr), http.StatusBadRequest)
			return
		}
		offset = n
	}
	if limitStr != "" {
		n, err := strconv.Atoi(limitStr)
		if err != nil || n < 1 || n > 1000 {
			jsonError(rw, fmt.Sprintf("Invalid limit parameter (must be 1-1000): %s", limitStr), http.StatusBadRequest)
			return
		}
		limit = n
	}

	total := len(items)

	if offset > len(items) {
		offset = len(items)
	}
	end := min(offset+limit, len(items))
	paged := items[offset:end]

	// ListJobs answers a non-nil slice, so JSON serializes as [] not null.
	rows := worker.ListJobs(stagingBase, paged)

	if hasPagination {
		jsonResponse(rw, map[string]any{
			"data": rows,
			"pagination": map[string]any{
				"total":   total,
				"offset":  offset,
				"limit":   limit,
				"hasMore": end < total,
			},
		})
	} else {
		jsonResponse(rw, rows)
	}
}

// JobRoutes registers job-related API routes. The Store carries the cfg
// pointer + lock; all read sites here go through store.Read so the
// migration drops the per-route cfgMu plumbing.
func JobRoutes(r chi.Router, db *database.Database, store *config.Store, w *worker.DownloadWorker, rl *web.RateLimiter, twitchFetcher TwitchMetadataFetcher, ytFetcher YouTubeMetadataFetcher, notifier notifications.Sender) {
	// GET /api/jobs
	r.Get("/api/jobs", func(rw http.ResponseWriter, req *http.Request) {
		jobs, err := db.GetAllJobs()
		if err != nil {
			jsonError(rw, "failed to get jobs", http.StatusInternalServerError)
			return
		}

		// Filter out finished jobs older than hide_finished_age_days
		filtered := filterJobsByAge(jobs, false, store)
		sendPaginated(rw, req, filtered, effectiveStagingDir(store))
	})

	// GET /api/jobs/archived — finished jobs older than hide_finished_age_days
	r.Get("/api/jobs/archived", func(rw http.ResponseWriter, req *http.Request) {
		jobs, err := db.GetAllJobs()
		if err != nil {
			jsonError(rw, "failed to get jobs", http.StatusInternalServerError)
			return
		}

		// Get only finished jobs that are older than the age threshold
		archived := filterJobsByAge(jobs, true, store)

		// Sort by updatedAt descending (most recent first)
		slices.SortFunc(archived, func(a, b *database.Job) int {
			if a.UpdatedAt > b.UpdatedAt {
				return -1
			}
			if a.UpdatedAt < b.UpdatedAt {
				return 1
			}
			return 0
		})

		sendPaginated(rw, req, archived, effectiveStagingDir(store))
	})

	// GET /api/jobs/:id
	r.Get("/api/jobs/{id}", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		// Cache headers: always revalidate. Even Finished jobs mutate after
		// completion (watched, resumePosition, chatOffset, trims), so an
		// immutable year-long cache here served stale state to any consumer
		// that didn't explicitly bypass the browser cache. The media and chat
		// file routes revalidate as well (private, no-cache + Last-Modified);
		// /api/jobs/{id}/thumbnail is the only long-lived cache left.
		rw.Header().Set("Cache-Control", "no-cache, must-revalidate")

		var stagingBase, outputDir, outputTemplate string
		store.Read(func(c *config.MoomboxConfig) {
			stagingBase = c.Paths.EffectiveStagingDir()
			outputDir = c.Paths.OutputDirectory
			outputTemplate = c.Downloader.OutputTemplate
		})

		jsonResponse(rw, enrichJob(db, job, stagingBase, outputDir, outputTemplate))
	})

	// GET /api/jobs/:id/video — range-request video streaming
	r.Get("/api/jobs/{id}/video", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		filePath, msg, code := jobVideoPath(job, store)
		if code != 0 {
			jsonError(rw, msg, code)
			return
		}

		ext := strings.ToLower(filepath.Ext(filePath))
		switch ext {
		case ".mp4":
			rw.Header().Set("Content-Type", "video/mp4")
		case ".webm":
			rw.Header().Set("Content-Type", "video/webm")
		case ".ts":
			rw.Header().Set("Content-Type", "video/mp2t")
		case ".mkv":
			rw.Header().Set("Content-Type", "video/x-matroska")
		default:
			rw.Header().Set("Content-Type", "application/octet-stream")
		}

		// Revalidate, never immutable: retry/reinit, incomplete-tail resume and
		// part merges rewrite the file behind the same URL. ServeFile emits
		// Last-Modified and honours If-Modified-Since / Range.
		rw.Header().Set("Cache-Control", "private, no-cache")

		http.ServeFile(rw, req, filePath)
	})

	// GET /api/jobs/:id/thumbnail — serves the locally-stored thumbnail.
	// Returns 404 when the job has no thumbnail_file (the frontend falls
	// back to the remote thumbnailUrl in that case via the img onerror
	// handler in app.js). Audit reports/web.md — owner request: prefer
	// local-stored thumbnails so the dashboard doesn't keep hitting
	// i.ytimg.com / static-cdn.jtvnw.net for assets we already downloaded.
	r.Get("/api/jobs/{id}/thumbnail", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}
		if job.ThumbnailFile == "" {
			jsonError(rw, "no thumbnail file", http.StatusNotFound)
			return
		}

		// outputDir is the containment root the resolved path is checked
		// against below; how ThumbnailFile itself resolves follows.
		outputDir := resolveOutputDir(job, store)

		// ThumbnailFile is stored as filepath.Join(outputDir, basename+ext)
		// at mux time. That can be either absolute (typical when
		// cfg.Paths.OutputDirectory is absolute) or relative (when the
		// config used "./output" or similar). filepath.Abs handles both
		// correctly: absolute paths pass through untouched, relative
		// paths get joined to CWD. The previous IsAbs+Join attempt was
		// double-counting outputDir for the relative case (resulting in
		// `outputDir/outputDir/file.jpg`) and producing 404s that the
		// frontend's onerror handler then misclassified as "fall back to
		// the channel-avatar URL" -- which is what owner saw render as
		// 1:1 letterboxed.
		filePath, err := filepath.Abs(job.ThumbnailFile)
		if err != nil {
			jsonError(rw, "invalid path", http.StatusBadRequest)
			return
		}

		// Path traversal guard against the resolved output dir.
		resolvedPath, ok := validatePathTraversal(filePath, outputDir)
		if !ok {
			jsonError(rw, "access denied", http.StatusForbidden)
			return
		}
		filePath = resolvedPath

		if _, err := os.Stat(filePath); os.IsNotExist(err) {
			jsonError(rw, "thumbnail not found", http.StatusNotFound)
			return
		}

		switch strings.ToLower(filepath.Ext(filePath)) {
		case ".jpg", ".jpeg":
			rw.Header().Set("Content-Type", "image/jpeg")
		case ".png":
			rw.Header().Set("Content-Type", "image/png")
		case ".webp":
			rw.Header().Set("Content-Type", "image/webp")
		default:
			rw.Header().Set("Content-Type", "application/octet-stream")
		}
		// Day-long cache; the file is content-addressable through the
		// job ID — if the thumbnail changes, it's a new file at the
		// same path, but the file mtime change isn't observed here so
		// keep this conservative.
		rw.Header().Set("Cache-Control", "public, max-age=86400")

		http.ServeFile(rw, req, filePath)
	})

	// GET /api/jobs/:id/segments — returns segments for multi-segment jobs
	r.Get("/api/jobs/{id}/segments", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		if _, ok := loadJob(rw, db, jobID); !ok {
			return
		}

		segments, err := db.GetSegments(jobID)
		if err != nil {
			jsonError(rw, "failed to get segments", http.StatusInternalServerError)
			return
		}
		if len(segments) == 0 {
			jsonError(rw, "no segments", http.StatusNotFound)
			return
		}

		// Revalidate, never immutable: part merge and incomplete-tail resume
		// rewrite these rows behind the same URL even for a Finished job —
		// same reasoning as /video (D-6).
		rw.Header().Set("Cache-Control", "private, no-cache")
		jsonResponse(rw, segments)
	})

	// GET /api/jobs/:id/segments/:index/video — serves individual segment video file
	r.Get("/api/jobs/{id}/segments/{index}/video", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		indexStr := chi.URLParam(req, "index")

		segIndex, err := strconv.Atoi(indexStr)
		if err != nil {
			jsonError(rw, "invalid segment index", http.StatusBadRequest)
			return
		}

		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		segments, err := db.GetSegments(jobID)
		if err != nil {
			jsonError(rw, "failed to get segments", http.StatusInternalServerError)
			return
		}

		// Find the segment by index
		var seg *database.Segment
		for i := range segments {
			if segments[i].SegmentIndex == segIndex {
				seg = &segments[i]
				break
			}
		}
		if seg == nil {
			jsonError(rw, "segment not found", http.StatusNotFound)
			return
		}

		if seg.FilePath == "" {
			jsonError(rw, "segment file not available", http.StatusNotFound)
			return
		}

		filePath, err := filepath.Abs(seg.FilePath)
		if err != nil {
			jsonError(rw, "invalid path", http.StatusBadRequest)
			return
		}

		// Path traversal guard: resolve symlinks before prefix check
		outputDir := resolveOutputDir(job, store)
		resolvedPath, ok := validatePathTraversal(filePath, outputDir)
		if !ok {
			jsonError(rw, "access denied", http.StatusForbidden)
			return
		}
		filePath = resolvedPath

		if _, err := os.Stat(filePath); os.IsNotExist(err) {
			jsonError(rw, "segment file not found", http.StatusNotFound)
			return
		}

		rw.Header().Set("Content-Type", "video/mp4")
		// Revalidate, never immutable: retry/reinit, incomplete-tail resume and
		// part merges rewrite the file behind the same URL. ServeFile emits
		// Last-Modified and honours If-Modified-Since / Range.
		rw.Header().Set("Cache-Control", "private, no-cache")
		http.ServeFile(rw, req, filePath)
	})

	// GET /api/jobs/:id/segments/:index/chat — serves one part's chat file.
	// Twitch live recordings roll the chat at every part boundary with offsets
	// rebased to that part's recording start; the player fetches each part and
	// shifts by the part's start offset on the global timeline (T-F1).
	r.Get("/api/jobs/{id}/segments/{index}/chat", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		segIndex, err := strconv.Atoi(chi.URLParam(req, "index"))
		if err != nil {
			jsonError(rw, "invalid segment index", http.StatusBadRequest)
			return
		}
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}
		segments, err := db.GetSegments(jobID)
		if err != nil {
			jsonError(rw, "failed to get segments", http.StatusInternalServerError)
			return
		}
		var seg *database.Segment
		for i := range segments {
			if segments[i].SegmentIndex == segIndex {
				seg = &segments[i]
				break
			}
		}
		if seg == nil || seg.ChatFile == "" {
			jsonError(rw, "no chat for this segment", http.StatusNotFound)
			return
		}
		outputDir := resolveOutputDir(job, store)
		chatPath, err := filepath.Abs(seg.ChatFile)
		if err != nil {
			jsonError(rw, "invalid path", http.StatusBadRequest)
			return
		}
		resolved, ok := validatePathTraversal(chatPath, outputDir)
		if !ok {
			jsonError(rw, "access denied", http.StatusForbidden)
			return
		}
		serveChatJSON(rw, req, resolved)
	})

	// GET /api/jobs/:id/chat
	r.Get("/api/jobs/{id}/chat", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		if job.ChatFilename == "" {
			jsonError(rw, "no chat file", http.StatusNotFound)
			return
		}

		// Resolve chat file path relative to output directory
		outputDir := resolveOutputDir(job, store)

		chatPath, err := filepath.Abs(filepath.Join(outputDir, job.ChatFilename))
		if err != nil {
			jsonError(rw, "invalid path", http.StatusBadRequest)
			return
		}

		// Fallback: if chat not found at outputDir+chatFilename, try deriving
		// from outputFile (which stores the full relative path from CWD).
		if _, err := os.Stat(chatPath); os.IsNotExist(err) && job.OutputFile != "" {
			// Derive chat path from outputFile by replacing the video extension
			base := strings.TrimSuffix(job.OutputFile, filepath.Ext(job.OutputFile))
			alt := base + ".chat.json"
			if absAlt, err2 := filepath.Abs(alt); err2 == nil {
				if _, err3 := os.Stat(absAlt); err3 == nil {
					chatPath = absAlt
				}
			}
		}

		// Path traversal guard: resolve symlinks before prefix check
		resolvedChat, ok := validatePathTraversal(chatPath, outputDir)
		if !ok {
			jsonError(rw, "access denied", http.StatusForbidden)
			return
		}

		serveChatJSON(rw, req, resolvedChat)
	})

	// GET /api/jobs/:id/trims
	r.Get("/api/jobs/{id}/trims", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")

		// Verify job exists (match TS: 404 if not found)
		if _, ok := loadJob(rw, db, jobID); !ok {
			return
		}

		trims, err := db.GetTrimsForJob(jobID)
		if err != nil {
			jsonError(rw, "failed to get trims", http.StatusInternalServerError)
			return
		}
		if trims == nil {
			trims = []database.TrimRecord{}
		}
		jsonResponse(rw, map[string]any{"trims": trims})
	})

	// GET /api/jobs/:id/logs — per-job log buffer
	r.Get("/api/jobs/{id}/logs", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		// The job's in-memory log buffer (written by database.RouteLogToJobs).
		// The open details dialog reads this every second,
		// so a buffer with lines is answered without touching SQLite, as the
		// TUI's O L overlay reads it: the buffer goes with its row
		// (ClearJobLogs), so lines mean the job exists.
		if logs := db.GetJobLogs(jobID); len(logs) > 0 {
			jsonResponse(rw, logs)
			return
		}
		// No lines: 404 for an unknown job, [] for one that has logged nothing.
		if _, ok := loadJob(rw, db, jobID); !ok {
			return
		}
		jsonResponse(rw, []string{})
	})

	// POST /api/jobs — create a new job
	r.With(rl.Middleware).Post("/api/jobs", func(rw http.ResponseWriter, req *http.Request) {
		var body struct {
			URL               string   `json:"url"`
			VideoID           string   `json:"videoId"`
			Platform          string   `json:"platform,omitempty"`
			OutputDirectory   string   `json:"outputDirectory,omitempty"`
			AllowNonStream    bool     `json:"allowNonStream,omitempty"`
			SelectedVideoItag *int     `json:"selectedVideoItag,omitempty"`
			SelectedAudioItag *int     `json:"selectedAudioItag,omitempty"`
			StartTime         *float64 `json:"startTime,omitempty"`
			EndTime           *float64 `json:"endTime,omitempty"`
			TwitchType        string   `json:"twitchType,omitempty"`
			QualityPreference string   `json:"quality_preference,omitempty"`
		}

		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			jsonError(rw, "invalid request body", http.StatusBadRequest)
			return
		}

		// A URL-only post ({"url": ...}, no videoId and no twitchType) of a
		// Twitch URL routes by the one URL table every add path follows
		// (utils.ExtractTwitchTarget), as the dashboard routes the same paste
		// (owner decision FE-5): a VOD becomes its tw_v job, a video list,
		// collection list or collection is queued as a listing, a clip list
		// gets the shared refusal. A channel takes its login below
		// (extractVideoIDFromURL) and a clip its slug, as before. It used to
		// take a channel and a clip only, so a VOD URL was "video ID or URL
		// required" and a listing URL a 400 too.
		if body.VideoID == "" && body.TwitchType == "" && (body.Platform == "" || body.Platform == "twitch") &&
			strings.Contains(strings.ToLower(body.URL), "twitch.tv") {
			if t := utils.ExtractTwitchTarget(body.URL); t != nil {
				switch t.Type {
				case utils.TwitchVOD:
					body.VideoID, body.TwitchType, body.Platform = t.Value, "vod", "twitch"
				case utils.TwitchVideosListing, utils.TwitchCollection:
					body.TwitchType, body.Platform = TwitchListingType, "twitch"
				case utils.TwitchClipsListing:
					jsonError(rw, t.Unsupported(), http.StatusBadRequest)
					return
				}
			}
		}

		// A Twitch channel video list or collection (owner decision D18)
		// queues one VOD job per video rather than making one job.
		if body.Platform == "twitch" && body.TwitchType == TwitchListingType {
			if rule := config.OutputDirOverrideRule(body.OutputDirectory, ""); rule != "" {
				jsonError(rw, "Output directory "+rule, http.StatusBadRequest)
				return
			}
			addTwitchListing(rw, req, db, store, w, twitchFetcher, body.URL,
				body.QualityPreference, body.OutputDirectory)
			return
		}

		videoID := body.VideoID
		if videoID == "" && body.URL != "" {
			videoID = extractVideoIDFromURL(body.URL)
			// A clip URL (owner decision D26) yields its slug, by the same
			// URL table, and says what it is: a caller posting only a URL has
			// no twitchType to send.
			if videoID == "" {
				if t := utils.ExtractTwitchTarget(body.URL); t != nil && t.Type == utils.TwitchClip &&
					strings.Contains(strings.ToLower(body.URL), "twitch.tv") {
					videoID, body.TwitchType = t.Value, "clip"
				}
			}
		}

		if videoID == "" {
			jsonError(rw, "video ID or URL required", http.StatusBadRequest)
			return
		}

		// Cross-field validation
		if body.SelectedVideoItag != nil && body.SelectedAudioItag != nil &&
			*body.SelectedVideoItag == -1 && *body.SelectedAudioItag == -1 {
			jsonError(rw, "cannot skip both video and audio", http.StatusBadRequest)
			return
		}
		// The trim route's rule for the same fields: a range starts at or
		// after the beginning of the video, and an end at or before it
		// selects nothing (a blank start being 0, as both UIs send it).
		if body.StartTime != nil && *body.StartTime < 0 {
			jsonError(rw, "start time must not be negative", http.StatusBadRequest)
			return
		}
		if body.EndTime != nil && *body.EndTime <= 0 {
			jsonError(rw, "end time must be greater than 0", http.StatusBadRequest)
			return
		}
		if body.StartTime != nil && body.EndTime != nil && *body.EndTime <= *body.StartTime {
			jsonError(rw, "end time must be greater than start time", http.StatusBadRequest)
			return
		}
		if rule := config.OutputDirOverrideRule(body.OutputDirectory, ""); rule != "" {
			jsonError(rw, "Output directory "+rule, http.StatusBadRequest)
			return
		}

		// Detect platform from URL or explicit body field
		platform := body.Platform
		if platform == "" {
			platform = "youtube"
			if body.URL != "" && strings.Contains(body.URL, "twitch.tv") {
				platform = "twitch"
			}
		}

		// The ID becomes the job's primary key and its staging directory
		// name, so it gets the same shape check the URL branch above
		// already implies (extractVideoIDFromURL only ever returns these
		// shapes) and that the CLI and the import route apply. A raw
		// `videoId` used to be taken verbatim: a typo was accepted with 201
		// as a job that could never download, and one carrying "/" or ".."
		// named a staging path outside the staging directory.
		switch platform {
		case "youtube":
			if !utils.IsVideoID(videoID) {
				jsonError(rw, "invalid YouTube video ID", http.StatusBadRequest)
				return
			}
		case "twitch":
			if body.TwitchType == "clip" {
				if !utils.ValidTwitchClipSlug(videoID) {
					jsonError(rw, "invalid Twitch clip slug", http.StatusBadRequest)
					return
				}
			} else if !twitchIDRe.MatchString(videoID) {
				jsonError(rw, "invalid Twitch channel name or VOD ID", http.StatusBadRequest)
				return
			}
		default:
			jsonError(rw, "platform must be youtube or twitch", http.StatusBadRequest)
			return
		}

		now := time.Now().UTC().Format(time.RFC3339)

		if platform == "twitch" && twitchFetcher != nil {
			// Twitch job creation — fetch metadata from Twitch API
			login := strings.ToLower(videoID)
			isVod := body.TwitchType == "vod"
			// A clip (owner decision D26): a VOD-style row, the slug kept as
			// sent — it is case-sensitive, unlike a login.
			isClip := body.TwitchType == "clip"

			var (
				jobID           string
				url             string
				title           = login + " — Manual Add"
				channelName     = login
				thumbnailURL    string
				avatarURL       string
				streamStartTime string
				twitchCategory  string
				// What the processing history is told this add was
				// (worker.RecordManualTwitchAdd).
				addKind = worker.ManualTwitchAddWaiting
			)

			if isClip {
				addKind = worker.ManualTwitchAddClip
				jobID = twitch.ClipJobID(videoID)
				url = "https://clips.twitch.tv/" + videoID
				title = "Clip " + videoID + " — Manual Add"
				channelName = "Manual"
				if cf, ok := twitchFetcher.(TwitchClipMetadataFetcher); ok {
					meta, err := cf.FetchClipMetadata(req.Context(), videoID)
					if errors.Is(err, twitch.ErrClipUnavailable) {
						// Twitch answered: no such clip. Any other error
						// still creates the job, whose own read of the clip
						// then says what is wrong (a re-hashed op's message,
						// an outage waited out).
						jsonError(rw, "Twitch clip not found", http.StatusNotFound)
						return
					}
					if err == nil && meta != nil {
						// The fallbacks the job's own read of the clip uses
						// (processTwitchClip), so an answer with no display
						// name or title never names the row " — X".
						channelName = cmp.Or(meta.ChannelName, meta.ChannelLogin, channelName)
						title = channelName + " — " + cmp.Or(strings.TrimSpace(meta.Title), videoID)
						thumbnailURL = meta.ThumbnailURL
						streamStartTime = meta.StartedAt
						twitchCategory = meta.GameCategory
						if meta.ChannelLogin != "" {
							url = "https://www.twitch.tv/" + meta.ChannelLogin + "/clip/" + videoID
						}
					}
				}
			} else if isVod {
				addKind = worker.ManualTwitchAddVOD
				jobID = twitch.VodJobID(login)
				url = "https://www.twitch.tv/videos/" + login
				meta, err := twitchFetcher.FetchVodMetadata(req.Context(), login)
				if err == nil && meta != nil {
					title = meta.ChannelName + " — " + meta.Title
					channelName = meta.ChannelName
					thumbnailURL = meta.ThumbnailURL
					streamStartTime = meta.StartedAt
					twitchCategory = meta.GameCategory
				}
			} else {
				url = "https://www.twitch.tv/" + login
				meta, err := twitchFetcher.FetchStreamMetadata(req.Context(), login)
				if errors.Is(err, ErrTwitchChannelNotFound) {
					// Twitch answered: no such user. Any OTHER error still
					// falls through to the waiting manual job below — a
					// lookup that never got an answer is no verdict on the
					// login, and the wait gives up on its own if Twitch later
					// says the same (waitForTwitchLive).
					jsonError(rw, "Twitch channel not found", http.StatusNotFound)
					return
				}
				if err == nil && meta != nil && meta.IsLive {
					addKind = worker.ManualTwitchAddBroadcast
					jobID = "tw_" + meta.StreamID
					title = meta.ChannelName + " — " + meta.Title
					if meta.Title == "" {
						title = meta.ChannelName + " — Live"
					}
					channelName = meta.ChannelName
					thumbnailURL = meta.ThumbnailURL
					avatarURL = meta.AvatarURL
					streamStartTime = meta.StartedAt
					twitchCategory = meta.GameCategory
				} else {
					// UnixNano instead of UnixMilli: two rapid manual adds
					// within the same millisecond (double-click, script)
					// would otherwise collide on the generated jobID and
					// trip the duplicate-check path.
					jobID = fmt.Sprintf("tw_manual_%s_%d", login, time.Now().UnixNano())
				}
			}

			// Check for duplicate
			if active, _ := db.HasActiveJob(jobID); active {
				jsonError(rw, "job already exists", http.StatusConflict)
				return
			}

			// quality_preference is the one preference every Twitch
			// selection reads, "best" when the dialog named none;
			// twitch_quality stays empty until a capture records a variant.
			job := &database.Job{
				ID:                jobID,
				VideoID:           jobID,
				URL:               url,
				Title:             title,
				ChannelName:       channelName,
				Platform:          "twitch",
				Status:            database.StatusUpcoming,
				ThumbnailURL:      thumbnailURL,
				ChannelAvatarURL:  avatarURL,
				StreamStartTime:   streamStartTime,
				TwitchCategory:    twitchCategory,
				QualityPreference: worker.TwitchJobQualityPreference(body.QualityPreference),
				IsVod:             isVod || isClip,
				ManuallyAdded:     true,
				OutputDirectory:   body.OutputDirectory,
				CreatedAt:         now,
				UpdatedAt:         now,
			}

			added, err := db.AddJob(job)
			if err != nil {
				jsonError(rw, "failed to create job", http.StatusInternalServerError)
				return
			}
			if !added {
				jsonError(rw, "job already exists", http.StatusConflict)
				return
			}
			// A pasted clip, VOD or live broadcast is in the history as a
			// found one is, so the clip sweep, the VOD backlog and the live
			// monitor do not archive it again once its row is deleted
			// (worker.RecordManualTwitchAdd, owner ruling RV-3).
			if err := worker.RecordManualTwitchAdd(db, job, addKind); err != nil {
				slog.Warn("add: could not record the Twitch job in the processing history", "jobID", job.ID, "err", err)
			}
			// Announced before the enqueue (see the YouTube add below).
			if notifier != nil {
				notifier.Send(notifications.JobAdded(worker.NotifyFacts(job)))
			}
			if w != nil {
				w.EnqueueJob(job.ID)
			}
			// Content-Type must be set before the explicit WriteHeader —
			// headers set afterwards are silently dropped for non-gzip
			// clients (jsonResponse's own Set comes too late here).
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusCreated)
			jsonResponse(rw, job)
			return
		}

		// YouTube job creation. The stored URL is always the canonical one for
		// the validated ID, as the Twitch branch above builds its own: a
		// body.URL sent beside a videoId was stored verbatim, unparsed, and
		// both UIs offer it as a link (the TUI's details hyperlink, O C) — so
		// a LAN client could plant a file:// or phishing URL on a real job.
		url := "https://www.youtube.com/watch?v=" + videoID

		// Check for duplicate
		if active, _ := db.HasActiveJob(videoID); active {
			jsonError(rw, "job already exists", http.StatusConflict)
			return
		}

		// Fetch metadata from YouTube (title, channel name) with fallback defaults (match TS)
		title := "Manual Add"
		channelName := "Manual"
		var thumbnailURL string
		if ytFetcher != nil {
			meta, err := ytFetcher.FetchMetadata(req.Context(), videoID)
			if err == nil && meta != nil {
				title = meta.Title
				channelName = meta.ChannelName
				thumbnailURL = meta.ThumbnailURL
			}
		}
		if thumbnailURL == "" {
			thumbnailURL = "https://i.ytimg.com/vi/" + videoID + "/maxresdefault.jpg"
		}

		job := &database.Job{
			ID:                videoID,
			VideoID:           videoID,
			URL:               url,
			Title:             title,
			ChannelName:       channelName,
			ThumbnailURL:      thumbnailURL,
			Status:            database.StatusUpcoming,
			Platform:          platform,
			ManuallyAdded:     true,
			AllowNonStream:    body.AllowNonStream,
			OutputDirectory:   body.OutputDirectory,
			SelectedVideoItag: body.SelectedVideoItag,
			SelectedAudioItag: body.SelectedAudioItag,
			QualityPreference: body.QualityPreference,
			StartTime:         body.StartTime,
			EndTime:           body.EndTime,
			CreatedAt:         now,
			UpdatedAt:         now,
		}

		added, err := db.AddJob(job)
		if err != nil {
			jsonError(rw, "failed to create job", http.StatusInternalServerError)
			return
		}
		if !added {
			jsonError(rw, "job already exists", http.StatusConflict)
			return
		}

		// "Added" is queued BEFORE the worker is handed the job: each target
		// delivers in queue order, and an edit-mode target's "Added" queued
		// behind the worker's first event would edit the message that event
		// created back to "Added" until the next one.
		if notifier != nil {
			facts := worker.NotifyFacts(job)
			if body.SelectedVideoItag != nil {
				facts.VideoFormat = fmt.Sprintf("itag %d", *body.SelectedVideoItag)
				if *body.SelectedVideoItag == -1 {
					facts.VideoFormat = "None (audio only)"
				}
			}
			if body.SelectedAudioItag != nil {
				facts.AudioFormat = fmt.Sprintf("itag %d", *body.SelectedAudioItag)
				if *body.SelectedAudioItag == -1 {
					facts.AudioFormat = "None (video only)"
				}
			}
			if body.StartTime != nil || body.EndTime != nil {
				startSec := 0.0
				if body.StartTime != nil {
					startSec = *body.StartTime
				}
				startMin := int(startSec) / 60
				startS := int(startSec) % 60
				startStr := fmt.Sprintf("%d:%02d", startMin, startS)
				endStr := "end"
				if body.EndTime != nil {
					endMin := int(*body.EndTime) / 60
					endS := int(*body.EndTime) % 60
					endStr = fmt.Sprintf("%d:%02d", endMin, endS)
				}
				rangeValue := startStr + " - " + endStr
				if body.EndTime != nil {
					dur := *body.EndTime - startSec
					durMin := int(dur) / 60
					durS := int(dur) % 60
					rangeValue = fmt.Sprintf("%s (%d:%02d)", rangeValue, durMin, durS)
				}
				facts.TimeRange = rangeValue
			}
			notifier.Send(notifications.JobAdded(facts))
		}

		if w != nil {
			w.EnqueueJob(job.ID)
		}

		// Set before WriteHeader — see the Twitch-create path above.
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusCreated)
		jsonResponse(rw, job)
	})

	// POST /api/jobs/:id/cancel
	r.Post("/api/jobs/{id}/cancel", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		// Only allow cancellation from specific active states (match TypeScript).
		// Queued cancels like Upcoming: the job was never enqueued, so there is
		// no process to stop — the status write to Cancelled IS the cancellation
		// (queue.Cancel is a safe no-op for a never-enqueued job).
		if !jobverbs.Cancellable(job.Status) {
			jsonError(rw, "Job cannot be cancelled in current state", http.StatusBadRequest)
			return
		}

		// When the cancel flagged an actively-processing run, that run's
		// handleCancellation emits the "cancelled" notification — sending
		// here too produced two embeds per cancel of an in-flight job. A
		// cancel applied while an off-queue mux of the job runs is flagged
		// the same way, and that mux announces it at its exit if the row
		// still reads Cancelled (worker.endMuxRun; a finish that re-claimed
		// the row sends "Download Finished" alone, owner ruling R-H2).
		cancelled, workerWillNotify, err := cancelJob(db, w, jobID)
		if err != nil {
			// Its finalize has written the archive: the job ends Finished
			// (owner ruling R-C1), and the reply says so rather than claim a
			// cancel.
			jsonError(rw, err.Error(), http.StatusConflict)
			return
		}
		if !cancelled {
			// The job ended — finished, failed, or was cancelled from the
			// TUI — between the read above and the write, which does not
			// overwrite an outcome. Nothing was cancelled, so say that.
			if now, ok := loadJob(rw, db, jobID); ok {
				jsonError(rw, fmt.Sprintf("Not cancelled — the job is %s now", now.Status), http.StatusConflict)
			}
			return
		}

		if notifier != nil && !workerWillNotify {
			notifier.Send(notifications.JobCancelled(worker.NotifyFacts(job)))
		}

		jsonResponse(rw, map[string]any{"success": true})
	})

	// POST /api/jobs/:id/resume and POST /api/jobs/:id/retry — continue the
	// same recording from its staging files. Retry and Resume are one verb:
	// both continue what the job already recorded, as the worker's automatic
	// re-runs do, and keep what belongs to that recording (an imported chapter
	// list, owner decision CK-1). Neither ever deletes staging; starting over
	// is Reinitialize alone (below). /retry used to be an alias of
	// Reinitialize — it wiped staging — and is now an alias of Resume, so the
	// API's names match the two verbs the UIs offer.
	resume := func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		// A Finished job flagged IncompleteTail is recoverable via the
		// preserved staging + resume sidecar.
		if !jobverbs.ResumableStatus(job.Status, job.IncompleteTail) {
			jsonError(rw, "Job cannot be resumed in current state", http.StatusBadRequest)
			return
		}

		if !jobverbs.ResumeSupported(job.Platform) {
			jsonError(rw, "Resume is only supported for YouTube jobs — use Reinitialize instead", http.StatusBadRequest)
			return
		}

		var stagingBase string
		store.Read(func(c *config.MoomboxConfig) {
			stagingBase = c.Paths.EffectiveStagingDir()
		})

		if !worker.HasStagingFiles(stagingBase, jobID) {
			jsonError(rw, "No staging files found — use Reinitialize instead", http.StatusBadRequest)
			return
		}

		if w != nil {
			if refuseWhileStagingClaimed(rw, w, jobID) {
				return
			}
			if refuseVerbError(rw, resumeJob(w, jobID)) {
				return
			}
		}

		jsonResponse(rw, map[string]any{"success": true})
	}
	r.Post("/api/jobs/{id}/resume", resume)
	r.Post("/api/jobs/{id}/retry", resume)

	// POST /api/jobs/:id/reinitialize — reset job to fresh state and re-enqueue
	r.Post("/api/jobs/{id}/reinitialize", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		if !reinitializable(job.Status) {
			jsonError(rw, "Job cannot be reinitialized in current state", http.StatusBadRequest)
			return
		}

		if w != nil {
			if refuseWhileStagingClaimed(rw, w, jobID) {
				return
			}
			if refuseVerbError(rw, reinitializeJob(w, jobID)) {
				return
			}
		}

		jsonResponse(rw, map[string]any{"success": true})
	})

	// GET /api/jobs/:id/reinitialize/preview — what a Reinitialize would
	// delete (owner decision PR-M1): the set-aside recordings, the recorded
	// parts' files, the staged data and an imported chapter list, counted by
	// worker.PreviewReinitialize. Both UIs name these counts in their confirm
	// before they POST /reinitialize; the route above stays the verb itself,
	// unguarded for scripts as before. allowed says whether the job's status
	// lets it be reinitialized at all (reinitializable, the POST's own gate),
	// so a confirm opened on a row that has since moved on says so instead
	// of offering the button (app.js reinitializeJob).
	r.Get("/api/jobs/{id}/reinitialize/preview", func(rw http.ResponseWriter, req *http.Request) {
		job, ok := loadJob(rw, db, chi.URLParam(req, "id"))
		if !ok {
			return
		}
		var stagingBase string
		store.Read(func(c *config.MoomboxConfig) {
			stagingBase = c.Paths.EffectiveStagingDir()
		})
		allowed := reinitializable(job.Status)
		jsonResponse(rw, struct {
			Allowed bool `json:"allowed"`
			worker.ReinitializePreview
		}{allowed, worker.PreviewReinitialize(db, stagingBase, job)})
	})

	// POST /api/jobs/:id/mux — force-mux from staging files
	r.Post("/api/jobs/{id}/mux", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		var stagingBase string
		store.Read(func(c *config.MoomboxConfig) {
			stagingBase = c.Paths.EffectiveStagingDir()
		})

		switch {
		case !jobverbs.MuxableStatus(job.Status):
			jsonError(rw, "Job cannot be muxed in current state", http.StatusBadRequest)
			return
		case !jobverbs.MuxNeedsUnmuxedParts(job.Status):
			// OK
		case worker.HasUnmuxedParts(db, stagingBase, jobID):
			// A part its finalize could not mux is still in staging — the
			// recovery cleanupStagingAfterMux names when it keeps the dir.
		default:
			jsonError(rw, "Job cannot be muxed in current state", http.StatusBadRequest)
			return
		}

		if !worker.HasSegmentFiles(stagingBase, jobID) {
			jsonError(rw, "No segment files found in staging", http.StatusBadRequest)
			return
		}

		if w != nil {
			if err := muxJob(w, jobID); err != nil {
				// ErrStagingBusy is a conflict, not a fault: a set-aside
				// recovery holds this job's staging, or the job's last run
				// is still stopping, and the operator can simply try again
				// in a moment. So is ErrNotAllowed: the row moved to a status
				// Mux is not offered on since the read above. Error→status mapping only —
				// the status and HasSegmentFiles gates above decide what is
				// muxable.
				// ErrJobNotFound: the row was deleted since the read above,
				// a 404 as refuseVerbError answers it for the reset verbs.
				status := http.StatusInternalServerError
				switch {
				case errors.Is(err, worker.ErrStagingBusy), errors.Is(err, worker.ErrNotAllowed):
					status = http.StatusConflict
				case errors.Is(err, worker.ErrJobNotFound):
					status = http.StatusNotFound
				}
				jsonError(rw, err.Error(), status)
				return
			}
		}

		jsonResponse(rw, map[string]any{"success": true})
	})

	// POST /api/jobs/:id/recover-asides — mux the recordings the engine set
	// aside into their own files beside the archive.
	//
	// Its own verb, registered exactly as /mux is (no loopback gate, no rate
	// limiter). /mux means "mux the recording" and its HasSegmentFiles gate is
	// what makes that true; an aside overlaps the recording from sequence 0
	// and can only ever be a sibling, so widening that gate would change what
	// the Mux button means (spec §5).
	r.Post("/api/jobs/{id}/recover-asides", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}
		if worker.IsActiveJobStatus(job.Status) {
			jsonError(rw, "Job is active; set-aside recovery would race the download", http.StatusConflict)
			return
		}

		var stagingBase string
		store.Read(func(c *config.MoomboxConfig) {
			stagingBase = c.Paths.EffectiveStagingDir()
		})
		if len(worker.ScanAsides(stagingBase, jobID).Groups) == 0 {
			jsonError(rw, "No set-aside recordings in staging", http.StatusConflict)
			return
		}

		if w != nil {
			if err := w.RecoverAsides(jobID); err != nil {
				// The worker re-checks both preconditions (it is also reached
				// from the TUI) and adds the in-flight claim this layer cannot
				// see. All three refusals are 409; anything else is ours.
				status := http.StatusInternalServerError
				if errors.Is(err, worker.ErrRecoveryJobActive) ||
					errors.Is(err, worker.ErrStagingBusy) ||
					errors.Is(err, worker.ErrNoAsides) {
					status = http.StatusConflict
				}
				jsonError(rw, err.Error(), status)
				return
			}
		}

		jsonResponse(rw, map[string]any{"success": true})
	})

	// POST /api/jobs/:id/open-folder — loopback only (match TS: resolve via outputDir + filename)
	r.With(web.LoopbackOnly).Post("/api/jobs/{id}/open-folder", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		var openCfgOutputDir, openCfgStagingDir string
		store.Read(func(c *config.MoomboxConfig) {
			openCfgOutputDir = c.Paths.OutputDirectory
			openCfgStagingDir = c.Paths.EffectiveStagingDir()
		})

		var dir string
		if job.Filename != "" {
			// Resolve path: join output directory + filename, then get parent dir (match TS)
			outputDir := job.OutputDirectory
			if outputDir == "" {
				outputDir = openCfgOutputDir
			}
			filePath, err := filepath.Abs(filepath.Join(outputDir, job.Filename))
			if err != nil {
				jsonError(rw, "invalid file path", http.StatusBadRequest)
				return
			}

			// Path traversal guard: resolve symlinks before prefix check
			resolvedPath, ok := validatePathTraversal(filePath, outputDir)
			if !ok {
				jsonError(rw, "access denied", http.StatusForbidden)
				return
			}

			dir = filepath.Dir(resolvedPath)
			if _, err := os.Stat(dir); err != nil {
				jsonError(rw, "Output folder not found", http.StatusNotFound)
				return
			}
		} else {
			// Fall back to staging directory for active jobs
			stagingDir, err := filepath.Abs(filepath.Join(openCfgStagingDir, job.ID))
			if err != nil {
				jsonError(rw, "invalid staging path", http.StatusBadRequest)
				return
			}
			if _, err := os.Stat(stagingDir); err != nil {
				jsonError(rw, "Staging folder not found", http.StatusNotFound)
				return
			}
			// The same containment check as the output branch: the job ID is
			// a path segment here.
			resolvedStaging, ok := validatePathTraversal(stagingDir, openCfgStagingDir)
			if !ok {
				jsonError(rw, "access denied", http.StatusForbidden)
				return
			}
			dir = resolvedStaging
		}

		// One GOOS switch, shared with every other open-path site: this handler
		// used to name the Windows file manager inline, so on a Linux desktop
		// the button was a silent no-op (WEB-6). StartDetached then hands the
		// child back to the OS the way each platform needs — Windows releases
		// the process handle, which would otherwise leak one per click (audit
		// reports/web.md Q-6), and Unix reaps with Wait, without which every
		// click leaves an xdg-open zombie for the life of the process.
		cmd := web.OpenPathCommand(dir)
		if err := web.StartDetached(cmd); err != nil {
			msg, status := openFolderFailure(cmd, err)
			jsonError(rw, msg, status)
			return
		}

		jsonResponse(rw, map[string]bool{"success": true})
	})

	// DELETE /api/jobs/:id
	r.Delete("/api/jobs/{id}", func(rw http.ResponseWriter, req *http.Request) {
		jobID := chi.URLParam(req, "id")
		job, ok := loadJob(rw, db, jobID)
		if !ok {
			return
		}

		// If the job is in an active state, auto-cancel and wait for the worker
		// to drain before removing the row. Cancel-then-delete is a single
		// user-facing action so the caller does not need to issue two requests.
		if worker.IsActiveJobStatus(job.Status) && w != nil {
			w.CancelJob(jobID)
			if !w.WaitForJobExit(jobID, 5*time.Second) {
				slog.Warn("delete: job did not exit within timeout; removing row anyway", "jobID", jobID)
			}
		}

		if err := db.DeleteJobLeavingHistory(job); err != nil {
			jsonError(rw, "failed to delete job", http.StatusInternalServerError)
			return
		}

		// Clean up per-job logs (match TS: ctx.jobLogs.delete(job.id))
		db.ClearJobLogs(jobID)

		jsonResponse(rw, map[string]any{"success": true})
	})

}

// twitchIDRe is a Twitch login or a numeric VOD ID, at Twitch's
// 25-character login limit.
var twitchIDRe = regexp.MustCompile(`^[a-zA-Z0-9_]{1,25}$`)

// extractVideoIDFromURL reads the ID a URL-only POST /api/jobs names: a
// YouTube video's, by the one parser every add path uses
// (utils.ExtractVideoIDFromURL, which takes no bare ID: an 11-character
// Twitch login is not a video), or a Twitch channel's login.
func extractVideoIDFromURL(url string) string {
	if id := utils.ExtractVideoIDFromURL(url); id != "" {
		return id
	}
	// A Twitch URL yields its login only when it names a CHANNEL, by the one
	// URL table every add path follows (utils.ExtractTwitchTarget). VOD, clip
	// and listing URLs are deliberately NOT taken here, where they would be a
	// channel's job: the add route routes each to its own kind before it
	// gets here (owner decision FE-5). The anchored regex
	// this replaces read /<ch>/v/<id>, /<ch>/schedule?vodID=, /<ch>/videos
	// and /collections/<id> as a channel's live-wait job.
	if strings.Contains(strings.ToLower(url), "twitch.tv") {
		if t := utils.ExtractTwitchTarget(url); t != nil && t.Type == utils.TwitchChannel {
			return t.Value
		}
	}
	return ""
}

// FormatRoutesDeps holds dependencies for format routes.
// limitedBy returns rl's middleware, or a pass-through when rl is nil (a
// test, or a wiring that has no limiter), so a route can opt in with
// r.With(limitedBy(rl)) whatever its caller passed.
func limitedBy(rl *web.RateLimiter) func(http.Handler) http.Handler {
	if rl == nil {
		return func(h http.Handler) http.Handler { return h }
	}
	return rl.Middleware
}

type FormatRoutesDeps struct {
	DB *database.Database
	// RateLimit bounds the route: each call is a YouTube extraction, and an
	// unbounded caller could get the operator's IP rate-limited or
	// bot-flagged, breaking the monitors. Optional.
	RateLimit *web.RateLimiter
	YT        interface {
		GetFormats(ctx context.Context, videoID string) (map[string]any, error)
	}
	// Logger records why an extraction failed; the response carries only
	// a generic line. Optional.
	Logger interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}
}

// FormatRoutes registers format-related API routes.
func FormatRoutes(r chi.Router, deps *FormatRoutesDeps) {
	// GET /api/formats/:videoId
	r.With(web.RefuseCrossSite, limitedBy(deps.RateLimit)).Get("/api/formats/{videoId}", func(rw http.ResponseWriter, req *http.Request) {
		videoID := chi.URLParam(req, "videoId")
		if !utils.IsVideoID(videoID) {
			jsonError(rw, "invalid video ID", http.StatusBadRequest)
			return
		}

		if deps.YT == nil {
			jsonError(rw, "YouTube service not available", http.StatusServiceUnavailable)
			return
		}

		result, err := deps.YT.GetFormats(req.Context(), videoID)
		if err != nil {
			if deps.Logger != nil {
				deps.Logger.Warn("[Formats] Format lookup failed", "videoId", videoID, "err", err)
			}
			jsonError(rw, "failed to get formats", http.StatusInternalServerError)
			return
		}

		jsonResponse(rw, result)
	})
}

// Helper functions

// validatePathTraversal canonicalises both filePath and outputDir (symlinks,
// 8.3 short names, case; a missing file through its deepest existing
// ancestor — utils.CanonicalPath, which keeps a Windows junction as spelled)
// and checks that filePath is inside outputDir. Returns the canonical file
// path on success, or an empty string and false if the check fails.
// Canonicalising one side only turned a legitimate path on a short-named or
// symlinked drive into a "traversal" (403 for a missing file that should
// have been a 404). A junction is the same spelling on both sides, so a file
// is inside when it is named the way the directory is: through the junction,
// or through its target.
func validatePathTraversal(filePath, outputDir string) (string, bool) {
	resolvedOutputDir, err := utils.CanonicalPath(outputDir)
	if err != nil {
		return "", false
	}
	resolvedFile, err := utils.CanonicalPath(filePath)
	if err != nil {
		return "", false
	}
	if !pathStrictlyInside(resolvedFile, resolvedOutputDir) {
		return "", false
	}
	return resolvedFile, true
}

// pathStrictlyInside reports whether file names something below dir, both
// already canonical: dir itself is not inside, and neither is a path that
// leaves it or lies on another volume. It asks filepath.Rel, as the orphan
// sweep's isUnderDirectory does, rather than testing for dir plus a
// separator: a volume root is the one directory whose clean spelling already
// ends in one (`E:\`, `\\nas\share\`, "/"), so the prefix it built (`E:\\`)
// matched no file at all, and an archive given its own drive answered 403 on
// every player, chat and Open Folder request and refused every import.
func pathStrictlyInside(file, dir string) bool {
	rel, err := filepath.Rel(dir, file)
	if err != nil || rel == "." {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// openFolderFailure maps a failed open-folder spawn to the message and status
// the dashboard shows, in jsonError's own argument order.
//
// A host with no file manager on PATH — every headless or minimal Linux
// install, where the command is xdg-open — is not a server fault and is not
// fixed by retrying, so it gets its own answer NAMING the missing program
// rather than the generic 500 the route sent for everything. That message is
// the "clear UI messaging" half of WEB-6: the button now says what is wrong
// instead of doing nothing.
//
// It is a function so the mapping can be asserted without a spawn — reaching
// this arm through the handler would need a real file manager to be missing,
// and reaching the success arm would open a window on the developer's desktop.
func openFolderFailure(cmd *exec.Cmd, err error) (string, int) {
	if errors.Is(err, exec.ErrNotFound) {
		program := "the desktop file manager"
		if len(cmd.Args) > 0 {
			program = cmd.Args[0]
		}
		return "Cannot open the folder: " + program + " is not installed on this host",
			http.StatusNotImplemented
	}
	return "failed to open folder", http.StatusInternalServerError
}

func jsonResponse(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// refuseWhileStagingClaimed answers 409 naming the operation and reports true
// when any operation holds jobID's staging claim (owner ruling R-A2, which
// generalised owner decision PR-M5's chapter-import refusal). During a chapter
// import, Resume and Retry start a run whose finalize writes the archive the
// import's re-mux is about to rename its copy over, and Reinitialize deletes
// the parts and staging beside an archive mid-replace; during a set-aside
// recovery or a Mux, Reinitialize deletes the staging FFmpeg is reading and
// Resume starts a run that writes it. The operator tries again once the
// operation is done; the worker waits out one that starts after this check
// (afterJobExit). The chapter import keeps its own wording.
//
// Not a reset verb's own claim (IsResetVerb): a Resume or Reinitialize holds
// it while its reset runs, and is the job's pending verb all the while, so
// the worker answers — a double-click or a resent request of the same verb
// is a quiet success, a different verb a 409 "<verb> already pending"
// (refuseVerbError) — rather than this calling the click's own reset "busy".
func refuseWhileStagingClaimed(rw http.ResponseWriter, w *worker.DownloadWorker, jobID string) bool {
	op, held := w.StagingClaimHolder(jobID)
	if !held || op.IsResetVerb() {
		return false
	}
	msg := fmt.Sprintf("This job's staging is busy (%s in progress); try again once it is done", op)
	if w.ChapterImportRunning(jobID) {
		msg = "A chapter import is rewriting this job's archive; try again once it is done"
	}
	jsonError(rw, msg, http.StatusConflict)
	return true
}

// refuseVerbError answers a worker verb's refusal and reports true when there
// was one: 409 with the worker's text for ErrResetPending (a different verb
// already waits on the job, owner ruling R-A3 — "reinitialize already
// pending") and for ErrNotAllowed (the row moved, between the route's read
// and the worker's, to a status the verb is not offered on), 404 for ErrJobNotFound (the row went between the route's read
// and the worker's), 500 for anything else. ErrAlreadyPending is no refusal:
// the same verb is already on its way, and a repeat is a quiet success (R-A3).
func refuseVerbError(rw http.ResponseWriter, err error) bool {
	switch {
	case err == nil, errors.Is(err, worker.ErrAlreadyPending):
		return false
	case errors.Is(err, worker.ErrResetPending), errors.Is(err, worker.ErrNotAllowed):
		jsonError(rw, err.Error(), http.StatusConflict)
	case errors.Is(err, worker.ErrJobNotFound):
		jsonError(rw, "job not found", http.StatusNotFound)
	default:
		jsonError(rw, err.Error(), http.StatusInternalServerError)
	}
	return true
}

// resumeJob, reinitializeJob and muxJob are the routes' calls into the worker's
// verbs; variables so a test can answer the refusals a real worker gives only
// mid-wait.
var (
	resumeJob       = func(w *worker.DownloadWorker, jobID string) error { return w.ResumeJob(jobID) }
	reinitializeJob = func(w *worker.DownloadWorker, jobID string) error { return w.ReinitializeJob(jobID) }
	muxJob          = func(w *worker.DownloadWorker, jobID string) error { return w.MuxJob(jobID) }
)

// cancelJob is the cancel route's write: the worker's CancelJob, which also
// stops a run in flight, or with no worker the same conditional write alone.
// Neither writes over a terminal status, and cancelled says whether the job
// was cancelled; workerWillNotify, whether a run was flagged to announce it.
// A variable so a test can land a status change between the route's read
// and the write. err is the worker's refusal of a Cancel that came too late
// (worker.ErrAlreadyFinishing).
var cancelJob = func(db *database.Database, w *worker.DownloadWorker, jobID string) (cancelled, workerWillNotify bool, err error) {
	if w != nil {
		return w.CancelJob(jobID)
	}
	return db.UpdateJobFieldsIfIn(jobID, jobverbs.CancellableStatuses(), map[string]any{
		"status":         database.StatusCancelled,
		"announce_found": false, // as CancelJob clears it
	}), false, nil
}

// loadJob fetches the job a handler acts on, and answers the request itself
// when it cannot: 404 when no such job exists, 500 when the lookup failed.
// GetJob returns (nil, nil) for a missing row and (nil, err) for a failed
// read; folding both into 404 told the dashboard — whose 404 branch means
// "the job is gone" — that every job had vanished whenever the database was
// locked or failing.
func loadJob(rw http.ResponseWriter, db *database.Database, jobID string) (*database.Job, bool) {
	job, err := db.GetJob(jobID)
	if err != nil {
		jsonError(rw, "failed to load job", http.StatusInternalServerError)
		return nil, false
	}
	if job == nil {
		jsonError(rw, "job not found", http.StatusNotFound)
		return nil, false
	}
	return job, true
}

// jobVideoPath resolves a single-file job's archive on disk, the file
// GET /api/jobs/{id}/video serves: Filename under the job's output directory,
// else OutputFile as stored (a full path relative to the working directory),
// behind the same symlink-resolving containment guard. A non-zero code is the
// refusal the video route answers with, and msg its reason. Shared with
// GET /api/jobs/{id}/chapters, so the chapters are read from exactly the file
// the player plays.
func jobVideoPath(job *database.Job, store *config.Store) (path, msg string, code int) {
	if job.Filename == "" && job.OutputFile == "" {
		return "", "no output file", http.StatusNotFound
	}

	// Build file path from output directory + relative filename
	outputDir := resolveOutputDir(job, store)

	filename := job.Filename
	if filename == "" {
		filename = job.OutputFile
	}

	filePath, err := filepath.Abs(filepath.Join(outputDir, filename))
	if err != nil {
		return "", "invalid path", http.StatusBadRequest
	}

	// Fallback: if file not found at outputDir+filename, try outputFile
	// directly (it stores the full relative path from CWD).
	if _, err := os.Stat(filePath); os.IsNotExist(err) && job.OutputFile != "" {
		if alt, err2 := filepath.Abs(job.OutputFile); err2 == nil {
			if _, err3 := os.Stat(alt); err3 == nil {
				filePath = alt
			}
		}
	}

	// Path traversal guard: resolve symlinks before prefix check
	resolvedPath, ok := validatePathTraversal(filePath, outputDir)
	if !ok {
		return "", "access denied", http.StatusForbidden
	}
	filePath = resolvedPath

	// Check file existence before serving (match TS: 404 if file not present)
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		return "", "video file not found", http.StatusNotFound
	}
	return filePath, "", 0
}

// resolveOutputDir resolves the effective output directory for a job's
// files: job.OutputDirectory, else the configured Paths.OutputDirectory,
// else "./output". Shared by every route that serves a file relative to
// the output directory (video, thumbnail, segment video, chat, segment
// chat) so the fallback ladder lives in exactly one place.
func resolveOutputDir(job *database.Job, store *config.Store) string {
	var cfgOutputDir string
	store.Read(func(c *config.MoomboxConfig) {
		cfgOutputDir = c.Paths.OutputDirectory
	})
	outputDir := job.OutputDirectory
	if outputDir == "" {
		outputDir = cfgOutputDir
	}
	if outputDir == "" {
		outputDir = "./output"
	}
	return outputDir
}

// notModifiedSince mirrors net/http's unexported checkIfModifiedSince: it
// reports whether the request's If-Modified-Since header already proves the
// client holds the current version of a resource with the given modtime, so
// a handler can short-circuit to a 304 before doing any file I/O.
func notModifiedSince(req *http.Request, modtime time.Time) bool {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return false
	}
	ims := req.Header.Get("If-Modified-Since")
	if ims == "" || modtime.IsZero() || modtime.Equal(time.Unix(0, 0)) {
		return false
	}
	t, err := http.ParseTime(ims)
	if err != nil {
		return false
	}
	return !modtime.Truncate(time.Second).After(t)
}

// chatJSONWindow is how much of each end of the chat file the completeness
// check reads.
const chatJSONWindow = 512

// chatJSONLooksComplete reports whether the file's first non-whitespace byte is
// '{' and its last non-whitespace byte is '}'.
//
// This replaces a whole-file json.Valid. The only corruption seen in the field
// is TRUNCATION — an interrupted write, a partial flush — and a truncated
// object cannot end in '}'. On a 100 MB VOD chat file the answer now costs
// 1 KB of I/O instead of a 100 MB read plus a full scan, on every player open
// (sweep T2-19).
//
// "Atomic writer" holds for the FULL-FILE writes (write-temp-then-rename) but
// not for the live-append path, which edits in place: AppendChatMessages
// (internal/utils/chatfile.go) does a WriteAt over the old closing bracket and
// truncates afterwards. The conclusion survives anyway, because that payload is
// self-closing ("…]\n}") and always longer than the "]\n}" it overwrites — so
// once the WriteAt lands the file is already a complete document, and a crash
// before or during it leaves either the previous complete document or a tail
// that fails the '}' check here. The residual risk is a file that passes this
// check and still fails to parse; the player's chat load runs inside a try
// (web/public/modules/player.js), so a Response.json() rejection surfaces as a
// "Failed to load chat replay" toast rather than a broken page.
func chatJSONLooksComplete(f *os.File, size int64) bool {
	if size <= 0 {
		return false
	}
	n := min(int64(chatJSONWindow), size)
	head := make([]byte, n)
	if _, err := f.ReadAt(head, 0); err != nil {
		return false
	}
	tail := make([]byte, n)
	if _, err := f.ReadAt(tail, size-n); err != nil {
		return false
	}
	// JSON's whitespace is exactly these four bytes (RFC 8259 §2), so this is
	// a precise trim rather than an approximation of unicode.IsSpace.
	const jsonSpace = " \t\r\n"
	head = bytes.TrimLeft(head, jsonSpace)
	tail = bytes.TrimRight(tail, jsonSpace)
	return len(head) > 0 && head[0] == '{' && len(tail) > 0 && tail[len(tail)-1] == '}'
}

// serveChatJSON stats the chat file at path, short-circuits to a body-less
// 304 when the request's If-Modified-Since already covers it (R15 — this
// MUST happen before the file is opened: on a long VOD the chat file is
// 50-100 MB), then checks it is complete and streams it. Errors map to 404
// when the file is missing and 422 when it can't be opened, stat'd, or fails
// the completeness check — matching the /chat behaviour the segment route was
// cloned from.
func serveChatJSON(rw http.ResponseWriter, req *http.Request, path string) {
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			jsonError(rw, "chat file not found", http.StatusNotFound)
			return
		}
		jsonError(rw, "Chat file is corrupt or unreadable", http.StatusUnprocessableEntity)
		return
	}

	if notModifiedSince(req, fi.ModTime()) {
		rw.Header().Set("Last-Modified", fi.ModTime().UTC().Format(http.TimeFormat))
		rw.Header().Set("Cache-Control", "private, no-cache")
		rw.WriteHeader(http.StatusNotModified)
		return
	}

	f, err := os.Open(path)
	if err != nil {
		jsonError(rw, "Chat file is corrupt or unreadable", http.StatusUnprocessableEntity)
		return
	}
	defer f.Close()

	if !chatJSONLooksComplete(f, fi.Size()) {
		jsonError(rw, "Chat file is corrupt or unreadable", http.StatusUnprocessableEntity)
		return
	}

	// Content-Type is set explicitly rather than left to ServeContent's
	// extension lookup: mime.TypeByExtension reads the Windows registry, which
	// is not ours to trust for the one header the player switches on.
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "private, no-cache")
	// ServeContent streams straight from the file — Range and the conditional
	// headers for free, and no whole-file copy in RAM per request. ReadAt above
	// leaves the file offset untouched, and ServeContent seeks for itself.
	http.ServeContent(rw, req, "chat.json", fi.ModTime(), f)
}

// StatusRouteDeps holds dependencies for the status route.
type StatusRouteDeps struct {
	Version                    string
	StartTime                  time.Time
	GetCookieStatus            func() map[string]any
	GetTwitchAuthStatus        func() map[string]any
	GetAutoCookieReloginNeeded func() any
	GetActivePlatforms         func() map[string]bool
	GetNextFeedCheck           func() int64
	GetNextDecapiCheck         func() int64
	GetNextTwitchCheck         func() int64
	// GetChannelHealth returns per-channel monitor health (last check, last
	// error, consecutive failures) keyed by platform ("youtube"/"twitch").
	GetChannelHealth func() map[string]any
	// GetAdmissionHolds is the backlog scheduler's hold snapshot
	// (worker.DownloadWorker.AdmissionHolds, owner ruling R-D3), sent as the
	// additive admissionHolds field: what the dashboard's Queued rows show in
	// place of a bare "Waiting in queue...", and what turns its disk gauge
	// to "holding". The WebSocket's admission_holds frame pushes each change.
	GetAdmissionHolds func() jobstate.AdmissionHolds
	// GetChannelMonitors is each monitor's health list by platform
	// (monitor.ChannelMonitors), sent as the additive channelMonitors field:
	// what the dashboard's channel list derives its "checks failing" flag
	// from (owner ruling R-H1). channelHealth, the merged list, is unchanged.
	// The WebSocket's channel_monitors frame pushes each change of the flag.
	GetChannelMonitors func() any
	// GetLatencyBackfill is the latency-mode backfill's derived status
	// (worker.DownloadWorker.LatencyBackfillStatus, owner ruling RV-20),
	// served alone at GET /api/latency-backfill: the Settings line beside
	// monitors.latency_backfill reads it when Settings opens, and the
	// WebSocket's latency_backfill frame pushes each change. nil leaves the
	// route unregistered.
	GetLatencyBackfill func() worker.LatencyBackfillStatus
}

// hostUTCOffsetMinutes is the host's zone offset from UTC right now, in
// minutes east: the zone config.ResolveTemplate writes
// ${start_date}/${start_time} in (time.Local — TZ in Docker), which need not
// be the browser's. The dashboard's template examples read it — Settings'
// from /api/status, the first-run wizard's from /api/setup/status, which is
// all a first run fetches — so the date they show is the one a recording
// made today would get.
func hostUTCOffsetMinutes() int {
	_, offset := time.Now().Zone()
	return offset / 60
}

// StatusRoute returns the server status.
func StatusRoute(r chi.Router, deps *StatusRouteDeps) {
	if deps.GetLatencyBackfill != nil {
		r.Get("/api/latency-backfill", func(rw http.ResponseWriter, req *http.Request) {
			jsonResponse(rw, deps.GetLatencyBackfill())
		})
	}
	r.Get("/api/status", func(rw http.ResponseWriter, req *http.Request) {
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)

		resp := map[string]any{
			"status":           "running",
			"uptime":           time.Since(deps.StartTime).Seconds(),
			"timestamp":        time.Now().UTC().Format(time.RFC3339),
			"utcOffsetMinutes": hostUTCOffsetMinutes(),
			"memory": map[string]any{
				"rss":        mem.Sys / 1048576,
				"heapUsed":   mem.HeapAlloc / 1048576,
				"heapTotal":  mem.HeapSys / 1048576,
				"external":   mem.MSpanSys / 1048576,
				"goroutines": runtime.NumGoroutine(),
			},
			"version": deps.Version,
			// The archive import's upload cap, which the dashboard checks a
			// chosen file against before uploading it (POST /api/import).
			"importMaxBytes": maxImportUpload,
		}

		// Update status from shared atomic
		if ui := SharedUpdateInfo.Load(); ui != nil {
			resp["updateAvailable"] = map[string]any{
				"version":          ui.Version,
				"tagName":          ui.TagName,
				"releaseNotes":     ui.ReleaseNotes,
				"releaseNotesHtml": ui.ReleaseNotesHtml,
				"publishedAt":      ui.PublishedAt,
			}
		}

		// Disk status from shared atomic
		if ds := SharedDiskStatus.Load(); ds != nil {
			resp["disk"] = map[string]any{
				"free":      ds.Free,
				"total":     ds.Total,
				"usedPct":   ds.UsedPct,
				"warnLevel": ds.WarnLevel,
			}
		}

		if deps.GetActivePlatforms != nil {
			resp["activePlatforms"] = deps.GetActivePlatforms()
		}
		if deps.GetCookieStatus != nil {
			resp["cookieStatus"] = deps.GetCookieStatus()
		}
		if deps.GetTwitchAuthStatus != nil {
			resp["twitchAuthStatus"] = deps.GetTwitchAuthStatus()
		}
		if deps.GetAutoCookieReloginNeeded != nil {
			resp["autoCookieReloginRequired"] = deps.GetAutoCookieReloginNeeded()
		}
		if deps.GetNextFeedCheck != nil {
			resp["nextFeedCheck"] = deps.GetNextFeedCheck()
		}
		if deps.GetNextDecapiCheck != nil {
			resp["nextDecapiCheck"] = deps.GetNextDecapiCheck()
		}
		if deps.GetNextTwitchCheck != nil {
			resp["nextTwitchCheck"] = deps.GetNextTwitchCheck()
		}
		if deps.GetChannelHealth != nil {
			resp["channelHealth"] = deps.GetChannelHealth()
		}
		if deps.GetAdmissionHolds != nil {
			resp["admissionHolds"] = deps.GetAdmissionHolds()
		}
		if deps.GetChannelMonitors != nil {
			resp["channelMonitors"] = deps.GetChannelMonitors()
		}

		// BotGuard sidecar liveness. ABSENT (not false) when nothing was ever
		// published — that is what `[bgutils] use_sidecar = false` looks like,
		// and a correct config must not paint a warning. Read from the package
		// snapshot rather than a StatusRouteDeps closure for the same reason
		// SharedDiskStatus is read that way: the producer is cmd/moombox and
		// the consumers are both UIs.
		if h, ok := sidecar.CurrentHealth(); ok {
			resp["botguardSidecar"] = map[string]any{
				"healthy":  h.Healthy,
				"reason":   h.Reason,
				"restarts": h.Restarts,
			}
		}

		jsonResponse(rw, resp)
	})
}

// LogRoutes registers log-related API routes.
func LogRoutes(r chi.Router, getRecentLogs func() []string) {
	// logRouteMaxLines caps the number of log lines any single call to
	// GET /api/logs may return. The backing ring buffer can be larger
	// (or a different implementation might not cap at all), but emitting
	// thousands of lines in one JSON response to a low-bandwidth client
	// would stall the response pipeline. 500 comfortably covers the
	// recent-events UX the frontend needs.
	const logRouteMaxLines = 500
	r.Get("/api/logs", func(rw http.ResponseWriter, req *http.Request) {
		logs := getRecentLogs()
		if len(logs) > logRouteMaxLines {
			logs = logs[len(logs)-logRouteMaxLines:]
		}
		jsonResponse(rw, logs)
	})
}

// restartDelay is how long the restart endpoint waits after answering before
// it calls onRestart, so the response reaches the browser ahead of the
// shutdown. A var for the test that drives the route, which has no browser to
// wait for; production never assigns it.
var restartDelay = 500 * time.Millisecond

// RestartRoute registers the restart endpoint. The onRestart callback is
// invoked after the HTTP response is sent; it triggers graceful shutdown and
// a launcher respawn.
//
// Unlike /api/update/apply (which is deliberately loopback-only because
// replacing the binary is higher-impact), restart only relaunches the SAME
// binary, so it is intentionally NOT loopback-gated: it relies on the standard
// middleware stack — IPGateMiddleware (network_access), CSRFMiddleware
// (Origin/Referer or internal token) and AuthMiddleware (session for external
// clients). That makes restart available to any connection the operator has
// already chosen to allow — local, LAN, or authenticated external — i.e.
// "based on whatever we allow access to."
func RestartRoute(r chi.Router, onRestart func()) {
	delay := restartDelay
	r.Post("/api/restart", func(rw http.ResponseWriter, req *http.Request) {
		jsonResponse(rw, map[string]any{"success": true, "message": "Restarting..."})

		go func() {
			defer func() {
				if r := recover(); r != nil {
					reportPanic("restart handler", r)
				}
			}()
			time.Sleep(delay)
			if onRestart != nil {
				onRestart()
			}
		}()
	})
}

// reinitializable is the status gate of POST /api/jobs/{id}/reinitialize, and
// the preview route's allowed: one list, so the two cannot disagree. A job
// that is running, queued or Finished is not reset under its run or over its
// archive.
func reinitializable(status database.JobStatus) bool { return jobverbs.ReinitializableStatus(status) }
