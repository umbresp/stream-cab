import { type FormEvent, useId, useLayoutEffect, useRef, useState } from "react";
import type { ArcadeAPI } from "../lib/api";
import { formatRecordedAt } from "../lib/hub";
import { fromWallTime, toWallTime } from "../lib/wallTime";
import type { CabView, ClipItem, CreateReportResponse, ReportProblem } from "../types";
import { CopyButton, Field, inputClass, Notice, plainButton, primaryButton } from "./admin/ui";
import { Modal } from "./Modal";
import { ScoreText } from "./ScoreText";

const NOTE_MAX = 500;
/** Reports can only be about times that logs still cover. */
const MAX_AGE_MS = 14 * 24 * 60 * 60_000;

type Problems = [ReportProblem, string][];

const CAB_PROBLEMS: Problems = [
  ["missing_clip", "A song I played was not saved"],
  ["bad_video", "Live view was missing or looked wrong"],
  ["other", "Something else"],
];
const READY_CLIP_PROBLEMS: Problems = [
  ["wrong_song", "It shows the wrong song"],
  ["cut_short", "It starts late or ends early"],
  ["wrong_player", "It is not my play"],
  ["bad_video", "The picture or sound is broken"],
  ["wont_play", "It does not play or download"],
  ["upload_failed", "It does not upload to YouTube"],
  ["other", "Something else"],
];
const UNFINISHED_CLIP_PROBLEMS: Problems = [
  ["missing_clip", "It was never saved"],
  ["other", "Something else"],
];

function problemsFor(clip: ClipItem | undefined): Problems {
  if (!clip) return CAB_PROBLEMS;
  return clip.status === "ready" ? READY_CLIP_PROBLEMS : UNFINISHED_CLIP_PROBLEMS;
}

/**
 * Lets a player report a problem with a clip or, without one, with a cab. Mount it to open it.
 * The player gets a short code to pass on.
 */
