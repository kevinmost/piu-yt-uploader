import "../styles.css";

import {
  type DragEvent,
  type FormEvent,
  type KeyboardEvent,
  StrictMode,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { createRoot } from "react-dom/client";

import { BrandHeader } from "../components/BrandHeader";
import { APIError, hubAPI } from "../lib/api";
import {
  copyToClipboard,
  parseHubPageConfig,
  RECENT_ADMIN_KEY,
  slugify,
  trimTrailingSlash,
  upsertRecentArcade,
} from "../lib/hub";
import type {
  BillingStatus,
  DeployProgressEvent,
  DeployResult,
  HubMeResponse,
  HubPageConfig,
  ProjectSummary,
} from "../types";

const STEP_LABELS: Record<string, string> = {
  release: "Release Tag",
  apis: "Enable GCP APIs",
  firestore: "Firestore Database",
  registry: "Artifact Registry Mirror",
  storage: "Cloud Storage Bucket",
  secrets: "Secret Manager Keys",
  iam: "IAM Permissions",
  cloudrun: "Cloud Run Service",
  scheduler: "Nightly Auto-Update",
  directory: "Hub Directory Entry",
};

const GCP_REGIONS = [
  { value: "us-central1", label: "us-central1 (Iowa)" },
  { value: "us-east1", label: "us-east1 (S. Carolina)" },
  { value: "us-east4", label: "us-east4 (N. Virginia)" },
  { value: "us-west1", label: "us-west1 (Oregon)" },
  { value: "us-west2", label: "us-west2 (Los Angeles)" },
  { value: "europe-west1", label: "europe-west1 (Belgium)" },
  { value: "europe-west4", label: "europe-west4 (Netherlands)" },
  { value: "asia-northeast1", label: "asia-northeast1 (Tokyo)" },
  { value: "asia-east1", label: "asia-east1 (Taiwan)" },
] as const;

type SlugCheckState =
  | { kind: "idle" }
  | { kind: "checking" }
  | { kind: "available" }
  | { kind: "owned" }
  | { kind: "error"; message: string }
  | { kind: "warn"; message: string };

type TimezoneOption = {
  value: string;
  label: string;
  offsetMinutes: number;
};

const FALLBACK_TIMEZONES = [
  "UTC",
  "Pacific/Honolulu",
  "America/Anchorage",
  "America/Los_Angeles",
  "America/Denver",
  "America/Chicago",
  "America/New_York",
  "Europe/London",
  "Europe/Berlin",
  "Asia/Tokyo",
  "Asia/Seoul",
  "Australia/Sydney",
];

function detectTimezone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "America/New_York";
  } catch {
    return "America/New_York";
  }
}

function parseOffsetMinutes(tz: string, now: Date): number {
  try {
    const parts = new Intl.DateTimeFormat("en-US", {
      timeZone: tz,
      timeZoneName: "shortOffset",
    }).formatToParts(now);
    const raw = parts.find((p) => p.type === "timeZoneName")?.value ?? "";
    const normalized = raw.replace(/\u2212/g, "-").trim();
    if (!normalized || normalized === "GMT" || normalized === "UTC") {
      return 0;
    }
    const match = normalized.match(/^(?:GMT|UTC)([+-])(\d{1,2})(?::(\d{2}))?$/);
    if (!match) {
      return 0;
    }
    const sign = match[1] === "-" ? -1 : 1;
    const hours = Number(match[2]);
    const minutes = match[3] ? Number(match[3]) : 0;
    return sign * (hours * 60 + minutes);
  } catch {
    return 0;
  }
}

function formatUTCOffset(offsetMinutes: number): string {
  const sign = offsetMinutes < 0 ? "-" : "+";
  const abs = Math.abs(offsetMinutes);
  const hours = String(Math.floor(abs / 60)).padStart(2, "0");
  const minutes = String(abs % 60).padStart(2, "0");
  return `UTC${sign}${hours}:${minutes}`;
}

function buildTimezoneOptions(detectedTz: string): TimezoneOption[] {
  const supported = (
    Intl as unknown as { supportedValuesOf?: (key: string) => string[] }
  ).supportedValuesOf?.("timeZone");
  const zoneSet = new Set<string>(supported && supported.length > 0 ? supported : FALLBACK_TIMEZONES);
  if (detectedTz) {
    zoneSet.add(detectedTz);
  }
  const now = new Date();
  const options: TimezoneOption[] = Array.from(zoneSet, (tz) => {
    const offsetMinutes = parseOffsetMinutes(tz, now);
    return {
      value: tz,
      offsetMinutes,
      label: `(${formatUTCOffset(offsetMinutes)}) ${tz}`,
    };
  });
  options.sort((a, b) => a.offsetMinutes - b.offsetMinutes || a.value.localeCompare(b.value));
  return options;
}

function CopyButton({ text, label = "Copy" }: { text: string; label?: string }) {
  const [copied, setCopied] = useState(false);

  async function handleCopy() {
    const ok = await copyToClipboard(text);
    if (!ok) return;
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1400);
  }

  return (
    <button
      type="button"
      onClick={handleCopy}
      className="inline-flex shrink-0 items-center justify-center rounded-lg border border-border-strong bg-elevated px-3 py-1.5 text-xs font-medium text-ink transition hover:border-accent/60 hover:bg-elevated/80"
    >
      {copied ? "Copied!" : label}
    </button>
  );
}

