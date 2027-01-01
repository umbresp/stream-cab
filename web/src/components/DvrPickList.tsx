import { type Dispatch, type SetStateAction, useMemo, useState } from "react";
import {
  DEFAULT_SONG_FILTER,
  type SongFilterState,
  type SongOutcome,
  filterTimelineSongs,
  hasActiveSongFilter,
} from "../lib/filters";
import { formatClockTime, formatSpanDuration } from "../lib/hub";
import type { DvrSessionEntry } from "./dvrTimelineMath";
import { Segmented } from "./Segmented";
import { getPlayerColor } from "./timelinePlayerStyle";
import { ScoreText } from "./ScoreText";

export interface PickableSong {
  key: string;
  laneLabel: string;
  startMs: number;
  title: string;
  chart: string;
  /** Such as "946k AA+ RG", or "Failed". */
  result: string;
  playerLabel: string;
  plate: string;
  outcome: SongOutcome;
  pillLabel: string;
  isMe: boolean;
}

export interface DvrPickListProps<S extends PickableSong> {
  songs: S[];
  sets: DvrSessionEntry[];
  timezone: string;
  pickedKey: string;
  onPickSong: (song: S) => void;
  onPickSet: (set: DvrSessionEntry) => void;
}

const SEARCH_FROM_SONGS = 8;

const ROW =
  "flex min-h-11 w-full items-center gap-3 px-3 py-1.5 text-left text-sm transition focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent";

function rowTone(picked: boolean): string {
  return picked ? "bg-accent/15" : "hover:bg-elevated";
}

