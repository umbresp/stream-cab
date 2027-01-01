// Answers the arcade page's API calls inside the visitor's browser. The page itself is the real
// one, so replies must look exactly like those of internal/cloudserver: contract.test.ts compares
// them with replies recorded from the real server.

import { clipResult, songOutcome } from "../lib/filters";
import { formatResultShort, songClipTitle } from "../lib/hub";
import { fitsOnDisk } from "../lib/storage";
import type {
  ArcadeMode,
  CabStorage,
  ClipResult,
  LiveViewLevel,
  OBSState,
  PlayerAccess,
  PlayTimeline,
  PlayTimelineSpan,
  ReplaceableClip,
  TestDetectionResult,
} from "../types";
import type { BuiltClip, ClipBuilder, ClipPiece } from "./clips";
import {
  CAB_DEFAULTS,
  type DemoFeed,
  type DemoFootage,
  type DemoSong,
  type DemoStore,
  newStore,
  NO_ACCESS,
  OWNER_SUB,
  PLAYER_SUB,
  type StoredCab,
  type StoredClip,
  type StoredCommand,
  type StoredProfile,
  type StoreStorage,
  subForMode,
} from "./state";

const FOOTAGE_MAX_AGE_MS = 2_000;
const AUTO_APPROVE_MS = 10_000;
const SPLIT_COOLDOWN_MS = 15_000;
const RESTART_OFFLINE_MS = 12_000;
const ROTATE_OFFLINE_MS = 20_000;
const COMMAND_RUNNING_MS = 1_000;
const COMMAND_DONE_MS = 2_500;
const CLIP_QUEUED_MS = 1_500;
const AUTO_SAVE_SETTLE_MS = 20_000;
const PLAY_TIMELINE_WINDOW_MS = 6 * 60 * 60_000;
const PLAY_TIMELINE_MERGE_GAP_MS = 5_000;

function isLiveViewLevel(v: unknown): v is LiveViewLevel {
  return v === "none" || v === "anonymized" || v === "names" || v === "full";
}

function isClipResult(v: unknown): v is ClipResult {
  return v === "passed" || v === "failed" || v === "unknown";
}

function effectiveLiveViewLevel(a: PlayerAccess): LiveViewLevel {
  if (a.status !== "approved") return "none";
  if (isLiveViewLevel(a.live_view_level)) return a.live_view_level;
  return a.live_view ? "full" : "anonymized";
}

function normalizeAccess(a: PlayerAccess): PlayerAccess {
  const live_view_level = effectiveLiveViewLevel(a);
  return {
    status: a.status,
    auto_save: a.status === "approved" && a.auto_save,
    live_view: live_view_level === "full",
    live_view_level,
  };
}
const DAY_MS = 24 * 60 * 60_000;
const INVITE_LIFETIME_MS = 14 * 24 * 60 * 60_000;
const REPORT_LIFETIME_MS = 14 * DAY_MS;
const GB = 1024 ** 3;
const ZERO_TIME = "0001-01-01T00:00:00Z";
const YOUTUBE_ERROR = "Available in non-demo mode";

export interface DemoBackendOptions {
  slug: string;
  mode: ArcadeMode;
  baseURL: string;
  timezone: string;
  storage: StoreStorage;
  clips: ClipBuilder;
  loadFootage: () => Promise<DemoFootage>;
  loadDetection: (url: string) => Promise<string>;
  clock?: () => number;
}

class HTTPError extends Error {
  constructor(
    readonly status: number,
    message: string,
    readonly code?: string,
    readonly replace?: ReplaceableClip,
  ) {
    super(message);
  }
}

interface Context {
  footage: DemoFootage;
  store: DemoStore;
  now: number;
  sub: string;
}

type Reply = { status?: number; body: unknown; text?: string; filename?: string };
type Body = Record<string, unknown>;

const iso = (ms: number | undefined) => (ms ? new Date(ms).toISOString() : ZERO_TIME);
const runes = (s: string) => [...s].length;
const str = (v: unknown) => (typeof v === "string" ? v.trim() : "");

function newID(): string {
  // crypto.randomUUID is missing on plain-HTTP pages.
  const b = crypto.getRandomValues(new Uint8Array(16));
  const hex = Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join("-");
}

function randomCode(length: number): string {
  const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789";
  return Array.from(crypto.getRandomValues(new Uint8Array(length)), (x) => letters[x % letters.length]).join("");
}


/** Like NormalizeGameTag in internal/gamedetect, minus the corrections for misread text. */
export function normalizeTag(raw: string | undefined): string {
  return (raw ?? "").toUpperCase().replace(/\s+/g, "");
}

export function tagsMatch(configured: string | undefined, detected: string | undefined): boolean {
  const want = normalizeTag(configured);
  const got = normalizeTag(detected);
  if (!want || !got) return false;
  return want === got || (!want.includes("#") && got.includes("#") && got.split("#")[0] === want);
}

function validTimezone(tz: string): boolean {
  try {
    new Intl.DateTimeFormat("en-US", { timeZone: tz });
    return true;
  } catch {
    return false;
  }
}

/** Formats like Go's "2006-01-02 3:04 PM". */
function clipDate(ms: number, timeZone: string): string {
  const parts = Object.fromEntries(
    new Intl.DateTimeFormat("en-US", {
      timeZone,
      year: "numeric",
      month: "2-digit",
      day: "2-digit",
      hour: "numeric",
      minute: "2-digit",
      hour12: true,
    })
      .formatToParts(ms)
      .map((p) => [p.type, p.value]),
  );
  return `${parts.year}-${parts.month}-${parts.day} ${parts.hour}:${parts.minute} ${parts.dayPeriod}`;
}

/** Like executeCommand in internal/daemon/daemon.go. */
function detectionDetail(result: TestDetectionResult): string {
  const tags = result.tags ?? [];
  const players = (result.song?.players ?? [])
    .map((p) => [p.chart, formatResultShort(p.score, p.plate)].filter(Boolean).join(" "))
    .filter(Boolean)
    .join(" / ");
  const title = result.song?.title ?? "";
  const song = title && players ? `${title} (${players})` : title || players;
  if (tags.length === 0) return song ? `Detected song: ${song}` : "No game tags detected on the current frame.";
  return `Detected: ${tags.join(", ")}${song ? ` · Song: ${song}` : ""}`;
}

function checkName(raw: unknown): string {
  const name = str(raw);
  if (runes(name) < 1 || runes(name) > 40) {
    throw new HTTPError(400, "Display name must be between 1 and 40 characters.");
  }
  return name;
}

/** Picks the whole segments that cover a range. Clips can only start and end between segments. */
export function piecesForRange(
  feedID: string,
  feed: DemoFeed,
  start: number,
  end: number,
): { pieces: ClipPiece[]; start: number; end: number } | null {
  const pieces: ClipPiece[] = [];
  let from = 0;
  let to = 0;
  for (const gen of feed.hls_generations) {
    let at = Date.parse(gen.start_time);
    let piece: ClipPiece | null = null;
    gen.durations_ms.forEach((ms, i) => {
      if (at + ms > start && at < end) {
        if (!piece) {
          piece = { feed: feedID, generation: gen.id, first: gen.first_seq + i, count: 0 };
          pieces.push(piece);
        }
        if (pieces.length === 1 && piece.count === 0) from = at;
        piece.count++;
        to = at + ms;
      }
      at += ms;
    });
  }
  return pieces.length > 0 ? { pieces, start: from, end: to } : null;
}

