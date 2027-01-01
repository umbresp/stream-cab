import { useId, useMemo, useState } from "react";
import { formatBytes, formatDuration } from "../lib/hub";
import { privacyChangedNote, privacyLabel, uploadedPrivacy } from "../lib/youtube";
import type { JobItem } from "../types";
import { ScoreText } from "./ScoreText";

export interface PastUploadsProps {
  jobs: JobItem[];
  connectHref: string;
  retryingJobIDs: Set<string>;
  archivingJobIDs: Set<string>;
  archivingAllJobs: boolean;
  onRetryJob: (jobID: string) => void;
  onSetJobArchived: (jobID: string, archived: boolean) => void;
  onArchiveAllJobs: () => void;
}

function jobBadge(job: JobItem): { label: string; className: string } {
  switch (job.status) {
    case "queued":
      return { label: "Queued", className: "border-border-strong bg-elevated text-muted" };
    case "uploading": {
      const pct =
        job.bytes_total > 0
          ? ` ${Math.min(99, Math.round((job.bytes_uploaded / job.bytes_total) * 100))}%`
          : "";
      return {
        label: `Uploading${pct}`,
        className: "border-border-strong bg-elevated text-ink",
      };
    }
    case "done":
      return { label: privacyLabel(uploadedPrivacy(job)), className: "border-ok/35 bg-ok/15 text-ok-ink" };
    case "failed":
      return { label: "Failed", className: "border-danger/35 bg-danger/15 text-danger-ink" };
    default:
      return { label: job.status, className: "border-border-strong bg-elevated text-muted" };
  }
}

