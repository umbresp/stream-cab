# Stream Cab — Design Doc

## Goal

Give any arcade or rhythm-game community clean player and operator URLs (`/<slug>` and `/admin`) for scrubbing a continuous OBS DVR timeline (6 hours by default), extracting private, self-deleting MP4 clips of any length, and optionally uploading chosen clips directly to players' **personal YouTube accounts** (**unlisted** by default)—with **zero Google PII** collected (`openid` only), **zero OAuth secrets on arcade PCs**, and **zero inbound ports** on arcade networks.

## Architecture

```text
Player's Phone ──HTTPS──▶ Stream Cab Server — Ubuntu VPS + Caddy + systemd (cmd/server)
                            │  • Automatic HTTPS via Caddy + hardened systemd unit
                            │  • First-party session cookies (HttpOnly, SameSite=Lax)
                            │  • Google OAuth: openid (sign-in) + optional youtube.upload
                            │    (zero email/name/profile requested or stored)
                            │  • Serves embedded React web UI (internal/webui)
                            │  • Firestore (or SQLite locally):
                            │      - invite_codes (super_admin, arcade_create, arcade_coadmin)
                            │      - arcades, arcades/{slug}/profiles (display_name, access), users
                            │      - cabs
                            │      - cab_timelines (chunks, compact HLS generations, annotations)
                            │      - clips, jobs, commands
                            │  • Bounded 4 GB LRU disk cache (DATA_DIR/cache) + singleflight:
                            │      - relays HLS fMP4 segments, 240×136 filmstrips & private MP4 clips
                            ▲
                            │ Outbound HTTPS only (adaptive 15s idle / 2s active heartbeat
                            │   + always-on WebSocket/HTTP2 tunnel for on-demand media reads)
                            │ Authenticated with one revocable per-cab Bearer token
                            │
Windows OBS PC (cmd/daemon -> stream-cab-daemon.exe)
   ├── Windows DPAPI Vault (data-daemon/daemon-secrets.dpapi: cab_token + obs_ws_password ONLY)
   ├── OBS WebSocket v5 client (ws://127.0.0.1:4455)
   │     ├── Auto-detects GetRecordDirectory & GetRecordStatus (optional auto-start recording)
   │     ├── Watches RecordFileChanged / RecordStateChanged for closed .mkv chunks
   │     └── Serialized SplitRecordFile for live-edge clip extraction & Admin Test DVR Split
   ├── Media & DVR Manager (internal/media)
   │     ├── Live HLS tailer: tails active .mkv into ffmpeg -> ~4s fMP4 segments (1-24h retention)
   │     ├── Backfills recent finalized .mkv chunks on startup; optional 720p30 low-bitrate mode
   │     ├── Compact 240×136 filmstrip JPEGs & audio waveform peaks (refreshed near live edge)
   │     └── Lossless multi-chunk ffmpeg concat (-c copy, HLS fallback) -> clips/<id>.mp4
   └── Outbound Tunnel & Direct YouTube Uploader
         ├── Serves hls/, sprites/, clips/, and dvr/ (.mkv only) on demand over HTTP/2-in-WS
         └── Direct YouTube Resumable Uploader (16 MiB chunks, 308 resume, 5xx backoff)
```

## Key Design Decisions

1. **Single Multi-Tenant Service:**
   - One Go server (`cmd/server`) behind Caddy on an Ubuntu VPS serves every arcade on a single origin with first-party cookies (`HttpOnly; SameSite=Lax; Path=/`, `Secure` over HTTPS).
   - Arcades are unlisted by slug (`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`, reserving app route names) with no public browse or list-all endpoint.
   - All player, admin, and daemon routes strictly verify `arcade_slug` ownership to prevent cross-tenant access or key injection.

2. **Zero Google PII (`openid` Only):**
   - Sign-in requests only `openid`, keying accounts by Google's opaque `sub` identifier. `email` and `profile` are never requested or stored.
   - Super-admins are stored in the database (`platform_config/singleton` in Firestore, `super_admins` table in SQLite). On startup with zero super-admins, the server logs a one-time `super_admin` bootstrap invite code (`SA-XXXX-XXXX`) redeemed via the `/super-admin` claim flow (`mise run vps:bootstrap-code`).
   - Players choose a per-arcade `display_name` when requesting access. One request covers every cab in the arcade. Arcade admins approve, block or promote players by display name without seeing any Google account data.
   - Approved players have two admin-controlled permissions: `auto_save` (songs under their linked game tag are saved as clips; on for new players) and `live_view_level`: `none`, `anonymized` (when the cab was played, without names; the default for new players), `names` (the same with names), or `full` (also watch the live timeline and cut clips from it). The server enforces both and leaves out names that a player may not see. Admins always have both in full.
   - `https://www.googleapis.com/auth/youtube.upload` is requested incrementally only when a user opts to send a clip directly to YouTube.