export class DemoBackend {
  private readonly opts: DemoBackendOptions;
  private readonly clock: () => number;
  private footage: { at: number; value: Promise<DemoFootage> } | null = null;
  /** How far the server's clock is ahead of this one. */
  private skew = 0;

  constructor(opts: DemoBackendOptions) {
    this.opts = opts;
    this.clock = opts.clock ?? Date.now;
  }

  /** Has the same signature as fetch, for the calls that the API client makes. */
  async fetch(path: string, init: RequestInit = {}): Promise<Response> {
    let reply: Reply;
    try {
      reply = await this.handle(init.method ?? "GET", path, init.body);
    } catch (err) {
      if (!(err instanceof HTTPError)) console.error("Demo request failed", path, err);
      const known = err instanceof HTTPError ? err : new HTTPError(503, "The demo is not available right now.");
      reply = {
        status: known.status,
        body: {
          error: known.message,
          ...(known.code ? { error_code: known.code } : {}),
          ...(known.replace ? { replace: known.replace } : {}),
        },
      };
    }
    if (reply.text !== undefined) {
      return new Response(reply.text, {
        status: reply.status ?? 200,
        headers: {
          "Content-Type": "text/plain; charset=utf-8",
          ...(reply.filename ? { "Content-Disposition": `attachment; filename="${reply.filename}"` } : {}),
        },
      });
    }
    return new Response(JSON.stringify(reply.body), {
      status: reply.status ?? 200,
      headers: { "Content-Type": "application/json" },
    });
  }

  signIn(): void {
    const store = this.opts.storage.load();
    if (!store) return;
    store.signedOut[subForMode(this.opts.mode)] = false;
    this.opts.storage.save(store);
  }

  reset(): void {
    for (const clip of this.opts.storage.load()?.clips ?? []) this.opts.clips.forget(clip.id);
    this.opts.storage.clear();
  }

  private loadFootage(): Promise<DemoFootage> {
    const at = this.clock();
    if (!this.footage || at - this.footage.at > FOOTAGE_MAX_AGE_MS || at < this.footage.at) {
      const value = this.opts.loadFootage().then((footage) => {
        this.skew = Date.parse(footage.now) - this.clock();
        return footage;
      });
      const entry = { at, value };
      value.catch(() => {
        if (this.footage === entry) this.footage = null;
      });
      this.footage = entry;
    }
    return this.footage.value;
  }

  private async handle(method: string, path: string, rawBody: unknown): Promise<Reply> {
    const footage = await this.loadFootage();
    const now = this.clock() + this.skew;
    // Read the visitor's changes on every call: another demo page in this tab may have made some.
    let store = this.opts.storage.load();
    if (!store || store.rev !== footage.rev) store = newStore(footage, now, this.opts.timezone);
    const ctx: Context = { footage, store, now, sub: subForMode(this.opts.mode) };
    this.advance(ctx);

    let body: Body = {};
    if (typeof rawBody === "string" && rawBody) {
      try {
        body = JSON.parse(rawBody) as Body;
      } catch {
        throw new HTTPError(400, "Invalid JSON body.");
      }
    }
    // Nothing below waits before the store is saved, so calls cannot overwrite each other's changes.
    const url = new URL(path, this.opts.baseURL);
    let reply: Reply | Promise<Reply>;
    try {
      reply = this.route(ctx, method, url.pathname, body, url.searchParams);
    } finally {
      this.opts.storage.save(store);
    }
    return reply;
  }

  private route(
    ctx: Context,
    method: string,
    path: string,
    body: Body,
    query: URLSearchParams,
  ): Reply | Promise<Reply> {
    const { store, sub } = ctx;
    if (method === "POST" && path === "/auth/logout") {
      store.signedOut[sub] = true;
      return { body: { ok: true } };
    }
    const base = `/api/arcades/${encodeURIComponent(this.opts.slug)}/`;
    if (!path.startsWith(base)) throw new HTTPError(404, "Not found.");
    const parts = path.slice(base.length).split("/").map(decodeURIComponent);
    const [p0, p1, p2] = parts;
    const route = `${method} ${parts.length}:${p0}`;

    if (route === "GET 1:me") return { body: this.me(ctx) };
    if (store.signedOut[sub]) throw new HTTPError(401, "Please sign in with Google first.");

    switch (route) {
      case "PUT 1:profile": {
        const name = checkName(body.display_name);
        this.setName(store, sub, name);
        return { body: { display_name: name } };
      }
      case "POST 1:join":
        return this.join(ctx, body);
      case "DELETE 1:youtube":
      case "PUT 1:youtube-defaults":
        throw new HTTPError(403, YOUTUBE_ERROR);
      case "GET 2:commands":
        return this.command(ctx, p1);
      case "DELETE 2:clips": {
        const clip = store.clips.find((c) => c.id === p1 && c.sub === sub);
        if (!clip) throw new HTTPError(404, "Clip not found.");
        this.removeClip(store, clip);
        return { body: { ok: true } };
      }
      case "POST 3:clips":
        if (p2 === "upload") throw new HTTPError(403, YOUTUBE_ERROR);
        break;
      case "POST 1:reports":
        return this.createReport(ctx, body);
      case "POST 2:jobs":
        if (p1 === "archive-all") return { body: { archived_count: 0 } };
        break;
      case "POST 3:jobs":
        throw new HTTPError(404, "Upload job not found.");
    }
    if (p0 === "cabs") {
      const cab = store.cabs.find((c) => c.id === p1);
      if (!cab) throw new HTTPError(404, "Cab not found.");
      const action = `${method} ${parts.slice(2).join("/")}`;
      this.requireLiveView(ctx);
      if (action === "GET dvr/timeline") return { body: this.timeline(ctx, cab) };
      if (action === "GET dvr/waveforms") {
        const finished = (this.feed(ctx.footage, cab)?.chunks ?? []).filter((c) => !c.live);
        const waveforms = finished.map((c) => ({ chunk_id: c.id, peaks: c.waveform_peaks ?? "" }));
        return { body: { waveforms } };
      }
      if (action === "POST dvr/split") return this.split(ctx, cab);
      if (action === "POST clips") return this.createClip(ctx, cab, body);
    }
    if (p0 === "admin") {
      if (!this.isAdmin(store, sub)) throw new HTTPError(403, "Arcade admin access required.");
      const collection = `${method} ${parts.length - 1}:${p1}`;
      switch (collection) {
        case "GET 1:overview":
          return { body: this.overview(ctx) };
        case "PUT 1:settings":
          return this.updateSettings(ctx, body);
        case "POST 1:coadmin-invites":
          if (!this.isOwner(sub)) throw new HTTPError(403, "Only the arcade owner can manage arcade admins.");
          return this.createInvite(ctx, body);
        case "DELETE 2:coadmin-invites": {
          if (!this.isOwner(sub)) throw new HTTPError(403, "Only the arcade owner can manage arcade admins.");
          const at = store.invites.findIndex((i) => i.code === p2.toUpperCase());
          if (at < 0) throw new HTTPError(404, "Invite code not found.");
          store.invites.splice(at, 1);
          return { body: { ok: true } };
        }
        case "POST 1:admins": {
          if (!this.isOwner(sub)) throw new HTTPError(403, "Only the arcade owner can manage arcade admins.");
          const target = str(body.user_sub);
          if (!target) throw new HTTPError(400, "user_sub is required.");
          if (target !== OWNER_SUB && !store.adminSubs.includes(target)) store.adminSubs.push(target);
          return { body: { ok: true } };
        }
        case "DELETE 2:admins":
          if (!this.isOwner(sub)) throw new HTTPError(403, "Only the arcade owner can manage arcade admins.");
          if (p2 === OWNER_SUB) throw new HTTPError(400, "Cannot remove the arcade owner.");
          store.adminSubs = store.adminSubs.filter((s) => s !== p2);
          return { body: { ok: true } };
        case "PUT 2:players":
          return this.updatePlayer(ctx, p2, body);
        case "DELETE 2:players": {
          const profile = this.managedPlayer(store, p2);
          Object.assign(profile, { access: NO_ACCESS, tags: {}, linkedAt: {} });
          delete profile.requestedAt;
          delete profile.approveAt;
          return { body: { ok: true } };
        }
        case "PUT 1:game-tags":
          return this.setGameTag(ctx, body);
        case "POST 1:cabs":
          return this.createCab(ctx, body);
      }
      if (p1 === "cabs") {
        const cab = store.cabs.find((c) => c.id === p2);
        if (!cab) throw new HTTPError(404, "Cab not found.");
        switch (`${method} ${parts.slice(3).join("/")}`) {
          case "PUT ":
            return this.updateCab(ctx, cab, body);
          case "DELETE ":
            store.cabs = store.cabs.filter((c) => c !== cab);
            return { body: { ok: true } };
          case "PUT storage":
            return this.updateCabStorage(ctx, cab, body);
          case "PUT recording":
            return this.updateCabRecording(ctx, cab, body);
          case "PUT log-upload":
            if (typeof body.on !== "boolean") throw new HTTPError(400, "Invalid JSON body.");
            cab.logUpload = body.on;
            return { body: { ok: true } };
          case "POST send-logs":
            this.requireOnline(cab, ctx.now);
            return this.queue(ctx, cab, "send_logs");
          case "POST configure-obs":
            this.requireOnline(cab, ctx.now);
            cab.obsFixedAt ??= ctx.now + COMMAND_DONE_MS;
            return this.queue(ctx, cab, "configure_obs");
          case "POST obs/launch":
            this.requireOnline(cab, ctx.now);
            cab.obsState = "connected";
            return this.queue(ctx, cab, "launch_obs");
          case "POST obs/restart":
            this.requireOnline(cab, ctx.now);
            cab.obsState = "connected";
            delete cab.obsRestartRequired;
            return this.queue(ctx, cab, "restart_obs");
          case "POST install-ffmpeg":
            this.requireOnline(cab, ctx.now);
            cab.ffmpegAvailable = true;
            return this.queue(ctx, cab, "install_ffmpeg");
          case "POST pair":
            if (typeof body.code !== "string" || !body.code.trim()) {
              throw new HTTPError(400, "That code does not match any PC. Check the code on the PC's screen.");
            }
            return { body: { ok: true } };
          case "GET logs":
            return this.cabLogs(ctx, cab, query);
          case "POST test-detection":
            return this.testDetection(ctx, cab);
          case "POST restart":
            return this.restart(ctx, cab);
          case "POST rotate-token":
            // The cab needs to pair again. Somebody does that on the imaginary PC.
            this.goOffline(cab, ctx.now, ROTATE_OFFLINE_MS);
            return { body: { ok: true } };
        }
      }
    }
    throw new HTTPError(404, `The demo does not know ${method} ${path}.`);
  }

