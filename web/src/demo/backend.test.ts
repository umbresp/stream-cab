import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { type ArcadeAPI, createArcadeAPI, setTransport } from "../lib/api";
import type { ArcadeMode } from "../types";
import { DemoBackend, piecesForRange, tagsMatch } from "./backend";
import type { BuiltClip, ClipBuilder } from "./clips";
import type { DemoFootage, DemoStore, StoreStorage } from "./state";
import contractJSON from "./testdata/contract.json";
import stateJSON from "./testdata/state.json";

const footage = stateJSON as unknown as DemoFootage;
const contract = contractJSON as unknown as Record<string, { status: number; body: unknown }>;

/** Like tabStorage, for one pretend browser tab. */
function memoryStorage(): StoreStorage {
  let raw = "";
  return {
    load: () => (raw ? (JSON.parse(raw) as DemoStore) : null),
    save: (store) => {
      raw = JSON.stringify(store);
    },
    clear: () => {
      raw = "";
    },
  };
}

class FakeClips implements ClipBuilder {
  result: BuiltClip | null | Error = null;
  forgotten: string[] = [];
  get() {
    if (this.result instanceof Error) throw this.result;
    return this.result;
  }
  forget(id: string) {
    this.forgotten.push(id);
  }
}

const built: BuiltClip = { video_url: "blob:clip", thumbnail_url: "data:image/jpeg,x", size_bytes: 42 };

let now = 0;
let last: { status: number; body: unknown } = { status: 0, body: null };
let clips = new FakeClips();
const pass = (ms: number) => {
  now += ms;
};

function visit(mode: ArcadeMode, storage: StoreStorage): { api: ArcadeAPI; backend: DemoBackend } {
  const backend = new DemoBackend({
    slug: "demo",
    mode,
    baseURL: "https://example.test",
    timezone: "America/New_York",
    storage,
    clips,
    loadFootage: async () => ({ ...footage, now: new Date(now).toISOString() }),
    loadDetection: async () => JSON.stringify({ tags: ["NOVA#7410"], song: { title: "Gargoyle" } }),
    clock: () => now,
  });
  const real = createArcadeAPI("demo");
  // Every page has its own network, so point the shared client at this one before each call.
  const api = Object.fromEntries(
    Object.entries(real).map(([name, value]) => [
      name,
      typeof value !== "function"
        ? value
        : (...args: unknown[]) => {
            setTransport(async (path, init) => {
              const resp = await backend.fetch(path, init);
              last = { status: resp.status, body: await resp.clone().json() };
              return resp;
            });
            return (value as (...a: unknown[]) => unknown)(...args);
          },
    ]),
  ) as unknown as ArcadeAPI;
  return { api, backend };
}

beforeEach(() => {
  now = Date.parse(footage.now);
  clips = new FakeClips();
  vi.spyOn(console, "error").mockImplementation(() => {});
});

afterEach(() => {
  vi.restoreAllMocks();
});

/** Lists the differences between a reply and the recorded shape of the real one. */
function shapeErrors(value: unknown, shape: unknown, at = "body"): string[] {
  if (Array.isArray(shape)) {
    if (!Array.isArray(value)) return [`${at} is not a list`];
    if (shape.length === 0) return [];
    return value.flatMap((v, i) => shapeErrors(v, shape[0], `${at}[${i}]`));
  }
  if (typeof shape === "object" && shape !== null) {
    if (typeof value !== "object" || value === null) return [`${at} is not an object`];
    const errors: string[] = [];
    const got = value as Record<string, unknown>;
    const known = new Set<string>();
    for (const [key, inner] of Object.entries(shape)) {
      const name = key.replace(/\?$/, "");
      known.add(name);
      if (name in got) errors.push(...shapeErrors(got[name], inner, `${at}.${name}`));
      else if (name === key) errors.push(`${at}.${name} is missing`);
    }
    for (const key of Object.keys(got)) if (!known.has(key)) errors.push(`${at}.${key} is not in the real reply`);
    return errors;
  }
  return typeof value === shape ? [] : [`${at} is ${typeof value}, not ${String(shape)}`];
}

