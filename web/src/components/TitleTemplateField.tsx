import { useId, useRef } from "react";
import { TITLE_PLACEHOLDERS, unknownPlaceholders, videoTitle } from "../lib/titleTemplate";
import { Field, inputClass } from "./admin/ui";

const EXAMPLE_SONG = { title: "Gargoyle", player: "NOVA", chart: "S21", score: 946_500, plate: "ROUGH" };

/** How a player's upload titles are made, with an example of one. */
export function TitleTemplateField({
  value,
  onChange,
  arcade,
}: {
  value: string;
  onChange: (template: string) => void;
  arcade: { name: string; timezone: string };
}) {
  const inputRef = useRef<HTMLInputElement | null>(null);
  const hintId = useId();
  const unknown = unknownPlaceholders(value);
  const example = videoTitle(
    value,
    { title: "", start_time: new Date().toISOString(), cab_name: "Cab 1", song: EXAMPLE_SONG },
    arcade,
  );

  const insert = (name: string) => {
    const input = inputRef.current;
    const start = input?.selectionStart ?? value.length;
    const end = input?.selectionEnd ?? start;
    const before = value.slice(0, start);
    const text = `${before && !/[\s([]$/.test(before) ? " " : ""}{${name}}`;
    onChange(before + text + value.slice(end));
    // After React has put the new text in the box.
    requestAnimationFrame(() => {
      input?.focus();
      input?.setSelectionRange(start + text.length, start + text.length);
    });
  };

  return (
    <div className="space-y-2">
      <Field label="Title format (optional)">
        <input
          ref={inputRef}
          type="text"
          value={value}
          placeholder="Each clip's own title"
          aria-invalid={unknown.length > 0}
          aria-describedby={hintId}
          onChange={(e) => onChange(e.target.value)}
          className={inputClass}
        />
      </Field>
      <div role="group" aria-label="Add to the title format" className="flex flex-wrap gap-1.5">
        {TITLE_PLACEHOLDERS.map((name) => (
          <button
            key={name}
            type="button"
            onClick={() => insert(name)}
            className="inline-flex min-h-8 pointer-coarse:min-h-11 items-center rounded-md border border-border bg-bg px-2.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
          >
            {name}
          </button>
        ))}
      </div>
      <p id={hintId} aria-live="polite" className={`text-xs break-words ${unknown.length > 0 ? "text-danger-ink" : "text-subtle"}`}>
        {unknown.length > 0
          ? `There is no ${unknown.join(" or ")}. Use the buttons above.`
          : example
            ? `Example: ${example}`
            : "Tap what you want in your titles."}
      </p>
      {example ? (
        <p className="text-xs text-subtle">Clips that are not of one song keep their own title.</p>
      ) : null}
    </div>
  );
}
