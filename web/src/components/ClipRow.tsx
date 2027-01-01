import { type ReactNode, useEffect, useRef, useState } from "react";
import { clipPlayedMs } from "../lib/clipSessions";
import { formatClockTime, formatDuration, formatExpiresIn, splitSongClipTitle } from "../lib/hub";
import type { ClipItem, JobItem } from "../types";
import { ClipPlayer } from "./ClipPlayer";
import { HintButton } from "./HintButton";
import { MenuList } from "./MenuList";
import { ScoreText } from "./ScoreText";

const YOUTUBE_UNVERIFIED_LIMIT_SEC = 895;
/** Clips that are deleted sooner than this say so in the list. */
const EXPIRES_SOON_MS = 2 * 60 * 60_000;

export const clipRowID = (clipID: string) => `clip-${clipID}`;

export interface ClipRowProps {
  clip: ClipItem;
  timezone: string;
  /** The viewer's own game tags, which are left out of the heading. */
  gameTags: string[];
  /** Set when the session has clips from more than one cab. */
  showCabName: boolean;
  cabOnline?: boolean;
  latestJob?: JobItem;
  youtubeConnected: boolean;
  needsReconnect: boolean;
  connectHref: string;
  /** Set where YouTube cannot be used, to say why. */
  youtubeDisabledHint?: string;
  isOpen: boolean;
  /** Just saved by hand, so point it out. */
  isNew: boolean;
  isUploadingToYT: boolean;
  isDeleting: boolean;
  isRetryingJob: boolean;
  onToggle: (clipID: string) => void;
  onUpload: (clip: ClipItem) => void;
  onDelete: (clip: ClipItem) => void;
  /** Absent for players who cannot report problems. */
  onReport?: (clip: ClipItem) => void;
  onRetryJob: (jobID: string) => void;
}

const SMALL_BUTTON =
  "inline-flex min-h-9 pointer-coarse:min-h-11 items-center justify-center rounded-md border border-border-strong bg-elevated px-3 text-sm font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-50";
const MENU_ITEM =
  "flex min-h-11 w-full items-center rounded-sm px-3 text-left text-sm font-medium whitespace-nowrap transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-50";

function pendingLabel(clip: ClipItem): string {
  if (clip.status === "uploading") {
    return clip.size_bytes > 0
      ? `Uploading ${Math.min(99, Math.round((clip.bytes_uploaded / clip.size_bytes) * 100))}%`
      : "Uploading…";
  }
  return "Processing…";
}

