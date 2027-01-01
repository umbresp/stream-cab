package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/youtube"
)

func (d *Daemon) dispatchClip(ctx context.Context, clip cloudstore.Clip) {
	d.mu.Lock()
	if _, running := d.activeClips[clip.ID]; running || d.updating {
		d.mu.Unlock()
		return
	}
	d.activeClips[clip.ID] = struct{}{}
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.activeClips, clip.ID)
			d.mu.Unlock()
		}()

		select {
		case d.extractSem <- struct{}{}:
			defer func() { <-d.extractSem }()
		case <-ctx.Done():
			return
		}
		d.executeClip(ctx, clip)
	}()
}

type clipClaimResponse struct {
	ClipID    string    `json:"clip_id"`
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	// ThumbnailAt is when to take the thumbnail. It is zero if the clip shows no results screen.
	ThumbnailAt time.Time `json:"thumbnail_at"`
}

// thumbnailOffsetSec returns the thumbnail's position in the extracted clip, or 0 if the server
// did not pick one. It counts back from the end, because extraction moves the start to a keyframe.
func (c clipClaimResponse) thumbnailOffsetSec(durationSec float64) float64 {
	if c.ThumbnailAt.IsZero() {
		return 0
	}
	return max(0, durationSec-c.EndTime.Sub(c.ThumbnailAt).Seconds())
}

func latestFinalizedChunkEnd(chunks []media.DVRChunk) time.Time {
	var latest time.Time
	for _, ch := range chunks {
		if ch.EndTime.After(latest) {
			latest = ch.EndTime
		}
	}
	return latest
}

func mkvChunksCoverRange(chunks []media.DVRChunk, startTime, endTime time.Time) bool {
	_, err := media.PlanChunksForRange(chunks, startTime, endTime, clipEndTolerance, clipEndTolerance)
	return err == nil
}

func validateClipDuration(actualSec, requestedSec float64) error {
	if requestedSec < 5 {
		return nil
	}
	if actualSec < requestedSec-3.0 {
		return fmt.Errorf("extracted clip is too short (got %.2fs, requested %.2fs)", actualSec, requestedSec)
	}
	if actualSec > requestedSec+10.0 {
		return fmt.Errorf("extracted clip is too long (got %.2fs, requested %.2fs)", actualSec, requestedSec)
	}
	return nil
}

type httpStatusError struct {
	op         string
	statusCode int
	body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("%s HTTP %d: %s", e.op, e.statusCode, e.body)
}

func isRetryableProgressError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		if statusErr.statusCode >= 400 && statusErr.statusCode < 500 {
			return statusErr.statusCode == http.StatusRequestTimeout || statusErr.statusCode == http.StatusTooManyRequests
		}
		return statusErr.statusCode >= 500
	}
	return true
}

func shouldRemoveInflight(err error) bool {
	if err == nil {
		return true
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.statusCode == http.StatusNotFound || statusErr.statusCode == http.StatusConflict
	}
	return false
}

func (d *Daemon) reportWithRetry(ctx context.Context, kind, id string, fields map[string]any, send func(context.Context, string, map[string]any) error) error {
	base := d.progressRetryBase
	if base <= 0 {
		base = defaultProgressRetryBase
	}
	var lastErr error
	for attempt := 0; attempt <= maxProgressReportRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := send(ctx, id, fields)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isRetryableProgressError(err) || attempt == maxProgressReportRetries {
			break
		}
		t := time.NewTimer(base << attempt)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	d.logger.Warn("Giving up on terminal "+kind+" progress report",
		kind+"_id", id,
		"status", fields["status"],
		"err", lastErr,
	)
	return lastErr
}

func (d *Daemon) reportClipProgressWithRetry(ctx context.Context, clipID string, fields map[string]any) error {
	return d.reportWithRetry(ctx, "clip", clipID, fields, d.reportClipProgress)
}

func (d *Daemon) reportJobProgressWithRetry(ctx context.Context, jobID string, fields map[string]any) error {
	return d.reportWithRetry(ctx, "job", jobID, fields, d.reportProgress)
}

type inflightWorkState struct {
	Clips []string `json:"clips,omitempty"`
	Jobs  []string `json:"jobs,omitempty"`
}

