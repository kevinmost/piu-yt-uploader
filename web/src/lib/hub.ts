import type { ArcadeMode, HubPageConfig, RecentArcade } from "../types";

export const RECENT_PLAYER_KEY = "stream_cab_recent_player";
export const RECENT_ADMIN_KEY = "stream_cab_recent_admin";

/** Thousands rounded down ("950k"), or "PG" for a perfect game. */
export function formatScoreShort(score?: number): string {
  if (!score || score <= 0) return "";
  return score >= 1_000_000 ? "PG" : `${Math.floor(score / 1000)}k`;
}

export function trimTrailingSlash(url: string): string {
  return url.replace(/\/+$/, "");
}

export function parseHubPageConfig(): HubPageConfig {
  const fallback: HubPageConfig = {
    base_url: window.location.origin,
    host: window.location.host,
    github_repo: "kevinmost/stream-cab",
    version: "",
    contact_email: "",
    slug: "",
    name: "",
    mode: "",
  };
  const scriptEl = document.getElementById("stream-cab-config");
  if (!scriptEl) return fallback;
  try {
    const parsed = JSON.parse(scriptEl.textContent || "{}") as Partial<HubPageConfig>;
    const baseURL = trimTrailingSlash(String(parsed.base_url || fallback.base_url).trim());
    let host = String(parsed.host || "").trim();
    if (!host && baseURL) {
      try {
        host = new URL(baseURL).host;
      } catch {
        host = fallback.host;
      }
    }
    const rawMode = String(parsed.mode || "").trim();
    const mode: ArcadeMode = rawMode === "player" || rawMode === "admin" ? rawMode : "";
    return {
      base_url: baseURL || fallback.base_url,
      host: host || fallback.host,
      github_repo: String(parsed.github_repo || fallback.github_repo).trim() || fallback.github_repo,
      version: String(parsed.version || "").trim(),
      contact_email: String(parsed.contact_email || "").trim(),
      slug: String(parsed.slug || "").trim(),
      name: String(parsed.name || "").trim(),
      mode,
    };
  } catch {
    return fallback;
  }
}

export function readRecentArcades(storageKey: string): RecentArcade[] {
  try {
    const raw = localStorage.getItem(storageKey);
    const parsed: unknown = raw ? JSON.parse(raw) : [];
    if (!Array.isArray(parsed)) return [];
    return parsed.filter(
      (item): item is RecentArcade =>
        Boolean(item) &&
        typeof item === "object" &&
        typeof (item as RecentArcade).slug === "string" &&
        (item as RecentArcade).slug !== "",
    );
  } catch {
    return [];
  }
}

export function upsertRecentArcade(storageKey: string, entry: RecentArcade): RecentArcade[] {
  if (!entry.slug) return readRecentArcades(storageKey);
  const next = [
    {
      slug: entry.slug,
      name: entry.name || entry.slug,
      lastVisited: entry.lastVisited ?? Date.now(),
    },
    ...readRecentArcades(storageKey).filter((item) => item.slug !== entry.slug),
  ].slice(0, 20);
  try {
    localStorage.setItem(storageKey, JSON.stringify(next));
  } catch {
    // Ignore storage errors (private browsing, quota exceeded).
  }
  return next;
}

export function removeRecentArcade(storageKey: string, slug: string): RecentArcade[] {
  const next = readRecentArcades(storageKey).filter((item) => item.slug !== slug);
  try {
    localStorage.setItem(storageKey, JSON.stringify(next));
  } catch {
    // Ignore storage errors.
  }
  return next;
}

export function slugify(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 40);
}

export function arcadeLoginURL(
  slug: string,
  returnTo: string,
  scope: "signin" | "youtube" = "signin",
): string {
  const params = new URLSearchParams();
  if (slug) params.set("arcade", slug);
  params.set("scope", scope);
  params.set("return_to", returnTo || "/");
  return `/auth/google/login?${params.toString()}`;
}

export function formatBytes(bytes: number): string {
  if (!bytes || bytes <= 0) return "0 MB";
  if (bytes >= 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024 * 1024)).toFixed(2)} GB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

export function formatDuration(sec: number): string {
  if (!sec || sec <= 0) return "";
  const total = Math.round(sec);
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  if (h > 0) {
    return `${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
  }
  return `${m}:${String(s).padStart(2, "0")}`;
}

export function formatSpanDuration(sec: number): string {
  if (!sec || sec <= 0) return "0m";
  const totalMin = Math.round(sec / 60);
  if (totalMin < 1) return `${Math.round(sec)}s`;
  const h = Math.floor(totalMin / 60);
  const m = totalMin % 60;
  if (h > 0) return m > 0 ? `${h}h ${m}m` : `${h}h`;
  return `${m}m`;
}

export function formatRelativeTime(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "unknown";
  const diffSec = Math.max(0, Math.floor((Date.now() - d.getTime()) / 1000));
  if (diffSec < 60) return "just now";
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m ago`;
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}h ago`;
  return `${Math.floor(diffSec / 86400)}d ago`;
}

export function formatExpiresIn(iso: string): string {
  if (!iso || iso.startsWith("0001-")) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const diffSec = Math.floor((d.getTime() - Date.now()) / 1000);
  if (diffSec <= 0) return "Expired";
  const totalMin = Math.ceil(diffSec / 60);
  if (totalMin < 60) return `in ${totalMin}m`;
  const h = Math.floor(totalMin / 60);
  const m = totalMin % 60;
  if (h < 24) return m > 0 ? `in ${h}h ${m}m` : `in ${h}h`;
  const days = Math.floor(h / 24);
  const remH = h % 24;
  return remH > 0 ? `in ${days}d ${remH}h` : `in ${days}d`;
}

export function formatSeenAgo(iso: string): string {
  if (!iso || iso.startsWith("0001-")) return "never";
  return formatRelativeTime(iso);
}

export function formatClockTime(
  msOrIso: number | string,
  timeZone?: string,
  includeSeconds = true,
): string {
  const d = typeof msOrIso === "number" ? new Date(msOrIso) : new Date(msOrIso);
  if (Number.isNaN(d.getTime())) return "--:--";
  const opts: Intl.DateTimeFormatOptions = {
    hour: "numeric",
    minute: "2-digit",
    ...(includeSeconds ? { second: "2-digit" } : {}),
  };
  if (timeZone) {
    try {
      return new Intl.DateTimeFormat([], { ...opts, timeZone }).format(d);
    } catch {
      // Fallback to browser local timezone if invalid IANA zone.
    }
  }
  return d.toLocaleTimeString([], opts);
}

export function formatRecordedAt(iso: string, timeZone?: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "Unknown time";
  const opts: Intl.DateTimeFormatOptions = {
    month: "short",
    day: "numeric",
    hour: "numeric",
    minute: "2-digit",
  };
  if (timeZone) {
    try {
      return new Intl.DateTimeFormat([], { ...opts, timeZone }).format(d);
    } catch {
      // Fallback below.
    }
  }
  const now = new Date();
  const isToday =
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate();
  const timeStr = d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  if (isToday) return `Today · ${timeStr}`;
  const dayStr = d.toLocaleDateString([], { weekday: "short", month: "short", day: "numeric" });
  return `${dayStr} · ${timeStr}`;
}

export async function copyToClipboard(text: string): Promise<boolean> {
  if (!text) return false;
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fallback below.
  }
  try {
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    const ok = document.execCommand("copy");
    ta.remove();
    return ok;
  } catch {
    return false;
  }
}
