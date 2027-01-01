import type Hls from "hls.js";
import {
  type CSSProperties,
  type KeyboardEvent as ReactKeyboardEvent,
  type MouseEvent as ReactMouseEvent,
  type PointerEvent as ReactPointerEvent,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { type SongOutcome, clipResult, songOutcome } from "../lib/filters";
import { formatClockTime, formatResultShort, formatScoreShort, formatSpanDuration, gradeForScore, scrollBehavior, songClipTitle } from "../lib/hub";
import type {
  CabView,
  ClipResult,
  ClipSong,
  DVRAnnotationItem,
  DVRChunkItem,
  DVRSongItem,
  HLSGenerationItem,
  WaveformItem,
} from "../types";
import {
  type ParsedHLSGen,
  type WaveformChunk,
  buildDvrSessionList,
  clamp,
  computeAutoZoom,
  decodeWaveformBase64,
  findActiveTimelineContext,
  findChunkMatch,
  getHlsFragments,
  getHlsLiveEdgeWallMs,
  indexWaveforms,
  needsWaveforms,
  parseChunks,
  parseHLSGenerations,
  pickTickIntervalMs,
  spriteStyle,
  spriteStyleFromParsed,
  summarizeDvrPlayers,
  videoTimeToWallClock,
  wallClockToVideoTime,
} from "./dvrTimelineMath";
import { DvrFineTune } from "./DvrFineTune";
import { DvrPickList } from "./DvrPickList";
import { DvrSaveBar } from "./DvrSaveBar";
import { TimelineHoverCard } from "./TimelineHoverCard";
import {
  formatShortPlayerLabel,
  getPlayerColor,
  playerBadge,
  playerColorKey,
  segmentLabelPadding,
} from "./timelinePlayerStyle";
import { useSegmentAnchor } from "./useSegmentAnchor";
import { ScoreText } from "./ScoreText";

export { spriteStyle };

export interface DvrTimelineProps {
  cab: CabView;
  chunks: DVRChunkItem[];
  hlsGenerations?: HLSGenerationItem[];
  hlsPlaylistUrl?: string;
  annotations?: DVRAnnotationItem[];
  songs?: DVRSongItem[];
  timezone: string;
  loading: boolean;
  extracting: boolean;
  onExtract: (payload: {
    startTime: string;
    endTime: string;
    title: string;
    result?: ClipResult;
    song?: ClipSong;
  }) => Promise<boolean>;
  /** Gets the sound waves of the finished chunks. */
  loadWaveforms: () => Promise<WaveformItem[]>;
}

const MIN_CLIP_MS = 5_000;
/** How far past a song its clip can go and still count as a clip of that song. */
const SONG_CLIP_SLACK_MS = 15_000;
const MAX_CLIP_MS = 4 * 60 * 60_000;
const NUDGE_MS = 5_000;
const DEFAULT_SELECTION_MS = 5 * 60_000;
/** What the timeline shows at first. Narrow screens show less, so that songs are wide enough to tap. */
const FIRST_VIEW_MS = 15 * 60_000;
const FIRST_VIEW_NARROW_MS = 8 * 60_000;
const YOUTUBE_UNVERIFIED_LIMIT_SEC = 895; // 14:55
const FILMSTRIP_TILE_W = 78;
const WAVEFORM_HEIGHT_PX = 48;
const HLS_NETWORK_BACKOFF_MS = [2_000, 4_000, 8_000, 15_000, 15_000, 15_000];
const HLS_MAX_NETWORK_RETRIES = HLS_NETWORK_BACKOFF_MS.length;
const HLS_MAX_MEDIA_RECOVERIES = 3;
const HLS_HEALTHY_RESET_MS = 5_000;
const HLS_LIVE_EDGE_THRESHOLD_MS = 12_000;

const PRESETS: { label: string; ms: number }[] = [
  { label: "2m", ms: 2 * 60_000 },
  { label: "5m", ms: 5 * 60_000 },
  { label: "15m", ms: 15 * 60_000 },
  { label: "30m", ms: 30 * 60_000 },
];

const ZOOM_WINDOWS: { label: string; ms: number }[] = [
  { label: "15m", ms: 15 * 60_000 },
  { label: "30m", ms: 30 * 60_000 },
  { label: "1h", ms: 60 * 60_000 },
  { label: "2h", ms: 2 * 60 * 60_000 },
  { label: "4h", ms: 4 * 60 * 60_000 },
];

export function DvrTimeline({
  cab,
  chunks,
  hlsGenerations = [],
  hlsPlaylistUrl = "",
  annotations = [],
  songs = [],
  timezone,
  loading,
  extracting,
  onExtract,
  loadWaveforms,
}: DvrTimelineProps) {
  const parsedChunks = useMemo(() => parseChunks(chunks), [chunks]);
  const hlsTimeline = useMemo(() => parseHLSGenerations(hlsGenerations), [hlsGenerations]);
  const hasTimelineData = parsedChunks.length > 0 || hlsTimeline.gens.length > 0;

  const minStartMs = useMemo(() => {
    const cands: number[] = [];
    if (parsedChunks.length > 0) cands.push(parsedChunks[0].startMs);
    if (hlsTimeline.minStartMs > 0) cands.push(hlsTimeline.minStartMs);
    return cands.length > 0 ? Math.min(...cands) : 0;
  }, [hlsTimeline.minStartMs, parsedChunks]);

  const maxEndMs = useMemo(() => {
    let max = 0;
    for (const item of parsedChunks) {
      if (item.endMs > max) max = item.endMs;
    }
    if (hlsTimeline.maxEndMs > max) max = hlsTimeline.maxEndMs;
    return max;
  }, [hlsTimeline.maxEndMs, parsedChunks]);

  const spanMs = Math.max(0, maxEndMs - minStartMs);
  const minSelectionMs = Math.min(MIN_CLIP_MS, Math.max(1000, spanMs));

  const sideLanes = useMemo(() => {
    type SidePlayerPill = {
      key: string;
      startMs: number;
      endMs: number;
      leftPct: number;
      widthPct: number;
      isMe: boolean;
      anyMapped: boolean;
      basicMode: boolean;
      label: string;
      shortLabel: string;
      colorKey: string;
    };
    type SideSongPill = {
      key: string;
      startMs: number;
      endMs: number;
      /** When to show the song's results, or its start if there are none. */
      seekMs: number;
      leftPct: number;
      widthPct: number;
      isMe: boolean;
      title: string;
      chart: string;
      playerLabel: string;
      playerColorKey: string;
      plate: string;
      songOutcome: SongOutcome;
      pillLabel: string;
      /** Such as "946k AA+ RG", or "Failed". */
      result: string;
      clipTitle: string;
      clipSong: ClipSong;
      tooltip: string;
    };
    type SideLane = {
      side: 1 | 2;
      label: "P1" | "P2";
      players: SidePlayerPill[];
      songs: SideSongPill[];
    };

    const lanes: SideLane[] = [
      { side: 1, label: "P1", players: [], songs: [] },
      { side: 2, label: "P2", players: [], songs: [] },
    ];
    if (spanMs <= 0) {
      return lanes;
    }

    const pushPlayer = (
      laneIdx: 0 | 1,
      key: string,
      rawStart: number,
      rawEnd: number,
      p: DVRAnnotationItem["players"][number],
      basicMode = false,
    ) => {
      if (!Number.isFinite(rawStart) || !Number.isFinite(rawEnd)) return;
      if (rawEnd < minStartMs || rawStart > maxEndMs) return;
      const start = clamp(rawStart, minStartMs, maxEndMs);
      const end = clamp(Math.max(rawStart, rawEnd), minStartMs, maxEndMs);
      const leftPct = ((start - minStartMs) / spanMs) * 100;
      const widthPct = ((end - start) / spanMs) * 100;
      const isBasic = basicMode || p.label.trim().toLowerCase() === "basic mode";
      lanes[laneIdx].players.push({
        key,
        startMs: start,
        endMs: end,
        leftPct,
        widthPct,
        isMe: p.is_me,
        anyMapped: p.mapped,
        basicMode: isBasic,
        label: p.label,
        shortLabel: formatShortPlayerLabel(p.label) || p.label,
        colorKey: playerColorKey({ label: p.label, isMe: p.is_me, basicMode: isBasic }),
      });
    };

    // Without the position in the list, which changes as old footage goes away.
    const seen = new Map<string, number>();
    const uniqueKey = (base: string) => {
      const n = (seen.get(base) ?? 0) + 1;
      seen.set(base, n);
      return n === 1 ? base : `${base}-${n}`;
    };

    annotations.forEach((ann) => {
      const rawStart = Date.parse(ann.start_time);
      const rawEnd = Date.parse(ann.end_time);
      if (ann.basic_mode) {
        // Basic Mode always turns on both sides of the cab.
        const p = { label: "Basic Mode", raw_tag: "", mapped: false, is_me: false };
        pushPlayer(0, uniqueKey(`basic-p1-${ann.start_time}`), rawStart, rawEnd, p, true);
        pushPlayer(1, uniqueKey(`basic-p2-${ann.start_time}`), rawStart, rawEnd, p, true);
        return;
      }
      if (ann.side === 1 || ann.side === 2) {
        const laneIdx: 0 | 1 = ann.side === 1 ? 0 : 1;
        if (ann.players.length > 0) {
          const p = ann.players[0];
          const label = ann.players.map((x) => x.label).join(" · ");
          pushPlayer(laneIdx, uniqueKey(`p${ann.side}-${ann.start_time}`), rawStart, rawEnd, {
            ...p,
            label,
            is_me: ann.players.some((x) => x.is_me),
            mapped: ann.players.some((x) => x.mapped),
          });
        }
        return;
      }
      // Legacy annotations without explicit side: map players[0] -> P1, players[1] -> P2.
      if (ann.players[0]) {
        pushPlayer(0, uniqueKey(`legacy-p1-${ann.start_time}`), rawStart, rawEnd, ann.players[0]);
      }
      if (ann.players[1]) {
        pushPlayer(1, uniqueKey(`legacy-p2-${ann.start_time}`), rawStart, rawEnd, ann.players[1]);
      }
    });

    songs.forEach((song) => {
      const rawStart = Date.parse(song.start_time);
      const rawEnd = Date.parse(song.end_time);
      if (!Number.isFinite(rawStart) || !Number.isFinite(rawEnd)) return;
      if (rawEnd < minStartMs || rawStart > maxEndMs) return;
      const start = clamp(rawStart, minStartMs, maxEndMs);
      const end = clamp(Math.max(rawStart, rawEnd), minStartMs, maxEndMs);
      const leftPct = ((start - minStartMs) / spanMs) * 100;
      const widthPct = ((end - start) / spanMs) * 100;
      const resultMs = Date.parse(song.result_at ?? "");
      const seekMs = Number.isFinite(resultMs) ? clamp(resultMs, start, end) : start;
      const baseTitle = song.title?.trim() || "";
      const outcomeLabel =
        song.outcome === "failed" ? "Failed" : song.outcome === "ended_early" ? "Ended early" : "";
      const hasAnySide = song.players.some((p) => p.side === 1 || p.side === 2);

      ([1, 2] as const).forEach((s) => {
        const laneIdx: 0 | 1 = s === 1 ? 0 : 1;
        let p = song.players.find((x) => x.side === s);
        if (!p && !hasAnySide && s === 1 && song.players.length > 0) {
          p = song.players[0];
        }
        const emptyTitleOnly = !p && s === 1 && song.players.length === 0 && (Boolean(baseTitle) || Boolean(outcomeLabel));
        if (!p && !emptyTitleOnly) return;

        const scoreK = formatScoreShort(p?.score);
        const resultLabel = outcomeLabel || (p?.result === "failed" ? "Failed" : "");
        const clipTitle = songClipTitle(baseTitle, p);
        // The player's name is in the row above, so the label leaves it out.
        const pillLabel =
          songClipTitle(baseTitle, p && { ...p, raw_tag: undefined }) || resultLabel || "Song";
        const exactScore = p?.score && p.score > 0 ? p.score.toLocaleString() : "";
        const tipDetails = [p?.label, p?.chart, exactScore || scoreK, gradeForScore(p?.score)].filter(Boolean).join(" ");
        const plate = p?.plate ? `${p.plate} GAME` : "";
        const tooltip = [baseTitle || "Song", tipDetails, plate, resultLabel].filter(Boolean).join(" · ");

        const songPlayerLabel = p?.label?.trim() || "";
        lanes[laneIdx].songs.push({
          key: uniqueKey(`s${s}-song-${song.start_time}`),
          startMs: start,
          endMs: end,
          seekMs,
          leftPct,
          widthPct,
          isMe: Boolean(p?.is_me),
          title: baseTitle,
          chart: p?.chart?.trim() || "",
          playerLabel: songPlayerLabel,
          playerColorKey:
            songPlayerLabel || p?.is_me
              ? playerColorKey({ label: songPlayerLabel, isMe: Boolean(p?.is_me) })
              : "",
          plate: p?.plate?.trim() || "",
          songOutcome: songOutcome(song, p),
          pillLabel,
          result: formatResultShort(p?.score, p?.plate) || resultLabel,
          clipTitle,
          clipSong: {
            title: baseTitle,
            player: p?.raw_tag?.split("#")[0]?.trim(),
            chart: p?.chart,
            score: p?.score,
            plate: p?.plate,
          },
          tooltip,
        });
      });
    });

    for (const lane of lanes) {
      lane.players.sort((a, b) => a.startMs - b.startMs || a.endMs - b.endMs);
      lane.songs.sort((a, b) => a.startMs - b.startMs || a.endMs - b.endMs);
    }

    return lanes.filter((l) => l.players.length > 0 || l.songs.length > 0);
  }, [annotations, maxEndMs, minStartMs, songs, spanMs]);
  const [hoveredPill, setHoveredPill] = useState<{
    kind: "player" | "song";
    key: string;
  } | null>(null);
  const [hoveredPlayerKey, setHoveredPlayerKey] = useState<string | null>(null);
  const [selectedPlayerKey, setSelectedPlayerKey] = useState<string | null>(null);
  const [playerCursor, setPlayerCursor] = useState(0);
  /** Whether there is anything to save yet: a song, a set, or times chosen by hand. */
  const [picked, setPicked] = useState(false);
  /** The song or set that was picked, until its times are changed. */
  const [pickedKey, setPickedKey] = useState("");
  const [fineTuneOpen, setFineTuneOpen] = useState(false);
  const canPick = sideLanes.length > 0;
  /** The controls for the exact start and end. Without songs or sets, they are the only way to pick. */
  const fineTune = fineTuneOpen || !canPick;
  const hasSelection = picked || fineTune;

  useEffect(() => {
    setHoveredPill(null);
    setHoveredPlayerKey(null);
    setSelectedPlayerKey(null);
    setPlayerCursor(0);
    setPicked(false);
    setPickedKey("");
    setFineTuneOpen(false);
    setVideoMuted(true);
  }, [cab.id]);

  const [startMs, setStartMs] = useState(0);
  const [endMs, setEndMs] = useState(0);
  const [customTitle, setCustomTitle] = useState("");
  const lastAutoTitleRef = useRef<string>("");
  /** The song that was picked last, also after its times were changed. */
  const pickedSongKeyRef = useRef("");
  const [activeDrag, setActiveDrag] = useState<"start" | "end" | null>(null);
  const [hoverMs, setHoverMs] = useState<number | null>(null);
  const [pinnedPreview, setPinnedPreview] = useState<"start" | "end">("end");
  const [validationError, setValidationError] = useState("");
  const [zoom, setZoom] = useState(1);
  const [viewportWidth, setViewportWidth] = useState(720);
  const [editorWidthPx, setEditorWidthPx] = useState(752);
  const [scrollLeft, setScrollLeft] = useState(0);
  const [playheadMs, setPlayheadMs] = useState(0);
  const [videoPlaying, setVideoPlaying] = useState(false);
  const [videoMuted, setVideoMuted] = useState(true);
  const [hlsError, setHlsError] = useState("");
  const [hlsReloadNonce, setHlsReloadNonce] = useState(0);

  const maxZoom = useMemo(
    () =>
      spanMs > 0
        ? clamp(Math.ceil(spanMs / (5 * 60_000)), 1, Math.max(48, spanMs / ZOOM_WINDOWS[0].ms))
        : 1,
    [spanMs],
  );
  const clampedZoom = clamp(zoom, 1, maxZoom);
  /** Only the windows that show less than everything. */
  const zoomWindows = ZOOM_WINDOWS.filter((w) => w.ms < spanMs * 0.95);
  const innerTrackWidthPx = Math.max(viewportWidth, Math.round(viewportWidth * clampedZoom));
  const maxScrollLeft = Math.max(0, innerTrackWidthPx - viewportWidth);
  const effectiveScrollLeft = clamp(scrollLeft, 0, maxScrollLeft);

  const initializedCabRef = useRef<string>("");
  const prevMaxEndMsRef = useRef<number>(0);
  const pendingScrollTargetRef = useRef<{ midMs: number; align: "center" | "end" } | null>(null);
  const editorWrapRef = useRef<HTMLDivElement | null>(null);
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const trackRef = useRef<HTMLDivElement | null>(null);
  const maybeTapRef = useRef(false);
  const waveformCanvasRef = useRef<HTMLCanvasElement | null>(null);
  const videoRef = useRef<HTMLVideoElement | null>(null);
  const hlsRef = useRef<Hls | null>(null);
  const hlsStoppedRef = useRef(false);
  const hlsGensRef = useRef<ParsedHLSGen[]>([]);
  const pendingSeekWallMsRef = useRef<{ wallMs: number; autoPlay: boolean } | null>(null);
  const shouldResumeRef = useRef(false);
  const prevHlsCabIdRef = useRef<string>("");
  const manifestRetryCountRef = useRef(0);
  const mediaRecoverCountRef = useRef(0);
  const retryTimerRef = useRef<number | null>(null);
  const healthyTimerRef = useRef<number | null>(null);
  const hlsFatalErrorRef = useRef(false);
  const videoStalledRef = useRef(false);
  const prevCabStateRef = useRef<{ cabId: string; online: boolean; recordingActive: boolean }>({
    cabId: cab.id,
    online: cab.online,
    recordingActive: cab.recording_active,
  });

  const clearHlsTimers = useCallback(() => {
    if (retryTimerRef.current !== null) {
      window.clearTimeout(retryTimerRef.current);
      retryTimerRef.current = null;
    }
    if (healthyTimerRef.current !== null) {
      window.clearTimeout(healthyTimerRef.current);
      healthyTimerRef.current = null;
    }
  }, []);

  const clearHealthyTimer = useCallback(() => {
    if (healthyTimerRef.current !== null) {
      window.clearTimeout(healthyTimerRef.current);
      healthyTimerRef.current = null;
    }
  }, []);

  const pauseHlsLoading = useCallback(() => {
    if (hlsRef.current && !hlsStoppedRef.current) {
      hlsRef.current.stopLoad();
      hlsStoppedRef.current = true;
    }
  }, []);

  const resumeHlsLoading = useCallback((startPosition = -1) => {
    if (hlsRef.current && hlsStoppedRef.current) {
      hlsStoppedRef.current = false;
      hlsRef.current.startLoad(startPosition);
    }
  }, []);

  const scheduleHealthyReset = useCallback(() => {
    if (mediaRecoverCountRef.current === 0 || healthyTimerRef.current !== null) return;
    healthyTimerRef.current = window.setTimeout(() => {
      healthyTimerRef.current = null;
      mediaRecoverCountRef.current = 0;
    }, HLS_HEALTHY_RESET_MS);
  }, []);

  const handleRetryHls = useCallback(() => {
    clearHlsTimers();
    manifestRetryCountRef.current = 0;
    mediaRecoverCountRef.current = 0;
    hlsFatalErrorRef.current = false;
    videoStalledRef.current = false;
    setHlsError("");
    setHlsReloadNonce((n) => n + 1);
  }, [clearHlsTimers]);

  useEffect(() => {
    hlsGensRef.current = hlsTimeline.gens;
  }, [hlsTimeline.gens]);

  const applyVideoSeekSec = useCallback(
    (video: HTMLVideoElement, sec: number, autoPlay: boolean) => {
      const seekable = video.seekable;
      let clamped = sec;
      if (seekable && seekable.length > 0) {
        const minSeek = seekable.start(0);
        const maxSeek = seekable.end(seekable.length - 1);
        clamped = clamp(sec, minSeek, Math.max(minSeek, maxSeek - 0.1));
      } else {
        const maxMedia = Number.isFinite(video.duration) && video.duration > 0 ? video.duration : sec;
        clamped = clamp(sec, 0, Math.max(0, maxMedia - 0.1));
      }
      if (hlsRef.current && hlsStoppedRef.current && document.visibilityState === "visible") {
        resumeHlsLoading(clamped);
      }
      video.currentTime = clamped;
      if (autoPlay) {
        void video.play().catch(() => {
          // Ignore autoplay policy rejections.
        });
      }
    },
    [resumeHlsLoading],
  );

  const seekVideoToWallMs = useCallback(
    (wallMs: number, autoPlay = false) => {
      const video = videoRef.current;
      const sec = wallClockToVideoTime(wallMs, video, hlsRef.current, hlsGensRef.current);
      setPlayheadMs(wallMs);
      if (!video || sec === null || video.readyState < 1) {
        pendingSeekWallMsRef.current = { wallMs, autoPlay };
        return;
      }
      applyVideoSeekSec(video, sec, autoPlay);
    },
    [applyVideoSeekSec],
  );

  // Re-attach player when cab comes back online or resumes recording while errored/ended/stalled.
  useEffect(() => {
    const prev = prevCabStateRef.current;
    prevCabStateRef.current = {
      cabId: cab.id,
      online: cab.online,
      recordingActive: cab.recording_active,
    };

    if (prev.cabId !== cab.id || !hlsPlaylistUrl) return;
    const cameOnline = !prev.online && cab.online;
    const resumedRecording = !prev.recordingActive && cab.recording_active;
    if (!cameOnline && !resumedRecording) return;

    const video = videoRef.current;
    const needsRecover =
      hlsFatalErrorRef.current ||
      videoStalledRef.current ||
      Boolean(video?.ended) ||
      Boolean(video?.error) ||
      Boolean(video && video.readyState < 2 && video.played.length > 0);

    if (needsRecover) {
      handleRetryHls();
    }
  }, [cab.id, cab.online, cab.recording_active, handleRetryHls, hlsPlaylistUrl]);

  // Attach hls.js (or native HLS on iOS/Safari) whenever a cab's HLS playlist becomes available.
  useEffect(() => {
    const video = videoRef.current;
    clearHlsTimers();
    manifestRetryCountRef.current = 0;
    mediaRecoverCountRef.current = 0;
    hlsFatalErrorRef.current = false;
    videoStalledRef.current = false;

    if (prevHlsCabIdRef.current !== cab.id) {
      prevHlsCabIdRef.current = cab.id;
      pendingSeekWallMsRef.current = null;
      shouldResumeRef.current = false;
    }

    if (!video || !hlsPlaylistUrl) {
      if (hlsRef.current) {
        hlsRef.current.destroy();
        hlsRef.current = null;
      }
      setHlsError("");
      setVideoPlaying(false);
      return;
    }

    setHlsError("");
    let destroyed = false;

    const savePlaybackStateForReload = (el: HTMLVideoElement, activeHls: Hls | null) => {
      if (el.readyState < 1 || el.currentTime <= 0) return;
      const wasPlaying = !el.paused && !el.ended;
      if (!pendingSeekWallMsRef.current) {
        const wallMs = videoTimeToWallClock(el, activeHls, hlsGensRef.current);
        const liveEdgeMs = getHlsLiveEdgeWallMs(activeHls, hlsGensRef.current);
        if (
          wallMs !== null &&
          liveEdgeMs !== null &&
          liveEdgeMs - wallMs > HLS_LIVE_EDGE_THRESHOLD_MS
        ) {
          pendingSeekWallMsRef.current = { wallMs, autoPlay: wasPlaying };
        }
      }
      shouldResumeRef.current = wasPlaying;
    };

    const flushPendingSeek = (allowGenFallback: boolean) => {
      const pending = pendingSeekWallMsRef.current;
      const currentVideo = videoRef.current;
      if (!pending || !currentVideo) return;
      const activeHls = hlsRef.current;
      if (!allowGenFallback && activeHls && !getHlsFragments(activeHls)) {
        return;
      }
      const sec = wallClockToVideoTime(pending.wallMs, currentVideo, activeHls, hlsGensRef.current);
      if (sec === null) return;
      const autoPlay = pending.autoPlay || shouldResumeRef.current;
      pendingSeekWallMsRef.current = null;
      shouldResumeRef.current = false;
      applyVideoSeekSec(currentVideo, sec, autoPlay);
    };

    const maybeResumePlayback = () => {
      if (pendingSeekWallMsRef.current || !shouldResumeRef.current) return;
      const currentVideo = videoRef.current;
      if (!currentVideo) return;
      shouldResumeRef.current = false;
      void currentVideo.play().catch(() => {
        // Ignore autoplay policy rejections.
      });
    };

    let cleanupInner: (() => void) | undefined;

    const attachNativeHLS = () => {
      if (destroyed) return;
      if (video.canPlayType("application/vnd.apple.mpegurl")) {
        video.src = hlsPlaylistUrl;
        const onLoaded = () => {
          if (destroyed) return;
          flushPendingSeek(true);
          maybeResumePlayback();
        };
        const onNativeError = () => {
          if (destroyed) return;
          clearHealthyTimer();
          hlsFatalErrorRef.current = true;
          setHlsError("Unable to play live preview stream.");
        };
        video.addEventListener("loadedmetadata", onLoaded);
        video.addEventListener("error", onNativeError);
        cleanupInner = () => {
          savePlaybackStateForReload(video, null);
          clearHlsTimers();
          video.removeEventListener("loadedmetadata", onLoaded);
          video.removeEventListener("error", onNativeError);
          video.pause();
          video.removeAttribute("src");
          video.load();
        };
        return;
      }
      setHlsError("This browser does not support HLS video playback.");
    };

    void import("hls.js/light")
      .then(({ default: HlsCtor }) => {
        if (destroyed) return;
        if (!HlsCtor.isSupported()) {
          attachNativeHLS();
          return;
        }
        const hls = new HlsCtor({
          enableWorker: true,
          lowLatencyMode: false,
          backBufferLength: 60,
          maxBufferLength: 30,
          liveSyncDurationCount: 2,
          xhrSetup: (xhr) => {
            xhr.withCredentials = true;
          },
        });
        hlsRef.current = hls;
        hlsStoppedRef.current = false;
        hls.loadSource(hlsPlaylistUrl);
        hls.attachMedia(video);
        hls.on(HlsCtor.Events.MANIFEST_PARSED, () => {
          if (destroyed) return;
          setHlsError("");
          hlsFatalErrorRef.current = false;
          manifestRetryCountRef.current = 0;
          flushPendingSeek(false);
          maybeResumePlayback();
        });
        hls.on(HlsCtor.Events.LEVEL_LOADED, () => {
          if (destroyed) return;
          flushPendingSeek(true);
          maybeResumePlayback();
        });
        hls.on(HlsCtor.Events.FRAG_BUFFERED, () => {
          if (destroyed) return;
          setHlsError("");
          hlsFatalErrorRef.current = false;
          videoStalledRef.current = false;
          manifestRetryCountRef.current = 0;
          scheduleHealthyReset();
          flushPendingSeek(true);
          maybeResumePlayback();
          if (
            !pendingSeekWallMsRef.current &&
            (document.visibilityState === "hidden" || (video.paused && !shouldResumeRef.current))
          ) {
            pauseHlsLoading();
          }
        });
        hls.on(HlsCtor.Events.ERROR, (_event, data) => {
          if (destroyed || !data.fatal) return;
          clearHealthyTimer();
          hlsFatalErrorRef.current = true;
          const status = data.response?.code;
          const isTransientStatus = status === 503 || status === 502 || status === 504;
          const isManifestFailure =
            data.details === HlsCtor.ErrorDetails.MANIFEST_LOAD_ERROR ||
            data.details === HlsCtor.ErrorDetails.MANIFEST_LOAD_TIMEOUT ||
            data.details === HlsCtor.ErrorDetails.MANIFEST_PARSING_ERROR ||
            data.details === HlsCtor.ErrorDetails.LEVEL_LOAD_ERROR ||
            data.details === HlsCtor.ErrorDetails.LEVEL_LOAD_TIMEOUT;

          if (data.type === HlsCtor.ErrorTypes.NETWORK_ERROR || isTransientStatus) {
            if (retryTimerRef.current !== null) return;
            const attempt = manifestRetryCountRef.current;
            if (attempt >= HLS_MAX_NETWORK_RETRIES) {
              setHlsError(
                status === 503
                  ? "Cab stream offline. It did not reconnect."
                  : "Live preview connection lost.",
              );
              return;
            }
            manifestRetryCountRef.current = attempt + 1;
            const delayMs = HLS_NETWORK_BACKOFF_MS[attempt];
            const delaySec = Math.round(delayMs / 1000);
            setHlsError(
              status === 503
                ? `Cab stream offline. Retrying in ${delaySec}s (${attempt + 1}/${HLS_MAX_NETWORK_RETRIES})…`
                : `Live preview interrupted. Retrying in ${delaySec}s (${attempt + 1}/${HLS_MAX_NETWORK_RETRIES})…`,
            );
            retryTimerRef.current = window.setTimeout(() => {
              retryTimerRef.current = null;
              if (destroyed || hlsRef.current !== hls) return;
              hlsStoppedRef.current = false;
              if (isManifestFailure) {
                hls.loadSource(hlsPlaylistUrl);
                hls.startLoad();
              } else {
                hls.startLoad();
              }
            }, delayMs);
          } else if (data.type === HlsCtor.ErrorTypes.MEDIA_ERROR) {
            const attempt = mediaRecoverCountRef.current;
            if (attempt >= HLS_MAX_MEDIA_RECOVERIES) {
              setHlsError("Live preview playback failed after multiple recovery attempts.");
              return;
            }
            mediaRecoverCountRef.current = attempt + 1;
            setHlsError(`Recovering live preview playback (${attempt + 1}/${HLS_MAX_MEDIA_RECOVERIES})…`);
            hls.recoverMediaError();
          } else {
            setHlsError("Unable to play live preview stream.");
          }
        });
        cleanupInner = () => {
          savePlaybackStateForReload(video, hls);
          clearHlsTimers();
          hls.destroy();
          if (hlsRef.current === hls) hlsRef.current = null;
          video.pause();
          video.removeAttribute("src");
          video.load();
        };
      })
      .catch(() => {
        attachNativeHLS();
      });

    return () => {
      destroyed = true;
      if (cleanupInner) {
        cleanupInner();
      } else {
        clearHlsTimers();
      }
    };
  }, [
    applyVideoSeekSec,
    cab.id,
    clearHealthyTimer,
    clearHlsTimers,
    hlsPlaylistUrl,
    hlsReloadNonce,
    pauseHlsLoading,
    scheduleHealthyReset,
  ]);

  useEffect(() => {
    const onVisibilityChange = () => {
      if (document.visibilityState === "hidden") {
        pauseHlsLoading();
      } else if (videoRef.current && !videoRef.current.paused && !videoRef.current.ended) {
        resumeHlsLoading();
      }
    };
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => document.removeEventListener("visibilitychange", onVisibilityChange);
  }, [pauseHlsLoading, resumeHlsLoading]);

  // Observe scroll viewport width for crisp waveform canvas sizing, ruler ticks, and filmstrip tile density.
  useEffect(() => {
    const el = scrollRef.current;
    const wrapEl = editorWrapRef.current;
    if (!el && !wrapEl) return;
    const measure = () => {
      if (el && el.clientWidth > 0) setViewportWidth(el.clientWidth);
      if (wrapEl && wrapEl.clientWidth > 0) setEditorWidthPx(wrapEl.clientWidth);
    };
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(measure);
    if (el) ro.observe(el);
    if (wrapEl) ro.observe(wrapEl);
    return () => ro.disconnect();
  }, [hasTimelineData]);

  useEffect(() => {
    if (!hoveredPill) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setHoveredPill(null);
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [hoveredPill]);

  const applyPendingScroll = (behavior: ScrollBehavior) => {
    const target = pendingScrollTargetRef.current;
    const el = scrollRef.current;
    if (!target || !el || spanMs <= 0) return false;
    if (clampedZoom <= 1) {
      el.scrollLeft = 0;
      setScrollLeft(0);
      pendingScrollTargetRef.current = null;
      return true;
    }
    const totalW = el.scrollWidth;
    const viewW = el.clientWidth;
    if (totalW <= viewW || viewW <= 0) return false;
    const ratio = clamp((target.midMs - minStartMs) / spanMs, 0, 1);
    const targetX = ratio * totalW;
    const nextLeft = clamp(
      target.align === "end" ? targetX - viewW + 24 : targetX - viewW / 2,
      0,
      totalW - viewW,
    );
    if (behavior === "smooth") {
      el.scrollTo({ left: nextLeft, behavior: scrollBehavior() });
    } else {
      el.scrollLeft = nextLeft;
    }
    setScrollLeft(Math.round(nextLeft));
    pendingScrollTargetRef.current = null;
    return true;
  };

  useEffect(() => {
    if (!pendingScrollTargetRef.current) return;
    const raf = window.requestAnimationFrame(() => {
      applyPendingScroll("auto");
    });
    return () => window.cancelAnimationFrame(raf);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [clampedZoom, innerTrackWidthPx, minStartMs, parsedChunks.length, spanMs, viewportWidth]);

  const scrollToTimestamp = (targetMs: number, align: "center" | "end" = "center") => {
    const el = scrollRef.current;
    if (!el || spanMs <= 0 || clampedZoom <= 1) return;
    const totalW = el.scrollWidth;
    const viewW = el.clientWidth;
    if (totalW <= viewW) return;
    const ratio = clamp((targetMs - minStartMs) / spanMs, 0, 1);
    const targetX = ratio * totalW;
    const nextLeft = clamp(align === "end" ? targetX - viewW + 24 : targetX - viewW / 2, 0, totalW - viewW);
    el.scrollTo({ left: nextLeft, behavior: scrollBehavior() });
    setScrollLeft(Math.round(nextLeft));
  };

  const zoomAndScroll = (nextZoom: number, midMs: number, align: "center" | "end") => {
    pendingScrollTargetRef.current = { midMs, align };
    if (nextZoom === clampedZoom) {
      window.requestAnimationFrame(() => {
        applyPendingScroll("smooth");
      });
      return;
    }
    setZoom(nextZoom);
  };

  const zoomToSelection = (selStart: number, selEnd: number) => {
    zoomAndScroll(computeAutoZoom(spanMs, selEnd - selStart, maxZoom), (selStart + selEnd) / 2, "center");
  };

  const showLast = (durationMs: number) => {
    zoomAndScroll(clamp(spanMs / durationMs, 1, maxZoom), maxEndMs, "end");
  };

  // Show the latest footage when opening a cab or when first footage arrives, keep the end handle
  // pinned to the live edge if already parked there, and clamp existing manual selection safely on
  // other refreshes.
  useEffect(() => {
    if (!hasTimelineData) {
      initializedCabRef.current = "";
      prevMaxEndMsRef.current = 0;
      pendingScrollTargetRef.current = null;
      setStartMs(0);
      setEndMs(0);
      setPlayheadMs(0);
      setZoom(1);
      setScrollLeft(0);
      return;
    }

    if (initializedCabRef.current !== cab.id) {
      initializedCabRef.current = cab.id;
      prevMaxEndMsRef.current = maxEndMs;
      const nextEnd = maxEndMs;
      const nextStart = Math.max(minStartMs, nextEnd - DEFAULT_SELECTION_MS);
      setStartMs(nextStart);
      setEndMs(nextEnd);
      setPlayheadMs(nextEnd);
      const narrow = (scrollRef.current?.clientWidth ?? viewportWidth) < 480;
      const initZoom = clamp(spanMs / (narrow ? FIRST_VIEW_NARROW_MS : FIRST_VIEW_MS), 1, maxZoom);
      pendingScrollTargetRef.current = { midMs: nextEnd, align: "end" };
      setZoom(initZoom);
      if (initZoom <= 1) {
        setScrollLeft(0);
      }
      setPinnedPreview("end");
      setCustomTitle("");
      lastAutoTitleRef.current = "";
      setValidationError("");
      return;
    }

    const prevMaxEnd = prevMaxEndMsRef.current;
    prevMaxEndMsRef.current = maxEndMs;

    const maxValidStart = Math.max(minStartMs, maxEndMs - minSelectionMs);
    const minValidEnd = Math.min(maxEndMs, minStartMs + minSelectionMs);
    setStartMs((prev) =>
      prev === 0 ? Math.max(minStartMs, maxEndMs - DEFAULT_SELECTION_MS) : clamp(prev, minStartMs, maxValidStart),
    );
    setEndMs((prev) => {
      if (prev === 0) {
        return maxEndMs;
      }
      if (prevMaxEnd > 0 && maxEndMs > prevMaxEnd && prev >= prevMaxEnd - 2000) {
        return maxEndMs;
      }
      return clamp(prev, minValidEnd, maxEndMs);
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cab.id, hasTimelineData, maxEndMs, minSelectionMs, minStartMs]);

  // A picked song or set keeps its own times, also when it ends at the live edge or is still going on.
  useEffect(() => {
    if (!pickedKey) return;
    for (const lane of sideLanes) {
      const item =
        lane.songs.find((s) => s.key === pickedKey) ?? lane.players.find((p) => p.key === pickedKey);
      if (!item) continue;
      setStartMs(item.startMs);
      setEndMs(Math.min(maxEndMs, Math.max(item.endMs, item.startMs + minSelectionMs)));
      return;
    }
  }, [maxEndMs, minSelectionMs, pickedKey, sideLanes]);

  const effectiveStartMs = hasTimelineData ? clamp(startMs, minStartMs, maxEndMs) : 0;
  const effectiveEndMs = hasTimelineData ? clamp(endMs, effectiveStartMs, maxEndMs) : 0;
  const effectivePlayheadMs = hasTimelineData
    ? clamp(playheadMs || effectiveEndMs, minStartMs, maxEndMs)
    : 0;
  const selectedSec = Math.max(0, (effectiveEndMs - effectiveStartMs) / 1000);
  const exceedsUnverifiedLimit = selectedSec > YOUTUBE_UNVERIFIED_LIMIT_SEC;

  const [waveforms, setWaveforms] = useState<ReadonlyMap<string, string>>(new Map());
  const loadingWaveformsRef = useRef(false);
  // A finished chunk's sound never changes, so it is loaded once. If that fails, the next timeline
  // update tries again.
  useEffect(() => {
    if (!fineTune || loadingWaveformsRef.current || !needsWaveforms(chunks, waveforms)) return;
    loadingWaveformsRef.current = true;
    loadWaveforms()
      .then((items) => setWaveforms(indexWaveforms(chunks, items)))
      .catch(() => {})
      .finally(() => {
        loadingWaveformsRef.current = false;
      });
  }, [chunks, fineTune, loadWaveforms, waveforms]);

  // Decode base64 waveform peaks per chunk once per manifest update.
  const waveformData = useMemo(() => {
    const list: WaveformChunk[] = [];
    let maxPeak = 0;
    for (const item of parsedChunks) {
      const peaks = decodeWaveformBase64(item.chunk.waveform_peaks || waveforms.get(item.chunk.id));
      if (!peaks || peaks.length === 0) continue;
      for (let i = 0; i < peaks.length; i += 1) {
        if (peaks[i] > maxPeak) maxPeak = peaks[i];
      }
      list.push({
        startMs: item.startMs,
        endMs: item.endMs,
        intervalMs:
          item.chunk.waveform_interval_ms && item.chunk.waveform_interval_ms > 0
            ? item.chunk.waveform_interval_ms
            : 500,
        peaks,
      });
    }
    return {
      chunks: list,
      hasAny: list.length > 0,
      normCeiling: Math.max(maxPeak, 64),
    };
  }, [parsedChunks, waveforms]);

  // Draw mirrored YouTube-style audio waveform onto a viewport-sized canvas (zero stretching at any zoom).
  useEffect(() => {
    const canvas = waveformCanvasRef.current;
    if (!canvas || parsedChunks.length === 0 || spanMs <= 0) return;

    const cssWidth = Math.max(1, viewportWidth);
    const cssHeight = WAVEFORM_HEIGHT_PX;
    const dpr = Math.min(typeof window !== "undefined" ? window.devicePixelRatio || 1 : 1, 2);

    const targetW = Math.round(cssWidth * dpr);
    const targetH = Math.round(cssHeight * dpr);
    if (canvas.width !== targetW || canvas.height !== targetH) {
      canvas.width = targetW;
      canvas.height = targetH;
    }

    const ctx = canvas.getContext("2d");
    if (!ctx) return;

    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, cssWidth, cssHeight);

    const visStartMs = minStartMs + (effectiveScrollLeft / innerTrackWidthPx) * spanMs;
    const visEndMs = minStartMs + ((effectiveScrollLeft + cssWidth) / innerTrackWidthPx) * spanMs;
    const visSpanMs = Math.max(1, visEndMs - visStartMs);

    const midY = cssHeight / 2;
    const maxAmp = midY - 3;

    // Subtle baseline across covered chunk segments intersecting the visible window.
    ctx.fillStyle = "rgba(134, 143, 158, 0.22)";
    for (const item of parsedChunks) {
      if (item.endMs < visStartMs || item.startMs > visEndMs) continue;
      const x0 = ((item.startMs - visStartMs) / visSpanMs) * cssWidth;
      const x1 = ((item.endMs - visStartMs) / visSpanMs) * cssWidth;
      ctx.fillRect(x0, midY - 0.5, Math.max(1, x1 - x0), 1);
    }

    if (!waveformData.hasAny) return;

    const stride = 2;
    const barW = 1;
    let chunkCursor = 0;

    for (let x = 0; x < cssWidth; x += stride) {
      const t0 = visStartMs + (x / cssWidth) * visSpanMs;
      const t1 = visStartMs + ((x + stride) / cssWidth) * visSpanMs;

      while (chunkCursor < waveformData.chunks.length && waveformData.chunks[chunkCursor].endMs < t0) {
        chunkCursor += 1;
      }

      let peak = -1;
      for (let cIdx = chunkCursor; cIdx < waveformData.chunks.length; cIdx += 1) {
        const wc = waveformData.chunks[cIdx];
        if (wc.startMs > t1) break;
        const i0 = Math.max(0, Math.floor((t0 - wc.startMs) / wc.intervalMs));
        const i1 = Math.min(wc.peaks.length - 1, Math.floor((t1 - wc.startMs) / wc.intervalMs));
        for (let i = i0; i <= i1; i += 1) {
          if (wc.peaks[i] > peak) peak = wc.peaks[i];
        }
      }

      if (peak < 0) continue;

      const tMid = (t0 + t1) / 2;
      const inSelection = tMid >= effectiveStartMs && tMid <= effectiveEndMs;
      ctx.fillStyle = inSelection ? "#edf0f5" : "rgba(134, 143, 158, 0.45)";

      const amp = Math.max(1, (peak / waveformData.normCeiling) * maxAmp);
      ctx.fillRect(x, midY - amp, barW, amp * 2);
    }
  }, [
    effectiveEndMs,
    effectiveScrollLeft,
    effectiveStartMs,
    innerTrackWidthPx,
    minStartMs,
    parsedChunks,
    spanMs,
    viewportWidth,
    waveformData,
    fineTune,
  ]);

  // Virtualize fixed ~78px 16:9 filmstrip tiles across the visible viewport so zooming reveals
  // more distinct 5-second frames instead of stretching existing tiles.
  const filmstripTiles = useMemo(() => {
    if (parsedChunks.length === 0 || spanMs <= 0) return [];
    const totalTiles = Math.max(1, Math.ceil(innerTrackWidthPx / FILMSTRIP_TILE_W));
    const tileW = innerTrackWidthPx / totalTiles;
    const firstIdx = Math.max(0, Math.floor(effectiveScrollLeft / tileW) - 2);
    const lastIdx = Math.min(
      totalTiles - 1,
      Math.ceil((effectiveScrollLeft + viewportWidth) / tileW) + 2,
    );
    const tiles: { idx: number; leftPx: number; widthPx: number; style: CSSProperties | undefined }[] = [];
    for (let i = firstIdx; i <= lastIdx; i += 1) {
      const ts = minStartMs + ((i + 0.5) / totalTiles) * spanMs;
      tiles.push({
        idx: i,
        leftPx: i * tileW,
        widthPx: tileW,
        style: spriteStyleFromParsed(ts, parsedChunks) || undefined,
      });
    }
    return tiles;
  }, [effectiveScrollLeft, innerTrackWidthPx, minStartMs, parsedChunks, spanMs, viewportWidth]);

  // Adaptive ruler ticks along the top edge of the inner zoomed track, virtualized to the viewport.
  const rulerTicks = useMemo(() => {
    if (!hasTimelineData || spanMs <= 0) return [];
    const interval = pickTickIntervalMs(spanMs, innerTrackWidthPx);
    const first = Math.ceil(minStartMs / interval) * interval;
    const minPx = effectiveScrollLeft - 120;
    const maxPx = effectiveScrollLeft + viewportWidth + 120;
    const ticks: { ts: number; pct: number }[] = [];
    for (let ts = first; ts <= maxEndMs; ts += interval) {
      const pct = ((ts - minStartMs) / spanMs) * 100;
      const px = (pct / 100) * innerTrackWidthPx;
      if (px >= minPx && px <= maxPx && pct >= 0 && pct <= 100) {
        ticks.push({ ts, pct });
      }
    }
    return ticks;
  }, [effectiveScrollLeft, hasTimelineData, innerTrackWidthPx, maxEndMs, minStartMs, spanMs, viewportWidth]);

  const setZoomAnchored = (nextZoomRaw: number, anchorTsOverride?: number) => {
    const nextZoom = clamp(nextZoomRaw, 1, maxZoom);
    if (nextZoom === clampedZoom) return;
    const el = scrollRef.current;
    const anchorMs =
      anchorTsOverride !== undefined
        ? anchorTsOverride
        : pinnedPreview === "start"
          ? effectiveStartMs
          : effectiveEndMs;
    const prevRatio = spanMs > 0 ? clamp((anchorMs - minStartMs) / spanMs, 0, 1) : 0;
    const prevViewportOffset =
      el && el.scrollWidth > 0 ? prevRatio * el.scrollWidth - el.scrollLeft : (el?.clientWidth ?? viewportWidth) / 2;

    setZoom(nextZoom);
    window.requestAnimationFrame(() => {
      const node = scrollRef.current;
      if (!node) return;
      if (nextZoom <= 1) {
        node.scrollLeft = 0;
        setScrollLeft(0);
        return;
      }
      const nextScrollW = node.scrollWidth;
      const nextLeft = clamp(prevRatio * nextScrollW - prevViewportOffset, 0, Math.max(0, nextScrollW - node.clientWidth));
      node.scrollLeft = nextLeft;
      setScrollLeft(Math.round(nextLeft));
    });
  };

  const previewMode: "start" | "end" | "preview" =
    activeDrag === "start"
      ? "start"
      : activeDrag === "end"
        ? "end"
        : hoverMs !== null
          ? "preview"
          : pinnedPreview;

  const previewTsMs =
    previewMode === "start"
      ? effectiveStartMs
      : previewMode === "end"
        ? effectiveEndMs
        : (hoverMs ?? effectivePlayheadMs);

  const previewLabel =
    previewMode === "start" ? "Start" : previewMode === "end" ? "End" : "Preview";

  const previewMatch = useMemo(
    () => findChunkMatch(previewTsMs, parsedChunks),
    [parsedChunks, previewTsMs],
  );
  const previewSprite = useMemo(
    () => spriteStyleFromParsed(previewTsMs, parsedChunks),
    [parsedChunks, previewTsMs],
  );
  const showScrubOverlay = activeDrag !== null || (!videoPlaying && hoverMs !== null);

  const startSprite = useMemo(
    () => spriteStyleFromParsed(effectiveStartMs, parsedChunks),
    [parsedChunks, effectiveStartMs],
  );
  const endSprite = useMemo(
    () => spriteStyleFromParsed(effectiveEndMs, parsedChunks),
    [parsedChunks, effectiveEndMs],
  );

  const timeFromClientX = (clientX: number): number => {
    const el = trackRef.current;
    if (!el || spanMs <= 0) return minStartMs;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0) return minStartMs;
    const ratio = clamp((clientX - rect.left) / rect.width, 0, 1);
    return Math.round(minStartMs + ratio * spanMs);
  };

  /** Also keeps the fine controls open if songs show up while they are the only way to pick. */
  const markTimesChosen = () => {
    setPicked(true);
    setPickedKey("");
    setFineTuneOpen(true);
  };

  const applyStart = (next: number, seekVideo = false) => {
    const clamped = clamp(next, minStartMs, Math.max(minStartMs, effectiveEndMs - minSelectionMs));
    setStartMs(clamped);
    markTimesChosen();
    setPinnedPreview("start");
    setValidationError("");
    if (seekVideo) seekVideoToWallMs(clamped);
  };

  const applyEnd = (next: number, seekVideo = false) => {
    const clamped = clamp(next, Math.min(maxEndMs, effectiveStartMs + minSelectionMs), maxEndMs);
    setEndMs(clamped);
    markTimesChosen();
    setPinnedPreview("end");
    setValidationError("");
    if (seekVideo) seekVideoToWallMs(clamped);
  };

  const handleTrackPointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!hasTimelineData || spanMs <= 0) return;
    if (e.button !== 0 && e.pointerType === "mouse") return;
    const target = e.target as HTMLElement | null;
    const handleAttr = target?.closest("[data-handle]")?.getAttribute("data-handle");

    // When zoomed in on touch, a finger can pan, so only a finished tap seeks (see handleTrackClick).
    maybeTapRef.current =
      e.pointerType === "touch" && clampedZoom > 1 && handleAttr !== "start" && handleAttr !== "end";
    if (maybeTapRef.current) return;

    const ts = timeFromClientX(e.clientX);
    if (handleAttr === "start" || handleAttr === "end") {
      setActiveDrag(handleAttr);
      setHoverMs(null);
      e.currentTarget.setPointerCapture(e.pointerId);
      return;
    }

    // Clicking the track itself seeks the live video player when HLS is available; otherwise snaps nearest handle.
    if (hlsPlaylistUrl) {
      seekVideoToWallMs(ts);
      setHoverMs(null);
      return;
    }

    if (!fineTune) return;

    const distStart = Math.abs(ts - effectiveStartMs);
    const distEnd = Math.abs(ts - effectiveEndMs);
    const chosen = distStart <= distEnd ? "start" : "end";
    if (chosen === "start") applyStart(ts);
    else applyEnd(ts);
    setActiveDrag(chosen);
    setHoverMs(null);
    e.currentTarget.setPointerCapture(e.pointerId);
  };

  const handleTrackClick = (e: ReactMouseEvent<HTMLDivElement>) => {
    if (!maybeTapRef.current || !hlsPlaylistUrl) return;
    maybeTapRef.current = false;
    seekVideoToWallMs(timeFromClientX(e.clientX));
  };

  const handleTrackPointerMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!hasTimelineData || spanMs <= 0) return;
    const ts = timeFromClientX(e.clientX);
    if (activeDrag === "start") {
      applyStart(ts);
      return;
    }
    if (activeDrag === "end") {
      applyEnd(ts);
      return;
    }
    if (e.pointerType === "mouse") {
      setHoverMs(ts);
    }
  };

  const handleTrackPointerUp = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (activeDrag) {
      const released = activeDrag;
      setActiveDrag(null);
      seekVideoToWallMs(released === "start" ? effectiveStartMs : effectiveEndMs);
      try {
        e.currentTarget.releasePointerCapture(e.pointerId);
      } catch {
        // Pointer capture may already be released.
      }
    }
  };

  const handleHandleKeyDown = (which: "start" | "end", e: ReactKeyboardEvent<HTMLDivElement>) => {
    const step = e.shiftKey ? 30_000 : NUDGE_MS;
    if (e.key === "ArrowLeft" || e.key === "ArrowDown") {
      e.preventDefault();
      if (which === "start") applyStart(effectiveStartMs - step, true);
      else applyEnd(effectiveEndMs - step, true);
    } else if (e.key === "ArrowRight" || e.key === "ArrowUp") {
      e.preventDefault();
      if (which === "start") applyStart(effectiveStartMs + step, true);
      else applyEnd(effectiveEndMs + step, true);
    }
  };

  // Trackpad pinches arrive as many small steps, and mouse wheels as a few big ones.
  const handleViewportWheel = (e: WheelEvent) => {
    if ((!e.ctrlKey && !e.metaKey) || maxZoom <= 1) return;
    e.preventDefault();
    const deltaPx = e.deltaMode === WheelEvent.DOM_DELTA_PIXEL ? e.deltaY : e.deltaY * 16;
    const factor = Math.exp(-clamp(deltaPx, -50, 50) * 0.005);
    setZoomAnchored(clampedZoom * factor, timeFromClientX(e.clientX));
  };
  const wheelHandlerRef = useRef(handleViewportWheel);
  useLayoutEffect(() => {
    wheelHandlerRef.current = handleViewportWheel;
  });
  // React's onWheel is passive, so it cannot stop the browser from zooming the whole page.
  useEffect(() => {
    const el = scrollRef.current;
    if (!el) return;
    const onWheel = (e: WheelEvent) => wheelHandlerRef.current(e);
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
  }, [hasTimelineData]);

  const applyPreset = (durationMs: number) => {
    if (!hasTimelineData) return;
    const nextEnd = maxEndMs;
    const nextStart = Math.max(minStartMs, nextEnd - durationMs);
    setStartMs(nextStart);
    setEndMs(nextEnd);
    markTimesChosen();
    setPinnedPreview("start");
    setValidationError("");
    seekVideoToWallMs(nextStart);
    zoomToSelection(nextStart, nextEnd);
  };

  const toggleFineTune = () => {
    if (fineTuneOpen) {
      setFineTuneOpen(false);
    } else if (picked) {
      setFineTuneOpen(true);
      zoomToSelection(effectiveStartMs, effectiveEndMs);
    } else {
      applyPreset(DEFAULT_SELECTION_MS);
    }
  };

  /** Where the video is right now, which can be ahead of the last time update. */
  const videoNowMs = () => {
    const video = videoRef.current;
    const wall = video ? videoTimeToWallClock(video, hlsRef.current, hlsGensRef.current) : null;
    return wall ?? effectivePlayheadMs;
  };

  /** Takes the time from the video. If that would turn the clip around, the whole clip moves there. */
  const useVideoPosition = (which: "start" | "end") => {
    const lengthMs = effectiveEndMs - effectiveStartMs;
    const nowMs = videoNowMs();
    if (which === "start") {
      const nextStart = clamp(nowMs, minStartMs, maxEndMs - minSelectionMs);
      if (nextStart > effectiveEndMs - minSelectionMs) {
        setEndMs(Math.min(maxEndMs, nextStart + lengthMs));
      }
      setStartMs(nextStart);
    } else {
      const nextEnd = clamp(nowMs, minStartMs + minSelectionMs, maxEndMs);
      if (nextEnd < effectiveStartMs + minSelectionMs) {
        setStartMs(Math.max(minStartMs, nextEnd - lengthMs));
      }
      setEndMs(nextEnd);
    }
    markTimesChosen();
    setPinnedPreview(which);
    setValidationError("");
  };

  const clearPick = () => {
    setPicked(false);
    setPickedKey("");
    pickedSongKeyRef.current = "";
    setFineTuneOpen(false);
    setCustomTitle("");
    lastAutoTitleRef.current = "";
    setValidationError("");
  };

  const handleSubmitExtract = async () => {
    setValidationError("");
    if (!hasTimelineData || effectiveEndMs <= effectiveStartMs) {
      setValidationError("Select a valid clip range before you save.");
      return;
    }
    if (effectiveEndMs - effectiveStartMs > MAX_CLIP_MS) {
      setValidationError("Clips can be at most 4 hours long.");
      return;
    }
    const trimmedTitle = customTitle.trim();
    if (trimmedTitle.includes("<") || trimmedTitle.includes(">")) {
      setValidationError("Clip title cannot contain '<' or '>' characters.");
      return;
    }
    if (Array.from(trimmedTitle).length > 100) {
      setValidationError("Clip title must be 100 characters or fewer.");
      return;
    }
    const song = songsInTimeline.find((s) => s.key === pickedSongKeyRef.current);
    const isOfSong =
      song &&
      effectiveStartMs >= song.startMs - SONG_CLIP_SLACK_MS &&
      effectiveEndMs <= song.endMs + SONG_CLIP_SLACK_MS;
    const ok = await onExtract({
      startTime: new Date(effectiveStartMs).toISOString(),
      endTime: new Date(effectiveEndMs).toISOString(),
      title: trimmedTitle,
      ...(isOfSong ? { result: clipResult(song.outcome), song: song.clipSong } : {}),
    });
    if (ok) clearPick();
  };

  const startPct = spanMs > 0 ? ((effectiveStartMs - minStartMs) / spanMs) * 100 : 0;
  const endPct = spanMs > 0 ? ((effectiveEndMs - minStartMs) / spanMs) * 100 : 100;
  const playheadPct =
    spanMs > 0 ? clamp(((effectivePlayheadMs - minStartMs) / spanMs) * 100, 0, 100) : 0;
  const hoverPct = hoverMs !== null && spanMs > 0 ? ((hoverMs - minStartMs) / spanMs) * 100 : null;
  /** With the fine controls closed, the view stays put unless the picked part is outside it. */
  const showPicked = (rangeStartMs: number, rangeEndMs: number) => {
    if (fineTune) {
      zoomToSelection(rangeStartMs, rangeEndMs);
      return;
    }
    const viewStartMs = minStartMs + (effectiveScrollLeft / innerTrackWidthPx) * spanMs;
    const viewEndMs = viewStartMs + (viewportWidth / innerTrackWidthPx) * spanMs;
    if (rangeStartMs < viewStartMs || rangeEndMs > viewEndMs) {
      scrollToTimestamp((rangeStartMs + rangeEndMs) / 2);
    }
  };
  /** Replaces a title that a song filled in, but not one that was typed. */
  const fillTitle = (title: string) => {
    if (customTitle.trim() !== "" && customTitle !== lastAutoTitleRef.current) return;
    setCustomTitle(title);
    lastAutoTitleRef.current = title;
  };
  const selectSong = (song: {
    key: string;
    startMs: number;
    endMs: number;
    seekMs: number;
    clipTitle: string;
  }) => {
    const nextStart = song.startMs;
    const nextEnd = Math.min(maxEndMs, Math.max(song.endMs, nextStart + minSelectionMs));
    setStartMs(nextStart);
    setEndMs(nextEnd);
    setPicked(true);
    setPickedKey(song.key);
    pickedSongKeyRef.current = song.key;
    setPinnedPreview("start");
    setValidationError("");
    fillTitle(song.clipTitle);
    seekVideoToWallMs(song.seekMs);
    showPicked(nextStart, nextEnd);
  };
  const songsInTimeline = useMemo(
    () =>
      sideLanes
        .flatMap((lane) =>
          lane.songs.map((song) => ({
            ...song,
            laneLabel: lane.label,
            outcome: song.songOutcome,
          })),
        )
        .sort((a, b) => b.startMs - a.startMs),
    [sideLanes],
  );

  const activePlayerKey = hoveredPlayerKey ?? selectedPlayerKey;
  const dvrPlayers = useMemo(() => summarizeDvrPlayers(sideLanes), [sideLanes]);
  const sessionsInTimeline = useMemo(() => buildDvrSessionList(sideLanes), [sideLanes]);
  const hudTsMs = showScrubOverlay ? previewTsMs : effectivePlayheadMs;
  const hudContext = useMemo(
    () => findActiveTimelineContext(hudTsMs, sideLanes),
    [hudTsMs, sideLanes],
  );
  const hoverTrackContext = useMemo(
    () => (hoverMs !== null && videoPlaying ? findActiveTimelineContext(hoverMs, sideLanes) : null),
    [hoverMs, sideLanes, videoPlaying],
  );

  const hoveredCardDetails = useMemo(() => {
    if (!hoveredPill) return null;
    for (const lane of sideLanes) {
      if (hoveredPill.kind === "player") {
        const ann = lane.players.find((p) => p.key === hoveredPill.key);
        if (!ann) continue;
        const color = getPlayerColor({
          label: ann.label,
          mapped: ann.anyMapped,
          isMe: ann.isMe,
          basicMode: ann.basicMode,
        });
        const dur = formatSpanDuration((ann.endMs - ann.startMs) / 1000);
        const startStr = formatClockTime(ann.startMs, timezone, false);
        const endStr = formatClockTime(ann.endMs, timezone, false);
        return {
          title: ann.label,
          badge: playerBadge({ ...ann, mapped: ann.anyMapped }),
          subtitle: `${lane.label} · ${startStr}–${endStr}${dur ? ` · ${dur}` : ""}`,
          detail: "Click to select this set",
          dotClass: color.dot,
        };
      }
      const song = lane.songs.find((s) => s.key === hoveredPill.key);
      if (!song) continue;
      const dur = formatSpanDuration((song.endMs - song.startMs) / 1000);
      const startStr = formatClockTime(song.startMs, timezone, false);
      const endStr = formatClockTime(song.endMs, timezone, false);
      return {
        title: song.title || song.pillLabel,
        badge: undefined as string | undefined,
        subtitle: `${lane.label} · ${startStr}–${endStr}${dur ? ` · ${dur}` : ""}`,
        detail: song.tooltip,
        dotClass: song.isMe ? "bg-sky-400" : "bg-subtle",
      };
    }
    return null;
  }, [hoveredPill, sideLanes, timezone]);
  // Songs are mostly too short for their title, so the picked one gets it in a card.
  const pickedSong = picked ? songsInTimeline.find((s) => s.key === pickedKey) : undefined;
  const cardAnchor = useSegmentAnchor(
    editorWrapRef,
    scrollRef,
    hoveredPill?.key ?? pickedSong?.key ?? null,
  );

  const formatHudContextLabel = (ctx: ReturnType<typeof findActiveTimelineContext>) => {
    if (ctx.basicModeBoth) return "Basic Mode";
    const parts: string[] = [];
    if (ctx.p1) {
      const pName = ctx.p1.player?.shortLabel;
      const sName = ctx.p1.song?.title || ctx.p1.song?.pillLabel;
      if (pName && sName && !ctx.p2) parts.push(`P1 ${pName} · ${sName}`);
      else if (pName) parts.push(`P1 ${pName}`);
      else if (sName) parts.push(`P1 ${sName}`);
    }
    if (ctx.p2) {
      const pName = ctx.p2.player?.shortLabel;
      const sName = ctx.p2.song?.title || ctx.p2.song?.pillLabel;
      if (pName && sName && !ctx.p1) parts.push(`P2 ${pName} · ${sName}`);
      else if (pName) parts.push(`P2 ${pName}`);
      else if (sName) parts.push(`P2 ${sName}`);
    }
    return parts.join(" · ");
  };

  const selectRange = (key: string, rangeStartMs: number, rangeEndMs: number) => {
    const nextStart = rangeStartMs;
    const nextEnd = Math.min(maxEndMs, Math.max(rangeEndMs, nextStart + minSelectionMs));
    setStartMs(nextStart);
    setEndMs(nextEnd);
    setPicked(true);
    setPickedKey(key);
    pickedSongKeyRef.current = "";
    setPinnedPreview("start");
    setValidationError("");
    fillTitle("");
    seekVideoToWallMs(nextStart);
    showPicked(nextStart, nextEnd);
  };

  return (
    <div className="space-y-4">
      {/* Header row */}
      <div className="flex flex-wrap items-center justify-between gap-2.5">
        <p className="text-xs text-muted">
          Keeps the last {cab.dvr_retention_hours || 6}h
          {cab.low_bitrate_preview ? " · 720p preview" : ""}
        </p>

        {hlsPlaylistUrl ? (
          <button
            type="button"
            onClick={() => {
              seekVideoToWallMs(Math.max(minStartMs, maxEndMs - 4000), true);
              if (clampedZoom > 1) {
                window.requestAnimationFrame(() => scrollToTimestamp(maxEndMs, "end"));
              }
            }}
            className="min-h-8 pointer-coarse:min-h-11 rounded-md border border-border-strong bg-elevated px-3 text-xs font-medium text-ink transition hover:bg-border"
          >
            Jump to live
          </button>
        ) : null}
      </div>

      {/* Live recording error banner */}
      {cab.recording_error ? (
        <div
          role="alert"
          className="rounded-md border border-warn/40 bg-warn/12 px-3.5 py-2.5 text-xs leading-relaxed text-warn-ink"
        >
          <strong className="font-semibold">Recording problem:</strong> {cab.recording_error}
        </div>
      ) : null}

      {!hasTimelineData ? (
        <div className="rounded-lg border border-border bg-bg px-5 py-10 text-center">
          <div className="text-sm font-semibold text-ink">
            {loading ? "Loading the timeline…" : "Waiting for footage"}
          </div>
          <p className="mx-auto mt-1.5 max-w-md text-xs leading-relaxed text-muted">
            {loading
              ? "Connecting to the cab."
              : "Video shows up here a few seconds after OBS starts recording."}
          </p>
        </div>
      ) : (
        <div className="space-y-4">
          {/* Playable 16:9 Live HLS video viewport with instant filmstrip drag-scrub overlay */}
          <div className="overflow-hidden rounded-lg border border-border-strong bg-black">
            <div className="relative aspect-video w-full overflow-hidden bg-black">
              {hlsPlaylistUrl ? (
                <video
                  ref={videoRef}
                  controls
                  muted={videoMuted}
                  playsInline
                  preload="metadata"
                  onVolumeChange={(e) => {
                    setVideoMuted(e.currentTarget.muted);
                  }}
                  onPlay={() => {
                    setVideoPlaying(true);
                    if (document.visibilityState === "visible") {
                      resumeHlsLoading();
                    }
                  }}
                  onPlaying={() => {
                    setVideoPlaying(true);
                    setHlsError("");
                    hlsFatalErrorRef.current = false;
                    videoStalledRef.current = false;
                    manifestRetryCountRef.current = 0;
                    scheduleHealthyReset();
                  }}
                  onPause={() => {
                    setVideoPlaying(false);
                    clearHealthyTimer();
                    pauseHlsLoading();
                  }}
                  onEnded={() => {
                    setVideoPlaying(false);
                    videoStalledRef.current = true;
                    clearHealthyTimer();
                    pauseHlsLoading();
                  }}
                  onStalled={() => {
                    videoStalledRef.current = true;
                  }}
                  onError={() => {
                    clearHealthyTimer();
                    hlsFatalErrorRef.current = true;
                    if (!hlsRef.current) {
                      setHlsError("Unable to play live preview stream.");
                    }
                  }}
                  onTimeUpdate={(e) => {
                    if (activeDrag) return;
                    const wall = videoTimeToWallClock(
                      e.currentTarget,
                      hlsRef.current,
                      hlsGensRef.current,
                    );
                    if (wall !== null) setPlayheadMs(wall);
                  }}
                  className="h-full w-full bg-black object-contain"
                />
              ) : previewSprite ? (
                <div
                  role="img"
                  aria-label={`${previewLabel} frame at ${formatClockTime(previewTsMs, timezone, true)}`}
                  className="h-full w-full"
                  style={previewSprite}
                />
              ) : (
                <div className="flex h-full w-full items-center justify-center px-4 text-center text-xs text-muted">
                  Starting the preview…
                </div>
              )}

              {/* Instant filmstrip overlay while dragging handles or hovering paused video */}
              {hlsPlaylistUrl && showScrubOverlay && previewSprite ? (
                <div
                  aria-hidden="true"
                  className="pointer-events-none absolute inset-0 bg-black"
                  style={previewSprite}
                />
              ) : null}

              {hlsError ? (
                <div className="pointer-events-none absolute inset-x-3 top-11 flex justify-center">
                  <div className="pointer-events-auto inline-flex items-center gap-2 rounded-md border border-warn/45 bg-black/85 px-3 py-1 text-xs font-medium text-warn-ink">
                    <span>{hlsError}</span>
                    <button
                      type="button"
                      onClick={handleRetryHls}
                      className="min-h-6 pointer-coarse:min-h-11 rounded-sm border border-warn/45 bg-warn/20 px-2 py-0.5 text-[11px] font-semibold text-warn-ink transition hover:bg-warn/30"
                    >
                      Retry
                    </button>
                  </div>
                </div>
              ) : null}

              <div className="pointer-events-none absolute top-2.5 left-2.5 right-2.5 flex flex-wrap items-center gap-1.5">
                {showScrubOverlay ? (
                  <span className="rounded-sm bg-black/75 px-2 py-0.5 text-[11px] font-semibold tabular-nums text-ink">
                    {previewLabel} · {formatClockTime(previewTsMs, timezone, true)}
                  </span>
                ) : (
                  <span className="rounded-sm bg-black/75 px-2 py-0.5 text-[11px] font-semibold tabular-nums text-ink">
                    {formatClockTime(effectivePlayheadMs, timezone, true)}
                  </span>
                )}
                {hudContext.basicModeBoth || hudContext.p1 || hudContext.p2 ? (
                  <span className="inline-flex max-w-full items-center gap-1.5 truncate rounded-sm bg-black/75 px-2 py-0.5 text-[11px] font-medium text-ink">
                    {hudContext.basicModeBoth ? (
                      <span className="truncate text-muted">Basic Mode</span>
                    ) : (
                      <>
                        {hudContext.p1 ? (
                          <span className="inline-flex min-w-0 items-center gap-1">
                            <span className="text-muted">P1</span>
                            {hudContext.p1.player ? (
                              <span
                                className={`h-2 w-2 shrink-0 rounded-xs ${
                                  getPlayerColor({
                                    label: hudContext.p1.player.label,
                                    mapped: hudContext.p1.player.anyMapped,
                                    isMe: hudContext.p1.player.isMe,
                                    basicMode: hudContext.p1.player.basicMode,
                                  }).dot
                                }`}
                                aria-hidden="true"
                              />
                            ) : null}
                            <span className="truncate">
                              {hudContext.p1.player?.shortLabel ?? ""}
                              <ScoreText>
                                {!hudContext.p2 && hudContext.p1.song
                                  ? `${hudContext.p1.player ? " · " : ""}${hudContext.p1.song.title || hudContext.p1.song.pillLabel}`
                                  : ""}
                              </ScoreText>
                            </span>
                          </span>
                        ) : null}
                        {hudContext.p1 && hudContext.p2 ? (
                          <span className="text-subtle" aria-hidden="true">
                            ·
                          </span>
                        ) : null}
                        {hudContext.p2 ? (
                          <span className="inline-flex min-w-0 items-center gap-1">
                            <span className="text-muted">P2</span>
                            {hudContext.p2.player ? (
                              <span
                                className={`h-2 w-2 shrink-0 rounded-xs ${
                                  getPlayerColor({
                                    label: hudContext.p2.player.label,
                                    mapped: hudContext.p2.player.anyMapped,
                                    isMe: hudContext.p2.player.isMe,
                                    basicMode: hudContext.p2.player.basicMode,
                                  }).dot
                                }`}
                                aria-hidden="true"
                              />
                            ) : null}
                            <span className="truncate">
                              {hudContext.p2.player?.shortLabel ?? ""}
                              <ScoreText>
                                {!hudContext.p1 && hudContext.p2.song
                                  ? `${hudContext.p2.player ? " · " : ""}${hudContext.p2.song.title || hudContext.p2.song.pillLabel}`
                                  : ""}
                              </ScoreText>
                            </span>
                          </span>
                        ) : null}
                      </>
                    )}
                  </span>
                ) : null}
                {showScrubOverlay && previewMatch?.inGap ? (
                  <span className="rounded-sm border border-warn/45 bg-black/80 px-2 py-0.5 text-[11px] font-medium text-warn-ink">
                    Nearest frame (gap)
                  </span>
                ) : null}
              </div>
            </div>
          </div>

          {/* Zoomable dual-lane scrubber (audio waveform + inline thumbnail filmstrip) */}
          <div className="space-y-2 pt-1">
            <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
              {/* Player highlight & jump chips strip */}
              {dvrPlayers.length > 0 ? (
                <div
                  role="group"
                  aria-label="Jump to or highlight player sets"
                  className="flex min-w-0 items-center gap-1.5 overflow-x-auto pb-0.5 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
                >
                  {dvrPlayers.map((player) => {
                    const color = getPlayerColor({
                      label: player.label,
                      mapped: player.mapped,
                      isMe: player.isMe,
                      basicMode: player.basicMode,
                    });
                    const isActive = selectedPlayerKey === player.key;
                    const countLabel = isActive
                      ? `${(playerCursor % player.sets.length) + 1}/${player.sets.length}`
                      : `${player.sets.length}`;
                    return (
                      <button
                        key={player.key}
                        type="button"
                        aria-pressed={isActive}
                        onPointerEnter={(e) => {
                          if (e.pointerType === "touch") return;
                          setHoveredPlayerKey(player.key);
                        }}
                        onPointerLeave={(e) => {
                          if (e.pointerType === "touch") return;
                          setHoveredPlayerKey((prev) => (prev === player.key ? null : prev));
                        }}
                        onFocus={() => setHoveredPlayerKey(player.key)}
                        onBlur={() =>
                          setHoveredPlayerKey((prev) => (prev === player.key ? null : prev))
                        }
                        onClick={() => {
                          const nextIdx =
                            selectedPlayerKey === player.key
                              ? (playerCursor + 1) % player.sets.length
                              : 0;
                          const target = player.sets[nextIdx];
                          setSelectedPlayerKey(player.key);
                          setPlayerCursor(nextIdx);
                          if (target) {
                            selectRange(target.key, target.startMs, target.endMs);
                          }
                        }}
                        className={`inline-flex min-h-6 pointer-coarse:min-h-9 shrink-0 cursor-pointer items-center gap-1.5 rounded-sm border px-2.5 py-0.5 text-[11px] font-medium transition ${
                          isActive ? color.chipActive : color.chipIdle
                        }`}
                      >
                        <span
                          className={`h-2 w-2 shrink-0 rounded-xs ${color.dot}`}
                          aria-hidden="true"
                        />
                        <span className="max-w-[140px] truncate">{player.shortLabel}</span>
                        <span className="tabular-nums opacity-75">({countLabel})</span>
                      </button>
                    );
                  })}
                  {selectedPlayerKey ? (
                    <button
                      type="button"
                      onClick={() => {
                        setSelectedPlayerKey(null);
                        setPlayerCursor(0);
                      }}
                      className="min-h-6 pointer-coarse:min-h-9 shrink-0 cursor-pointer rounded-sm border border-border-strong bg-elevated px-2.5 py-0.5 text-[11px] font-medium text-ink transition hover:bg-border"
                    >
                      All
                    </button>
                  ) : null}
                </div>
              ) : null}

              {zoomWindows.length > 0 ? (
                <div
                  role="group"
                  aria-label="How much of the timeline to show"
                  className="ml-auto inline-flex rounded-md border border-border bg-bg p-0.5"
                >
                  {[...zoomWindows, { label: "All", ms: spanMs }].map(({ label, ms }) => {
                    const active =
                      ms === spanMs
                        ? clampedZoom <= 1
                        : Math.abs(spanMs / clampedZoom - ms) < ms * 0.05 &&
                          maxScrollLeft - effectiveScrollLeft < 2;
                    return (
                      <button
                        key={label}
                        type="button"
                        aria-pressed={active}
                        onClick={() => (ms === spanMs ? setZoomAnchored(1) : showLast(ms))}
                        className={`h-6 pointer-coarse:h-10 pointer-coarse:min-w-11 rounded-sm px-2.5 text-[11px] font-medium transition ${
                          active ? "bg-elevated text-ink" : "text-muted hover:text-ink"
                        }`}
                      >
                        {label}
                      </button>
                    );
                  })}
                </div>
              ) : null}
            </div>

            {/* Dual-lane editor container: fixed left icon rail + scrollable zoomed track */}
            <div ref={editorWrapRef} className="relative">
              {cardAnchor && hoveredCardDetails ? (
                <TimelineHoverCard
                  anchor={cardAnchor}
                  containerWidth={editorWidthPx}
                  {...hoveredCardDetails}
                />
              ) : hoverMs !== null && videoPlaying && hoverPct !== null && hoverTrackContext ? (
                <TimelineHoverCard
                  anchor={{ x: (hoverPct / 100) * innerTrackWidthPx - effectiveScrollLeft + 32, y: 0 }}
                  containerWidth={editorWidthPx}
                  title={formatClockTime(hoverMs, timezone, true)}
                  subtitle={formatHudContextLabel(hoverTrackContext) || "Timeline preview"}
                />
              ) : cardAnchor && pickedSong ? (
                <TimelineHoverCard
                  anchor={cardAnchor}
                  containerWidth={editorWidthPx}
                  title={pickedSong.pillLabel}
                  picked
                />
              ) : null}

            <div className="flex overflow-hidden rounded-md border border-border-strong bg-bg">
              {/* Left fixed lane icon rail */}
              <div
                aria-hidden="true"
                className="flex w-8 shrink-0 flex-col border-r border-border bg-surface/70 select-none"
              >
                <div className="h-5 border-b border-border/60" />
                {sideLanes.map((lane) => {
                  const hasSongs = lane.songs.length > 0;
                  return (
                    <div
                      key={`rail-${lane.side}`}
                      className={`flex ${hasSongs ? "h-12" : "h-7"} items-center justify-center border-b border-border/60 text-[11px] font-semibold text-muted`}
                      title={`${lane.label} player & song annotations`}
                    >
                      {lane.label}
                    </div>
                  );
                })}
                {fineTune ? (
                  <div
                    className="flex h-12 items-center justify-center border-b border-border/60 text-subtle"
                    title="Sound"
                  >
                    <svg className="h-3.5 w-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2">
                      <path d="M9 18V5l12-2v13" strokeLinecap="round" strokeLinejoin="round" />
                      <circle cx="6" cy="18" r="3" />
                      <circle cx="18" cy="16" r="3" />
                    </svg>
                  </div>
                ) : null}
                <div
                  className="flex h-11 items-center justify-center text-subtle"
                  title="Video thumbnails"
                >
                  <svg className="h-3.5 w-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2">
                    <rect x="2" y="6" width="14" height="12" rx="2" />
                    <path d="M16 10l6-3v10l-6-3v-4z" strokeLinejoin="round" />
                  </svg>
                </div>
              </div>

              {/* Scrollable timeline viewport */}
              <div
                ref={scrollRef}
                onScroll={(e) => setScrollLeft(Math.round(e.currentTarget.scrollLeft))}
                className={`min-w-0 flex-1 overflow-x-auto overflow-y-hidden ${clampedZoom > 1 ? "touch-pan-x" : ""}`}
              >
                <div
                  style={{ width: `${clampedZoom * 100}%` }}
                  className="min-w-full select-none"
                >
                  {/* Adaptive time axis ruler */}
                  <div className="relative h-5 border-b border-border/60 bg-bg/90 text-[11px] tabular-nums text-subtle">
                    {rulerTicks.map((tick) => (
                      <div
                        key={tick.ts}
                        className="pointer-events-none absolute top-0 bottom-0 flex items-center"
                        style={{ left: `${tick.pct}%` }}
                      >
                        <span className="h-2 w-px bg-border-strong" aria-hidden="true" />
                        <span className="ml-1 whitespace-nowrap">
                          {formatClockTime(tick.ts, timezone, false)}
                        </span>
                      </div>
                    ))}
                  </div>

                  {/* Per-side P1 / P2 bands (player row on top, song/score row underneath) */}
                  {sideLanes.map((lane) => {
                    const hasSongs = lane.songs.length > 0;
                    const playerRowH = hasSongs ? "h-6" : "h-7";
                    return (
                      <div
                        key={`lane-${lane.side}`}
                        className={`${hasSongs ? "h-12" : "h-7"} flex flex-col border-b border-border/60 bg-surface/40`}
                      >
                        <div className={`relative ${playerRowH}`}>
                          {lane.players.map((ann) => {
                            const color = getPlayerColor({
                              label: ann.label,
                              mapped: ann.anyMapped,
                              isMe: ann.isMe,
                              basicMode: ann.basicMode,
                            });
                            const dimmed =
                              Boolean(activePlayerKey) && activePlayerKey !== ann.colorKey;
                            const isPicked = picked && pickedKey === ann.key;
                            const emphasized =
                              Boolean(activePlayerKey) && activePlayerKey === ann.colorKey;
                            const labelPadding = segmentLabelPadding(
                              ann.shortLabel,
                              (ann.widthPct / 100) * innerTrackWidthPx,
                            );
                            const ariaLabel = `${lane.label} · ${ann.label} (${formatClockTime(ann.startMs, timezone, false)}–${formatClockTime(ann.endMs, timezone, false)}). Select this set`;
                            return (
                              <button
                                key={ann.key}
                                data-segment={ann.key}
                                type="button"
                                aria-label={ariaLabel}
                                onPointerEnter={(e) => {
                                  if (e.pointerType === "touch") return;
                                  setHoveredPill({ kind: "player", key: ann.key });
                                }}
                                onPointerLeave={(e) => {
                                  if (e.pointerType === "touch") return;
                                  setHoveredPill((prev) =>
                                    prev?.kind === "player" && prev.key === ann.key
                                      ? null
                                      : prev,
                                  );
                                }}
                                onFocus={(e) => {
                                  // A tap also focuses, but picks the segment instead.
                                  if (!e.currentTarget.matches(":focus-visible")) return;
                                  setHoveredPill({ kind: "player", key: ann.key });
                                }}
                                onBlur={() => {
                                  setHoveredPill((prev) =>
                                    prev?.kind === "player" && prev.key === ann.key
                                      ? null
                                      : prev,
                                  );
                                }}
                                onClick={() => selectRange(ann.key, ann.startMs, ann.endMs)}
                                style={{ left: `${ann.leftPct}%`, width: `${ann.widthPct}%` }}
                                className={`absolute top-0.5 bottom-0.5 flex min-w-1 items-center rounded-sm border text-[11px] font-semibold whitespace-nowrap overflow-clip transition-opacity ${labelPadding ?? "px-0"} ${color.bar} ${color.barHover} ${dimmed ? "opacity-25" : ""} ${
                                  isPicked
                                    ? "ring-2 ring-ink"
                                    : emphasized
                                      ? "brightness-115 ring-1 ring-white/80"
                                      : ""
                                } focus:outline-none focus-visible:ring-1 focus-visible:ring-white`}
                              >
                                {labelPadding ? (
                                  <span className="sticky left-0 max-w-full truncate">{ann.shortLabel}</span>
                                ) : null}
                              </button>
                            );
                          })}
                        </div>
                        {hasSongs ? (
                          <div className="relative h-6 bg-bg/45">
                            {lane.songs.map((song) => {
                              const dimmed =
                                Boolean(activePlayerKey) &&
                                activePlayerKey !== song.playerColorKey;
                              const isPicked = picked && pickedKey === song.key;
                              const labelPadding = segmentLabelPadding(
                                song.pillLabel,
                                (song.widthPct / 100) * innerTrackWidthPx,
                              );
                              const cls = song.isMe
                                ? "border-sky-400/65 bg-sky-500/25 text-sky-100 hover:bg-sky-500/35"
                                : "border-border-strong bg-elevated text-ink hover:bg-border";
                              const ariaLabel = `${lane.label} · ${song.tooltip} (${formatClockTime(song.startMs, timezone, false)}–${formatClockTime(song.endMs, timezone, false)}). Select this song and fill in its title`;
                              return (
                                <button
                                  key={song.key}
                                  data-segment={song.key}
                                  type="button"
                                  aria-label={ariaLabel}
                                  onPointerEnter={(e) => {
                                    if (e.pointerType === "touch") return;
                                    setHoveredPill({ kind: "song", key: song.key });
                                  }}
                                  onPointerLeave={(e) => {
                                    if (e.pointerType === "touch") return;
                                    setHoveredPill((prev) =>
                                      prev?.kind === "song" && prev.key === song.key
                                        ? null
                                        : prev,
                                    );
                                  }}
                                  onFocus={(e) => {
                                    // A tap also focuses, but picks the segment instead.
                                    if (!e.currentTarget.matches(":focus-visible")) return;
                                    setHoveredPill({ kind: "song", key: song.key });
                                  }}
                                  onBlur={() => {
                                    setHoveredPill((prev) =>
                                      prev?.kind === "song" && prev.key === song.key
                                        ? null
                                        : prev,
                                    );
                                  }}
                                  onClick={() => selectSong(song)}
                                  style={{ left: `${song.leftPct}%`, width: `${song.widthPct}%` }}
                                  className={`absolute top-0.5 bottom-0.5 flex min-w-1 items-center rounded-sm border text-[11px] font-medium whitespace-nowrap overflow-clip transition-opacity ${labelPadding ?? "px-0"} ${cls} ${dimmed && !isPicked ? "opacity-25" : ""} ${
                                    isPicked ? "ring-2 ring-ink" : ""
                                  } focus:outline-none focus-visible:ring-1 focus-visible:ring-white`}
                                >
                                  {labelPadding ? (
                                    <span className="sticky left-0 max-w-full truncate"><ScoreText>{song.pillLabel}</ScoreText></span>
                                  ) : null}
                                </button>
                              );
                            })}
                          </div>
                        ) : null}
                      </div>
                    );
                  })}

                  {/* Interactive dual-lane track */}
                  <div
                    ref={trackRef}
                    role="group"
                    aria-label="DVR timeline range selector"
                    onPointerDown={handleTrackPointerDown}
                    onClick={handleTrackClick}
                    onPointerMove={handleTrackPointerMove}
                    onPointerUp={handleTrackPointerUp}
                    onPointerCancel={handleTrackPointerUp}
                    onPointerLeave={() => {
                      if (!activeDrag) setHoverMs(null);
                    }}
                    className={`relative cursor-crosshair select-none ${clampedZoom > 1 ? "touch-pan-x" : "touch-none"}`}
                  >
                    {/* Lane 1: Audio waveform (viewport-virtualized canvas), only with the fine controls */}
                    {fineTune ? (
                      <div className="relative h-12 w-full overflow-hidden border-b border-border/60 bg-bg">
                        <canvas
                          ref={waveformCanvasRef}
                          aria-hidden="true"
                          className="pointer-events-none absolute top-0 block"
                          style={{
                            left: `${effectiveScrollLeft}px`,
                            width: `${viewportWidth}px`,
                            height: `${WAVEFORM_HEIGHT_PX}px`,
                          }}
                        />
                      </div>
                    ) : null}

                    {/* Lane 2: Inline thumbnail filmstrip (viewport-virtualized 16:9 tiles) */}
                    <div className="pointer-events-none relative h-11 w-full overflow-hidden bg-black">
                      {filmstripTiles.map((tile) => (
                        <div
                          key={tile.idx}
                          className="absolute inset-y-0 overflow-hidden border-r border-black/40 bg-black"
                          style={{ left: `${tile.leftPx}px`, width: `${tile.widthPx}px` }}
                        >
                          <div className="h-full w-full" style={tile.style} />
                        </div>
                      ))}
                    </div>

                    {/* Everything outside the picked part is dimmed */}
                    {hasSelection ? (
                      <>
                        <div
                          className="pointer-events-none absolute inset-y-0 left-0 bg-black/60"
                          style={{ width: `${startPct}%` }}
                        />
                        <div
                          className="pointer-events-none absolute inset-y-0 right-0 bg-black/60"
                          style={{ width: `${Math.max(0, 100 - endPct)}%` }}
                        />
                        <div
                          className={`pointer-events-none absolute inset-y-0 border-ink ${
                            fineTune ? "border-y-2" : "border-2"
                          }`}
                          style={{
                            left: `${startPct}%`,
                            width: `${Math.max(0, endPct - startPct)}%`,
                          }}
                        />
                      </>
                    ) : null}

                    {/* Video playhead cursor */}
                    {hlsPlaylistUrl ? (
                      <div
                        className="pointer-events-none absolute inset-y-0 z-10 w-0.5 bg-accent"
                        style={{ left: `${playheadPct}%` }}
                      />
                    ) : null}

                    {/* Hover scrub cursor spanning both lanes */}
                    {hoverPct !== null && !activeDrag ? (
                      <div
                        className="pointer-events-none absolute inset-y-0 z-10 w-0.5 bg-white/80"
                        style={{ left: `${hoverPct}%` }}
                      />
                    ) : null}

                    {fineTune ? (
                      <>
                        <div
                          role="slider"
                          tabIndex={0}
                          data-handle="start"
                          aria-label="Clip start time"
                          aria-valuemin={minStartMs}
                          aria-valuemax={Math.max(minStartMs, effectiveEndMs - minSelectionMs)}
                          aria-valuenow={effectiveStartMs}
                          aria-valuetext={formatClockTime(effectiveStartMs, timezone, true)}
                          onKeyDown={(e) => handleHandleKeyDown("start", e)}
                          style={{ left: `${startPct}%` }}
                          className="group absolute inset-y-0 z-20 flex w-6 -translate-x-1/2 touch-none cursor-ew-resize items-center justify-center focus:outline-none"
                        >
                          <span className="flex h-full w-2.5 items-center justify-center rounded-xs bg-ink transition group-focus-visible:ring-2 group-focus-visible:ring-accent">
                            <span className="h-6 w-0.5 rounded-full bg-bg" aria-hidden="true" />
                          </span>
                        </div>
                        <div
                          role="slider"
                          tabIndex={0}
                          data-handle="end"
                          aria-label="Clip end time"
                          aria-valuemin={Math.min(maxEndMs, effectiveStartMs + minSelectionMs)}
                          aria-valuemax={maxEndMs}
                          aria-valuenow={effectiveEndMs}
                          aria-valuetext={formatClockTime(effectiveEndMs, timezone, true)}
                          onKeyDown={(e) => handleHandleKeyDown("end", e)}
                          style={{ left: `${endPct}%` }}
                          className="group absolute inset-y-0 z-20 flex w-6 -translate-x-1/2 touch-none cursor-ew-resize items-center justify-center focus:outline-none"
                        >
                          <span className="flex h-full w-2.5 items-center justify-center rounded-xs bg-ink transition group-focus-visible:ring-2 group-focus-visible:ring-accent">
                            <span className="h-6 w-0.5 rounded-full bg-bg" aria-hidden="true" />
                          </span>
                        </div>
                      </>
                    ) : null}
                  </div>
                </div>
              </div>
            </div>
            </div>

            {fineTune && !chunks.some((c) => c.waveform_interval_ms) ? (
              <p className="text-[11px] text-subtle">
                The sound wave fills in as footage finishes recording.
              </p>
            ) : null}
          </div>

          {fineTune ? (
            <DvrFineTune
              timezone={timezone}
              nudgeMs={NUDGE_MS}
              start={{
                timeMs: effectiveStartMs,
                frame: startSprite,
                canGoBack: effectiveStartMs > minStartMs,
                canGoForward: effectiveStartMs < effectiveEndMs - minSelectionMs,
                onNudge: (deltaMs) => applyStart(effectiveStartMs + deltaMs, true),
                onUseVideo: hlsPlaylistUrl ? () => useVideoPosition("start") : undefined,
                onShow: () => {
                  setPinnedPreview("start");
                  seekVideoToWallMs(effectiveStartMs);
                },
              }}
              end={{
                timeMs: effectiveEndMs,
                frame: endSprite,
                canGoBack: effectiveEndMs > effectiveStartMs + minSelectionMs,
                canGoForward: effectiveEndMs < maxEndMs,
                onNudge: (deltaMs) => applyEnd(effectiveEndMs + deltaMs, true),
                onUseVideo: hlsPlaylistUrl ? () => useVideoPosition("end") : undefined,
                onShow: () => {
                  setPinnedPreview("end");
                  seekVideoToWallMs(effectiveEndMs);
                },
              }}
              presets={PRESETS}
              onPreset={applyPreset}
              onZoomToClip={() => zoomToSelection(effectiveStartMs, effectiveEndMs)}
            />
          ) : null}

          {canPick ? (
            <div className="space-y-2">
              <div className="flex items-center justify-between gap-4">
                <p className="text-sm text-ink">
                  Tap a {songsInTimeline.length > 0 ? "song" : "set"} to save it as a clip.
                </p>
                {/* Only hidden from view, so that the list does not jump when something is picked. */}
                <button
                  type="button"
                  onClick={toggleFineTune}
                  className={`min-h-8 shrink-0 text-xs font-medium text-muted underline decoration-border-strong underline-offset-4 transition hover:text-ink pointer-coarse:min-h-11 ${
                    hasSelection ? "invisible" : ""
                  }`}
                >
                  Choose times
                </button>
              </div>
              <DvrPickList
                key={cab.id}
                songs={songsInTimeline}
                sets={sessionsInTimeline}
                timezone={timezone}
                pickedKey={picked ? pickedKey : ""}
                onPickSong={selectSong}
                onPickSet={(set) => selectRange(set.key, set.startMs, set.endMs)}
              />
            </div>
          ) : (
            <p className="text-xs text-muted">
              Songs show up here once someone plays. Until then, choose the times yourself.
            </p>
          )}

          {hasSelection ? (
            <DvrSaveBar
              timezone={timezone}
              startMs={effectiveStartMs}
              endMs={effectiveEndMs}
              title={customTitle}
              onTitleChange={(title) => {
                setCustomTitle(title);
                setValidationError("");
              }}
              fineTune={fineTune}
              onToggleFineTune={canPick ? toggleFineTune : undefined}
              onCancel={canPick ? clearPick : undefined}
              tooLongForYouTube={exceedsUnverifiedLimit}
              error={validationError}
              saving={extracting}
              onSave={() => void handleSubmitExtract()}
            />
          ) : null}
        </div>
      )}
    </div>
  );
}