func (d *Daemon) inflightPath() string {
	dir := strings.TrimSpace(d.cfg.DataDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, inflightWorkFilename)
}

func (d *Daemon) loadInflightWorkLocked() inflightWorkState {
	path := d.inflightPath()
	if path == "" {
		return inflightWorkState{}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			d.logger.Warn("Failed to read inflight work file", "path", path, "err", err)
		}
		return inflightWorkState{}
	}
	var state inflightWorkState
	if err := json.Unmarshal(raw, &state); err != nil {
		d.logger.Warn("Failed to parse inflight work file", "path", path, "err", err)
		return inflightWorkState{}
	}
	return state
}

func (d *Daemon) saveInflightWorkLocked(state inflightWorkState) {
	path := d.inflightPath()
	if path == "" {
		return
	}
	if len(state.Clips) == 0 && len(state.Jobs) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			d.logger.Warn("Failed to remove empty inflight work file", "path", path, "err", err)
		}
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		d.logger.Warn("Failed to create data dir for inflight work file", "dir", dir, "err", err)
		return
	}
	data, err := json.Marshal(state)
	if err != nil {
		d.logger.Warn("Failed to marshal inflight work state", "path", path, "err", err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".inflight-work-*.tmp")
	if err != nil {
		d.logger.Warn("Failed to create temp inflight work file", "dir", dir, "err", err)
		return
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		d.logger.Warn("Failed to write temp inflight work file", "path", tmpPath, "err", err)
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		d.logger.Warn("Failed to sync temp inflight work file", "path", tmpPath, "err", err)
		return
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		d.logger.Warn("Failed to close temp inflight work file", "path", tmpPath, "err", err)
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		d.logger.Warn("Failed to replace inflight work file", "path", path, "err", err)
	}
}

func (d *Daemon) recordInflightClip(clipID string) {
	if clipID == "" || d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	defer d.inflightMu.Unlock()
	state := d.loadInflightWorkLocked()
	if slices.Contains(state.Clips, clipID) {
		return
	}
	state.Clips = append(state.Clips, clipID)
	slices.Sort(state.Clips)
	d.saveInflightWorkLocked(state)
}

func (d *Daemon) removeInflightClip(clipID string) {
	if clipID == "" || d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	defer d.inflightMu.Unlock()
	state := d.loadInflightWorkLocked()
	next := slices.DeleteFunc(state.Clips, func(id string) bool { return id == clipID })
	if len(next) == len(state.Clips) {
		return
	}
	state.Clips = next
	d.saveInflightWorkLocked(state)
}

func (d *Daemon) recordInflightJob(jobID string) {
	if jobID == "" || d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	defer d.inflightMu.Unlock()
	state := d.loadInflightWorkLocked()
	if slices.Contains(state.Jobs, jobID) {
		return
	}
	state.Jobs = append(state.Jobs, jobID)
	slices.Sort(state.Jobs)
	d.saveInflightWorkLocked(state)
}

func (d *Daemon) removeInflightJob(jobID string) {
	if jobID == "" || d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	defer d.inflightMu.Unlock()
	state := d.loadInflightWorkLocked()
	next := slices.DeleteFunc(state.Jobs, func(id string) bool { return id == jobID })
	if len(next) == len(state.Jobs) {
		return
	}
	state.Jobs = next
	d.saveInflightWorkLocked(state)
}

