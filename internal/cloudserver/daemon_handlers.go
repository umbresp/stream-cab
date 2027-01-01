package cloudserver

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
)

// --- Outbound Cab Daemon APIs ---

func (s *Server) authenticateDaemon(w http.ResponseWriter, r *http.Request) (cloudstore.Cab, bool) {
	fail := func() (cloudstore.Cab, bool) {
		if !s.badDaemonTokenLimiter.allow(requestClientIP(r)) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many failed authentication attempts."})
			return cloudstore.Cab{}, false
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid cab token."})
		return cloudstore.Cab{}, false
	}
	hdr := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(hdr, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		s.cfg.Logger.Warn("Daemon request missing Bearer token", "path", r.URL.Path)
		return fail()
	}
	cab, err := s.store.GetCabByTokenHash(r.Context(), crypto.HashToken(strings.TrimSpace(token)))
	if err != nil {
		if !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetCabByTokenHash failed", "path", r.URL.Path, "err", err)
		} else {
			s.cfg.Logger.Warn("Daemon authentication failed: unknown cab token", "path", r.URL.Path)
		}
		return fail()
	}
	s.cfg.Diagnostics.knowCab(cab.ArcadeSlug, cab.ID)
	return cab, true
}

func (s *Server) handleDaemonHeartbeat(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}

	var hb cloudstore.CabHeartbeat
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&hb); err != nil && !errors.Is(err, io.EOF) {
		s.cfg.Logger.Warn("Failed to decode daemon heartbeat body", "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	now := time.Now().UTC()
	hb.SeenAt = now
	if err := s.store.UpdateCabHeartbeat(r.Context(), cab.ID, hb); err != nil {
		s.cfg.Logger.Warn("UpdateCabHeartbeat failed", "cab_id", cab.ID, "err", err)
	}
	s.logHeartbeat(cab, hb)
	if n, err := s.store.RequeueStaleExtractingClips(r.Context(), cab.ID, now.Add(-staleUploadRetryAfter), now); err != nil {
		s.cfg.Logger.Warn("RequeueStaleExtractingClips failed", "cab_id", cab.ID, "err", err)
	} else if n > 0 {
		s.cfg.Logger.Info("Re-queued stale extracting clips", "cab_id", cab.ID, "count", n)
	}

	pendingCmds, err := s.store.ListPendingCommandsByCab(r.Context(), cab.ID, now)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingCommandsByCab failed", "cab_id", cab.ID, "err", err)
		pendingCmds = nil
	}
	if pendingCmds == nil {
		pendingCmds = []cloudstore.Command{}
	}
	for i := range pendingCmds {
		pendingCmds[i].RequestedBySub = "" // The cab has no use for the account, and would log it.
	}
	pendingClips, err := s.store.ListPendingClipsByCab(r.Context(), cab.ID, 5)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingClipsByCab failed", "cab_id", cab.ID, "err", err)
		pendingClips = nil
	}
	if pendingClips == nil {
		pendingClips = []cloudstore.Clip{}
	}
	pendingJobs, err := s.store.ListPendingJobsByCab(r.Context(), cab.ID, 5)
	if err != nil {
		s.cfg.Logger.Warn("ListPendingJobsByCab failed", "cab_id", cab.ID, "err", err)
		pendingJobs = nil
	}
	if pendingJobs == nil {
		pendingJobs = []cloudstore.Job{}
	}

	nextPoll := s.cfg.IdlePollSec
	if now.Before(cab.ActiveUntil) || len(pendingCmds) > 0 || len(pendingClips) > 0 || len(pendingJobs) > 0 {
		nextPoll = s.cfg.ActivePollSec
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"cab_id":              cab.ID,
		"cab_name":            cab.Name,
		"game_type":           cab.GameType,
		"obs_capture_source":  cab.OBSCaptureSource,
		"tunnel_enabled":      true, // kept for backwards compatibility with pre-0.6.21 daemons
		"low_bitrate_preview": cab.LowBitratePreview,
		// Zero or null until an admin saves a value.
		"live_retention_hours": cab.LiveRetentionHours,
		"split_minutes":        cab.SplitMinutes,
		"keep_recording":       cab.KeepRecording,
		"delete_clip_ids":      s.takeClipDeletes(cab.ID),
		"log_upload":           s.logUploadAnswer(cab),
		"log_levels":           s.cfg.Diagnostics.levels(),
		"next_poll_sec":        nextPoll,
		"has_viewers":          now.Before(cab.ActiveUntil),
		"server_version":       s.cfg.ServerVersion,
		"desired_version":      s.desiredDaemonVersionForCab(cab.ID, hb.DaemonVersion),
		"release_repo":         s.cfg.ReleaseRepo,
		"pending_commands":     pendingCmds,
		"pending_clips":        pendingClips,
		"pending_jobs":         pendingJobs,
	})
}

