import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { APIError, type ArcadeAPI } from "../lib/api";
import {
  clipPlayedMs,
  formatSessionDay,
  formatSessionTimes,
  groupClipSessions,
} from "../lib/clipSessions";
import {
  type ClipFilterState,
  DEFAULT_CLIP_FILTER,
  clipOutcome,
  filterClips,
  hasActiveClipFilter,
} from "../lib/filters";
import { arcadeLoginURL, scrollBehavior, upsertByID } from "../lib/hub";
import { clipRetentionText, clipsFullMessage } from "../lib/storage";
import { videoTitle } from "../lib/titleTemplate";
import type { VideoSettings } from "../lib/youtube";
import type { CabView, ClipItem, JobItem, PlayerAccess, YouTubeDefaults } from "../types";
import { AccessGate } from "./AccessGate";
import { ClipRow, clipRowID } from "./ClipRow";
import { useConfirmDialog } from "./ConfirmDialog";
import { LiveView } from "./LiveView";
import { LowSpaceBanner } from "./LowSpaceBanner";
import { ReportDialog } from "./ReportDialog";
import { Segmented } from "./Segmented";
import { UploadDialog } from "./UploadDialog";

export interface PlayerViewProps {
  api: ArcadeAPI;
  slug: string;
  timezone: string;
  arcadeName: string;
  displayName: string;
  access: PlayerAccess;
  cabs: CabView[];
  clips: ClipItem[];
  jobs: JobItem[];
  youtubeConnected: boolean;
  needsReconnect?: boolean;
  gameTags?: Record<string, string>;
  youtubeDisabledHint?: string;
  youtubeDefaults: YouTubeDefaults;
  retryingJobIDs: Set<string>;
  onRetryJob: (jobID: string) => void;
  onClipsUpdated: (updater: ClipItem[] | ((prev: ClipItem[]) => ClipItem[])) => void;
  onJobsUpdated: (updater: JobItem[] | ((prev: JobItem[]) => JobItem[])) => void;
  onCabsUpdated: (updater: (prev: CabView[]) => CabView[]) => void;
  onNeedsReconnect: () => void;
  onJoin: (displayName: string) => Promise<void>;
  onRefreshMe: () => Promise<void>;
  onAlert: (msg: string) => void;
}

const CLIPS_PAGE_SIZE = 20;
/** How long a clip that was just saved by hand stands out in the list. */
const NEW_CLIP_MS = 4_000;

