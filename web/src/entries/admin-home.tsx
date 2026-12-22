import "../styles.css";

import { type FormEvent, type SyntheticEvent, StrictMode, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";

import { BrandHeader } from "../components/BrandHeader";
import { APIError, hubAPI } from "../lib/api";
import {
  parseHubPageConfig,
  RECENT_ADMIN_KEY,
  readRecentArcades,
  removeRecentArcade,
  upsertRecentArcade,
} from "../lib/hub";
import type { RecentArcade } from "../types";

type DrawerAuthState = "idle" | "checking" | "signed_out" | "authenticated";

function AdminHomeApp() {
  const cfg = useMemo(() => parseHubPageConfig(), []);
  const adminPrefix = `${cfg.host}/admin`;
  const playerFinderURL = "/";

  const [slugInput, setSlugInput] = useState("");
  const [openingSlug, setOpeningSlug] = useState(false);
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");
  const [recents, setRecents] = useState<RecentArcade[]>(() => readRecentArcades(RECENT_ADMIN_KEY));

  // Manual backend URL registration drawer (checks existing /admin/deploy session only; never initiates OAuth).
  const authCheckedRef = useRef(false);
  const [drawerAuth, setDrawerAuth] = useState<DrawerAuthState>("idle");
  const [authEmail, setAuthEmail] = useState("");
  const [regName, setRegName] = useState("");
  const [regSlug, setRegSlug] = useState("");
  const [regAPIURL, setRegAPIURL] = useState("");
  const [registering, setRegistering] = useState(false);

  function managePath(slug: string): string {
    return `/admin/${encodeURIComponent(slug)}`;
  }

  async function handleSlugSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    setStatus("");
    const slug = slugInput.trim().toLowerCase();
    if (!slug) {
      setError("Enter an arcade slug to manage.");
      return;
    }

    setOpeningSlug(true);
    try {
      const entry = await hubAPI.getDirectoryEntry(slug);
      const next = upsertRecentArcade(RECENT_ADMIN_KEY, {
        slug: entry.slug,
        name: entry.name || entry.slug,
        api_url: entry.api_url || "",
      });
      setRecents(next);
      window.location.href = managePath(entry.slug);
    } catch (err) {
      if (err instanceof APIError) {
        setError(err.message || `No arcade found at /${slug}.`);
      } else {
        setError("Could not look up that arcade right now. Please try again.");
      }
    } finally {
      setOpeningSlug(false);
    }
  }

  function handleRemoveRecent(slug: string) {
    setRecents(removeRecentArcade(RECENT_ADMIN_KEY, slug));
  }

  async function handleDrawerToggle(e: SyntheticEvent<HTMLDetailsElement>) {
    if (!e.currentTarget.open || authCheckedRef.current) return;
    authCheckedRef.current = true;
    setDrawerAuth("checking");
    try {
      const me = await hubAPI.getMe();
      if (me.authenticated) {
        setAuthEmail(me.email || "");
        setDrawerAuth("authenticated");
      } else {
        setDrawerAuth("signed_out");
      }
    } catch {
      setDrawerAuth("signed_out");
    }
  }

  async function handleRegisterSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    setStatus("");
    setRegistering(true);
    try {
      const data = await hubAPI.registerDirectory({
        name: regName.trim(),
        slug: regSlug.trim().toLowerCase(),
        api_url: regAPIURL.trim(),
      });
      const next = upsertRecentArcade(RECENT_ADMIN_KEY, {
        slug: data.slug,
        name: data.name,
        api_url: data.api_url,
      });
      setRecents(next);
      setStatus(`Registered ${data.name} at ${data.player_url} (manage at ${data.admin_url}).`);
      setRegName("");
      setRegSlug("");
      setRegAPIURL("");
    } catch (err) {
      if (err instanceof APIError) {
        setError(err.message || "Registration failed.");
      } else if (err instanceof Error) {
        setError(`Network error: ${err.message}`);
      } else {
        setError("Registration failed.");
      }
    } finally {
      setRegistering(false);
    }
  }

  return (
    <main className="mx-auto flex min-h-screen w-full max-w-2xl flex-col px-4 py-10 sm:px-6 sm:py-14">
      <BrandHeader
        title="Stream Cab Admin"
        subtitle="Manage cabs, allowlists, and cloud deployments"
      />

      {error ? (
        <div
          role="alert"
          className="mb-4 rounded-xl border border-danger/35 bg-danger/10 px-4 py-3 text-sm text-red-200"
        >
          {error}
        </div>
      ) : null}

      {status ? (
        <div
          role="status"
          className="mb-4 rounded-xl border border-ok/35 bg-ok/10 px-4 py-3 text-sm text-emerald-200"
        >
          {status}
        </div>
      ) : null}

      <section className="rounded-2xl border border-indigo-400/30 bg-gradient-to-br from-indigo-500/15 via-surface to-surface p-6 shadow-xl shadow-black/25 sm:flex sm:items-center sm:justify-between sm:gap-6">
        <div className="min-w-0">
          <h2 className="text-lg font-semibold tracking-tight text-ink">Deploy New Arcade</h2>
          <p className="mt-1.5 text-sm leading-relaxed text-muted">
            Zero-CLI Google Cloud setup for Cloud Run, Firestore, storage, and nightly updates—with
            automatic slug registration in this hub.
          </p>
        </div>
        <a
          href="/admin/deploy"
          className="mt-4 inline-flex shrink-0 items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover sm:mt-0"
        >
          Deploy New Arcade →
        </a>
      </section>

      <section className="mt-5 rounded-2xl border border-border bg-surface p-6 shadow-lg shadow-black/20">
        <h2 className="text-base font-semibold text-ink">Manage an existing arcade</h2>
        <p className="mt-1 text-sm text-muted">
          Jump straight to your management console by slug. No Google Cloud permissions are
          requested on this page.
        </p>

        <form onSubmit={handleSlugSubmit} className="mt-4 space-y-4">
          <div className="flex flex-col overflow-hidden rounded-xl border border-border-strong bg-elevated transition focus-within:border-accent focus-within:ring-2 focus-within:ring-accent/25 sm:flex-row sm:items-center">
            <span className="shrink-0 border-b border-border bg-bg/50 px-3.5 py-2.5 font-mono text-xs text-subtle sm:border-r sm:border-b-0 sm:py-3 sm:text-sm">
              {adminPrefix} /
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

          <button
            type="submit"
            disabled={openingSlug}
            className="inline-flex items-center justify-center rounded-xl border border-border-strong bg-elevated px-4 py-2.5 text-sm font-medium text-ink transition hover:border-accent/60 hover:bg-elevated/80 disabled:cursor-not-allowed disabled:opacity-60"
          >
            {openingSlug ? "Opening…" : "Open Management Console →"}
          </button>
        </form>
      </section>

      {recents.length > 0 ? (
        <section className="mt-5 rounded-2xl border border-border bg-surface p-5 shadow-lg shadow-black/20 sm:p-6">
          <div className="flex items-baseline justify-between gap-2">
            <h3 className="text-base font-semibold text-ink">Your Managed Arcades</h3>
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
                    {adminPrefix}/{item.slug}
                  </div>
                </div>
                <div className="flex shrink-0 items-center gap-2">
                  <a
                    href={managePath(item.slug)}
                    className="inline-flex items-center justify-center rounded-lg border border-border-strong bg-elevated px-3.5 py-1.5 text-xs font-medium text-ink transition hover:border-accent/60 hover:bg-elevated/80"
                  >
                    Manage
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

      <details
        onToggle={handleDrawerToggle}
        className="group mt-5 overflow-hidden rounded-2xl border border-border bg-surface/80"
      >
        <summary className="flex cursor-pointer list-none items-center justify-between px-5 py-4 text-sm font-medium text-muted transition hover:text-ink">
          <span>Link Existing Backend URL</span>
          <span className="text-xs text-subtle transition group-open:rotate-180">▾</span>
        </summary>

        <div className="border-t border-border px-5 py-4">
          {drawerAuth === "checking" ? (
            <p className="text-sm text-subtle">Checking installer session…</p>
          ) : drawerAuth === "authenticated" ? (
            <>
              <p className="text-sm text-muted">
                Signed in as <span className="font-medium text-ink">{authEmail}</span>. Link an
                existing HTTPS backend below.
              </p>

              <form onSubmit={handleRegisterSubmit} className="mt-4 space-y-4">
                <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                  <label className="block space-y-1.5">
                    <span className="text-xs font-medium text-muted">Arcade Name</span>
                    <input
                      type="text"
                      required
                      maxLength={80}
                      value={regName}
                      onChange={(e) => setRegName(e.target.value)}
                      placeholder="Main Arcade"
                      className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                    />
                  </label>

                  <label className="block space-y-1.5">
                    <span className="text-xs font-medium text-muted">URL Slug</span>
                    <input
                      type="text"
                      required
                      maxLength={40}
                      value={regSlug}
                      onChange={(e) => setRegSlug(e.target.value)}
                      placeholder="main-arcade"
                      autoComplete="off"
                      autoCapitalize="none"
                      spellCheck={false}
                      className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 font-mono text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                    />
                  </label>
                </div>

                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">Backend HTTPS URL</span>
                  <input
                    type="url"
                    required
                    value={regAPIURL}
                    onChange={(e) => setRegAPIURL(e.target.value)}
                    placeholder="https://stream-cab-server-xyz.a.run.app"
                    autoComplete="off"
                    className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 font-mono text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                  />
                  <span className="block text-xs text-subtle">
                    Must respond with HTTP 200 JSON on <code className="font-mono text-muted">/healthz</code>.
                  </span>
                </label>

                <button
                  type="submit"
                  disabled={registering}
                  className="inline-flex items-center justify-center rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-60"
                >
                  {registering ? "Registering…" : "Register Slug"}
                </button>
              </form>
            </>
          ) : (
            <p className="text-sm leading-relaxed text-muted">
              Already running your own Stream Cab Cloud Run backend? Sign in via the{" "}
              <a
                href="/admin/deploy"
                className="font-medium text-indigo-300 transition hover:text-indigo-200 hover:underline"
              >
                Deploy Wizard
              </a>{" "}
              first to link a slug to your HTTPS backend URL.
            </p>
          )}
        </div>
      </details>

      <footer className="mt-auto flex flex-wrap items-center justify-center gap-2 pt-10 text-xs text-subtle">
        <a
          href={playerFinderURL}
          className="font-medium text-muted transition hover:text-ink hover:underline"
        >
          ← Player Finder
        </a>
        <span aria-hidden="true">·</span>
        <span>Stream Cab Hub{cfg.version ? ` ${cfg.version}` : ""}</span>
        <span aria-hidden="true">·</span>
        <a href="/privacy" className="transition hover:text-muted hover:underline">
          Privacy Policy
        </a>
        <span aria-hidden="true">·</span>
        <a href="/terms" className="transition hover:text-muted hover:underline">
          Terms of Service
        </a>
      </footer>
    </main>
  );
}

const rootEl = document.getElementById("root");
if (rootEl) {
  createRoot(rootEl).render(
    <StrictMode>
      <AdminHomeApp />
    </StrictMode>,
  );
}