3. **Invite Codes & Admin Approvals:**
   - One-time `invite_codes` support `super_admin` (bootstrap or minted by existing super-admins), `arcade_create` (minted by super-admins), and `arcade_coadmin` (minted by arcade owners/admins).
   - Redemption runs inside a transaction (`RunTransaction` in Firestore, SQL transaction in SQLite) to prevent double-redemption races; removing the last remaining super-admin is rejected.

4. **Continuous OBS `.mkv` DVR & Live fMP4/HLS Segmenting:**
   - OBS records continuously to Matroska Video (`.mkv`) with Automatic File Splitting enabled (avoiding known time-split issues in Hybrid MP4) and `(Use stream encoder)` when streaming for zero extra encoding overhead.
   - `HLSManager` (`internal/media/hls.go`) continuously tails the actively growing `.mkv` file into local `ffmpeg` (`-f matroska -i pipe:0`) to emit ~4s fMP4/HLS segments (`init-<gen>.mp4`, `seg-<gen>-%06d.m4s`) with `independent_segments+temp_file`. Default mode uses `-c:v copy` (with `-c:a copy` if source audio is AAC, else `-c:a aac -b:a 160k` for iOS Safari compatibility). An optional per-cab **Low-bandwidth live preview** toggle (`low_bitrate_preview`, editable by any Arcade Admin) transcodes preview segments to 720p30 (~2 Mbps) without affecting clip or YouTube quality.
   - On startup, `HLSManager.BackfillChunks` fills in any finalized `.mkv` chunks not yet segmented; `HLSManager.Prune` and `DVRManager.PruneOldChunks` keep local SSD usage bounded to the live view retention window (6 hours by default).
   - To stay well under Firestore's 1 MiB document limit, `CabTimeline.HLSGenerations` packs contiguous runs as `{id, start_time, first_seq, durations_ms}` (~25 KB for 6 hours of 4s segments). This is also why live view is capped at 24 hours and splits at no less than 3 minutes.

5. **Live Playback, Filmstrips & Lossless Live-Edge Clip Extraction:**
   - The web UI embeds a playable `<video>` (native HLS on iOS/Safari, `hls.js` elsewhere) synced bidirectionally with the zoomable waveform and compact `240×136` filmstrip (`EnsureStoryboard` + periodic live-edge refresh every ~25s). The page asks for the timeline every 15 seconds, so that reply leaves out the waveforms of finished chunks. The page gets those from `.../dvr/waveforms` when the player opens the controls for the start and end.
   - When a player requests a clip whose `end_time` reaches into the active `.mkv`, the daemon automatically splits OBS first so `ExtractRange` can remux lossless `.mkv` footage (`-c copy -avoid_negative_ts make_zero -movflags +faststart`), falling back to `ExtractFromHLS` if OBS splitting is unavailable.
   - Extracted MP4s remain on the cab PC under `clips/<clipID>.mp4` alongside a 640px-wide JPEG preview at `clips/<clipID>.jpg` (captured ~6s before clip end, falling back to mid-clip; non-fatal if ffmpeg fails) and transition immediately to `ready` with zero cloud upload step.
   - Approved players with the `auto_save` permission and a linked game tag matching a cab's `game_type` are auto-saved automatically for songs ending after `game_tag_linked_at` (players cannot change this themselves; admins can turn it off per player, or per cab via `auto_save_disabled`). Legacy links without a timestamp are lazily stamped on first timeline check (inheriting legacy `auto_save_enabled_at` when previously opted in, else `now`).

6. **VPS Relay Cache (4 GB LRU) & Direct YouTube Uploads (No R2):**
   - `TunnelCache` (`internal/cloudserver/cache.go`) caches HLS init/segment files, filmstrips, and clips up to 32 MiB in `DATA_DIR/cache` (default 4 GiB max, configurable via `CACHE_MAX_BYTES`) with per-key singleflight coalescing so multiple concurrent viewers pull each hot segment from the cab only once. Clips larger than 32 MiB stream directly with HTTP `Range` support over the tunnel.
   - Optional YouTube uploads continue to stream directly from the cab PC (`clips/<clipID>.mp4`) to the YouTube Resumable Upload API using a short-lived access token minted per job.
   - Zero third-party object storage (no Cloudflare R2 bucket or S3 credentials) is required.

7. **Zero Custom Firestore Composite Indexes:**
   - Pending `clips`, `jobs`, and `commands` use a single indexed `cab_status_key` field (`"<cabId>:<status>"`) so queries work out of the box on a fresh Firestore database.
   - Player access is a field on the arcade profile, so listing an arcade's players is a single collection read with no extra index.
   - Adaptive daemon polling (`15s` idle / `2s` active) minimizes server and Firestore usage.
   - `CachedStore` answers reads from memory and saves each cab's routine updates (heartbeat, viewer activity, timeline) at most every 5 minutes. Changes in a cab's state, such as OBS disconnecting, are saved at once. Firestore's free plan allows 20,000 writes a day.

