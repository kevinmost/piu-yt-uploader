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
      const next = upsertRecentArcade(RECENT_PLAYER_KEY, {
        slug: entry.slug,
        name: entry.name || entry.slug,
      });
      setRecents(next);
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
        subtitle="Arcade DVR timeline, private clips & optional YouTube uploader"
      />

      {error ? (
        <div
          role="alert"
          className="mb-4 rounded-xl border border-danger/35 bg-danger/10 px-4 py-3 text-sm text-red-200"
        >
          {error}
        </div>
      ) : null}

      <section className="rounded-2xl border border-border bg-surface p-6 shadow-xl shadow-black/25 sm:p-7">
        <h2 className="text-lg font-semibold tracking-tight text-ink">Open an arcade</h2>
        <p className="mt-1.5 text-sm leading-relaxed text-muted">
          Enter the unlisted link code shared by your arcade organizer to scrub recent cabinet
          recordings, extract private 24-hour MP4 clips, and optionally upload them to YouTube.
        </p>

        <form onSubmit={handleSubmit} className="mt-5 space-y-4">
          <div className="flex flex-col overflow-hidden rounded-xl border border-border-strong bg-elevated transition focus-within:border-accent focus-within:ring-2 focus-within:ring-accent/25 sm:flex-row sm:items-center">
            <span className="shrink-0 border-b border-border bg-bg/50 px-3.5 py-2.5 font-mono text-xs text-subtle sm:border-r sm:border-b-0 sm:py-3 sm:text-sm">
              {cfg.host} /a/
            </span>
            <input
              type="text"
              value={slugInput}
              onChange={(e) => setSlugInput(e.target.value)}
              placeholder="my-arcade"
              autoComplete="off"
              spellCheck={false}
              autoCapitalize="none"
              aria-label="Arcade slug"
              className="w-full min-w-0 flex-1 bg-transparent px-3.5 py-3 font-mono text-sm text-ink placeholder:text-subtle focus:outline-none"
            />
          </div>

          <div className="flex items-center gap-3">
            <button
              type="submit"
              disabled={submitting}
              className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-60"
            >
              {submitting ? "Opening…" : "Open"}
            </button>
          </div>
        </form>
      </section>

      {recents.length > 0 ? (
        <section className="mt-5 rounded-2xl border border-border bg-surface p-5 shadow-lg shadow-black/20 sm:p-6">
          <div className="flex items-baseline justify-between gap-2">
            <h3 className="text-base font-semibold text-ink">Your Recent Arcades</h3>
            <span className="text-xs text-subtle">Saved locally in this browser only</span>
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
                    className="inline-flex items-center justify-center rounded-lg border border-border-strong bg-elevated px-3.5 py-1.5 text-xs font-medium text-ink transition hover:border-accent/60 hover:bg-elevated/80"
                  >
                    Open
                  </a>
                  <button
                    type="button"
                    onClick={() => handleRemoveRecent(item.slug)}
                    className="inline-flex items-center justify-center rounded-lg px-2.5 py-1.5 text-xs font-medium text-muted transition hover:bg-elevated hover:text-ink"
                  >
                    Remove
                  </button>
                </div>
              </li>
            ))}
          </ul>
        </section>
      ) : null}

      <footer className="mt-auto flex flex-wrap items-center justify-center gap-x-3 gap-y-2 pt-10 text-xs text-subtle">
        <span>
          Running an arcade?{" "}
          <a
            href={adminHubURL}
            className="font-medium text-indigo-300 transition hover:text-indigo-200 hover:underline"
          >
            Admin Hub →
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
            <span className="font-mono text-[11px]">{cfg.version}</span>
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
