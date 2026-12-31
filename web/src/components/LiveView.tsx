import { Suspense, lazy, useCallback, useEffect, useId, useRef, useState } from "react";
import { APIError, type ArcadeAPI } from "../lib/api";
import { formatRecordedAt } from "../lib/hub";
import type {
  CabView,
  ClipItem,
  ClipResult,
  ClipSong,
  DVRAnnotationItem,
  DVRChunkItem,
  DVRSongItem,
  HLSGenerationItem,
  LiveViewLevel,
} from "../types";
import { cabActivityStatus, cabStatus, CollapsibleCard, StatusChip } from "./CollapsibleCard";
import { useConfirmDialog } from "./ConfirmDialog";
import { PlayTimelineBar } from "./PlayTimelineBar";
import { getActiveOnPadPlayers } from "./playTimelineMath";
import { getPlayerColor } from "./timelinePlayerStyle";

const LazyDvrTimeline = lazy(() =>
  import("./DvrTimeline").then((m) => ({ default: m.DvrTimeline })),
);

const TIMELINE_POLL_INTERVAL_MS = 15_000;

export interface LiveViewProps {
  api: ArcadeAPI;
  timezone: string;
  cabs: CabView[];
  liveViewLevel: LiveViewLevel;
  /** replacedID is the clip that was deleted to make room, if any. */
  onClipExtracted: (clip: ClipItem, replacedID?: string) => void;
  onCabsUpdated: (updater: (prev: CabView[]) => CabView[]) => void;
  onAlert: (msg: string) => void;
}

export function LiveView({ cabs, liveViewLevel, ...rest }: LiveViewProps) {
  // Always collapsed on page load — never persisted. One cab at a time, so only one streams.
  const [openCabID, setOpenCabID] = useState("");
  const headingId = useId();
  const isFull = liveViewLevel === "full";
  const shownCabs = isFull ? cabs : cabs.filter((c) => Boolean(c.game_type?.trim()));
  if (shownCabs.length === 0) return null;

  return (
    <section aria-labelledby={headingId} className="space-y-3">
      <h2 id={headingId} className="sr-only">
        Cabinets
      </h2>
      {shownCabs.map((cab) => {
        const showBar =
          Boolean(cab.play_timeline) &&
          (cab.online || (cab.play_timeline?.spans.length ?? 0) > 0);
        const activePlayers = cab.online ? getActiveOnPadPlayers(cab.play_timeline) : [];
        const playingNow =
          activePlayers.length > 0 ? (
            <span
              className="flex min-w-0 max-w-64 items-center gap-2 text-xs font-medium text-ink"
              title={`Playing: ${activePlayers.map((p) => p.label).join(" · ")}`}
            >
              <span className="shrink-0 text-muted">Playing:</span>
              {activePlayers.map((p) => {
                const color = getPlayerColor({
                  label: p.label,
                  mapped: p.mapped,
                  isMe: p.isMe,
                  basicMode: p.basicMode,
                });
                return (
                  <span
                    key={`${p.side}-${p.label}`}
                    className="flex min-w-0 items-center gap-1.5"
                  >
                    <span
                      className={`h-2 w-2 shrink-0 rounded-xs ${color.dot}`}
                      aria-hidden="true"
                    />
                    <span className="truncate">{p.shortLabel}</span>
                  </span>
                );
              })}
            </span>
          ) : null;
        const bar =
          showBar && cab.play_timeline ? (
            <PlayTimelineBar
              timeline={cab.play_timeline}
              timezone={rest.timezone}
              offline={!cab.online}
              interactive
            />
          ) : null;

        if (!isFull) {
          return (
            <div
              key={cab.id}
              className="rounded-lg border border-border bg-surface px-4 py-3 sm:px-5"
            >
              <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-2">
                <h3 className="max-w-full shrink-0 truncate text-base font-semibold text-ink">
                  {cab.name}
                </h3>
                <div className="flex flex-wrap items-center gap-1.5 justify-end">
                  {playingNow ?? <StatusChip {...cabActivityStatus(cab)} />}
                </div>
              </div>
              {bar ? <div className="mt-2 min-w-0">{bar}</div> : null}
            </div>
          );
        }

        return (
          <CollapsibleCard
            key={cab.id}
            title={cab.name}
            headerMeta={playingNow}
            headerBottom={bar}
            chips={[cabStatus(cab)]}
            open={openCabID === cab.id}
            onToggle={() => setOpenCabID((prev) => (prev === cab.id ? "" : cab.id))}
          >
            <CabLivePanel {...rest} cab={cab} />
          </CollapsibleCard>
        );
      })}
    </section>
  );
}

type CabLiveProps = Omit<LiveViewProps, "cabs" | "liveViewLevel"> & { cab: CabView };