  // --- Things that happen by themselves ---

  private advance(ctx: Context): void {
    const { store, now } = ctx;
    for (const p of store.profiles) {
      if (p.access.status !== "pending" || !p.approveAt || now < p.approveAt) continue;
      p.access = {
        status: "approved",
        auto_save: true,
        live_view: false,
        live_view_level: "anonymized",
      };
      delete p.approveAt;
    }
    for (const clip of store.clips.filter((c) => c.expiresAt <= now)) this.opts.clips.forget(clip.id);
    store.clips = store.clips.filter((c) => c.expiresAt > now);
    store.commands = store.commands.filter((c) => now - c.createdAt < 10 * 60_000);
    for (const cab of store.cabs) this.autoSave(ctx, cab);
  }

  /** Like processAutoSaveSongs in internal/cloudserver/autosave.go. */
  private autoSave({ footage, store, now }: Context, cab: StoredCab): void {
    const feed = this.feed(footage, cab);
    if (!feed || !cab.gameType || cab.autoSaveDisabled || !cab.keepRecording) return;
    for (const sub of [PLAYER_SUB, OWNER_SUB]) {
      const profile = store.profiles.find((p) => p.sub === sub);
      const linkedAt = profile?.linkedAt[cab.gameType];
      if (!profile || !linkedAt || !this.access(store, sub).auto_save) continue;
      for (const song of feed.songs) {
        const start = Date.parse(song.start_time);
        const end = Date.parse(song.end_time);
        const source = footage.song_clips[song.index];
        const player = song.players?.find((p) => tagsMatch(profile.tags[cab.gameType], p.raw_tag));
        if (!source || !player || song.outcome === "ended_early") continue;
        if (now - end < AUTO_SAVE_SETTLE_MS || end <= linkedAt) continue;
        const key = `${cab.id}:${sub}:${start}`;
        if (store.autoSaved.includes(key)) continue;
        if (this.isFull(store, cab, sub)) {
          const oldest = this.oldestAutoSaved(store, cab, sub);
          if (!oldest) break;
          this.removeClip(store, oldest);
        }
        store.autoSaved.push(key);
        const clipStart = start + source.start_offset_ms;
        const createdAt = end + AUTO_SAVE_SETTLE_MS;
        store.clips.push({
          id: newID(),
          sub,
          cabID: cab.id,
          cabName: cab.name,
          title:
            songClipTitle(song.title, { ...player, raw_tag: normalizeTag(player.raw_tag) }) ||
            this.defaultTitle(store, clipStart),
          start: clipStart,
          end: start + source.end_offset_ms,
          createdAt,
          expiresAt: createdAt + cab.clipDays * DAY_MS,
          song: song.index,
          autoSaved: true,
          result: clipResult(songOutcome(song, player)),
        });
      }
    }
    // Songs leave the timeline within the hour, so old entries are no longer needed.
    if (store.autoSaved.length > 500) store.autoSaved.splice(0, store.autoSaved.length - 500);
  }

  // --- Lookups ---

  private clipsOn(store: DemoStore, cab: StoredCab, sub: string): StoredClip[] {
    return store.clips.filter((c) => c.cabID === cab.id && c.sub === sub);
  }

  private isFull(store: DemoStore, cab: StoredCab, sub: string): boolean {
    return this.clipsOn(store, cab, sub).length >= cab.maxClips;
  }

  /** The clip that gives way to a new one. */
  private oldestAutoSaved(store: DemoStore, cab: StoredCab, sub: string): StoredClip | undefined {
    return this.clipsOn(store, cab, sub)
      .filter((c) => c.autoSaved)
      .sort((a, b) => a.createdAt - b.createdAt || a.start - b.start)[0];
  }

  private removeClip(store: DemoStore, clip: StoredClip): void {
    store.clips = store.clips.filter((c) => c !== clip);
    this.opts.clips.forget(clip.id);
  }

  private feed(footage: DemoFootage, cab: StoredCab): DemoFeed | undefined {
    return cab.feed ? footage.feeds[cab.feed] : undefined;
  }

  private isOwner(sub: string): boolean {
    return sub === OWNER_SUB;
  }

  private isAdmin(store: DemoStore, sub: string): boolean {
    return this.isOwner(sub) || store.adminSubs.includes(sub);
  }

