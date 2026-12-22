import { StrictMode, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { AdminView } from "../components/AdminView";
import { BrandHeader } from "../components/BrandHeader";
import { PlayerView } from "../components/PlayerView";
import { createArcadeAPI } from "../lib/api";
import {
  RECENT_ADMIN_KEY,
  RECENT_PLAYER_KEY,
  arcadeLoginURL,
  parseHubPageConfig,
  upsertRecentArcade,
} from "../lib/hub";
import type { CabView, JobItem, UserProfile } from "../types";
import "../styles.css";

const JOB_POLL_INTERVAL_MS = 3000;

const AUTH_ERROR_MESSAGES: Record<string, string> = {
  access_denied: "Google sign-in was canceled.",
  expired_state: "Login session expired — please tap Sign in with Google again.",
  invalid_state: "Login verification failed — please try signing in again.",
  exchange_failed: "Could not complete Google sign-in. Check the server OAuth configuration.",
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
  const cfg = useMemo(() => parseHubPageConfig(), []);
  const slug = cfg.slug;
  const api = useMemo(() => createArcadeAPI(slug), [slug]);
  const returnTo = useMemo(() => window.location.pathname || `/${slug}`, [slug]);
  const authHref = useMemo(
    () => arcadeLoginURL(slug, returnTo, "youtube"),
    [returnTo, slug],
  );
  const adminLink = slug ? `/admin/${encodeURIComponent(slug)}` : "/admin";
  const playerLink = slug ? `/${encodeURIComponent(slug)}` : "/";

  const [loading, setLoading] = useState(true);
  const [alertMsg, setAlertMsg] = useState("");
  const [authenticated, setAuthenticated] = useState(false);
  const [oauthConfigured, setOauthConfigured] = useState(true);
  const [arcadeName, setArcadeName] = useState(cfg.name || cfg.slug || "Stream Cab");
  const [user, setUser] = useState<UserProfile | null>(null);
  const [cabs, setCabs] = useState<CabView[]>([]);
  const [jobs, setJobs] = useState<JobItem[]>([]);
  const [showingAdmin, setShowingAdmin] = useState(cfg.mode === "admin");
  const [avatarFailed, setAvatarFailed] = useState(false);
  const [signingOut, setSigningOut] = useState(false);

  const bootStartedRef = useRef(false);

  const canAccessAdmin = Boolean(user && (user.is_global_admin || user.is_any_cab_admin));

  const refreshMe = useCallback(
    async (isInitial: boolean) => {
      const data = await api.getMe();
      const nextName = data.arcade?.name || cfg.name || cfg.slug || "Stream Cab";
      setArcadeName(nextName);
      setOauthConfigured(data.oauth_configured !== false);

      if (!data.authenticated || !data.user) {
        setAuthenticated(false);
        setUser(null);
        setCabs([]);
        setJobs([]);
        return;
      }

      setAuthenticated(true);
      setUser(data.user);
      setAvatarFailed(false);
      const nextCabs = data.cabs || [];
      setCabs(nextCabs);
      setJobs(data.jobs || []);

      if (slug) {
        document.title =
          cfg.mode === "admin" ? `${nextName} Admin — Stream Cab` : `${nextName} — Stream Cab`;
        upsertRecentArcade(cfg.mode === "admin" ? RECENT_ADMIN_KEY : RECENT_PLAYER_KEY, {
          slug,
          name: nextName,
          lastVisited: Date.now(),
        });
      }

      if (isInitial) {
        if (cfg.mode === "admin") {
          setShowingAdmin(true);
        } else if (
          cfg.mode === "" &&
          nextCabs.length === 0 &&
          (data.user.is_global_admin || data.user.is_any_cab_admin)
        ) {
          setShowingAdmin(true);
        }
      }
    },
    [api, cfg.mode, cfg.name, cfg.slug, slug],
  );

  // One-time startup: persist recent arcade, read auth errors, load session.
  useEffect(() => {
    if (bootStartedRef.current) return;
    bootStartedRef.current = true;

    const initialName = cfg.name || cfg.slug || "Stream Cab";
    if (slug) {
      document.title =
        cfg.mode === "admin" ? `${initialName} Admin — Stream Cab` : `${initialName} — Stream Cab`;
      upsertRecentArcade(cfg.mode === "admin" ? RECENT_ADMIN_KEY : RECENT_PLAYER_KEY, {
        slug,
        name: initialName,
        lastVisited: Date.now(),
      });
    }

    const run = async () => {
      try {
        if (!slug) {
          setAlertMsg("Missing arcade identifier.");
          return;
        }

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
  }, [cfg.mode, cfg.name, cfg.slug, refreshMe, slug]);

  // Poll /api/arcades/{slug}/me every 3s while any job is active.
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
      // Reload even if logout request fails so session state resets cleanly.
    } finally {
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

  const handleArcadeUpdated = useCallback(
    (name: string) => {
      if (!name) return;
      setArcadeName(name);
      if (slug) {
        document.title =
          cfg.mode === "admin" ? `${name} Admin — Stream Cab` : `${name} — Stream Cab`;
        upsertRecentArcade(cfg.mode === "admin" ? RECENT_ADMIN_KEY : RECENT_PLAYER_KEY, {
          slug,
          name,
          lastVisited: Date.now(),
        });
      }
    },
    [cfg.mode, slug],
  );

  const isAdminMode = cfg.mode === "admin";
  const isPlayerMode = cfg.mode === "player";
  const headerSubtitle = isAdminMode
    ? "Stream Cab · Admin Console"
    : isPlayerMode
      ? "Stream Cab · Preview & upload replays"
      : "Preview replays & upload straight to YouTube";
  const headerAction = isPlayerMode ? (
    <a
      href="/"
      className="inline-flex items-center rounded-xl border border-border bg-surface px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
    >
      ← Switch Arcade
    </a>
  ) : isAdminMode ? (
    <a
      href="/admin"
      className="inline-flex items-center rounded-xl border border-border bg-surface px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
    >
      ← All Arcades
    </a>
  ) : null;

  return (
    <main className="mx-auto max-w-4xl px-4 py-6 sm:px-6 sm:py-8">
      <BrandHeader title={arcadeName} subtitle={headerSubtitle} action={headerAction} />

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
              Google OAuth is not configured on this server yet. Set{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">GOOGLE_CLIENT_ID</code>{" "}
              and{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">GOOGLE_CLIENT_SECRET</code>{" "}
              and refresh this page.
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
              {isPlayerMode && canAccessAdmin ? (
                <a
                  href={adminLink}
                  className="rounded-xl border border-border-strong bg-elevated px-3 py-1.5 text-xs font-medium text-ink transition hover:bg-border"
                >
                  Manage Cabs →
                </a>
              ) : null}

              {cfg.mode === "" && canAccessAdmin ? (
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

          {/* Main view selection */}
          {isAdminMode ? (
            canAccessAdmin ? (
              <AdminView
                api={api}
                slug={slug}
                baseUrl={cfg.base_url}
                githubRepo={cfg.github_repo}
                isArcadeAdmin={user.is_global_admin}
                onArcadeUpdated={handleArcadeUpdated}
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
                  href={playerLink}
                  className="mt-4 inline-flex items-center rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white transition hover:bg-accent-hover"
                >
                  Open Player View
                </a>
              </section>
            )
          ) : showingAdmin && canAccessAdmin ? (
            <AdminView
              api={api}
              slug={slug}
              baseUrl={cfg.base_url}
              githubRepo={cfg.github_repo}
              isArcadeAdmin={user.is_global_admin}
              onArcadeUpdated={handleArcadeUpdated}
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
              slug={slug}
              cabs={cabs}
              jobs={jobs}
              youtubeConnected={user.youtube_connected}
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