describe("replies match the real server", () => {
  type Pages = { player: ArcadeAPI; admin: ArcadeAPI };
  const range = () => {
    const song = footage.feeds["1"].songs[0];
    return { start_time: song.start_time, end_time: song.end_time, title: "Mine" };
  };
  /** One call of every API method. A new method fails the first test until it is added here. */
  const calls: Record<string, (p: Pages) => Promise<unknown>> = {
    getMe: async ({ player }) => {
      await player.extractClip("demo-cab-1", range());
      clips.result = built;
      pass(5_000);
      return player.getMe();
    },
    updateProfile: ({ player }) => player.updateProfile({ display_name: "Me" }),
    logout: ({ player }) => player.logout(),
    join: ({ player }) => player.join("Me"),
    getTimeline: ({ player }) => player.getTimeline("demo-cab-1"),
    getTimelineIfChanged: ({ player }) => player.getTimelineIfChanged("demo-cab-1"),
    getWaveforms: ({ player }) => player.getWaveforms("demo-cab-1"),
    splitDVR: ({ player }) => player.splitDVR("demo-cab-1"),
    getCommand: async ({ admin }) => {
      const { command } = await admin.testCabDetection("demo-cab-1");
      pass(10_000);
      return admin.getCommand(command.id);
    },
    extractClip: ({ player }) => player.extractClip("demo-cab-1", range()),
    deleteClip: async ({ player }) => player.deleteClip((await player.getMe()).clips![0].id),
    retryJob: ({ player }) => player.retryJob("none"),
    setJobArchived: ({ player }) => player.setJobArchived("none", true),
    archiveAllJobs: ({ player }) => player.archiveAllJobs(),
    getAdminOverview: async ({ admin }) => {
      await admin.createCoAdminInvite("Friend");
      await admin.createCab({ id: "new-cab", name: "New" });
      return admin.getAdminOverview();
    },
    updateSettings: ({ admin }) => admin.updateSettings({ name: "A", timezone: "UTC", title_prefix: "B" }),
    createCoAdminInvite: ({ admin }) => admin.createCoAdminInvite("Friend"),
    deleteCoAdminInvite: async ({ admin }) =>
      admin.deleteCoAdminInvite((await admin.createCoAdminInvite("")).invite.code),
    addArcadeAdmin: ({ admin }) => admin.addArcadeAdmin("demo-member"),
    removeArcadeAdmin: ({ admin }) => admin.removeArcadeAdmin("demo-coadmin"),
    createCab: ({ admin }) => admin.createCab({ id: "new-cab", name: "New" }),
    updateCab: ({ admin }) => admin.updateCab("demo-cab-1", { name: "Renamed", low_bitrate_preview: true }),
    updateCabStorage: ({ admin }) =>
      admin.updateCabStorage("demo-cab-1", { live_retention_hours: 2, clip_retention_days: 7, max_clips_per_user: 10 }),
    updateCabRecording: ({ admin }) => admin.updateCabRecording("demo-cab-1", { split_minutes: 10 }),
    updateCabLogUpload: ({ admin }) => admin.updateCabLogUpload("demo-cab-1", true),
    sendCabLogs: ({ admin }) => admin.sendCabLogs("demo-cab-1"),
    createReport: ({ player }) =>
      player.createReport({ problem: "missing_clip", note: "", cab_id: "demo-cab-1", time: new Date(now).toISOString() }),
    configureOBS: ({ admin }) => admin.configureOBS("demo-cab-2"),
    launchOBS: ({ admin }) => admin.launchOBS("demo-cab-1"),
    restartOBS: ({ admin }) => admin.restartOBS("demo-cab-1"),
    installFFmpeg: ({ admin }) => admin.installFFmpeg("demo-cab-1"),
    pairCab: ({ admin }) => admin.pairCab("demo-cab-1", "ABCD-EFGH"),
    getCabLogs: ({ admin }) => admin.getCabLogs("demo-cab-1"),
    testCabDetection: ({ admin }) => admin.testCabDetection("demo-cab-1"),
    restartCab: ({ admin }) => admin.restartCab("demo-cab-1"),
    setMemberGameTag: ({ admin }) => admin.setMemberGameTag("demo-member", footage.game_type, "a # 1"),
    updatePlayer: ({ admin }) => admin.updatePlayer("demo-request", { status: "approved" }),
    removePlayer: ({ admin }) => admin.removePlayer("demo-request"),
    rotateCabToken: ({ admin }) => admin.rotateCabToken("demo-cab-1"),
    deleteCab: ({ admin }) => admin.deleteCab("demo-cab-1"),
  };
  // The demo greys out YouTube, so these are never called.
  const youtube = ["disconnectYouTube", "updateYouTubeDefaults", "uploadClip"];
  // Synchronous URL builder (not a fetch call).
  const nonFetch = ["cabLogsDownloadURL"];

  it("covers every API method", () => {
    const methods = Object.entries(createArcadeAPI("demo")).flatMap(([name, v]) =>
      typeof v === "function" ? [name] : [],
    );
    expect([...Object.keys(calls), ...youtube, ...nonFetch].sort()).toEqual(methods.sort());
  });

  it.each(Object.keys(calls))("%s", async (name) => {
    const storage = memoryStorage();
    await calls[name]({
      player: visit("player", storage).api,
      admin: visit("admin", storage).api,
    }).catch(() => {});
    const expected = contract[name === "getTimelineIfChanged" ? "getTimeline" : name];
    expect(shapeErrors(last.body, expected.body)).toEqual([]);
    expect(last.status).toBe(expected.status);
  });

  it("getMe as admin", async () => {
    const me = await visit("admin", memoryStorage()).api.getMe();
    const shape = contract["getMe as admin"].body as { access_requests: unknown };
    expect(me.access_requests).toHaveLength(1);
    expect(shapeErrors(me.access_requests, shape.access_requests)).toEqual([]);
  });

  it("getMe signed out", async () => {
    const { api, backend } = visit("player", memoryStorage());
    await api.logout();
    await api.getMe();
    expect(shapeErrors(last.body, contract["getMe signed out"].body)).toEqual([]);
    await expect(api.getTimeline("demo-cab-1")).rejects.toMatchObject({ status: 401 });
    backend.signIn();
    expect((await api.getMe()).authenticated).toBe(true);
  });
});