/** One clip in the list. Opens in place to play. */
export function ClipRow({
  clip,
  timezone,
  gameTags,
  showCabName,
  cabOnline = true,
  latestJob,
  youtubeConnected,
  needsReconnect,
  connectHref,
  youtubeDisabledHint,
  isOpen,
  isNew,
  isUploadingToYT,
  isDeleting,
  isRetryingJob,
  onToggle,
  onUpload,
  onDelete,
  onReport,
  onRetryJob,
}: ClipRowProps) {
  const [thumbFailed, setThumbFailed] = useState(false);
  useEffect(() => {
    setThumbFailed(false);
  }, [clip.thumbnail_url]);

  const title = clip.title || "Untitled clip";
  const played = clip.auto_saved ? splitSongClipTitle(title, gameTags) : null;
  const isReady = clip.status === "ready";
  const isFailed = clip.status === "failed";
  const isPending = !isReady && !isFailed;
  const canPlay = isReady && Boolean(clip.video_url) && cabOnline;
  const thumb = clip.thumbnail_url && !thumbFailed ? clip.thumbnail_url : undefined;
  const duration = formatDuration(clip.duration_sec);

  const playedMs = clipPlayedMs(clip);
  const expires = isReady ? formatExpiresIn(clip.expires_at) : "";
  const expiresLabel = expires === "Expired" ? expires : expires && `Expires ${expires}`;
  const expiresSoon =
    Boolean(expires) && Date.parse(clip.expires_at) - Date.now() < EXPIRES_SOON_MS;

  const jobActive = latestJob?.status === "queued" || latestJob?.status === "uploading";
  const youtubeURL =
    latestJob?.status === "done" && latestJob.youtube_video_id
      ? `https://youtu.be/${encodeURIComponent(latestJob.youtube_video_id)}`
      : "";
  const mustConnect = !youtubeConnected || needsReconnect;
  const uploadBlocked = !cabOnline || isUploadingToYT || isDeleting;
  const tooLongForYouTube =
    isReady &&
    clip.duration_sec > YOUTUBE_UNVERIFIED_LIMIT_SEC &&
    !youtubeURL &&
    !youtubeDisabledHint;

  const summary = (
    <>
      <span className="relative block aspect-video w-28 shrink-0 overflow-hidden rounded-sm bg-elevated sm:w-32">
        {thumb ? (
          <img
            src={thumb}
            alt=""
            loading="lazy"
            decoding="async"
            onError={() => setThumbFailed(true)}
            className={`h-full w-full object-cover ${isPending || !cabOnline ? "brightness-50" : ""}`}
          />
        ) : null}
        {isPending ? (
          <span className="absolute inset-0 flex items-center justify-center" aria-hidden="true">
            <span className="h-5 w-5 animate-spin rounded-full border-2 border-white/30 border-t-accent" />
          </span>
        ) : isReady ? (
          <span className="absolute bottom-1 left-1 inline-flex h-6 items-center gap-1 rounded-xs bg-black/80 pr-1.5 pl-1 text-xs font-medium tabular-nums text-white transition-colors group-enabled:group-hover:bg-accent group-enabled:group-hover:text-on-accent">
            <svg className="h-3.5 w-3.5" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
              <path d={isOpen ? "M6 6h12v12H6z" : "M7 4v16l13-8z"} />
            </svg>
            {isOpen ? "Close" : duration || "Play"}
          </span>
        ) : null}
      </span>

      <span className="min-w-0 flex-1 sm:grid sm:grid-cols-[minmax(0,1fr)_3.5rem_8.5rem] sm:items-center sm:gap-x-4">
        <span className="block min-w-0">
          <span className="line-clamp-2 text-sm leading-snug font-semibold break-words text-ink sm:text-base">
            <ScoreText>{played?.song ?? title}</ScoreText>
          </span>
          {/* On phones the result goes under the song. Wider screens have columns for it. */}
          {played ? (
            <span className="mt-0.5 flex gap-2 text-sm font-medium tabular-nums text-ink sm:hidden">
              <span><ScoreText>{played.chart}</ScoreText></span>
              <span className="truncate"><ScoreText>{played.score}</ScoreText></span>
            </span>
          ) : null}
          <span className="mt-0.5 block truncate text-xs tabular-nums text-subtle">
            {[
              isPending
                ? pendingLabel(clip)
                : playedMs
                  ? formatClockTime(playedMs, timezone, false)
                  : "",
              showCabName ? clip.cab_name : "",
            ]
              .filter(Boolean)
              .join(" · ")}
            {expiresSoon ? <span className="text-warn-ink"> · {expiresLabel}</span> : null}
          </span>
        </span>
        <span className="hidden text-sm font-medium tabular-nums text-muted sm:block">
          <ScoreText>{played?.chart}</ScoreText>
        </span>
        <span className="hidden text-sm font-medium tabular-nums text-ink sm:block">
          <ScoreText>{played?.score}</ScoreText>
        </span>
      </span>
    </>
  );

  const summaryClass = "group flex min-w-0 flex-1 items-center gap-3 rounded-sm text-left sm:gap-4";
  const downloadButton = !clip.download_url ? null : cabOnline ? (
    // The server's own file name wins over this one.
    <a href={clip.download_url} download={`${title}.mp4`} className={SMALL_BUTTON}>
      Download
    </a>
  ) : (
    <button type="button" disabled className={SMALL_BUTTON}>
      Download
    </button>
  );

  return (
    <article
      id={clipRowID(clip.id)}
      className={`scroll-mt-4 border-t border-border py-2.5 transition-colors duration-700 ${
        isNew ? "bg-accent/15" : ""
      }`}
    >
      <div className="flex items-center gap-2 sm:gap-3">
        {isReady ? (
          <button
            type="button"
            disabled={!canPlay}
            aria-expanded={isOpen}
            aria-label={
              canPlay ? `${isOpen ? "Close" : "Play"} ${title}` : `${title} (cab offline)`
            }
            onClick={() => onToggle(clip.id)}
            className={`${summaryClass} disabled:cursor-not-allowed focus-visible:outline-2 focus-visible:outline-offset-4 focus-visible:outline-accent`}
          >
            {summary}
          </button>
        ) : (
          <div className={summaryClass}>{summary}</div>
        )}

        {/* Keeps its place in every row, so that the charts and scores line up. */}
        <span className="hidden sm:block">
          {isReady && !isOpen && clip.download_url ? (
            downloadButton
          ) : (
            <span aria-hidden="true" className={`${SMALL_BUTTON} invisible`}>
              Download
            </span>
          )}
        </span>

        <RowMenu>
          {(close) => (
            <>
              {isReady && cabOnline && clip.download_url ? (
                <a
                  role="menuitem"
                  tabIndex={-1}
                  href={clip.download_url}
                  download={`${title}.mp4`}
                  onClick={close}
                  className={`${MENU_ITEM} text-ink sm:hidden`}
                >
                  Download
                </a>
              ) : null}
              {!isReady || jobActive || youtubeDisabledHint ? null : youtubeURL ? (
                <a
                  role="menuitem"
                  tabIndex={-1}
                  href={youtubeURL}
                  target="_blank"
                  rel="noopener noreferrer"
                  onClick={close}
                  className={`${MENU_ITEM} text-ink`}
                >
                  Watch on YouTube
                </a>
              ) : mustConnect ? (
                <a
                  role="menuitem"
                  tabIndex={-1}
                  href={connectHref}
                  className={`${MENU_ITEM} text-ink`}
                >
                  Connect YouTube
                </a>
              ) : (
                <button
                  type="button"
                  role="menuitem"
                  tabIndex={-1}
                  disabled={uploadBlocked}
                  onClick={() => {
                    close();
                    onUpload(clip);
                  }}
                  className={`${MENU_ITEM} text-ink`}
                >
                  {isUploadingToYT ? "Starting…" : "Upload to YouTube"}
                </button>
              )}
              {onReport ? (
                <button
                  type="button"
                  role="menuitem"
                  tabIndex={-1}
                  onClick={() => {
                    close();
                    onReport(clip);
                  }}
                  className={`${MENU_ITEM} text-ink`}
                >
                  Report a problem
                </button>
              ) : null}
              <button
                type="button"
                role="menuitem"
                tabIndex={-1}
                disabled={isDeleting || isUploadingToYT}
                onClick={() => {
                  close();
                  onDelete(clip);
                }}
                className={`${MENU_ITEM} text-danger-ink`}
              >
                {isDeleting ? "Deleting…" : "Delete"}
              </button>
            </>
          )}
        </RowMenu>
      </div>

      {clip.status === "uploading" && clip.size_bytes > 0 ? (
        <Progress done={clip.bytes_uploaded} total={clip.size_bytes} />
      ) : null}

      {isFailed ? (
        <p className="mt-2 text-xs text-danger-ink">
          {clip.error_message || "This clip could not be saved."}
        </p>
      ) : null}

      {isReady && latestJob && jobActive ? (
        <div className="mt-2">
          <p className="text-xs tabular-nums text-muted">
            {latestJob.status === "uploading" && latestJob.bytes_total > 0
              ? `Uploading to YouTube · ${Math.min(99, Math.round((latestJob.bytes_uploaded / latestJob.bytes_total) * 100))}%`
              : "Waiting to upload to YouTube…"}
          </p>
          {latestJob.status === "uploading" && latestJob.bytes_total > 0 ? (
            <Progress done={latestJob.bytes_uploaded} total={latestJob.bytes_total} />
          ) : null}
        </div>
      ) : null}

      {isReady && latestJob?.status === "failed" ? (
        <UploadError
          job={latestJob}
          connectHref={connectHref}
          isRetrying={isRetryingJob}
          onRetry={onRetryJob}
        />
      ) : null}

      {isOpen && isReady && clip.video_url ? (
        <div className="mt-3 space-y-3 pb-1.5">
          <div className="overflow-hidden rounded-md">
            <ClipPlayer
              src={clip.video_url}
              title={title}
              poster={thumb}
              cabOnline={cabOnline}
              autoPlay
            />
          </div>
          <div className="flex flex-wrap items-center gap-2">
            {downloadButton}
            {jobActive ? null : youtubeURL ? (
              <a
                href={youtubeURL}
                target="_blank"
                rel="noopener noreferrer"
                className={SMALL_BUTTON}
              >
                Watch on YouTube
              </a>
            ) : youtubeDisabledHint ? (
              <HintButton label="Upload to YouTube" hint={youtubeDisabledHint} />
            ) : mustConnect ? (
              <a href={connectHref} className={SMALL_BUTTON}>
                Connect YouTube
              </a>
            ) : (
              <button
                type="button"
                disabled={uploadBlocked}
                onClick={() => onUpload(clip)}
                className={SMALL_BUTTON}
              >
                {isUploadingToYT ? "Starting…" : "Upload to YouTube"}
              </button>
            )}
            {expiresLabel ? (
              <span className="ml-auto text-xs tabular-nums text-subtle">{expiresLabel}</span>
            ) : null}
          </div>
        </div>
      ) : null}

      {tooLongForYouTube ? (
        <p className="mt-2 text-xs text-warn-ink">
          Over 15:00. YouTube only takes clips this long from{" "}
          <a
            href="https://www.youtube.com/verify"
            target="_blank"
            rel="noopener noreferrer"
            className="underline hover:text-ink"
          >
            verified channels
          </a>
          .
        </p>
      ) : null}
    </article>
  );
}