type daemonChunkInput struct {
	ID                 string    `json:"id"`
	Filename           string    `json:"filename"`
	StartTime          time.Time `json:"start_time"`
	EndTime            time.Time `json:"end_time"`
	DurationSec        float64   `json:"duration_sec"`
	SizeBytes          int64     `json:"size_bytes"`
	SpriteFile         string    `json:"sprite_file,omitempty"`
	SpriteRev          string    `json:"sprite_rev,omitempty"`
	Live               bool      `json:"live,omitempty"`
	SpriteCols         int       `json:"sprite_cols"`
	SpriteRows         int       `json:"sprite_rows"`
	SpriteTileW        int       `json:"sprite_tile_w"`
	SpriteTileH        int       `json:"sprite_tile_h"`
	SpriteIntervalSec  int       `json:"sprite_interval_sec"`
	SpriteFrames       int       `json:"sprite_frames"`
	WaveformPeaks      string    `json:"waveform_peaks,omitempty"`
	WaveformIntervalMs int       `json:"waveform_interval_ms,omitempty"`
}

func (s *Server) handleDaemonUploadDVRTimeline(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	var req struct {
		Chunks                   []daemonChunkInput             `json:"chunks"`
		HLSGenerations           []cloudstore.HLSGeneration     `json:"hls_generations,omitempty"`
		HLSMediaSequence         int64                          `json:"hls_media_sequence,omitempty"`
		HLSDiscontinuitySequence int64                          `json:"hls_discontinuity_sequence,omitempty"`
		HLSPlaylistEpoch         int64                          `json:"hls_playlist_epoch,omitempty"`
		Annotations              []cloudstore.DVRAnnotation     `json:"annotations,omitempty"`
		Songs                    []cloudstore.DVRSongAnnotation `json:"songs,omitempty"`
	}
	var bodyReader io.Reader = io.LimitReader(r.Body, 4<<20)
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid gzip body."})
			return
		}
		defer gz.Close()
		bodyReader = io.LimitReader(gz, 8<<20)
	}
	if err := json.NewDecoder(bodyReader).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	chunks := make([]cloudstore.DVRChunkMeta, 0, len(req.Chunks))
	for _, in := range req.Chunks {
		id := strings.TrimSpace(in.ID)
		if !isValidSegmentID(id) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid chunk ID in timeline."})
			return
		}
		spriteFile := strings.TrimSpace(in.SpriteFile)
		if !isValidSpriteFilename(spriteFile) {
			s.cfg.Logger.Warn("Rejected invalid sprite filename from daemon", "cab_id", cab.ID, "arcade", cab.ArcadeSlug)
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid sprite_file name."})
			return
		}
		spriteRev := strings.TrimSpace(in.SpriteRev)
		if len(spriteRev) > 32 {
			spriteRev = spriteRev[:32]
		}
		waveformPeaks := strings.TrimSpace(in.WaveformPeaks)
		waveformIntervalMs := in.WaveformIntervalMs
		if len(waveformPeaks) > 8192 {
			waveformPeaks = ""
			waveformIntervalMs = 0
		} else if waveformPeaks != "" && waveformIntervalMs <= 0 {
			waveformIntervalMs = 500
		}
		chunks = append(chunks, cloudstore.DVRChunkMeta{
			ID:                 id,
			Filename:           in.Filename,
			StartTime:          in.StartTime.UTC(),
			EndTime:            in.EndTime.UTC(),
			DurationSec:        in.DurationSec,
			SizeBytes:          in.SizeBytes,
			SpriteFile:         spriteFile,
			SpriteRev:          spriteRev,
			Live:               in.Live,
			SpriteCols:         in.SpriteCols,
			SpriteRows:         in.SpriteRows,
			SpriteTileW:        in.SpriteTileW,
			SpriteTileH:        in.SpriteTileH,
			SpriteIntervalSec:  in.SpriteIntervalSec,
			SpriteFrames:       in.SpriteFrames,
			WaveformPeaks:      waveformPeaks,
			WaveformIntervalMs: waveformIntervalMs,
		})
	}
	hlsMediaSeq := max(req.HLSMediaSequence, 0)
	hlsDiscSeq := max(req.HLSDiscontinuitySequence, 0)
	hlsPlaylistEpoch := max(req.HLSPlaylistEpoch, 0)
	var hlsGens []cloudstore.HLSGeneration
	if len(req.HLSGenerations) > 0 {
		for _, g := range req.HLSGenerations {
			id := strings.TrimSpace(g.ID)
			if !isValidSegmentID(id) || g.FirstSeq < 0 || len(g.DurationsMs) == 0 {
				continue
			}
			durs := make([]int, len(g.DurationsMs))
			for i, ms := range g.DurationsMs {
				if ms <= 0 || ms > 120_000 {
					ms = 4000
				}
				durs[i] = ms
			}
			hlsGens = append(hlsGens, cloudstore.HLSGeneration{
				ID:          id,
				StartTime:   g.StartTime.UTC(),
				FirstSeq:    g.FirstSeq,
				DurationsMs: durs,
			})
		}
		var droppedSegs, droppedDiscs int64
		hlsGens, droppedSegs, droppedDiscs = capHLSGenerations(hlsGens, maxTimelineHLSSegments)
		hlsMediaSeq += droppedSegs
		hlsDiscSeq += droppedDiscs
	}
	var annotations []cloudstore.DVRAnnotation
	if len(req.Annotations) > 0 {
		rawAnns := req.Annotations
		if len(rawAnns) > 500 {
			rawAnns = rawAnns[len(rawAnns)-500:]
		}
		for _, a := range rawAnns {
			if a.StartTime.IsZero() || a.EndTime.IsZero() || (len(a.RawTags) == 0 && !a.BasicMode) {
				continue
			}
			tags := make([]string, 0, min(4, len(a.RawTags)))
			for _, rt := range a.RawTags {
				if len(tags) >= 4 {
					break
				}
				if norm := gamedetect.NormalizeGameTag(rt); norm != "" && len([]rune(norm)) <= 32 {
					tags = append(tags, norm)
				}
			}
			if a.BasicMode {
				tags = nil
			} else if len(tags) == 0 {
				continue
			}
			start := a.StartTime.UTC()
			end := a.EndTime.UTC()
			if end.Before(start) {
				end = start
			}
			side := a.Side
			if a.BasicMode || (side != 1 && side != 2) {
				side = 0
			}
			annotations = append(annotations, cloudstore.DVRAnnotation{
				StartTime: start,
				EndTime:   end,
				Side:      side,
				RawTags:   tags,
				BasicMode: a.BasicMode,
			})
		}
	}
	var songs []cloudstore.DVRSongAnnotation
	if len(req.Songs) > 0 {
		rawSongs := req.Songs
		if len(rawSongs) > 500 {
			rawSongs = rawSongs[len(rawSongs)-500:]
		}
		for _, sng := range rawSongs {
			if sng.StartTime.IsZero() || sng.EndTime.IsZero() {
				continue
			}
			title := strings.TrimSpace(sng.Title)
			if r := []rune(title); len(r) > 120 {
				title = string(r[:120])
			}
			players := make([]cloudstore.DVRSongPlayer, 0, min(2, len(sng.Players)))
			for _, sp := range sng.Players {
				if len(players) >= 2 {
					break
				}
				normTag := gamedetect.NormalizeGameTag(sp.RawTag)
				if len([]rune(normTag)) > 32 {
					normTag = ""
				}
				chart := strings.ToUpper(strings.TrimSpace(sp.Chart))
				if len([]rune(chart)) > 16 {
					chart = ""
				}
				score := sp.Score
				if score < 0 || score > 1_000_000 {
					score = 0
				}
				result := sp.Result
				if result != cloudstore.PlayerPassed && result != cloudstore.PlayerFailed {
					result = ""
				}
				plate := sp.Plate
				if !gamedetect.IsPlate(plate) {
					plate = ""
				}
				side := sp.Side
				if side != 1 && side != 2 {
					side = 0
				}
				if normTag == "" && chart == "" && score == 0 {
					continue
				}
				players = append(players, cloudstore.DVRSongPlayer{
					RawTag: normTag,
					Side:   side,
					Chart:  chart,
					Score:  score,
					Result: result,
					Plate:  plate,
				})
			}
			outcome := sng.Outcome
			if outcome != cloudstore.SongOutcomeFailed && outcome != cloudstore.SongOutcomeEndedEarly {
				outcome = cloudstore.SongOutcomeFinished
			}
			if title == "" && len(players) == 0 && outcome == cloudstore.SongOutcomeFinished {
				continue
			}
			start := sng.StartTime.UTC()
			end := sng.EndTime.UTC()
			if end.Before(start) {
				end = start
			}
			resultAt := sng.ResultAt.UTC()
			if resultAt.Before(start) || resultAt.After(end) {
				resultAt = time.Time{}
			}
			songs = append(songs, cloudstore.DVRSongAnnotation{
				StartTime: start,
				EndTime:   end,
				ResultAt:  resultAt,
				TailSec:   min(max(sng.TailSec, 0), end.Sub(start).Seconds()),
				Outcome:   outcome,
				Title:     title,
				Players:   players,
			})
		}
	}
	tl := cloudstore.CabTimeline{
		CabID:                    cab.ID,
		ArcadeSlug:               cab.ArcadeSlug,
		Chunks:                   chunks,
		HLSGenerations:           hlsGens,
		HLSMediaSequence:         hlsMediaSeq,
		HLSDiscontinuitySequence: hlsDiscSeq,
		HLSPlaylistEpoch:         hlsPlaylistEpoch,
		Annotations:              annotations,
		Songs:                    songs,
		UpdatedAt:                time.Now().UTC(),
	}
	if err := s.store.UpsertCabTimeline(r.Context(), tl); err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("UpsertCabTimeline failed", "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save DVR timeline."})
		return
	}
	s.invalidateCabTimelineCache(cab.ID)
	cabNow := tl.UpdatedAt
	if hdr := strings.TrimSpace(r.Header.Get("X-Cab-Time")); hdr != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, hdr); err == nil {
			parsed = parsed.UTC()
			if diff := parsed.Sub(tl.UpdatedAt); diff >= -24*time.Hour && diff <= 24*time.Hour {
				cabNow = parsed
				s.logClockSkew(cab, diff)
			}
		}
	}
	created := s.processAutoSaveSongsAt(r.Context(), cab, tl, tl.UpdatedAt, cabNow)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(chunks), "has_pending_work": created > 0})
}

