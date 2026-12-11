/**
 * Job Details Controller — the details dialog: render, live updates, action
 * buttons and per-job logs
 */
import { cookieRetry, cookieRetryText, canResumeJob, streamUrl, isImportPlaceholderId, serverErrorMessage, liveEdgeText, gapFillText, latencyText, setAsideArchiveText, unusedRecordingText, pendingAutoAction, pendingAutoActionText, isAwaitingProcessing, CANCEL_STATUSES, REINIT_STATUSES, MUX_STATUSES, MUX_PARTS_STATUSES, DELETE_STATUSES, TRIM_STATUSES, chatStatusVariant } from "./utils.js";

/**
 * The most often a running capture's gap-fill progress is read for one job
 * and status: GET /api/jobs/{id} reads staging off the disk, and the dialog
 * is updated many times a second. The TUI's twin is gapFillAskInterval
 * (internal/tui/app_update.go).
 */
const GAP_FILL_REASK_MS = 10_000;

/** A running trim's progress as the whole percentage its bar shows. */
function trimPercent(progress) {
  const n = Number(progress);
  return Number.isFinite(n) ? Math.max(0, Math.min(100, Math.floor(n))) : 0;
}

/**
 * Stamp a GET /api/jobs/{id} answer with the status its staging facts were
 * computed under (factsStatus), for a caller that caches the whole answer as
 * the job. The facts and the status come from the same answer, so they agree
 * here; a later status change makes them stale, and the open dialog asks
 * again (_refreshFactsOnStatusChange). An unstamped answer would read as
 * current for ever. Returns the job.
 */
export function stampFactsStatus(job) {
  if (job && typeof job === "object") job.factsStatus = job.status;
  return job;
}

// The details row of a Finished job whose archive has no audio stream although
// the stream advertised sound (jobs.missing_audio); the TUI's details pane
// says the same on its Audio line (tui.MissingAudioText).
const MISSING_AUDIO_ROW = '<span class="details-label"></span><span class="details-value" data-field="missing-audio"><sl-badge variant="warning" title="The archive has no audio stream, though the stream advertised sound">No audio</sl-badge></span>';

/** How often the open details dialog re-reads its Job Log, as the TUI's O L overlay does. */
const JOB_LOG_POLL_MS = 1000;
// How long one poll may stay unanswered before it is given up.
const JOB_LOG_POLL_DEADLINE_MS = 10000;

export class JobDetailsController {
  constructor(app) {
    this.app = app;
    // The Job Log's re-read timer; set only while the dialog is open.
    this._jobLogsTimer = null;
    // The job whose lines the Job Log box holds (null: none, "Loading logs...").
    this._logsShownFor = null;
  }

  /** Wire up the details dialog: action buttons, dismissal cleanup, delegated clicks. */
  bind() {
    // Details dialog buttons
    document
      .getElementById("details-open-url-btn")
      .addEventListener("click", () => this.app.openJobUrl());
    document
      .getElementById("details-open-folder-btn")
      .addEventListener("click", () => this.app.openJobFolder());
    document
      .getElementById("details-play-btn")
      .addEventListener("click", () => this.app.openInPlayer());
    document
      .getElementById("details-trim-btn")
      .addEventListener("click", () => {
        const job = this.app.jobs.find(j => j.id === this.app.selectedJobId)
          || this.app.archivedJobs.find(j => j.id === this.app.selectedJobId);
        if (job) this.app.openTrimDialog(job);
      });
    document
      .getElementById("details-cancel-btn")
      .addEventListener("click", () => this.app.cancelJob());
    document
      .getElementById("details-resume-btn")
      .addEventListener("click", () => this.app.resumeJob());
    document
      .getElementById("details-reinit-btn")
      .addEventListener("click", () => this.app.reinitializeJob());
    document
      .getElementById("details-mux-btn")
      .addEventListener("click", () => this.app.muxJob());
    document
      .getElementById("details-delete-btn")
      .addEventListener("click", () => this.app.deleteJob());

    // Clear selected job and release embedded iframes when details dialog is
    // dismissed (Escape, overlay click, or close button) to stop unnecessary
    // updateJobDetails calls and prevent background iframe resource usage.
    document.getElementById("details-dialog").addEventListener("sl-after-hide", () => {
      // Guard: if showJobDetails() was called between the hide start and this
      // callback, the dialog is already re-opening for a new job. Don't clear.
      const dlg = document.getElementById("details-dialog");
      if (dlg.open) return;
      this._stopJobLogPolling();
      this._logsShownFor = null;
      this.app.selectedJobId = null;
      // Clear content to stop YouTube/Twitch iframe embeds from running in background
      const content = document.getElementById("job-details-content");
      if (content) content.innerHTML = "";
    });

    // Copy buttons in details dialog (event delegation via data-copy attribute)
    document.getElementById("details-dialog").addEventListener("click", (e) => {
      const copyBtn = e.target.closest("[data-copy]");
      if (copyBtn) {
        this.app.copyTextToClipboard(copyBtn.dataset.copy);
      }
    });

    // Event delegation for trim delete buttons and watch actions (avoids inline onclick)
    const detailsContent = document.getElementById("job-details-content");
    if (detailsContent) {
      detailsContent.addEventListener("click", async (e) => {
        const btn = e.target.closest("[data-delete-trim]");
        if (btn) {
          e.stopPropagation();
          this.app.deleteTrim(btn.dataset.jobId, btn.dataset.trimId);
          return;
        }
        const stopBtn = e.target.closest("[data-stop-trim]");
        if (stopBtn) {
          e.stopPropagation();
          this.app.stopTrim(stopBtn.dataset.jobId, stopBtn.dataset.trimId);
          return;
        }
        if (e.target.closest("#details-mark-watched")) {
          await this._setWatched(true);
          return;
        }
        if (e.target.closest("#details-mark-unwatched")) {
          await this._setWatched(false);
          return;
        }
        const recoverBtn = e.target.closest("#details-recover-asides-btn");
        if (recoverBtn) {
          // Disable before the await: the server's in-flight claim refuses a
          // second recovery with a 409, but the button must not invite one.
          recoverBtn.loading = true;
          recoverBtn.disabled = true;
          const started = await this.app.recoverAsides(this.app.selectedJobId);
          recoverBtn.loading = false;
          // Only a refusal gives the button back — a running recovery ends
          // with the asides gone, and the next render drops the section.
          if (!started) recoverBtn.disabled = false;
          return;
        }
      });
    }
  }

  /**
   * The dialog's Mark Watched / Mark Unwatched buttons. The route answers
   * with the updated row, and that answer is the only refresh this tab is
   * owed: the hub never broadcasts a job_update for an archived Finished row
   * (cmd/moombox/monitor_callbacks.go gates on jobfilter.IsArchivedAt), so
   * with hide_finished_age_days = 0 nothing arrived and the pill, the buttons
   * and the card's eye stayed as they were until the dialog was reopened.
   */
  async _setWatched(watched) {
    const jobId = this.app.selectedJobId;
    const failed = `Failed to mark ${watched ? "watched" : "unwatched"}`;
    let res;
    try {
      res = await fetch(`/api/jobs/${jobId}/watched`, { method: watched ? "POST" : "DELETE" });
    } catch (e) {
      this.app.showToast(`${failed}: ${e.message}`, "danger");
      return;
    }
    if (!res.ok) {
      this.app.showToast(`${failed}: ${await serverErrorMessage(res)}`, "danger");
      return;
    }
    const updated = await res.json().catch(() => null);
    if (updated?.id) this._applyUpdatedJob(updated);
  }

  /**
   * Apply a row the server handed back from a write to whichever list holds
   * it, to its card, and to the dialog when it is the selected job. A raw DB
   * row, like every WS payload, so the client-computed staging fields are
   * carried forward the way the job_update handler carries them.
   */
  _applyUpdatedJob(updated) {
    const activeIndex = this.app.jobs.findIndex(j => j.id === updated.id);
    const list = activeIndex !== -1 ? this.app.jobs : this.app.archivedJobs;
    const index = activeIndex !== -1 ? activeIndex : this.app.archivedJobs.findIndex(j => j.id === updated.id);
    if (index !== -1) {
      this._preserveStagingFields([list[index]], [updated]);
      list[index] = updated;
      this.app.updateJobCard(updated);
    }
    if (this.app.selectedJobId === updated.id) this.updateJobDetails(updated);
  }

  showJobDetails(job) {
    this.app.selectedJobId = job.id;
    // A fresh open asks for the facts itself; the per-status refetch
    // (_refreshFactsOnStatusChange) starts over for it.
    this._factsAskedFor = null;
    // A fresh open starts its Job Log over, on the newest line.
    this._logsShownFor = null;
    this.renderJobDetails(job);
    this.loadJobLogs(job.id);
    this._startJobLogPolling();
    document.getElementById("details-dialog").show();
    this._fetchStagingFields(job.id);
  }

