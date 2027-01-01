import { splitScoreText, type ScoreTone } from "../lib/scoreText";

const TONE_CLASS: Record<ScoreTone, string> = {
  singles: "text-singles",
  doubles: "text-doubles",
  coop: "text-coop",
  bronze: "text-grade-bronze",
  silver: "text-grade-silver",
  gold: "text-grade-gold",
  blue: "text-grade-blue",
};

/** Text with its charts, scores, and grades in the game's colors. */
export function ScoreText({ children }: { children: string | undefined }) {
  return splitScoreText(children ?? "").map((part, i) =>
    part.tone ? (
      <span key={i} className={TONE_CLASS[part.tone]}>
        {part.text}
      </span>
    ) : (
      part.text
    ),
  );
}
