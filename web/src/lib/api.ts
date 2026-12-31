import type { VideoSettings } from "./youtube";
import type {
  AdminOverviewResponse,
  CabLogsResponse,
  CabTimelineResponse,
  ClipItem,
  CommandStatus,
  CreateArcadeRequest,
  CreateArcadeResponse,
  CreateCabRequest,
  CreateCabResponse,
  CreateInviteResponse,
  CreateReportRequest,
  CreateReportResponse,
  DirectoryEntry,
  ExtractClipRequest,
  JobItem,
  JoinResponse,
  LogSettings,
  MeResponse,
  PlatformMeResponse,
  RedeemCoAdminResponse,
  RedeemInviteResponse,
  ReplaceableClip,
  RotateTokenResponse,
  SlugCheckResponse,
  UpdateArcadeSettingsRequest,
  UpdateArcadeSettingsResponse,
  UpdateCabRecordingRequest,
  UpdateCabRequest,
  UpdateCabResponse,
  UpdateCabStorageRequest,
  UpdateLogSettingsRequest,
  UpdatePlayerRequest,
  UpdatePlayerResponse,
  WaveformItem,
  YouTubeDefaults,
} from "../types";

export class APIError extends Error {
  status: number;
  code?: string;
  /** Saving again with this clip's ID deletes it to make room. */
  replace?: ReplaceableClip;

  constructor(message: string, status: number, code?: string, replace?: ReplaceableClip) {
    super(message);
    this.name = "APIError";
    this.status = status;
    this.code = code;
    this.replace = replace;
  }
}

async function readError(resp: Response, fallback: string): Promise<APIError> {
  const data = (await resp.json().catch(() => ({}))) as {
    error?: string;
    error_code?: string;
    replace?: ReplaceableClip;
  };
  return new APIError(data.error || fallback, resp.status, data.error_code, data.replace);
}

type Transport = (path: string, init: RequestInit) => Promise<Response>;

let transport: Transport = (path, init) => fetch(path, init);

/** Replaces the network for every API call. Only the demo does this. */
export function setTransport(next: Transport): void {
  transport = next;
}

async function fetchJSON<T>(path: string, init: RequestInit = {}): Promise<T> {
  const resp = await transport(path, {
    ...init,
    credentials: "same-origin",
  });
  if (!resp.ok) {
    throw await readError(resp, `Request failed (HTTP ${resp.status})`);
  }
  return (await resp.json()) as T;
}

export const platformAPI = {
  getMe(): Promise<PlatformMeResponse> {
    return fetchJSON<PlatformMeResponse>("/api/platform/me");
  },

  checkSlug(slug: string): Promise<SlugCheckResponse> {
    return fetchJSON<SlugCheckResponse>(
      `/api/platform/slug-check?slug=${encodeURIComponent(slug)}`,
    );
  },

  createArcade(payload: CreateArcadeRequest): Promise<CreateArcadeResponse> {
    return fetchJSON<CreateArcadeResponse>("/api/platform/arcades", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
  },

  createInvite(
    label: string,
    kind: "arcade_create" | "super_admin" = "arcade_create",
  ): Promise<CreateInviteResponse> {
    return fetchJSON<CreateInviteResponse>("/api/platform/invites", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ kind, label }),
    });
  },

  deleteInvite(code: string): Promise<{ ok: boolean }> {
    return fetchJSON<{ ok: boolean }>(`/api/platform/invites/${encodeURIComponent(code)}`, {
      method: "DELETE",
    });
  },

  redeemInvite(
    inviteCode: string,
    expectedKind?: "super_admin" | "arcade_coadmin",
  ): Promise<RedeemInviteResponse> {
    return fetchJSON<RedeemInviteResponse>("/api/platform/redeem-invite", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(
        expectedKind
          ? { invite_code: inviteCode, expected_kind: expectedKind }
          : { invite_code: inviteCode },
      ),
    });
  },

  redeemCoAdmin(inviteCode: string): Promise<RedeemCoAdminResponse> {
    return fetchJSON<RedeemCoAdminResponse>("/api/platform/redeem-coadmin", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ invite_code: inviteCode }),
    });
  },

  removeSuperAdmin(sub: string): Promise<{ ok: boolean }> {
    return fetchJSON<{ ok: boolean }>(`/api/platform/super-admins/${encodeURIComponent(sub)}`, {
      method: "DELETE",
    });
  },

  deleteArcade(slug: string): Promise<{ ok: boolean }> {
    return fetchJSON<{ ok: boolean }>(`/api/platform/arcades/${encodeURIComponent(slug)}`, {
      method: "DELETE",
    });
  },

  getLogSettings(): Promise<LogSettings> {
    return fetchJSON<LogSettings>("/api/platform/logs");
  },

  updateLogSettings(payload: UpdateLogSettingsRequest): Promise<LogSettings> {
    return fetchJSON<LogSettings>("/api/platform/logs", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
  },

  deleteAccount(): Promise<{ ok: boolean }> {
    return fetchJSON<{ ok: boolean }>("/api/account", {
      method: "DELETE",
    });
  },

  getDirectoryEntry(slug: string): Promise<DirectoryEntry> {
    return fetchJSON<DirectoryEntry>(`/api/directory/${encodeURIComponent(slug)}`);
  },

  async logout(): Promise<void> {
    await fetch("/auth/logout", { method: "POST", credentials: "same-origin" });
  },
};