export function PastUploads({
  jobs,
  connectHref,
  retryingJobIDs,
  archivingJobIDs,
  archivingAllJobs,
  onRetryJob,
  onSetJobArchived,
  onArchiveAllJobs,
}: PastUploadsProps) {
  const [open, setOpen] = useState(false);
  const [showArchivedJobs, setShowArchivedJobs] = useState(false);
  const panelId = useId();

  const sortedJobs = useMemo(
    () =>
      jobs.toSorted((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime()),
    [jobs],
  );
  const activeJobs = useMemo(() => sortedJobs.filter((j) => !j.archived), [sortedJobs]);
  const archivedJobs = useMemo(() => sortedJobs.filter((j) => Boolean(j.archived)), [sortedJobs]);
  const archivableCount = activeJobs.filter((j) => j.status === "done").length;

  const renderJobRow = (job: JobItem, muted = false) => {
    const badge = jobBadge(job);
    const privacyNote = privacyChangedNote(job);
    const isActive = job.status === "queued" || job.status === "uploading";
    const pct =
      job.bytes_total > 0
        ? Math.min(99, Math.round((job.bytes_uploaded / job.bytes_total) * 100))
        : 0;
    const meta = [
      job.cab_name || "",
      job.duration_sec > 0 ? formatDuration(job.duration_sec) : "",
      job.bytes_total > 0 ? formatBytes(job.bytes_total) : "",
    ]
      .filter(Boolean)
      .join(" · ");
    const needsReauth =
      job.error_code === "reauth_required" ||
      job.error_code === "youtube_not_connected" ||
      job.error_code === "authError" ||
      job.error_code === "forbidden";
    const tooLong = job.error_code === "videoTooLong";
    const isRetrying = Boolean(retryingJobIDs.has(job.id));
    const isArchiving = Boolean(archivingJobIDs.has(job.id)) || archivingAllJobs;

    return (
      <div
        key={job.id}
        className={`rounded-md border border-border bg-bg/70 p-3 ${muted ? "opacity-75" : ""}`}
      >
        <div className="flex items-start justify-between gap-2">
          <div className="min-w-0">
            <div className="truncate text-sm font-medium text-ink"><ScoreText>{job.title}</ScoreText></div>
            {meta ? <div className="mt-0.5 text-xs tabular-nums text-muted">{meta}</div> : null}
          </div>
          <span
            className={`shrink-0 rounded-sm border px-2 py-0.5 text-xs font-medium tabular-nums ${badge.className}`}
          >
            {badge.label}
          </span>
        </div>

        {isActive ? (
          <div className="mt-2 h-1.5 w-full overflow-hidden rounded-full bg-elevated">
            {job.status === "uploading" && job.bytes_total > 0 ? (
              <div
                className="h-full rounded-full bg-accent transition-all duration-300"
                style={{ width: `${pct}%` }}
              />
            ) : (
              <div className="h-full w-2/5 rounded-full bg-subtle" />
            )}
          </div>
        ) : null}

        {privacyNote ? <p className="mt-2 text-xs text-warn-ink">{privacyNote}</p> : null}

        {job.status === "done" && job.youtube_video_id ? (
          <div className="mt-2 flex flex-wrap items-center gap-1.5">
            <a
              href={`https://youtu.be/${encodeURIComponent(job.youtube_video_id)}`}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex min-h-9 pointer-coarse:min-h-11 items-center rounded-md border border-border-strong bg-elevated px-2.5 text-xs font-medium text-ink transition hover:bg-border"
            >
              Watch
            </a>
            <a
              href={`https://studio.youtube.com/video/${encodeURIComponent(job.youtube_video_id)}/edit`}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex min-h-9 pointer-coarse:min-h-11 items-center rounded-md border border-border-strong bg-elevated px-2.5 text-xs font-medium text-ink transition hover:bg-border"
            >
              Edit in Studio
            </a>
            <button
              type="button"
              disabled={isArchiving}
              onClick={() => onSetJobArchived(job.id, !job.archived)}
              className="ml-auto inline-flex min-h-9 pointer-coarse:min-h-11 items-center rounded-md border border-border bg-surface px-2.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
            >
              {archivingJobIDs.has(job.id)
                ? job.archived
                  ? "Restoring…"
                  : "Archiving…"
                : job.archived
                  ? "Unarchive"
                  : "Archive"}
            </button>
          </div>
        ) : null}

        {job.status === "failed" ? (
          <div className="mt-2 space-y-2">
            <p className="text-xs text-danger-ink">{job.error_message || "Upload failed."}</p>
            <div className="flex flex-wrap gap-1.5">
              {tooLong ? (
                <a
                  href="https://www.youtube.com/verify"
                  target="_blank"
                  rel="noopener noreferrer"
                  className="inline-flex min-h-9 pointer-coarse:min-h-11 items-center rounded-md border border-warn/40 bg-warn/15 px-2.5 text-sm font-medium text-warn-ink transition hover:bg-warn/25"
                >
                  Verify channel
                </a>
              ) : null}
              {needsReauth && connectHref ? (
                <a
                  href={connectHref}
                  className="inline-flex min-h-9 pointer-coarse:min-h-11 items-center rounded-md bg-accent px-2.5 text-sm font-medium text-on-accent transition hover:bg-accent-hover"
                >
                  Reconnect YouTube
                </a>
              ) : null}
              {job.can_retry ? (
                <button
                  type="button"
                  disabled={isRetrying}
                  onClick={() => onRetryJob(job.id)}
                  className="inline-flex min-h-9 pointer-coarse:min-h-11 items-center rounded-md border border-border-strong bg-elevated px-2.5 text-sm font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {isRetrying ? "Retrying…" : "Retry"}
                </button>
              ) : null}
            </div>
          </div>
        ) : null}
      </div>
    );
  };

  if (sortedJobs.length === 0) return null;

  return (
    <section className="mt-6 rounded-lg border border-border bg-surface">
      <h2>
        <button
          type="button"
          aria-expanded={open}
          aria-controls={open ? panelId : undefined}
          onClick={() => setOpen((prev) => !prev)}
          className={`flex min-h-14 w-full items-center justify-between gap-3 px-4 py-3 text-left transition hover:bg-elevated/60 sm:px-5 ${
            open ? "rounded-t-lg" : "rounded-lg"
          }`}
        >
          <span className="text-base font-semibold text-ink">
            Past uploads{" "}
            <span className="text-sm font-normal text-muted">({sortedJobs.length})</span>
          </span>
          <svg
            viewBox="0 0 20 20"
            fill="currentColor"
            aria-hidden="true"
            className={`h-5 w-5 shrink-0 text-muted transition-transform duration-200 ${
              open ? "rotate-180" : ""
            }`}
          >
            <path
              fillRule="evenodd"
              d="M5.22 8.22a.75.75 0 0 1 1.06 0L10 11.94l3.72-3.72a.75.75 0 1 1 1.06 1.06l-4.25 4.25a.75.75 0 0 1-1.06 0L5.22 9.28a.75.75 0 0 1 0-1.06Z"
              clipRule="evenodd"
            />
          </svg>
        </button>
      </h2>

      {open ? (
        <div id={panelId} className="space-y-2 px-4 pt-1 pb-4 sm:px-5 sm:pb-5">
          {archivableCount > 0 ? (
            <div className="flex justify-end">
              <button
                type="button"
                disabled={archivingAllJobs}
                onClick={onArchiveAllJobs}
                className="inline-flex min-h-9 pointer-coarse:min-h-11 items-center rounded-md border border-border bg-bg px-2.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
              >
                {archivingAllJobs ? "Archiving…" : "Archive all"}
              </button>
            </div>
          ) : null}

          {activeJobs.map((job) => renderJobRow(job))}

          {archivedJobs.length > 0 ? (
            <div className="pt-1">
              <button
                type="button"
                aria-expanded={showArchivedJobs}
                onClick={() => setShowArchivedJobs((prev) => !prev)}
                className="inline-flex min-h-10 pointer-coarse:min-h-11 items-center gap-1.5 rounded-md px-2 text-xs font-medium text-muted transition hover:bg-elevated hover:text-ink"
              >
                <svg
                  viewBox="0 0 20 20"
                  fill="currentColor"
                  aria-hidden="true"
                  className={`h-3.5 w-3.5 transition-transform ${
                    showArchivedJobs ? "rotate-90" : ""
                  }`}
                >
                  <path
                    fillRule="evenodd"
                    d="M7.21 14.77a.75.75 0 0 1 .02-1.06L11.168 10 7.23 6.29a.75.75 0 1 1 1.04-1.08l4.5 4.25a.75.75 0 0 1 0 1.08l-4.5 4.25a.75.75 0 0 1-1.06-.02Z"
                    clipRule="evenodd"
                  />
                </svg>
                <span>Archived ({archivedJobs.length})</span>
              </button>

              {showArchivedJobs ? (
                <div className="mt-2 space-y-2">
                  {archivedJobs.map((job) => renderJobRow(job, true))}
                </div>
              ) : null}
            </div>
          ) : null}
        </div>
      ) : null}
    </section>
  );
}