8. **Security Boundaries & Key Management:**
   - `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET`, and `ENCRYPTION_KEY_HEX` (AES-256-GCM) live exclusively in Secret Manager / server environment.
   - Refresh tokens are encrypted with AES-256-GCM before storage in Firestore/SQLite.
   - The Windows daemon vault (`daemon-secrets.dpapi`) holds only `cab_token` and `obs_ws_password`, sealed with Windows DPAPI (`CryptProtectData`).
   - Automated daemon updates pin to the server's exact release tag. They must match a SHA-256 checksum list signed with the project's Ed25519 release key; an update with a missing or wrong signature is refused.

9. **Embedded Web UI & Hermetic Ops:**
   - All browser views (`index`, `users`, `adminHome`, `superAdmin`, `privacy`, `terms`) live in `web/` (React 19, TypeScript, Vite, Tailwind CSS v4, `pnpm`) and compile into `internal/webui/dist/`, embedded directly into `cmd/server`.
   - Deployment uses only `mise` (pinned toolchain + hermetic `.gcloud/`) and `fnox` (`age`-encrypted config in `fnox.toml`). `mise run deploy` (`mise run vps:deploy`) builds a static `linux/amd64` binary and installs it atomically on the Ubuntu VPS behind Caddy (`deploy/vps/`).

10. **Always-On Cab Tunnel (`internal/tunnel`):**
    - Every cab daemon automatically dials `GET /daemon/v1/tunnel` as a WebSocket with its `cab_token` and reconnects with jittered backoff (1s to 60s). HTTP/2 runs over it with roles reversed: the daemon serves, the server requests. This provides multiplexing, flow control, cancellation, and keepalive pings in pure Go.
    - The server can only read files, by flat name, from `hls/`, `sprites/`, `clips/`, and `dvr/` (video files only). Byte ranges are supported and files are streamed, never buffered whole.
    - Player endpoints (`.../dvr/hls/files/{name}`, `.../dvr/chunks/{chunkId}/sprite`, `.../clips/{clipId}/video`, `.../clips/{clipId}/thumbnail`) authorize the caller first, validate the requested filename against stored timeline/clip metadata, and stream via `TunnelCache` + `Server.OpenCabFile`.
    - Rotating a token or deleting a cab drops its tunnel immediately; tokens are also re-checked every 60s to catch revocations made elsewhere.
    - For backwards compatibility during rolling daemon updates, `/daemon/v1/heartbeat` continues returning `"tunnel_enabled": true`.

11. **Remote Cab Daemon Restart (`restart` Command):**
    - Arcade admins can request `POST /api/arcades/{slug}/admin/cabs/{cabId}/restart` (no OBS requirement; 503 if the cab is offline; 45s expiry; reuses an unexpired pending restart instead of queueing duplicates).
    - **Fail-closed refusal rules:** Because cab PCs are often physically unreachable, any setup failure leaves the daemon running. The daemon checks and claims the restart synchronously under its lock so no new commands, clips, or upload jobs start from the same or later heartbeats. It refuses with active work counts if any other command, clip extraction, or upload job is in progress, or if no restart handler is configured. Running version updates block restart; a failed update in retry cooldown lets only `restart` through.
    - **Execution order:** Report `running` (server must accept it so the command cannot replay after restart) → prepare restart (on Windows, verify the executable and query the configured Scheduled Task under a 10s timeout, then spawn the detached restart helper; on Unix, verify the executable for `syscall.Exec`) → best-effort report `done` (1s timeout) → exit/re-exec.
    - **Known limits / accepted risks:** There is no force option, so a hung clip extraction or stuck upload blocks restart until it finishes or fails. On Windows, if the Scheduled Task is disabled or `schtasks /Run` fails after the daemon exits, the cab stays stopped until someone restarts it at the PC.