export function createArcadeAPI(slug: string) {
  const encodedSlug = encodeURIComponent(slug);
  const base = `/api/arcades/${encodedSlug}`;

  return {
    slug,
    base,

    getMe(): Promise<MeResponse> {
      return fetchJSON<MeResponse>(`${base}/me`);
    },

    updateProfile(payload: { display_name: string }): Promise<{ display_name: string }> {
      return fetchJSON<{ display_name: string }>(`${base}/profile`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    updateYouTubeDefaults(payload: YouTubeDefaults): Promise<{ youtube_defaults: YouTubeDefaults }> {
      return fetchJSON<{ youtube_defaults: YouTubeDefaults }>(`${base}/youtube-defaults`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    disconnectYouTube(): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(`${base}/youtube`, { method: "DELETE" });
    },

    async logout(): Promise<void> {
      await fetchJSON<{ ok: boolean }>("/auth/logout", { method: "POST" });
    },

    join(displayName: string): Promise<JoinResponse> {
      return fetchJSON<JoinResponse>(`${base}/join`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ display_name: displayName }),
      });
    },

    getTimeline(cabID: string): Promise<CabTimelineResponse> {
      return fetchJSON<CabTimelineResponse>(
        `${base}/cabs/${encodeURIComponent(cabID)}/dvr/timeline`,
      );
    },

    async getTimelineIfChanged(
      cabID: string,
      etag?: string,
    ): Promise<{ modified: true; data: CabTimelineResponse; etag: string } | { modified: false }> {
      const resp = await transport(`${base}/cabs/${encodeURIComponent(cabID)}/dvr/timeline`, {
        credentials: "same-origin",
        headers: etag ? { "If-None-Match": etag } : undefined,
      });
      if (resp.status === 304) {
        return { modified: false };
      }
      if (!resp.ok) {
        throw await readError(resp, `Request failed (HTTP ${resp.status})`);
      }
      const data = (await resp.json()) as CabTimelineResponse;
      return { modified: true, data, etag: resp.headers.get("ETag") ?? "" };
    },

    getWaveforms(cabID: string): Promise<{ waveforms: WaveformItem[] }> {
      return fetchJSON<{ waveforms: WaveformItem[] }>(
        `${base}/cabs/${encodeURIComponent(cabID)}/dvr/waveforms`,
      );
    },

    splitDVR(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/cabs/${encodeURIComponent(cabID)}/dvr/split`,
        { method: "POST" },
      );
    },

    getCommand(cmdID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(`${base}/commands/${encodeURIComponent(cmdID)}`);
    },

    extractClip(cabID: string, payload: ExtractClipRequest): Promise<{ clip: ClipItem }> {
      return fetchJSON<{ clip: ClipItem }>(`${base}/cabs/${encodeURIComponent(cabID)}/clips`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    uploadClip(clipID: string, settings: VideoSettings): Promise<{ job: JobItem }> {
      return fetchJSON<{ job: JobItem }>(`${base}/clips/${encodeURIComponent(clipID)}/upload`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(settings),
      });
    },

    deleteClip(clipID: string): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(`${base}/clips/${encodeURIComponent(clipID)}`, {
        method: "DELETE",
      });
    },

    retryJob(jobID: string): Promise<{ job: JobItem }> {
      return fetchJSON<{ job: JobItem }>(`${base}/jobs/${encodeURIComponent(jobID)}/retry`, {
        method: "POST",
      });
    },

    setJobArchived(jobID: string, archived: boolean): Promise<{ job: JobItem }> {
      return fetchJSON<{ job: JobItem }>(`${base}/jobs/${encodeURIComponent(jobID)}/archive`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ archived }),
      });
    },

    archiveAllJobs(): Promise<{ archived_count: number }> {
      return fetchJSON<{ archived_count: number }>(`${base}/jobs/archive-all`, {
        method: "POST",
      });
    },

    createReport(payload: CreateReportRequest): Promise<CreateReportResponse> {
      return fetchJSON<CreateReportResponse>(`${base}/reports`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    getAdminOverview(): Promise<AdminOverviewResponse> {
      return fetchJSON<AdminOverviewResponse>(`${base}/admin/overview`);
    },

    updateSettings(payload: UpdateArcadeSettingsRequest): Promise<UpdateArcadeSettingsResponse> {
      return fetchJSON<UpdateArcadeSettingsResponse>(`${base}/admin/settings`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    createCoAdminInvite(label: string): Promise<CreateInviteResponse> {
      return fetchJSON<CreateInviteResponse>(`${base}/admin/coadmin-invites`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ label }),
      });
    },

    deleteCoAdminInvite(code: string): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(
        `${base}/admin/coadmin-invites/${encodeURIComponent(code)}`,
        { method: "DELETE" },
      );
    },

    addArcadeAdmin(userSub: string): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(`${base}/admin/admins`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ user_sub: userSub }),
      });
    },

    removeArcadeAdmin(userSub: string): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(
        `${base}/admin/admins/${encodeURIComponent(userSub)}`,
        { method: "DELETE" },
      );
    },

    createCab(payload: CreateCabRequest): Promise<CreateCabResponse> {
      return fetchJSON<CreateCabResponse>(`${base}/admin/cabs`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    updateCab(cabID: string, payload: UpdateCabRequest): Promise<UpdateCabResponse> {
      return fetchJSON<UpdateCabResponse>(`${base}/admin/cabs/${encodeURIComponent(cabID)}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    updateCabStorage(cabID: string, payload: UpdateCabStorageRequest): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/storage`,
        {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        },
      );
    },

    updateCabRecording(
      cabID: string,
      payload: UpdateCabRecordingRequest,
    ): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/recording`,
        {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        },
      );
    },

    updateCabLogUpload(cabID: string, on: boolean): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/log-upload`,
        {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ on }),
        },
      );
    },

    sendCabLogs(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/send-logs`,
        { method: "POST" },
      );
    },

    configureOBS(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/configure-obs`,
        { method: "POST" },
      );
    },

    launchOBS(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/obs/launch`,
        { method: "POST" },
      );
    },

    restartOBS(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/obs/restart`,
        { method: "POST" },
      );
    },

    installFFmpeg(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/install-ffmpeg`,
        { method: "POST" },
      );
    },

    pairCab(cabID: string, code: string): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(`${base}/admin/cabs/${encodeURIComponent(cabID)}/pair`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ code }),
      });
    },

    getCabLogs(
      cabID: string,
      opts: { lines?: number; level?: "all" | "warn" } = {},
    ): Promise<CabLogsResponse> {
      const qs = new URLSearchParams();
      if (opts.lines) qs.set("lines", String(opts.lines));
      if (opts.level === "warn") qs.set("level", "warn");
      const query = qs.toString();
      return fetchJSON<CabLogsResponse>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/logs${query ? `?${query}` : ""}`,
      );
    },

    cabLogsDownloadURL(cabID: string): string {
      return `${base}/admin/cabs/${encodeURIComponent(cabID)}/logs?download=1`;
    },

    testCabDetection(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/test-detection`,
        { method: "POST" },
      );
    },

    restartCab(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/restart`,
        { method: "POST" },
      );
    },

    setMemberGameTag(
      userSub: string,
      gameType: string,
      tag: string,
    ): Promise<{ ok: boolean; tag: string }> {
      return fetchJSON<{ ok: boolean; tag: string }>(`${base}/admin/game-tags`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ user_sub: userSub, game_type: gameType, tag }),
      });
    },

    updatePlayer(userSub: string, payload: UpdatePlayerRequest): Promise<UpdatePlayerResponse> {
      return fetchJSON<UpdatePlayerResponse>(
        `${base}/admin/players/${encodeURIComponent(userSub)}`,
        {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        },
      );
    },

    removePlayer(userSub: string): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(`${base}/admin/players/${encodeURIComponent(userSub)}`, {
        method: "DELETE",
      });
    },

    rotateCabToken(cabID: string): Promise<RotateTokenResponse> {
      return fetchJSON<RotateTokenResponse>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/rotate-token`,
        { method: "POST" },
      );
    },

    async deleteCab(cabID: string): Promise<void> {
      await fetchJSON<unknown>(`${base}/admin/cabs/${encodeURIComponent(cabID)}`, {
        method: "DELETE",
      });
    },
  };
}

export type ArcadeAPI = ReturnType<typeof createArcadeAPI>;