  /**
   * Fetch the enriched job (GET /api/jobs/{id}) to seed hasStaging/hasSegments.
   * Every payload that populates this.app.jobs (WS initial_state/jobs_update/
   * job_update, /api/jobs/archived) is a DB row WITHOUT these computed
   * fields — but hasStaging, which a row Resume can be offered on carries
   * (worker.ListJob) —
   * so the Resume/Mux buttons in the details dialog would never appear
   * without this. _preserveStagingFields keeps them alive across
   * subsequent WS updates. Failures are silent — buttons just stay hidden.
   * Resolves false when no answer arrived (a non-ok status or a network
   * error), so the per-status refetch can ask again.
   * @returns {Promise<boolean>}
   */
  async _fetchStagingFields(jobId) {
    this._stampStagingAsk(jobId);
    try {
      const response = await fetch(`/api/jobs/${encodeURIComponent(jobId)}`, { cache: "no-store" });
      if (!response.ok) return false;
      const enriched = await response.json();
      // Look the job up again — a jobs_update may have replaced the array
      // (and the object) while the fetch was in flight.
      const job = this.app.jobs.find((j) => j.id === jobId) ||
        this.app.archivedJobs.find((j) => j.id === jobId);
      if (!job) return true;
      const cardShape = this.app._cardShape(job);
      job.hasStaging = enriched.hasStaging;
      job.hasSegments = enriched.hasSegments;
      job.asides = Array.isArray(enriched.asides) ? enriched.asides : [];
      job.keptChatSidecar = !!enriched.keptChatSidecar;
      job.unmuxedParts = !!enriched.unmuxedParts;
      job.muxGaps = Array.isArray(enriched.muxGaps) ? enriched.muxGaps : [];
      // The gap-fill state is computed too (worker.TwitchGapFillStateOf):
      // null, not absent, for a job with none, so _preserveStagingFields
      // does not carry an earlier answer over it.
      job.gapFill = enriched.gapFill || null;
      // The kept recording the archive was not made from
      // (worker.ScanUnusedRoot): null, not absent, for the same reason.
      job.unusedRootRecording = enriched.unusedRootRecording || null;
      // The archives a Reinitialize set aside (worker.ScanSetAsideArchives).
      job.setAsideArchives = Array.isArray(enriched.setAsideArchives) ? enriched.setAsideArchives : [];
      // The status the facts above were computed under (the server's, from
      // the same answer): a status change after it makes them stale.
      job.factsStatus = enriched.status;
      // The row shows Resume only over known staging: redraw the card if the
      // answer changed that, instead of leaving it to the next list rebuild.
      this.app._reshapeJobCard(job, cardShape);
      // Re-evaluate button visibility if the dialog is still on this job
      if (this.app.selectedJobId === jobId && document.getElementById("details-dialog").open) {
        const content = document.getElementById("job-details-content");
        if (content) this.syncTextRow(content, "gap-fill", "Gap-fill:", gapFillText(job));
        // A drawn section the answer no longer supports (a Reinitialize
        // deleted the asides) needs the rebuild as much as a new one does.
        const shown = !!content?.querySelector("#details-asides-section, #details-mux-gaps-section, #details-unused-recording-section, #details-set-aside-archives-section");
        if (job.asides.length > 0 || job.muxGaps.length > 0 || job.unusedRootRecording || job.setAsideArchives.length > 0 || shown) {
          // The sections are part of the rendered body, not static elements,
          // so they can only appear on a rebuild. Rare by construction: only a
          // job that restarted mid-stream has asides at all, and only one
          // whose staged recording had a damaged fragment has a mux gap.
          this.renderJobDetails(job);
          this.loadJobLogs(jobId);
        } else {
          this.updateDetailsButtons(job);
        }
        this._refreshFactsOnStatusChange(job);
      }
      return true;
    } catch {
      /* network blip — buttons stay hidden, same as before the fetch */
      return false;
    }
  }

  /**
   * syncTextRow keeps one conditional text row of the details body in step
   * with text: created (above the Type row, where the incomplete-tail badge
   * goes) when text appears, patched when it changes, removed when it is "".
   */
  syncTextRow(content, field, label, text) {
    const value = content.querySelector(`[data-field="${field}"]`);
    if (!text) {
      value?.closest(".details-row")?.remove();
      return;
    }
    if (value) {
      if (value.textContent !== text) value.textContent = text;
      return;
    }
    let typeRow = null;
    for (const row of content.querySelectorAll(".details-row")) {
      const l = row.querySelector(".details-label");
      if (l && l.textContent === "Type:") { typeRow = row; break; }
    }
    if (!typeRow) return;
    const newRow = document.createElement("div");
    newRow.className = "details-row";
    const labelEl = document.createElement("span");
    labelEl.className = "details-label";
    labelEl.textContent = label;
    const valueEl = document.createElement("span");
    valueEl.className = "details-value";
    valueEl.dataset.field = field;
    valueEl.textContent = text;
    newRow.append(labelEl, valueEl);
    typeRow.parentNode.insertBefore(newRow, typeRow);
  }