// capHLSGenerations keeps the newest maxSegs segments across gens, returning the trimmed slice
// plus how many segments and inter-generation discontinuities were dropped from the front.
func capHLSGenerations(gens []cloudstore.HLSGeneration, maxSegs int) ([]cloudstore.HLSGeneration, int64, int64) {
	if maxSegs <= 0 || len(gens) == 0 {
		return gens, 0, 0
	}
	totalSegs := 0
	for _, g := range gens {
		totalSegs += len(g.DurationsMs)
	}
	if totalSegs <= maxSegs {
		return gens, 0, 0
	}
	toDrop := totalSegs - maxSegs
	var droppedSegs, droppedDiscs int64
	i := 0
	for i < len(gens) && toDrop > 0 {
		g := gens[i]
		if len(g.DurationsMs) <= toDrop {
			toDrop -= len(g.DurationsMs)
			droppedSegs += int64(len(g.DurationsMs))
			droppedDiscs++
			i++
			continue
		}
		var droppedMs int64
		for _, ms := range g.DurationsMs[:toDrop] {
			droppedMs += int64(ms)
		}
		g.FirstSeq += toDrop
		g.DurationsMs = g.DurationsMs[toDrop:]
		if !g.StartTime.IsZero() && droppedMs > 0 {
			g.StartTime = g.StartTime.Add(time.Duration(droppedMs) * time.Millisecond).UTC()
		}
		gens[i] = g
		droppedSegs += int64(toDrop)
		toDrop = 0
	}
	return gens[i:], droppedSegs, droppedDiscs
}