  private access(store: DemoStore, sub: string): PlayerAccess {
    if (this.isAdmin(store, sub)) {
      return { status: "approved", auto_save: true, live_view: true, live_view_level: "full" };
    }
    return normalizeAccess(store.profiles.find((p) => p.sub === sub)?.access ?? NO_ACCESS);
  }

  private requireLiveView({ store, sub }: Context): void {
    const access = this.access(store, sub);
    if (access.live_view) return;
    throw new HTTPError(
      403,
      {
        none: "Ask this arcade for access first.",
        pending: "Your request is waiting for an arcade admin.",
        approved: "Live view is turned off for you at this arcade.",
        blocked: "This arcade has blocked your access.",
      }[access.status],
    );
  }

  private name(store: DemoStore, sub: string): string {
    return store.profiles.find((p) => p.sub === sub)?.name ?? "";
  }

  private setName(store: DemoStore, sub: string, name: string): void {
    const profile = store.profiles.find((p) => p.sub === sub);
    if (profile) profile.name = name;
  }

  private defaultTitle(store: DemoStore, start: number): string {
    return `${store.titlePrefix} — ${clipDate(start, store.timezone)}`;
  }

  private isOnline(cab: StoredCab, now: number): boolean {
    if (!cab.feed) return false;
    return !(cab.offlineFrom && cab.offlineUntil && now >= cab.offlineFrom && now < cab.offlineUntil);
  }

  private requireOnline(cab: StoredCab, now: number): void {
    if (!this.isOnline(cab, now)) throw new HTTPError(503, "Cab daemon is offline.");
  }

  private goOffline(cab: StoredCab, from: number, forMs: number): void {
    if (!cab.feed) return;
    cab.offlineFrom = from;
    cab.offlineUntil = from + forMs;
  }

  // --- Response shapes ---

  /** The fields that every cab view starts with. */
  private cabBase({ footage, now }: Context, cab: StoredCab) {
    const feed = this.feed(footage, cab);
    const online = this.isOnline(cab, now);
    return {
      id: cab.id,
      name: cab.name,
      ...(cab.gameType ? { game_type: cab.gameType } : {}),
      ...(cab.source ? { obs_capture_source: cab.source } : {}),
      ...(feed ? { obs_sources: ["Game Capture", "Player Camera", "Overlay"] } : {}),
      ...(cab.autoSaveDisabled ? { auto_save_disabled: true } : {}),
      ...(cab.lowBitratePreview ? { low_bitrate_preview: true } : {}),
      ...(cab.setupGameSkipped ? { setup_game_skipped: true } : {}),
      obs_connected: Boolean(feed),
      recording_active: Boolean(feed) && cab.keepRecording,
      split_supported: Boolean(feed),
      dvr_chunk_count: feed?.chunks.length ?? 0,
      dvr_retention_hours: feed ? 1 : 0,
      dvr_span_sec: feed?.chunks.reduce((sum, c) => sum + c.duration_sec, 0) ?? 0,
      last_seen_at: iso(feed ? (online ? now : cab.offlineFrom) : undefined),
    };
  }

  private versions({ footage }: Context, cab: StoredCab) {
    return cab.feed ? { obs_version: "31.0.0", daemon_version: footage.server_version } : {};
  }

  private cabView(ctx: Context, cab: StoredCab) {
    return {
      ...this.cabBase(ctx, cab),
      ...this.cabLimits(cab),
      online: this.isOnline(cab, ctx.now),
    };
  }

  private cabLimits(cab: StoredCab) {
    return {
      clip_retention_days: cab.clipDays,
      max_clips_per_user: cab.maxClips,
      low_space: false,
      auto_save_paused: false,
    };
  }

  private cabControls({ now }: Context, cab: StoredCab) {
    const fixed = !cab.feed || (cab.obsFixedAt !== undefined && now >= cab.obsFixedAt);
    const diagnosticsReported = Boolean(cab.feed);
    const obsState: OBSState | undefined = diagnosticsReported
      ? (cab.obsState ?? "connected")
      : undefined;
    const obsRunning =
      diagnosticsReported && obsState !== "not_installed" && obsState !== "not_running";
    const obsDetail =
      obsState === "connected"
        ? "Connected to OBS Studio."
        : obsState === "not_running"
          ? "OBS Studio is not running."
          : undefined;
    return {
      controllable: diagnosticsReported,
      diagnostics_reported: diagnosticsReported,
      ...(obsState ? { obs_state: obsState } : {}),
      ...(obsRunning ? { obs_running: true } : {}),
      ...(obsDetail ? { obs_detail: obsDetail } : {}),
      ...(diagnosticsReported && cab.obsRestartRequired ? { obs_restart_required: true } : {}),
      ffmpeg_available: diagnosticsReported ? (cab.ffmpegAvailable ?? true) : false,
      winget_available: diagnosticsReported ? (cab.wingetAvailable ?? true) : false,
      live_retention_hours: cab.liveHours,
      split_minutes: cab.splitMinutes,
      keep_recording: cab.keepRecording,
      obs_changes: fixed
        ? []
        : [{ label: "Recording Format", current: "hybrid_mp4", desired: "mkv" }],
      log_upload: cab.logUpload,
      logs_supported: diagnosticsReported,
      ...(cab.feed ? { storage: this.storage() } : {}),
    };
  }

  private cabLogs(ctx: Context, cab: StoredCab, query: URLSearchParams): Reply {
    this.requireOnline(cab, ctx.now);
    const sample = [
      `time=${iso(ctx.now - 120_000)} level=INFO msg="Stream Cab daemon started" cab=${cab.id} version=${ctx.footage.server_version}`,
      `time=${iso(ctx.now - 90_000)} level=INFO msg="Connected to OBS WebSocket" state=connected`,
      `time=${iso(ctx.now - 45_000)} level=WARN msg="Demo log line: sample warning for preview"`,
      `time=${iso(ctx.now - 10_000)} level=INFO msg="Cab tunnel connected"`,
    ];
    if (query.get("download") === "1") {
      return {
        body: null,
        text: `${sample.join("\n")}\n`,
        filename: `${cab.id}-daemon.log`,
      };
    }
    const warnOnly = (query.get("level") ?? "").toLowerCase() === "warn";
    let lines = warnOnly
      ? sample.filter((l) => l.includes("level=WARN") || l.includes("level=ERROR"))
      : sample;
    const rawLimit = Number(query.get("lines"));
    const limit = Number.isFinite(rawLimit) && rawLimit > 0 ? Math.min(1000, Math.floor(rawLimit)) : 250;
    const truncated = lines.length > limit;
    if (truncated) lines = lines.slice(-limit);
    const totalBytes = sample.join("\n").length + 1;
    return { body: { lines, truncated, total_bytes: totalBytes } };
  }

  /** The disk of an imaginary PC. */
  private storage(): CabStorage {
    return {
      recordings_free_bytes: 120 * GB,
      recordings_total_bytes: 476 * GB,
      data_free_bytes: 120 * GB,
      data_total_bytes: 476 * GB,
      same_drive: true,
      recordings_bytes: 3.6 * GB,
      preview_bytes: 1.8 * GB,
      clips_bytes: 2.6 * GB,
      recordings_bytes_per_hour: 3.6 * GB,
      preview_bytes_per_hour: 1.8 * GB,
      clip_bytes_per_day: 2.6 * GB,
      live_hours: 1,
      low_space: false,
      auto_save_paused: false,
    };
  }

  /** What the server stores for a cab, which some admin calls return as it is. */
  private cabRecord(ctx: Context, cab: StoredCab) {
    return {
      ...this.cabBase(ctx, cab),
      ...this.versions(ctx, cab),
      arcade_slug: this.opts.slug,
      last_split_at: iso(cab.lastSplitAt),
      created_at: iso(cab.createdAt),
      updated_at: iso(cab.updatedAt),
    };
  }

