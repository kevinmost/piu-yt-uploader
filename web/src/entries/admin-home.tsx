import "../styles.css";

import { type FormEvent, StrictMode, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";

import { BrandHeader } from "../components/BrandHeader";
import { APIError, platformAPI } from "../lib/api";
import { copyToClipboard, parseHubPageConfig, slugify } from "../lib/hub";
import { detectTimezone, ensureTimezoneOption, getSortedTimezones } from "../lib/timezones";
import type { PlatformArcadeSummary, PlatformMeResponse } from "../types";

const AUTH_ERROR_MESSAGES: Record<string, string> = {
  access_denied: "Google sign-in was canceled.",
  expired_state: "Login session expired — please tap Sign in with Google again.",
  invalid_state: "Login verification failed — please try signing in again.",
  exchange_failed: "Could not complete Google sign-in. Please check server OAuth configuration.",
};

function parseEmailList(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(/[\r\n,]+/)) {
    const email = part.trim().toLowerCase();
    if (!email || seen.has(email)) continue;
    seen.add(email);
    out.push(email);
  }
  return out;
}

function GoogleIcon() {
  return (
    <svg viewBox="0 0 24 24" width="18" height="18" aria-hidden="true">
      <path
        fill="#EA4335"
        d="M12 5.38c1.62 0 3.06.56 4.21 1.64l3.15-3.15C17.45 2.09 14.97 1 12 1 7.7 1 3.99 3.47 2.18 7.07l3.66 2.84c.87-2.6 3.3-4.53 6.16-4.53z"
      />
      <path
        fill="#4285F4"
        d="M23.49 12.27c0-.79-.07-1.54-.19-2.27H12v4.51h6.47c-.29 1.48-1.14 2.73-2.4 3.58l3.73 2.9c2.18-2.01 3.69-4.97 3.69-8.72z"
      />
      <path
        fill="#FBBC05"
        d="M5.84 14.09c-.22-.66-.35-1.36-.35-2.09s.13-1.43.35-2.09V7.07H2.18C1.43 8.55 1 10.22 1 12s.43 3.45 1.18 4.93l3.66-2.84z"
      />
      <path
        fill="#34A853"
        d="M12 23c2.97 0 5.46-.98 7.28-2.66l-3.73-2.9c-1.02.68-2.32 1.09-3.55 1.09-2.86 0-5.29-1.93-6.16-4.53H2.18v2.84C3.99 20.53 7.7 23 12 23z"
      />
    </svg>
  );
}

type SlugStatus =
  | { state: "idle" }
  | { state: "checking" }
  | { state: "available"; slug: string }
  | { state: "unavailable"; slug: string; message: string };

function ArcadeCard({
  arcade,
  host,
  showDelete,
  deleting,
  onDelete,
}: {
  arcade: PlatformArcadeSummary;
  host: string;
  showDelete?: boolean;
  deleting?: boolean;
  onDelete?: (arcade: PlatformArcadeSummary) => void;
}) {
  return (
    <li className="flex flex-col gap-3 py-3.5 first:pt-0 last:pb-0 sm:flex-row sm:items-center sm:justify-between">
      <div className="min-w-0">
        <div className="flex flex-wrap items-center gap-2">
          <span className="truncate text-sm font-semibold text-ink">
            {arcade.name || arcade.slug}
          </span>
          {arcade.has_custom_oauth ? (
            <span className="rounded-full border border-indigo-400/35 bg-indigo-500/15 px-2 py-0.5 text-[10px] font-medium text-indigo-200">
              Custom OAuth
            </span>
          ) : null}
        </div>
        <div className="mt-0.5 truncate font-mono text-xs text-subtle">
          {host}/{arcade.slug}
          {arcade.timezone ? ` · ${arcade.timezone}` : ""}
        </div>
      </div>

      <div className="flex shrink-0 flex-wrap items-center gap-2">
        <a
          href={`/admin/${encodeURIComponent(arcade.slug)}`}
          className="inline-flex items-center justify-center rounded-lg bg-accent px-3 py-1.5 text-xs font-semibold text-white transition hover:bg-accent-hover"
        >
          Open Admin
        </a>
        <a
          href={`/${encodeURIComponent(arcade.slug)}`}
          className="inline-flex items-center justify-center rounded-lg border border-border-strong bg-elevated px-3 py-1.5 text-xs font-medium text-ink transition hover:border-accent/60 hover:bg-border"
        >
          Open Player
        </a>
        {showDelete && onDelete ? (
          <button
            type="button"
            disabled={deleting}
            onClick={() => onDelete(arcade)}
            className="inline-flex items-center justify-center rounded-lg border border-danger/40 bg-danger/15 px-3 py-1.5 text-xs font-semibold text-red-200 transition hover:bg-danger/25 disabled:cursor-not-allowed disabled:opacity-50"
          >
            {deleting ? "Deleting…" : "Delete"}
          </button>
        ) : null}
      </div>
    </li>
  );
}

