import "../styles.css";

import { type FormEvent, StrictMode, useCallback, useEffect, useMemo, useState } from "react";
import { createRoot } from "react-dom/client";

import { BrandHeader } from "../components/BrandHeader";
import {
  AUTH_ERROR_MESSAGES,
  ArcadeCard,
  CreateArcadeForm,
  GoogleIcon,
} from "../components/PlatformUI";
import { platformAPI } from "../lib/api";
import { copyToClipboard, parseHubPageConfig } from "../lib/hub";
import type { PlatformMeResponse } from "../types";

type ArcadeTab = "create" | "coadmin";

function AdminHomeApp() {
  const cfg = useMemo(() => parseHubPageConfig(), []);

  const [loading, setLoading] = useState(true);
  const [me, setMe] = useState<PlatformMeResponse | null>(null);
  const [error, setError] = useState("");
  const [signingOut, setSigningOut] = useState(false);
  const [subCopied, setSubCopied] = useState(false);

  const [tab, setTab] = useState<ArcadeTab>("create");
  const [coAdminCode, setCoAdminCode] = useState("");
  const [redeemingCoAdmin, setRedeemingCoAdmin] = useState(false);

  const loadMe = useCallback(async () => {
    const data = await platformAPI.getMe();
    setMe(data);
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

  async function handleCopySub() {
    const sub = me?.user?.sub || "";
    if (!sub) return;
    if (await copyToClipboard(sub)) {
      setSubCopied(true);
      window.setTimeout(() => setSubCopied(false), 1500);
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

  async function handleRedeemCoAdmin(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    const cleanCode = coAdminCode.trim().toUpperCase();
    if (!cleanCode) {
      setError("Enter a one-time arcade Co-Admin invite code (CO-XXXX-XXXX).");
      return;
    }
    setRedeemingCoAdmin(true);
    try {
      const res = await platformAPI.redeemCoAdmin(cleanCode);
      window.location.href = `/admin/${encodeURIComponent(res.arcade.slug)}`;
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not redeem co-admin invite code.");
      setRedeemingCoAdmin(false);
    }
  }

  const user = me?.user;
  const myArcades = me?.my_arcades || [];
  const signInHref = "/auth/google/login?return_to=/admin&scope=signin";

  return (
    <main className="mx-auto flex min-h-screen w-full max-w-3xl flex-col px-4 py-10 sm:px-6 sm:py-12">
      <BrandHeader
        title="Stream Cab Admin"
        subtitle="Create and manage arcades, cabinets, and member requests"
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

      {loading ? (
        <div className="rounded-2xl border border-border bg-surface p-8 text-center text-sm text-muted">
          Loading Stream Cab Admin…
        </div>
      ) : !me?.authenticated || !user ? (
        <section className="rounded-2xl border border-border bg-surface p-6 shadow-xl shadow-black/25 sm:p-8">
          <h2 className="text-xl font-bold tracking-tight text-ink">Sign in to manage arcades</h2>
          <p className="mt-2 max-w-2xl text-sm leading-relaxed text-muted">
            Sign in with Google to view arcades you manage, launch a new arcade (
            <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">
              AR-XXXX-XXXX
            </code>
            ), or join as a Co-Admin (
            <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">
              CO-XXXX-XXXX
            </code>
            ). Only{" "}
            <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">openid</code> is
            requested — Stream Cab never asks for your email, name, or profile photo.
          </p>

          {me?.needs_bootstrap ? (
            <div
              role="status"
              className="mt-4 rounded-xl border border-indigo-400/40 bg-indigo-500/10 px-4 py-3 text-xs leading-relaxed text-indigo-100"
            >
              <strong className="font-semibold text-white">First-time setup:</strong> No Hub
              Super-Admin is configured yet. Visit{" "}
              <a
                href="/super-admin"
                className="font-semibold text-white underline hover:text-indigo-200"
              >
                /super-admin
              </a>{" "}
              to redeem your one-time{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">SA-XXXX-XXXX</code>{" "}
              bootstrap code.
            </div>
          ) : null}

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
          {/* Zero-PII signed-in session bar with copyable Account ID (sub) */}
          <div className="space-y-3 rounded-2xl border border-border bg-surface px-4 py-3.5 shadow-md shadow-black/20">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="flex min-w-0 items-center gap-3">
                <div
                  aria-hidden="true"
                  className="flex h-9 w-9 shrink-0 items-center justify-center rounded-full border border-indigo-400/35 bg-indigo-500/15 text-xs font-bold text-indigo-200"
                >
                  ID
                </div>
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-sm font-semibold text-ink">Signed in</span>
                    {me.is_super_admin ? (
                      <span className="rounded-full border border-indigo-400/40 bg-indigo-500/15 px-2 py-0.5 text-[10px] font-semibold text-indigo-200">
                        Super-Admin
                      </span>
                    ) : null}
                  </div>
                  <div className="text-xs text-muted">
                    Zero Google profile data stored (opaque{" "}
                    <code className="font-mono text-ink">openid</code> session)
                  </div>
                </div>
              </div>

              <div className="flex flex-wrap items-center gap-2">
                {me.is_super_admin ? (
                  <a
                    href="/super-admin"
                    className="rounded-xl border border-indigo-400/40 bg-indigo-500/15 px-3 py-1.5 text-xs font-semibold text-indigo-200 transition hover:bg-indigo-500/25"
                  >
                    Super-Admin →
                  </a>
                ) : null}
                <button
                  type="button"
                  disabled={signingOut}
                  onClick={() => void handleSignOut()}
                  className="rounded-xl border border-border bg-bg px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {signingOut ? "Signing out…" : "Sign out"}
                </button>
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2 rounded-xl border border-border bg-bg px-3 py-2">
              <span className="shrink-0 text-[11px] font-medium text-subtle">
                Account ID (<code className="font-mono text-muted">sub</code>):
              </span>
              <code className="min-w-0 flex-1 break-all font-mono text-xs text-ink">
                {user.sub}
              </code>
              <button
                type="button"
                onClick={() => void handleCopySub()}
                className="shrink-0 rounded-lg border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink transition hover:bg-border"
              >
                {subCopied ? "Copied ✓" : "Copy"}
              </button>
            </div>
          </div>

          {me.needs_bootstrap ? (
            <div
              role="status"
              className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-indigo-400/45 bg-indigo-500/12 px-5 py-4 text-xs leading-relaxed text-indigo-100 shadow-md shadow-black/20"
            >
              <span>
                <strong className="font-semibold text-white">First-time setup:</strong> No Hub
                Super-Admin is configured yet. Redeem your one-time{" "}
                <code className="rounded bg-black/30 px-1 py-0.5 font-mono">SA-XXXX-XXXX</code>{" "}
                bootstrap code on the Super-Admin page.
              </span>
              <a
                href="/super-admin"
                className="shrink-0 rounded-lg bg-accent px-3 py-1.5 text-xs font-semibold text-white transition hover:bg-accent-hover"
              >
                Go to /super-admin →
              </a>
            </div>
          ) : null}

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
                You aren&apos;t an owner or Co-Admin on any arcades yet. Create one or join as a
                Co-Admin below.
              </p>
            ) : (
              <ul className="mt-4 divide-y divide-border">
                {myArcades.map((arcade) => (
                  <ArcadeCard key={arcade.slug} arcade={arcade} host={cfg.host} />
                ))}
              </ul>
            )}
          </section>

          {/* Arcade Invite Code panel (AR- / CO- only) */}
          <section className="rounded-2xl border border-indigo-400/30 bg-gradient-to-br from-indigo-500/10 via-surface to-surface p-5 shadow-lg shadow-black/20 sm:p-6">
            <div>
              <h2 className="text-base font-semibold text-ink">Launch or Join an Arcade</h2>
              <p className="mt-0.5 text-xs text-muted">
                Use an <code className="font-mono text-ink">AR-</code> code to create a new arcade
                or a <code className="font-mono text-ink">CO-</code> code to join as a Co-Admin.
              </p>
            </div>

            <div className="mt-4 inline-flex rounded-xl border border-border bg-bg p-1">
              <button
                type="button"
                onClick={() => {
                  setTab("create");
                  setError("");
                }}
                className={`rounded-lg px-3.5 py-1.5 text-xs font-semibold transition ${
                  tab === "create"
                    ? "bg-accent text-white shadow-sm"
                    : "text-muted hover:text-ink"
                }`}
              >
                Create a New Arcade
              </button>
              <button
                type="button"
                onClick={() => {
                  setTab("coadmin");
                  setError("");
                }}
                className={`rounded-lg px-3.5 py-1.5 text-xs font-semibold transition ${
                  tab === "coadmin"
                    ? "bg-accent text-white shadow-sm"
                    : "text-muted hover:text-ink"
                }`}
              >
                Join as Co-Admin
              </button>
            </div>

            <div className="mt-5">
              {tab === "create" ? (
                <CreateArcadeForm
                  host={cfg.host}
                  requireInviteCode={!me.is_super_admin}
                  active={tab === "create"}
                  submitLabel="Create Arcade"
                  onError={setError}
                  onCreated={(arcade) => {
                    window.location.href = `/admin/${encodeURIComponent(arcade.slug)}`;
                  }}
                />
              ) : (
                <form onSubmit={(e) => void handleRedeemCoAdmin(e)} className="space-y-4">
                  <label className="block max-w-md space-y-1.5">
                    <span className="text-xs font-medium text-muted">Co-Admin Invite Code</span>
                    <input
                      type="text"
                      required
                      value={coAdminCode}
                      onChange={(e) => setCoAdminCode(e.target.value.toUpperCase())}
                      placeholder="CO-XXXX-XXXX"
                      autoComplete="off"
                      autoCapitalize="characters"
                      spellCheck={false}
                      className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 font-mono text-sm tracking-wider text-ink placeholder:tracking-normal placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                    />
                    <span className="block text-[11px] text-subtle">
                      Arcade owners generate one-time{" "}
                      <code className="font-mono text-muted">CO-XXXX-XXXX</code> codes in their
                      arcade&apos;s Admin Console.
                    </span>
                  </label>

                  <button
                    type="submit"
                    disabled={redeemingCoAdmin}
                    className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
                  >
                    {redeemingCoAdmin ? "Joining…" : "Join as Co-Admin"}
                  </button>
                </form>
              )}
            </div>
          </section>
        </div>
      )}

      <footer className="mt-auto flex flex-wrap items-center justify-center gap-2 pt-10 text-xs text-subtle">
        <a
          href="/"
          className="font-medium text-muted transition hover:text-ink hover:underline"
        >
          ← Player Finder
        </a>
        {me?.is_super_admin || me?.needs_bootstrap ? (
          <>
            <span aria-hidden="true">·</span>
            <a
              href="/super-admin"
              className="font-medium text-muted transition hover:text-ink hover:underline"
            >
              Super-Admin
            </a>
          </>
        ) : null}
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
