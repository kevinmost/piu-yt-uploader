import { type FormEvent, StrictMode, useCallback, useEffect, useMemo, useRef, useState } from "react";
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
import type { CabView, ClipItem, GameProfile, JobItem, UserProfile } from "../types";
import "../styles.css";

const STATE_POLL_INTERVAL_MS = 3000;

const AUTH_ERROR_MESSAGES: Record<string, string> = {
  access_denied: "Google sign-in was canceled.",
  expired_state: "Login session expired — please tap Sign in with Google again.",
  invalid_state: "Login verification failed — please try signing in again.",
  exchange_failed: "Could not complete Google sign-in. Check the server OAuth configuration.",
  signin_required: "Please sign in with Google before connecting YouTube for this arcade.",
  session_mismatch: "Your Stream Cab session changed while connecting YouTube — please try again.",
  invalid_arcade: "Could not determine which arcade to connect YouTube for.",
};

function hasActiveClips(clips: ClipItem[]): boolean {
  return clips.some(
    (c) => c.status === "queued" || c.status === "extracting" || c.status === "uploading",
  );
}

function hasActiveJobs(jobs: JobItem[]): boolean {
  return jobs.some((j) => j.status === "queued" || j.status === "uploading");
}

function hasPendingMembership(cabs: CabView[]): boolean {
  return cabs.some((c) => c.membership_status === "pending");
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
  const returnTo = useMemo(() => window.location.pathname || `/a/${slug}`, [slug]);
  const authHref = useMemo(() => arcadeLoginURL(slug, returnTo, "signin"), [returnTo, slug]);
  const adminLink = slug ? `/admin/${encodeURIComponent(slug)}` : "/admin";
  const playerLink = slug ? `/a/${encodeURIComponent(slug)}` : "/";

  const [loading, setLoading] = useState(true);
  const [alertMsg, setAlertMsg] = useState("");
  const [authenticated, setAuthenticated] = useState(false);
  const [oauthConfigured, setOauthConfigured] = useState(true);
  const [arcadeName, setArcadeName] = useState(cfg.name || cfg.slug || "Stream Cab");
  const [arcadeTimezone, setArcadeTimezone] = useState("UTC");
  const [user, setUser] = useState<UserProfile | null>(null);
  const [supportedGames, setSupportedGames] = useState<GameProfile[]>([]);
  const [cabs, setCabs] = useState<CabView[]>([]);
  const [clips, setClips] = useState<ClipItem[]>([]);
  const [jobs, setJobs] = useState<JobItem[]>([]);
  const [showingAdmin, setShowingAdmin] = useState(cfg.mode === "admin");
  const [signingOut, setSigningOut] = useState(false);
  const [editingName, setEditingName] = useState(false);
  const [nameDraft, setNameDraft] = useState("");
  const [savingName, setSavingName] = useState(false);

  const bootStartedRef = useRef(false);

  const canAccessAdmin = Boolean(user && (user.is_arcade_admin || user.is_any_cab_admin));
  const sessionDisplayName = useMemo(() => {
    const direct = user?.display_name?.trim();
    if (direct) return direct;
    const withName = cabs.find((c) => c.display_name && c.display_name.trim() !== "");
    return withName ? withName.display_name.trim() : "";
  }, [cabs, user?.display_name]);

  const refreshMe = useCallback(
    async (isInitial: boolean) => {
      const data = await api.getMe();
      const nextName = data.arcade?.name || cfg.name || cfg.slug || "Stream Cab";
      setArcadeName(nextName);
      if (data.arcade?.timezone) setArcadeTimezone(data.arcade.timezone);
      setOauthConfigured(data.oauth_configured !== false);

      if (!data.authenticated || !data.user) {
        setAuthenticated(false);
        setUser(null);
        setSupportedGames([]);
        setCabs([]);
        setClips([]);
        setJobs([]);
        return;
      }

      setAuthenticated(true);
      setUser(data.user);
      setSupportedGames(data.supported_games || []);
      const nextCabs = data.cabs || [];
      setCabs(nextCabs);
      setClips(data.clips || []);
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
          (data.user.is_arcade_admin || data.user.is_any_cab_admin)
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

  // Poll /api/arcades/{slug}/me every 3s while any clip, job, or cab join request is active.
  const shouldPoll = hasActiveClips(clips) || hasActiveJobs(jobs) || hasPendingMembership(cabs);
  useEffect(() => {
    if (!authenticated || !shouldPoll) return;
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") {
        void refreshMe(false).catch(() => {});
      }
    }, STATE_POLL_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [authenticated, refreshMe, shouldPoll]);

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
      setClips([]);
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

  const handleRefreshMe = useCallback(async () => {
    try {
      await refreshMe(false);
    } catch {
      // Next poll or manual refresh will retry.
    }
  }, [refreshMe]);

  const handleSaveDisplayName = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const trimmed = nameDraft.trim();
    if (!trimmed) {
      setAlertMsg("Display name must be between 1 and 40 characters.");
      return;
    }
    setSavingName(true);
    setAlertMsg("");
    try {
      const res = await api.updateProfile({ display_name: trimmed });
      const next = res.display_name || trimmed;
      setUser((prev) => (prev ? { ...prev, display_name: next } : prev));
      setCabs((prev) =>
        prev.map((c) => (c.membership_status !== "none" ? { ...c, display_name: next } : c)),
      );
      setEditingName(false);
      await refreshMe(false);
    } catch (err) {
      setAlertMsg(err instanceof Error ? err.message : "Could not update display name.");
    } finally {
      setSavingName(false);
    }
  };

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
      ? "Stream Cab · DVR timeline & clip extractor"
      : "Scrub recent cabinet footage & save private clips";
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
            Grab your arcade clips in seconds
          </h2>
          <p className="mt-2.5 max-w-2xl text-sm leading-relaxed text-muted">
            Sign in with Google using{" "}
            <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">openid</code>{" "}
            only — Stream Cab never requests your email, name, or profile photo. Pick a cabinet,
            choose a display name, scrub the 6-hour DVR timeline, extract private 24-hour MP4 clips,
            and optionally connect YouTube to upload as{" "}
            <strong className="font-semibold text-ink">Unlisted</strong>.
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
          {/* Zero-PII signed-in session bar */}
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-border bg-surface px-4 py-3 shadow-md shadow-black/20">
            <div className="flex min-w-0 items-center gap-3">
              <div
                aria-hidden="true"
                className="flex h-9 w-9 shrink-0 items-center justify-center rounded-full border border-indigo-400/35 bg-indigo-500/15 text-xs font-bold text-indigo-200"
              >
                {sessionDisplayName ? sessionDisplayName.charAt(0).toUpperCase() : "✓"}
              </div>
              <div className="min-w-0">
                {editingName ? (
                  <form
                    onSubmit={(e) => void handleSaveDisplayName(e)}
                    className="flex flex-wrap items-center gap-1.5"
                  >
                    <input
                      type="text"
                      required
                      minLength={1}
                      maxLength={40}
                      autoFocus
                      value={nameDraft}
                      onChange={(e) => setNameDraft(e.target.value)}
                      placeholder="Display name (1–40 chars)"
                      aria-label="Display name"
                      className="w-44 rounded-lg border border-border-strong bg-bg px-2.5 py-1 text-xs text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                    />
                    <button
                      type="submit"
                      disabled={savingName}
                      className="rounded-lg bg-accent px-2.5 py-1 text-[11px] font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
                    >
                      {savingName ? "Saving…" : "Save"}
                    </button>
                    <button
                      type="button"
                      disabled={savingName}
                      onClick={() => setEditingName(false)}
                      className="rounded-lg border border-border bg-bg px-2 py-1 text-[11px] font-medium text-muted transition hover:border-border-strong hover:text-ink"
                    >
                      Cancel
                    </button>
                  </form>
                ) : (
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="truncate text-sm font-semibold text-ink">
                      {sessionDisplayName || "Signed in"}
                    </span>
                    <button
                      type="button"
                      onClick={() => {
                        setNameDraft(sessionDisplayName);
                        setEditingName(true);
                      }}
                      className="rounded-md border border-border bg-bg px-2 py-0.5 text-[11px] font-medium text-muted transition hover:border-border-strong hover:text-ink"
                    >
                      {sessionDisplayName ? "Edit" : "Set name"}
                    </button>
                  </div>
                )}
                <div className="truncate text-xs text-muted">
                  Private session · Zero Google profile data shared
                </div>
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
                  {showingAdmin ? "Back to Timeline" : "Admin"}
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
                isArcadeAdmin={user.is_arcade_admin}
                onArcadeUpdated={handleArcadeUpdated}
                onAlert={setAlertMsg}
                onCabsChanged={handleCabsChanged}
              />
            ) : (
              <section className="rounded-2xl border border-border bg-surface p-6 shadow-md shadow-black/20">
                <h2 className="text-base font-semibold text-ink">Admin Access Required</h2>
                <p className="mt-2 text-sm text-muted">
                  This account isn&apos;t an admin for this arcade. Ask an arcade owner for a
                  Co-Admin invite code (redeemable at{" "}
                  <a href="/admin" className="text-indigo-300 underline hover:text-indigo-200">
                    /admin
                  </a>
                  ), or switch to the player view to browse cabinets.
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
              isArcadeAdmin={user.is_arcade_admin}
              onArcadeUpdated={handleArcadeUpdated}
              onAlert={setAlertMsg}
              onCabsChanged={handleCabsChanged}
            />
          ) : cabs.length === 0 ? (
            <section className="rounded-2xl border border-border bg-surface p-6 text-center shadow-md shadow-black/20">
              <h2 className="text-base font-semibold text-ink">No Cabinets Yet</h2>
              <p className="mt-2 text-sm text-muted">
                No capture cabinets have been added to {arcadeName} yet. Ask your arcade organizer
                to add one from the Admin Console.
              </p>
            </section>
          ) : (
            <PlayerView
              api={api}
              slug={slug}
              timezone={arcadeTimezone}
              arcadeDisplayName={sessionDisplayName}
              cabs={cabs}
              clips={clips}
              jobs={jobs}
              youtubeConnected={user.youtube_connected}
              needsReconnect={user.needs_reconnect}
              autoSaveSessions={Boolean(user.auto_save_sessions)}
              gameTags={user.game_tags}
              supportedGames={supportedGames}
              onClipsUpdated={setClips}
              onJobsUpdated={setJobs}
              onCabsUpdated={setCabs}
              onNeedsReconnect={handleNeedsReconnect}
              onRefreshMe={handleRefreshMe}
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
      <ArcadeApp />
    </StrictMode>,
  );
}
