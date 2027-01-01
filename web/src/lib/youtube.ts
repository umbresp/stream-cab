import type { JobItem, VideoPrivacy } from "../types";

/** The same as DefaultVideoDescription in internal/cloudstore/types.go. A test compares them. */
export const DEFAULT_VIDEO_DESCRIPTION = "Exported from Stream Cab DVR.";

/** The same as maxClipTitleRunes in internal/cloudserver/server.go. A test compares them. */
export const VIDEO_TITLE_MAX = 100;

/** How long the server and YouTube take a title to be. An emoji counts once, unlike in title.length. */
export function videoTitleLength(title: string): number {
  return [...title.trim()].length;
}

export interface VideoSettings {
  title: string;
  description: string;
  privacy: VideoPrivacy;
}

export const PRIVACY_OPTIONS: { value: VideoPrivacy; label: string; hint: string }[] = [
  { value: "public", label: "Public", hint: "Anyone can find and watch it." },
  { value: "unlisted", label: "Unlisted", hint: "Anyone with the link can watch it." },
  { value: "private", label: "Private", hint: "Only you can watch it." },
];

export function privacyLabel(privacy: VideoPrivacy): string {
  return PRIVACY_OPTIONS.find((o) => o.value === privacy)?.label ?? privacy;
}

/**
 * Who can watch a finished upload. Cabs that do not report it upload everything as unlisted, whatever
 * the player chose.
 */
export function uploadedPrivacy(job: JobItem): VideoPrivacy {
  return job.youtube_privacy || "unlisted";
}

/** Says so if a finished upload does not have the visibility that the player chose. */
export function privacyChangedNote(job: JobItem): string {
  const actual = uploadedPrivacy(job);
  if (job.status !== "done" || !job.privacy || job.privacy === actual) return "";
  return `You chose ${privacyLabel(job.privacy)}, but this video is ${privacyLabel(actual)}.`;
}
