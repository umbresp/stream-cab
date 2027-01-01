import { type FormEvent, useId, useState } from "react";
import {
  DEFAULT_VIDEO_DESCRIPTION,
  PRIVACY_OPTIONS,
  VIDEO_TITLE_MAX,
  type VideoSettings,
  videoTitleLength,
} from "../lib/youtube";
import type { ClipItem, VideoPrivacy } from "../types";
import { Field, inputClass, Notice, plainButton, primaryButton } from "./admin/ui";
import { Modal } from "./Modal";

/** Lets a player check a clip's title, description and visibility before it goes to YouTube. Mount it to open it. */
export function UploadDialog({
  clip,
  onUpload,
  onClose,
}: {
  clip: ClipItem;
  /** Starts the upload. The dialog stays open and shows the error if it rejects. */
  onUpload: (settings: VideoSettings) => Promise<void>;
  onClose: () => void;
}) {
  const titleId = useId();
  const titleCountId = useId();
  const privacyHintId = useId();
  const [title, setTitle] = useState(clip.title);
  const [description, setDescription] = useState(DEFAULT_VIDEO_DESCRIPTION);
  const [privacy, setPrivacy] = useState<VideoPrivacy>("unlisted");
  const [starting, setStarting] = useState(false);
  const [error, setError] = useState("");

  const titleLength = videoTitleLength(title);
  const titleTooLong = titleLength > VIDEO_TITLE_MAX;

  const submit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (starting) return;
    setStarting(true);
    setError("");
    try {
      // The server checks the title and description, and its errors show up here.
      await onUpload({ title, description, privacy });
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to start YouTube upload.");
      setStarting(false);
    }
  };

  return (
    // Closing it while the upload starts would hide an error.
    <Modal labelledBy={titleId} busy={starting} onClose={onClose}>
      <form onSubmit={(e) => void submit(e)} className="space-y-4 p-5 sm:p-6">
        <h2 id={titleId} className="text-base font-semibold text-ink">
          Upload to YouTube
        </h2>

        <div className="space-y-1.5">
          <Field label="Title">
            <input
              type="text"
              required
              value={title}
              aria-invalid={titleTooLong}
              aria-describedby={titleCountId}
              onChange={(e) => setTitle(e.target.value)}
              className={inputClass}
            />
          </Field>
          <p id={titleCountId} className={`text-xs ${titleTooLong ? "text-danger-ink" : "text-subtle"}`}>
            {titleLength} of {VIDEO_TITLE_MAX} characters
          </p>
        </div>

        <Field label="Description (optional)">
          <textarea
            rows={3}
            value={description}
            onChange={(e) => setDescription(e.target.value)}
            className={`${inputClass} py-2.5`}
          />
        </Field>

        <div className="space-y-1.5">
          <Field label="Visibility">
            <select
              value={privacy}
              aria-describedby={privacyHintId}
              onChange={(e) => setPrivacy(e.target.value as VideoPrivacy)}
              className={inputClass}
            >
              {PRIVACY_OPTIONS.map((o) => (
                <option key={o.value} value={o.value}>
                  {o.label}
                </option>
              ))}
            </select>
          </Field>
          <p id={privacyHintId} className="text-xs text-subtle">
            {PRIVACY_OPTIONS.find((o) => o.value === privacy)?.hint}
          </p>
        </div>

        {error ? (
          <div role="alert">
            <Notice tone="err">{error}</Notice>
          </div>
        ) : null}

        <div className="flex flex-wrap justify-end gap-2.5 pt-1">
          <button type="button" disabled={starting} onClick={onClose} className={plainButton}>
            Cancel
          </button>
          <button type="submit" disabled={starting || titleTooLong} className={primaryButton}>
            {starting ? "Starting…" : "Upload"}
          </button>
        </div>
      </form>
    </Modal>
  );
}