  private playerView(store: DemoStore, p: StoredProfile) {
    const role = p.sub === OWNER_SUB ? "owner" : store.adminSubs.includes(p.sub) ? "admin" : "player";
    return {
      user_sub: p.sub,
      display_name: p.name,
      role,
      ...this.access(store, p.sub),
      ...(p.requestedAt ? { requested_at: iso(p.requestedAt) } : {}),
      ...(Object.keys(p.tags).length > 0 ? { game_tags: p.tags } : {}),
    };
  }

  private arcadeView(store: DemoStore) {
    return {
      slug: this.opts.slug,
      name: store.name,
      timezone: store.timezone,
      title_prefix: store.titlePrefix,
    };
  }

  private adminArcadeView(store: DemoStore) {
    return { ...this.arcadeView(store), coadmin_count: store.adminSubs.length };
  }

  private me(ctx: Context) {
    const { footage, store, sub } = ctx;
    const common = { arcade: this.arcadeView(store), oauth_configured: true };
    if (store.signedOut[sub]) return { ...common, authenticated: false };
    const admin = this.isAdmin(store, sub);
    const access = this.access(store, sub);
    const approved = admin || access.status === "approved";
    const profile = store.profiles.find((p) => p.sub === sub);
    return {
      ...common,
      authenticated: true,
      supported_games: footage.supported_games,
      user: {
        sub,
        display_name: this.name(store, sub),
        is_arcade_admin: admin,
        access,
        youtube_connected: true,
        needs_reconnect: false,
        youtube_defaults: { title_template: "", description: "", privacy: "unlisted" },
        game_tags: { ...profile?.tags },
      },
      cabs: approved
        ? store.cabs.map((c) => {
            const pt = this.buildPlayTimeline(ctx, c, access.live_view_level);
            return { ...this.cabView(ctx, c), ...(pt ? { play_timeline: pt } : {}) };
          })
        : [],
      clips: approved
        ? store.clips
            .filter((c) => c.sub === sub)
            .sort((a, b) => b.createdAt - a.createdAt)
            .map((c) => this.clipView(ctx, c))
        : [],
      jobs: [],
      ...(admin
        ? {
            access_requests: store.profiles
              .map((p) => this.playerView(store, p))
              .filter((p) => p.status === "pending"),
          }
        : {}),
    };
  }

  private clipView({ footage, now }: Context, clip: StoredClip) {
    const view = {
      id: clip.id,
      arcade_slug: this.opts.slug,
      cab_id: clip.cabID,
      cab_name: clip.cabName,
      user_sub: clip.sub,
      title: clip.title,
      start_time: iso(clip.start),
      end_time: iso(clip.end),
      duration_sec: (clip.end - clip.start) / 1000,
      size_bytes: 0,
      bytes_uploaded: 0,
      status: "queued",
      status_detail: "Queued — waiting for cab daemon…",
      ...(clip.autoSaved ? { auto_saved: true } : {}),
      ...(clip.result ? { result: clip.result } : {}),
      created_at: iso(clip.createdAt),
      updated_at: iso(clip.createdAt),
      expires_at: iso(clip.expiresAt),
    };
    let built: BuiltClip | null | undefined;
    if (clip.pieces) {
      try {
        built = this.opts.clips.get(clip.id, clip.pieces);
      } catch (err) {
        console.error("Could not put the demo clip together; using a finished one instead", err);
        built = this.nearestSongClip(footage, clip);
      }
    } else {
      built = footage.song_clips[clip.song ?? -1];
    }
    if (!clip.autoSaved && now - clip.createdAt < CLIP_QUEUED_MS) return view;
    if (built === undefined) {
      return { ...view, status: "failed", status_detail: "Clip failed", error_message: "Clip extraction failed." };
    }
    if (!built) return { ...view, status: "extracting", status_detail: "Stitching & trimming DVR chunks…" };
    return {
      ...view,
      status: "ready",
      status_detail: "Ready to preview & download",
      size_bytes: built.size_bytes,
      bytes_uploaded: built.size_bytes,
      video_url: built.video_url,
      download_url: built.video_url,
      ...(built.thumbnail_url ? { thumbnail_url: built.thumbnail_url } : {}),
    };
  }

  /** The finished clip of the song that plays closest to the middle of this one. */
  private nearestSongClip(footage: DemoFootage, clip: StoredClip): BuiltClip | undefined {
    const feed = footage.feeds[clip.pieces?.[0]?.feed ?? ""];
    const middle = (clip.start + clip.end) / 2;
    const distance = (s: DemoSong) =>
      Math.abs((Date.parse(s.start_time) + Date.parse(s.end_time)) / 2 - middle);
    const song = feed?.songs
      .filter((s) => footage.song_clips[s.index])
      .sort((a, b) => distance(a) - distance(b))[0];
    return (song && footage.song_clips[song.index]) || footage.song_clips.find((c) => c !== null) || undefined;
  }

  private player({ store, sub }: Context, gameType: string, rawTag: string | undefined) {
    const tag = normalizeTag(rawTag);
    const profile = store.profiles.find((p) => tagsMatch(p.tags[gameType], tag));
    if (!profile) return { label: tag, raw_tag: tag, mapped: false, is_me: false };
    return {
      label: profile.name || tag,
      raw_tag: tag,
      mapped: true,
      is_me: profile.sub === sub,
    };
  }

  private buildPlayTimeline(
    ctx: Context,
    cab: StoredCab,
    level: LiveViewLevel,
  ): PlayTimeline | undefined {
    if (level === "none" || !cab.gameType.trim()) return undefined;
    const windowEnd = ctx.now;
    const windowStart = windowEnd - PLAY_TIMELINE_WINDOW_MS;
    const feed = this.feed(ctx.footage, cab);
    const spans: PlayTimelineSpan[] = [];

    const clampSpan = (rawStart: string, rawEnd: string): [number, number] | null => {
      const s = Math.max(windowStart, Date.parse(rawStart));
      const e = Math.min(windowEnd, Date.parse(rawEnd));
      if (!Number.isFinite(s) || !Number.isFinite(e) || e <= s) return null;
      return [s, e];
    };
    const sortSpans = (items: PlayTimelineSpan[]) => {
      items.sort(
        (a, b) =>
          a.side - b.side ||
          Date.parse(a.start_time) - Date.parse(b.start_time) ||
          Date.parse(a.end_time) - Date.parse(b.end_time),
      );
    };

    if (level === "anonymized") {
      for (const ann of feed?.annotations ?? []) {
        const range = clampSpan(ann.start_time, ann.end_time);
        if (!range) continue;
        const [s, e] = range;
        if (ann.raw_tags.length === 0) continue;
        if (ann.side === 1 || ann.side === 2) {
          spans.push({ side: ann.side, start_time: iso(s), end_time: iso(e) });
          continue;
        }
        spans.push({ side: 1, start_time: iso(s), end_time: iso(e) });
        if (ann.raw_tags.length >= 2) {
          spans.push({ side: 2, start_time: iso(s), end_time: iso(e) });
        }
      }
      sortSpans(spans);
      const merged: PlayTimelineSpan[] = [];
      for (const sp of spans) {
        const prev = merged[merged.length - 1];
        if (
          prev &&
          prev.side === sp.side &&
          Date.parse(sp.start_time) <= Date.parse(prev.end_time) + PLAY_TIMELINE_MERGE_GAP_MS
        ) {
          if (Date.parse(sp.end_time) > Date.parse(prev.end_time)) {
            prev.end_time = sp.end_time;
          }
          continue;
        }
        merged.push(sp);
      }
      return {
        window_start: iso(windowStart),
        window_end: iso(windowEnd),
        anonymized: true,
        spans: merged,
      };
    }

    for (const ann of feed?.annotations ?? []) {
      const range = clampSpan(ann.start_time, ann.end_time);
      if (!range) continue;
      const [s, e] = range;
      const players = ann.raw_tags
        .map((tag) => this.player(ctx, cab.gameType, tag))
        .filter((p) => Boolean(p.raw_tag));
      if (players.length === 0) continue;
      const makeSpan = (side: 1 | 2, list: typeof players): PlayTimelineSpan => ({
        side,
        start_time: iso(s),
        end_time: iso(e),
        label: list.map((p) => p.label).join(" · "),
        ...(list.some((p) => p.mapped) ? { mapped: true } : {}),
        ...(list.some((p) => p.is_me) ? { is_me: true } : {}),
      });
      if (ann.side === 1 || ann.side === 2) {
        spans.push(makeSpan(ann.side, players));
      } else {
        spans.push(makeSpan(1, players.slice(0, 1)));
        if (players.length >= 2) spans.push(makeSpan(2, players.slice(1, 2)));
      }
    }
    sortSpans(spans);
    return {
      window_start: iso(windowStart),
      window_end: iso(windowEnd),
      anonymized: false,
      spans,
    };
  }