function DeployApp() {
  const [cfg, setCfg] = useState<HubPageConfig>(() => parseHubPageConfig());
  const [me, setMe] = useState<HubMeResponse | null>(null);
  const [loadingMe, setLoadingMe] = useState(true);
  const [avatarFailed, setAvatarFailed] = useState(false);
  const [error, setError] = useState("");

  // Step 1: Configuration state
  const [arcadeName, setArcadeName] = useState("");
  const [slug, setSlug] = useState("");
  const [slugTouched, setSlugTouched] = useState(false);
  const [slugCheck, setSlugCheck] = useState<SlugCheckState>({ kind: "idle" });

  const [projects, setProjects] = useState<ProjectSummary[]>([]);
  const [loadingProjects, setLoadingProjects] = useState(false);
  const [manualProject, setManualProject] = useState(false);
  const [selectedProject, setSelectedProject] = useState("");
  const [manualProjectInput, setManualProjectInput] = useState("");
  const [billing, setBilling] = useState<BillingStatus | null>(null);

  const [adminEmails, setAdminEmails] = useState("");
  const [region, setRegion] = useState(() => {
    const initial = parseHubPageConfig().default_region;
    return GCP_REGIONS.some((r) => r.value === initial) ? initial : "us-central1";
  });
  const [timezone, setTimezone] = useState(detectTimezone);
  const timezoneOptions = useMemo(() => buildTimezoneOptions(timezone), []);
  const [serviceName, setServiceName] = useState("stream-cab-server");
  const [titlePrefix, setTitlePrefix] = useState("Cab Replay");
  const [autoUpdate, setAutoUpdate] = useState(true);

  // Deploy progress state
  const [deploying, setDeploying] = useState(false);
  const [showProgress, setShowProgress] = useState(false);
  const [progressOrder, setProgressOrder] = useState<string[]>([]);
  const [progressMap, setProgressMap] = useState<Record<string, DeployProgressEvent>>({});

  // Step 2: OAuth setup & completion state
  const [deployResult, setDeployResult] = useState<DeployResult | null>(null);
  const [oauthJSONRaw, setOAuthJSONRaw] = useState("");
  const [oauthFileName, setOAuthFileName] = useState("");
  const [oauthClientID, setOAuthClientID] = useState("");
  const [oauthClientSecret, setOAuthClientSecret] = useState("");
  const [savingOAuth, setSavingOAuth] = useState(false);
  const [dragActive, setDragActive] = useState(false);
  const fileInputRef = useRef<HTMLInputElement | null>(null);

  const adminHome = "/admin";
  const activeProjectID = (manualProject ? manualProjectInput : selectedProject)
    .trim()
    .toLowerCase();
  const normalizedSlug = slug.trim().toLowerCase();
  const daemonInstallCmd = `irm https://raw.githubusercontent.com/${cfg.github_repo}/main/scripts/install-daemon.ps1 | iex`;

  const loadProjects = useCallback(async () => {
    setLoadingProjects(true);
    try {
      const list = await hubAPI.getProjects();
      setProjects(list);
      if (list.length === 0) {
        setManualProject(true);
      } else {
        setManualProject(false);
      }
    } catch {
      setManualProject(true);
      setError("Could not list GCP projects automatically. Enter your Project ID manually below.");
    } finally {
      setLoadingProjects(false);
    }
  }, []);

  // Initialize session and handle auth_error redirect param.
  useEffect(() => {
    let cancelled = false;
    const params = new URLSearchParams(window.location.search);
    const authError = params.get("auth_error");
    if (authError) {
      setError(`Google Sign-In failed (${authError}). Please try again.`);
      window.history.replaceState({}, "", "/admin/deploy");
    }

    async function init() {
      try {
        const data = await hubAPI.getMe();
        if (cancelled) return;
        setMe(data);
        setCfg((prev) => ({
          ...prev,
          base_url: data.base_url ? trimTrailingSlash(data.base_url) : prev.base_url,
          github_repo: data.github_repo || prev.github_repo,
          default_region: data.default_region || prev.default_region,
          version: data.version || prev.version,
        }));
        if (data.default_region && GCP_REGIONS.some((r) => r.value === data.default_region)) {
          setRegion(data.default_region);
        }
        if (data.authenticated) {
          if (data.email) {
            setAdminEmails((prev) => prev || data.email || "");
          }
          if (data.last_deploy) {
            setDeployResult(data.last_deploy);
          }
          await loadProjects();
        }
      } catch (err) {
        if (!cancelled) {
          setError(
            err instanceof Error
              ? `Failed to initialize deploy wizard: ${err.message}`
              : "Failed to initialize deploy wizard.",
          );
        }
      } finally {
        if (!cancelled) setLoadingMe(false);
      }
    }

    void init();
    return () => {
      cancelled = true;
    };
  }, [loadProjects]);

  // Persist completed/deployed arcade to recent admin arcades.
  useEffect(() => {
    if (!deployResult?.slug) return;
    upsertRecentArcade(RECENT_ADMIN_KEY, {
      slug: deployResult.slug,
      name: deployResult.arcade_name || deployResult.slug,
      api_url: deployResult.service_url || deployResult.public_url,
    });
  }, [deployResult]);

  // Debounced (250ms) live slug availability check.
  useEffect(() => {
    if (!me?.authenticated) return;
    if (!normalizedSlug) {
      setSlugCheck({ kind: "idle" });
      return;
    }

    let cancelled = false;
    setSlugCheck({ kind: "checking" });
    const timer = window.setTimeout(async () => {
      try {
        const res = await hubAPI.checkSlug(normalizedSlug);
        if (cancelled) return;
        if (res.available) {
          setSlugCheck({ kind: "available" });
        } else if (res.owned_by_you) {
          setSlugCheck({ kind: "owned" });
        } else {
          setSlugCheck({ kind: "error", message: res.error || "Already taken" });
        }
      } catch {
        if (!cancelled) {
          setSlugCheck({ kind: "warn", message: "Could not verify availability" });
        }
      }
    }, 250);

    return () => {
      cancelled = true;
      window.clearTimeout(timer);
    };
  }, [me?.authenticated, normalizedSlug]);

  // Debounced (300ms) live GCP billing check.
  useEffect(() => {
    if (!me?.authenticated) return;
    if (!activeProjectID || activeProjectID.length < 6) {
      setBilling(null);
      return;
    }

    let cancelled = false;
    const timer = window.setTimeout(async () => {
      try {
        const res = await hubAPI.getBilling(activeProjectID);
        if (!cancelled) {
          setBilling(res);
        }
      } catch {
        // Ignore transient billing lookup errors.
      }
    }, 300);

    return () => {
      cancelled = true;
      window.clearTimeout(timer);
    };
  }, [me?.authenticated, activeProjectID]);

  const authorizedOrigins = useMemo(() => {
    if (!deployResult) return [];
    const seen = new Set<string>();
    const list: string[] = [];
    for (const candidate of [
      cfg.base_url,
      deployResult.service_url || deployResult.public_url,
    ]) {
      if (!candidate) continue;
      try {
        const origin = new URL(candidate).origin;
        if (!seen.has(origin)) {
          seen.add(origin);
          list.push(origin);
        }
      } catch {
        // Skip invalid URLs.
      }
    }
    return list;
  }, [cfg.base_url, deployResult]);

  const scopesURL = deployResult
    ? deployResult.scopes_url ||
      `https://console.cloud.google.com/auth/scopes?project=${encodeURIComponent(deployResult.project_id)}`
    : "";
  const audienceURL = deployResult
    ? deployResult.audience_url ||
      `https://console.cloud.google.com/auth/audience?project=${encodeURIComponent(deployResult.project_id)}`
    : "";

  function handleArcadeNameChange(next: string) {
    setArcadeName(next);
    if (!slugTouched) {
      setSlug(slugify(next));
    }
  }

  function handleSlugChange(next: string) {
    setSlug(next);
    setSlugTouched(next.trim() !== "");
  }

  async function handleDeploySubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError("");

    if (!activeProjectID) {
      setError("Please select or enter a GCP Project ID.");
      return;
    }
    if (!normalizedSlug || !arcadeName.trim()) {
      setError("Please enter both an Arcade Name and a URL Slug.");
      return;
    }

    setDeploying(true);
    setShowProgress(true);
    setProgressOrder([]);
    setProgressMap({});
    setDeployResult(null);

    try {
      await hubAPI.deployStream(
        {
          arcade_name: arcadeName.trim(),
          slug: normalizedSlug,
          project_id: activeProjectID,
          region,
          service_name: serviceName.trim(),
          admin_emails: adminEmails.trim(),
          timezone: timezone.trim(),
          title_prefix: titlePrefix.trim(),
          auto_update: autoUpdate,
        },
        {
          onProgress: (ev) => {
            setProgressOrder((prev) => (prev.includes(ev.step) ? prev : [...prev, ev.step]));
            setProgressMap((prev) => ({ ...prev, [ev.step]: ev }));
          },
          onError: (message) => {
            setError(message || "Deployment failed.");
          },
          onComplete: (result) => {
            setDeployResult(result);
          },
        },
      );
    } catch (err) {
      if (err instanceof APIError) {
        setError(err.message || "Deployment failed.");
      } else if (err instanceof Error) {
        setError(`Connection interrupted during deploy: ${err.message}`);
      } else {
        setError("Connection interrupted during deploy.");
      }
    } finally {
      setDeploying(false);
    }
  }

  function readOAuthFile(file: File | undefined) {
    if (!file) return;
    const reader = new FileReader();
    reader.onload = () => {
      setOAuthJSONRaw(String(reader.result || ""));
      setOAuthFileName(file.name);
    };
    reader.readAsText(file);
  }

  function handleDrop(e: DragEvent<HTMLDivElement>) {
    e.preventDefault();
    setDragActive(false);
    readOAuthFile(e.dataTransfer.files[0]);
  }

  function handleDropzoneKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      fileInputRef.current?.click();
    }
  }

  async function handleOAuthSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!deployResult) return;
    setError("");

    const clientID = oauthClientID.trim();
    const clientSecret = oauthClientSecret.trim();
    if (!oauthJSONRaw && (!clientID || !clientSecret)) {
      setError("Drop client_secret_*.json or enter both Client ID and Client Secret.");
      return;
    }

    setSavingOAuth(true);
    try {
      await hubAPI.configureOAuth({
        project_id: deployResult.project_id,
        region: deployResult.region,
        service_name: deployResult.service_name,
        public_url: deployResult.public_url,
        oauth_json: oauthJSONRaw || undefined,
        client_id: clientID || undefined,
        client_secret: clientSecret || undefined,
      });
      setOAuthJSONRaw("");
      setOAuthFileName("");
      setOAuthClientSecret("");
      setDeployResult((prev) => (prev ? { ...prev, oauth_ready: true } : prev));
    } catch (err) {
      if (err instanceof APIError) {
        setError(err.message || "Failed to save OAuth credentials.");
      } else if (err instanceof Error) {
        setError(`Network error: ${err.message}`);
      } else {
        setError("Failed to save OAuth credentials.");
      }
    } finally {
      setSavingOAuth(false);
    }
  }

  async function handleLogout() {
    try {
      await hubAPI.logout();
    } catch {
      // Redirect even if revoke request fails.
    }
    window.location.href = "/admin/deploy";
  }

  const playerPreviewURL = normalizedSlug ? `${cfg.base_url}/${normalizedSlug}` : "";
  const adminPreviewURL = normalizedSlug ? `${cfg.base_url}/admin/${normalizedSlug}` : "";

  const completedPlayerURL = deployResult ? deployResult.player_url || deployResult.public_url : "";
  const completedAdminURL = deployResult ? deployResult.admin_url || deployResult.public_url : "";
  const completedBackendURL = deployResult
    ? deployResult.service_url || deployResult.public_url
    : "";

  const inputClass =
    "w-full rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 text-sm text-ink placeholder:text-subtle transition focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25";

  return (
    <main className="mx-auto flex min-h-screen w-full max-w-2xl flex-col px-4 py-10 sm:px-6 sm:py-14">
      <BrandHeader
        title="Deploy New Arcade"
        subtitle="Zero-CLI Google Cloud Run setup wizard"
        href={adminHome}
      />

      {error ? (
        <div
          role="alert"
          className="mb-4 rounded-xl border border-danger/35 bg-danger/10 px-4 py-3 text-sm text-red-200"
        >
          {error}
        </div>
      ) : null}

      {loadingMe ? (
        <section className="rounded-2xl border border-border bg-surface p-8 text-center text-sm text-muted">
          Checking session…
        </section>
      ) : !me?.authenticated ? (
        <section className="rounded-2xl border border-border bg-surface p-6 shadow-xl shadow-black/25 sm:p-7">
          <h2 className="text-lg font-semibold tracking-tight text-ink">
            Deploy to your own Google Cloud project
          </h2>
          <p className="mt-2 text-sm leading-relaxed text-muted">
            Provision Cloud Run, Firestore, Cloud Storage, Secret Manager, and nightly auto-updates
            in about a minute—without installing <code className="font-mono text-ink">gcloud</code>{" "}
            or touching Cloud Shell.
          </p>

          {me && !me.oauth_configured ? (
            <div className="mt-4 rounded-xl border border-warn/35 bg-warn/10 px-4 py-3 text-sm text-amber-200">
              <strong className="font-semibold">Hub OAuth not configured yet.</strong>
              <p className="mt-1 text-xs leading-relaxed text-amber-100/90">
                Set <code className="font-mono">GOOGLE_CLIENT_ID</code> and{" "}
                <code className="font-mono">GOOGLE_CLIENT_SECRET</code> on this hub service to
                enable Google Sign-In.
              </p>
            </div>
          ) : null}

          <ul className="mt-5 space-y-2.5 text-sm text-muted">
            <li className="flex items-start gap-2.5">
              <span className="mt-1.5 h-1.5 w-1.5 shrink-0 rounded-full bg-ok" />
              <span>
                Your Google access token lives <strong className="text-ink">only in memory</strong>{" "}
                for this session (never logged or saved to disk).
              </span>
            </li>
            <li className="flex items-start gap-2.5">
              <span className="mt-1.5 h-1.5 w-1.5 shrink-0 rounded-full bg-ok" />
              <span>
                Your arcade&apos;s <code className="font-mono text-ink">client_secret_*.json</code>{" "}
                is sent straight to <strong className="text-ink">your project&apos;s Secret Manager</strong>{" "}
                and discarded.
              </span>
            </li>
            <li className="flex items-start gap-2.5">
              <span className="mt-1.5 h-1.5 w-1.5 shrink-0 rounded-full bg-ok" />
              <span>
                Click <strong className="text-ink">Revoke &amp; Sign Out</strong> anytime to
                immediately revoke the installer&apos;s access token.
              </span>
            </li>
          </ul>

          <div className="mt-6 flex flex-wrap items-center gap-3">
            {me?.oauth_configured ? (
              <a
                href="/admin/deploy/auth/google/login"
                className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover"
              >
                Sign in with Google
              </a>
            ) : null}
            <a
              href={adminHome}
              className="inline-flex items-center justify-center rounded-xl px-4 py-2.5 text-sm font-medium text-muted transition hover:bg-elevated hover:text-ink"
            >
              ← Back
            </a>
          </div>
        </section>
      ) : (
        <div className="space-y-5">
          {/* Signed-in user bar */}
          <section className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-border bg-surface px-5 py-3.5 shadow-lg shadow-black/20">
            <div className="flex min-w-0 items-center gap-3">
              {me.picture && !avatarFailed ? (
                <img
                  src={me.picture}
                  alt=""
                  referrerPolicy="no-referrer"
                  onError={() => setAvatarFailed(true)}
                  className="h-9 w-9 shrink-0 rounded-full border border-border-strong object-cover"
                />
              ) : (
                <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-full border border-indigo-400/30 bg-indigo-500/20 text-xs font-semibold text-indigo-200">
                  {(me.name || me.email || "?").slice(0, 1).toUpperCase()}
                </div>
              )}
              <div className="min-w-0">
                <div className="truncate text-sm font-medium text-ink">
                  {me.name || me.email}
                </div>
                <div className="truncate text-xs text-subtle">{me.email}</div>
              </div>
            </div>
            <button
              type="button"
              onClick={handleLogout}
              className="inline-flex shrink-0 items-center justify-center rounded-xl border border-border-strong bg-elevated px-3.5 py-1.5 text-xs font-medium text-muted transition hover:border-danger/40 hover:text-red-200"
            >
              Revoke &amp; Sign Out
            </button>
          </section>

          {/* Step 1: Configure & Deploy */}
          <section className="rounded-2xl border border-border bg-surface p-6 shadow-xl shadow-black/25">
            <div className="mb-5 flex flex-wrap items-center gap-2.5">
              <span className="rounded-full border border-indigo-400/35 bg-indigo-500/15 px-2.5 py-0.5 text-[11px] font-semibold uppercase tracking-wide text-indigo-200">
                Step 1 of 2
              </span>
              <h2 className="text-lg font-semibold tracking-tight text-ink">
                Configure arcade &amp; project
              </h2>
            </div>

            <form onSubmit={handleDeploySubmit} className="space-y-4">
              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">Arcade Name</span>
                  <input
                    type="text"
                    required
                    maxLength={80}
                    value={arcadeName}
                    onChange={(e) => handleArcadeNameChange(e.target.value)}
                    placeholder="Main Arcade"
                    className={inputClass}
                  />
                </label>

                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">URL Slug</span>
                  <input
                    type="text"
                    required
                    maxLength={40}
                    value={slug}
                    onChange={(e) => handleSlugChange(e.target.value)}
                    placeholder="main-arcade"
                    autoComplete="off"
                    autoCapitalize="none"
                    spellCheck={false}
                    className={`${inputClass} font-mono`}
                  />
                  {slugCheck.kind !== "idle" ? (
                    <div
                      className={`inline-flex items-center rounded-full border px-2.5 py-0.5 text-[11px] font-medium ${
                        slugCheck.kind === "available"
                          ? "border-ok/35 bg-ok/10 text-emerald-300"
                          : slugCheck.kind === "owned"
                            ? "border-warn/35 bg-warn/10 text-amber-300"
                            : slugCheck.kind === "error"
                              ? "border-danger/35 bg-danger/10 text-red-300"
                              : slugCheck.kind === "warn"
                                ? "border-warn/35 bg-warn/10 text-amber-200"
                                : "border-border-strong bg-elevated text-subtle"
                      }`}
                    >
                      {slugCheck.kind === "checking"
                        ? "Checking…"
                        : slugCheck.kind === "available"
                          ? "Available"
                          : slugCheck.kind === "owned"
                            ? "Owned by you (will update)"
                            : slugCheck.message}
                    </div>
                  ) : null}
                </label>
              </div>

              {normalizedSlug ? (
                <div className="space-y-1 rounded-xl border border-border bg-bg/60 px-3.5 py-2.5 text-xs text-muted">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className="text-subtle">Players:</span>
                    <code className="break-all font-mono text-indigo-200">{playerPreviewURL}</code>
                  </div>
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className="text-subtle">Admin:</span>
                    <code className="break-all font-mono text-indigo-200">{adminPreviewURL}</code>
                  </div>
                </div>
              ) : null}

              <div className="space-y-1.5">
                <span className="block text-xs font-medium text-muted">Google Cloud Project</span>
                {manualProject ? (
                  <input
                    type="text"
                    value={manualProjectInput}
                    onChange={(e) => setManualProjectInput(e.target.value)}
                    placeholder="my-gcp-project-id"
                    autoComplete="off"
                    aria-label="Google Cloud Project ID"
                    className={`${inputClass} font-mono`}
                  />
                ) : (
                  <div className="flex items-center gap-2">
                    <select
                      value={selectedProject}
                      onChange={(e) => setSelectedProject(e.target.value)}
                      aria-label="Google Cloud Project"
                      className={`${inputClass} flex-1`}
                    >
                      {loadingProjects ? (
                        <option value="">Loading projects…</option>
                      ) : (
                        <>
                          <option value="">Select a project…</option>
                          {projects.map((p) => (
                            <option key={p.project_id} value={p.project_id}>
                              {p.name && p.name !== p.project_id
                                ? `${p.name} (${p.project_id})`
                                : p.project_id}
                            </option>
                          ))}
                        </>
                      )}
                    </select>
                    <button
                      type="button"
                      onClick={() => void loadProjects()}
                      disabled={loadingProjects}
                      className="inline-flex shrink-0 items-center justify-center rounded-xl border border-border-strong bg-elevated px-3.5 py-2.5 text-xs font-medium text-ink transition hover:border-accent/60 disabled:opacity-60"
                    >
                      Refresh
                    </button>
                  </div>
                )}

                <div className="flex flex-wrap items-center justify-between gap-2 pt-0.5">
                  <button
                    type="button"
                    onClick={() => setManualProject((prev) => !prev)}
                    className="text-xs font-medium text-indigo-300 transition hover:text-indigo-200 hover:underline"
                  >
                    {manualProject ? "Choose from project list" : "Enter Project ID manually"}
                  </button>

                  {billing && billing.project_id === activeProjectID ? (
                    <span
                      className={`inline-flex items-center gap-1 rounded-full border px-2.5 py-0.5 text-[11px] font-medium ${
                        billing.billing_enabled === true
                          ? "border-ok/35 bg-ok/10 text-emerald-300"
                          : billing.billing_enabled === false
                            ? "border-warn/35 bg-warn/10 text-amber-300"
                            : "border-border-strong bg-elevated text-muted"
                      }`}
                    >
                      {billing.billing_enabled === true ? (
                        "Billing enabled"
                      ) : billing.billing_enabled === false ? (
                        <>
                          <span>Billing disabled —</span>
                          <a
                            href={`https://console.cloud.google.com/billing/linkedaccount?project=${encodeURIComponent(billing.project_id)}`}
                            target="_blank"
                            rel="noopener noreferrer"
                            className="underline hover:text-amber-100"
                          >
                            Enable billing ↗
                          </a>
                        </>
                      ) : (
                        billing.message || "Billing status unchecked"
                      )}
                    </span>
                  ) : null}
                </div>
              </div>

              <label className="block space-y-1.5">
                <span className="text-xs font-medium text-muted">Admin Google Email(s)</span>
                <input
                  type="text"
                  required
                  value={adminEmails}
                  onChange={(e) => setAdminEmails(e.target.value)}
                  placeholder="you@gmail.com, officer@gmail.com"
                  className={inputClass}
                />
                <span className="block text-xs text-subtle">
                  Comma-separated global admins who can create cabs, edit allowlists, and manage
                  this slug.
                </span>
              </label>

              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">GCP Region</span>
                  <select
                    value={region}
                    onChange={(e) => setRegion(e.target.value)}
                    className={inputClass}
                  >
                    {GCP_REGIONS.map((r) => (
                      <option key={r.value} value={r.value}>
                        {r.label}
                      </option>
                    ))}
                  </select>
                </label>

                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">Timezone (IANA)</span>
                  <select
                    value={timezone}
                    onChange={(e) => setTimezone(e.target.value)}
                    className={inputClass}
                  >
                    {timezoneOptions.map((tz) => (
                      <option key={tz.value} value={tz.value}>
                        {tz.label}
                      </option>
                    ))}
                  </select>
                </label>
              </div>

              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">
                    Replay Title Prefix <span className="text-subtle">(optional)</span>
                  </span>
                  <input
                    type="text"
                    maxLength={60}
                    value={titlePrefix}
                    onChange={(e) => setTitlePrefix(e.target.value)}
                    placeholder="Cab Replay"
                    className={inputClass}
                  />
                </label>

                <label className="block space-y-1.5">
                  <span className="text-xs font-medium text-muted">
                    Google Cloud Service Name <span className="text-subtle">(Advanced)</span>
                  </span>
                  <input
                    type="text"
                    required
                    value={serviceName}
                    onChange={(e) => setServiceName(e.target.value)}
                    className={`${inputClass} font-mono`}
                  />
                </label>
              </div>

              <label className="flex cursor-pointer items-start gap-2.5 rounded-xl border border-border bg-bg/40 px-3.5 py-3 text-sm text-muted">
                <input
                  type="checkbox"
                  checked={autoUpdate}
                  onChange={(e) => setAutoUpdate(e.target.checked)}
                  className="mt-0.5 h-4 w-4 rounded border-border-strong bg-elevated accent-indigo-500"
                />
                <span>
                  Enable nightly 4:00 AM auto-updates (Cloud Scheduler → latest GitHub release tag)
                </span>
              </label>

              <div className="pt-1">
                <button
                  type="submit"
                  disabled={deploying}
                  className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-60"
                >
                  {deploying ? "Deploying…" : "Deploy to Google Cloud"}
                </button>
              </div>
            </form>
          </section>

          {/* Live SSE Provisioning Progress */}
          {showProgress ? (
            <section className="rounded-2xl border border-border bg-surface p-6 shadow-xl shadow-black/25">
              <div className="mb-4 flex flex-wrap items-center gap-2.5">
                <span className="rounded-full border border-indigo-400/35 bg-indigo-500/15 px-2.5 py-0.5 text-[11px] font-semibold uppercase tracking-wide text-indigo-200">
                  {deploying ? "Deploying" : "Progress"}
                </span>
                <h2 className="text-lg font-semibold tracking-tight text-ink">
                  Provisioning resources
                </h2>
              </div>

              {progressOrder.length === 0 ? (
                <p className="text-sm text-muted">Starting deployment stream…</p>
              ) : (
                <ul className="space-y-2.5">
                  {progressOrder.map((stepKey) => {
                    const ev = progressMap[stepKey];
                    const dotClass =
                      ev.status === "done"
                        ? "bg-ok"
                        : ev.status === "warning"
                          ? "bg-warn"
                          : ev.status === "error"
                            ? "bg-danger"
                            : "bg-accent animate-pulse-dot";
                    const textClass =
                      ev.status === "error"
                        ? "text-red-200"
                        : ev.status === "warning"
                          ? "text-amber-200"
                          : "text-ink";
                    return (
                      <li
                        key={stepKey}
                        className="flex items-start gap-3 rounded-xl border border-border bg-bg/50 px-3.5 py-2.5"
                      >
                        <span className={`mt-1.5 h-2.5 w-2.5 shrink-0 rounded-full ${dotClass}`} />
                        <div className="min-w-0">
                          <div className={`text-sm font-medium ${textClass}`}>
                            {STEP_LABELS[ev.step] || ev.step}
                          </div>
                          {ev.message ? (
                            <div className="mt-0.5 break-words text-xs text-muted">{ev.message}</div>
                          ) : null}
                        </div>
                      </li>
                    );
                  })}
                </ul>
              )}
            </section>
          ) : null}

          {/* Step 2: One-Time Google OAuth Setup / All Done */}
          {deployResult ? (
            <section className="rounded-2xl border border-border bg-surface p-6 shadow-xl shadow-black/25">
              <div className="mb-5 flex flex-wrap items-center gap-2.5">
                <span
                  className={`rounded-full border px-2.5 py-0.5 text-[11px] font-semibold uppercase tracking-wide ${
                    deployResult.oauth_ready
                      ? "border-ok/35 bg-ok/15 text-emerald-200"
                      : "border-indigo-400/35 bg-indigo-500/15 text-indigo-200"
                  }`}
                >
                  {deployResult.oauth_ready ? "Complete" : "Step 2 of 2"}
                </span>
                <h2 className="text-lg font-semibold tracking-tight text-ink">
                  {deployResult.oauth_ready
                    ? "Your arcade is live!"
                    : "Finish one-time Google OAuth setup"}
                </h2>
              </div>

              <div className="rounded-xl border border-border bg-bg/60 p-4">
                <div className="text-[11px] font-semibold uppercase tracking-wide text-subtle">
                  Player URL (unlisted)
                </div>
                <div className="mt-1.5 flex flex-wrap items-center justify-between gap-2">
                  <a
                    href={completedPlayerURL}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="min-w-0 break-all font-mono text-sm text-indigo-300 transition hover:text-indigo-200 hover:underline"
                  >
                    {completedPlayerURL}
                  </a>
                  <CopyButton text={completedPlayerURL} label="Copy Player URL" />
                </div>
                <div className="mt-2 break-all font-mono text-xs text-subtle">
                  Cloud Run backend: {completedBackendURL}
                </div>
              </div>

              {!deployResult.oauth_ready ? (
                <div className="mt-5 space-y-5">
                  <p className="text-sm leading-relaxed text-muted">
                    Your backend is live in setup-pending mode! Complete one quick visit to Google
                    Auth Platform to enable sign-in and YouTube uploads:
                  </p>

                  <ol className="list-decimal space-y-5 pl-5 text-sm text-muted">
                    <li className="space-y-2">
                      <span>
                        <strong className="text-ink">Initialize Google Auth Platform</strong> (first
                        time only): Click <strong className="text-ink">Get Started</strong>, enter an
                        app name &amp; support email, choose{" "}
                        <strong className="text-ink">External</strong>, and finish.{" "}
                        <span className="text-xs text-subtle">
                          (Leave App Logo blank on Branding unless you plan to submit for full
                          verification.)
                        </span>
                      </span>
                      <div>
                        <a
                          href={deployResult.consent_url}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center justify-center rounded-lg border border-border-strong bg-elevated px-3 py-1.5 text-xs font-medium text-ink transition hover:border-accent/60"
                        >
                          Open Auth Overview ↗
                        </a>
                      </div>
                    </li>

                    <li className="space-y-2">
                      <span>
                        <strong className="text-ink">Add required scopes:</strong> Click{" "}
                        <strong className="text-ink">Add or remove scopes</strong>, add{" "}
                        <code className="font-mono text-xs text-ink">openid</code>,{" "}
                        <code className="font-mono text-xs text-ink">email</code>,{" "}
                        <code className="font-mono text-xs text-ink">profile</code>, and{" "}
                        <code className="break-all font-mono text-xs text-ink">
                          https://www.googleapis.com/auth/youtube.upload
                        </code>
                        , then click <strong className="text-ink">Save</strong>.
                      </span>
                      <div>
                        <a
                          href={scopesURL}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center justify-center rounded-lg border border-border-strong bg-elevated px-3 py-1.5 text-xs font-medium text-ink transition hover:border-accent/60"
                        >
                          Open Data Access ↗
                        </a>
                      </div>
                    </li>

                    <li className="space-y-2.5">
                      <span>
                        <strong className="text-ink">Publish App to Production</strong>{" "}
                        <span className="rounded-full border border-warn/40 bg-warn/15 px-2 py-0.5 text-[10px] font-semibold uppercase tracking-wide text-amber-200">
                          Important
                        </span>
                        : Click <strong className="text-ink">Publish App</strong> and{" "}
                        <strong className="text-ink">Confirm</strong>.
                      </span>
                      <div>
                        <a
                          href={audienceURL}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center justify-center rounded-lg border border-warn/45 bg-warn/15 px-3 py-1.5 text-xs font-medium text-amber-100 transition hover:bg-warn/25"
                        >
                          Open Audience ↗
                        </a>
                      </div>
                      <div className="space-y-1.5 rounded-xl border border-warn/35 bg-warn/10 px-3.5 py-3 text-xs leading-relaxed text-amber-100/90">
                        <p>
                          <strong className="text-amber-100">Skip verification:</strong> Ignore or
                          close any prompt asking to &ldquo;Submit for verification&rdquo; — your
                          app is already <strong className="text-amber-100">In production</strong>.
                        </p>
                        <p>
                          <strong className="text-amber-100">Why this matters:</strong> Leaving the
                          app in <strong className="text-amber-100">Testing</strong> blocks sign-in
                          with <code className="font-mono">Error 403: access_denied</code> unless
                          you manually add every player as a Test User in GCP. Publishing once lets
                          Stream Cab&apos;s own per-cab allowlist be the single place you manage
                          players.
                        </p>
                        <p>
                          <strong className="text-amber-100">What to expect unverified:</strong> Up
                          to 100 lifetime unique users; on first sign-in, players click{" "}
                          <strong className="text-amber-100">Advanced</strong> →{" "}
                          <strong className="text-amber-100">Go to … (unsafe)</strong> once.
                          Personal YouTube accounts work (YouTube Brand Accounts require full
                          verification).
                        </p>
                      </div>
                    </li>

                    <li className="space-y-2.5">
                      <span>
                        <strong className="text-ink">Create an OAuth 2.0 Web Client:</strong> Select{" "}
                        <strong className="text-ink">Web application</strong> and paste these exact
                        URIs:
                      </span>
                      <div>
                        <a
                          href={deployResult.create_oauth_url}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center justify-center rounded-lg border border-border-strong bg-elevated px-3 py-1.5 text-xs font-medium text-ink transition hover:border-accent/60"
                        >
                          Create Web Client ↗
                        </a>
                      </div>

                      <div className="space-y-2">
                        {authorizedOrigins.map((origin, idx) => (
                          <div
                            key={origin}
                            className="rounded-xl border border-border bg-bg/60 p-3"
                          >
                            <div className="text-[11px] font-semibold uppercase tracking-wide text-subtle">
                              {authorizedOrigins.length > 1
                                ? `Authorized JavaScript origin ${idx + 1}`
                                : "Authorized JavaScript origin"}
                            </div>
                            <div className="mt-1 flex flex-wrap items-center justify-between gap-2">
                              <code className="min-w-0 break-all font-mono text-xs text-ink">
                                {origin}
                              </code>
                              <CopyButton text={origin} />
                            </div>
                          </div>
                        ))}

                        <div className="rounded-xl border border-border bg-bg/60 p-3">
                          <div className="text-[11px] font-semibold uppercase tracking-wide text-subtle">
                            Authorized redirect URI
                          </div>
                          <div className="mt-1 flex flex-wrap items-center justify-between gap-2">
                            <code className="min-w-0 break-all font-mono text-xs text-ink">
                              {deployResult.callback_url}
                            </code>
                            <CopyButton text={deployResult.callback_url} />
                          </div>
                        </div>
                      </div>
                    </li>

                    <li>
                      <strong className="text-ink">Save credentials below:</strong> Drop the
                      downloaded <code className="font-mono text-xs text-ink">client_secret_*.json</code>{" "}
                      file (or paste Client ID &amp; Secret) below — sent directly to your
                      project&apos;s Secret Manager and never stored by the Hub.
                    </li>
                  </ol>

                  <form onSubmit={handleOAuthSubmit} className="space-y-4 pt-1">
                    <div
                      role="button"
                      tabIndex={0}
                      onClick={() => fileInputRef.current?.click()}
                      onKeyDown={handleDropzoneKeyDown}
                      onDragOver={(e) => {
                        e.preventDefault();
                        setDragActive(true);
                      }}
                      onDragLeave={() => setDragActive(false)}
                      onDrop={handleDrop}
                      className={`cursor-pointer rounded-xl border border-dashed px-4 py-6 text-center text-sm transition ${
                        dragActive
                          ? "border-accent bg-accent/10 text-ink"
                          : oauthFileName
                            ? "border-ok/50 bg-ok/10 text-emerald-200"
                            : "border-border-strong bg-bg/40 text-muted hover:border-accent/60 hover:text-ink"
                      }`}
                    >
                      <input
                        ref={fileInputRef}
                        type="file"
                        accept=".json,application/json"
                        className="hidden"
                        onChange={(e) => readOAuthFile(e.target.files?.[0])}
                      />
                      {oauthFileName ? (
                        <span>
                          Loaded <strong className="font-mono">{oauthFileName}</strong> — ready to
                          save straight to Secret Manager
                        </span>
                      ) : (
                        <span>
                          Drop <code className="font-mono text-ink">client_secret_*.json</code>{" "}
                          here, or click to select
                        </span>
                      )}
                    </div>

                    <div className="flex items-center gap-3 text-xs text-subtle">
                      <span className="h-px flex-1 bg-border" />
                      <span>or paste manually</span>
                      <span className="h-px flex-1 bg-border" />
                    </div>

                    <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                      <label className="block space-y-1.5">
                        <span className="text-xs font-medium text-muted">Client ID</span>
                        <input
                          type="text"
                          value={oauthClientID}
                          onChange={(e) => setOAuthClientID(e.target.value)}
                          placeholder="123456.apps.googleusercontent.com"
                          autoComplete="off"
                          className={`${inputClass} font-mono`}
                        />
                      </label>
                      <label className="block space-y-1.5">
                        <span className="text-xs font-medium text-muted">Client Secret</span>
                        <input
                          type="password"
                          value={oauthClientSecret}
                          onChange={(e) => setOAuthClientSecret(e.target.value)}
                          placeholder="GOCSPX-..."
                          autoComplete="off"
                          className={`${inputClass} font-mono`}
                        />
                      </label>
                    </div>

                    <button
                      type="submit"
                      disabled={savingOAuth}
                      className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-60"
                    >
                      {savingOAuth
                        ? "Saving to Secret Manager…"
                        : "Save to Secret Manager & Finish"}
                    </button>
                  </form>
                </div>
              ) : (
                <div className="mt-5 space-y-4">
                  <div className="rounded-xl border border-ok/35 bg-ok/10 p-4 text-sm text-emerald-100">
                    <strong className="font-semibold">Deployment complete!</strong>
                    <p className="mt-1 leading-relaxed text-emerald-100/90">
                      Open the management console to create your first cab and copy its token, then
                      run the Windows Cab Daemon installer on your OBS PC:
                    </p>
                    <div className="mt-3 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-ok/25 bg-bg/60 px-3 py-2">
                      <code className="min-w-0 break-all font-mono text-xs text-emerald-200">
                        {daemonInstallCmd}
                      </code>
                      <CopyButton text={daemonInstallCmd} />
                    </div>
                  </div>

                  <div className="flex flex-wrap items-center gap-3">
                    <a
                      href={completedAdminURL}
                      className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover"
                    >
                      Manage Cabs &amp; Allowlists →
                    </a>
                    <button
                      type="button"
                      onClick={handleLogout}
                      className="inline-flex items-center justify-center rounded-xl border border-border-strong bg-elevated px-4 py-2.5 text-sm font-medium text-muted transition hover:border-danger/40 hover:text-red-200"
                    >
                      Revoke Installer Access &amp; Sign Out
                    </button>
                  </div>
                </div>
              )}
            </section>
          ) : null}
        </div>
      )}

      <footer className="mt-auto flex flex-wrap items-center justify-center gap-2 pt-10 text-xs text-subtle">
        <a
          href={adminHome}
          className="font-medium text-muted transition hover:text-ink hover:underline"
        >
          ← Admin Home
        </a>
        <span aria-hidden="true">·</span>
        <span>Stream Cab Hub{cfg.version ? ` ${cfg.version}` : ""}</span>
        <span aria-hidden="true">·</span>
        <a
          href={`https://github.com/${cfg.github_repo}`}
          target="_blank"
          rel="noopener noreferrer"
          className="font-medium text-muted transition hover:text-ink hover:underline"
        >
          Audit source on GitHub
        </a>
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
      <DeployApp />
    </StrictMode>,
  );
}