export function PlayerView({
  api,
  slug,
  timezone,
  arcadeName,
  displayName,
  access,
  cabs,
  clips,
  jobs,
  youtubeConnected,
  needsReconnect = false,
  gameTags,
  youtubeDisabledHint,
  youtubeDefaults,
  retryingJobIDs,
  onRetryJob,
  onClipsUpdated,
  onJobsUpdated,
  onCabsUpdated,
  onNeedsReconnect,
  onJoin,
  onRefreshMe,
  onAlert,
}: PlayerViewProps) {
  const { confirm, dialog: confirmDialog } = useConfirmDialog();
  const [activeClipID, setActiveClipID] = useState<string | null>(null);
  const [newClipID, setNewClipID] = useState<string | null>(null);
  const [clipFilter, setClipFilter] = useState<ClipFilterState>(DEFAULT_CLIP_FILTER);
  const [visibleClipCount, setVisibleClipCount] = useState(CLIPS_PAGE_SIZE);
  const [uploadingClipIDs, setUploadingClipIDs] = useState<Set<string>>(() => new Set());
  const [deletingClipIDs, setDeletingClipIDs] = useState<Set<string>>(() => new Set());
  /** Set while a problem report is open. Without a clip, it is about a cab. */
  const [report, setReport] = useState<{ clip?: ClipItem } | null>(null);

  /** The clip that the upload dialog is open for. */
  const [uploadClip, setUploadClip] = useState<ClipItem | null>(null);

  const updateClipFilter = useCallback(
    (updater: ClipFilterState | ((prev: ClipFilterState) => ClipFilterState)) => {
      setClipFilter(updater);
      setVisibleClipCount(CLIPS_PAGE_SIZE);
    },
    [],
  );

  const resetClipFilter = useCallback(() => {
    setClipFilter(DEFAULT_CLIP_FILTER);
    setVisibleClipCount(CLIPS_PAGE_SIZE);
  }, []);

  const mountedRef = useRef(true);
  const clipsSectionRef = useRef<HTMLElement | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  // Drop activeClipID only if that clip is gone or no longer ready.
  useEffect(() => {
    if (!activeClipID) return;
    const match = clips.find((c) => c.id === activeClipID);
    if (!match || match.status !== "ready" || !match.video_url) {
      setActiveClipID(null);
    }
  }, [activeClipID, clips]);

  const approved = access.status === "approved";
  const ownTags = useMemo(
    () => Object.values(gameTags || {}).filter((tag) => Boolean(tag?.trim())),
    [gameTags],
  );
  const hasLinkedTag = ownTags.length > 0;
  const autoClipsAvailable = useMemo(
    () => cabs.some((c) => Boolean(c.game_type?.trim()) && !c.auto_save_disabled),
    [cabs],
  );

  const sortedClips = useMemo(
    () => clips.toSorted((a, b) => clipPlayedMs(b) - clipPlayedMs(a)),
    [clips],
  );

  const filteredClips = useMemo(
    () => filterClips(sortedClips, clipFilter),
    [sortedClips, clipFilter],
  );
  const clipFilterActive = hasActiveClipFilter(clipFilter);
  const hasAutoSavedClips = useMemo(
    () => sortedClips.some((c) => Boolean(c.auto_saved)),
    [sortedClips],
  );
  const hasFailedClips = useMemo(
    () => sortedClips.some((c) => clipOutcome(c) === "failed"),
    [sortedClips],
  );
  const showSourceFilter = hasAutoSavedClips || clipFilter.source !== "all";
  const showOutcomeFilter = hasFailedClips || hasAutoSavedClips || clipFilter.outcome !== "all";
  const showCabFilter = cabs.length > 1 || Boolean(clipFilter.cabID);
  const showClipFilterBar = sortedClips.length > 1 || clipFilterActive;

  // Keep the playing clip mounted when newer clips push it past the visible count, and show a clip
  // that was just saved, which can be from hours ago.
  const lastNeededIndex = filteredClips.findLastIndex(
    (c) => c.id === activeClipID || c.id === newClipID,
  );
  const shownClipCount = Math.min(
    filteredClips.length,
    Math.max(visibleClipCount, lastNeededIndex + 1),
  );
  const hiddenClipCount = filteredClips.length - shownClipCount;
  const sessions = useMemo(() => {
    let left = shownClipCount;
    return groupClipSessions(filteredClips).flatMap((session) => {
      const shown = session.clips.slice(0, left);
      left -= shown.length;
      return shown.length > 0 ? [{ ...session, shown }] : [];
    });
  }, [filteredClips, shownClipCount]);

  useEffect(() => {
    if (!newClipID) return;
    const timer = window.setTimeout(() => setNewClipID(null), NEW_CLIP_MS);
    return () => window.clearTimeout(timer);
  }, [newClipID]);

  const cabByID = useMemo(() => new Map(cabs.map((c) => [c.id, c])), [cabs]);

  const latestJobByClipID = useMemo(() => {
    const map = new Map<string, JobItem>();
    for (const job of jobs) {
      if (!job.clip_id) continue;
      const existing = map.get(job.clip_id);
      if (
        !existing ||
        new Date(job.created_at).getTime() > new Date(existing.created_at).getTime()
      ) {
        map.set(job.clip_id, job);
      }
    }
    return map;
  }, [jobs]);

  const connectHref = useMemo(
    () =>
      arcadeLoginURL(
        slug,
        window.location.pathname || `/a/${encodeURIComponent(slug)}`,
        "youtube",
      ),
    [slug],
  );

  const handleClipExtracted = useCallback(
    (clip: ClipItem, replacedID?: string) => {
      onClipsUpdated((prev) =>
        upsertByID(
          prev.filter((c) => c.id !== replacedID),
          clip,
        ),
      );
      setNewClipID(clip.id);
      window.requestAnimationFrame(() => {
        const row = document.getElementById(clipRowID(clip.id));
        // The list's filters can hide the row.
        (row ?? clipsSectionRef.current)?.scrollIntoView({
          behavior: scrollBehavior(),
          block: row ? "center" : "start",
        });
      });
    },
    [onClipsUpdated],
  );

  const handleUploadClip = useCallback(
    async (clip: ClipItem, settings: VideoSettings) => {
      onAlert("");
      setUploadingClipIDs((prev) => new Set(prev).add(clip.id));
      try {
        const { job } = await api.uploadClip(clip.id, settings);
        if (!mountedRef.current) return;
        if (job) {
          onJobsUpdated((prev) => upsertByID(prev, job));
        }
      } catch (err) {
        if (!mountedRef.current) return;
        if (
          err instanceof APIError &&
          (err.code === "reauth_required" || err.code === "youtube_not_connected")
        ) {
          // The way to reconnect is on the page behind the dialog.
          onNeedsReconnect();
          onAlert(err.message);
          return;
        }
        throw err;
      } finally {
        if (mountedRef.current) {
          setUploadingClipIDs((prev) => {
            const next = new Set(prev);
            next.delete(clip.id);
            return next;
          });
        }
      }
    },
    [api, onAlert, onJobsUpdated, onNeedsReconnect],
  );

  const handleDeleteClip = useCallback(
    async (clip: ClipItem) => {
      const title = clip.title || "this clip";
      const confirmed = await confirm({
        title: "Delete clip?",
        message: `Delete "${title}"?`,
        confirmLabel: "Delete clip",
      });
      if (!confirmed || !mountedRef.current) {
        return;
      }
      onAlert("");
      setDeletingClipIDs((prev) => new Set(prev).add(clip.id));
      try {
        await api.deleteClip(clip.id);
        if (!mountedRef.current) return;
        setActiveClipID((prev) => (prev === clip.id ? null : prev));
        onClipsUpdated((prev) => prev.filter((c) => c.id !== clip.id));
      } catch (err) {
        if (mountedRef.current) {
          onAlert(err instanceof Error ? err.message : "Failed to delete clip.");
        }
      } finally {
        if (mountedRef.current) {
          setDeletingClipIDs((prev) => {
            const next = new Set(prev);
            next.delete(clip.id);
            return next;
          });
        }
      }
    },
    [api, confirm, onAlert, onClipsUpdated],
  );

  const hasManyCabs = cabs.length > 1;
  // Why new songs are not saved, if they are not.
  const noticeMessage = !approved
    ? ""
    : !autoClipsAvailable
      ? "Automatic clips are not available here."
      : !access.auto_save
        ? "Automatic clips are turned off for you. Ask an arcade admin to turn them on."
        : !hasLinkedTag
          ? "Ask an arcade admin to link your game tag to get clips automatically."
          : "";

  const retentionText = clipRetentionText(cabs);
  const fullCabs = cabs
    .map((cab) => ({ cab, message: clipsFullMessage(cab, clips) }))
    .filter(({ message }) => message);

  const clipsSection =
    approved || sortedClips.length > 0 ? (
      <section ref={clipsSectionRef} className="space-y-3">
        <div className="flex items-end justify-between gap-3">
          <div className="min-w-0 space-y-0.5">
            <h2 className="text-base font-semibold text-ink">Clips</h2>
            {retentionText ? <p className="text-xs text-subtle">{retentionText}</p> : null}
          </div>
          {approved && cabs.length > 0 ? (
            <button
              type="button"
              onClick={() => setReport({})}
              className="-mr-2 min-h-11 shrink-0 rounded-md px-2 text-xs font-medium text-muted transition hover:text-ink hover:underline"
            >
              Report a problem
            </button>
          ) : null}
        </div>

        {fullCabs.map(({ cab, message }) => (
          <p
            key={cab.id}
            role="status"
            className="rounded-md border border-warn/35 bg-warn/10 px-3.5 py-2.5 text-xs text-warn-ink"
          >
            {hasManyCabs ? `${cab.name}: ` : ""}
            {message}
          </p>
        ))}

        {noticeMessage && sortedClips.length > 0 ? (
          <p className="rounded-md border border-border bg-surface/70 px-3.5 py-2.5 text-xs text-muted">
            {noticeMessage}
          </p>
        ) : null}

        {showClipFilterBar ? (
          <div className="space-y-2.5">
            <div className="relative">
              <input
                type="search"
                aria-label="Search clips"
                placeholder="Search by song, chart, or cab"
                value={clipFilter.query}
                onChange={(e) => updateClipFilter((prev) => ({ ...prev, query: e.target.value }))}
                className="min-h-11 w-full rounded-md border border-control bg-bg px-3.5 pr-12 text-base text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30 sm:min-h-9 sm:pr-10 sm:text-sm"
              />
              {clipFilter.query ? (
                <button
                  type="button"
                  aria-label="Clear clip search"
                  onClick={() => updateClipFilter((prev) => ({ ...prev, query: "" }))}
                  className="absolute inset-y-0 right-0 inline-flex min-w-11 items-center justify-center rounded-r-md text-sm font-semibold text-subtle transition hover:text-ink sm:min-w-9"
                >
                  ×
                </button>
              ) : null}
            </div>

            {showSourceFilter || showOutcomeFilter || showCabFilter || clipFilterActive ? (
              <div className="flex flex-wrap items-center gap-2">
                {showSourceFilter ? (
                  <Segmented
                    label="Filter clips by source"
                    value={clipFilter.source}
                    onChange={(source) => updateClipFilter((prev) => ({ ...prev, source }))}
                    options={[
                      { value: "all", label: "All" },
                      { value: "auto", label: "Auto" },
                      { value: "manual", label: "Manual" },
                    ]}
                  />
                ) : null}

                {showOutcomeFilter ? (
                  <Segmented
                    label="Filter clips by outcome"
                    value={clipFilter.outcome}
                    onChange={(outcome) => updateClipFilter((prev) => ({ ...prev, outcome }))}
                    options={[
                      { value: "all", label: "Any", title: "Any result" },
                      { value: "passed", label: "Passed" },
                      { value: "failed", label: "Failed" },
                    ]}
                  />
                ) : null}

                {showCabFilter ? (
                  <select
                    aria-label="Filter by cabinet"
                    value={clipFilter.cabID}
                    onChange={(e) =>
                      updateClipFilter((prev) => ({ ...prev, cabID: e.target.value }))
                    }
                    className="min-h-11 rounded-md border border-control bg-bg px-2.5 text-base text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30 sm:min-h-8 sm:text-sm"
                  >
                    <option value="">All cabs</option>
                    {cabs.map((cab) => (
                      <option key={cab.id} value={cab.id}>
                        {cab.name}
                      </option>
                    ))}
                  </select>
                ) : null}

                {clipFilterActive ? (
                  <div className="ml-auto flex flex-wrap items-center gap-2">
                    <span role="status" className="text-xs text-muted">
                      Showing {filteredClips.length} of {sortedClips.length}
                    </span>
                    <button
                      type="button"
                      onClick={resetClipFilter}
                      className="min-h-11 rounded-md border border-border-strong bg-elevated px-2.5 text-sm font-medium text-ink transition hover:bg-border sm:min-h-8"
                    >
                      Clear filters
                    </button>
                  </div>
                ) : null}
              </div>
            ) : null}
          </div>
        ) : null}

        {sortedClips.length === 0 ? (
          <div className="rounded-lg border border-border bg-surface px-5 py-8 text-center text-sm text-muted">
            {noticeMessage || "Songs you play show up here automatically."}
          </div>
        ) : filteredClips.length === 0 ? (
          <div className="rounded-lg border border-border bg-surface px-5 py-8 text-center">
            <p className="text-sm text-muted">No clips match your filters.</p>
            <button
              type="button"
              onClick={resetClipFilter}
              className="mt-3 inline-flex min-h-11 items-center justify-center rounded-md border border-border-strong bg-elevated px-4 text-sm font-medium text-ink transition hover:bg-border sm:min-h-9"
            >
              Clear filters
            </button>
          </div>
        ) : (
          <div>
            {/* One flat list, so that a clip keeps playing when its session changes around it. */}
            {sessions.flatMap((session) => {
              const sessionCabs = new Map(session.clips.map((c) => [c.cab_id, c.cab_name || c.cab_id]));
              return [
                <SessionHeader
                  key={`session-${session.clips.at(-1)?.id}`}
                  day={formatSessionDay(session.startMs, timezone)}
                  times={formatSessionTimes(session.startMs, session.endMs, timezone)}
                  clipCount={session.clips.length}
                  cabNames={hasManyCabs ? [...sessionCabs.values()] : []}
                  offlineCabs={[...sessionCabs]
                    .filter(([id]) => cabByID.get(id)?.online === false)
                    .map(([, name]) => name)}
                />,
                ...session.shown.map((clip) => {
                  const latestJob = latestJobByClipID.get(clip.id);
                  return (
                    <ClipRow
                      key={clip.id}
                      clip={clip}
                      timezone={timezone}
                      gameTags={ownTags}
                      showCabName={sessionCabs.size > 1}
                      cabOnline={cabByID.get(clip.cab_id)?.online ?? true}
                      latestJob={latestJob}
                      youtubeConnected={youtubeConnected}
                      needsReconnect={needsReconnect}
                      connectHref={connectHref}
                      youtubeDisabledHint={youtubeDisabledHint}
                      isOpen={activeClipID === clip.id}
                      isNew={newClipID === clip.id}
                      isUploadingToYT={uploadingClipIDs.has(clip.id)}
                      isDeleting={deletingClipIDs.has(clip.id)}
                      isRetryingJob={Boolean(latestJob && retryingJobIDs.has(latestJob.id))}
                      onToggle={(id) => setActiveClipID((prev) => (prev === id ? null : id))}
                      onUpload={setUploadClip}
                      onDelete={(c) => void handleDeleteClip(c)}
                      onReport={approved ? (c) => setReport({ clip: c }) : undefined}
                      onRetryJob={onRetryJob}
                    />
                  );
                }),
              ];
            })}
          </div>
        )}

        {hiddenClipCount > 0 ? (
          <button
            type="button"
            onClick={() => setVisibleClipCount(shownClipCount + CLIPS_PAGE_SIZE)}
            className="min-h-11 w-full rounded-md border border-border-strong bg-elevated px-4 text-sm font-semibold text-ink transition hover:bg-border"
          >
            Show more ({hiddenClipCount})
          </button>
        ) : null}
      </section>
    ) : null;

  return (
    <div className="space-y-6">
      {approved
        ? cabs
            .filter((cab) => cab.low_space)
            .map((cab) => (
              <LowSpaceBanner
                key={cab.id}
                cabName={cab.name}
                autoSavePaused={cab.auto_save_paused}
              >
                <p className="font-semibold">Please tell an arcade admin.</p>
              </LowSpaceBanner>
            ))
        : null}

      {approved ? null : (
        <AccessGate
          status={access.status}
          arcadeName={arcadeName}
          displayName={displayName}
          onJoin={onJoin}
          onRefresh={() => void onRefreshMe()}
        />
      )}

      {access.live_view_level !== "none" && (access.live_view_level || access.live_view) ? (
        <LiveView
          api={api}
          timezone={timezone}
          cabs={cabs}
          liveViewLevel={access.live_view_level ?? (access.live_view ? "full" : "none")}
          onClipExtracted={handleClipExtracted}
          onCabsUpdated={onCabsUpdated}
          onAlert={onAlert}
        />
      ) : null}

      {clipsSection}

      {confirmDialog}
      {uploadClip ? (
        <UploadDialog
          initial={{
            title: videoTitle(youtubeDefaults.title_template, uploadClip, { name: arcadeName, timezone }),
            description: youtubeDefaults.description,
            privacy: youtubeDefaults.privacy,
          }}
          onUpload={(settings) => handleUploadClip(uploadClip, settings)}
          onClose={() => setUploadClip(null)}
        />
      ) : null}
      {report ? (
        <ReportDialog
          api={api}
          timezone={timezone}
          cabs={cabs}
          clip={report.clip}
          onClose={() => setReport(null)}
        />
      ) : null}
    </div>
  );
}

/** A visit to the arcade, above its clips. */
function SessionHeader({
  day,
  times,
  clipCount,
  cabNames,
  offlineCabs,
}: {
  day: string;
  times: string;
  clipCount: number;
  cabNames: string[];
  offlineCabs: string[];
}) {
  const facts = [clipCount === 1 ? "1 clip" : `${clipCount} clips`, cabNames.join(", ")];
  return (
    <div className="flex flex-wrap items-baseline justify-between gap-x-4 pt-5 pb-2.5 first:pt-2">
      <h3 className="text-sm font-semibold text-ink">
        {day}
        <span className="ml-2 font-normal tabular-nums text-muted">{times}</span>
      </h3>
      <p className="text-xs text-subtle">{facts.filter(Boolean).join(" · ")}</p>
      {offlineCabs.length > 0 ? (
        <p role="status" className="w-full pt-1 text-xs text-warn-ink">
          {offlineCabs.join(" and ")} {offlineCabs.length === 1 ? "is" : "are"} offline. You can
          watch, download, and upload these clips once it is back.
        </p>
      ) : null}
    </div>
  );
}
