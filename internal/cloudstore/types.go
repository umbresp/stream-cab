package cloudstore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

var (
	ErrNotFound       = errors.New("not found")
	ErrAlreadyExists  = errors.New("already exists")
	ErrInviteInvalid  = errors.New("invite code invalid")
	ErrLastSuperAdmin = errors.New("cannot remove the last super-admin")
	ErrOwnsArcades    = errors.New("user still owns one or more arcades")
)

// NormalizeIDs trims, skips empties, and deduplicates opaque IDs while preserving order and case.
func NormalizeIDs(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func containsID(list []string, id string) bool {
	target := strings.TrimSpace(id)
	if target == "" {
		return false
	}
	return slices.ContainsFunc(list, func(s string) bool {
		return strings.TrimSpace(s) == target
	})
}

func normalizeInviteCode(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}

// InviteKind enumerates single-use invite code purposes.
type InviteKind string

const (
	InviteSuperAdmin    InviteKind = "super_admin"
	InviteArcadeCreate  InviteKind = "arcade_create"
	InviteArcadeCoAdmin InviteKind = "arcade_coadmin"
)

// InviteCode represents a single-use invite code for creating an arcade or joining as a co-admin.
type InviteCode struct {
	Code          string     `json:"code" firestore:"code"`
	Kind          InviteKind `json:"kind" firestore:"kind"`
	ArcadeSlug    string     `json:"arcade_slug,omitempty" firestore:"arcade_slug"`
	Label         string     `json:"label,omitempty" firestore:"label"`
	CreatedBySub  string     `json:"created_by_sub,omitempty" firestore:"created_by_sub"`
	RedeemedBySub string     `json:"redeemed_by_sub,omitempty" firestore:"redeemed_by_sub"`
	RedeemedAt    time.Time  `json:"redeemed_at,omitempty" firestore:"redeemed_at"`
	CreatedAt     time.Time  `json:"created_at" firestore:"created_at"`
	ExpiresAt     time.Time  `json:"expires_at" firestore:"expires_at"`
}

// Arcade represents a hosted arcade tenant keyed by opaque Google sub identifiers.
type Arcade struct {
	Slug        string    `json:"slug" firestore:"slug"`
	Name        string    `json:"name" firestore:"name"`
	OwnerSub    string    `json:"owner_sub" firestore:"owner_sub"`
	AdminSubs   []string  `json:"admin_subs" firestore:"admin_subs"`
	Timezone    string    `json:"timezone" firestore:"timezone"`
	TitlePrefix string    `json:"title_prefix" firestore:"title_prefix"`
	CreatedAt   time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt   time.Time `json:"updated_at" firestore:"updated_at"`
}

// IsOwner reports whether sub is the arcade owner or a platform super-admin.
func (a Arcade) IsOwner(sub string, superAdminSubs []string) bool {
	target := strings.TrimSpace(sub)
	if target == "" {
		return false
	}
	return containsID(superAdminSubs, target) || strings.TrimSpace(a.OwnerSub) == target
}

// CanAdmin reports whether sub can administer this arcade.
func (a Arcade) CanAdmin(sub string, superAdminSubs []string) bool {
	target := strings.TrimSpace(sub)
	if target == "" {
		return false
	}
	return a.IsOwner(target, superAdminSubs) || containsID(a.AdminSubs, target)
}

// User stores only an opaque Google sub and encrypted OAuth tokens (zero Google PII).
type User struct {
	GoogleSub    string    `json:"google_sub" firestore:"google_sub"`
	RefreshToken string    `json:"-" firestore:"-"`
	AccessToken  string    `json:"-" firestore:"-"`
	TokenExpiry  time.Time `json:"-" firestore:"token_expiry"`
	CreatedAt    time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt    time.Time `json:"updated_at" firestore:"updated_at"`
}

// ArcadeProfile stores a user's single chosen display name and optional YouTube OAuth tokens for an arcade location (zero Google PII).
type ArcadeProfile struct {
	ArcadeSlug          string               `json:"arcade_slug" firestore:"arcade_slug"`
	UserSub             string               `json:"user_sub" firestore:"user_sub"`
	DisplayName         string               `json:"display_name" firestore:"display_name"`
	GameTags            map[string]string    `json:"game_tags,omitempty" firestore:"game_tags,omitempty"`
	GameTagLinkedAt     map[string]time.Time `json:"game_tag_linked_at,omitempty" firestore:"game_tag_linked_at,omitempty"`
	AutoSaveSessions    bool                 `json:"auto_save_sessions,omitempty" firestore:"auto_save_sessions,omitempty"`
	AutoSaveEnabledAt   time.Time            `json:"auto_save_enabled_at,omitempty" firestore:"auto_save_enabled_at,omitempty"`
	Access              PlayerAccess         `json:"access" firestore:"access"`
	YouTubeRefreshToken string               `json:"-" firestore:"-"`
	YouTubeAccessToken  string               `json:"-" firestore:"-"`
	YouTubeTokenExpiry  time.Time            `json:"-" firestore:"youtube_token_expiry"`
	// YouTubeDefaults is empty until the player saves some. Read it through OrStandard. Lists of
	// profiles can leave it out.
	YouTubeDefaults YouTubeDefaults `json:"-" firestore:"youtube_defaults"`
	CreatedAt       time.Time       `json:"created_at" firestore:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at" firestore:"updated_at"`
}

// AccessStatus is where a player stands with an arcade. Empty means they never asked to join.
type AccessStatus string

const (
	AccessPending  AccessStatus = "pending"
	AccessApproved AccessStatus = "approved"
	AccessBlocked  AccessStatus = "blocked"
)

// LiveViewLevel controls how much of a cab's activity and live DVR a player can see.
type LiveViewLevel string

const (
	LiveViewNone       LiveViewLevel = "none"
	LiveViewAnonymized LiveViewLevel = "anonymized"
	LiveViewNames      LiveViewLevel = "names"
	LiveViewFull       LiveViewLevel = "full"
)

// ParseLiveViewLevel parses a LiveViewLevel string.
func ParseLiveViewLevel(raw string) (LiveViewLevel, bool) {
	switch LiveViewLevel(raw) {
	case LiveViewNone, LiveViewAnonymized, LiveViewNames, LiveViewFull:
		return LiveViewLevel(raw), true
	default:
		return "", false
	}
}

// PlayerAccess is what an arcade lets a player do on all of its cabs. AutoSave and LiveView count
// only while Status is AccessApproved. Arcade admins can do everything whatever this says.
type PlayerAccess struct {
	Status        AccessStatus  `json:"status" firestore:"status"`
	AutoSave      bool          `json:"auto_save" firestore:"auto_save"` // Their own songs are saved as clips.
	LiveView      bool          `json:"live_view" firestore:"live_view"` // Legacy boolean mirroring LiveViewLevel == LiveViewFull.
	LiveViewLevel LiveViewLevel `json:"live_view_level,omitempty" firestore:"live_view_level,omitempty"`
	RequestedAt   time.Time     `json:"requested_at" firestore:"requested_at"`
}

// EffectiveLiveViewLevel returns the player's active LiveViewLevel, upgrading legacy approved
// profiles without an explicit level (live_view=true -> full, live_view=false -> anonymized).
func (a PlayerAccess) EffectiveLiveViewLevel() LiveViewLevel {
	if a.Status != AccessApproved {
		return LiveViewNone
	}
	if level, ok := ParseLiveViewLevel(string(a.LiveViewLevel)); ok {
		return level
	}
	if a.LiveView {
		return LiveViewFull
	}
	return LiveViewAnonymized
}

// SetLiveViewLevel sets both LiveViewLevel and the legacy LiveView boolean.
func (a *PlayerAccess) SetLiveViewLevel(level LiveViewLevel) {
	a.LiveViewLevel = level
	a.LiveView = level == LiveViewFull
}

// CanAutoSave reports whether the player's own songs are saved as clips.
func (a PlayerAccess) CanAutoSave() bool { return a.Status == AccessApproved && a.AutoSave }

// CanLiveView reports whether the player can watch cabs and cut clips from their recordings.
func (a PlayerAccess) CanLiveView() bool { return a.EffectiveLiveViewLevel() == LiveViewFull }

// CanViewPlayTimeline reports whether the player can see the cab-header play timeline.
func (a PlayerAccess) CanViewPlayTimeline() bool {
	return a.EffectiveLiveViewLevel() != LiveViewNone
}

// CabHeartbeat reports live daemon, OBS continuous recording, and local DVR status.
type CabHeartbeat struct {
	OBSConnected      bool     `json:"obs_connected"`
	RecordingActive   bool     `json:"recording_active"`
	SplitSupported    bool     `json:"split_supported"`
	RecordingError    string   `json:"recording_error,omitempty"`
	DVRRetentionHours int      `json:"dvr_retention_hours"`
	DVRChunkCount     int      `json:"dvr_chunk_count"`
	DVRSpanSec        float64  `json:"dvr_span_sec"`
	OBSVersion        string   `json:"obs_version,omitempty"`
	DaemonVersion     string   `json:"daemon_version,omitempty"`
	OBSSources        []string `json:"obs_sources,omitempty"`
	// Report is nil from daemons that do not send it.
	Report *CabReport `json:"report,omitempty"`
	SeenAt time.Time  `json:"seen_at"`
}

// Cab represents one arcade capture PC and its live DVR recording state.
type Cab struct {
	ID                string   `json:"id" firestore:"-"`
	ArcadeSlug        string   `json:"arcade_slug" firestore:"arcade_slug"`
	Name              string   `json:"name" firestore:"name"`
	GameType          string   `json:"game_type,omitempty" firestore:"game_type,omitempty"`
	OBSCaptureSource  string   `json:"obs_capture_source,omitempty" firestore:"obs_capture_source,omitempty"`
	OBSSources        []string `json:"obs_sources,omitempty" firestore:"obs_sources,omitempty"`
	AutoSaveDisabled  bool     `json:"auto_save_disabled,omitempty" firestore:"auto_save_disabled,omitempty"`
	LowBitratePreview bool     `json:"low_bitrate_preview,omitempty" firestore:"low_bitrate_preview,omitempty"`
	SetupGameSkipped  bool     `json:"setup_game_skipped,omitempty" firestore:"setup_game_skipped,omitempty"`
	// Zero or nil until an admin saves a value. Read them through LiveHours, ClipDays, ClipLimit,
	// SplitLength and KeepsRecording.
	LiveRetentionHours int   `json:"live_retention_hours,omitempty" firestore:"live_retention_hours,omitempty"`
	ClipRetentionDays  int   `json:"clip_retention_days,omitempty" firestore:"clip_retention_days,omitempty"`
	MaxClipsPerUser    int   `json:"max_clips_per_user,omitempty" firestore:"max_clips_per_user,omitempty"`
	SplitMinutes       int   `json:"split_minutes,omitempty" firestore:"split_minutes,omitempty"`
	KeepRecording      *bool `json:"keep_recording,omitempty" firestore:"keep_recording,omitempty"`
	// LogUpload lets the cab send its diagnostic log to the server.
	LogUpload bool `json:"log_upload,omitempty" firestore:"log_upload,omitempty"`

	Report            *CabReport `json:"report,omitempty" firestore:"report,omitempty"`
	DaemonTokenHash   string     `json:"-" firestore:"daemon_token_hash"`
	OBSConnected      bool       `json:"obs_connected" firestore:"obs_connected"`
	RecordingActive   bool       `json:"recording_active" firestore:"recording_active"`
	SplitSupported    bool       `json:"split_supported" firestore:"split_supported"`
	RecordingError    string     `json:"recording_error,omitempty" firestore:"recording_error"`
	DVRRetentionHours int        `json:"dvr_retention_hours" firestore:"dvr_retention_hours"`
	DVRChunkCount     int        `json:"dvr_chunk_count" firestore:"dvr_chunk_count"`
	DVRSpanSec        float64    `json:"dvr_span_sec" firestore:"dvr_span_sec"`
	OBSVersion        string     `json:"obs_version,omitempty" firestore:"obs_version"`
	DaemonVersion     string     `json:"daemon_version,omitempty" firestore:"daemon_version"`
	LastSeenAt        time.Time  `json:"last_seen_at" firestore:"last_seen_at"`
	ActiveUntil       time.Time  `json:"-" firestore:"active_until"`
	LastSplitAt       time.Time  `json:"last_split_at" firestore:"last_split_at"`
	CreatedAt         time.Time  `json:"created_at" firestore:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at" firestore:"updated_at"`
}

// Online reports whether the cab daemon checked in within the last 45 seconds.
func (c Cab) Online(now time.Time) bool {
	return !c.LastSeenAt.IsZero() && now.Sub(c.LastSeenAt) < 45*time.Second
}

// CabSettings lists the admin-editable cab settings to change. A nil field leaves the stored
// value alone; a non-nil empty string or false is stored.
type CabSettings struct {
	Name              *string
	GameType          *string
	OBSCaptureSource  *string
	AutoSaveDisabled  *bool
	LowBitratePreview *bool
	SetupGameSkipped  *bool

	LiveRetentionHours *int
	ClipRetentionDays  *int
	MaxClipsPerUser    *int
	SplitMinutes       *int
	KeepRecording      *bool
	LogUpload          *bool
}

// DVRChunkMeta describes one local recording chunk (or live-edge snapshot) and its filmstrip metadata.
type DVRChunkMeta struct {
	ID                 string    `json:"id" firestore:"id"`
	Filename           string    `json:"filename" firestore:"filename"`
	StartTime          time.Time `json:"start_time" firestore:"start_time"`
	EndTime            time.Time `json:"end_time" firestore:"end_time"`
	DurationSec        float64   `json:"duration_sec" firestore:"duration_sec"`
	SizeBytes          int64     `json:"size_bytes" firestore:"size_bytes"`
	SpriteFile         string    `json:"-" firestore:"sprite_file,omitempty"`
	SpriteRev          string    `json:"sprite_rev,omitempty" firestore:"sprite_rev,omitempty"`
	Live               bool      `json:"live,omitempty" firestore:"live,omitempty"`
	SpriteCols         int       `json:"sprite_cols" firestore:"sprite_cols"`
	SpriteRows         int       `json:"sprite_rows" firestore:"sprite_rows"`
	SpriteTileW        int       `json:"sprite_tile_w" firestore:"sprite_tile_w"`
	SpriteTileH        int       `json:"sprite_tile_h" firestore:"sprite_tile_h"`
	SpriteIntervalSec  int       `json:"sprite_interval_sec" firestore:"sprite_interval_sec"`
	SpriteFrames       int       `json:"sprite_frames" firestore:"sprite_frames"`
	WaveformPeaks      string    `json:"waveform_peaks,omitempty" firestore:"waveform_peaks,omitempty"`
	WaveformIntervalMs int       `json:"waveform_interval_ms,omitempty" firestore:"waveform_interval_ms,omitempty"`
}

// HLSGeneration describes a contiguous run of fMP4/HLS segments produced from one OBS recording
// generation (init-<ID>.mp4 + seg-<ID>-<FirstSeq+i>.m4s).
type HLSGeneration struct {
	ID          string    `json:"id" firestore:"id"`
	StartTime   time.Time `json:"start_time" firestore:"start_time"`
	FirstSeq    int       `json:"first_seq" firestore:"first_seq"`
	DurationsMs []int     `json:"durations_ms" firestore:"durations_ms"`
}

// DVRAnnotation represents a contiguous time span where one or more raw game tags were detected,
// or where the cab was played in Basic Mode, which has no player accounts.
type DVRAnnotation struct {
	StartTime time.Time `json:"start_time" firestore:"start_time"`
	EndTime   time.Time `json:"end_time" firestore:"end_time"`
	Side      int       `json:"side,omitempty" firestore:"side,omitempty"`
	RawTags   []string  `json:"raw_tags" firestore:"raw_tags"`
	// BasicMode spans have no Side or RawTags.
	BasicMode bool `json:"basic_mode,omitempty" firestore:"basic_mode,omitempty"`
}

// DVRSongPlayer represents one non-rival player's chart and score on a Stage Result screen.
type DVRSongPlayer struct {
	RawTag string `json:"raw_tag,omitempty" firestore:"raw_tag,omitempty"`
	Side   int    `json:"side,omitempty" firestore:"side,omitempty"`
	Chart  string `json:"chart,omitempty" firestore:"chart,omitempty"`
	Score  int    `json:"score,omitempty" firestore:"score,omitempty"`
	// Result is PlayerPassed, PlayerFailed, or "" if unknown.
	Result string `json:"result,omitempty" firestore:"result,omitempty"`
	// Plate is the award a passing player got, such as "ROUGH", or "" if unknown.
	Plate string `json:"plate,omitempty" firestore:"plate,omitempty"`
}

// DVRSongPlayer results.
const (
	PlayerPassed = "passed"
	PlayerFailed = "failed"
	// PlayerUnknown is only for clips. It sets them apart from clips without a result.
	PlayerUnknown = "unknown"
)

// How a song ended.
const (
	SongOutcomeFinished = ""
	SongOutcomeFailed   = "failed"
	// SongOutcomeEndedEarly means play stopped with no result or fail screen, such as a cab reset.
	SongOutcomeEndedEarly = "ended_early"
)

// ResultFor returns how the song ended for one of its players: PlayerPassed, PlayerFailed, or
// PlayerUnknown. A score alone does not make it a pass: only a plate does.
func (s DVRSongAnnotation) ResultFor(p DVRSongPlayer) string {
	switch {
	case s.Outcome == SongOutcomeFailed:
		return PlayerFailed
	case s.Outcome == SongOutcomeFinished && p.Result != "":
		return p.Result
	}
	return PlayerUnknown
}

// DVRSongAnnotation represents a single played song span.
type DVRSongAnnotation struct {
	StartTime time.Time `json:"start_time" firestore:"start_time"`
	EndTime   time.Time `json:"end_time" firestore:"end_time"`
	// TailSec is how much of the end of the range is padding after the last sighting of the
	// song's final screen. It is 0 for daemons that do not pad ranges.
	TailSec float64 `json:"tail_sec,omitempty" firestore:"tail_sec,omitempty"`
	// ResultAt is when the results screen first showed everything that was read from it. It is
	// zero if no score was read. Use ResultTime to find a frame of the results.
	ResultAt time.Time       `json:"result_at,omitzero" firestore:"result_at,omitempty"`
	Outcome  string          `json:"outcome,omitempty" firestore:"outcome,omitempty"`
	Title    string          `json:"title,omitempty" firestore:"title,omitempty"`
	Players  []DVRSongPlayer `json:"players,omitempty" firestore:"players,omitempty"`
}

// SightedEnd returns when the song's final screen was last seen, without padding.
func (s DVRSongAnnotation) SightedEnd() time.Time {
	return s.EndTime.Add(-time.Duration(s.TailSec * float64(time.Second)))
}

// resultMargin keeps ResultTime away from the frames where the final screen fades in or out.
const resultMargin = time.Second

// ResultTime returns a moment when the song's final screen is fully shown, or zero if the song
// ended without one.
func (s DVRSongAnnotation) ResultTime() time.Time {
	if s.Outcome == SongOutcomeEndedEarly {
		return time.Time{}
	}
	at := s.SightedEnd()
	if s.ResultAt.IsZero() {
		at = at.Add(-resultMargin)
	} else if shown := s.ResultAt.Add(resultMargin); shown.Before(at) {
		at = shown
	}
	if at.Before(s.StartTime) {
		return s.StartTime
	}
	return at
}

// CabTimeline holds the latest rolling DVR chunk manifest, HLS generations, and annotations synced by a cab daemon.
type CabTimeline struct {
	CabID                    string              `json:"cab_id" firestore:"cab_id"`
	ArcadeSlug               string              `json:"arcade_slug" firestore:"arcade_slug"`
	Chunks                   []DVRChunkMeta      `json:"chunks" firestore:"chunks"`
	HLSGenerations           []HLSGeneration     `json:"hls_generations,omitempty" firestore:"hls_generations,omitempty"`
	HLSMediaSequence         int64               `json:"hls_media_sequence,omitempty" firestore:"hls_media_sequence,omitempty"`
	HLSDiscontinuitySequence int64               `json:"hls_discontinuity_sequence,omitempty" firestore:"hls_discontinuity_sequence,omitempty"`
	HLSPlaylistEpoch         int64               `json:"hls_playlist_epoch,omitempty" firestore:"hls_playlist_epoch,omitempty"`
	Annotations              []DVRAnnotation     `json:"annotations,omitempty" firestore:"annotations,omitempty"`
	Songs                    []DVRSongAnnotation `json:"songs,omitempty" firestore:"songs,omitempty"`
	UpdatedAt                time.Time           `json:"updated_at" firestore:"updated_at"`
}

// ClipStatus enumerates private extracted clip lifecycle states.
type ClipStatus string

const (
	ClipStatusQueued     ClipStatus = "queued"
	ClipStatusExtracting ClipStatus = "extracting"
	ClipStatusUploading  ClipStatus = "uploading"
	ClipStatusReady      ClipStatus = "ready"
	ClipStatusFailed     ClipStatus = "failed"
)

// ClipSong describes the song that a clip shows, for the player whose clip it is. Anything that
// could not be read is empty.
type ClipSong struct {
	Title  string `json:"title,omitempty" firestore:"title,omitempty"`
	Player string `json:"player,omitempty" firestore:"player,omitempty"` // The game tag without its number.
	Chart  string `json:"chart,omitempty" firestore:"chart,omitempty"`
	Score  int    `json:"score,omitempty" firestore:"score,omitempty"`
	Plate  string `json:"plate,omitempty" firestore:"plate,omitempty"`
}

// Clip represents a private MP4 clip, kept for its cab's clip retention, stored on the cab PC and streamed over the tunnel.
type Clip struct {
	ID            string     `json:"id" firestore:"id"`
	ArcadeSlug    string     `json:"arcade_slug" firestore:"arcade_slug"`
	CabID         string     `json:"cab_id" firestore:"cab_id"`
	CabName       string     `json:"cab_name,omitempty" firestore:"cab_name"`
	UserSub       string     `json:"user_sub" firestore:"user_sub"`
	Title         string     `json:"title" firestore:"title"`
	StartTime     time.Time  `json:"start_time" firestore:"start_time"`
	EndTime       time.Time  `json:"end_time" firestore:"end_time"`
	DurationSec   float64    `json:"duration_sec" firestore:"duration_sec"`
	SizeBytes     int64      `json:"size_bytes" firestore:"size_bytes"`
	BytesUploaded int64      `json:"bytes_uploaded" firestore:"bytes_uploaded"`
	Status        ClipStatus `json:"status" firestore:"status"`
	StatusDetail  string     `json:"status_detail" firestore:"status_detail"`
	ErrorMessage  string     `json:"error_message,omitempty" firestore:"error_message"`
	AutoSaved     bool       `json:"auto_saved,omitempty" firestore:"auto_saved,omitempty"`
	// Result is PlayerPassed, PlayerFailed, or PlayerUnknown for a clip of a song. It is "" for
	// other clips, and for clips from before it was saved.
	Result string `json:"result,omitempty" firestore:"result,omitempty"`
	// Song is nil for clips that are not of one song, and for clips from before it was saved.
	Song      *ClipSong `json:"song,omitempty" firestore:"song,omitempty"`
	CreatedAt time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt time.Time `json:"updated_at" firestore:"updated_at"`
	ExpiresAt time.Time `json:"expires_at" firestore:"expires_at"`
}

// JobRetention is how long finished or failed YouTube upload jobs are kept before automatic pruning.
const JobRetention = 30 * 24 * time.Hour

// JobStatus enumerates YouTube upload job lifecycle states.
type JobStatus string

const (
	JobStatusQueued    JobStatus = "queued"
	JobStatusUploading JobStatus = "uploading"
	JobStatusDone      JobStatus = "done"
	JobStatusFailed    JobStatus = "failed"
)

// VideoPrivacy is who can watch an uploaded video, in YouTube's own words.
type VideoPrivacy string

const (
	VideoPublic   VideoPrivacy = "public"
	VideoUnlisted VideoPrivacy = "unlisted"
	VideoPrivate  VideoPrivacy = "private"
)

// DefaultVideoDescription describes videos whose player did not write anything else.
const DefaultVideoDescription = "Exported from Stream Cab DVR."

// ParseVideoPrivacy parses a VideoPrivacy string.
func ParseVideoPrivacy(raw string) (VideoPrivacy, bool) {
	switch p := VideoPrivacy(raw); p {
	case VideoPublic, VideoUnlisted, VideoPrivate:
		return p, true
	default:
		return "", false
	}
}

// YouTubeDefaults is what the upload dialog starts with for a player.
type YouTubeDefaults struct {
	// TitleTemplate makes titles out of a clip's song, such as "{song} {chart}". The website fills it
	// in. If it is empty, videos are called what their clips are.
	TitleTemplate string       `json:"title_template" firestore:"title_template"`
	Description   string       `json:"description" firestore:"description"`
	Privacy       VideoPrivacy `json:"privacy" firestore:"privacy"`
}

// OrStandard returns the standard settings for players who never saved their own.
func (d YouTubeDefaults) OrStandard() YouTubeDefaults {
	if d.Privacy == "" {
		return YouTubeDefaults{Description: DefaultVideoDescription, Privacy: VideoUnlisted}
	}
	return d
}

// Job represents a YouTube upload job queued on the server and executed directly by the cab daemon.
type Job struct {
	ID             string    `json:"id" firestore:"id"`
	ArcadeSlug     string    `json:"arcade_slug" firestore:"arcade_slug"`
	CabID          string    `json:"cab_id" firestore:"cab_id"`
	CabName        string    `json:"cab_name,omitempty" firestore:"cab_name"`
	ClipID         string    `json:"clip_id" firestore:"clip_id"`
	UserSub        string    `json:"user_sub" firestore:"user_sub"`
	Title          string    `json:"title" firestore:"title"`
	Status         JobStatus `json:"status" firestore:"status"`
	StatusDetail   string    `json:"status_detail" firestore:"status_detail"`
	BytesUploaded  int64     `json:"bytes_uploaded" firestore:"bytes_uploaded"`
	BytesTotal     int64     `json:"bytes_total" firestore:"bytes_total"`
	DurationSec    float64   `json:"duration_sec" firestore:"duration_sec"`
	YouTubeVideoID string    `json:"youtube_video_id,omitempty" firestore:"youtube_video_id"`
	ErrorCode      string    `json:"error_code,omitempty" firestore:"error_code"`
	ErrorMessage   string    `json:"error_message,omitempty" firestore:"error_message"`
	Archived       bool      `json:"archived,omitempty" firestore:"archived,omitempty"`
	CanRetry       bool      `json:"can_retry" firestore:"-"`
	CreatedAt      time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt      time.Time `json:"updated_at" firestore:"updated_at"`
	ExpiresAt      time.Time `json:"expires_at,omitzero" firestore:"expires_at"`

	// Description and Privacy are what the player chose. Read them through VideoSettings.
	Description string       `json:"description,omitempty" firestore:"description"`
	Privacy     VideoPrivacy `json:"privacy,omitempty" firestore:"privacy"`
	// YouTubePrivacy is what the video ended up with, which can be stricter than Privacy. It is empty
	// until the upload is done, and for older cabs, which upload everything as unlisted.
	YouTubePrivacy VideoPrivacy `json:"youtube_privacy,omitempty" firestore:"youtube_privacy"`
}

// VideoSettings returns the description and privacy for the video. Jobs from before players could
// choose them have no Privacy, and get the defaults.
func (j Job) VideoSettings() (description string, privacy VideoPrivacy) {
	if j.Privacy == "" {
		return DefaultVideoDescription, VideoUnlisted
	}
	return j.Description, j.Privacy
}

// IsTerminal reports whether the upload job has finished (done or failed).
func (j Job) IsTerminal() bool {
	return j.Status == JobStatusDone || j.Status == JobStatusFailed
}

// EffectiveExpiresAt returns when a terminal upload job expires (falling back to
// UpdatedAt/CreatedAt + JobRetention for legacy jobs without ExpiresAt), or zero for active jobs.
func (j Job) EffectiveExpiresAt() time.Time {
	if !j.IsTerminal() {
		return time.Time{}
	}
	if !j.ExpiresAt.IsZero() {
		return j.ExpiresAt.UTC()
	}
	anchor := j.UpdatedAt
	if anchor.IsZero() {
		anchor = j.CreatedAt
	}
	if anchor.IsZero() {
		return time.Time{}
	}
	return anchor.UTC().Add(JobRetention)
}

// IsExpired reports whether a terminal upload job is past its retention window at now.
func (j Job) IsExpired(now time.Time) bool {
	exp := j.EffectiveExpiresAt()
	return !exp.IsZero() && !exp.After(now.UTC())
}

// CommandStatus enumerates remote cab command states.
type CommandStatus string

const (
	CommandPending CommandStatus = "pending"
	CommandRunning CommandStatus = "running"
	CommandDone    CommandStatus = "done"
	CommandFailed  CommandStatus = "failed"
)

// Command represents a short-lived control command from the server to a cab daemon.
type Command struct {
	ID             string        `json:"id" firestore:"id"`
	ArcadeSlug     string        `json:"arcade_slug" firestore:"arcade_slug"`
	CabID          string        `json:"cab_id" firestore:"cab_id"`
	Type           string        `json:"type" firestore:"type"`
	RequestedBySub string        `json:"requested_by_sub" firestore:"requested_by_sub"`
	Status         CommandStatus `json:"status" firestore:"status"`
	StatusDetail   string        `json:"status_detail,omitempty" firestore:"status_detail"`
	ErrorMessage   string        `json:"error_message,omitempty" firestore:"error_message"`
	ResultJSON     string        `json:"result_json,omitempty" firestore:"result_json,omitempty"`
	CreatedAt      time.Time     `json:"created_at" firestore:"created_at"`
	UpdatedAt      time.Time     `json:"updated_at" firestore:"updated_at"`
	ExpiresAt      time.Time     `json:"expires_at" firestore:"expires_at"`
}

// Store abstracts persistence across Firestore (production) and SQLite (local dev/tests).
type Store interface {
	Close() error

	// Platform super-admins
	ListSuperAdminSubs(ctx context.Context) ([]string, error)
	AddSuperAdmin(ctx context.Context, userSub string) error
	RemoveSuperAdmin(ctx context.Context, userSub string) error

	// Invite codes
	CreateInviteCode(ctx context.Context, inv InviteCode) error
	GetInviteCode(ctx context.Context, code string) (InviteCode, error)
	ListInviteCodes(ctx context.Context, kind InviteKind, arcadeSlug string) ([]InviteCode, error)
	RedeemInviteCode(ctx context.Context, code, userSub string, expectedKind InviteKind, expectedSlug string) (InviteCode, error)
	DeleteInviteCode(ctx context.Context, code string) error

	// Arcades
	CreateArcade(ctx context.Context, a Arcade) error
	UpsertArcade(ctx context.Context, a Arcade) error
	// UpdateArcade applies update to an existing arcade in a transaction and returns the result.
	// update may run more than once, and an error from it cancels the change. It returns
	// ErrNotFound if the arcade does not exist.
	UpdateArcade(ctx context.Context, slug string, update func(*Arcade) error) (Arcade, error)
	GetArcade(ctx context.Context, slug string) (Arcade, error)
	ListArcades(ctx context.Context) ([]Arcade, error)
	ListArcadesByAdminSub(ctx context.Context, userSub string) ([]Arcade, error)
	// DeleteArcade also deletes its player profiles, so that a new arcade with the same slug starts
	// with no players.
	DeleteArcade(ctx context.Context, slug string) error

	// Arcade profiles
	UpsertArcadeProfile(ctx context.Context, p ArcadeProfile) error
	GetArcadeProfile(ctx context.Context, arcadeSlug, userSub string) (ArcadeProfile, error)
	// UpdateArcadeProfileAccess applies update to a player's access in a transaction and returns the
	// result. update may run more than once, and an error from it cancels the change. It returns
	// ErrNotFound if the player has no profile in the arcade.
	UpdateArcadeProfileAccess(ctx context.Context, arcadeSlug, userSub string, update func(*PlayerAccess) error) (PlayerAccess, error)
	ListArcadeProfiles(ctx context.Context, arcadeSlug string) ([]ArcadeProfile, error)
	ListArcadeProfilesByUser(ctx context.Context, userSub string) ([]ArcadeProfile, error)
	SetArcadeProfileGameTag(ctx context.Context, arcadeSlug, userSub, gameType, tag string) error
	// EnsureArcadeProfileGameTagLinkedAt records at for gameType only if no linked-at timestamp
	// exists yet, returning the effective stored timestamp.
	EnsureArcadeProfileGameTagLinkedAt(ctx context.Context, arcadeSlug, userSub, gameType string, at time.Time) (time.Time, error)
	UpdateArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub, accessToken, refreshToken string, expiry time.Time) error
	ClearArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub string) error
	// UpdateArcadeProfileYouTubeDefaults works like UpdateArcadeProfileAccess.
	UpdateArcadeProfileYouTubeDefaults(ctx context.Context, arcadeSlug, userSub string, update func(*YouTubeDefaults) error) (YouTubeDefaults, error)

	// Users & sessions
	UpsertUser(ctx context.Context, u User) error
	GetUser(ctx context.Context, googleSub string) (User, error)
	CreateSession(ctx context.Context, userSub string, ttl time.Duration) (string, error)
	GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error)
	DeleteSession(ctx context.Context, rawToken string) error
	// DeleteUser removes a user's sessions, profiles, clips (returned so cabs can delete files),
	// jobs, problem reports, co-admin memberships, and non-last super-admin entry. Returns ErrOwnsArcades if the
	// user owns any arcade or ErrLastSuperAdmin if they are the sole super-admin.
	DeleteUser(ctx context.Context, userSub string) ([]Clip, error)

	// Cabs
	// UpsertCab creates a cab or replaces an existing one's values. It must not be used to save a
	// loaded cab, because that can restore stale settings or an old token.
	UpsertCab(ctx context.Context, c Cab) error
	// UpdateCabSettings changes only the supplied settings and updated_at. It never creates a cab
	// and returns ErrNotFound if the cab is missing.
	UpdateCabSettings(ctx context.Context, cabID string, settings CabSettings) error
	// SetCabTokenHash changes only the daemon token hash and updated_at. It never creates a cab
	// and returns ErrNotFound if the cab is missing.
	SetCabTokenHash(ctx context.Context, cabID, hash string) error
	GetCab(ctx context.Context, cabID string) (Cab, error)
	GetCabByTokenHash(ctx context.Context, tokenHash string) (Cab, error)
	ListCabsByArcade(ctx context.Context, arcadeSlug string) ([]Cab, error)
	DeleteCab(ctx context.Context, cabID string) error
	UpdateCabHeartbeat(ctx context.Context, cabID string, hb CabHeartbeat) error
	TouchCabActivity(ctx context.Context, cabID string, activeUntil time.Time) error
	TouchCabSplit(ctx context.Context, cabID string, splitAt time.Time) error

	// Cab timelines
	UpsertCabTimeline(ctx context.Context, tl CabTimeline) error
	GetCabTimeline(ctx context.Context, cabID string) (CabTimeline, error)

	// Private clips
	CreateClip(ctx context.Context, c Clip) error
	UpdateClip(ctx context.Context, c Clip) error
	GetClip(ctx context.Context, clipID string) (Clip, error)
	DeleteClip(ctx context.Context, clipID string) error
	ListClipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Clip, error)
	ListPendingClipsByCab(ctx context.Context, cabID string, limit int) ([]Clip, error)
	// RequeueStaleExtractingClips resets clips stuck in extracting since before staleBefore back
	// to queued, updating updated_at to now, and returns how many clips were requeued.
	RequeueStaleExtractingClips(ctx context.Context, cabID string, staleBefore, now time.Time) (int, error)

	// Auto-save claims mark songs that were already saved, even if the clip is gone by now.

	// ListAutoSaveClaims returns which of claimIDs exist and have not expired.
	ListAutoSaveClaims(ctx context.Context, claimIDs []string) (map[string]bool, error)
	// CreateAutoSavedClip creates the claim and the clip together, or neither of them. It returns false
	// if the claim already exists.
	CreateAutoSavedClip(ctx context.Context, c Clip, claimID string, claimExpiresAt time.Time) (bool, error)

	// YouTube upload jobs
	CreateJob(ctx context.Context, j Job) error
	UpdateJob(ctx context.Context, j Job) error
	GetJob(ctx context.Context, jobID string) (Job, error)
	ListJobsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Job, error)
	ListPendingJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error)
	// ListActiveJobsByCab returns queued and uploading jobs for cabID ordered oldest first.
	ListActiveJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error)

	// Remote cab commands
	CreateCommand(ctx context.Context, cmd Command) error
	GetCommand(ctx context.Context, cmdID string) (Command, error)
	UpdateCommand(ctx context.Context, cmd Command) error
	ListPendingCommandsByCab(ctx context.Context, cabID string, now time.Time) ([]Command, error)

	// Diagnostic log and problem reports
	// GetLogSettings returns the zero value if a super-admin never changed them.
	GetLogSettings(ctx context.Context) (LogSettings, error)
	SetLogSettings(ctx context.Context, ls LogSettings) error
	// CreateProblemReport returns ErrAlreadyExists if the code is taken.
	CreateProblemReport(ctx context.Context, r ProblemReport) error
	GetProblemReport(ctx context.Context, code string) (ProblemReport, error)
	CountProblemReports(ctx context.Context, userSub string, since time.Time) (int, error)

	// Maintenance
	PurgeExpired(ctx context.Context, now time.Time) (int64, error)
}