12. **Remote Storage & Recording Settings (`cabcontrol.go`, `internal/daemon/control.go`):**
    - Admin changes are saved on the cab document and returned in every heartbeat reply. The daemon applies them when they change and keeps them in `<data>/remote-settings.json`, so they survive restarts and override `daemon.json`. The endpoints refuse changes for cabs that are offline or run a version without support.
    - The daemon reports `CabReport` (disk usage, footage rates, recording state, OBS settings that differ) with each heartbeat. `CabStorage.Fits` decides whether new retention values fit; `web/src/lib/storage.ts` mirrors it for live estimates.
    - `configure_obs` applies the recommended OBS settings only when an admin asks, and starts recording again even if a change fails.
    - **Low disk:** the daemon keeps 10 GB free by shortening live view, to 1 hour at least, then pauses auto-saves. It never deletes saved clips for space.
    - **Clip limit:** per player and cab. A new clip replaces the oldest auto-saved one; manual saves return 409 `clip_limit_replace` until the player confirms that exact clip with `replace_clip_id`. Manual clips and clips with an unfinished YouTube upload are skipped.
    - **Clip deletion:** the server sends deleted clip IDs in the heartbeat reply. Every 3 hours the daemon also posts its clip IDs to `/daemon/v1/clips/reconcile` and deletes only the ones the server names, so an unreachable server never causes deletions.

13. **Diagnostic Log Without Personal Data (`internal/events`):**
    - The log exists to answer "they played at 5 PM and the clip is wrong", so it records decisions with their reason, not every request. `mise run logs` merges the server's and the cabs' events into one timeline in the arcade's time zone.
    - **Allow list, checked twice:** an event is dropped, or loses a field, unless `schema.go` lists that field with a matching format. The cab checks before it writes and the server checks what it receives, so an old or changed cab cannot send more. Raw error messages stay in the cab's own `daemon.log`. Players appear only as a keyed hash per arcade, which only the server can make.
    - **Free to run:** gzip files on the VPS disk, one per cab and day, for 14 days and at most 5 GB. When full, the cab that uses the most loses its oldest day. No other service is involved. Files could move to object storage later without changing the format.
    - **Consent:** cabs record locally but upload only while an arcade admin allows it. A super-admin can turn off each area or everything; cabs hear about it in their next heartbeat reply.
    - **Reading:** `GET /logs` on a Unix socket in `DATA_DIR` that only root and the server can open. There is no web page or public API for log contents.
    - **Problem reports** live in the database, not in the log, because they hold the player's account and note. They keep a copy of the matching events, so they still work after a cab's log is deleted.

## Repo Layout

```text
stream-cab/
├── cmd/
│   ├── server/             # Multi-tenant Go server (Firestore on VPS, or SQLite locally + 4 GB LRU cache)
│   └── daemon/             # Outbound Windows Cab Daemon (stream-cab-daemon.exe)
├── web/                    # React 19 + TypeScript + Vite + Tailwind CSS v4 + hls.js web UI (pnpm)
├── internal/
│   ├── webui/              # go:embed wrapper for Vite output in internal/webui/dist/
│   ├── cloudstore/         # Firestore + SQLite stores
│   ├── cloudserver/        # HTTP, openid/youtube OAuth, invites, HLS relay + LRU cache, clips, daemon API
│   ├── events/             # Diagnostic log: allowed events and fields, recorder, file store
│   ├── demo/               # Loops recorded footage as a pretend live cab (public demo, docs/demo.md)
│   ├── daemon/             # Outbound daemon sync, live HLS tailer, clip extraction & YT uploader
│   ├── auth/               # Google OAuth2 (PKCE, state, openid + youtube.upload, token refresh)
│   ├── crypto/             # AES-256-GCM encryption & token hashing
│   ├── gamedetect/         # Finds songs, charts, scores, and players in video frames
│   ├── logging/            # Structured Cloud Logging JSON & rolling file logger
│   ├── media/              # DVR chunk manager, live fMP4/HLS segmenter, 240×136 filmstrips, waveforms
│   ├── obs/                # OBS WebSocket v5 client (GetRecordStatus, StartRecord, SplitRecordFile)
│   ├── repocheck/          # Tests for the rules in AGENTS.md that a computer can check
│   ├── secrets/            # Windows DPAPI vault
│   ├── tunnel/             # Always-on outbound cab connection: server-initiated file & byte-range reads
│   ├── updater/            # Signature-verified (Ed25519 + SHA-256), tag-pinned GitHub Releases updater
│   └── youtube/            # YouTube Data API v3 resumable chunked uploader
├── AGENTS.md               # Rules for contributors and coding agents
├── mise.toml               # Hermetic toolchain & task runner
├── fnox.toml               # age-encrypted deployment configuration & secrets
├── deploy/
│   ├── cf-dmarc.sh               # Cloudflare _dmarc TXT check/apply & mise doctor checks
│   ├── store-cloudflare-token.sh # Guided Cloudflare Zone:DNS:Edit token setup
│   ├── store-hub-oauth.sh        # Guided Google OAuth setup (openid + youtube.upload only)
│   └── vps/                      # Ubuntu VPS deploy, hardened systemd unit, Caddyfile & tests
├── docs/
│   └── self-hosting.md     # Self-hosting guide (VPS, Caddy, fnox, OAuth, env vars)
└── .github/workflows/      # CI (Linux + Windows daemon tests) and multi-binary GitHub Releases
```