function AdminHomeApp() {
  const cfg = useMemo(() => parseHubPageConfig(), []);
  const detectedTZ = useMemo(() => detectTimezone(), []);
  const timezoneOptions = useMemo(
    () => ensureTimezoneOption(getSortedTimezones(), detectedTZ),
    [detectedTZ],
  );

  const [loading, setLoading] = useState(true);
  const [me, setMe] = useState<PlatformMeResponse | null>(null);
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");
  const [avatarFailed, setAvatarFailed] = useState(false);
  const [signingOut, setSigningOut] = useState(false);
  const [emailCopied, setEmailCopied] = useState(false);

  // Create arcade form state
  const [name, setName] = useState("");
  const [slug, setSlug] = useState("");
  const [slugEditedManually, setSlugEditedManually] = useState(false);
  const [slugStatus, setSlugStatus] = useState<SlugStatus>({ state: "idle" });
  const [timezone, setTimezone] = useState(detectedTZ);
  const [titlePrefix, setTitlePrefix] = useState("Cab Replay");
  const [adminEmailsText, setAdminEmailsText] = useState("");
  const [creating, setCreating] = useState(false);

  // Super-admin state
  const [creatorsText, setCreatorsText] = useState("");
  const [savingCreators, setSavingCreators] = useState(false);
  const [creatorsStatus, setCreatorsStatus] = useState<{ kind: "ok" | "err"; text: string } | null>(
    null,
  );
  const [deletingSlugs, setDeletingSlugs] = useState<Record<string, boolean>>({});

  const slugCheckSeqRef = useRef(0);
  const adminPrefilledRef = useRef(false);

  const loadMe = useCallback(async () => {
    const data = await platformAPI.getMe();
    setMe(data);
    setAvatarFailed(false);
    if (data.authenticated && data.user?.email && !adminPrefilledRef.current) {
      adminPrefilledRef.current = true;
      setAdminEmailsText(data.user.email);
    }
    if (data.is_super_admin) {
      setCreatorsText((data.approved_creators || []).join("\n"));
    }
  }, []);

  useEffect(() => {
    const searchParams = new URLSearchParams(window.location.search);
    const authErr = searchParams.get("auth_error");
    if (authErr) {
      setError(AUTH_ERROR_MESSAGES[authErr] || `Sign-in failed (${authErr}). Please try again.`);
      searchParams.delete("auth_error");
      const qs = searchParams.toString();
      window.history.replaceState(
        {},
        "",
        window.location.pathname + (qs ? `?${qs}` : "") + window.location.hash,
      );
    }

    void loadMe()
      .catch((err) => {
        setError(err instanceof Error ? err.message : "Could not load account status.");
      })
      .finally(() => {
        setLoading(false);
      });
  }, [loadMe]);

  // Debounced live slug availability check
  useEffect(() => {
    if (!me?.authenticated || !me.can_create_arcade) {
      setSlugStatus({ state: "idle" });
      return;
    }
    const candidate = slug.trim().toLowerCase();
    if (!candidate) {
      setSlugStatus({ state: "idle" });
      return;
    }

    const reqID = ++slugCheckSeqRef.current;
    setSlugStatus({ state: "checking" });
    const timer = window.setTimeout(() => {
      void platformAPI
        .checkSlug(candidate)
        .then((res) => {
          if (reqID !== slugCheckSeqRef.current) return;
          if (res.available) {
            setSlugStatus({ state: "available", slug: candidate });
          } else {
            setSlugStatus({
              state: "unavailable",
              slug: candidate,
              message: res.error || "That slug is already taken or reserved.",
            });
          }
        })
        .catch((err) => {
          if (reqID !== slugCheckSeqRef.current) return;
          setSlugStatus({
            state: "unavailable",
            slug: candidate,
            message: err instanceof Error ? err.message : "Could not check slug availability.",
          });
        });
    }, 280);

    return () => window.clearTimeout(timer);
  }, [me?.authenticated, me?.can_create_arcade, slug]);

  function handleNameChange(value: string) {
    setName(value);
    if (!slugEditedManually) {
      setSlug(slugify(value));
    }
  }

  function handleSlugChange(value: string) {
    setSlugEditedManually(true);
    setSlug(value.toLowerCase().replace(/[^a-z0-9-]/g, ""));
  }

  async function handleCopyEmail() {
    const email = me?.user?.email || "";
    if (!email) return;
    if (await copyToClipboard(email)) {
      setEmailCopied(true);
      window.setTimeout(() => setEmailCopied(false), 1500);
    }
  }

  async function handleSignOut() {
    setSigningOut(true);
    try {
      await platformAPI.logout();
    } finally {
      window.location.reload();
    }
  }

  async function handleCreateArcade(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    setStatus("");

    const cleanName = name.trim();
    const cleanSlug = slug.trim().toLowerCase();
    const cleanPrefix = titlePrefix.trim() || "Cab Replay";
    const adminEmails = parseEmailList(adminEmailsText);

    if (!cleanName) {
      setError("Enter an arcade name.");
      return;
    }
    if (!cleanSlug) {
      setError("Enter a URL slug.");
      return;
    }
    if (slugStatus.state === "unavailable" && slugStatus.slug === cleanSlug) {
      setError(slugStatus.message);
      return;
    }

    setCreating(true);
    try {
      const res = await platformAPI.createArcade({
        name: cleanName,
        slug: cleanSlug,
        timezone,
        title_prefix: cleanPrefix,
        admin_emails: adminEmails,
      });
      window.location.href = `/admin/${encodeURIComponent(res.arcade.slug)}`;
    } catch (err) {
      if (err instanceof APIError) {
        setError(err.message || "Could not create arcade.");
      } else {
        setError(err instanceof Error ? err.message : "Could not create arcade.");
      }
      setCreating(false);
    }
  }

  async function handleSaveApprovedCreators(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setCreatorsStatus(null);
    setSavingCreators(true);
    try {
      const emails = parseEmailList(creatorsText);
      const res = await platformAPI.setApprovedCreators(emails);
      const normalized = res.approved_creators || [];
      setCreatorsText(normalized.join("\n"));
      setMe((prev) => (prev ? { ...prev, approved_creators: normalized } : prev));
      setCreatorsStatus({
        kind: "ok",
        text: `Saved ${normalized.length} approved creator ${normalized.length === 1 ? "email" : "emails"}.`,
      });
    } catch (err) {
      setCreatorsStatus({
        kind: "err",
        text: err instanceof Error ? err.message : "Failed to save approved creators.",
      });
    } finally {
      setSavingCreators(false);
    }
  }

  async function handleDeleteArcade(arcade: PlatformArcadeSummary) {
    if (
      !window.confirm(
        `Permanently delete arcade "${arcade.name || arcade.slug}" (${arcade.slug})? Its configuration will be removed and players will no longer be able to open /${arcade.slug}.`,
      )
    ) {
      return;
    }
    setError("");
    setStatus("");
    setDeletingSlugs((prev) => ({ ...prev, [arcade.slug]: true }));
    try {
      await platformAPI.deleteArcade(arcade.slug);
      setStatus(`Deleted arcade "${arcade.name || arcade.slug}" (${arcade.slug}).`);
      await loadMe();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to delete arcade.");
    } finally {
      setDeletingSlugs((prev) => {
        const next = { ...prev };
        delete next[arcade.slug];
        return next;
      });
    }
  }

  const user = me?.user;
  const myArcades = me?.my_arcades || [];
  const allArcades = me?.all_arcades || [];
  const signInHref = "/auth/google/login?return_to=/admin&scope=signin";

  return (
    <main className="mx-auto flex min-h-screen w-full max-w-3xl flex-col px-4 py-10 sm:px-6 sm:py-12">
      <BrandHeader
        title="Stream Cab Admin"
        subtitle="Create and manage arcades, cabinets, and player allowlists"
      />

      {error ? (
        <div
          role="alert"
          className="mb-4 flex items-start justify-between gap-3 rounded-xl border border-danger/35 bg-danger/10 px-4 py-3 text-sm text-red-200"
        >
          <span>{error}</span>
          <button
            type="button"
            onClick={() => setError("")}
            className="shrink-0 text-xs font-medium text-red-200/80 hover:text-white"
          >
            Dismiss
          </button>
        </div>
      ) : null}

      {status ? (
        <div
          role="status"
          className="mb-4 flex items-start justify-between gap-3 rounded-xl border border-ok/35 bg-ok/10 px-4 py-3 text-sm text-emerald-200"
        >
          <span>{status}</span>
          <button
            type="button"
            onClick={() => setStatus("")}
            className="shrink-0 text-xs font-medium text-emerald-200/80 hover:text-white"
          >
            Dismiss
          </button>
        </div>
      ) : null}

      {loading ? (
        <div className="rounded-2xl border border-border bg-surface p-8 text-center text-sm text-muted">
          Loading Stream Cab Admin…
        </div>
      ) : !me?.authenticated || !user ? (
        <section className="rounded-2xl border border-border bg-surface p-6 shadow-xl shadow-black/25 sm:p-8">
          <h2 className="text-xl font-bold tracking-tight text-ink">Sign in to manage arcades</h2>
          <p className="mt-2 max-w-2xl text-sm leading-relaxed text-muted">
            Sign in with your Google account to view arcades you manage or create a new one. Only
            basic profile information (<code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">openid</code>,{" "}
            <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">email</code>,{" "}
            <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">profile</code>) is
            requested here — YouTube upload permission is only asked when a player uploads a replay.
          </p>

          {me && !me.oauth_configured ? (
            <div
              role="status"
              className="mt-4 rounded-xl border border-warn/35 bg-warn/10 px-4 py-3 text-xs leading-relaxed text-amber-200"
            >
              Google OAuth is not configured on this server yet. Set{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">GOOGLE_CLIENT_ID</code>{" "}
              and{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">GOOGLE_CLIENT_SECRET</code>{" "}
              to enable sign-in.
            </div>
          ) : (
            <div className="mt-6">
              <a
                href={signInHref}
                className="inline-flex items-center gap-2.5 rounded-xl bg-white px-5 py-2.5 text-sm font-semibold text-slate-900 shadow-md transition hover:bg-slate-100"
              >
                <GoogleIcon />
                <span>Sign in with Google</span>
              </a>
            </div>
          )}
        </section>
      ) : (
        <div className="space-y-5">
          {/* Signed-in user bar */}
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-border bg-surface px-4 py-3 shadow-md shadow-black/20">
            <div className="flex min-w-0 items-center gap-3">
              {user.picture && !avatarFailed ? (
                <img
                  src={user.picture}
                  alt=""
                  referrerPolicy="no-referrer"
                  onError={() => setAvatarFailed(true)}
                  className="h-9 w-9 shrink-0 rounded-full border border-border object-cover"
                />
              ) : (
                <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-full border border-border bg-elevated text-xs font-bold text-ink">
                  {(user.name || user.email || "?").charAt(0).toUpperCase()}
                </div>
              )}
              <div className="min-w-0">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="truncate text-sm font-semibold text-ink">
                    {user.name || user.email}
                  </span>
                  {me.is_super_admin ? (
                    <span className="rounded-full border border-indigo-400/40 bg-indigo-500/15 px-2 py-0.5 text-[10px] font-semibold text-indigo-200">
                      Super-Admin
                    </span>
                  ) : null}
                </div>
                <div className="truncate text-xs text-muted">{user.email}</div>
              </div>
            </div>

            <button
              type="button"
              disabled={signingOut}
              onClick={() => void handleSignOut()}
              className="rounded-xl border border-border bg-bg px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
            >
              {signingOut ? "Signing out…" : "Sign out"}
            </button>
          </div>

          {/* Your Arcades */}
          <section className="rounded-2xl border border-border bg-surface p-5 shadow-lg shadow-black/20 sm:p-6">
            <div className="flex items-baseline justify-between gap-2">
              <h2 className="text-base font-semibold text-ink">Your Arcades</h2>
              <span className="text-xs text-subtle">
                {myArcades.length} {myArcades.length === 1 ? "arcade" : "arcades"}
              </span>
            </div>

            {myArcades.length === 0 ? (
              <p className="mt-3 text-sm text-muted">
                You aren&apos;t listed as an admin or owner on any arcades yet.
              </p>
            ) : (
              <ul className="mt-4 divide-y divide-border">
                {myArcades.map((arcade) => (
                  <ArcadeCard key={arcade.slug} arcade={arcade} host={cfg.host} />
                ))}
              </ul>
            )}
          </section>

          {/* Create New Arcade OR allowlist notice */}
          {me.can_create_arcade ? (
            <section className="rounded-2xl border border-indigo-400/30 bg-gradient-to-br from-indigo-500/10 via-surface to-surface p-5 shadow-lg shadow-black/20 sm:p-6">
              <h2 className="text-base font-semibold text-ink">Create New Arcade</h2>
              <p className="mt-1 text-xs text-muted">
                Launch a new unlisted arcade immediately on this instance. Your arcade uses the
                shared YouTube OAuth client by default — no Google Cloud setup required.
              </p>

              <form onSubmit={(e) => void handleCreateArcade(e)} className="mt-4 space-y-4">
                <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                  <label className="block space-y-1.5">
                    <span className="text-xs font-medium text-muted">Arcade Name</span>
                    <input
                      type="text"
                      required
                      maxLength={80}
                      value={name}
                      onChange={(e) => handleNameChange(e.target.value)}
                      placeholder="Main Street Arcade"
                      className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                    />
                  </label>

                  <label className="block space-y-1.5">
                    <span className="text-xs font-medium text-muted">URL Slug</span>
                    <div className="flex items-center overflow-hidden rounded-xl border border-border-strong bg-elevated focus-within:border-accent focus-within:ring-2 focus-within:ring-accent/25">
                      <span className="shrink-0 border-r border-border bg-bg/50 px-2.5 py-2.5 font-mono text-xs text-subtle">
                        /
                      </span>
                      <input
                        type="text"
                        required
                        maxLength={40}
                        value={slug}
                        onChange={(e) => handleSlugChange(e.target.value)}
                        placeholder="main-street-arcade"
                        autoComplete="off"
                        autoCapitalize="none"
                        spellCheck={false}
                        className="w-full min-w-0 flex-1 bg-transparent px-3 py-2.5 font-mono text-sm text-ink placeholder:text-subtle focus:outline-none"
                      />
                    </div>
                    {slugStatus.state === "checking" ? (
                      <span className="block text-[11px] text-subtle">Checking availability…</span>
                    ) : slugStatus.state === "available" ? (
                      <span className="block text-[11px] text-emerald-300">
                        Available: {cfg.host}/{slugStatus.slug}
                      </span>
                    ) : slugStatus.state === "unavailable" ? (
                      <span className="block text-[11px] text-red-300">{slugStatus.message}</span>
                    ) : null}
                  </label>
                </div>

                <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                  <label className="block space-y-1.5">
                    <span className="text-xs font-medium text-muted">Timezone</span>
                    <select
                      value={timezone}
                      onChange={(e) => setTimezone(e.target.value)}
                      className="w-full rounded-xl border border-border-strong bg-elevated px-3 py-2.5 text-sm text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                    >
                      {timezoneOptions.map((tz) => (
                        <option key={tz.value} value={tz.value}>
                          {tz.label}
                        </option>
                      ))}
                    </select>
                  </label>

                  <label className="block space-y-1.5">
                    <span className="text-xs font-medium text-muted">Replay Title Prefix</span>
                    <input
                      type="text"
                      maxLength={60}
                      value={titlePrefix}
                      onChange={(e) => setTitlePrefix(e.target.value)}
                      placeholder="Cab Replay"
                      className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                    />
                  </label>
                </div>

                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">
                    Admin Google Emails (one per line or comma-separated)
                  </span>
                  <textarea
                    rows={2}
                    value={adminEmailsText}
                    onChange={(e) => setAdminEmailsText(e.target.value)}
                    placeholder="you@example.com"
                    className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2 font-mono text-xs text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                  />
                </label>

                <button
                  type="submit"
                  disabled={
                    creating ||
                    slugStatus.state === "checking" ||
                    slugStatus.state === "unavailable"
                  }
                  className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
                >
                  {creating ? "Creating Arcade…" : "Create Arcade"}
                </button>
              </form>
            </section>
          ) : (
            <section className="rounded-2xl border border-border bg-surface p-5 shadow-lg shadow-black/20 sm:p-6">
              <h2 className="text-base font-semibold text-ink">Arcade Creation Is Allowlist-Only</h2>
              <p className="mt-1.5 text-sm leading-relaxed text-muted">
                Creating new arcades on this instance is currently restricted to approved creators.
                Send your Google email below to the instance administrator to request access.
              </p>
              <div className="mt-3 flex flex-wrap items-center gap-2 rounded-xl border border-border bg-bg px-3.5 py-2.5">
                <code className="min-w-0 flex-1 break-all font-mono text-xs text-ink">
                  {user.email}
                </code>
                <button
                  type="button"
                  onClick={() => void handleCopyEmail()}
                  className="shrink-0 rounded-lg border border-border-strong bg-elevated px-3 py-1 text-xs font-medium text-ink transition hover:bg-border"
                >
                  {emailCopied ? "Copied ✓" : "Copy Email"}
                </button>
              </div>
            </section>
          )}

          {/* Super-Admin controls */}
          {me.is_super_admin ? (
            <section className="space-y-5 rounded-2xl border border-indigo-400/30 bg-surface p-5 shadow-lg shadow-black/20 sm:p-6">
              <div>
                <h2 className="text-base font-semibold text-ink">Super-Admin</h2>
                <p className="mt-0.5 text-xs text-muted">
                  Manage who can create new arcades and oversee every arcade on this instance.
                </p>
              </div>

              <form onSubmit={(e) => void handleSaveApprovedCreators(e)} className="space-y-3">
                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">
                    Approved Creators (Google emails, comma or newline-separated)
                  </span>
                  <textarea
                    rows={4}
                    value={creatorsText}
                    onChange={(e) => setCreatorsText(e.target.value)}
                    placeholder="owner@example.com"
                    className="w-full rounded-xl border border-border-strong bg-bg px-3.5 py-2.5 font-mono text-xs text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                  />
                </label>

                <div className="flex flex-wrap items-center gap-3">
                  <button
                    type="submit"
                    disabled={savingCreators}
                    className="rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
                  >
                    {savingCreators ? "Saving…" : "Save Approved Creators"}
                  </button>
                  {creatorsStatus ? (
                    <span
                      role="status"
                      className={`text-xs ${
                        creatorsStatus.kind === "ok" ? "text-emerald-300" : "text-red-300"
                      }`}
                    >
                      {creatorsStatus.text}
                    </span>
                  ) : null}
                </div>
              </form>

              <div className="border-t border-border pt-5">
                <div className="flex items-baseline justify-between gap-2">
                  <h3 className="text-sm font-semibold text-ink">All Arcades</h3>
                  <span className="text-xs text-subtle">{allArcades.length} total</span>
                </div>
                {allArcades.length === 0 ? (
                  <p className="mt-3 text-xs text-subtle">No arcades created yet.</p>
                ) : (
                  <ul className="mt-3 divide-y divide-border">
                    {allArcades.map((arcade) => (
                      <ArcadeCard
                        key={arcade.slug}
                        arcade={arcade}
                        host={cfg.host}
                        showDelete
                        deleting={Boolean(deletingSlugs[arcade.slug])}
                        onDelete={(a) => void handleDeleteArcade(a)}
                      />
                    ))}
                  </ul>
                )}
              </div>
            </section>
          ) : null}
        </div>
      )}

      <footer className="mt-auto flex flex-wrap items-center justify-center gap-2 pt-10 text-xs text-subtle">
        <a
          href="/"
          className="font-medium text-muted transition hover:text-ink hover:underline"
        >
          ← Player Finder
        </a>
        {cfg.version ? (
          <>
            <span aria-hidden="true">·</span>
            <span>Stream Cab {cfg.version}</span>
          </>
        ) : null}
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
