import type { HubArcadeMeta, HubPageConfig, RecentArcade } from "../types";

export const RECENT_PLAYER_KEY = "stream_cab_recent_player";
export const RECENT_ADMIN_KEY = "stream_cab_recent_admin";

const TOKEN_PREFIX = "stream_cab_token::";

export function trimTrailingSlash(url: string): string {
  return url.replace(/\/+$/, "");
}

export function parseArcadeMeta(): HubArcadeMeta {
  const empty: HubArcadeMeta = {
    api_base: "",
    arcade_slug: "",
    arcade_name: "",
    mode: "",
    users_base_url: "",
    admin_base_url: "",
  };
  const tag = document.querySelector('meta[name="stream-cab-hub"]');
  if (!tag) return empty;
  try {
    const parsed = JSON.parse(tag.getAttribute("content") || "{}") as Partial<HubArcadeMeta>;
    return {
      api_base: trimTrailingSlash(String(parsed.api_base || "").trim()),
      arcade_slug: String(parsed.arcade_slug || "").trim(),
      arcade_name: String(parsed.arcade_name || "").trim(),
      mode: parsed.mode === "player" || parsed.mode === "admin" ? parsed.mode : "",
      users_base_url: trimTrailingSlash(String(parsed.users_base_url || "").trim()),
      admin_base_url: trimTrailingSlash(String(parsed.admin_base_url || "").trim()),
    };
  } catch {
    return empty;
  }
}

export function parseHubPageConfig(): HubPageConfig {
  const fallback: HubPageConfig = {
    users_base_url: window.location.origin,
    admin_base_url: window.location.origin,
    users_host: window.location.host,
    admin_host: window.location.host,
    single_host: true,
    github_repo: "kevinmost/stream-cab",
    default_region: "us-central1",
    version: "",
  };
  const tag = document.querySelector('meta[name="stream-cab-hub-config"]');
  if (!tag) return fallback;
  try {
    const parsed = JSON.parse(tag.getAttribute("content") || "{}") as Partial<HubPageConfig>;
    return {
      users_base_url: trimTrailingSlash(parsed.users_base_url || fallback.users_base_url),
      admin_base_url: trimTrailingSlash(parsed.admin_base_url || fallback.admin_base_url),
      users_host: parsed.users_host || fallback.users_host,
      admin_host: parsed.admin_host || fallback.admin_host,
      single_host: Boolean(parsed.single_host),
      github_repo: parsed.github_repo || fallback.github_repo,
      default_region: parsed.default_region || fallback.default_region,
      version: parsed.version || "",
    };
  } catch {
    return fallback;
  }
}

export function getStoredToken(apiBase: string): string {
  if (!apiBase) return "";
  try {
    return localStorage.getItem(TOKEN_PREFIX + apiBase) || "";
  } catch {
    return "";
  }
}

export function setStoredToken(apiBase: string, token: string): void {
  if (!apiBase) return;
  try {
    if (token) {
      localStorage.setItem(TOKEN_PREFIX + apiBase, token);
    } else {
      localStorage.removeItem(TOKEN_PREFIX + apiBase);
    }
  } catch {
    // Ignore storage errors (private browsing, quota exceeded).
  }
}

export function readRecentArcades(storageKey: string): RecentArcade[] {
  try {
    const raw = localStorage.getItem(storageKey);
    const parsed: unknown = raw ? JSON.parse(raw) : [];
    if (!Array.isArray(parsed)) return [];
    return parsed.filter(
      (item): item is RecentArcade =>
        Boolean(item) && typeof item === "object" && typeof (item as RecentArcade).slug === "string" && (item as RecentArcade).slug !== "",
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
      api_url: entry.api_url || "",
      lastVisited: entry.lastVisited ?? Date.now(),
    },
    ...readRecentArcades(storageKey).filter((item) => item.slug !== entry.slug),
  ].slice(0, 20);
  try {
    localStorage.setItem(storageKey, JSON.stringify(next));
  } catch {
    // Ignore storage errors.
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

export function loginURL(meta: HubArcadeMeta): string {
  if (!meta.api_base) return "/auth/google/login";
  const returnTo = window.location.origin + window.location.pathname;
  return `${meta.api_base}/auth/google/login?return_to=${encodeURIComponent(returnTo)}`;
}

export function playerArcadeURL(meta: HubArcadeMeta): string {
  if (meta.users_base_url && meta.arcade_slug) {
    return `${meta.users_base_url}/${encodeURIComponent(meta.arcade_slug)}`;
  }
  return meta.api_base || window.location.origin;
}

export function adminArcadeURL(meta: HubArcadeMeta): string {
  if (meta.admin_base_url && meta.arcade_slug) {
    const sameHost = meta.users_base_url === meta.admin_base_url;
    const prefix = sameHost ? "/admin/" : "/";
    return `${meta.admin_base_url}${prefix}${encodeURIComponent(meta.arcade_slug)}`;
  }
  return "";
}

export function mediaURL(apiBase: string, signedOrRelative: string | undefined, fallbackPath: string): string {
  const candidate = signedOrRelative || fallbackPath;
  if (!apiBase) return candidate;
  if (/^https?:\/\//i.test(candidate)) return candidate;
  return `${apiBase}${candidate.startsWith("/") ? "" : "/"}${candidate}`;
}

export function slugify(input: string): string {
  return input
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 40);
}

export function formatBytes(bytes: number): string {
  if (!bytes || bytes <= 0) return "0 MB";
  if (bytes >= 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024 * 1024)).toFixed(2)} GB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

export function formatDuration(sec: number): string {
  if (!sec || sec <= 0) return "";
  const total = Math.round(sec);
  const m = Math.floor(total / 60);
  const s = total % 60;
  return `${m}:${String(s).padStart(2, "0")}`;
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

export function formatSeenAgo(iso: string): string {
  if (!iso || iso.startsWith("0001-")) return "never";
  return formatRelativeTime(iso);
}

export function formatRecordedAt(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "Unknown time";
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
