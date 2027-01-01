import { formatResultShort } from "../../lib/hub";
import type { TestDetectionResult } from "../../types";
import { ScoreText } from "../ScoreText";

function isSafeImageDataURL(url?: string): boolean {
  if (!url) return false;
  return url.startsWith("data:image/jpeg;base64,") || url.startsWith("data:image/png;base64,");
}

/** What a detection test read, on top of the frame that it read it from. */
export function DetectionResult({ result }: { result: TestDetectionResult }) {
  const regions = result.regions ?? [];
  const safeFrameURL = isSafeImageDataURL(result.frame_data_url) ? result.frame_data_url : undefined;
  const charts = (result.song?.players ?? [])
    .map((p) => [p.chart, formatResultShort(p.score, p.plate)].filter(Boolean).join(" "))
    .filter(Boolean);
  return (
    <div className="space-y-3 text-xs text-muted">
      {result.song && (result.song.title || charts.length > 0) ? (
        <p>
          Song: {result.song.title || "(no title)"}
          <ScoreText>{charts.length > 0 ? ` · ${charts.join(" / ")}` : ""}</ScoreText>
        </p>
      ) : null}
      {result.ignored_rivals?.length ? <p>Ignored rivals: {result.ignored_rivals.join(", ")}</p> : null}

      {safeFrameURL ? (
        <div className="space-y-1.5">
          <div className="relative overflow-hidden rounded-md border border-border bg-black">
            <img
              src={safeFrameURL}
              alt="The frame that this test read"
              className="block w-full"
            />
            {regions.map((reg, i) => (
              <div
                key={reg.key}
                title={`${reg.label}: ${reg.ocr_text || "(empty)"}`}
                className="absolute border border-fuchsia-400"
                style={{
                  left: `${(reg.x ?? 0) * 100}%`,
                  top: `${(reg.y ?? 0) * 100}%`,
                  width: `${(reg.w ?? 0) * 100}%`,
                  height: `${(reg.h ?? 0) * 100}%`,
                }}
              >
                <span className="absolute top-0 left-0 bg-fuchsia-600 px-1 text-[11px] leading-3.5 text-ink">
                  {i + 1}
                </span>
              </div>
            ))}
          </div>
          <a
            href={safeFrameURL}
            download="detection-frame.jpg"
            className="inline-flex min-h-8 pointer-coarse:min-h-11 items-center font-semibold text-accent hover:underline"
          >
            Save frame
          </a>
        </div>
      ) : null}

      {regions.length > 0 ? (
        <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
          {regions.map((reg, i) => (
            <div key={reg.key} className="space-y-1 rounded-md border border-border bg-bg/50 p-2">
              <div className="flex items-center justify-between gap-2">
                <span className="font-medium">
                  {i + 1}. {reg.label}
                </span>
                <code className="truncate font-mono text-ink">{reg.ocr_text || "(empty)"}</code>
              </div>
              {isSafeImageDataURL(reg.image_data_url) ? (
                <img
                  src={reg.image_data_url}
                  alt={reg.label}
                  className="w-full rounded border border-white/10 bg-black object-contain"
                />
              ) : null}
            </div>
          ))}
        </div>
      ) : null}
    </div>
  );
}
