export type ArcadeMode = "" | "player" | "admin";

export interface HubPageConfig {
  base_url: string;
  host: string;
  github_repo: string;
  version: string;
  contact_email: string;
  slug: string;
  name: string;
  mode: ArcadeMode;
  /** This page is the public demo. */
  demo: boolean;
  /** The server offers the public demo. */
  demo_available: boolean;
}

export interface RecentArcade {
  slug: string;
  name: string;
  lastVisited?: number;
}

export interface DirectoryEntry {
  slug: string;
  name: string;
}

export type InviteKind = "super_admin" | "arcade_create" | "arcade_coadmin";

export interface InviteCodeItem {
  code: string;
  kind: InviteKind;
  arcade_slug?: string;
  label?: string;
  created_by_sub?: string;
  redeemed_by_sub?: string;
  redeemed_at?: string;
  created_at: string;
  expires_at: string;
}

export interface PlatformUser {
  sub: string;
}

export interface PlatformArcadeSummary {
  slug: string;
  name: string;
  timezone: string;
  title_prefix: string;
  coadmin_count?: number;
  created_at?: string;
}

export interface PlatformMeResponse {
  authenticated: boolean;
  oauth_configured: boolean;
  needs_bootstrap?: boolean;
  user?: PlatformUser;
  is_super_admin: boolean;
  super_admin_subs?: string[];
  my_arcades: PlatformArcadeSummary[];
  all_arcades?: PlatformArcadeSummary[];
  invite_codes?: InviteCodeItem[];
}

export interface SlugCheckResponse {
  available: boolean;
  error?: string;
}

export interface CreateArcadeRequest {
  invite_code?: string;
  name: string;
  slug: string;
  timezone: string;
  title_prefix: string;
}

export interface CreateArcadeResponse {
  arcade: PlatformArcadeSummary;
}

export interface CreateInviteResponse {
  invite: InviteCodeItem;
}

export interface RedeemInviteResponse {
  kind: "super_admin" | "arcade_coadmin";
  is_super_admin?: boolean;
  arcade?: PlatformArcadeSummary;
}

export interface RedeemCoAdminResponse {
  arcade: PlatformArcadeSummary;
}

export interface ArcadeInfo {
  slug: string;
  name: string;
  timezone: string;
  title_prefix: string;
}

export interface UserProfile {
  sub: string;
  display_name?: string;
  is_arcade_admin: boolean;
  access: PlayerAccess;
  youtube_connected: boolean;
  needs_reconnect: boolean;
  youtube_defaults: YouTubeDefaults;
  game_tags?: Record<string, string>;
}

export type AccessStatus = "none" | "pending" | "approved" | "blocked";
export type LiveViewLevel = "none" | "anonymized" | "names" | "full";

/** What the arcade lets a player do on all of its cabs. */
export interface PlayerAccess {
  status: AccessStatus;
  /** Their own songs are saved as clips. */
  auto_save: boolean;
  /** They can watch cabs and cut clips from the recording. */
  live_view: boolean;
  live_view_level: LiveViewLevel;
}

export interface PlayTimelineSpan {
  side: 1 | 2;
  start_time: string;
  end_time: string;
  label?: string;
  mapped?: boolean;
  is_me?: boolean;
  basic_mode?: boolean;
}

export interface PlayTimeline {
  window_start: string;
  window_end: string;
  anonymized: boolean;
  spans: PlayTimelineSpan[];
}

/** Storage settings of a cab that players notice. */
export interface CabLimits {
  clip_retention_days: number;
  max_clips_per_user: number;
  /** Live view footage is being deleted early to make room. */
  low_space: boolean;
  auto_save_paused: boolean;
}

/** One OBS setting that differs from what Stream Cab recommends. */
export interface OBSChange {
  label: string;
  current: string;
  desired: string;
}

/** What a cab measured on its disks. Rates are 0 until there is enough footage. */
export interface CabStorage {
  recordings_free_bytes: number;
  recordings_total_bytes: number;
  data_free_bytes: number;
  data_total_bytes: number;
  /** OBS recordings and Stream Cab's own files share one drive. */
  same_drive: boolean;
  recordings_bytes: number;
  preview_bytes: number;
  clips_bytes: number;
  recordings_bytes_per_hour: number;
  preview_bytes_per_hour: number;
  clip_bytes_per_day: number;
  /** How much live view the cab keeps now. */
  live_hours: number;
  low_space: boolean;
  auto_save_paused: boolean;
}

