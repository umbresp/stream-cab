import { describe, expect, it } from "vitest";
import { splitScoreText } from "./scoreText";

const toned = (text: string) =>
  splitScoreText(text)
    .filter((part) => part.tone)
    .map((part) => [part.text, part.tone]);

describe("splitScoreText", () => {
  it("colors charts by singles, doubles, or co-op", () => {
    expect(toned("Gargoyle S21 / D24 / CO-OP")).toEqual([
      ["S21", "singles"],
      ["D24", "doubles"],
      ["CO-OP", "coop"],
    ]);
  });

  it("colors a plate, short or in full", () => {
    for (const [name, tone] of [
      ["ROUGH", "bronze"],
      ["FAIR", "bronze"],
      ["TALENTED", "silver"],
      ["MARVELOUS", "silver"],
      ["SUPERB", "gold"],
      ["EXTREME", "gold"],
      ["ULTIMATE", "blue"],
      ["PERFECT", "blue"],
    ]) {
      expect(toned(`${name[0]}G · ${name} GAME`)).toEqual([
        [`${name[0]}G`, tone],
        [`${name} GAME`, tone],
      ]);
    }
  });

  it("colors a score with its grade", () => {
    for (const [text, tone] of [
      ["450k F", "bronze"],
      ["946k AA+", "bronze"],
      ["950k AAA", "silver"],
      ["968k AAA+", "silver"],
      ["970k S", "gold"],
      ["985k SS+", "gold"],
      ["990k SSS", "blue"],
      ["999,500 SSS+", "blue"],
      ["PG", "blue"],
    ]) {
      expect(toned(text)).toEqual([[text, tone]]);
    }
  });

  it("colors a score and its plate separately", () => {
    expect(toned("953k AAA FG")).toEqual([
      ["953k AAA", "silver"],
      ["FG", "bronze"],
    ]);
  });

  it("keeps all of the text, and leaves look-alikes plain", () => {
    const text = "DUEL 2006 A Song S2nd Failed";
    expect(splitScoreText(text)).toEqual([{ text }]);
  });
});