describe("the demo arcade", () => {
  it("saves the visitor's songs, and a deleted clip stays deleted", async () => {
    const { api } = visit("player", memoryStorage());
    const mine = footage.feeds["1"].songs.filter(
      (s) => s.outcome !== "ended_early" && now - Date.parse(s.end_time) >= 20_000,
    );
    const first = (await api.getMe()).clips!;
    expect(first).toHaveLength(mine.length);
    expect(first[0]).toMatchObject({
      title: "NOVA Gargoyle S21 946k AA+ RG",
      status: "ready",
      auto_saved: true,
      result: "passed",
      video_url: footage.song_clips[0]!.video_url,
    });
    await api.deleteClip(first[0].id);
    pass(5_000);
    expect((await api.getMe()).clips!.map((c) => c.id)).toEqual(first.slice(1).map((c) => c.id));
  });

  it("follows what the admin page allows the visitor", async () => {
    const storage = memoryStorage();
    const { api } = visit("player", storage);
    const { api: admin } = visit("admin", storage);
    const access = async () => (await api.getMe()).user!.access;
    expect(await access()).toEqual({
      status: "approved",
      auto_save: true,
      live_view: true,
      live_view_level: "full",
    });
    await admin.updatePlayer("demo-player", { live_view_level: "anonymized" });
    const anonMe = await api.getMe();
    expect(anonMe.user!.access.live_view_level).toBe("anonymized");
    const anonPT = anonMe.cabs![0].play_timeline!;
    expect(anonPT.anonymized).toBe(true);
    for (const sp of anonPT.spans) {
      expect(sp.label).toBeUndefined();
      expect(sp.mapped).toBeUndefined();
      expect(sp.is_me).toBeUndefined();
      expect(sp.basic_mode).toBeUndefined();
    }
    await expect(api.getTimeline("demo-cab-2")).rejects.toMatchObject({ status: 403 });

    await admin.updatePlayer("demo-player", { live_view_level: "names" });
    const namedMe = await api.getMe();
    expect(namedMe.cabs![0].play_timeline!.anonymized).toBe(false);
    await expect(api.getTimeline("demo-cab-2")).rejects.toMatchObject({ status: 403 });

    await admin.updatePlayer("demo-player", { live_view_level: "none" });
    expect((await api.getMe()).cabs![0].play_timeline).toBeUndefined();

    await admin.updatePlayer("demo-player", { live_view: false });
    await expect(api.getTimeline("demo-cab-2")).rejects.toMatchObject({ status: 403 });
    await admin.updatePlayer("demo-player", { status: "blocked" });
    await expect(api.join("Me")).rejects.toMatchObject({ status: 403 });
    await expect(admin.updatePlayer("demo-player", { live_view: true })).rejects.toMatchObject({ status: 400 });

    // Asking again after a removal is approved after 10 seconds, defaulting to anonymized.
    await admin.removePlayer("demo-player");
    expect((await admin.getAdminOverview()).players.map((p) => p.user_sub)).not.toContain("demo-player");
    expect((await api.join("Me")).access.status).toBe("pending");
    pass(5_000);
    expect((await access()).status).toBe("pending");
    pass(5_000);
    expect(await access()).toEqual({
      status: "approved",
      auto_save: true,
      live_view: false,
      live_view_level: "anonymized",
    });
  });

  it("shows waiting requests to admins only", async () => {
    const storage = memoryStorage();
    const { api } = visit("player", storage);
    const { api: admin } = visit("admin", storage);
    expect((await api.getMe()).access_requests).toBeUndefined();
    expect((await admin.getMe()).access_requests!.map((p) => p.user_sub)).toEqual(["demo-request"]);
    await admin.updatePlayer("demo-request", { status: "approved" });
    expect((await admin.getMe()).access_requests).toEqual([]);
  });

  it("keeps visitors apart, and reset only affects the visitor who asked", async () => {
    const [a, b] = [memoryStorage(), memoryStorage()].map((s) => visit("admin", s));
    await a.api.updateSettings({ name: "Mine", timezone: "UTC", title_prefix: "" });
    await b.api.updateSettings({ name: "Theirs", timezone: "UTC", title_prefix: "" });
    a.backend.reset();
    expect((await a.api.getMe()).arcade.name).toBe("Demo Arcade");
    expect((await b.api.getMe()).arcade.name).toBe("Theirs");
  });

  it("cuts a clip from whole segments", async () => {
    const { api } = visit("player", memoryStorage());
    const from = Date.parse(footage.feeds["1"].hls_generations[0].start_time);
    const at = (sec: number) => new Date(from + sec * 1000).toISOString();
    const { clip } = await api.extractClip("demo-cab-1", { start_time: at(5), end_time: at(13), title: "" });
    expect(clip).toMatchObject({ status: "queued", start_time: at(4), end_time: at(16), duration_sec: 12 });
    expect(clip.title).toMatch(/^Demo Clip — 2026-12-28 \d{1,2}:\d\d AM$/);
    pass(2_000);
    const find = async () => (await api.getMe()).clips!.find((c) => c.id === clip.id)!;
    expect((await find()).status).toBe("extracting");
    clips.result = built;
    expect(await find()).toMatchObject({ status: "ready", video_url: built.video_url, size_bytes: 42 });
    await api.deleteClip(clip.id);
    expect(clips.forgotten).toContain(clip.id);
  });

  it("uses a finished song clip if the browser cannot cut one", async () => {
    const { api } = visit("player", memoryStorage());
    const song = footage.feeds["1"].songs[0];
    const { clip } = await api.extractClip("demo-cab-1", { ...song, title: "Mine" });
    clips.result = new Error("no");
    pass(2_000);
    const got = (await api.getMe()).clips!.find((c) => c.id === clip.id)!;
    expect(got).toMatchObject({ status: "ready", video_url: footage.song_clips[0]!.video_url });
  });

  it("replaces the oldest automatic clip once a cab is full, and never one saved by hand", async () => {
    const storage = memoryStorage();
    const { api } = visit("player", storage);
    const { api: admin } = visit("admin", storage);
    await admin.updateCabStorage("demo-cab-1", { live_retention_hours: 1, clip_retention_days: 7, max_clips_per_user: 10 });
    const song = footage.feeds["1"].songs[0];
    const save = (replace?: string) =>
      api.extractClip("demo-cab-1", { ...song, title: "Mine", ...(replace ? { replace_clip_id: replace } : {}) });
    const saved = (await api.getMe()).clips!;
    expect(saved.length).toBeGreaterThan(0);
    for (let i = saved.length; i < 10; i++) {
      const { clip } = await save();
      expect(Date.parse(clip.expires_at) - Date.parse(clip.created_at)).toBe(7 * 86_400_000);
    }
    for (const old of saved.slice().reverse()) {
      await expect(save()).rejects.toMatchObject({ code: "clip_limit_replace", replace: { id: old.id, title: old.title } });
      await save(old.id);
    }
    const all = (await api.getMe()).clips!;
    expect(all).toHaveLength(10);
    expect(all.some((c) => c.auto_saved)).toBe(false);
    await expect(save()).rejects.toMatchObject({ status: 409, code: "clip_limit" });
  });

  it("controls recording and OBS settings from the admin page", async () => {
    const { api } = visit("admin", memoryStorage());
    const cab = async () => (await api.getAdminOverview()).cabs[1];
    expect((await cab()).obs_changes).toHaveLength(1);
    const { command } = await api.configureOBS("demo-cab-2");
    pass(3_000);
    expect((await api.getCommand(command.id)).command.status).toBe("done");
    expect((await cab()).obs_changes).toEqual([]);
    await api.updateCabRecording("demo-cab-2", { keep_recording: false });
    expect(await cab()).toMatchObject({ keep_recording: false, recording_active: false });
    await expect(
      api.updateCabStorage("demo-cab-2", { live_retention_hours: 24, clip_retention_days: 30, max_clips_per_user: 50 }),
    ).rejects.toThrow("does not fit");
  });

  it("supports pairing, remote OBS/FFmpeg actions, and daemon logs", async () => {
    const { api, backend } = visit("admin", memoryStorage());
    await api.createCab({ id: "extra-cab", name: "Extra" });
    await expect(api.pairCab("extra-cab", "ABCD-EFGH")).resolves.toEqual({ ok: true });
    await expect(api.pairCab("extra-cab", " ")).rejects.toThrow("does not match");
    expect((await api.getAdminOverview()).cabs[0].online).toBe(true);

    await api.rotateCabToken("demo-cab-1");
    expect((await api.getAdminOverview()).cabs[0].online).toBe(false);
    pass(25_000);
    expect((await api.getAdminOverview()).cabs[0].online).toBe(true);

    const { command: launchCmd } = await api.launchOBS("demo-cab-1");
    expect(launchCmd.type).toBe("launch_obs");
    const { command: restartCmd } = await api.restartOBS("demo-cab-1");
    expect(restartCmd.type).toBe("restart_obs");
    const { command: ffCmd } = await api.installFFmpeg("demo-cab-1");
    expect(ffCmd.type).toBe("install_ffmpeg");

    const allLogs = await api.getCabLogs("demo-cab-1");
    expect(allLogs.lines.length).toBeGreaterThan(1);
    const warnLogs = await api.getCabLogs("demo-cab-1", { level: "warn" });
    expect(warnLogs.lines.every((l) => l.includes("level=WARN") || l.includes("level=ERROR"))).toBe(true);
    const dl = await backend.fetch(api.cabLogsDownloadURL("demo-cab-1"));
    expect(dl.headers.get("Content-Type")).toContain("text/plain");
    expect(await dl.text()).toContain("Stream Cab daemon started");
  });

  it("turns sending logs on and off, and takes reports", async () => {
    const storage = memoryStorage();
    const { api: admin } = visit("admin", storage);
    const { api } = visit("player", storage);
    const cab = async () => (await admin.getAdminOverview()).cabs[0];
    expect(await cab()).toMatchObject({ log_upload: false, logs_supported: true });
    await admin.updateCabLogUpload("demo-cab-1", true);
    expect((await cab()).log_upload).toBe(true);
    const { command } = await admin.sendCabLogs("demo-cab-1");
    pass(3_000);
    expect((await admin.getCommand(command.id)).command.status).toBe("done");

    const clip = (await api.getMe()).clips![0];
    expect((await api.createReport({ problem: "cut_short", note: "x", clip_id: clip.id })).code).toMatch(/^SC-/);
    await expect(api.createReport({ problem: "other", note: "", clip_id: "nope" })).rejects.toMatchObject({ status: 404 });
    const old = new Date(now - 15 * 86_400_000).toISOString();
    await expect(
      api.createReport({ problem: "missing_clip", note: "", cab_id: "demo-cab-1", time: old }),
    ).rejects.toThrow("within the last 14 days");
  });

  it("restarts a cab", async () => {
    const { api } = visit("admin", memoryStorage());
    const { command } = await api.restartCab("demo-cab-1");
    pass(3_000);
    expect((await api.getCommand(command.id)).command.status).toBe("done");
    expect((await api.getAdminOverview()).cabs[0].online).toBe(false);
    pass(15_000);
    expect((await api.getAdminOverview()).cabs[0].online).toBe(true);
  });

  it("limits how often a chunk can be split", async () => {
    const { api } = visit("admin", memoryStorage());
    await api.splitDVR("demo-cab-1");
    pass(4_500);
    await expect(api.splitDVR("demo-cab-1")).rejects.toThrow("Please wait 11 seconds before splitting again.");
  });

  it("moves a tag to another member when the admin links it", async () => {
    const { api } = visit("admin", memoryStorage());
    const [unmapped] = (await api.getAdminOverview()).recent_unmapped_tags!;
    expect(unmapped.tag).toBe("RIVAL#1234");
    await api.setMemberGameTag("demo-request", unmapped.game_type, unmapped.tag);
    expect((await api.getAdminOverview()).recent_unmapped_tags).toEqual([]);
    const labels = (await api.getTimeline("demo-cab-1")).songs!.flatMap((s) => s.players.map((p) => p.label));
    expect(labels).toContain("Alex (sample)");
  });

  it("starts over when the footage changes", async () => {
    const storage = memoryStorage();
    const { api } = visit("admin", storage);
    await api.updateSettings({ name: "Mine", timezone: "UTC", title_prefix: "" });
    storage.save({ ...storage.load()!, rev: "older" });
    expect((await api.getMe()).arcade.name).toBe("Demo Arcade");
  });
});

it("matches tags like the server", () => {
  expect(tagsMatch("nova # 7410", "NOVA#7410")).toBe(true);
  expect(tagsMatch("NOVA", "NOVA#7410")).toBe(true);
  expect(tagsMatch("NOVA#1", "NOVA#7410")).toBe(false);
  expect(tagsMatch("", "")).toBe(false);
});

it("finds segments across two recordings", () => {
  const feed = footage.feeds["1"];
  const [first, second] = feed.hls_generations;
  const joint = Date.parse(second.start_time);
  const got = piecesForRange("1", feed, joint - 5_000, joint + 1_000)!;
  expect(got.pieces).toEqual([
    { feed: "1", generation: first.id, first: first.durations_ms.length - 2, count: 2 },
    { feed: "1", generation: second.id, first: 0, count: 1 },
  ]);
  expect([got.start - joint, got.end - joint]).toEqual([-8_000, 4_000]);
  expect(piecesForRange("1", feed, 0, 1_000)).toBeNull();
});