  private timeline(ctx: Context, cab: StoredCab) {
    const feed = this.feed(ctx.footage, cab);
    const detecting = feed && cab.gameType ? feed : undefined;
    return {
      cab: this.cabView(ctx, cab),
      chunks: (feed?.chunks ?? []).map(({ waveform_peaks, ...c }) => (c.live ? { ...c, waveform_peaks } : c)),
      hls_generations: feed?.hls_generations ?? [],
      hls_playlist_url: feed?.hls_playlist_url ?? "",
      annotations: (detecting?.annotations ?? []).map(({ raw_tags, ...rest }) => ({
        ...rest,
        players: raw_tags.map((tag) => this.player(ctx, cab.gameType, tag)),
      })),
      songs: (detecting?.songs ?? []).map(({ index: _index, players, ...rest }) => ({
        start_time: rest.start_time,
        end_time: rest.end_time,
        ...(rest.result_at ? { result_at: rest.result_at } : {}),
        ...(rest.outcome ? { outcome: rest.outcome } : {}),
        title: rest.title,
        players: (players ?? []).map((p) => {
          const { raw_tag, label, ...who } = this.player(ctx, cab.gameType, p.raw_tag);
          return {
            ...p,
            ...who,
            label: label || (p.side ? `P${p.side}` : ""),
            ...(raw_tag ? { raw_tag } : {}),
            chart: p.chart ?? "",
          };
        }),
      })),
    };
  }

  // --- Player actions ---

  private join({ store, sub, now }: Context, body: Body): Reply {
    const name = checkName(body.display_name);
    const profile = store.profiles.find((p) => p.sub === sub);
    if (!profile) throw new HTTPError(500, "Failed to send your request.");
    if (profile.access.status === "blocked") {
      throw new HTTPError(403, "This arcade has blocked your access.");
    }
    profile.name = name;
    if (profile.access.status === "none") {
      profile.access = { ...NO_ACCESS, status: "pending" };
      profile.requestedAt = now;
      profile.approveAt = now + AUTO_APPROVE_MS;
    }
    return { body: { display_name: name, access: this.access(store, sub) } };
  }

  private createClip(ctx: Context, cab: StoredCab, body: Body): Reply {
    const { store, now, sub, footage } = ctx;
    const start = Date.parse(str(body.start_time));
    const end = Date.parse(str(body.end_time));
    if (Number.isNaN(start)) throw new HTTPError(400, "Invalid start_time (expected RFC3339).");
    if (Number.isNaN(end)) throw new HTTPError(400, "Invalid end_time (expected RFC3339).");
    if (end - start < 1000) throw new HTTPError(400, "Clip range must be at least 1 second long.");
    if (end - start > 4 * 60 * 60_000) throw new HTTPError(400, "Clips can be at most 4 hours long.");
    this.requireOnline(cab, now);
    const title = str(body.title) || this.defaultTitle(store, start);
    if (/[<>]/.test(title)) throw new HTTPError(400, "Title cannot contain '<' or '>' characters.");
    if (runes(title) > 100) throw new HTTPError(400, "Title must be 100 characters or fewer.");

    if (this.isFull(store, cab, sub)) {
      const oldest = this.oldestAutoSaved(store, cab, sub);
      const count = this.clipsOn(store, cab, sub).length;
      if (!oldest) {
        throw new HTTPError(
          409,
          `All ${count} of your clips on this cab were saved by hand. Delete one to save another.`,
          "clip_limit",
        );
      }
      if (str(body.replace_clip_id) !== oldest.id) {
        throw new HTTPError(
          409,
          `You have ${count} of ${cab.maxClips} clips on this cab.`,
          "clip_limit_replace",
          { id: oldest.id, title: oldest.title, created_at: iso(oldest.createdAt) },
        );
      }
      this.removeClip(store, oldest);
    }

    const feed = this.feed(footage, cab);
    const range = feed && cab.feed ? piecesForRange(cab.feed, feed, start, end) : null;
    const clip: StoredClip = {
      id: newID(),
      sub,
      cabID: cab.id,
      cabName: cab.name,
      title,
      start: range?.start ?? start,
      end: range?.end ?? end,
      createdAt: now,
      expiresAt: now + cab.clipDays * DAY_MS,
      ...(isClipResult(body.result) ? { result: body.result } : {}),
      ...(range ? { pieces: range.pieces } : {}),
    };
    store.clips.push(clip);
    return { status: 202, body: { clip: this.clipView(ctx, clip) } };
  }

  // --- Commands ---

  private queue(ctx: Context, cab: StoredCab, type: StoredCommand["type"]): Reply {
    const command = { id: newID(), cabID: cab.id, type, sub: ctx.sub, createdAt: ctx.now };
    ctx.store.commands.push(command);
    return { status: 202, body: { command: this.commandView(ctx, command) } };
  }

  private commandView({ now }: Context, cmd: StoredCommand) {
    const age = now - cmd.createdAt;
    const details = {
      split_now: [
        "Queued — waiting for cab daemon…",
        "Splitting active OBS recording chunk…",
        "Live chunk flushed to timeline.",
      ],
      test_detection: [
        "Waiting for cab daemon to sample OBS source…",
        "Capturing live OBS source frame…",
        "Detection test finished.",
      ],
      restart: [
        "Waiting for cab daemon to start restart…",
        "Preparing to restart the cab daemon…",
        "Restart started; the cab daemon should reconnect shortly.",
      ],
      configure_obs: [
        "Waiting for cab daemon to change OBS settings…",
        "Changing OBS settings…",
        "OBS now uses the recommended settings.",
      ],
      launch_obs: [
        "Waiting for cab daemon to launch OBS Studio…",
        "Launching OBS Studio…",
        "OBS Studio launched.",
      ],
      restart_obs: [
        "Waiting for cab daemon to restart OBS Studio…",
        "Closing and relaunching OBS Studio…",
        "OBS Studio restarted.",
      ],
      install_ffmpeg: [
        "Waiting for cab daemon to install FFmpeg…",
        "Installing FFmpeg via winget…",
        "FFmpeg installed and ready.",
      ],
      send_logs: [
        "Waiting for the cab to send its logs…",
        "Sending logs…",
        "The demo sends no logs. A real cab would have sent its last 14 days.",
      ],
    }[cmd.type];
    const stage = age < COMMAND_RUNNING_MS ? 0 : age < COMMAND_DONE_MS ? 1 : 2;
    const ttl =
      cmd.type === "install_ffmpeg"
        ? 210_000
        : cmd.type === "split_now" ||
            cmd.type === "configure_obs" ||
            cmd.type === "launch_obs" ||
            cmd.type === "restart_obs"
          ? 60_000
          : 45_000;
    return {
      id: cmd.id,
      arcade_slug: this.opts.slug,
      cab_id: cmd.cabID,
      type: cmd.type,
      status: ["pending", "running", "done"][stage],
      status_detail: details[stage],
      created_at: iso(cmd.createdAt),
      updated_at: iso(cmd.createdAt + [0, COMMAND_RUNNING_MS, COMMAND_DONE_MS][stage]),
      expires_at: iso(cmd.createdAt + ttl),
    };
  }

