import "../styles.css";

import { type FormEvent, StrictMode, useMemo, useState } from "react";
import { createRoot } from "react-dom/client";

import { BrandHeader } from "../components/BrandHeader";
import { APIError, platformAPI } from "../lib/api";
import {
  parseHubPageConfig,
  RECENT_PLAYER_KEY,
  readRecentArcades,
  removeRecentArcade,
  upsertRecentArcade,
} from "../lib/hub";
import type { RecentArcade } from "../types";

const DEMO_SLUG = "demo";

function UsersApp() {
  const cfg = useMemo(() => parseHubPageConfig(), []);
  const [slugInput, setSlugInput] = useState("");
  const [error, setError] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [recents, setRecents] = useState<RecentArcade[]>(() => readRecentArcades(RECENT_PLAYER_KEY));

  const adminHubURL = "/admin";

  async function handleSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    const slug = slugInput.trim().toLowerCase();
    if (!slug) {
      setError("Enter an arcade slug to continue.");
      return;
    }

    setSubmitting(true);
    try {
      const entry = await platformAPI.getDirectoryEntry(slug);
      if (!(cfg.demo_available && entry.slug === DEMO_SLUG)) {
        const next = upsertRecentArcade(RECENT_PLAYER_KEY, {
          slug: entry.slug,
          name: entry.name || entry.slug,
        });
        setRecents(next);
      }
      window.location.href = `/a/${encodeURIComponent(entry.slug)}`;
    } catch (err) {
      if (err instanceof APIError) {
        setError(err.message || `No arcade found at /a/${slug}.`);
      } else {
        setError("Could not look up that arcade right now. Please try again.");
      }
    } finally {
      setSubmitting(false);
    }
  }

  function handleRemoveRecent(slug: string) {
    setRecents(removeRecentArcade(RECENT_PLAYER_KEY, slug));
  }

  return (
    <main className="mx-auto flex min-h-screen w-full max-w-2xl flex-col px-4 py-10 sm:px-6 sm:py-14">
      <BrandHeader
        title="Stream Cab"
        subtitle="Private clips of the songs you play"
      />

      {error ? (
        <div
          role="alert"
          className="mb-4 rounded-md border border-danger/35 bg-danger/10 px-4 py-3 text-sm text-danger-ink"
        >
          {error}
        </div>
      ) : null}

      <section className="mb-5 space-y-2 text-sm leading-relaxed text-muted">
        <h2 className="text-lg font-semibold text-ink">What Stream Cab does</h2>
        <p>
          Stream Cab records rhythm game cabinets at participating arcades and gives players private
          video clips of the songs they play. You can watch and download your clips. If you connect
          YouTube, you can also choose clips to upload to your own channel.
        </p>
        <p>
          Signing in with Google keeps your clips private to you. We never ask for your email, name,
          or profile photo.
        </p>
      </section>

      <section className="rounded-lg border border-border bg-surface p-6 sm:p-7">
        <h2 className="text-lg font-semibold text-ink">Open an arcade</h2>
        <p className="mt-1.5 text-sm leading-relaxed text-muted">
          Your arcade&apos;s organizer has the link code. It&apos;s the last part of the arcade&apos;s
          Stream Cab address.
        </p>

        <form onSubmit={handleSubmit} className="mt-5 space-y-4">
          <div className="flex flex-col overflow-hidden rounded-md border border-control bg-bg transition focus-within:border-accent focus-within:ring-2 focus-within:ring-accent/25 sm:flex-row sm:items-center">
            <span className="shrink-0 border-b border-border bg-bg/50 px-3.5 py-2.5 font-mono text-xs text-subtle sm:border-r sm:border-b-0 sm:py-3 sm:text-sm">
              {cfg.host}/a/
            </span>
            <input
              type="text"
              value={slugInput}
              onChange={(e) => setSlugInput(e.target.value)}
              placeholder="my-arcade"
              autoComplete="off"
              spellCheck={false}
              autoCapitalize="none"
              aria-label="Arcade link code"
              className="w-full min-w-0 flex-1 bg-transparent px-3.5 py-3 font-mono text-sm text-ink placeholder:text-subtle focus:outline-none"
            />
          </div>

          <div className="flex items-center gap-3">
            <button
              type="submit"
              disabled={submitting}
              className="inline-flex min-h-11 items-center justify-center rounded-md bg-accent px-5 py-2.5 text-sm font-medium text-on-accent transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:bg-elevated disabled:text-subtle"
            >
              {submitting ? "Opening…" : "Open"}
            </button>
          </div>
        </form>
      </section>

      {recents.length > 0 ? (
        <section className="mt-5 rounded-lg border border-border bg-surface p-5 sm:p-6">
          <div className="flex items-baseline justify-between gap-2">
            <h3 className="text-base font-semibold text-ink">Recent arcades</h3>
            <span className="text-xs text-subtle">Saved in this browser only</span>
          </div>

          <ul className="mt-4 divide-y divide-border">
            {recents.map((item) => (
              <li
                key={item.slug}
                className="flex flex-col gap-3 py-3.5 first:pt-0 last:pb-0 sm:flex-row sm:items-center sm:justify-between"
              >
                <div className="min-w-0">
                  <div className="truncate text-sm font-medium text-ink">
                    {item.name || item.slug}
                  </div>
                  <div className="truncate font-mono text-xs text-subtle">
                    {cfg.host}/a/{item.slug}
                  </div>
                </div>
                <div className="flex shrink-0 items-center gap-2">
                  <a
                    href={`/a/${encodeURIComponent(item.slug)}`}
                    className="inline-flex pointer-coarse:min-h-11 items-center justify-center rounded-md border border-border-strong bg-elevated px-3.5 py-1.5 text-xs font-medium text-ink transition hover:bg-border"
                  >
                    Open
                  </a>
                  <button
                    type="button"
                    onClick={() => handleRemoveRecent(item.slug)}
                    className="inline-flex pointer-coarse:min-h-11 items-center justify-center rounded-md px-2.5 py-1.5 text-xs font-medium text-muted transition hover:bg-elevated hover:text-ink"
                  >
                    Remove
                  </button>
                </div>
              </li>
            ))}
          </ul>
        </section>
      ) : null}

      {cfg.demo_available ? (
        <section className="mt-5 rounded-lg border border-border p-5 sm:p-6">
          <div className="flex flex-col gap-4 sm:flex-row sm:items-center sm:justify-between">
            <div className="min-w-0">
              <h3 className="text-base font-semibold text-ink">Try the demo</h3>
              <p className="mt-1 text-sm leading-relaxed text-muted">
                A pretend arcade with sample footage on a loop. No sign-in, and only you see your
                changes.
              </p>
            </div>
            <a
              href={`/a/${DEMO_SLUG}`}
              className="inline-flex min-h-11 shrink-0 items-center justify-center rounded-md border border-border-strong bg-elevated px-4 text-sm font-medium text-ink transition hover:bg-border"
            >
              Open the demo
            </a>
          </div>
        </section>
      ) : null}

      <footer className="mt-auto flex flex-wrap items-center justify-center gap-x-3 gap-y-2 pt-10 text-xs text-subtle">
        <span>
          Running an arcade?{" "}
          <a
            href={adminHubURL}
            className="font-medium text-accent transition hover:text-accent-hover hover:underline"
          >
            Admin Hub
          </a>
        </span>
        <span aria-hidden="true">·</span>
        <a href="/privacy" className="transition hover:text-muted hover:underline">
          Privacy Policy
        </a>
        <span aria-hidden="true">·</span>
        <a href="/terms" className="transition hover:text-muted hover:underline">
          Terms of Service
        </a>
        {cfg.version ? (
          <>
            <span aria-hidden="true">·</span>
            <span>{cfg.version}</span>
          </>
        ) : null}
      </footer>
    </main>
  );
}

const rootEl = document.getElementById("root");
if (rootEl) {
  createRoot(rootEl).render(
    <StrictMode>
      <UsersApp />
    </StrictMode>,
  );
}