export interface CabView extends CabLimits {
  id: string;
  name: string;
  game_type?: string;
  obs_capture_source?: string;
  obs_sources?: string[];
  auto_save_disabled?: boolean;
  low_bitrate_preview?: boolean;
  online: boolean;
  obs_connected: boolean;
  recording_active: boolean;
  split_supported: boolean;
  recording_error?: string;
  dvr_chunk_count: number;
  dvr_retention_hours: number;
  dvr_span_sec: number;
  last_seen_at: string;
  play_timeline?: PlayTimeline;
}

export interface GameProfile {
  id: string;
  name: string;
}

export interface DVRAnnotationPlayer {
  label: string;
  raw_tag: string;
  mapped: boolean;
  is_me: boolean;
}

export interface DVRAnnotationItem {
  start_time: string;
  end_time: string;
  side?: number;
  players: DVRAnnotationPlayer[];
  /** The cab was played in Basic Mode, which has no player accounts. */
  basic_mode?: boolean;
}

export interface DVRSongPlayer {
  label: string;
  raw_tag?: string;
  side?: number;
  chart?: string;
  score?: number;
  /** Absent if unknown. */
  result?: "passed" | "failed";
  /** Award for passing, such as "ROUGH". */
  plate?: string;
  mapped: boolean;
  is_me: boolean;
}

export interface DVRSongItem {
  start_time: string;
  end_time: string;
  /** A moment when the song's results are on screen. Absent if they never were. */
  result_at?: string;
  /** Absent for songs that finished normally. */
  outcome?: "failed" | "ended_early";
  title: string;
  players: DVRSongPlayer[];
}

export interface TestDetectionRegion {
  key: string;
  label: string;
  ocr_text: string;
  /** Box position as fractions of the frame; absent from daemons before v0.6.16. */
  x?: number;
  y?: number;
  w?: number;
  h?: number;
  image_data_url?: string;
}

export interface TestDetectionSongPlayer {
  raw_tag?: string;
  side?: number;
  chart?: string;
  score?: number;
  plate?: string;
}

export interface TestDetectionSong {
  title?: string;
  players?: TestDetectionSongPlayer[];
}

export interface TestDetectionResult {
  tags: string[];
  ignored_rivals?: string[];
  is_stage_result?: boolean;
  song?: TestDetectionSong;
  regions?: TestDetectionRegion[];
  frame_data_url?: string;
}

export interface JoinResponse {
  display_name: string;
  access: PlayerAccess;
}

export interface DVRChunkItem {
  id: string;
  filename: string;
  start_time: string;
  end_time: string;
  duration_sec: number;
  size_bytes: number;
  sprite_url?: string;
  sprite_rev?: string;
  live?: boolean;
  sprite_cols: number;
  sprite_rows: number;
  sprite_tile_w: number;
  sprite_tile_h: number;
  sprite_interval_sec: number;
  sprite_frames: number;
  /** Left out of finished chunks. If waveform_interval_ms is set, getWaveforms has theirs. */
  waveform_peaks?: string;
  waveform_interval_ms?: number;
}

export interface WaveformItem {
  chunk_id: string;
  peaks: string;
}

export interface HLSGenerationItem {
  id: string;
  start_time: string;
  first_seq: number;
  durations_ms: number[];
}

export interface CabTimelineResponse {
  cab: CabView;
  chunks: DVRChunkItem[];
  hls_generations?: HLSGenerationItem[];
  hls_playlist_url?: string;
  annotations?: DVRAnnotationItem[];
  songs?: DVRSongItem[];
}

export type ClipStatus = "queued" | "extracting" | "uploading" | "ready" | "failed";

export type ClipResult = "passed" | "failed" | "unknown";

/** The song that a clip shows. Anything that could not be read is absent. */
export interface ClipSong {
  title?: string;
  /** The game tag without its number. */
  player?: string;
  chart?: string;
  score?: number;
  plate?: string;
}

