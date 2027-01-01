import { type FormEvent, useId, useState } from "react";
import { unknownPlaceholders } from "../lib/titleTemplate";
import type { YouTubeDefaults } from "../types";
import { Notice, plainButton, primaryButton } from "./admin/ui";
import { Modal } from "./Modal";
import { TitleTemplateField } from "./TitleTemplateField";
import { VideoFields } from "./VideoFields";

/** Lets a player choose what the upload dialog starts with. Mount it to open it. */
export function UploadDefaultsDialog({
  defaults,
  arcade,
  onSave,
  onClose,
}: {
  defaults: YouTubeDefaults;
  arcade: { name: string; timezone: string };
  /** The dialog stays open and shows the error if it rejects. */
  onSave: (defaults: YouTubeDefaults) => Promise<void>;
  onClose: () => void;
}) {
  const titleId = useId();
  const [draft, setDraft] = useState(defaults);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  const submit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (saving) return;
    setSaving(true);
    setError("");
    try {
      await onSave(draft);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not save your upload defaults.");
      setSaving(false);
    }
  };

  return (
    <Modal labelledBy={titleId} busy={saving} onClose={onClose}>
      <form onSubmit={(e) => void submit(e)} className="space-y-4 p-5 sm:p-6">
        <div className="space-y-1">
          <h2 id={titleId} className="text-base font-semibold text-ink">
            Upload defaults
          </h2>
          <p className="text-sm leading-relaxed text-muted">
            Your uploads from this arcade start with these. You can still change them for each clip.
          </p>
        </div>

        <TitleTemplateField
          value={draft.title_template}
          onChange={(title_template) => setDraft((prev) => ({ ...prev, title_template }))}
          arcade={arcade}
        />

        <VideoFields value={draft} onChange={(change) => setDraft((prev) => ({ ...prev, ...change }))} />

        {error ? (
          <div role="alert">
            <Notice tone="err">{error}</Notice>
          </div>
        ) : null}

        <div className="flex flex-wrap justify-end gap-2.5 pt-1">
          <button type="button" disabled={saving} onClick={onClose} className={plainButton}>
            Cancel
          </button>
          <button
            type="submit"
            disabled={saving || unknownPlaceholders(draft.title_template).length > 0}
            className={primaryButton}
          >
            {saving ? "Saving…" : "Save"}
          </button>
        </div>
      </form>
    </Modal>
  );
}