func (d *Daemon) recoverInflightWork(ctx context.Context) {
	if d.inflightPath() == "" {
		return
	}
	d.inflightMu.Lock()
	state := d.loadInflightWorkLocked()
	d.inflightMu.Unlock()

	clips := slices.Clone(state.Clips)
	jobs := slices.Clone(state.Jobs)
	if len(clips) == 0 && len(jobs) == 0 {
		return
	}
	d.logger.Info("Recovering in-flight work from previous daemon run", "clips", len(clips), "jobs", len(jobs))

	for _, clipID := range clips {
		if ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		_, active := d.activeClips[clipID]
		d.mu.Unlock()
		if active {
			continue
		}
		err := d.reportClipProgressWithRetry(ctx, clipID, map[string]any{
			"status":        cloudstore.ClipStatusQueued,
			"status_detail": "Re-queued after cab daemon restart",
		})
		if shouldRemoveInflight(err) {
			d.removeInflightClip(clipID)
		}
	}

	for _, jobID := range jobs {
		if ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		_, active := d.activeJobs[jobID]
		d.mu.Unlock()
		if active {
			continue
		}
		d.events.Record(events.UploadFailed, events.F{"job_id": jobID, "reason": "daemon_restarted"})
		err := d.reportJobProgressWithRetry(ctx, jobID, map[string]any{
			"status":        cloudstore.JobStatusFailed,
			"status_detail": "Upload interrupted by cab restart",
			"error_code":    "daemon_restarted",
			"error_message": "Cab daemon restarted during YouTube upload; check YouTube before retrying.",
		})
		if shouldRemoveInflight(err) {
			d.removeInflightJob(jobID)
		}
	}
}

func hlsSegmentEnd(seg media.HLSSegment) time.Time {
	return seg.StartTime.Add(time.Duration(seg.DurationSec * float64(time.Second)))
}

func hlsSegmentsCoverRange(segs []media.HLSSegment, startTime, endTime time.Time, tolerance time.Duration) bool {
	if startTime.IsZero() || endTime.IsZero() || !endTime.After(startTime) {
		return false
	}
	var overlapping []media.HLSSegment
	for _, seg := range segs {
		if seg.DurationSec <= 0 {
			continue
		}
		segEnd := hlsSegmentEnd(seg)
		if segEnd.After(startTime) && seg.StartTime.Before(endTime) {
			overlapping = append(overlapping, seg)
		}
	}
	if len(overlapping) == 0 {
		return false
	}
	sort.Slice(overlapping, func(i, j int) bool {
		return overlapping[i].StartTime.Before(overlapping[j].StartTime)
	})
	if overlapping[0].StartTime.After(startTime.Add(tolerance)) {
		return false
	}
	maxEnd := hlsSegmentEnd(overlapping[0])
	for _, seg := range overlapping[1:] {
		if seg.StartTime.Sub(maxEnd) > maxHLSInternalGap {
			return false
		}
		if segEnd := hlsSegmentEnd(seg); segEnd.After(maxEnd) {
			maxEnd = segEnd
		}
	}
	return !maxEnd.Before(endTime.Add(-tolerance))
}