  // Update job details without rebuilding logs section
  updateJobDetails(job) {
    const content = document.getElementById("job-details-content");
    if (!content) return;
    // A status change of the open job makes its staging facts stale: ask
    // again (once per status), ahead of the status-change rebuild below.
    this._refreshFactsOnStatusChange(job);

    // If status changed, rebuild the details to refresh structural elements
    // (segment rows, embed, buttons) that depend on status.
    const statusBadge = content.querySelector(".status");
    const currentStatus = statusBadge?.textContent;
    if (currentStatus && currentStatus !== this.app.displayStatus(job.status)) {
      this.renderJobDetails(job);
      this.loadJobLogs(job.id);
      return;
    }

    // If watch state changed, rebuild to refresh pill and action buttons
    const watchPill = content.querySelector(".watch-pill");
    const watchedNow = !!job.watched;
    const hadWatchPill = !!watchPill;
    const watchPillStale = watchedNow !== (watchPill?.classList.contains("watched") ?? false)
      || (!watchedNow && (job.resumePosition != null) !== (watchPill?.classList.contains("in-progress") ?? false))
      || (watchedNow && !hadWatchPill) || (!watchedNow && !job.resumePosition && hadWatchPill);
    if (watchPillStale) {
      this.renderJobDetails(job);
      this.loadJobLogs(job.id);
      return;
    }

    // Update status badge. Every write below is diffed first: this method runs
    // on the ~60 Hz job_progress path, and re-assigning an identical string
    // still dirties layout (the pattern app.js established). Sweep T2-21.
    if (statusBadge) {
      const statusClass = `status ${job.status.toLowerCase().replace("?", "")}`;
      if (statusBadge.className !== statusClass) statusBadge.className = statusClass;
      const statusText = this.app.displayStatus(job.status);
      if (statusBadge.textContent !== statusText) statusBadge.textContent = statusText;
    }

    // Update title and channel (can change for live streams mid-broadcast)
    const rows = content.querySelectorAll(".details-row");
    for (const row of rows) {
      const label = row.querySelector(".details-label");
      if (!label) continue;
      const labelText = label.textContent;
      const valueEl = row.querySelector(".details-value");
      if (!valueEl) continue;
      if (labelText === "Title:") {
        if (valueEl.textContent !== job.title) valueEl.textContent = job.title;
      } else if (labelText === "Channel:") {
        if (valueEl.textContent !== job.channelName) valueEl.textContent = job.channelName;
      } else if (labelText === "Category:" && job.twitchCategory) {
        if (valueEl.textContent !== job.twitchCategory) valueEl.textContent = job.twitchCategory;
      }
    }

    // Update progress text
    const progressRow = content.querySelector('[data-field="progress"]');
    if (progressRow) {
      const progressText = this.app.formatProgress(job);
      if (progressRow.textContent !== progressText) progressRow.textContent = progressText;
    }

    // Update segment counts
    const segField = content.querySelector('[data-field="segments"]');
    if (segField && (job.lastVideoSeq || job.lastAudioSeq)) {
      const isTwitchSeg = job.platform === "twitch";
      const vCurrent = job.lastVideoSeq || 0;
      const aCurrent = job.lastAudioSeq || 0;
      const vTotal = job.totalVideoSeq;
      const aTotal = job.totalAudioSeq;
      const vDisplay = vTotal ? `${vCurrent}/${vTotal}` : vCurrent;
      const aDisplay = aTotal ? `${aCurrent}/${aTotal}` : aCurrent;
      const segText = isTwitchSeg ? vDisplay : `V: ${vDisplay} | A: ${aDisplay}`;
      if (segField.textContent !== segText) segField.textContent = segText;
    }

    // Update chat status
    const chatField = content.querySelector('[data-field="chat"]');
    if (chatField && job.chatStatus) {
      const badge = chatField.querySelector("sl-badge");
      if (badge) {
        const variant = chatStatusVariant(job.chatStatus);
        if (badge.variant !== variant) badge.variant = variant;
        if (badge.textContent !== job.chatStatus) badge.textContent = job.chatStatus;
      }
      // Update message count — text node after the badge.
      //
      // toLocaleString is an Intl format, and this runs on every job_progress
      // frame (~60 Hz per active job) while the count moves once per chat
      // flush — so the STRING is rebuilt only when the source number changes,
      // the same way the updated row's title is gated on data-timestamp below.
      // The last count is stashed on the field itself; dataset values are
      // strings, so the comparison is against the String form.
      const countKey = job.totalChatMessages ? String(job.totalChatMessages) : "";
      if (chatField.dataset.chatCount !== countKey) {
        chatField.dataset.chatCount = countKey;
        const existingText = badge && badge.nextSibling && badge.nextSibling.nodeType === Node.TEXT_NODE
          ? badge.nextSibling : null;
        const countText = countKey ? ` (${job.totalChatMessages.toLocaleString()} messages)` : "";
        if (existingText) {
          if (existingText.textContent !== countText) existingText.textContent = countText;
        } else if (countText) {
          chatField.appendChild(document.createTextNode(countText));
        }
      }
    }

    // Update incomplete-tail badge — its presence is conditional (job.status ===
    // "Finished" && job.incompleteTail), like the error div below, so it needs
    // create/remove handling rather than a plain value patch.
    const incompleteTailValue = content.querySelector('[data-field="incomplete-tail"]');
    const shouldShowIncompleteTail = job.status === "Finished" && job.incompleteTail;
    if (shouldShowIncompleteTail && !incompleteTailValue) {
      let typeRow = null;
      for (const row of content.querySelectorAll(".details-row")) {
        const label = row.querySelector(".details-label");
        if (label && label.textContent === "Type:") { typeRow = row; break; }
      }
      if (typeRow) {
        const newRow = document.createElement("div");
        newRow.className = "details-row";
        newRow.innerHTML = '<span class="details-label"></span><span class="details-value" data-field="incomplete-tail"><sl-badge variant="warning">Incomplete tail</sl-badge></span>';
        typeRow.parentNode.insertBefore(newRow, typeRow);
      }
    } else if (!shouldShowIncompleteTail && incompleteTailValue) {
      incompleteTailValue.closest(".details-row")?.remove();
    }

    // The missing-audio badge (jobs.missing_audio: the finalize found no audio
    // stream in the archive although the stream advertised sound), created
    // and removed the same way.
    const missingAudioValue = content.querySelector('[data-field="missing-audio"]');
    const shouldShowMissingAudio = job.status === "Finished" && !!job.missingAudio;
    if (shouldShowMissingAudio && !missingAudioValue) {
      let typeRow = null;
      for (const row of content.querySelectorAll(".details-row")) {
        const label = row.querySelector(".details-label");
        if (label && label.textContent === "Type:") { typeRow = row; break; }
      }
      if (typeRow) {
        const newRow = document.createElement("div");
        newRow.className = "details-row";
        newRow.innerHTML = MISSING_AUDIO_ROW;
        typeRow.parentNode.insertBefore(newRow, typeRow);
      }
    } else if (!shouldShowMissingAudio && missingAudioValue) {
      missingAudioValue.closest(".details-row")?.remove();
    }

    // The late-start and gap-fill lines (owner decisions PR-R2, PR-R5): set
    // by a job_update long after the dialog opened, so, like the
    // incomplete-tail badge above, each is created, patched or removed here
    // rather than only drawn at open. The live-edge reason is a column the
    // raw row carries. The gap-fill is computed (worker.TwitchGapFillStateOf)
    // and only GET /api/jobs/{id} answers it — a WS row carries the value
    // fetched at open (_preserveStagingFields) — so while that says pending,
    // a job_update for the open job (the fill's re-finalize writes one) asks
    // again and the row moves on to filled or kept.
    this.syncTextRow(content, "live-edge", "Start:", liveEdgeText(job));
    this.syncTextRow(content, "gap-fill", "Gap-fill:", gapFillText(job));
    // The latency mode and the chat offset it suggests (owner ruling RV-19),
    // learnt at a capture's first extraction, so a row can gain it live.
    this.syncTextRow(content, "latency", "Latency:", latencyText(job));
    // The state moves on the server: a pending plan ends, and a running
    // capture's list of wanted stretches appears (often minutes in) and then
    // fills. Only the enriched job reads it off the disk, and this runs on
    // every progress frame, so each ask waits GAP_FILL_REASK_MS for a status.
    if (this.app.selectedJobId === job.id) {
      const recording = job.status === "Downloading" && job.platform === "twitch" && !job.isVod;
      const state = job.gapFill?.state;
      if (state === "pending" || state === "fetching" || (recording && !job.gapFill)) {
        this._refreshGapFill(job);
      }
    }

    // Update speed if present
    const speedRow = document.getElementById("speed-row");
    const speedValue = content.querySelector('[data-field="speed"]');
    if (speedRow && speedValue) {
      const speedText = job.speed || "";
      if (speedValue.textContent !== speedText) speedValue.textContent = speedText;
      const speedDisplay = job.speed ? "" : "none";
      if (speedRow.style.display !== speedDisplay) speedRow.style.display = speedDisplay;
    }

    // Update updated time
    const updatedRow = content.querySelector('[data-field="updated"]');
    if (updatedRow) {
      const updatedText = this.app.formatRelativeTime(job.updatedAt);
      if (updatedRow.textContent !== updatedText) updatedRow.textContent = updatedText;
      // The full-date title comes from toLocaleString — an Intl format on every
      // tick — so it is rebuilt only when the SOURCE timestamp moves, which is
      // also exactly when data-timestamp has to be re-stamped.
      if (updatedRow.dataset.timestamp !== job.updatedAt) {
        updatedRow.dataset.timestamp = job.updatedAt;
        updatedRow.title = new Date(job.updatedAt).toLocaleString();
      }
    }

    // Update error display
    const errorDiv = content.querySelector(".details-error");
    if (job.error && !errorDiv) {
      const logsSection = content.querySelector(".details-section:last-child");
      if (logsSection) {
        const newErrorDiv = document.createElement("div");
        newErrorDiv.className = "details-error";
        const strong = document.createElement("strong");
        strong.textContent = "Error:";
        newErrorDiv.appendChild(strong);
        newErrorDiv.appendChild(document.createTextNode(" " + job.error));
        logsSection.parentNode.insertBefore(newErrorDiv, logsSection);
      }
    } else if (!job.error && errorDiv) {
      errorDiv.remove();
    } else if (job.error && errorDiv) {
      errorDiv.textContent = "";
      const strong = document.createElement("strong");
      strong.textContent = "Error:";
      errorDiv.appendChild(strong);
      errorDiv.appendChild(document.createTextNode(" " + job.error));
    }

    // The pending automatic action (owner ruling R-D2) follows the row: it
    // appears when a failure leaves one, and goes when the row leaves Error.
    const autoDiv = content.querySelector(".details-auto-action");
    if (autoDiv) {
      const autoText = pendingAutoActionText(pendingAutoAction(job));
      if (autoDiv.textContent !== autoText) autoDiv.textContent = autoText;
      autoDiv.hidden = !autoText;
    }

    // The automatic cookie retries a parked job has used (owner ruling
    // R2-C1), from the holds snapshot; setAdmissionHolds redraws it.
    const retryDiv = content.querySelector(".details-cookie-retry");
    if (retryDiv) {
      const retryText = cookieRetryText(cookieRetry(this.app.admissionHolds, job));
      if (retryDiv.textContent !== retryText) retryDiv.textContent = retryText;
      retryDiv.hidden = !retryText;
    }

    // A trim added or deleted elsewhere (the other UI, a trim that finished
    // on the server) arrives as a job_update whose trims list moved; the
    // section is redrawn only then, never on a progress tick.
    this._syncTrims(job);

    // Update button visibility
    this.updateDetailsButtons(job);
  }