function CabLivePanel({
  api,
  timezone,
  cab,
  onClipExtracted,
  onCabsUpdated,
  onAlert,
}: CabLiveProps) {
  const cabID = cab.id;

  const [chunks, setChunks] = useState<DVRChunkItem[]>([]);
  const [hlsGenerations, setHlsGenerations] = useState<HLSGenerationItem[]>([]);
  const [hlsPlaylistURL, setHlsPlaylistURL] = useState("");
  const [annotations, setAnnotations] = useState<DVRAnnotationItem[]>([]);
  const [songs, setSongs] = useState<DVRSongItem[]>([]);
  const [loadingTimeline, setLoadingTimeline] = useState(false);
  const [extracting, setExtracting] = useState(false);
  const { confirm, dialog: confirmDialog } = useConfirmDialog();

  const mountedRef = useRef(true);
  const timelineReqSeqRef = useRef(0);
  const timelineETagRef = useRef("");
  const lastTimelineCabStateRef = useRef<{
    online: boolean;
    recordingActive: boolean;
  } | null>(null);
  const prevCabStateRef = useRef<{
    online: boolean;
    recordingActive: boolean;
  } | null>(null);

  useEffect(() => {
    timelineETagRef.current = "";
  }, [cabID]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const loadTimeline = useCallback(
    async (opts?: { silent?: boolean }) => {
      const silent = Boolean(opts?.silent);
      const reqID = ++timelineReqSeqRef.current;
      if (!silent) setLoadingTimeline(true);
      try {
        const result = await api.getTimelineIfChanged(
          cabID,
          silent ? timelineETagRef.current || undefined : undefined,
        );
        if (!mountedRef.current || reqID !== timelineReqSeqRef.current) return;
        if (!result.modified) return;
        timelineETagRef.current = result.etag;
        const data = result.data;
        setChunks(data.chunks || []);
        setHlsGenerations(data.hls_generations || []);
        setHlsPlaylistURL(data.hls_playlist_url || "");
        setAnnotations(data.annotations || []);
        setSongs(data.songs || []);
        if (data.cab) {
          lastTimelineCabStateRef.current = {
            online: data.cab.online,
            recordingActive: data.cab.recording_active,
          };
          onCabsUpdated((prev) =>
            prev.map((c) =>
              c.id === data.cab.id
                ? { ...data.cab, play_timeline: data.cab.play_timeline ?? c.play_timeline }
                : c,
            ),
          );
        }
      } catch (err) {
        if (!mountedRef.current || reqID !== timelineReqSeqRef.current) return;
        if (!silent) {
          onAlert(err instanceof Error ? err.message : "Could not load DVR timeline.");
        }
      } finally {
        if (mountedRef.current && reqID === timelineReqSeqRef.current) {
          setLoadingTimeline(false);
        }
      }
    },
    [api, cabID, onAlert, onCabsUpdated],
  );

  const loadWaveforms = useCallback(async () => (await api.getWaveforms(cabID)).waveforms, [api, cabID]);

  // Fetch timeline on open, poll silently every 15s while visible, and refresh on returning to the tab.
  useEffect(() => {
    void loadTimeline();
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") {
        void loadTimeline({ silent: true });
      }
    }, TIMELINE_POLL_INTERVAL_MS);
    const onVisibilityChange = () => {
      if (document.visibilityState === "visible") {
        void loadTimeline({ silent: true });
      }
    };
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [loadTimeline]);

  // Refresh timeline immediately when the cab flips online or resumes recording.
  useEffect(() => {
    const prev = prevCabStateRef.current;
    const next = { online: cab.online, recordingActive: cab.recording_active };
    prevCabStateRef.current = next;

    if (!prev) return;
    const cameOnline = !prev.online && next.online;
    const resumedRecording = !prev.recordingActive && next.recordingActive;
    if (!cameOnline && !resumedRecording) return;

    const lastFromTimeline = lastTimelineCabStateRef.current;
    if (
      lastFromTimeline &&
      lastFromTimeline.online === next.online &&
      lastFromTimeline.recordingActive === next.recordingActive
    ) {
      return;
    }
    void loadTimeline({ silent: true });
  }, [loadTimeline, cab.online, cab.recording_active]);

  const handleExtractClip = async (payload: {
    startTime: string;
    endTime: string;
    title: string;
    result?: ClipResult;
    song?: ClipSong;
  }): Promise<boolean> => {
    if (extracting) return false;
    onAlert("");
    setExtracting(true);
    try {
      let replaceID: string | undefined;
      for (;;) {
        try {
          const { clip } = await api.extractClip(cabID, {
            start_time: payload.startTime,
            end_time: payload.endTime,
            title: payload.title,
            ...(payload.result ? { result: payload.result } : {}),
            ...(payload.song ? { song: payload.song } : {}),
            ...(replaceID ? { replace_clip_id: replaceID } : {}),
          });
          if (!mountedRef.current) return false;
          if (clip) {
            onClipExtracted(clip, replaceID);
          }
          return true;
        } catch (err) {
          // The cab is full. Ask about the clip that would go, and again if that is another one by now.
          const old = err instanceof APIError ? err.replace : undefined;
          if (!old || !mountedRef.current) throw err;
          if (
            !(await confirm({
              title: "Replace your oldest automatic clip?",
              message: `You have as many clips as ${cab.name} keeps for you. Saving this one deletes your oldest automatic clip:\n\n${old.title}\nSaved ${formatRecordedAt(old.created_at, timezone)}`,
              confirmLabel: "Replace clip",
            }))
          ) {
            return false;
          }
          replaceID = old.id;
        }
      }
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Could not save that clip.");
      }
      return false;
    } finally {
      if (mountedRef.current) setExtracting(false);
    }
  };

  return (
    <>
      {confirmDialog}
      <Suspense
        fallback={
          <div className="p-8 text-center text-sm text-muted">
            Loading live timeline…
          </div>
        }
      >
        <LazyDvrTimeline
          cab={cab}
          chunks={chunks}
          hlsGenerations={hlsGenerations}
          hlsPlaylistUrl={hlsPlaylistURL}
          annotations={annotations}
          songs={songs}
          timezone={timezone}
          loading={loadingTimeline}
          extracting={extracting}
          onExtract={handleExtractClip}
          loadWaveforms={loadWaveforms}
        />
      </Suspense>
    </>
  );
}