func (d *Daemon) executeClip(ctx context.Context, clip cloudstore.Clip) {
	clipID := clip.ID
	claim, err := d.claimClip(ctx, clipID)
	if err != nil {
		d.logger.Warn("Could not claim clip", "clip_id", clipID, "err", err)
		return
	}
	d.recordInflightClip(clipID)
	d.logger.Info("Claimed clip extraction", "clip_id", clipID, "start", claim.StartTime, "end", claim.EndTime)
	requestedSec := claim.EndTime.Sub(claim.StartTime).Seconds()
	claimed := events.F{"clip_id": clipID, "clip_start": claim.StartTime, "clip_end": claim.EndTime, "want_sec": requestedSec}
	if !clip.CreatedAt.IsZero() {
		claimed["waited_ms"] = time.Since(clip.CreatedAt).Milliseconds()
	}
	d.events.Record(events.ClipClaimed, claimed)

	var finalizedChunks []media.DVRChunk
	fail := func(reason, msg string, cause error) {
		d.logger.Warn("Clip extraction failed", "clip_id", clipID, "reason", reason, "detail", msg, "err", cause)
		d.events.Record(events.ClipFailed, events.F{"clip_id": clipID, "reason": reason, "chunks": len(finalizedChunks),
			"footage_end": latestFinalizedChunkEnd(finalizedChunks)}.AddError(cause))
		err := d.reportClipProgressWithRetry(ctx, clipID, map[string]any{
			"status":        cloudstore.ClipStatusFailed,
			"status_detail": "Clip failed",
			"error_message": msg,
		})
		if shouldRemoveInflight(err) {
			d.removeInflightClip(clipID)
		}
	}

	if d.dvr == nil {
		fail("other", "DVR manager is not configured on this daemon.", nil)
		return
	}
	if claim.EndTime.Sub(claim.StartTime) > cloudstore.MaxClipDuration {
		fail("too_long", "Clip exceeds the 4-hour maximum length.", nil)
		return
	}

	_ = d.reportClipProgress(ctx, clipID, map[string]any{
		"status":        cloudstore.ClipStatusExtracting,
		"status_detail": "Stitching & trimming DVR chunks…",
	})

	activePath := ""
	recordingActive := false
	if d.obs != nil {
		st := d.obs.Status()
		recordingActive = st.Connected && st.RecordingActive
		activePath = d.resolveActiveRecordPath(ctx, st)
	}

	// If the requested clip end extends past the latest finalized MKV chunk into the active
	// recording, coalesce live-edge splits across concurrent clip workers so OBS only splits once.
	activePath, finalizedChunks = d.ensureFinalizedForClip(ctx, clipID, claim.StartTime, claim.EndTime, activePath, recordingActive)
	if ctx.Err() != nil {
		return
	}

	latestEnd := latestFinalizedChunkEnd(finalizedChunks)
	mkvCovered := mkvChunksCoverRange(finalizedChunks, claim.StartTime, claim.EndTime)

	logSource := func(method, reason string) {
		d.events.Record(events.ClipSource, events.F{"clip_id": clipID, "method": method, "reason": reason,
			"chunks": len(finalizedChunks), "footage_end": latestEnd, "recording_on": recordingActive})
	}
	var res media.DVRExtractResult
	err = nil
	reason := "" // why the clip could not be made so far
	if mkvCovered {
		logSource("recording", "")
		started := time.Now()
		res, err = d.dvr.ExtractRange(ctx, activePath, claim.StartTime, claim.EndTime, claim.ClipID)
		d.logExtraction(clipID, "recording", requestedSec, res, err, started)
		if err != nil {
			reason = "extract_failed"
		} else if durErr := validateClipDuration(res.DurationSec, requestedSec); durErr != nil {
			_ = os.Remove(res.Path)
			reason = clipDurationReason(res.DurationSec, requestedSec)
			res = media.DVRExtractResult{}
			err = durErr
		}
	} else if len(finalizedChunks) == 0 {
		reason = "no_footage"
		err = errors.New("no finalized DVR chunks cover requested clip range")
	} else if claim.EndTime.After(latestEnd.Add(clipEndTolerance)) {
		reason = "footage_ends_early"
		err = fmt.Errorf("finalized DVR chunks only cover through %s (clip ends at %s)", latestEnd.UTC().Format(time.RFC3339), claim.EndTime.UTC().Format(time.RFC3339))
	} else {
		reason = "footage_gap"
		if finalizedChunks[0].StartTime.After(claim.StartTime.Add(clipEndTolerance)) {
			reason = "footage_starts_late"
		}
		err = fmt.Errorf("finalized DVR chunks do not continuously cover %s–%s", claim.StartTime.UTC().Format(time.RFC3339), claim.EndTime.UTC().Format(time.RFC3339))
	}

	if err != nil && d.hls != nil {
		segs := d.hls.Segments()
		if !hlsSegmentsCoverRange(segs, claim.StartTime, claim.EndTime, clipEndTolerance) {
			err = fmt.Errorf("MKV unavailable (%v); HLS segments do not fully cover clip range %s–%s",
				err, claim.StartTime.UTC().Format(time.RFC3339), claim.EndTime.UTC().Format(time.RFC3339))
		} else {
			d.logger.Info("Falling back to HLS segments for clip extraction", "clip_id", clipID, "mkv_err", err)
			logSource("live_view", reason)
			started := time.Now()
			hlsRes, hlsErr := d.dvr.ExtractFromHLS(ctx, segs, claim.StartTime, claim.EndTime, claim.ClipID)
			d.logExtraction(clipID, "live_view", requestedSec, hlsRes, hlsErr, started)
			if hlsErr == nil {
				if durErr := validateClipDuration(hlsRes.DurationSec, requestedSec); durErr != nil {
					_ = os.Remove(hlsRes.Path)
					reason = clipDurationReason(hlsRes.DurationSec, requestedSec)
					err = fmt.Errorf("MKV extract: %v; HLS fallback: %w", err, durErr)
				} else {
					res = hlsRes
					err = nil
				}
			} else {
				reason = "extract_failed"
				err = fmt.Errorf("MKV extract: %v; HLS fallback: %w", err, hlsErr)
			}
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			reason = "shutdown"
		}
		fail(reason, fmt.Sprintf("Failed to extract clip: %v", err), err)
		return
	}

	if _, thumbErr := d.dvr.EnsureClipThumbnail(ctx, claim.ClipID, res.Path, res.DurationSec, claim.thumbnailOffsetSec(res.DurationSec)); thumbErr != nil {
		d.logger.Warn("Clip thumbnail generation failed; continuing without thumbnail", "clip_id", clipID, "err", thumbErr)
	}

	reportErr := d.reportClipProgressWithRetry(ctx, clipID, map[string]any{
		"status":         cloudstore.ClipStatusReady,
		"status_detail":  "Ready to preview & download",
		"size_bytes":     res.SizeBytes,
		"bytes_uploaded": res.SizeBytes,
		"duration_sec":   res.DurationSec,
	})
	if shouldRemoveInflight(reportErr) {
		d.removeInflightClip(clipID)
	}
	d.logger.Info("Clip ready (served via cab tunnel)", "clip_id", clipID, "size_bytes", res.SizeBytes, "duration_sec", res.DurationSec, "chunks", res.ChunkCount)
}