function Progress({ done, total }: { done: number; total: number }) {
  return (
    <div className="mt-2 h-1.5 w-full overflow-hidden rounded-full bg-elevated">
      <div
        className="h-full rounded-full bg-accent transition-[width] duration-300"
        style={{ width: `${Math.min(100, Math.round((done / total) * 100))}%` }}
      />
    </div>
  );
}

function UploadError({
  job,
  connectHref,
  isRetrying,
  onRetry,
}: {
  job: JobItem;
  connectHref: string;
  isRetrying: boolean;
  onRetry: (jobID: string) => void;
}) {
  const needsReauth = [
    "reauth_required",
    "youtube_not_connected",
    "authError",
    "forbidden",
  ].includes(job.error_code ?? "");
  return (
    <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-2">
      <p className="min-w-0 flex-1 basis-60 text-xs text-danger-ink">
        {job.error_message || "YouTube upload failed."}
      </p>
      {job.error_code === "videoTooLong" ? (
        <a
          href="https://www.youtube.com/verify"
          target="_blank"
          rel="noopener noreferrer"
          className={SMALL_BUTTON}
        >
          Verify channel
        </a>
      ) : null}
      {needsReauth ? (
        <a href={connectHref} className={SMALL_BUTTON}>
          Reconnect YouTube
        </a>
      ) : null}
      {job.can_retry ? (
        <button
          type="button"
          disabled={isRetrying}
          onClick={() => onRetry(job.id)}
          className={SMALL_BUTTON}
        >
          {isRetrying ? "Retrying…" : "Retry"}
        </button>
      ) : null}
    </div>
  );
}