func (s *Server) handleDaemonCommandResult(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	cmdID := r.PathValue("cmdId")
	cmd, err := s.store.GetCommand(r.Context(), cmdID)
	if err != nil || cmd.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetCommand failed during daemon command result", "cab_id", cab.ID, "cmd_id", cmdID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Command not found."})
		return
	}
	var req struct {
		Status       cloudstore.CommandStatus `json:"status"`
		StatusDetail string                   `json:"status_detail"`
		ErrorMessage string                   `json:"error_message"`
		ResultJSON   string                   `json:"result_json"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	cmd.Status = req.Status
	detail := strings.TrimSpace(req.StatusDetail)
	if detail == "" {
		switch req.Status {
		case cloudstore.CommandRunning:
			detail = "Running command…"
		case cloudstore.CommandDone:
			switch cmd.Type {
			case "test_detection":
				detail = "Detection test completed."
			case configureOBSCommandType:
				detail = "OBS settings changed."
			case sendLogsCommandType:
				detail = "Logs sent."
			case "restart":
				detail = "Restart started; the cab daemon should reconnect shortly."
			default:
				detail = "Live chunk flushed to timeline."
			}
		case cloudstore.CommandFailed:
			detail = req.ErrorMessage
		}
	}
	cmd.StatusDetail = detail
	cmd.ErrorMessage = req.ErrorMessage
	if len(req.ResultJSON) <= 500<<10 {
		if cmd.Type == "test_detection" {
			cmd.ResultJSON = sanitizeTestDetectionResultJSON(req.ResultJSON)
		} else {
			cmd.ResultJSON = req.ResultJSON
		}
	}
	if cmd.Status == cloudstore.CommandFailed {
		s.cfg.Logger.Warn("Cab command reported failed", "cab_id", cab.ID, "cmd_id", cmd.ID, "error_message", cmd.ErrorMessage)
	}
	if err := s.store.UpdateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("UpdateCommand failed during daemon command result", "cab_id", cab.ID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update command."})
		return
	}
	s.logCab(cab, events.CommandRun, events.F{"cmd_id": cmd.ID, "command": cmd.Type, "status": string(cmd.Status)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func isSafeImageDataURL(s string) bool {
	if s == "" {
		return true
	}
	return strings.HasPrefix(s, "data:image/jpeg;base64,") || strings.HasPrefix(s, "data:image/png;base64,")
}

func sanitizeTestDetectionResultJSON(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return ""
	}
	if v, ok := obj["frame_data_url"].(string); ok && !isSafeImageDataURL(v) {
		obj["frame_data_url"] = ""
	}
	if regs, ok := obj["regions"].([]any); ok {
		for _, item := range regs {
			if reg, ok := item.(map[string]any); ok {
				if v, ok := reg["image_data_url"].(string); ok && !isSafeImageDataURL(v) {
					reg["image_data_url"] = ""
				}
			}
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return ""
	}
	return string(out)
}

func (s *Server) handleDaemonClaimClip(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetClip failed during daemon claim", "cab_id", cab.ID, "clip_id", clipID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	if clip.Status != cloudstore.ClipStatusQueued {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Clip is not queued."})
		return
	}
	clip.Status = cloudstore.ClipStatusExtracting
	clip.StatusDetail = "Claimed by cab daemon · preparing extraction…"
	if err := s.store.UpdateClip(r.Context(), clip); err != nil {
		s.cfg.Logger.Error("UpdateClip failed during daemon claim", "cab_id", cab.ID, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to claim clip."})
		return
	}
	s.logClipStatus(clip, true)
	resp := map[string]any{
		"clip_id":    clip.ID,
		"start_time": clip.StartTime,
		"end_time":   clip.EndTime,
	}
	tl, err := s.getCabTimelineCached(r.Context(), cab.ID)
	if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Warn("Reading the timeline for a clip thumbnail failed", "cab_id", cab.ID, "clip_id", clip.ID, "err", err)
	}
	if at := lastResultTime(tl.Songs, clip.StartTime, clip.EndTime); !at.IsZero() {
		resp["thumbnail_at"] = at
	}
	writeJSON(w, http.StatusOK, resp)
}

// lastResultTime returns when the last results shown between start and end are on screen, or
// zero if there are none.
func lastResultTime(songs []cloudstore.DVRSongAnnotation, start, end time.Time) time.Time {
	var last time.Time
	for _, song := range songs {
		if at := song.ResultTime(); !at.Before(start) && at.Before(end) && at.After(last) {
			last = at
		}
	}
	return last
}

func (s *Server) handleDaemonClipProgress(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetClip failed during daemon progress", "cab_id", cab.ID, "clip_id", clipID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}

	var req struct {
		Status        cloudstore.ClipStatus `json:"status"`
		StatusDetail  string                `json:"status_detail"`
		BytesUploaded int64                 `json:"bytes_uploaded"`
		SizeBytes     int64                 `json:"size_bytes"`
		DurationSec   float64               `json:"duration_sec"`
		ErrorMessage  string                `json:"error_message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	prevStatus := clip.Status
	if req.Status == cloudstore.ClipStatusQueued {
		if clip.Status == cloudstore.ClipStatusReady || clip.Status == cloudstore.ClipStatusFailed {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "Cannot requeue a completed or failed clip."})
			return
		}
		if clip.Status == cloudstore.ClipStatusExtracting || clip.Status == cloudstore.ClipStatusUploading {
			clip.BytesUploaded = 0
			clip.ErrorMessage = ""
		}
	}
	if req.Status != "" {
		clip.Status = req.Status
	}
	if req.StatusDetail != "" {
		clip.StatusDetail = req.StatusDetail
	}
	if req.BytesUploaded > 0 {
		clip.BytesUploaded = req.BytesUploaded
	}
	if req.SizeBytes > 0 {
		clip.SizeBytes = req.SizeBytes
	}
	if req.DurationSec > 0 {
		clip.DurationSec = req.DurationSec
	}
	if req.ErrorMessage != "" {
		clip.ErrorMessage = req.ErrorMessage
	}
	if clip.Status == cloudstore.ClipStatusReady && clip.ExpiresAt.IsZero() {
		clip.ExpiresAt = time.Now().UTC().Add(cab.ClipRetention())
	}
	if clip.Status == cloudstore.ClipStatusFailed {
		s.cfg.Logger.Warn("Clip extraction reported failed by cab daemon", "cab_id", cab.ID, "clip_id", clip.ID, "error_message", clip.ErrorMessage)
	}
	if err := s.store.UpdateClip(r.Context(), clip); err != nil {
		s.cfg.Logger.Error("UpdateClip failed during daemon progress", "cab_id", cab.ID, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update clip."})
		return
	}
	if clip.Status != prevStatus {
		s.logClipStatus(clip, true)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDaemonClaimJob(w http.ResponseWriter, r *http.Request) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}

	jobID := r.PathValue("jobId")
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil || job.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetJob failed during daemon claim", "cab_id", cab.ID, "job_id", jobID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Job not found."})
		return
	}
	if job.Status != cloudstore.JobStatusQueued {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Job is not queued."})
		return
	}
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}

	accessToken, err := s.google.ValidArcadeYouTubeAccessToken(r.Context(), s.store, job.ArcadeSlug, job.UserSub)
	if err != nil {
		s.cfg.Logger.Warn("Failed to mint YouTube access token for daemon claim", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "job_id", job.ID, "err", err)
		job.Status = cloudstore.JobStatusFailed
		job.ExpiresAt = time.Now().UTC().Add(cloudstore.JobRetention)
		if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, cloudstore.ErrNotFound) {
			job.ErrorCode = "youtube_not_connected"
			job.ErrorMessage = "Your YouTube authorization for this arcade expired or was revoked. Reconnect YouTube and tap Retry."
		} else {
			job.ErrorCode = "auth_error"
			job.ErrorMessage = "Could not refresh Google access token: " + err.Error()
		}
		if updErr := s.store.UpdateJob(r.Context(), job); updErr != nil {
			s.cfg.Logger.Error("UpdateJob failed after token error", "cab_id", cab.ID, "job_id", job.ID, "err", updErr)
		}
		s.logUploadStatus(job)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": job.ErrorMessage})
		return
	}

	job.Status = cloudstore.JobStatusUploading
	job.ExpiresAt = time.Time{}
	job.StatusDetail = "Claimed by cab daemon · uploading to YouTube…"
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during daemon claim", "cab_id", cab.ID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to claim job."})
		return
	}
	s.logUploadStatus(job)

	description, privacy := job.VideoSettings()
	writeJSON(w, http.StatusOK, map[string]any{
		"job_id":       job.ID,
		"clip_id":      job.ClipID,
		"title":        job.Title,
		"description":  description,
		"privacy":      privacy,
		"access_token": accessToken,
	})
}