func (d *Daemon) ensureFinalizedForClip(ctx context.Context, clipID string, startTime, endTime time.Time, activePath string, recordingActive bool) (string, []media.DVRChunk) {
	finalizedChunks, _ := d.dvr.ListChunks(ctx, activePath)
	needsSplit := func(chunks []media.DVRChunk) bool {
		if mkvChunksCoverRange(chunks, startTime, endTime) {
			return false
		}
		return len(chunks) == 0 || endTime.After(latestFinalizedChunkEnd(chunks).Add(clipEndTolerance))
	}
	if !recordingActive || d.obs == nil || !needsSplit(finalizedChunks) {
		return activePath, finalizedChunks
	}

	d.splitMu.Lock()
	defer d.splitMu.Unlock()

	st := d.obs.Status()
	recordingActive = st.Connected && st.RecordingActive
	activePath = d.resolveActiveRecordPath(ctx, st)
	finalizedChunks, _ = d.dvr.ListChunks(ctx, activePath)
	if !recordingActive || !needsSplit(finalizedChunks) {
		return activePath, finalizedChunks
	}

	d.mu.Lock()
	canSplit := d.splitSupported
	sinceLast := time.Since(d.lastSplitAt)
	hasLastSplit := !d.lastSplitAt.IsZero()
	d.mu.Unlock()
	if !canSplit {
		return activePath, finalizedChunks
	}

	if hasLastSplit && sinceLast >= 0 && sinceLast < 2*time.Second {
		select {
		case <-ctx.Done():
			return activePath, finalizedChunks
		case <-time.After(2*time.Second - sinceLast):
		}
		activePath = d.resolveActiveRecordPath(ctx, d.obs.Status())
		finalizedChunks, _ = d.dvr.ListChunks(ctx, activePath)
		if !needsSplit(finalizedChunks) {
			return activePath, finalizedChunks
		}
	}

	if _, splitErr := d.splitActiveChunk(ctx); splitErr == nil {
		select {
		case <-ctx.Done():
			return activePath, finalizedChunks
		case <-time.After(400 * time.Millisecond):
		}
	} else {
		d.logger.Debug("Auto-split before live-edge clip extraction failed; will try HLS if coverage is missing", "clip_id", clipID, "err", splitErr)
	}
	activePath = d.resolveActiveRecordPath(ctx, d.obs.Status())
	finalizedChunks, _ = d.dvr.ListChunks(ctx, activePath)
	return activePath, finalizedChunks
}