export function ReportDialog({
  api,
  timezone,
  cabs,
  clip,
  onClose,
}: {
  api: ArcadeAPI;
  timezone: string;
  cabs: CabView[];
  clip?: ClipItem;
  onClose: () => void;
}) {
  const resultRef = useRef<HTMLHeadingElement | null>(null);
  const titleId = useId();
  const noteHintId = useId();
  const timeHintId = useId();
  const [openedAt] = useState(() => Date.now());
  const [problem, setProblem] = useState<ReportProblem | "">("");
  const [cabID, setCabID] = useState(cabs.length === 1 ? cabs[0].id : "");
  const [time, setTime] = useState(() => toWallTime(openedAt, timezone));
  const [note, setNote] = useState("");
  const [sending, setSending] = useState(false);
  const [error, setError] = useState("");
  const [report, setReport] = useState<CreateReportResponse | null>(null);

  useLayoutEffect(() => {
    if (report) resultRef.current?.focus();
  }, [report]);

  const submit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (sending || !problem) return;
    const at = fromWallTime(time, timezone);
    if (!clip && at === null) {
      setError("Choose when you played.");
      return;
    }
    setSending(true);
    setError("");
    try {
      setReport(
        await api.createReport({
          problem,
          note: note.trim(),
          ...(clip
            ? { clip_id: clip.id }
            : { cab_id: cabID, time: new Date(at ?? openedAt).toISOString() }),
        }),
      );
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not save the report. Try again.");
    } finally {
      setSending(false);
    }
  };

  const recordedAt = clip ? formatRecordedAt(clip.start_time, timezone) : "";

  return (
    // The code would be lost if the dialog closed while it is on its way.
    <Modal labelledBy={titleId} busy={sending} onClose={onClose}>
      {report ? (
        <div className="space-y-4 p-5 sm:p-6">
          <div className="space-y-2">
            <h2
              id={titleId}
              ref={resultRef}
              tabIndex={-1}
              className="text-base font-semibold text-ink outline-none"
            >
              Report saved
            </h2>
            <p className="text-sm leading-relaxed text-muted">
              Send this code to the person who runs Stream Cab. It lets them look up what happened.
            </p>
          </div>
          <p className="rounded-md border border-border bg-bg px-3 py-3 text-center font-mono text-xl font-semibold tracking-wider text-ink select-all">
            {report.code}
          </p>
          <p className="text-xs text-subtle">
            The report is deleted on {formatRecordedAt(report.expires_at, timezone)}.
          </p>
          <div className="flex flex-wrap justify-end gap-2.5">
            <button type="button" onClick={onClose} className={plainButton}>
              Close
            </button>
            <CopyButton text={report.code} label="Copy code" />
            <ShareButton text={`Stream Cab problem report: ${report.code}`} />
          </div>
        </div>
      ) : (
        <form onSubmit={(e) => void submit(e)} className="space-y-4 p-5 sm:p-6">
          <div className="space-y-1">
            <h2 id={titleId} className="text-base font-semibold text-ink">
              Report a problem
            </h2>
            {clip ? (
              <p className="text-xs break-words text-muted">
                <ScoreText>{[clip.title || "Untitled clip", recordedAt].filter(Boolean).join(" · ")}</ScoreText>
              </p>
            ) : null}
          </div>

          <Field label="What went wrong?">
            <select
              required
              value={problem}
              onChange={(e) => setProblem(e.target.value as ReportProblem)}
              className={inputClass}
            >
              <option value="" disabled>
                Choose one
              </option>
              {problemsFor(clip).map(([value, label]) => (
                <option key={value} value={value}>
                  {label}
                </option>
              ))}
            </select>
          </Field>

          {clip ? null : (
            <>
              {cabs.length > 1 ? (
                <Field label="Which cab?">
                  <select
                    required
                    value={cabID}
                    onChange={(e) => setCabID(e.target.value)}
                    className={inputClass}
                  >
                    <option value="" disabled>
                      Choose one
                    </option>
                    {cabs.map((cab) => (
                      <option key={cab.id} value={cab.id}>
                        {cab.name}
                      </option>
                    ))}
                  </select>
                </Field>
              ) : null}
              <div className="space-y-1.5">
                <Field label="About when did you play?">
                  <input
                    type="datetime-local"
                    required
                    value={time}
                    min={toWallTime(openedAt - MAX_AGE_MS, timezone)}
                    max={toWallTime(openedAt, timezone)}
                    aria-describedby={timeHintId}
                    onChange={(e) => setTime(e.target.value)}
                    className={inputClass}
                  />
                </Field>
                <p id={timeHintId} className="text-xs text-subtle">
                  In the arcade's local time. Within half an hour is close enough.
                </p>
              </div>
            </>
          )}

          <div className="space-y-1.5">
            <Field label="What happened? (optional)">
              <textarea
                rows={3}
                maxLength={NOTE_MAX}
                value={note}
                aria-describedby={noteHintId}
                onChange={(e) => setNote(e.target.value)}
                className={`${inputClass} py-2.5`}
              />
            </Field>
            <p id={noteHintId} className="text-xs text-subtle">
              Leave out names and other personal details.
            </p>
          </div>

          {error ? (
            <div role="alert">
              <Notice tone="err">{error}</Notice>
            </div>
          ) : null}

          <div className="flex flex-wrap justify-end gap-2.5 pt-1">
            <button type="button" disabled={sending} onClick={onClose} className={plainButton}>
              Cancel
            </button>
            <button type="submit" disabled={sending} className={primaryButton}>
              {sending ? "Saving…" : "Get a report code"}
            </button>
          </div>
        </form>
      )}
    </Modal>
  );
}

/** Opens the device's share menu, where there is one. */
function ShareButton({ text }: { text: string }) {
  if (typeof navigator.share !== "function") return null;
  return (
    <button
      type="button"
      className={primaryButton}
      // Closing the share menu also counts as an error. The code stays on screen either way.
      onClick={() => void navigator.share({ text }).catch(() => {})}
    >
      Share
    </button>
  );
}