export interface ClipItem {
  id: string;
  cab_id: string;
  cab_name?: string;
  title: string;
  start_time: string;
  end_time: string;
  duration_sec: number;
  size_bytes: number;
  bytes_uploaded: number;
  status: ClipStatus;
  status_detail: string;
  error_message?: string;
  auto_saved?: boolean;
  /** How the song ended for the player. Absent for clips that are not of a song, and for older clips. */
  result?: ClipResult;
  /** Absent for clips that are not of one song, and for older clips. */
  song?: ClipSong;
  video_url?: string;
  download_url?: string;
  thumbnail_url?: string;
  created_at: string;
  updated_at: string;
  expires_at: string;
}

export interface ExtractClipRequest {
  start_time: string;
  end_time: string;
  title: string;
  /** Set for a clip of a song from the timeline. */
  result?: ClipResult;
  song?: ClipSong;
  /** The clip that the player agreed to delete to make room. */
  replace_clip_id?: string;
}

/** The clip that has to go before a full cab can save another. */
export interface ReplaceableClip {
  id: string;
  title: string;
  created_at: string;
}

export type JobStatus = "queued" | "uploading" | "done" | "failed";

/** Who can watch a video on YouTube. */
export type VideoPrivacy = "public" | "unlisted" | "private";

/** The settings of an upload other than its title. */
export interface VideoOptions {
  description: string;
  privacy: VideoPrivacy;
}

/** What the upload dialog starts with. */
export interface YouTubeDefaults extends VideoOptions {
  /** Such as "{song} {chart}". Empty to use each clip's own title. See lib/titleTemplate.ts. */
  title_template: string;
}

export interface JobItem {
  id: string;
  cab_id: string;
  cab_name?: string;
  clip_id: string;
  title: string;
  status: JobStatus;
  status_detail: string;
  bytes_uploaded: number;
  bytes_total: number;
  duration_sec: number;
  youtube_video_id?: string;
  /** What the player chose. Not set for uploads from before they could. */
  privacy?: VideoPrivacy;
  /** What the video ended up with, once the upload is done. Not set by older cabs. */
  youtube_privacy?: VideoPrivacy;
  error_code?: string;
  error_message?: string;
  archived?: boolean;
  can_retry: boolean;
  created_at: string;
  updated_at: string;
  expires_at?: string;
}

export interface MeResponse {
  authenticated: boolean;
  oauth_configured: boolean;
  arcade: ArcadeInfo;
  supported_games?: GameProfile[];
  user?: UserProfile;
  cabs?: CabView[];
  clips?: ClipItem[];
  jobs?: JobItem[];
  /** People waiting for access. Only sent to admins. */
  access_requests?: AdminPlayer[];
}

export type CommandStatusValue = "pending" | "running" | "done" | "failed";

export interface CommandStatus {
  id: string;
  cab_id: string;
  type: string;
  status: CommandStatusValue;
  status_detail?: string;
  error_message?: string;
  result_json?: string;
  created_at: string;
  updated_at: string;
  expires_at: string;
}

export interface AdminArcadeSettings {
  slug: string;
  name: string;
  timezone: string;
  title_prefix: string;
  coadmin_count: number;
}

export type OBSState =
  | "not_installed"
  | "not_running"
  | "websocket_disabled"
  | "auth_failed"
  | "connected";

export interface AdminCabSummary extends CabLimits {
  /** The cab's version follows the storage and recording settings. */
  controllable: boolean;
  diagnostics_reported: boolean;
  obs_state?: OBSState;
  obs_running?: boolean;
  obs_detail?: string;
  obs_restart_required?: boolean;
  ffmpeg_available: boolean;
  winget_available: boolean;
  live_retention_hours: number;
  split_minutes: number;
  keep_recording: boolean;
  obs_changes: OBSChange[];
  storage?: CabStorage;
  /** The cab may send its diagnostic log to Stream Cab. */
  log_upload: boolean;
  /** The cab's version keeps a diagnostic log. */
  logs_supported: boolean;
  id: string;
  name: string;
  game_type?: string;
  obs_capture_source?: string;
  obs_sources?: string[];
  auto_save_disabled?: boolean;
  low_bitrate_preview?: boolean;
  setup_game_skipped?: boolean;
  online: boolean;
  obs_connected: boolean;
  recording_active: boolean;
  split_supported: boolean;
  recording_error?: string;
  dvr_chunk_count: number;
  dvr_retention_hours: number;
  dvr_span_sec: number;
  obs_version?: string;
  daemon_version?: string;
  last_seen_at: string;
}