func (d *Daemon) claimClip(ctx context.Context, clipID string) (clipClaimResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/claim", nil)
	if err != nil {
		return clipClaimResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	resp, err := d.http.Do(req)
	if err != nil {
		return clipClaimResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return clipClaimResponse{}, fmt.Errorf("claim clip HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out clipClaimResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return clipClaimResponse{}, err
	}
	return out, nil
}

func (d *Daemon) reportClipProgress(ctx context.Context, clipID string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		d.logger.Warn("Failed to marshal clip progress payload", "clip_id", clipID, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/clips/"+clipID+"/progress", bytes.NewReader(raw))
	if err != nil {
		d.logger.Warn("Failed to build clip progress request", "clip_id", clipID, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		d.logger.Warn("Failed to report clip progress", "clip_id", clipID, "status", payload["status"], "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		d.logger.Warn("Server rejected clip progress report",
			"clip_id", clipID,
			"status", payload["status"],
			"http_status", resp.StatusCode,
			"body", bodyStr,
		)
		return &httpStatusError{op: "report clip progress", statusCode: resp.StatusCode, body: bodyStr}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (d *Daemon) dispatchJob(ctx context.Context, job cloudstore.Job) {
	d.mu.Lock()
	if _, running := d.activeJobs[job.ID]; running || d.updating {
		d.mu.Unlock()
		return
	}
	d.activeJobs[job.ID] = struct{}{}
	d.uploadingClips[job.ClipID]++
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.activeJobs, job.ID)
			if d.uploadingClips[job.ClipID]--; d.uploadingClips[job.ClipID] <= 0 {
				delete(d.uploadingClips, job.ClipID)
			}
			d.mu.Unlock()
		}()

		select {
		case d.uploadSem <- struct{}{}:
			defer func() { <-d.uploadSem }()
		case <-ctx.Done():
			return
		}
		d.executeJob(ctx, job)
	}()
}

type claimResponse struct {
	JobID       string `json:"job_id"`
	ClipID      string `json:"clip_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Privacy     string `json:"privacy"`
	AccessToken string `json:"access_token"`
}

func (d *Daemon) executeJob(ctx context.Context, job cloudstore.Job) {
	jobID := job.ID
	claim, err := d.claimJob(ctx, jobID)
	if err != nil {
		d.logger.Warn("Could not claim job", "job_id", jobID, "err", err)
		return
	}
	d.recordInflightJob(jobID)
	d.logger.Info("Claimed upload job", "job_id", jobID, "clip_id", claim.ClipID)

	fail := func(code, msg string, cause error) {
		// YouTube's own messages can repeat what we sent, such as the title, so they stay out of the log.
		var apiErr *youtube.APIError
		if errors.As(cause, &apiErr) {
			d.logger.Warn("Upload job failed on daemon", "job_id", jobID, "clip_id", claim.ClipID, "code", code, "http_status", apiErr.HTTPStatus)
		} else {
			d.logger.Warn("Upload job failed on daemon", "job_id", jobID, "clip_id", claim.ClipID, "code", code, "err", cause)
		}
		d.logUploadFailure(jobID, claim.ClipID, code, cause)
		err := d.reportJobProgressWithRetry(ctx, jobID, map[string]any{
			"status":        cloudstore.JobStatusFailed,
			"status_detail": "Upload failed",
			"error_code":    code,
			"error_message": msg,
		})
		if shouldRemoveInflight(err) {
			d.removeInflightJob(jobID)
		}
	}

	clipPath := ""
	if d.dvr != nil {
		clipPath = d.dvr.ClipPath(claim.ClipID)
	}
	info, err := os.Stat(clipPath)
	if clipPath == "" || err != nil || info.IsDir() || info.Size() <= 0 {
		d.logger.Warn("Extracted clip file missing for upload job", "job_id", jobID, "clip_id", claim.ClipID, "path", clipPath, "err", err)
		fail("missing_file", "The extracted clip file is no longer on the cab PC.", err)
		return
	}

	durSec := job.DurationSec
	detail := "Uploading directly from cab PC to YouTube…"
	d.logger.Info("Starting direct YouTube upload",
		"job_id", jobID,
		"clip_id", claim.ClipID,
		"path", clipPath,
		"size_bytes", info.Size(),
		"duration_sec", durSec,
	)
	d.events.Record(events.UploadStarted, events.F{
		"job_id": jobID, "clip_id": claim.ClipID, "size_bytes": info.Size(), "dur_sec": durSec})
	_ = d.reportProgress(ctx, jobID, map[string]any{
		"status":         cloudstore.JobStatusUploading,
		"status_detail":  detail,
		"bytes_uploaded": 0,
		"bytes_total":    info.Size(),
		"duration_sec":   durSec,
	})

	description, privacy := claim.Description, claim.Privacy
	if privacy == "" { // The server is older than this cab and sends neither.
		description, privacy = cloudstore.DefaultVideoDescription, string(cloudstore.VideoUnlisted)
	}
	uploadStart := time.Now()
	lastReport := time.Now()
	video, err := d.uploader.Upload(ctx, youtube.UploadRequest{
		AccessToken: claim.AccessToken,
		FilePath:    clipPath,
		Title:       claim.Title,
		Description: description,
		CategoryID:  "20",
		Privacy:     privacy,
		OnProgress: func(uploaded, total int64) {
			if uploaded == total || time.Since(lastReport) >= progressReportInterval {
				lastReport = time.Now()
				_ = d.reportProgress(ctx, jobID, map[string]any{
					"status":         cloudstore.JobStatusUploading,
					"status_detail":  detail,
					"bytes_uploaded": uploaded,
					"bytes_total":    total,
					"duration_sec":   durSec,
				})
			}
		},
	})
	if err != nil {
		var apiErr *youtube.APIError
		if errors.As(err, &apiErr) {
			code := apiErr.Reason
			if code == "" {
				code = fmt.Sprintf("http_%d", apiErr.HTTPStatus)
			}
			fail(code, apiErr.Error(), apiErr)
			return
		}
		fail("upload_failed", err.Error(), err)
		return
	}
	d.events.Record(events.UploadFinished, events.F{"job_id": jobID, "clip_id": claim.ClipID,
		"size_bytes": info.Size(), "took_ms": time.Since(uploadStart).Milliseconds()})

	if video.Privacy != "" {
		privacy = video.Privacy // YouTube can be stricter than the player asked for.
	}
	reportErr := d.reportJobProgressWithRetry(ctx, jobID, map[string]any{
		"status":           cloudstore.JobStatusDone,
		"status_detail":    "Uploaded as " + privacy,
		"bytes_uploaded":   info.Size(),
		"bytes_total":      info.Size(),
		"duration_sec":     durSec,
		"youtube_video_id": video.ID,
		"youtube_privacy":  privacy, // Always set. Without it, the website takes this for an older cab.
	})
	if shouldRemoveInflight(reportErr) {
		d.removeInflightJob(jobID)
	}
	d.logger.Info("Direct YouTube upload completed",
		"job_id", jobID,
		"clip_id", claim.ClipID,
		"video_id", video.ID,
		"size_bytes", info.Size(),
		"duration_ms", time.Since(uploadStart).Milliseconds(),
	)
}

func (d *Daemon) claimJob(ctx context.Context, jobID string) (claimResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/jobs/"+jobID+"/claim", nil)
	if err != nil {
		return claimResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	resp, err := d.http.Do(req)
	if err != nil {
		return claimResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return claimResponse{}, fmt.Errorf("claim HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out claimResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return claimResponse{}, err
	}
	return out, nil
}

func (d *Daemon) reportProgress(ctx context.Context, jobID string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		d.logger.Warn("Failed to marshal job progress payload", "job_id", jobID, "err", err)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.ServerURL+"/daemon/v1/jobs/"+jobID+"/progress", bytes.NewReader(raw))
	if err != nil {
		d.logger.Warn("Failed to build job progress request", "job_id", jobID, "err", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.CabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		d.logger.Warn("Failed to report job progress", "job_id", jobID, "status", payload["status"], "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		bodyStr := strings.TrimSpace(string(msg))
		d.logger.Warn("Server rejected job progress report",
			"job_id", jobID,
			"status", payload["status"],
			"http_status", resp.StatusCode,
			"body", bodyStr,
		)
		return &httpStatusError{op: "report progress", statusCode: resp.StatusCode, body: bodyStr}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}
