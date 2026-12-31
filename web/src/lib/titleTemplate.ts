import type { ClipItem, ClipSong } from "../types";
import { gradeForScore } from "./hub";
import { VIDEO_TITLE_MAX } from "./youtube";

export const TITLE_PLACEHOLDERS = ["player", "song", "chart", "score", "grade", "plate", "date", "arcade", "cab"] as const;
type Placeholder = (typeof TITLE_PLACEHOLDERS)[number];

const PLACEHOLDER = /\{([^{}]*)\}/g;

function isPlaceholder(name: string): name is Placeholder {
  return (TITLE_PLACEHOLDERS as readonly string[]).includes(name);
}

/** The placeholders in a template that do not exist, such as "{sogn}". */
export function unknownPlaceholders(template: string): string[] {
  return [...template.matchAll(PLACEHOLDER)].filter(([, name]) => !isPlaceholder(name)).map(([whole]) => whole);
}

/** The day in the arcade's time zone, such as "2026-12-30". */
function day(iso: string, timeZone: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const opts = { year: "numeric", month: "2-digit", day: "2-digit" } as const;
  try {
    return new Intl.DateTimeFormat("en-CA", { ...opts, timeZone }).format(d);
  } catch {
    return new Intl.DateTimeFormat("en-CA", opts).format(d);
  }
}

/** Removes what missing values leave behind, such as "()" or a dash at the end. */
function tidy(title: string): string {
  return title
    .replace(/\(\s*\)|\[\s*\]/g, "")
    .replace(/\s+/g, " ")
    .replace(/^[\s\-–—|·:,]+|[\s\-–—|·:,]+$/g, "");
}

/**
 * Makes an upload's title from a player's template. Falls back to the clip's own title if there is no
 * template or the clip is not of one song.
 */
export function videoTitle(
  template: string,
  clip: Pick<ClipItem, "title" | "start_time" | "cab_name"> & { song?: ClipSong },
  arcade: { name: string; timezone: string },
): string {
  const { song } = clip;
  if (!template.trim() || !song) return clip.title;
  const values: Record<Placeholder, string> = {
    player: song.player ?? "",
    song: song.title ?? "",
    chart: song.chart ?? "",
    score: song.score ? `${Math.floor(song.score / 1000)}k` : "",
    grade: gradeForScore(song.score),
    plate: song.plate ? `${song.plate[0]}G` : "",
    date: day(clip.start_time, arcade.timezone),
    arcade: arcade.name,
    cab: clip.cab_name ?? "",
  };
  const fill = (songTitle: string) =>
    tidy(
      template.replace(PLACEHOLDER, (whole, name: string) => {
        if (!isPlaceholder(name)) return whole;
        // YouTube refuses angle brackets.
        return (name === "song" ? songTitle : values[name]).replace(/[<>]/g, "");
      }),
    );

  const title = fill(values.song);
  const excess = [...title].length - VIDEO_TITLE_MAX;
  if (excess <= 0) return title || clip.title;
  // Shorten the song's name rather than losing what comes after it.
  const shorter = fill([...values.song].slice(0, -excess).join("").trim());
  return [...shorter].slice(0, VIDEO_TITLE_MAX).join("");
}