/** Admins have every permission, whatever their own entry said before. */
export type PlayerRole = "player" | "admin" | "owner" | "super_admin";

export interface AdminPlayer extends PlayerAccess {
  user_sub: string;
  display_name: string;
  role: PlayerRole;
  requested_at?: string;
  game_tags?: Record<string, string>;
}

export interface AdminUnmappedTag {
  game_type: string;
  tag: string;
  last_seen_at: string;
  cab_name: string;
}

export interface AdminOverviewResponse {
  arcade: AdminArcadeSettings;
  is_arcade_owner: boolean;
  players: AdminPlayer[];
  recent_unmapped_tags: AdminUnmappedTag[];
  coadmin_invites: InviteCodeItem[];
  supported_games: GameProfile[];
  server_version: string;
  desired_daemon_version: string;
  public_url: string;
  cabs: AdminCabSummary[];
}

export interface UpdateArcadeSettingsRequest {
  name: string;
  timezone: string;
  title_prefix: string;
}

export interface UpdateArcadeSettingsResponse {
  arcade: AdminArcadeSettings;
}

export interface CreateCabRequest {
  id: string;
  name: string;
}

export interface CreateCabResponse {
  cab: { id: string; name: string };
}

export interface CabLogsResponse {
  lines: string[];
  truncated: boolean;
  total_bytes: number;
}

export interface UpdateCabRequest {
  name?: string;
  game_type?: string;
  obs_capture_source?: string;
  auto_save_disabled?: boolean;
  low_bitrate_preview?: boolean;
  setup_game_skipped?: boolean;
}

export interface UpdateCabStorageRequest {
  live_retention_hours: number;
  clip_retention_days: number;
  max_clips_per_user: number;
}

export interface UpdateCabRecordingRequest {
  split_minutes?: number;
  keep_recording?: boolean;
}

/** Like ReportProblems in internal/events/schema.go. */
export type ReportProblem =
  | "missing_clip"
  | "wrong_song"
  | "cut_short"
  | "wrong_player"
  | "bad_video"
  | "wont_play"
  | "upload_failed"
  | "other";

/** What went wrong, with either a clip or a cab and roughly when they played there. */
export type CreateReportRequest = { problem: ReportProblem; note: string } & (
  | { clip_id: string }
  | { cab_id: string; time: string }
);

export interface CreateReportResponse {
  /** Finds the report, for example SC-7F3K. */
  code: string;
  expires_at: string;
}

export type LogArea = "recording" | "songs" | "clips" | "uploads" | "connection" | "website";
export type LogLevel = "off" | "errors" | "all";

export interface LogUsage {
  arcade: string;
  /** Empty for what the server logs about the arcade itself. */
  cab: string;
  arcade_name?: string;
  cab_name?: string;
  bytes: number;
  days: number;
  oldest: string;
  newest: string;
  /** The cab's admin lets it send its log. */
  upload: boolean;
}

export type LogSettings =
  | { available: false }
  | {
      available: true;
      enabled: boolean;
      areas: Record<LogArea, LogLevel>;
      usage: LogUsage[];
      total_bytes: number;
      max_bytes: number;
      /** The first day that is still stored, for example 2026-12-16. Empty if nothing is. */
      oldest: string;
      retention_days: number;
    };

export interface UpdateLogSettingsRequest {
  enabled?: boolean;
  areas?: Partial<Record<LogArea, LogLevel>>;
}

export interface UpdateCabResponse {
  cab: { id: string; name: string };
}

export interface UpdatePlayerRequest {
  status?: "approved" | "blocked";
  auto_save?: boolean;
  live_view?: boolean;
  live_view_level?: LiveViewLevel;
}

export interface UpdatePlayerResponse {
  player: AdminPlayer;
}

export interface RotateTokenResponse {
  ok: boolean;
}
