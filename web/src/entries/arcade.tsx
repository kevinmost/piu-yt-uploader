import { StrictMode, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { AdminView } from "../components/AdminView";
import { BrandHeader } from "../components/BrandHeader";
import { PlayerView } from "../components/PlayerView";
import { createArcadeAPI } from "../lib/api";
import {
  RECENT_ADMIN_KEY,
  RECENT_PLAYER_KEY,
  adminArcadeURL,
  loginURL,
  parseArcadeMeta,
  playerArcadeURL,
  setStoredToken,
  upsertRecentArcade,
} from "../lib/hub";
import type { CabView, JobItem, UserProfile } from "../types";
import "../styles.css";

const JOB_POLL_INTERVAL_MS = 3000;

const AUTH_ERROR_MESSAGES: Record<string, string> = {
  access_denied: "Google sign-in was canceled.",
  expired_state: "Login session expired — please tap Sign in with Google again.",
  invalid_state: "Login verification failed — please try signing in again.",
  exchange_failed: "Could not complete Google sign-in. Check the server OAuth config.",
};

function hasActiveJobs(jobs: JobItem[]): boolean {
  return jobs.some(
    (j) => j.status === "queued" || j.status === "trimming" || j.status === "uploading",
  );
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

function ArcadeApp() {
  const meta = useMemo(() => parseArcadeMeta(), []);
  const api = useMemo(() => createArcadeAPI(meta.api_base), [meta.api_base]);
  const authHref = useMemo(() => loginURL(meta), [meta]);
  const adminLink = useMemo(() => adminArcadeURL(meta), [meta]);
  const playerLink = useMemo(() => playerArcadeURL(meta), [meta]);

  const [loading, setLoading] = useState(true);
  const [alertMsg, setAlertMsg] = useState("");
  const [authenticated, setAuthenticated] = useState(false);
  const [oauthConfigured, setOauthConfigured] = useState(true);
  const [user, setUser] = useState<UserProfile | null>(null);
  const [cabs, setCabs] = useState<CabView[]>([]);
  const [jobs, setJobs] = useState<JobItem[]>([]);
  const [showingAdmin, setShowingAdmin] = useState(meta.mode === "admin");
  const [avatarFailed, setAvatarFailed] = useState(false);
  const [signingOut, setSigningOut] = useState(false);

  const bootStartedRef = useRef(false);

  const refreshMe = useCallback(
    async (isInitial: boolean) => {
      const data = await api.getMe();
      if (!data.authenticated || !data.user) {
        if (meta.api_base) {
          setStoredToken(meta.api_base, "");
        }
        setAuthenticated(false);
        setOauthConfigured(data.oauth_configured !== false);
        setUser(null);
        setCabs([]);
        setJobs([]);
        return;
      }

      setAuthenticated(true);
      setOauthConfigured(data.oauth_configured !== false);
      setUser(data.user);
      setAvatarFailed(false);
      const nextCabs = data.cabs || [];
      setCabs(nextCabs);
      setJobs(data.jobs || []);

      if (isInitial) {
        if (meta.mode === "admin") {
          setShowingAdmin(true);
        } else if (meta.mode === "" && nextCabs.length === 0 && data.user.is_admin) {
          setShowingAdmin(true);
        }
      }
    },
    [api, meta.api_base, meta.mode],
  );

  // One-time startup: persist recent arcade, read auth errors, consume #auth_code, load session.
  useEffect(() => {
    if (bootStartedRef.current) return;
    bootStartedRef.current = true;

    const displayName = meta.arcade_name || meta.arcade_slug || "Stream Cab";
    if (meta.api_base && meta.arcade_slug) {
      document.title =
        meta.mode === "admin" ? `${displayName} Admin — Stream Cab` : `${displayName} — Stream Cab`;
      upsertRecentArcade(meta.mode === "admin" ? RECENT_ADMIN_KEY : RECENT_PLAYER_KEY, {
        slug: meta.arcade_slug,
        name: displayName,
        api_url: meta.api_base,
        lastVisited: Date.now(),
      });
    }

    const run = async () => {
      try {
        // Check ?auth_error=... and strip it cleanly from the URL.
        const searchParams = new URLSearchParams(window.location.search);
        const authErr = searchParams.get("auth_error");
        if (authErr) {
          setAlertMsg(
            AUTH_ERROR_MESSAGES[authErr] || `Sign-in failed (${authErr}). Please try again.`,
          );
          searchParams.delete("auth_error");
          const qs = searchParams.toString();
          window.history.replaceState(
            {},
            "",
            window.location.pathname + (qs ? `?${qs}` : "") + window.location.hash,
          );
        }

        // Consume #auth_code=... from federated OAuth callback.
        const hash = window.location.hash || "";
        if (meta.api_base && hash.includes("auth_code=")) {
          const hashParams = new URLSearchParams(hash.slice(1));
          const code = hashParams.get("auth_code");
          // Strip auth_code from URL bar / history immediately before exchanging.
          window.history.replaceState({}, "", window.location.pathname + window.location.search);
          if (code) {
            try {
              const res = await api.exchangeAuthCode(code);
              if (res.session_token) {
                setStoredToken(meta.api_base, res.session_token);
              } else {
                setAlertMsg("Could not complete sign-in. Please try again.");
              }
            } catch (err) {
              setAlertMsg(
                err instanceof Error
                  ? `Could not complete sign-in: ${err.message}`
                  : "Could not complete sign-in. Please try again.",
              );
            }
          }
        }

        await refreshMe(true);
      } catch (err) {
        setAlertMsg(
          err instanceof Error
            ? `Could not load app state: ${err.message}`
            : "Could not load app state.",
        );
      } finally {
        setLoading(false);
      }
    };

    void run();
  }, [api, meta.api_base, meta.arcade_name, meta.arcade_slug, meta.mode, refreshMe]);

  // Poll /api/me every 3s while any job is active.
  const activeJobs = hasActiveJobs(jobs);
  useEffect(() => {
    if (!authenticated || !activeJobs) return;
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") {
        void refreshMe(false).catch(() => {});
      }
    }, JOB_POLL_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [activeJobs, authenticated, refreshMe]);

  const handleSignOut = async () => {
    setSigningOut(true);
    try {
      await api.logout();
    } catch {
      // Proceed with clearing local token even if server logout fails.
    } finally {
      setStoredToken(meta.api_base, "");
      setAuthenticated(false);
      setUser(null);
      setCabs([]);
      setJobs([]);
      setSigningOut(false);
      window.location.reload();
    }
  };

  const handleNeedsReconnect = useCallback(() => {
    setUser((prev) => (prev ? { ...prev, needs_reconnect: true } : prev));
  }, []);

  const handleCabsChanged = useCallback(() => {
    void refreshMe(false).catch(() => {});
  }, [refreshMe]);

  // Header chrome rules per mode.
  const isFederatedPlayer = meta.mode === "player";
  const isFederatedAdmin = meta.mode === "admin";
  const displayTitle =
    meta.mode === "" ? "Stream Cab" : meta.arcade_name || meta.arcade_slug || "Stream Cab";
  const headerSubtitle = isFederatedAdmin
    ? "Stream Cab · Admin Console"
    : isFederatedPlayer
      ? "Stream Cab · Preview & upload replays"
      : "Preview replays & upload straight to YouTube";
  const backHref = isFederatedAdmin ? "/admin" : "/";
  const headerAction = isFederatedPlayer ? (
    <a
      href="/"
      className="inline-flex items-center rounded-xl border border-border bg-surface px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
    >
      ← Switch Arcade
    </a>
  ) : isFederatedAdmin ? (
    <a
      href={backHref}
      className="inline-flex items-center rounded-xl border border-border bg-surface px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
    >
      ← All Arcades
    </a>
  ) : null;

  return (
    <main className="mx-auto max-w-4xl px-4 py-6 sm:px-6 sm:py-8">
      <BrandHeader title={displayTitle} subtitle={headerSubtitle} action={headerAction} />

      {alertMsg ? (
        <div
          role="alert"
          className="mb-5 flex items-start justify-between gap-3 rounded-2xl border border-danger/35 bg-danger/10 px-4 py-3 text-sm text-red-200"
        >
          <span>{alertMsg}</span>
          <button
            type="button"
            onClick={() => setAlertMsg("")}
            className="shrink-0 text-xs font-medium text-red-200/80 hover:text-white"
          >
            Dismiss
          </button>
        </div>
      ) : null}

      {loading ? (
        <div className="rounded-2xl border border-border bg-surface p-8 text-center text-sm text-muted">
          Loading Stream Cab…
        </div>
      ) : !authenticated || !user ? (
        <section className="rounded-2xl border border-border bg-surface p-6 shadow-xl shadow-black/30 sm:p-8">
          <h2 className="text-xl font-bold tracking-tight text-ink">
            Upload your arcade replays to YouTube Studio
          </h2>
          <p className="mt-2.5 max-w-2xl text-sm leading-relaxed text-muted">
            Sign in once with Google. Approved players can preview 5-minute time-lapses of saved
            OBS arcade replays and upload their clip directly as an{" "}
            <strong className="font-semibold text-ink">Unlisted</strong> video to their personal
            YouTube channel.
          </p>

          {!oauthConfigured ? (
            <div
              role="status"
              className="mt-4 rounded-xl border border-warn/35 bg-warn/10 px-4 py-3 text-xs leading-relaxed text-amber-200"
            >
              Setup almost complete — finish the Google OAuth step in the deploy wizard (or set{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">GOOGLE_CLIENT_ID</code>{" "}
              and{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">GOOGLE_CLIENT_SECRET</code>{" "}
              in Cloud Run) and refresh this page.
            </div>
          ) : (
            <div className="mt-6">
              <a
                href={authHref}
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
                <div className="truncate text-sm font-semibold text-ink">
                  {user.name || user.email || "Google User"}
                </div>
                <div className="truncate text-xs text-muted">{user.email}</div>
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              {isFederatedPlayer && user.is_admin && adminLink ? (
                <a
                  href={adminLink}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="rounded-xl border border-border-strong bg-elevated px-3 py-1.5 text-xs font-medium text-ink transition hover:bg-border"
                >
                  Manage Cabs ↗
                </a>
              ) : null}

              {meta.mode === "" && user.is_admin ? (
                <button
                  type="button"
                  onClick={() => setShowingAdmin((prev) => !prev)}
                  className="rounded-xl border border-border-strong bg-elevated px-3 py-1.5 text-xs font-semibold text-ink transition hover:bg-border"
                >
                  {showingAdmin ? "Back to Replays" : "Admin"}
                </button>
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

          {/* Reconnect Google banner */}
          {user.needs_reconnect ? (
            <div className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-warn/35 bg-warn/10 px-4 py-3 text-sm text-amber-200">
              <span>Your Google YouTube permission needs to be refreshed before uploading.</span>
              <a
                href={authHref}
                className="shrink-0 rounded-xl border border-warn/40 bg-elevated px-3.5 py-1.5 text-xs font-semibold text-ink transition hover:bg-border"
              >
                Reconnect Google
              </a>
            </div>
          ) : null}

          {/* Main view selection */}
          {isFederatedAdmin ? (
            user.is_admin ? (
              <AdminView
                api={api}
                meta={meta}
                isGlobalAdmin={user.is_global_admin}
                onAlert={setAlertMsg}
                onCabsChanged={handleCabsChanged}
              />
            ) : (
              <section className="rounded-2xl border border-border bg-surface p-6 shadow-md shadow-black/20">
                <h2 className="text-base font-semibold text-ink">Admin Access Required</h2>
                <p className="mt-2 text-sm text-muted">
                  Your account (<strong className="font-semibold text-ink">{user.email}</strong>)
                  isn&apos;t listed as an admin for this arcade. Ask an arcade owner to add your
                  email, or switch to the player view to browse replays.
                </p>
                <a
                  href={playerLink || meta.api_base || "/"}
                  className="mt-4 inline-flex items-center rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white transition hover:bg-accent-hover"
                >
                  Open Player View
                </a>
              </section>
            )
          ) : showingAdmin && user.is_admin ? (
            <AdminView
              api={api}
              meta={meta}
              isGlobalAdmin={user.is_global_admin}
              onAlert={setAlertMsg}
              onCabsChanged={handleCabsChanged}
            />
          ) : cabs.length === 0 ? (
            <section className="rounded-2xl border border-border bg-surface p-6 text-center shadow-md shadow-black/20">
              <h2 className="text-base font-semibold text-ink">Waiting for Cab Access</h2>
              <p className="mt-2 text-sm text-muted">
                Your account (<strong className="font-semibold text-ink">{user.email}</strong>)
                isn&apos;t on any cab&apos;s allowlist yet. Ask your arcade admin to add your email.
              </p>
            </section>
          ) : (
            <PlayerView
              api={api}
              meta={meta}
              cabs={cabs}
              jobs={jobs}
              needsReconnect={user.needs_reconnect}
              onJobsUpdated={setJobs}
              onCabsUpdated={setCabs}
              onNeedsReconnect={handleNeedsReconnect}
              onAlert={setAlertMsg}
            />
          )}
        </div>
      )}

      <footer className="mt-10 flex flex-wrap items-center justify-center gap-x-3 gap-y-1 border-t border-border/60 pt-4 text-center text-xs text-subtle">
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
      <ArcadeApp />
    </StrictMode>,
  );
}
