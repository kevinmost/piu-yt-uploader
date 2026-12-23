import "../styles.css";

import { type FormEvent, StrictMode, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";

import { BrandHeader } from "../components/BrandHeader";
import { APIError, platformAPI } from "../lib/api";
import {
  copyToClipboard,
  formatExpiresIn,
  formatRelativeTime,
  parseHubPageConfig,
  slugify,
} from "../lib/hub";
import { detectTimezone, ensureTimezoneOption, getSortedTimezones } from "../lib/timezones";
import type { InviteCodeItem, PlatformArcadeSummary, PlatformMeResponse } from "../types";

const AUTH_ERROR_MESSAGES: Record<string, string> = {
  access_denied: "Google sign-in was canceled.",
  expired_state: "Login session expired — please tap Sign in with Google again.",
  invalid_state: "Login verification failed — please try signing in again.",
  exchange_failed: "Could not complete Google sign-in. Please check server OAuth configuration.",
};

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

type RedeemTab = "create" | "redeem";

function inviteStatus(inv: InviteCodeItem): { label: string; className: string; active: boolean } {
  if (inv.redeemed_at && !inv.redeemed_at.startsWith("0001-")) {
    return {
      label: `Redeemed ${formatRelativeTime(inv.redeemed_at)}`,
      className: "border-border-strong bg-elevated text-muted",
      active: false,
    };
  }
  const exp = new Date(inv.expires_at).getTime();
  if (!Number.isNaN(exp) && exp < Date.now()) {
    return {
      label: "Expired",
      className: "border-danger/30 bg-danger/10 text-red-200",
      active: false,
    };
  }
  const inLabel = formatExpiresIn(inv.expires_at);
  return {
    label: inLabel ? `Active · expires ${inLabel}` : "Active",
    className: "border-ok/35 bg-ok/12 text-emerald-200",
    active: true,
  };
}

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
        <div className="truncate text-sm font-semibold text-ink">{arcade.name || arcade.slug}</div>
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
  const [signingOut, setSigningOut] = useState(false);
  const [subCopied, setSubCopied] = useState(false);

  // Redeem Invite Code panel
  const [redeemTab, setRedeemTab] = useState<RedeemTab>("create");

  // Create arcade form state
  const [createInviteCode, setCreateInviteCode] = useState("");
  const [name, setName] = useState("");
  const [slug, setSlug] = useState("");
  const [slugEditedManually, setSlugEditedManually] = useState(false);
  const [slugStatus, setSlugStatus] = useState<SlugStatus>({ state: "idle" });
  const [timezone, setTimezone] = useState(detectedTZ);
  const [titlePrefix, setTitlePrefix] = useState("Cab Replay");
  const [creating, setCreating] = useState(false);

  // Redeem Admin Invite state (accepts super_admin or arcade_coadmin codes)
  const [adminInviteCode, setAdminInviteCode] = useState("");
  const [redeemingAdminInvite, setRedeemingAdminInvite] = useState(false);

  // Super-Admin invite codes & roster state
  const [newInviteKind, setNewInviteKind] = useState<"arcade_create" | "super_admin">(
    "arcade_create",
  );
  const [newInviteLabel, setNewInviteLabel] = useState("");
  const [generatingInvite, setGeneratingInvite] = useState(false);
  const [freshInviteCode, setFreshInviteCode] = useState("");
  const [copiedCode, setCopiedCode] = useState("");
  const [revokingCodes, setRevokingCodes] = useState<Record<string, boolean>>({});
  const [removingSubs, setRemovingSubs] = useState<Record<string, boolean>>({});
  const [deletingSlugs, setDeletingSlugs] = useState<Record<string, boolean>>({});

  const slugCheckSeqRef = useRef(0);
  const bootstrapAutoSelectedRef = useRef(false);

  const loadMe = useCallback(async () => {
    const data = await platformAPI.getMe();
    setMe(data);
    if (data.needs_bootstrap && !bootstrapAutoSelectedRef.current) {
      bootstrapAutoSelectedRef.current = true;
      setRedeemTab("redeem");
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
    if (!me?.authenticated || redeemTab !== "create") {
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
  }, [me?.authenticated, redeemTab, slug]);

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

  async function handleCopySub() {
    const sub = me?.user?.sub || "";
    if (!sub) return;
    if (await copyToClipboard(sub)) {
      setSubCopied(true);
      window.setTimeout(() => setSubCopied(false), 1500);
    }
  }

  async function handleCopyCode(code: string) {
    if (!code) return;
    if (await copyToClipboard(code)) {
      setCopiedCode(code);
      window.setTimeout(() => setCopiedCode((curr) => (curr === code ? "" : curr)), 1500);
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

    const cleanCode = createInviteCode.trim().toUpperCase();
    const cleanName = name.trim();
    const cleanSlug = slug.trim().toLowerCase();
    const cleanPrefix = titlePrefix.trim() || "Cab Replay";

    if (!me?.is_super_admin && !cleanCode) {
      setError("Enter a one-time arcade creation invite code.");
      return;
    }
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
        invite_code: cleanCode,
        name: cleanName,
        slug: cleanSlug,
        timezone,
        title_prefix: cleanPrefix,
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

  async function handleRedeemInvite(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    setStatus("");
    const cleanCode = adminInviteCode.trim().toUpperCase();
    if (!cleanCode) {
      setError("Enter a one-time Super-Admin or Co-Admin invite code.");
      return;
    }
    setRedeemingAdminInvite(true);
    try {
      const res = await platformAPI.redeemInvite(cleanCode);
      if (res.kind === "super_admin") {
        setAdminInviteCode("");
        await loadMe();
        setStatus("You are now a Hub Super-Admin.");
      } else if (res.kind === "arcade_coadmin" && res.arcade) {
        window.location.href = `/admin/${encodeURIComponent(res.arcade.slug)}`;
        return;
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not redeem invite code.");
    } finally {
      setRedeemingAdminInvite(false);
    }
  }

  async function handleGenerateInvite(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");
    setStatus("");
    setGeneratingInvite(true);
    try {
      const { invite } = await platformAPI.createInvite(newInviteLabel.trim(), newInviteKind);
      setNewInviteLabel("");
      setFreshInviteCode(invite.code);
      setMe((prev) =>
        prev ? { ...prev, invite_codes: [invite, ...(prev.invite_codes || [])] } : prev,
      );
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to generate invite code.");
    } finally {
      setGeneratingInvite(false);
    }
  }

  async function handleRevokeInvite(code: string) {
    setError("");
    setStatus("");
    setRevokingCodes((prev) => ({ ...prev, [code]: true }));
    try {
      await platformAPI.deleteInvite(code);
      setMe((prev) =>
        prev
          ? {
              ...prev,
              invite_codes: (prev.invite_codes || []).filter((inv) => inv.code !== code),
            }
          : prev,
      );
      if (freshInviteCode === code) setFreshInviteCode("");
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to revoke invite code.");
    } finally {
      setRevokingCodes((prev) => {
        const next = { ...prev };
        delete next[code];
        return next;
      });
    }
  }

  async function handleRemoveSuperAdmin(targetSub: string) {
    const label = targetSub === me?.user?.sub ? "yourself" : targetSub;
    if (!window.confirm(`Remove Hub Super-Admin access from ${label}?`)) {
      return;
    }
    setError("");
    setStatus("");
    setRemovingSubs((prev) => ({ ...prev, [targetSub]: true }));
    try {
      await platformAPI.removeSuperAdmin(targetSub);
      await loadMe();
      setStatus(`Removed super-admin access from ${label}.`);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to remove super-admin.");
    } finally {
      setRemovingSubs((prev) => {
        const next = { ...prev };
        delete next[targetSub];
        return next;
      });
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
  const inviteCodes = me?.invite_codes || [];
  const superAdminSubs = me?.super_admin_subs || [];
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
            Sign in with Google to view arcades you manage, redeem an invite code, or join as a
            Co-Admin. Only{" "}
            <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">openid</code> is
            requested — Stream Cab never asks for your email, name, or profile photo.
          </p>

          {me?.needs_bootstrap ? (
            <div
              role="status"
              className="mt-4 rounded-xl border border-indigo-400/40 bg-indigo-500/10 px-4 py-3 text-xs leading-relaxed text-indigo-100"
            >
              <strong className="font-semibold text-white">First-time setup:</strong> No Hub
              Super-Admin is configured yet. Sign in with Google, grab the one-time{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">SC-XXXX-XXXX</code>{" "}
              bootstrap invite code from server startup logs (run{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">mise run hub:logs</code>{" "}
              on Cloud Run or check stdout locally), and redeem it under{" "}
              <strong>Redeem Admin Invite</strong>.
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

              <button
                type="button"
                disabled={signingOut}
                onClick={() => void handleSignOut()}
                className="rounded-xl border border-border bg-bg px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
              >
                {signingOut ? "Signing out…" : "Sign out"}
              </button>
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
                You aren&apos;t an owner or Co-Admin on any arcades yet. Redeem an invite code below
                to get started.
              </p>
            ) : (
              <ul className="mt-4 divide-y divide-border">
                {myArcades.map((arcade) => (
                  <ArcadeCard key={arcade.slug} arcade={arcade} host={cfg.host} />
                ))}
              </ul>
            )}
          </section>

          {me.needs_bootstrap ? (
            <div
              role="status"
              className="rounded-2xl border border-indigo-400/45 bg-indigo-500/12 px-5 py-4 text-xs leading-relaxed text-indigo-100 shadow-md shadow-black/20"
            >
              <strong className="font-semibold text-white">First-time setup:</strong> No Hub
              Super-Admin is configured yet. Find the one-time{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">SC-XXXX-XXXX</code>{" "}
              bootstrap invite code in your server startup logs (run{" "}
              <code className="rounded bg-black/30 px-1 py-0.5 font-mono">mise run hub:logs</code>{" "}
              on Cloud Run or check stdout locally) and redeem it in{" "}
              <strong>Redeem Admin Invite</strong> below.
            </div>
          ) : null}

          {/* Redeem Invite Code panel */}
          <section className="rounded-2xl border border-indigo-400/30 bg-gradient-to-br from-indigo-500/10 via-surface to-surface p-5 shadow-lg shadow-black/20 sm:p-6">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div>
                <h2 className="text-base font-semibold text-ink">Redeem Invite Code</h2>
                <p className="mt-0.5 text-xs text-muted">
                  Use a one-time code to launch a new arcade, claim Hub Super-Admin access, or join
                  an arcade as Co-Admin.
                </p>
              </div>
            </div>

            {/* Segmented mode toggle */}
            <div className="mt-4 inline-flex rounded-xl border border-border bg-bg p-1">
              <button
                type="button"
                onClick={() => {
                  setRedeemTab("create");
                  setError("");
                }}
                className={`rounded-lg px-3.5 py-1.5 text-xs font-semibold transition ${
                  redeemTab === "create"
                    ? "bg-accent text-white shadow-sm"
                    : "text-muted hover:text-ink"
                }`}
              >
                Create a New Arcade
              </button>
              <button
                type="button"
                onClick={() => {
                  setRedeemTab("redeem");
                  setError("");
                }}
                className={`rounded-lg px-3.5 py-1.5 text-xs font-semibold transition ${
                  redeemTab === "redeem"
                    ? "bg-accent text-white shadow-sm"
                    : "text-muted hover:text-ink"
                }`}
              >
                Redeem Admin Invite
              </button>
            </div>

            {redeemTab === "create" ? (
              <form onSubmit={(e) => void handleCreateArcade(e)} className="mt-5 space-y-4">
                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">
                    Invite Code{" "}
                    {me.is_super_admin ? (
                      <span className="text-indigo-300">(Optional for Super-Admin)</span>
                    ) : null}
                  </span>
                  <input
                    type="text"
                    required={!me.is_super_admin}
                    value={createInviteCode}
                    onChange={(e) => setCreateInviteCode(e.target.value.toUpperCase())}
                    placeholder={me.is_super_admin ? "Optional — leave blank to skip" : "SC-XXXX-XXXX"}
                    autoComplete="off"
                    autoCapitalize="characters"
                    spellCheck={false}
                    className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 font-mono text-sm tracking-wider text-ink placeholder:tracking-normal placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                  />
                </label>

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
                    <span className="text-xs font-medium text-muted">IANA Timezone</span>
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
                    <span className="text-xs font-medium text-muted">Default Title Prefix</span>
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
            ) : (
              <form onSubmit={(e) => void handleRedeemInvite(e)} className="mt-5 space-y-4">
                <label className="block max-w-md space-y-1.5">
                  <span className="text-xs font-medium text-muted">Admin Invite Code</span>
                  <input
                    type="text"
                    required
                    value={adminInviteCode}
                    onChange={(e) => setAdminInviteCode(e.target.value.toUpperCase())}
                    placeholder="SC-XXXX-XXXX"
                    autoComplete="off"
                    autoCapitalize="characters"
                    spellCheck={false}
                    className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 font-mono text-sm tracking-wider text-ink placeholder:tracking-normal placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                  />
                  <span className="block text-[11px] text-subtle">
                    Accepts either a one-time <strong>Super-Admin</strong> invite / bootstrap code
                    or an <strong>Arcade Co-Admin</strong> invite code.
                  </span>
                </label>

                <button
                  type="submit"
                  disabled={redeemingAdminInvite}
                  className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
                >
                  {redeemingAdminInvite ? "Redeeming…" : "Redeem Invite"}
                </button>
              </form>
            )}
          </section>

          {/* Super-Admin controls */}
          {me.is_super_admin ? (
            <section className="space-y-5 rounded-2xl border border-indigo-400/30 bg-surface p-5 shadow-lg shadow-black/20 sm:p-6">
              <div>
                <h2 className="text-base font-semibold text-ink">Super-Admin</h2>
                <p className="mt-0.5 text-xs text-muted">
                  Issue one-time arcade creation or super-admin invite codes, manage Hub
                  Super-Admins, and oversee every arcade on this instance.
                </p>
              </div>

              {/* Generate arcade_create / super_admin invites */}
              <div className="space-y-3">
                <h3 className="text-sm font-semibold text-ink">Invite Codes</h3>
                <form
                  onSubmit={(e) => void handleGenerateInvite(e)}
                  className="flex flex-col gap-2 sm:flex-row"
                >
                  <select
                    aria-label="Invite kind"
                    value={newInviteKind}
                    onChange={(e) =>
                      setNewInviteKind(e.target.value as "arcade_create" | "super_admin")
                    }
                    className="shrink-0 rounded-xl border border-border-strong bg-bg px-3 py-2 text-xs font-semibold text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                  >
                    <option value="arcade_create">Arcade Creation</option>
                    <option value="super_admin">Hub Super-Admin</option>
                  </select>
                  <input
                    type="text"
                    maxLength={60}
                    value={newInviteLabel}
                    onChange={(e) => setNewInviteLabel(e.target.value)}
                    placeholder={
                      newInviteKind === "super_admin"
                        ? "Optional label (e.g. Co-owner)"
                        : "Optional label (e.g. Round1 Downtown)"
                    }
                    className="min-w-0 flex-1 rounded-xl border border-border-strong bg-bg px-3.5 py-2 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                  />
                  <button
                    type="submit"
                    disabled={generatingInvite}
                    className="shrink-0 rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
                  >
                    {generatingInvite ? "Generating…" : "Generate Invite Code"}
                  </button>
                </form>

                {freshInviteCode ? (
                  <div className="flex flex-wrap items-center gap-2 rounded-xl border border-ok/35 bg-ok/10 px-3.5 py-2.5">
                    <span className="text-xs text-emerald-200">New code:</span>
                    <code className="flex-1 font-mono text-sm font-semibold tracking-wider text-white">
                      {freshInviteCode}
                    </code>
                    <button
                      type="button"
                      onClick={() => void handleCopyCode(freshInviteCode)}
                      className="rounded-lg border border-ok/40 bg-elevated px-3 py-1 text-xs font-medium text-ink transition hover:bg-border"
                    >
                      {copiedCode === freshInviteCode ? "Copied ✓" : "Copy Code"}
                    </button>
                  </div>
                ) : null}

                {inviteCodes.length === 0 ? (
                  <p className="text-xs text-subtle">No invite codes issued yet.</p>
                ) : (
                  <ul className="divide-y divide-border rounded-xl border border-border bg-bg/50">
                    {inviteCodes.map((inv) => {
                      const st = inviteStatus(inv);
                      const revoking = Boolean(revokingCodes[inv.code]);
                      const isSuperInvite = inv.kind === "super_admin";
                      return (
                        <li
                          key={inv.code}
                          className="flex flex-wrap items-center justify-between gap-2.5 px-3 py-2.5"
                        >
                          <div className="min-w-0">
                            <div className="flex flex-wrap items-center gap-2">
                              <code className="font-mono text-xs font-semibold text-ink">
                                {inv.code}
                              </code>
                              <span
                                className={`rounded-full border px-2 py-0.5 text-[10px] font-semibold ${
                                  isSuperInvite
                                    ? "border-indigo-400/40 bg-indigo-500/15 text-indigo-200"
                                    : "border-border-strong bg-elevated text-muted"
                                }`}
                              >
                                {isSuperInvite ? "Super-Admin" : "Arcade"}
                              </span>
                              <span
                                className={`rounded-full border px-2 py-0.5 text-[10px] font-medium ${st.className}`}
                              >
                                {st.label}
                              </span>
                            </div>
                            {inv.label ? (
                              <div className="mt-0.5 truncate text-xs text-subtle">{inv.label}</div>
                            ) : null}
                          </div>
                          {st.active ? (
                            <div className="flex shrink-0 items-center gap-2">
                              <button
                                type="button"
                                onClick={() => void handleCopyCode(inv.code)}
                                className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink transition hover:bg-border"
                              >
                                {copiedCode === inv.code ? "Copied ✓" : "Copy"}
                              </button>
                              <button
                                type="button"
                                disabled={revoking}
                                onClick={() => void handleRevokeInvite(inv.code)}
                                className="rounded-lg border border-danger/40 bg-danger/15 px-2.5 py-1 text-[11px] font-semibold text-red-200 transition hover:bg-danger/25 disabled:cursor-not-allowed disabled:opacity-50"
                              >
                                {revoking ? "Revoking…" : "Revoke"}
                              </button>
                            </div>
                          ) : null}
                        </li>
                      );
                    })}
                  </ul>
                )}
              </div>

              {/* Hub Super-Admins */}
              <div className="border-t border-border pt-5">
                <div className="flex items-baseline justify-between gap-2">
                  <h3 className="text-sm font-semibold text-ink">Hub Super-Admins</h3>
                  <span className="text-xs text-subtle">{superAdminSubs.length} total</span>
                </div>
                <p className="mt-0.5 text-xs text-subtle">
                  Identified strictly by opaque Google <code className="font-mono">sub</code> IDs.
                  At least one super-admin must remain.
                </p>
                {superAdminSubs.length === 0 ? (
                  <p className="mt-3 text-xs text-subtle">No super-admins configured.</p>
                ) : (
                  <ul className="mt-3 divide-y divide-border rounded-xl border border-border bg-bg/50">
                    {superAdminSubs.map((sub) => {
                      const isSelf = sub === user.sub;
                      const removing = Boolean(removingSubs[sub]);
                      const canRemove = superAdminSubs.length > 1;
                      return (
                        <li
                          key={sub}
                          className="flex flex-wrap items-center justify-between gap-2.5 px-3 py-2.5"
                        >
                          <div className="flex min-w-0 items-center gap-2">
                            <code className="break-all font-mono text-xs text-ink">{sub}</code>
                            {isSelf ? (
                              <span className="shrink-0 rounded-full border border-indigo-400/40 bg-indigo-500/15 px-2 py-0.5 text-[10px] font-semibold text-indigo-200">
                                You
                              </span>
                            ) : null}
                          </div>
                          <button
                            type="button"
                            disabled={!canRemove || removing}
                            title={
                              canRemove
                                ? "Remove super-admin access"
                                : "Cannot remove the last super-admin"
                            }
                            onClick={() => void handleRemoveSuperAdmin(sub)}
                            className="shrink-0 rounded-lg border border-danger/40 bg-danger/15 px-2.5 py-1 text-[11px] font-semibold text-red-200 transition hover:bg-danger/25 disabled:cursor-not-allowed disabled:opacity-45"
                          >
                            {removing ? "Removing…" : "Remove"}
                          </button>
                        </li>
                      );
                    })}
                  </ul>
                )}
              </div>

              {/* All Arcades */}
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