  /**
   * The dialog's Trims section for `job`. Its own method, inside its own
   * wrapper (#details-trims, display: contents), so a trim's result can
   * redraw it in place without rebuilding the dialog — the embed, the logs —
   * around it.
   */
  _trimsSectionHtml(job) {
    const trims = Array.isArray(job.trims) ? job.trims : [];
    const running = this._runningTrimsFor(job.id);
    if (trims.length === 0 && running.length === 0) return "";
    const esc = (v) => this.app.escapeHtml(v);
    const rows = trims.map((trim) => {
      const range = `${esc(this.app.formatTimestamp(trim.startTime))} - ${esc(this.app.formatTimestamp(trim.endTime))}`;
      const duration = `${esc(Math.floor(trim.duration))}s`;
      const size = trim.fileSize ? esc(this.app.formatBytes(trim.fileSize)) : '?';
      return `
              <div class="trim-item" style="display: flex; justify-content: space-between; align-items: center; padding: 8px; border-bottom: 1px solid var(--sl-color-neutral-200);">
                <span>
                  <strong>${range}</strong> (${duration}, ${size})
                </span>
                <sl-button size="small" variant="danger" data-delete-trim data-job-id="${esc(job.id)}" data-trim-id="${esc(trim.id)}">
                  Delete
                </sl-button>
              </div>
            `;
    }).join('');
    // A trim the server is encoding: its range, a bar, the percentage
    // (updateRunningTrim moves those two in place) and Stop, shown busy
    // while its request is out (app.stoppingTrims). Last, as the newest.
    const runningRows = running.map((t) => {
      const range = `${esc(this.app.formatTimestamp(t.startTime))} - ${esc(this.app.formatTimestamp(t.endTime))}`;
      const pct = trimPercent(t.progress);
      const stopping = this.app.stoppingTrims?.has(t.id) ? " loading" : "";
      return `
              <div class="trim-item trim-item-running" data-running-trim="${esc(t.id)}">
                <span class="trim-running-range"><strong>${range}</strong> (trimming)</span>
                <sl-progress-bar class="trim-progress" value="${pct}" label="Trimming ${range}"></sl-progress-bar>
                <span class="trim-progress-text">${pct}%</span>
                <sl-button size="small" variant="default" data-stop-trim data-job-id="${esc(job.id)}" data-trim-id="${esc(t.id)}"${stopping}>
                  Stop
                </sl-button>
              </div>
            `;
    }).join('');
    const summary = running.length > 0
      ? `Trims (${trims.length}, ${running.length} running)`
      : `Trims (${trims.length})`;
    return `
      <sl-details summary="${esc(summary)}" open class="details-section">
        <div class="trim-list">
          ${rows}${runningRows}
        </div>
      </sl-details>
      `;
  }

  /** The trims the server is running for jobId, oldest first. */
  _runningTrimsFor(jobId) {
    return Object.values(this.app.runningTrims || {})
      .filter((t) => t.jobId === jobId)
      .sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
  }

  /**
   * A running trim's frame. With its job's details open, the bar and the
   * percentage move in place — a progress tick must not rebuild the list
   * under the operator's pointer — and a trim with no row yet (its first
   * frame) redraws the section. Another job's open details are left alone.
   */
  updateRunningTrim(task) {
    if (this.app.selectedJobId !== task.jobId) return;
    const row = [...document.querySelectorAll("#details-trims [data-running-trim]")]
      .find((r) => r.dataset.runningTrim === task.id);
    if (!row) {
      const job = this.app.jobs.find((j) => j.id === task.jobId)
        || this.app.archivedJobs.find((j) => j.id === task.jobId);
      this._syncTrims(job);
      return;
    }
    const pct = trimPercent(task.progress);
    const bar = row.querySelector("sl-progress-bar");
    if (bar && bar.value !== pct) bar.value = pct;
    const text = row.querySelector(".trim-progress-text");
    if (text && text.textContent !== `${pct}%`) text.textContent = `${pct}%`;
  }

  /**
   * Which rows the Trims section shows, as one comparable string: the
   * stored trims and the running ones. Progress is not in it — a tick moves
   * a bar (updateRunningTrim), it does not redraw the list.
   */
  _trimsKey(job) {
    const stored = (Array.isArray(job.trims) ? job.trims : []).map((t) => t.id).join("|");
    const running = this._runningTrimsFor(job.id).map((t) => t.id).join("|");
    return `${stored}#${running}`;
  }

  /**
   * Redraw the open dialog's Trims section when it is showing `job` and what
   * it should list has changed since it was drawn (or always, with force).
   */
  _syncTrims(job, { force = false } = {}) {
    if (!job || this.app.selectedJobId !== job.id) return;
    const wrap = document.getElementById("details-trims");
    if (!wrap) return;
    const key = this._trimsKey(job);
    if (!force && wrap.dataset.trimsKey === key) return;
    wrap.dataset.trimsKey = key;
    wrap.innerHTML = this._trimsSectionHtml(job);
  }

  updateDetailsButtons(job) {
    const canCancel = CANCEL_STATUSES.has(job.status);
    // the details view fetches staging; hide until it is known
    const canResume = canResumeJob(job, { requireKnownStaging: true });
    const canReinit = REINIT_STATUSES.has(job.status);
    // A Finished job is muxable only while a split part its finalize could
    // not mux is still in staging (the server's unmuxedParts) — the same rule
    // POST /api/jobs/{id}/mux applies.
    // Facts fetched under another status are stale until the refetch
    // answers (_refreshFactsOnStatusChange): a Reinitialize deleted the
    // staging an Error-time hasSegments described.
    const factsCurrent = job.factsStatus === undefined || job.factsStatus === job.status;
    const canMux = factsCurrent && ((MUX_STATUSES.has(job.status) && job.hasSegments) ||
      (MUX_PARTS_STATUSES.has(job.status) && job.unmuxedParts === true));
    const canDelete = DELETE_STATUSES.has(job.status);
    const hasFile = job.status === "Finished" && job.filename;
    // Trim needs the archive file as well (TrimmableStatus).
    const canTrim = TRIM_STATUSES.has(job.status) && job.filename;
    const isActive = ["Upcoming", "Live", "Downloading", "Muxing"].includes(
      job.status,
    );

    // Same ~60 Hz path as updateJobDetails: diff before writing. Assigning an
    // identical style.display still invalidates style on that element.
    const setDisplay = (id, shown) => {
      const el = document.getElementById(id);
      if (!el) return;
      const value = shown ? "" : "none";
      if (el.style.display !== value) el.style.display = value;
    };

    setDisplay("details-cancel-btn", canCancel);
    setDisplay("details-resume-btn", canResume);
    setDisplay("details-reinit-btn", canReinit);
    setDisplay("details-mux-btn", canMux);
    setDisplay("details-delete-btn", canDelete);
    setDisplay("details-trim-btn", canTrim);
    const isLocalhost = ["localhost", "127.0.0.1", "::1"].includes(
      window.location.hostname,
    );
    setDisplay("details-open-folder-btn", (hasFile || isActive) && isLocalhost);
    setDisplay("details-play-btn", hasFile);
    // The import's placeholder url opens a YouTube page for a video that
    // does not exist — see isImportPlaceholderId — and a row streamUrl has no
    // page for (an imported Twitch live capture) has nothing to open.
    setDisplay("details-open-url-btn", !isImportPlaceholderId(job.videoId) && streamUrl(job) !== "");
  }

