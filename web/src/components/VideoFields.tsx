import { useId } from "react";
import { PRIVACY_OPTIONS } from "../lib/youtube";
import type { VideoPrivacy, YouTubeDefaults } from "../types";
import { Field, inputClass } from "./admin/ui";

/** The description and visibility of a video, for one upload or as the player's defaults. */
export function VideoFields({
  value,
  onChange,
}: {
  value: YouTubeDefaults;
  onChange: (change: Partial<YouTubeDefaults>) => void;
}) {
  const privacyHintId = useId();
  return (
    <>
      <Field label="Description (optional)">
        <textarea
          rows={3}
          value={value.description}
          onChange={(e) => onChange({ description: e.target.value })}
          className={`${inputClass} py-2.5`}
        />
      </Field>

      <div className="space-y-1.5">
        <Field label="Visibility">
          <select
            value={value.privacy}
            aria-describedby={privacyHintId}
            onChange={(e) => onChange({ privacy: e.target.value as VideoPrivacy })}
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
          {PRIVACY_OPTIONS.find((o) => o.value === value.privacy)?.hint}
        </p>
      </div>
    </>
  );
}