func (s *Server) handleDaemonJobProgress(w http.ResponseWriter, r *http.Request) {
	s.updateDaemonJob(w, r, "")
}

func (s *Server) handleDaemonJobComplete(w http.ResponseWriter, r *http.Request) {
	s.updateDaemonJob(w, r, cloudstore.JobStatusDone)
}

func (s *Server) handleDaemonJobFail(w http.ResponseWriter, r *http.Request) {
	s.updateDaemonJob(w, r, cloudstore.JobStatusFailed)
}

func (s *Server) updateDaemonJob(w http.ResponseWriter, r *http.Request, forcedStatus cloudstore.JobStatus) {
	cab, ok := s.authenticateDaemon(w, r)
	if !ok {
		return
	}
	jobID := r.PathValue("jobId")
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil || job.CabID != cab.ID {
		if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Error("GetJob failed during daemon update", "cab_id", cab.ID, "job_id", jobID, "err", err)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Job not found."})
		return
	}

	var req struct {
		Status         cloudstore.JobStatus `json:"status"`
		StatusDetail   string               `json:"status_detail"`
		BytesUploaded  int64                `json:"bytes_uploaded"`
		BytesTotal     int64                `json:"bytes_total"`
		DurationSec    float64              `json:"duration_sec"`
		YouTubeVideoID string               `json:"youtube_video_id"`
		YouTubePrivacy string               `json:"youtube_privacy"`
		ErrorCode      string               `json:"error_code"`
		ErrorMessage   string               `json:"error_message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		s.cfg.Logger.Warn("Invalid JSON in daemon job update", "cab_id", cab.ID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	prevStatus := job.Status
	if forcedStatus != "" {
		job.Status = forcedStatus
	} else if req.Status != "" {
		job.Status = req.Status
	}
	switch job.Status {
	case cloudstore.JobStatusDone, cloudstore.JobStatusFailed:
		if job.ExpiresAt.IsZero() || prevStatus != job.Status {
			job.ExpiresAt = time.Now().UTC().Add(cloudstore.JobRetention)
		}
	case cloudstore.JobStatusQueued, cloudstore.JobStatusUploading:
		job.ExpiresAt = time.Time{}
	}
	if req.StatusDetail != "" || forcedStatus == "" {
		job.StatusDetail = req.StatusDetail
	}
	if req.BytesUploaded > 0 || forcedStatus == "" {
		job.BytesUploaded = req.BytesUploaded
	}
	if req.BytesTotal > 0 {
		job.BytesTotal = req.BytesTotal
	}
	if req.DurationSec > 0 {
		job.DurationSec = req.DurationSec
	}
	if req.YouTubeVideoID != "" {
		job.YouTubeVideoID = req.YouTubeVideoID
	}
	if privacy, ok := cloudstore.ParseVideoPrivacy(req.YouTubePrivacy); ok {
		job.YouTubePrivacy = privacy
	}
	if req.ErrorCode != "" || forcedStatus == "" {
		job.ErrorCode = req.ErrorCode
	}
	if req.ErrorMessage != "" || forcedStatus == "" {
		job.ErrorMessage = req.ErrorMessage
	}

	if job.Status == cloudstore.JobStatusFailed {
		s.cfg.Logger.Warn("Upload job reported failed by cab daemon", "cab_id", cab.ID, "job_id", job.ID, "error_code", job.ErrorCode)
	}

	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during daemon update", "cab_id", cab.ID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update job."})
		return
	}
	if job.Status != prevStatus {
		s.logUploadStatus(job)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