  private async command(ctx: Context, id: string): Promise<Reply> {
    const cmd = ctx.store.commands.find((c) => c.id === id);
    if (!cmd) throw new HTTPError(404, "Command not found.");
    if (!ctx.store.cabs.some((c) => c.id === cmd.cabID)) throw new HTTPError(404, "Cab not found.");
    const view = this.commandView(ctx, cmd);
    if (cmd.type !== "test_detection" || view.status !== "done") return { body: { command: view } };
    const result = await this.detection(ctx.footage);
    return {
      body: {
        command: {
          ...view,
          status_detail: detectionDetail(JSON.parse(result) as TestDetectionResult),
          result_json: result,
        },
      },
    };
  }

  /** A saved result of a real test, or a plain one if the footage came without. */
  private async detection(footage: DemoFootage): Promise<string> {
    if (footage.detection_url) return this.opts.loadDetection(footage.detection_url);
    const song = footage.feeds["1"]?.songs.at(-1);
    return JSON.stringify({
      tags: [normalizeTag(footage.viewer_tag)],
      is_stage_result: Boolean(song),
      ...(song ? { song: { title: song.title, players: song.players ?? [] } } : {}),
    });
  }

  /** The code finds nothing: the demo has nobody to look into problems. */
  private createReport(ctx: Context, body: Body): Reply {
    const { store, sub, now } = ctx;
    if (this.access(store, sub).status !== "approved") throw new HTTPError(403, "Arcade access is required.");
    if (!str(body.problem)) throw new HTTPError(400, "Choose what went wrong.");
    if (runes(str(body.note)) > 500) throw new HTTPError(400, "The note must be 500 characters or fewer.");
    if (body.clip_id) {
      if (!store.clips.some((c) => c.id === body.clip_id && c.sub === sub)) throw new HTTPError(404, "Clip not found.");
    } else {
      const at = Date.parse(str(body.time));
      if (!(at <= now + 5 * 60_000 && now - at <= REPORT_LIFETIME_MS)) {
        throw new HTTPError(400, "Choose when you played, within the last 14 days.");
      }
      if (!store.cabs.some((c) => c.id === body.cab_id)) throw new HTTPError(404, "Cab not found.");
    }
    return { status: 201, body: { code: "SC-DEMO", expires_at: iso(now + REPORT_LIFETIME_MS) } };
  }

  private split(ctx: Context, cab: StoredCab): Reply {
    this.requireOnline(cab, ctx.now);
    const left = (cab.lastSplitAt ?? -Infinity) + SPLIT_COOLDOWN_MS - ctx.now;
    if (left > 0) {
      throw new HTTPError(429, `Please wait ${Math.ceil(left / 1000)} seconds before splitting again.`);
    }
    cab.lastSplitAt = ctx.now;
    return this.queue(ctx, cab, "split_now");
  }

  private testDetection(ctx: Context, cab: StoredCab): Reply {
    this.requireOnline(cab, ctx.now);
    if (!cab.gameType || !cab.source) {
      throw new HTTPError(400, "Select both a game profile and an OBS capture source first.");
    }
    return this.queue(ctx, cab, "test_detection");
  }

  private restart(ctx: Context, cab: StoredCab): Reply {
    this.requireOnline(cab, ctx.now);
    const pending = ctx.store.commands.find(
      (c) => c.cabID === cab.id && c.type === "restart" && ctx.now - c.createdAt < COMMAND_RUNNING_MS,
    );
    if (pending) return { status: 202, body: { command: this.commandView(ctx, pending) } };
    this.goOffline(cab, ctx.now + COMMAND_DONE_MS, RESTART_OFFLINE_MS);
    return this.queue(ctx, cab, "restart");
  }

  // --- Admin ---

  private overview(ctx: Context) {
    const { footage, store, sub } = ctx;
    const unmapped = new Map<string, { game_type: string; tag: string; last_seen_at: string; cab_name: string }>();
    for (const cab of store.cabs) {
      if (!cab.gameType) continue;
      for (const ann of this.feed(footage, cab)?.annotations ?? []) {
        for (const raw of ann.raw_tags) {
          const tag = normalizeTag(raw);
          if (!tag || store.profiles.some((p) => tagsMatch(p.tags[cab.gameType], tag))) continue;
          const key = `${cab.gameType}|${tag}`;
          const seen = unmapped.get(key);
          if (seen && Date.parse(seen.last_seen_at) >= Date.parse(ann.end_time)) continue;
          unmapped.set(key, {
            game_type: cab.gameType,
            tag,
            last_seen_at: ann.end_time,
            cab_name: cab.name,
          });
        }
      }
    }
    return {
      arcade: this.adminArcadeView(store),
      is_arcade_owner: sub === OWNER_SUB,
      server_version: footage.server_version,
      desired_daemon_version: footage.server_version,
      public_url: this.opts.baseURL,
      supported_games: footage.supported_games,
      cabs: store.cabs.map((cab) => ({
        ...this.cabBase(ctx, cab),
        ...this.versions(ctx, cab),
        ...this.cabLimits(cab),
        ...this.cabControls(ctx, cab),
        online: this.isOnline(cab, ctx.now),
      })),
      players: store.profiles
        .map((p) => this.playerView(store, p))
        .filter((p) => p.role !== "player" || p.status !== "none"),
      recent_unmapped_tags: [...unmapped.values()].sort(
        (a, b) => Date.parse(b.last_seen_at) - Date.parse(a.last_seen_at),
      ),
      coadmin_invites: this.isOwner(sub) ? store.invites.map((i) => this.inviteView(i)) : [],
    };
  }

  /** Finds a player whose access can be changed. */
  private managedPlayer(store: DemoStore, sub: string): StoredProfile {
    if (this.isAdmin(store, sub)) throw new HTTPError(400, "Remove their admin role first.");
    const profile = store.profiles.find((p) => p.sub === sub);
    if (!profile) throw new HTTPError(404, "Player not found.");
    return profile;
  }

