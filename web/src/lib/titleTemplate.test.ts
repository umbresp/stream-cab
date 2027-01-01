import { describe, expect, it } from "vitest";
import type { ClipSong } from "../types";
import { unknownPlaceholders, videoTitle } from "./titleTemplate";

const arcade = { name: "Test Arcade", timezone: "America/New_York" };
const full: ClipSong = { title: "Gargoyle", player: "NOVA", chart: "S21", score: 946_500, plate: "ROUGH" };
const title = (template: string, song: ClipSong | undefined = full) =>
  videoTitle(template, { title: "Own title", start_time: "2026-12-30T03:30:00Z", cab_name: "Cab 1", song }, arcade);

describe("videoTitle", () => {
  it("fills in every placeholder, with the day at the arcade", () => {
    expect(title("{player} | {song} {chart} | {score} {grade} {plate} | {date} | {arcade}, {cab}")).toBe(
      "NOVA | Gargoyle S21 | 946k AA+ RG | 2026-12-29 | Test Arcade, Cab 1",
    );
  });

  it("keeps the clip's own title without a template or a song", () => {
    expect(title(" ")).toBe("Own title");
    expect(videoTitle("{song}", { title: "Own title", start_time: "", song: undefined }, arcade)).toBe("Own title");
    expect(title("{plate}", { title: "Gargoyle" })).toBe("Own title");
  });

  it("leaves no gaps where something could not be read", () => {
    expect(title("{song} ({chart}) - {score}", { title: "Gargoyle" })).toBe("Gargoyle");
    expect(title("{player} - {song}", { title: "Gargoyle" })).toBe("Gargoyle");
  });

  it("makes titles that YouTube accepts", () => {
    expect(title("{song}!", { title: "a <3 b" })).toBe("a 3 b!");
    const long = title("{song} {chart}", { title: "♪".repeat(120), chart: "S21" });
    expect([...long]).toHaveLength(100);
    expect(long.endsWith("♪ S21")).toBe(true);
    expect([...title("x".repeat(150))]).toHaveLength(100);
  });
});

it("finds misspelled placeholders", () => {
  expect(unknownPlaceholders("{song} {sogn} {}")).toEqual(["{sogn}", "{}"]);
});