  renderJobDetails(job) {
    const content = document.getElementById("job-details-content");
    // A rebuild of the job already shown (a status change, the watch pill, a
    // new section) replaces the Job Log box: its lines and scroll position
    // are carried into the new one.
    const keptLog = this._keptJobLog(job.id);
    const statusClass = job.status.toLowerCase().replace("?", "");

    // Show segment counts for Live/Downloading/Muxing/Finished status.
    // Always create the row for eligible statuses so updateJobDetails can
    // update it when the first segments arrive (avoids silent no-op when
    // the dialog was opened before any segments were recorded).
    const showSegments = ["Live", "Downloading", "Muxing", "Finished"].includes(job.status);
    let segmentInfo = "";
    if (showSegments) {
      const vCurrent = job.lastVideoSeq || 0;
      const aCurrent = job.lastAudioSeq || 0;
      const vTotal = job.totalVideoSeq;
      const aTotal = job.totalAudioSeq;

      // Format: "current/total" or just "current" if no total
      const vDisplay = vTotal ? `${vCurrent}/${vTotal}` : vCurrent;
      const aDisplay = aTotal ? `${aCurrent}/${aTotal}` : aCurrent;

      // Twitch has single muxed HLS stream (no separate audio)
      const isTwitchSegments = job.platform === "twitch";
      const segDisplayValue = isTwitchSegments ? vDisplay : `V: ${vDisplay} | A: ${aDisplay}`;
      segmentInfo = `<div class="details-row" id="segments-row">
          <span class="details-label">Segments:</span>
          <span class="details-value" data-field="segments">${this.app.escapeHtml(segDisplayValue)}</span>
        </div>`;
    }

    // A live capture being muxed: its line is the mux readout ("Muxing 42%",
    // owner ruling R-D1), which the VOD arm below shows in its own Progress
    // row and the TUI's details pane shows for every Muxing row. A status
    // change rebuilds the dialog, so the row comes and goes with Muxing;
    // updateJobDetails patches its text. Empty outside Muxing, so no other
    // row's markup changes.
    const muxProgressRow = job.status === "Muxing" ? `
          <div class="details-row">
            <span class="details-label">Progress:</span>
            <span class="details-value" data-field="progress">${this.app.escapeHtml(this.app.formatProgress(job))}</span>
          </div>` : "";

    const isTwitch = job.platform === "twitch";
    // The Twitch login for the embed, from the url alone: a row with no url
    // is an imported live capture, whose channelName is no login — "Import",
    // or a display name — and embedded that stranger's channel.
    const twitchLogin = isTwitch && job.url
      ? job.url.replace(/.*twitch\.tv\//, "").split("/")[0].split("?")[0].toLowerCase()
      : "";
    const twitchVodId = isTwitch && job.videoId.startsWith("tw_v") ? job.videoId.slice(4) : "";
    // An imported archive with no real YouTube id carries the import's
    // placeholder, and its url points at a video that does not exist: no
    // embed to show and no Stream URL worth copying (Open URL is hidden by
    // updateDetailsButtons for the same reason).
    const isImport = isImportPlaceholderId(job.videoId);

    // Build embed HTML
    let embedHtml = "";
    if (isImport) {
      // nothing to embed
    } else if (isTwitch && twitchVodId) {
      embedHtml = `<iframe class="details-embed" src="https://player.twitch.tv/?video=${this.app.escapeHtml(twitchVodId)}&parent=${this.app.escapeHtml(window.location.hostname)}&autoplay=false&muted=true" allowfullscreen></iframe>`;
    } else if (isTwitch && twitchLogin) {
      embedHtml = `<iframe class="details-embed" src="https://player.twitch.tv/?channel=${this.app.escapeHtml(twitchLogin)}&parent=${this.app.escapeHtml(window.location.hostname)}&autoplay=false&muted=true" allowfullscreen></iframe>`;
    } else if (isTwitch) {
      // A Twitch row with no page — never the YouTube embed below, whose
      // id would be the Twitch stream id.
    } else {
      // No `allow` list: YouTube's share snippet requests accelerometer,
      // autoplay, clipboard-write, encrypted-media, gyroscope and
      // picture-in-picture, but the page's Permissions-Policy
      // (internal/web/middleware.go) grants none of them to another origin,
      // so the request granted nothing and cost six console errors per open
      // dialog. The Twitch embeds above never asked.
      embedHtml = `<iframe class="details-embed" src="https://www.youtube-nocookie.com/embed/${this.app.escapeHtml(job.videoId)}" title="YouTube video player" frameborder="0" referrerpolicy="strict-origin-when-cross-origin" allowfullscreen></iframe>`;
    }

    content.innerHTML = `
      <div class="details-top${embedHtml ? "" : " no-embed"}">
        ${embedHtml ? `<div class="details-section">
          ${embedHtml}
        </div>` : ""}

        <div class="details-section">
          <div class="details-row">
            <span class="details-label">${isTwitch ? "Stream ID:" : "Video ID:"}</span>
            <span class="details-value"><code>${this.app.escapeHtml(job.videoId)}</code><sl-icon-button class="details-copy-btn" name="clipboard" label="Copy" data-copy="${this.app.escapeHtml(job.videoId)}"></sl-icon-button></span>
          </div>
          ${streamUrl(job) && !isImport ? `
          <div class="details-row">
            <span class="details-label">Stream URL:</span>
            <span class="details-value"><code>${this.app.escapeHtml(streamUrl(job))}</code><sl-icon-button class="details-copy-btn" name="clipboard" label="Copy stream URL" data-copy="${this.app.escapeHtml(streamUrl(job))}"></sl-icon-button></span>
          </div>` : ""}
          <div class="details-row">
            <span class="details-label">Title:</span>
            <span class="details-value">${this.app.escapeHtml(job.title)}</span>
          </div>
          <div class="details-row">
            <span class="details-label">Channel:</span>
            <span class="details-value">${this.app.escapeHtml(job.channelName)}</span>
          </div>
          <div class="details-row">
            <span class="details-label">Status:</span>
            <span class="details-value">
              <sl-badge class="status ${this.app.escapeHtml(statusClass)}" variant="primary">${this.app.escapeHtml(this.app.displayStatus(job.status))}</sl-badge>
              ${this.app.watchPillHtml(job)}
            </span>
          </div>
          ${job.status === "Finished" ? `
          <div class="details-row" id="watch-actions-row">
            <span class="details-label"></span>
            <span class="details-value">
              ${!job.watched ? `<sl-button id="details-mark-watched" variant="success" size="small"><sl-icon slot="prefix" name="eye"></sl-icon> Mark Watched</sl-button>` : ""}
              ${job.watched || job.resumePosition != null ? `<sl-button id="details-mark-unwatched" variant="neutral" size="small"><sl-icon slot="prefix" name="eye-slash"></sl-icon> Mark Unwatched</sl-button>` : ""}
            </span>
          </div>` : ""}
          ${job.chatStatus ? (() => {
            const chatVariant = chatStatusVariant(job.chatStatus);
            return `
          <div class="details-row">
            <span class="details-label">Chat:</span>
            <span class="details-value" data-field="chat">
              <sl-badge variant="${chatVariant}">${this.app.escapeHtml(job.chatStatus)}</sl-badge>
              ${job.totalChatMessages ? ` (${this.app.escapeHtml(job.totalChatMessages.toLocaleString())} messages)` : ""}
            </span>
          </div>`;
          })() : ""}
          ${job.status === "Finished" && job.missingAudio ? `<div class="details-row">${MISSING_AUDIO_ROW}</div>
          ` : ""}${job.status === "Finished" && job.incompleteTail ? `
          <div class="details-row">
            <span class="details-label"></span>
            <span class="details-value" data-field="incomplete-tail"><sl-badge variant="warning">Incomplete tail</sl-badge></span>
          </div>` : ""}
          ${liveEdgeText(job) ? `
          <div class="details-row">
            <span class="details-label">Start:</span>
            <span class="details-value" data-field="live-edge">${this.app.escapeHtml(liveEdgeText(job))}</span>
          </div>` : ""}
          ${gapFillText(job) ? `
          <div class="details-row">
            <span class="details-label">Gap-fill:</span>
            <span class="details-value" data-field="gap-fill">${this.app.escapeHtml(gapFillText(job))}</span>
          </div>` : ""}
          ${latencyText(job) ? `
          <div class="details-row">
            <span class="details-label">Latency:</span>
            <span class="details-value" data-field="latency">${this.app.escapeHtml(latencyText(job))}</span>
          </div>` : ""}
          ${
            // A VOD row, and a row that is not yet anything else: a Queued row
            // (whose line is its admission hold) and an Awaiting-processing
            // one. A YouTube backlog VOD is created without isVod — stream
            // processing writes it — so isVod alone left those two rows with
            // no progress row and "Type: Live" (R-D3 parity with the TUI).
            job.isVod || job.status === "Queued" || isAwaitingProcessing(job)
              ? `
          <div class="details-row">
            <span class="details-label">Type:</span>
            <span class="details-value">VOD</span>
          </div>
          <div class="details-row" style="${this.app.formatProgress(job) !== "Complete" ? "" : "display:none"}">
            <span class="details-label">Progress:</span>
            <span class="details-value" data-field="progress">${this.app.escapeHtml(this.app.formatProgress(job))}</span>
          </div>
          `
              : `
          <div class="details-row">
            <span class="details-label">Type:</span>
            <span class="details-value">Live</span>
          </div>
          ${segmentInfo}${muxProgressRow}
          `
          }
          <div class="details-row" id="speed-row" style="${job.speed ? "" : "display:none"}">
            <span class="details-label">Speed:</span>
            <span class="details-value" data-field="speed">${this.app.escapeHtml(job.speed || "")}</span>
          </div>
          ${
            job.filename
              ? `
          <div class="details-row">
            <span class="details-label">Filename:</span>
            <span class="details-value">${this.app.escapeHtml(job.filename)}<sl-icon-button class="details-copy-btn" name="clipboard" label="Copy" data-copy="${this.app.escapeHtml(job.filename)}"></sl-icon-button></span>
          </div>
          `
              : ""
          }
          <div class="details-row">
            <span class="details-label">Created:</span>
            <span class="details-value" data-timestamp="${this.app.escapeHtml(job.createdAt)}" title="${new Date(job.createdAt).toLocaleString()}">${this.app.escapeHtml(this.app.formatRelativeTime(job.createdAt))}</span>
          </div>
          ${job.downloadStartedAt ? `
          <div class="details-row">
            <span class="details-label">DL Started:</span>
            <span class="details-value" data-timestamp="${this.app.escapeHtml(job.downloadStartedAt)}" title="${new Date(job.downloadStartedAt).toLocaleString()}">${this.app.escapeHtml(this.app.formatRelativeTime(job.downloadStartedAt))}</span>
          </div>
          ` : ""}
          <div class="details-row">
            <span class="details-label">Updated:</span>
            <span class="details-value" data-field="updated" data-timestamp="${this.app.escapeHtml(job.updatedAt)}" title="${new Date(job.updatedAt).toLocaleString()}">${this.app.escapeHtml(this.app.formatRelativeTime(job.updatedAt))}</span>
          </div>
          ${isTwitch && job.twitchCategory ? `
          <div class="details-row">
            <span class="details-label">Category:</span>
            <span class="details-value">${this.app.escapeHtml(job.twitchCategory)}</span>
          </div>
          ` : ""}
          ${isTwitch && job.twitchQuality ? `
          <div class="details-row">
            <span class="details-label">Quality:</span>
            <span class="details-value">${this.app.escapeHtml(job.twitchQuality)}</span>
          </div>
          ` : ""}
          ${job.streamStartTime ? (() => {
            const isScheduled = job.status === "Upcoming" && new Date(job.streamStartTime).getTime() > Date.now();
            const label = isScheduled ? "Scheduled" : "Stream Start";
            const value = isScheduled ? new Date(job.streamStartTime).toLocaleString() : this.app.formatRelativeTime(job.streamStartTime);
            const tsAttr = isScheduled ? "" : ` data-timestamp="${this.app.escapeHtml(job.streamStartTime)}" title="${new Date(job.streamStartTime).toLocaleString()}"`;
            return `
          <div class="details-row">
            <span class="details-label">${label}:</span>
            <span class="details-value"${tsAttr}>${this.app.escapeHtml(value)}</span>
          </div>
          ${isScheduled ? `
          <div class="details-row">
            <span class="details-label">Starts In:</span>
            <span class="details-value" data-timestamp-countdown="${this.app.escapeHtml(job.streamStartTime)}">${this.app.escapeHtml((() => { const diff = Math.floor((new Date(job.streamStartTime).getTime() - Date.now()) / 1000); return diff > 0 ? this.app.formatDurationSeconds(diff) : "Now"; })())}</span>
          </div>` : ""}`;
          })() : ""}
          ${job.streamEndTime ? `
          <div class="details-row">
            <span class="details-label">Stream End:</span>
            <span class="details-value" data-timestamp="${this.app.escapeHtml(job.streamEndTime)}" title="${new Date(job.streamEndTime).toLocaleString()}">${this.app.escapeHtml(this.app.formatRelativeTime(job.streamEndTime))}</span>
          </div>
          ` : ""}
          ${job.lengthSeconds && job.lengthSeconds > 0 ? `
          <div class="details-row">
            <span class="details-label">Duration:</span>
            <span class="details-value">${this.app.escapeHtml(this.app.formatDurationSeconds(job.lengthSeconds))}</span>
          </div>
          ` : ""}
        </div>
      </div>

      ${!isTwitch && (job.selectedVideoItag != null || job.selectedAudioItag != null || job.startTime != null || job.endTime != null) ? `
      <div class="details-section">
        <strong>Advanced Options:</strong>
        ${job.selectedVideoItag != null ? `
        <div class="details-row">
          <span class="details-label">Video Format:</span>
          <span class="details-value">${
            job.selectedVideoItag === -1
              ? "None (audio only)"
              : `itag ${this.app.escapeHtml(job.selectedVideoItag)}`
          }</span>
        </div>
        ` : ""}
        ${job.selectedAudioItag != null ? `
        <div class="details-row">
          <span class="details-label">Audio Format:</span>
          <span class="details-value">${
            job.selectedAudioItag === -1
              ? "None (video only)"
              : `itag ${this.app.escapeHtml(job.selectedAudioItag)}`
          }</span>
        </div>
        ` : ""}
        ${job.startTime != null || job.endTime != null ? `
        <div class="details-row">
          <span class="details-label">Time Range:</span>
          <span class="details-value">
            ${this.app.escapeHtml(this.app.formatTimestamp(job.startTime || 0))} - ${job.endTime != null ? this.app.escapeHtml(this.app.formatTimestamp(job.endTime)) : "end"}
            ${job.endTime != null && job.startTime != null ? ` (${this.app.escapeHtml(this.app.formatTimestamp(job.endTime - job.startTime))})` : ""}
          </span>
        </div>
        ` : ""}
      </div>
      ` : ""}

      <div id="details-trims" class="details-trims" data-trims-key="${this.app.escapeHtml(this._trimsKey(job))}">${this._trimsSectionHtml(job)}</div>

      ${(() => {
        const asides = Array.isArray(job.asides) ? job.asides : [];
        if (asides.length === 0) return "";
        // The four statuses worker.IsActiveJobStatus (internal/worker/orphans.go)
        // names — the single source of truth for "this job's staging is being
        // written". internal/tui/app_actions.go's JobIsActive is the other
        // reader, and cmd/moombox pins the two Go sides against each other;
        // this list is pinned behaviourally by the jsdom test that walks all
        // four statuses and the Finished complement.
        const isActive = ["Upcoming", "Live", "Downloading", "Muxing"].includes(job.status);
        let rows = "";
        asides.forEach((aside, i) => {
          const when = aside.timestamp ? this.app.formatRelativeTime(aside.timestamp) : "unknown time";
          const size = aside.size ? this.app.formatBytes(aside.size) : "—";
          const sidecar = aside.hasResumeSidecar ? "resume sidecar" : "no resume sidecar";
          const ts = aside.timestamp ? ` data-timestamp="${this.app.escapeHtml(aside.timestamp)}"` : "";
          rows += `<div class="details-row">
            <span class="details-label">Recording ${i + 1}:</span>
            <span class="details-value" title="${this.app.escapeHtml(aside.path || "")}"><span${ts}>${this.app.escapeHtml(when)}</span> — ${this.app.escapeHtml(size)} — ${this.app.escapeHtml(sidecar)}</span>
          </div>`;
        });
        rows += `<div class="details-row">
          <span class="details-label">Chat capture:</span>
          <span class="details-value">${job.keptChatSidecar ? "kept in staging" : "none"}</span>
        </div>`;
        if (!isActive) {
          rows += `<div class="details-row">
            <span class="details-label"></span>
            <span class="details-value"><sl-button id="details-recover-asides-btn" variant="primary" size="small" outline><sl-icon slot="prefix" name="film"></sl-icon> Recover</sl-button></span>
          </div>`;
        }
        return `<div class="details-section" id="details-asides-section">
          <strong>Set-aside Recordings (${asides.length}):</strong>
          <div class="details-row"><span class="details-label"></span><span class="details-value" style="color: var(--sl-color-neutral-600); font-size: 0.9em;">Footage the engine preserved when it could not resume a recording mid-stream. Recover muxes each one into its own file beside the archive; they overlap the archive's opening, so they are never merged into it.</span></div>
          ${rows}
        </div>`;
      })()}${(() => {
        // The staging-cleanup shield a mux gap leaves (worker.ScanMuxGaps,
        // GET /api/jobs/{id}'s muxGaps): the only account of why a Finished
        // job's staging is kept for one once the job's in-memory log is gone.
        // Rendered with no whitespace of its own, so a job without one draws
        // exactly the body app.test.mjs's snapshot pins.
        const gaps = Array.isArray(job.muxGaps) ? job.muxGaps : [];
        if (gaps.length === 0) return "";
        let rows = "";
        gaps.forEach((gap, i) => {
          const path = gap.path || "";
          const name = path.split(/[\\/]/).pop();
          rows += `<div class="details-row">
            <span class="details-label">Recording ${i + 1}:</span>
            <span class="details-value" title="${this.app.escapeHtml(path)}">${this.app.escapeHtml(name)} — ${this.app.escapeHtml(gap.reason || "")}</span>
          </div>`;
        });
        return `<div class="details-section" id="details-mux-gaps-section">
          <strong>Kept for a Mux Gap (${gaps.length}):</strong>
          <div class="details-row"><span class="details-label"></span><span class="details-value" style="color: var(--sl-color-neutral-600); font-size: 0.9em;">A mux could not carry these staged recordings whole — it left a damaged fragment's unreadable bytes out of a repaired copy, or could not check the copy against the recording's own fragments — so staging keeps the originals, with no age limit, until the job is deleted.</span></div>
          ${rows}
        </div>`;
      })()}${(() => {
        // A recording the staging root still holds that the archive was not
        // made from (worker.ScanUnusedRoot, GET /api/jobs/{id}'s
        // unusedRootRecording, owner ruling R-E1). It keeps the job's staging
        // with no age limit and can be the longer copy; this names the file
        // so the operator can take or delete it knowingly. No whitespace of
        // its own, as the section above.
        const kept = job.unusedRootRecording;
        // The server answers for Finished rows only, so a value carried over
        // from before the row left Finished (a reinitialize) is stale until
        // the next fetch replaces it.
        if (!kept || !kept.path || job.status !== "Finished") return "";
        return `<div class="details-section" id="details-unused-recording-section">
          <strong>Kept Recording:</strong>
          <div class="details-row"><span class="details-label"></span><span class="details-value" data-field="unused-recording">${this.app.escapeHtml(unusedRecordingText(kept))}</span></div>
          <div class="details-row"><span class="details-label"></span><span class="details-value" data-field="unused-recording-path" style="color: var(--sl-color-neutral-600); font-size: 0.9em; word-break: break-all;">${this.app.escapeHtml(kept.path)}</span></div>
        </div>`;
      })()}${(() => {
        // The files set aside for this job (the archive a Reinitialize
        // renamed aside, a file a finalize found at the name it writes),
        // still beside where the job writes (worker.ScanSetAsideArchives, GET
        // /api/jobs/{id}'s setAsideArchives, owner ruling R2-W1b). Moombox
        // never replaces or deletes them and Files does not offer them while
        // the job exists, so this is where the operator learns their names.
        // No button: there is nothing to recover, the file is whole.
        const archives = Array.isArray(job.setAsideArchives) ? job.setAsideArchives : [];
        if (archives.length === 0) return "";
        const rows = archives.map((a) => `<div class="details-row"><span class="details-label"></span><span class="details-value" data-field="set-aside-archive" title="${this.app.escapeHtml(a.path || "")}">${this.app.escapeHtml(setAsideArchiveText(a))}</span></div>`).join("");
        return `<div class="details-section" id="details-set-aside-archives-section">
          <strong>Set-aside Archives (${archives.length}):</strong>
          ${rows}
        </div>`;
      })()}

      ${
        job.error
          ? `
      <div class="details-error">
        <strong>Error:</strong> ${this.app.escapeHtml(job.error)}
      </div>
      `
          : ""
      }

      <div class="details-auto-action"${pendingAutoAction(job) ? "" : " hidden"}>${this.app.escapeHtml(pendingAutoActionText(pendingAutoAction(job)))}</div>
      <div class="details-cookie-retry"${cookieRetry(this.app.admissionHolds, job).count ? "" : " hidden"}>${this.app.escapeHtml(cookieRetryText(cookieRetry(this.app.admissionHolds, job)))}</div>

      ${(() => {
        const hasResolution = job.videoWidth && job.videoHeight;
        const hasFps = job.videoFps && job.videoFps > 0;
        const hasFileSize = job.fileSize && job.fileSize > 0;
        const isFinished = job.status === "Finished";
        const hasFinishedSegs = isFinished && (job.lastVideoSeq || job.lastAudioSeq);
        const hasGaps = job.gaps && job.gaps.length > 0;
        if (!hasResolution && !hasFps && !hasFileSize && !hasFinishedSegs && !hasGaps) return "";

        let rows = "";
        if (hasResolution) {
          rows += `<div class="details-row">
            <span class="details-label">Resolution:</span>
            <span class="details-value">${this.app.escapeHtml(job.videoWidth)}x${this.app.escapeHtml(job.videoHeight)}</span>
          </div>`;
        }
        if (hasFps) {
          rows += `<div class="details-row">
            <span class="details-label">FPS:</span>
            <span class="details-value">${this.app.escapeHtml(job.videoFps)}</span>
          </div>`;
        }
        if (hasFileSize) {
          rows += `<div class="details-row">
            <span class="details-label">File Size:</span>
            <span class="details-value">${this.app.escapeHtml(this.app.formatBytes(job.fileSize))}</span>
          </div>`;
        }
        if (hasFinishedSegs) {
          const isTwitchSeg = job.platform === "twitch";
          const vCurrent = job.lastVideoSeq || 0;
          const aCurrent = job.lastAudioSeq || 0;
          const vTotal = job.totalVideoSeq;
          const aTotal = job.totalAudioSeq;
          const vDisplay = vTotal ? `${vCurrent}/${vTotal}` : vCurrent;
          const aDisplay = aTotal ? `${aCurrent}/${aTotal}` : aCurrent;
          const segValue = isTwitchSeg ? vDisplay : `V: ${vDisplay} | A: ${aDisplay}`;
          rows += `<div class="details-row">
            <span class="details-label">Segments:</span>
            <span class="details-value">${this.app.escapeHtml(segValue)}</span>
          </div>`;
        }
        if (hasGaps) {
          let videoGaps = 0, audioGaps = 0;
          for (const g of job.gaps) {
            if (g.stream === "video") videoGaps++;
            else if (g.stream === "audio") audioGaps++;
          }
          const parts = [];
          if (videoGaps > 0) parts.push(`video: ${videoGaps}`);
          if (audioGaps > 0) parts.push(`audio: ${audioGaps}`);
          const detail = parts.length > 0 ? ` (${parts.join(", ")})` : "";
          rows += `<div class="details-row">
            <span class="details-label">Gaps:</span>
            <span class="details-value" style="color: var(--text-warning)">${this.app.escapeHtml(job.gaps.length)} segments${this.app.escapeHtml(detail)}</span>
          </div>`;
        }
        return `<div class="details-section"><strong>Media:</strong>${rows}</div>`;
      })()}

      ${(() => {
        if (!job.segments || job.segments.length === 0) return "";
        let segRows = "";
        job.segments.forEach((seg) => {
          const dur = seg.durationSeconds ? `${Math.round(seg.durationSeconds)}s` : "—";
          const size = seg.fileSize ? this.app.formatBytes(seg.fileSize) : "—";
          const res = seg.videoWidth && seg.videoHeight ? `${this.app.escapeHtml(seg.videoWidth)}x${this.app.escapeHtml(seg.videoHeight)}` : "";
          // Part number from segmentIndex (matches the " - partN" filename),
          // not the loop index — short-skipped spans can leave holes.
          const partNo = (seg.segmentIndex ?? 0) + 1;
          const chat = seg.chatFile ? " — chat" : "";
          segRows += `<div class="details-row" style="padding-left:8px;">
            <span class="details-label">Part ${this.app.escapeHtml(partNo)}:</span>
            <span class="details-value">${this.app.escapeHtml(seg.quality)} — ${this.app.escapeHtml(dur)} — ${this.app.escapeHtml(size)}${res ? ` — ${res}` : ""}${chat}</span>
          </div>`;
        });
        return `<div class="details-section"><strong>Parts:</strong>${segRows}</div>`;
      })()}

      ${job.description ? `
      <div class="details-section">
        <strong>Description:</strong>
        <div style="white-space: pre-wrap; word-break: break-word; color: var(--sl-color-neutral-600); margin-top: 4px; font-size: 0.9em;">${this.app.escapeHtml(job.description)}</div>
      </div>
      ` : ""}

      <div class="details-section">
        <strong>Job Logs:</strong>
        <div class="details-logs" id="job-logs-content">Loading logs...</div>
      </div>
    `;
    this._restoreJobLog(keptLog);

    // Update button visibility
    this.updateDetailsButtons(job);
  }

  /**
   * Re-read the open job's log every second (owner ruling R2-D2), the
   * cadence of the TUI's O L overlay. Without it the lines were those of the
   * click: a job that stays Live or Downloading for hours looked calm while
   * it retried. Runs only while the dialog is open; a hidden browser tab
   * skips the request.
   */
  _startJobLogPolling() {
    this._stopJobLogPolling();
    this._jobLogsTimer = setInterval(() => {
      const jobId = this.app.selectedJobId;
      if (!jobId) {
        this._stopJobLogPolling();
        return;
      }
      // One read at a time: a slow answer is waited for, not stacked on.
      if (document.hidden || this._jobLogsAbort) return;
      this.loadJobLogs(jobId, { poll: true });
    }, JOB_LOG_POLL_MS);
  }

  _stopJobLogPolling() {
    if (this._jobLogsTimer !== null) {
      clearInterval(this._jobLogsTimer);
      this._jobLogsTimer = null;
    }
  }

  /**
   * The Job Log as it is on screen, when it shows this job's lines: what a
   * rebuild of the dialog body must put back (_restoreJobLog). Null when the
   * box holds another job's lines or none yet.
   */
  _keptJobLog(jobId) {
    if (this._logsShownFor !== jobId) return null;
    const el = document.getElementById("job-logs-content");
    if (!el) return null;
    const top = el.scrollTop;
    return { text: el.textContent, top, atBottom: top + el.clientHeight >= el.scrollHeight - 4 };
  }

  _restoreJobLog(kept) {
    if (!kept) return;
    const el = document.getElementById("job-logs-content");
    if (!el) return;
    el.textContent = kept.text;
    el.scrollTop = kept.atBottom ? el.scrollHeight : kept.top;
  }

  /**
   * Write a re-read's answer into the Job Log. Nothing is written when the text
   * is unchanged, or while the operator has text selected in it (replacing
   * the text would drop the selection; the next poll writes). The view
   * follows the newest line only when it was already at the bottom, and
   * otherwise stays where the operator scrolled it.
   */
  _writePolledJobLogs(logsEl, text) {
    if (logsEl.textContent === text) return;
    const sel = window.getSelection?.();
    if (sel && !sel.isCollapsed && sel.rangeCount > 0 && logsEl.contains(sel.getRangeAt(0).commonAncestorContainer)) return;
    const top = logsEl.scrollTop;
    const atBottom = top + logsEl.clientHeight >= logsEl.scrollHeight - 4;
    logsEl.textContent = text;
    logsEl.scrollTop = atBottom ? logsEl.scrollHeight : top;
  }

  /**
   * Read the job's log into the dialog. The first answer for a job opens the
   * view on the newest line, as the TUI's O L overlay does; every later one
   * (the every-second `poll`, or the read after a rebuild) goes through
   * _writePolledJobLogs, which keeps the operator's place. A failed read
   * leaves lines already shown. Every read is given up after
   * JOB_LOG_POLL_DEADLINE_MS, the first one and a rebuild's as well as a
   * poll's, so that one request that never answers cannot stop the re-read.
   */
  async loadJobLogs(jobId, { poll = false } = {}) {
    // Abort any in-flight log fetch (e.g. user switched to a different job)
    if (this._jobLogsAbort) this._jobLogsAbort.abort();
    const abort = new AbortController();
    this._jobLogsAbort = abort;
    // The interval skips its tick while a read is in flight, and fetch has no
    // timeout of its own: free the slot here, so the next tick asks again.
    const deadline = setTimeout(() => {
      abort.abort();
      if (this._jobLogsAbort === abort) this._jobLogsAbort = null;
    }, JOB_LOG_POLL_DEADLINE_MS);

    try {
      const response = await fetch(`/api/jobs/${jobId}/logs`, { signal: abort.signal });
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      // Check selection before parsing the body; a switched-away job should
      // short-circuit instead of wasting CPU decoding JSON we'll discard.
      if (this.app.selectedJobId !== jobId || abort.signal.aborted) {
        abort.abort();
        return;
      }
      const logs = await response.json();
      // Re-check after the async body parse — selection may have moved on.
      if (this.app.selectedJobId !== jobId || abort.signal.aborted) return;
      const logsEl = document.getElementById("job-logs-content");
      if (logsEl) {
        const text = Array.isArray(logs) && logs.length > 0 ? logs.join("\n") : "No logs for this job yet.";
        if (this._logsShownFor === jobId) {
          this._writePolledJobLogs(logsEl, text);
        } else {
          logsEl.textContent = text;
          logsEl.scrollTop = logsEl.scrollHeight;
          this._logsShownFor = jobId;
        }
      }
    } catch (e) {
      if (e.name === "AbortError") return; // Superseded by a new fetch
      if (poll) return; // the lines already shown stay; the next poll asks again
      console.error("Failed to load job logs:", e);
      if (this.app.selectedJobId !== jobId) return;
      if (this._logsShownFor === jobId) return; // a rebuild's read: the carried lines stay
      const logsEl = document.getElementById("job-logs-content");
      if (logsEl) logsEl.textContent = "Failed to load logs.";
    } finally {
      clearTimeout(deadline);
      // Not in flight any more, unless a newer read has taken its place.
      if (this._jobLogsAbort === abort) this._jobLogsAbort = null;
    }
  }

  /** Fetch fresh job data and update the details dialog and jobs array. */
  async _refreshJobDetails(jobId) {
    if (this.app.selectedJobId !== jobId) return;
    try {
      const jobResponse = await fetch(`/api/jobs/${jobId}`, {
        cache: 'no-store',
      });
      if (jobResponse.ok) {
        const updatedJob = stampFactsStatus(await jobResponse.json());
        const jobIndex = this.app.jobs.findIndex(j => j.id === jobId);
        if (jobIndex !== -1) {
          this.app.jobs[jobIndex] = updatedJob;
        } else {
          const archivedIndex = this.app.archivedJobs.findIndex(j => j.id === jobId);
          if (archivedIndex !== -1) {
            this.app.archivedJobs[archivedIndex] = updatedJob;
            this.app.renderArchivedJobs();
          }
        }
        this.renderJobDetails(updatedJob);
        this.loadJobLogs(jobId);
      }
    } catch {
      // Non-critical — job will sync via WebSocket
    }
  }

  /**
   * Note that the enriched job was asked for jobId under its current status,
   * for _refreshGapFill's limit. Every ask counts, the open's included.
   */
  _stampStagingAsk(jobId) {
    const job = this.app.jobs.find((j) => j.id === jobId) ||
      this.app.archivedJobs.find((j) => j.id === jobId);
    if (job) this._stagingAsk = { key: `${jobId}\u0000${job.status}`, at: Date.now() };
  }

  /**
   * Ask the enriched job again for a gap-fill that can still change, unless it was asked
   * for under this status less than GAP_FILL_REASK_MS ago. A status change
   * is asked by _refreshFactsOnStatusChange, outside this limit.
   */
  _refreshGapFill(job) {
    const last = this._stagingAsk;
    if (last && last.key === `${job.id}\u0000${job.status}` && Date.now() - last.at < GAP_FILL_REASK_MS) return;
    this._fetchStagingFields(job.id);
  }

  /**
   * Ask GET /api/jobs/{id} again when the open dialog's job has moved to a
   * status other than the one its staging facts were fetched under
   * (factsStatus): an Upcoming-time hasSegments=false says nothing about the
   * Error the job failed into, and an Error-time true says nothing after a
   * Reinitialize deleted the staging. Once per status of the open job — the
   * ~60 Hz progress path never refetches — and never before the open's own
   * fetch has stamped the facts.
   */
  _refreshFactsOnStatusChange(job) {
    if (!job || this.app.selectedJobId !== job.id) return;
    if (job.factsStatus === undefined || job.factsStatus === job.status) return;
    const key = `${job.id}\u0000${job.status}`;
    if (this._factsAskedFor === key) return;
    this._factsAskedFor = key;
    this._fetchStagingFields(job.id).then((answered) => {
      // A failed ask does not use up this status's one ask: the next update
      // of the open job asks again (the WS update cadence is the throttle).
      if (!answered && this._factsAskedFor === key) this._factsAskedFor = null;
    });
  }

  /**
   * Preserve computed hasStaging/hasSegments/asides/keptChatSidecar/unmuxedParts/muxGaps/unusedRootRecording/setAsideArchives
   * (and factsStatus, the status they were fetched under)
   * fields from oldJobs onto newJobs.
   * WebSocket bulk updates deliver raw DB objects without these enriched fields;
   * carrying them forward avoids Resume/Mux buttons flickering out in the details dialog.
   */
  _preserveStagingFields(oldJobs, newJobs) {
    if (!oldJobs?.length || !newJobs?.length) return;
    const oldMap = new Map(oldJobs.map(j => [j.id, j]));
    for (const job of newJobs) {
      const old = oldMap.get(job.id);
      if (!old) continue;
      if (job.hasStaging === undefined && old.hasStaging !== undefined) {
        job.hasStaging = old.hasStaging;
      }
      if (job.hasSegments === undefined && old.hasSegments !== undefined) {
        job.hasSegments = old.hasSegments;
      }
      if (job.asides === undefined && old.asides !== undefined) {
        job.asides = old.asides;
      }
      if (job.keptChatSidecar === undefined && old.keptChatSidecar !== undefined) {
        job.keptChatSidecar = old.keptChatSidecar;
      }
      if (job.unmuxedParts === undefined && old.unmuxedParts !== undefined) {
        job.unmuxedParts = old.unmuxedParts;
      }
      if (job.muxGaps === undefined && old.muxGaps !== undefined) {
        job.muxGaps = old.muxGaps;
      }
      if (job.gapFill === undefined && old.gapFill !== undefined) {
        job.gapFill = old.gapFill;
      }
      if (job.unusedRootRecording === undefined && old.unusedRootRecording !== undefined) {
        job.unusedRootRecording = old.unusedRootRecording;
      }
      if (job.setAsideArchives === undefined && old.setAsideArchives !== undefined) {
        job.setAsideArchives = old.setAsideArchives;
      }
      if (job.factsStatus === undefined && old.factsStatus !== undefined) {
        job.factsStatus = old.factsStatus;
      }
    }
  }
}