  private updatePlayer({ store }: Context, sub: string, body: Body): Reply {
    const profile = this.managedPlayer(store, sub);
    const status = str(body.status);
    if (status && status !== "approved" && status !== "blocked") {
      throw new HTTPError(400, "Status must be approved or blocked.");
    }
    const access = { ...normalizeAccess(profile.access) };
    if ((status === "approved" || status === "blocked") && status !== access.status) {
      if (status === "approved") {
        Object.assign(access, {
          status,
          auto_save: true,
          live_view: false,
          live_view_level: "anonymized" as LiveViewLevel,
        });
      } else {
        Object.assign(access, {
          status,
          auto_save: false,
          live_view: false,
          live_view_level: "none" as LiveViewLevel,
        });
      }
    }
    const rawLevel = body.live_view_level;
    if (typeof rawLevel === "string") {
      if (!isLiveViewLevel(rawLevel)) {
        throw new HTTPError(400, "Live view level must be none, anonymized, names, or full.");
      }
      if (access.status !== "approved") throw new HTTPError(400, "Approve this player first.");
      access.live_view_level = rawLevel;
      access.live_view = rawLevel === "full";
    } else if (typeof body.live_view === "boolean") {
      if (access.status !== "approved") throw new HTTPError(400, "Approve this player first.");
      access.live_view_level = body.live_view ? "full" : "none";
      access.live_view = body.live_view;
    }
    if (typeof body.auto_save === "boolean") {
      if (access.status !== "approved") throw new HTTPError(400, "Approve this player first.");
      access.auto_save = body.auto_save;
    }
    profile.access = access;
    delete profile.approveAt;
    return { body: { player: this.playerView(store, profile) } };
  }

  private inviteView(invite: DemoStore["invites"][number]) {
    return {
      code: invite.code,
      kind: "arcade_coadmin",
      arcade_slug: this.opts.slug,
      ...(invite.label ? { label: invite.label } : {}),
      created_by_sub: OWNER_SUB,
      created_at: iso(invite.createdAt),
      expires_at: iso(invite.createdAt + INVITE_LIFETIME_MS),
      redeemed_at: ZERO_TIME,
    };
  }

  private createInvite({ store, now }: Context, body: Body): Reply {
    const label = str(body.label);
    if (runes(label) > 80) throw new HTTPError(400, "Invite label must be 80 characters or fewer.");
    const invite = { code: `CO-DEMO-${randomCode(4)}`, label, createdAt: now };
    store.invites.unshift(invite);
    return { status: 201, body: { invite: this.inviteView(invite) } };
  }

  private updateSettings({ store }: Context, body: Body): Reply {
    const name = str(body.name);
    const timezone = str(body.timezone);
    if (runes(name) > 80) throw new HTTPError(400, "Arcade name must be 80 characters or fewer.");
    if (timezone && !validTimezone(timezone)) throw new HTTPError(400, `Invalid timezone "${timezone}".`);
    const prefix = str(body.title_prefix) || "Cab Clip";
    if (runes(prefix) > 60) throw new HTTPError(400, "Title prefix must be 60 characters or fewer.");
    if (name) store.name = name;
    if (timezone) store.timezone = timezone;
    if (typeof body.title_prefix === "string") store.titlePrefix = prefix;
    return { body: { arcade: this.adminArcadeView(store) } };
  }

  private setGameTag({ footage, store, now }: Context, body: Body): Reply {
    const sub = str(body.user_sub);
    const game = str(body.game_type).toLowerCase();
    const tag = normalizeTag(str(body.tag));
    if (!sub) throw new HTTPError(400, "user_sub is required.");
    if (!footage.supported_games.some((g) => g.id === game)) throw new HTTPError(400, "Unsupported game_type.");
    if (runes(tag) > 32) throw new HTTPError(400, "Game tag must be 32 characters or fewer.");
    let profile = store.profiles.find((p) => p.sub === sub);
    if (!profile) {
      profile = { sub, name: "Unnamed player", tags: {}, linkedAt: {}, access: NO_ACCESS };
      store.profiles.push(profile);
    }
    if (!tag) {
      delete profile.tags[game];
      delete profile.linkedAt[game];
    } else if (profile.tags[game] !== tag) {
      profile.tags[game] = tag;
      profile.linkedAt[game] = now;
    }
    return { body: { ok: true, tag } };
  }

  private createCab(ctx: Context, body: Body): Reply {
    const { store, now } = ctx;
    const id = str(body.id).toLowerCase();
    if (!/^[a-z0-9][a-z0-9-]{1,48}$/.test(id)) {
      throw new HTTPError(400, "Cab ID must be 2–49 lowercase letters, numbers, or hyphens (e.g. club-cab-1).");
    }
    if (store.cabs.some((c) => c.id === id)) throw new HTTPError(409, "A cab with that ID already exists.");
    const cab: StoredCab = {
      id,
      name: str(body.name) || id,
      gameType: "",
      source: "",
      autoSaveDisabled: false,
      lowBitratePreview: false,
      ...CAB_DEFAULTS,
      createdAt: now,
      updatedAt: now,
    };
    store.cabs.push(cab);
    return {
      status: 201,
      body: {
        cab: this.cabRecord(ctx, cab),
      },
    };
  }

  private updateCabStorage(ctx: Context, cab: StoredCab, body: Body): Reply {
    this.requireOnline(cab, ctx.now);
    const check = (name: string, value: unknown, min: number, max: number): number => {
      if (typeof value === "number" && Number.isInteger(value) && value >= min && value <= max) return value;
      throw new HTTPError(400, `${name} must be from ${min} to ${max}.`);
    };
    const liveHours = check("Live view retention (hours)", body.live_retention_hours, 1, 24);
    const clipDays = check("Saved clip retention (days)", body.clip_retention_days, 1, 30);
    const maxClips = check("Max clips per player", body.max_clips_per_user, 10, 500);
    const grows = liveHours > cab.liveHours || clipDays > cab.clipDays;
    if (grows && !fitsOnDisk(this.storage(), liveHours, clipDays)) {
      throw new HTTPError(400, "That does not fit on this cab's disk. Choose shorter times or free up space.");
    }
    Object.assign(cab, { liveHours, clipDays, maxClips });
    return { body: { ok: true } };
  }

  private updateCabRecording(ctx: Context, cab: StoredCab, body: Body): Reply {
    this.requireOnline(cab, ctx.now);
    const { split_minutes: split, keep_recording: keep } = body;
    if (typeof split === "number") {
      if (split < 3 || split > 15) throw new HTTPError(400, "Split length must be from 3 to 15 minutes.");
      cab.splitMinutes = split;
    }
    if (typeof keep === "boolean") cab.keepRecording = keep;
    return { body: { ok: true } };
  }

  private updateCab(ctx: Context, cab: StoredCab, body: Body): Reply {
    const name = str(body.name);
    const game = str(body.game_type).toLowerCase();
    const source = str(body.obs_capture_source);
    if (runes(name) > 80) throw new HTTPError(400, "Cab name must be 80 characters or fewer.");
    if (game && !ctx.footage.supported_games.some((g) => g.id === game)) {
      throw new HTTPError(400, "Unsupported game detection profile.");
    }
    if (runes(source) > 128) {
      throw new HTTPError(400, "OBS capture source name must be 128 characters or fewer.");
    }
    if (name) cab.name = name;
    if (typeof body.game_type === "string") {
      cab.gameType = game;
      if (game !== "" && typeof body.setup_game_skipped !== "boolean") {
        cab.setupGameSkipped = false;
      }
    }
    if (typeof body.setup_game_skipped === "boolean") cab.setupGameSkipped = body.setup_game_skipped;
    if (typeof body.obs_capture_source === "string") cab.source = source;
    if (typeof body.auto_save_disabled === "boolean") cab.autoSaveDisabled = body.auto_save_disabled;
    if (typeof body.low_bitrate_preview === "boolean") cab.lowBitratePreview = body.low_bitrate_preview;
    cab.updatedAt = ctx.now;
    return { body: { cab: this.cabRecord(ctx, cab) } };
  }
}