function RowMenu({ children }: { children: (close: () => void) => ReactNode }) {
  const [open, setOpen] = useState(false);
  const rootRef = useRef<HTMLDivElement | null>(null);
  const buttonRef = useRef<HTMLButtonElement | null>(null);

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e: PointerEvent) => {
      if (!rootRef.current?.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", onPointerDown);
    return () => document.removeEventListener("pointerdown", onPointerDown);
  }, [open]);

  const close = (returnFocus = true) => {
    setOpen(false);
    if (returnFocus) buttonRef.current?.focus();
  };

  return (
    <div ref={rootRef} className="relative shrink-0">
      <button
        ref={buttonRef}
        type="button"
        aria-label="More options"
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen((prev) => !prev)}
        className="-mr-2 inline-flex h-11 w-11 items-center justify-center rounded-md text-muted transition hover:bg-elevated hover:text-ink"
      >
        <svg viewBox="0 0 20 20" fill="currentColor" aria-hidden="true" className="h-5 w-5">
          <circle cx="4" cy="10" r="1.6" />
          <circle cx="10" cy="10" r="1.6" />
          <circle cx="16" cy="10" r="1.6" />
        </svg>
      </button>
      {open ? (
        <MenuList
          label="More options"
          onClose={close}
          className="absolute top-full right-0 z-20 mt-1 min-w-44 rounded-md border border-border-strong bg-elevated p-1 shadow-float"
        >
          {children(() => close())}
        </MenuList>
      ) : null}
    </div>
  );
}
