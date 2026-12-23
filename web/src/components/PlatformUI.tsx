import { type FormEvent, useEffect, useMemo, useRef, useState } from "react";

import { APIError, platformAPI } from "../lib/api";
import { formatExpiresIn, formatRelativeTime, slugify } from "../lib/hub";
import { detectTimezone, ensureTimezoneOption, getSortedTimezones } from "../lib/timezones";
import type { InviteCodeItem, PlatformArcadeSummary } from "../types";

export const AUTH_ERROR_MESSAGES: Record<string, string> = {
  access_denied: "Google sign-in was canceled.",
  expired_state: "Login session expired — please tap Sign in with Google again.",
  invalid_state: "Login verification failed — please try signing in again.",
  exchange_failed: "Could not complete Google sign-in. Please check server OAuth configuration.",
};

export function GoogleIcon() {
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

export function inviteStatus(inv: InviteCodeItem): {
  label: string;
  className: string;
  active: boolean;
} {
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

export function ArcadeCard({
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
          {host}/a/{arcade.slug}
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
          href={`/a/${encodeURIComponent(arcade.slug)}`}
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

type SlugStatus =
  | { state: "idle" }
  | { state: "checking" }
  | { state: "available"; slug: string }
  | { state: "unavailable"; slug: string; message: string };

export function CreateArcadeForm({
  host,
  requireInviteCode,
  active,
  submitLabel = "Create Arcade",
  onError,
  onCreated,
}: {
  host: string;
  requireInviteCode: boolean;
  active: boolean;
  submitLabel?: string;
  onError: (msg: string) => void;
  onCreated: (arcade: PlatformArcadeSummary) => void;
}) {
  const detectedTZ = useMemo(() => detectTimezone(), []);
  const timezoneOptions = useMemo(
    () => ensureTimezoneOption(getSortedTimezones(), detectedTZ),
    [detectedTZ],
  );

  const [inviteCode, setInviteCode] = useState("");
  const [name, setName] = useState("");
  const [slug, setSlug] = useState("");
  const [slugEditedManually, setSlugEditedManually] = useState(false);
  const [slugStatus, setSlugStatus] = useState<SlugStatus>({ state: "idle" });
  const [timezone, setTimezone] = useState(detectedTZ);
  const [titlePrefix, setTitlePrefix] = useState("Cab Replay");
  const [creating, setCreating] = useState(false);
  const slugCheckSeqRef = useRef(0);

  useEffect(() => {
    if (!active) {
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
  }, [active, slug]);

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

  async function handleSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    onError("");

    const cleanCode = inviteCode.trim().toUpperCase();
    const cleanName = name.trim();
    const cleanSlug = slug.trim().toLowerCase();
    const cleanPrefix = titlePrefix.trim() || "Cab Replay";

    if (requireInviteCode && !cleanCode) {
      onError("Enter a one-time arcade creation invite code (AR-XXXX-XXXX).");
      return;
    }
    if (!cleanName) {
      onError("Enter an arcade name.");
      return;
    }
    if (!cleanSlug) {
      onError("Enter a URL slug.");
      return;
    }
    if (slugStatus.state === "unavailable" && slugStatus.slug === cleanSlug) {
      onError(slugStatus.message);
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
      setInviteCode("");
      setName("");
      setSlug("");
      setSlugEditedManually(false);
      setSlugStatus({ state: "idle" });
      onCreated(res.arcade);
    } catch (err) {
      if (err instanceof APIError) {
        onError(err.message || "Could not create arcade.");
      } else {
        onError(err instanceof Error ? err.message : "Could not create arcade.");
      }
    } finally {
      setCreating(false);
    }
  }

  return (
    <form onSubmit={(e) => void handleSubmit(e)} className="space-y-4">
      {requireInviteCode ? (
        <label className="block space-y-1.5">
          <span className="text-xs font-medium text-muted">Arcade Creation Invite Code</span>
          <input
            type="text"
            required
            value={inviteCode}
            onChange={(e) => setInviteCode(e.target.value.toUpperCase())}
            placeholder="AR-XXXX-XXXX"
            autoComplete="off"
            autoCapitalize="characters"
            spellCheck={false}
            className="w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 font-mono text-sm tracking-wider text-ink placeholder:tracking-normal placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
          />
          <span className="block text-[11px] text-subtle">
            Arcade creation codes start with <code className="font-mono text-muted">AR-</code>.
          </span>
        </label>
      ) : null}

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
              /a/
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
              Available: {host}/a/{slugStatus.slug}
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
          creating || slugStatus.state === "checking" || slugStatus.state === "unavailable"
        }
        className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
      >
        {creating ? "Creating Arcade…" : submitLabel}
      </button>
    </form>
  );
}
