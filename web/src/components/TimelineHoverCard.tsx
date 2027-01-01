import { useLayoutEffect, useRef, useState } from "react";
import type { SegmentAnchor } from "./useSegmentAnchor";
import { ScoreText } from "./ScoreText";

export interface TimelineHoverCardProps {
  /** What the card points at, within the same positioned parent. */
  anchor: SegmentAnchor;
  containerWidth: number;
  title: string;
  badge?: string;
  subtitle?: string;
  detail?: string;
  dotClass?: string;
  /** Stands out like the ring around a picked segment. */
  picked?: boolean;
  onDismiss?: () => void;
}

/** Room for the arrow and the ring around a picked segment. */
const GAP_PX = 8;

export function TimelineHoverCard({
  anchor,
  containerWidth,
  title,
  badge,
  subtitle,
  detail,
  dotClass,
  picked = false,
  onDismiss,
}: TimelineHoverCardProps) {
  const ref = useRef<HTMLDivElement | null>(null);
  const [width, setWidth] = useState(0);
  useLayoutEffect(() => {
    setWidth(ref.current?.offsetWidth ?? 0);
  });

  // The card stays inside the container, and its arrow stays on the segment.
  const left = Math.max(0, Math.min(anchor.x - width / 2, containerWidth - width));
  const arrowLeft = Math.max(10, Math.min(anchor.x - left, width - 10));
  const tone = picked ? "border-ink bg-ink text-bg" : "border-border-strong bg-elevated text-ink";
  // A picked card is light, so the game's colors need darker shades.
  const darkerColors = picked
    ? "[--color-singles:#b91c1c] [--color-doubles:#166534] [--color-coop:#716300] [--color-grade-bronze:#8a4b1f] [--color-grade-silver:#475569] [--color-grade-gold:#855300] [--color-grade-blue:#0369a1]"
    : "";
  const quiet = picked ? "" : "text-muted";

  return (
    <div
      ref={ref}
      role={picked ? undefined : "status"}
      aria-hidden={picked || undefined}
      className={`pointer-events-none absolute z-30 w-max max-w-full -translate-y-full rounded-md border px-2.5 text-xs shadow-float ${tone} ${darkerColors} ${
        subtitle ? "py-1.5" : "py-1"
      }`}
      style={{ left: `${left}px`, top: `${anchor.y - GAP_PX}px` }}
    >
      <span
        aria-hidden="true"
        className={`absolute -bottom-[5px] h-2 w-2 -translate-x-1/2 rotate-45 border-r border-b ${tone}`}
        style={{ left: `${arrowLeft}px` }}
      />
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="flex items-center gap-1.5">
            {dotClass ? (
              <span className={`h-2 w-2 shrink-0 rounded-xs ${dotClass}`} aria-hidden="true" />
            ) : null}
            <span className="truncate font-semibold"><ScoreText>{title}</ScoreText></span>
            {badge ? (
              <span className={`shrink-0 text-[11px] font-medium ${quiet}`}>{badge}</span>
            ) : null}
          </div>
          {subtitle ? (
            <div className={`mt-0.5 whitespace-nowrap text-[11px] tabular-nums ${quiet}`}>
              {subtitle}
            </div>
          ) : null}
          {detail ? (
            <div className={`mt-0.5 max-w-[260px] truncate text-[11px] ${quiet}`}><ScoreText>{detail}</ScoreText></div>
          ) : null}
        </div>
        {onDismiss ? (
          <button
            type="button"
            aria-label="Close details"
            onClick={onDismiss}
            className="pointer-events-auto inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-sm text-xs text-muted transition hover:bg-border hover:text-ink"
          >
            ×
          </button>
        ) : null}
      </div>
    </div>
  );
}
