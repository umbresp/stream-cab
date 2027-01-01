import { describe, expect, it } from "vitest";
import type { JobItem } from "../types";
import { privacyChangedNote, videoTitleLength } from "./youtube";

const done = (fields: Partial<JobItem>) => ({ status: "done", ...fields }) as JobItem;

describe("videoTitleLength", () => {
  it("counts like the server", () => {
    expect(videoTitleLength(" ♪😀 ")).toBe(2);
  });
});

describe("upload privacy", () => {
  it("points out a finished upload that is not as the player chose", () => {
    expect(privacyChangedNote(done({ privacy: "public", youtube_privacy: "private" }))).toBe(
      "You chose Public, but this video is Private.",
    );
    expect(privacyChangedNote(done({ privacy: "private" }))).toBe("You chose Private, but this video is Unlisted.");
    expect(privacyChangedNote(done({ privacy: "public", youtube_privacy: "public" }))).toBe("");
    expect(privacyChangedNote(done({}))).toBe("");
    expect(privacyChangedNote(done({ status: "uploading", privacy: "private" }))).toBe("");
  });
});