/** Everything on the timeline that can be saved with one tap: single songs, or a player's whole set. */
export function DvrPickList<S extends PickableSong>({
  songs,
  sets,
  timezone,
  pickedKey,
  onPickSong,
  onPickSet,
}: DvrPickListProps<S>) {
  const [wantedView, setWantedView] = useState<"songs" | "sets">("songs");
  const [filter, setFilter]: [SongFilterState, Dispatch<SetStateAction<SongFilterState>>] =
    useState<SongFilterState>(DEFAULT_SONG_FILTER);

  const view = songs.length === 0 ? "sets" : sets.length === 0 ? "songs" : wantedView;
  const shownSongs = useMemo(() => filterTimelineSongs(songs, filter), [songs, filter]);
  const shownSets = useMemo(
    () => (filter.onlyMine ? sets.filter((set) => set.isMe) : sets),
    [sets, filter.onlyMine],
  );

  // A filter only shows up when it would change something, or while it is on.
  const canFilter = useMemo(() => {
    const some = (test: (song: S) => boolean) => songs.some(test);
    const inView: { isMe: boolean }[] = view === "songs" ? songs : sets;
    return {
      mine: inView.some((x) => x.isMe) && inView.some((x) => !x.isMe),
      mode: some((s) => /^S\d/i.test(s.chart)) && some((s) => /^D\d/i.test(s.chart)),
      outcome: some((s) => s.outcome === "passed") && some((s) => s.outcome === "failed"),
    };
  }, [songs, sets, view]);
  const filterActive = view === "songs" ? hasActiveSongFilter(filter) : filter.onlyMine;
  const showSearch = view === "songs" && (songs.length >= SEARCH_FROM_SONGS || filter.query !== "");
  const nothingLeft = view === "songs" ? shownSongs.length === 0 : shownSets.length === 0;

  return (
    <section
      aria-label="Songs and sets on the timeline"
      className="rounded-md border border-border"
    >
      <div className="flex flex-wrap items-center gap-2 border-b border-border p-2">
        {songs.length > 0 && sets.length > 0 ? (
          <Segmented
            label="Pick a song or a whole set"
            value={view}
            onChange={setWantedView}
            options={[
              { value: "songs", label: `Songs (${songs.length})` },
              { value: "sets", label: `Sets (${sets.length})` },
            ]}
          />
        ) : (
          <h4 className="px-1 text-xs font-medium tabular-nums text-muted">
            {view === "songs" ? `Songs (${songs.length})` : `Sets (${sets.length})`}
          </h4>
        )}

        {canFilter.mine || filter.onlyMine ? (
          <button
            type="button"
            aria-pressed={filter.onlyMine}
            onClick={() => setFilter((prev) => ({ ...prev, onlyMine: !prev.onlyMine }))}
            className={`min-h-8 rounded-md border px-2.5 text-xs font-medium transition pointer-coarse:min-h-11 pointer-coarse:min-w-11 ${
              filter.onlyMine
                ? "border-accent/60 bg-accent/15 text-ink"
                : "border-border bg-bg text-muted hover:border-border-strong hover:text-ink"
            }`}
          >
            Mine
          </button>
        ) : null}
        {view === "songs" && (canFilter.mode || filter.chartMode !== "all") ? (
          <Segmented
            label="Filter songs by singles or doubles"
            value={filter.chartMode}
            onChange={(chartMode) => setFilter((prev) => ({ ...prev, chartMode }))}
            options={[
              { value: "all", label: "All" },
              { value: "singles", label: "S", title: "Singles" },
              { value: "doubles", label: "D", title: "Doubles" },
            ]}
          />
        ) : null}
        {view === "songs" && (canFilter.outcome || filter.outcome !== "all") ? (
          <Segmented
            label="Filter songs by result"
            value={filter.outcome}
            onChange={(outcome) => setFilter((prev) => ({ ...prev, outcome }))}
            options={[
              { value: "all", label: "Any", title: "Any result" },
              { value: "passed", label: "Passed" },
              { value: "failed", label: "Failed" },
            ]}
          />
        ) : null}

        {showSearch ? (
          <input
            type="search"
            aria-label="Search the songs on the timeline"
            placeholder="Search songs"
            value={filter.query}
            onChange={(e) => setFilter((prev) => ({ ...prev, query: e.target.value }))}
            className="min-h-8 w-full min-w-0 rounded-md border border-control bg-bg px-3 text-base text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30 sm:ml-auto sm:w-auto sm:min-w-40 sm:max-w-56 sm:flex-1 sm:text-sm pointer-coarse:min-h-11"
          />
        ) : null}
      </div>

      <div className="max-h-72 divide-y divide-border/60 overflow-y-auto">
        {nothingLeft && filterActive ? (
          <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-3 text-xs text-muted">
            <span>{view === "songs" ? "No songs match." : "No sets match."}</span>
            <button
              type="button"
              onClick={() => setFilter(DEFAULT_SONG_FILTER)}
              className="min-h-8 rounded-md border border-border-strong bg-elevated px-3 text-xs font-medium text-ink transition hover:bg-border pointer-coarse:min-h-11"
            >
              Clear filters
            </button>
          </div>
        ) : view === "songs" ? (
          shownSongs.map((song) => {
            const picked = song.key === pickedKey;
            const color = getPlayerColor({
              label: song.playerLabel,
              mapped: true,
              isMe: song.isMe,
              basicMode: false,
            });
            return (
              <button
                key={song.key}
                type="button"
                aria-pressed={picked}
                onClick={() => onPickSong(song)}
                className={`${ROW} ${rowTone(picked)}`}
              >
                <span className="w-6 shrink-0 text-xs text-subtle">{song.laneLabel}</span>
                <span className="flex min-w-0 flex-1 flex-col sm:flex-row sm:items-center sm:gap-3">
                  <span className="truncate font-medium text-ink sm:flex-1">
                    <ScoreText>{song.title || song.pillLabel}</ScoreText>
                  </span>
                  <span className="flex min-w-0 items-center gap-3 text-xs text-muted sm:contents sm:text-sm">
                    <span className="shrink-0 tabular-nums sm:w-10"><ScoreText>{song.chart}</ScoreText></span>
                    <span
                      className={`shrink-0 tabular-nums sm:w-32 ${
                        song.outcome === "failed" ? "text-danger-ink" : ""
                      }`}
                    >
                      <ScoreText>{song.result}</ScoreText>
                    </span>
                    <span className="flex min-w-0 items-center gap-1.5 sm:w-36">
                      {song.playerLabel ? (
                        <>
                          <span
                            className={`h-2 w-2 shrink-0 rounded-xs ${color.dot}`}
                            aria-hidden="true"
                          />
                          <span className="truncate">{song.isMe ? "You" : song.playerLabel}</span>
                        </>
                      ) : null}
                    </span>
                  </span>
                </span>
                <span className="shrink-0 text-xs tabular-nums text-subtle">
                  {formatClockTime(song.startMs, timezone, false)}
                </span>
              </button>
            );
          })
        ) : (
          shownSets.map((set) => {
            const picked = set.key === pickedKey;
            const color = getPlayerColor({
              label: set.label,
              mapped: set.mapped,
              isMe: set.isMe,
              basicMode: set.basicMode,
            });
            const length = formatSpanDuration((set.endMs - set.startMs) / 1000);
            return (
              <button
                key={set.key}
                type="button"
                aria-pressed={picked}
                onClick={() => onPickSet(set)}
                className={`${ROW} ${rowTone(picked)}`}
              >
                <span className="w-6 shrink-0 text-xs text-subtle">{set.laneLabel}</span>
                <span className="flex min-w-0 flex-1 items-center gap-2">
                  <span className={`h-2 w-2 shrink-0 rounded-xs ${color.dot}`} aria-hidden="true" />
                  <span className="truncate font-medium text-ink">{set.label}</span>
                  {set.songCount > 0 ? (
                    <span className="shrink-0 text-xs text-muted">
                      {set.songCount === 1 ? "1 song" : `${set.songCount} songs`}
                    </span>
                  ) : null}
                </span>
                <span className="shrink-0 text-right text-xs tabular-nums text-subtle">
                  {formatClockTime(set.startMs, timezone, false)}
                  {length ? ` · ${length}` : ""}
                </span>
              </button>
            );
          })
        )}
      </div>
    </section>
  );
}
