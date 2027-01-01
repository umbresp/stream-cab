export type ScoreTone = "singles" | "doubles" | "coop" | "bronze" | "silver" | "gold" | "blue";

export interface ScoreTextPart {
  text: string;
  tone?: ScoreTone;
}

// A chart ("S24" or "CO-OP"), a score with its grade ("946k AA+" or "946,500 AA+"), or a plate ("RG" or
// "ROUGH GAME"). "PG" is both the plate and the short form of a perfect game. A number without a grade after it stays plain, as it may be part of a song title.
const TOKEN =
  /(?<![\w+])(?:[SD]\d{1,2}|CO-OP|[RFTMSEUP]G|(?:ROUGH|FAIR|TALENTED|MARVELOUS|SUPERB|EXTREME|ULTIMATE|PERFECT) GAME|(?:\d{1,3}k|\d{1,3}(?:[,.\u00a0\u202f ]\d{2,3})+) (SSS\+?|SS\+?|S\+?|A{1,3}\+?|[BCDF]))(?![\w+])/g;

const PLATE_TONES: Record<string, ScoreTone> = {
  R: "bronze",
  F: "bronze",
  T: "silver",
  M: "silver",
  S: "gold",
  E: "gold",
  U: "blue",
  P: "blue",
};

function toneFor(token: string, grade: string | undefined): ScoreTone {
  if (grade) {
    if (grade.startsWith("SSS")) return "blue";
    if (grade.startsWith("S")) return "gold";
    return grade.startsWith("AAA") ? "silver" : "bronze";
  }
  if (token === "CO-OP") return "coop";
  if (/^[SD]\d/.test(token)) return token.startsWith("S") ? "singles" : "doubles";
  // Both forms of a plate start with the letter that names it.
  return PLATE_TONES[token[0]];
}

/** Splits text into plain parts and the parts that the game shows in a color. */
export function splitScoreText(text: string): ScoreTextPart[] {
  const parts: ScoreTextPart[] = [];
  let end = 0;
  for (const match of text.matchAll(TOKEN)) {
    if (match.index > end) parts.push({ text: text.slice(end, match.index) });
    parts.push({ text: match[0], tone: toneFor(match[0], match[1]) });
    end = match.index + match[0].length;
  }
  if (end < text.length) parts.push({ text: text.slice(end) });
  return parts;
}
