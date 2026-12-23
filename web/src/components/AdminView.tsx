import { type ChangeEvent, type DragEvent, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { APIError, type ArcadeAPI } from "../lib/api";
import { copyToClipboard, formatSeenAgo, trimTrailingSlash } from "../lib/hub";
import { ensureTimezoneOption, getSortedTimezones } from "../lib/timezones";
import type { AdminArcadeSettings, AdminCabSummary, AdminUserSummary } from "../types";

export interface AdminViewProps {
  api: ArcadeAPI;
  slug: string;
  baseUrl: string;
  githubRepo: string;
  isArcadeAdmin: boolean;
  onArcadeUpdated?: (name: string) => void;
  onAlert: (msg: string) => void;
  onCabsChanged?: () => void;
}

type CabUserRole = "admin" | "triggerer" | "uploader";

interface CabUserRow {
  id: string;
  email: string;
  role: CabUserRole;
}

interface CabDraft {
  name: string;
  users: CabUserRow[];
  dirty: boolean;
}

interface ArcadeSettingsDraft {
  name: string;
  adminText: string;
  timezone: string;
  titlePrefix: string;
  dirty: boolean;
}

interface TestState {
  testing: boolean;
  kind?: "pending" | "ok" | "err";
  message?: string;
}

interface StatusMessage {
  kind: "pending" | "ok" | "err";
  text: string;
}

const ADMIN_POLL_INTERVAL_MS = 5000;
const TEST_POLL_INTERVAL_MS = 750;
const TEST_TIMEOUT_MS = 90_000;

const ROLE_RANK: Record<CabUserRole, number> = {
  admin: 0,
  triggerer: 1,
  uploader: 2,
};

let nextCabUserRowSeq = 1;
function makeCabUserRow(email = "", role: CabUserRole = "uploader"): CabUserRow {
  return { id: `row-${nextCabUserRowSeq++}`, email, role };
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => window.setTimeout(resolve, ms));
}

function parseEmailLines(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(/[\r\n,]+/)) {
    const email = part.trim();
    if (!email) continue;
    const key = email.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(email);
  }
  return out;
}

function allowlistsToRows(cab: {
  allowed_emails?: string[];
  trigger_emails?: string[];
  admin_emails?: string[];
}): CabUserRow[] {
  const byEmail = new Map<string, CabUserRow>();
  const add = (list: string[] | undefined, role: CabUserRole) => {
    for (const raw of list || []) {
      const email = raw.trim().toLowerCase();
      if (!email) continue;
      const existing = byEmail.get(email);
      if (!existing || ROLE_RANK[role] < ROLE_RANK[existing.role]) {
        byEmail.set(email, makeCabUserRow(email, role));
      }
    }
  };
  add(cab.admin_emails, "admin");
  add(cab.trigger_emails, "triggerer");
  add(cab.allowed_emails, "uploader");
  return Array.from(byEmail.values()).sort((a, b) => {
    const rankDiff = ROLE_RANK[a.role] - ROLE_RANK[b.role];
    return rankDiff !== 0 ? rankDiff : a.email.localeCompare(b.email);
  });
}

function rowsToAllowlists(rows: CabUserRow[]): {
  admin_emails: string[];
  trigger_emails: string[];
  allowed_emails: string[];
} {
  const byEmail = new Map<string, CabUserRole>();
  for (const row of rows) {
    const email = row.email.trim().toLowerCase();
    if (!email) continue;
    const existing = byEmail.get(email);
    if (!existing || ROLE_RANK[row.role] < ROLE_RANK[existing]) {
      byEmail.set(email, row.role);
    }
  }
  const admin_emails: string[] = [];
  const trigger_emails: string[] = [];
  const allowed_emails: string[] = [];
  for (const [email, role] of byEmail.entries()) {
    if (role === "admin") admin_emails.push(email);
    else if (role === "triggerer") trigger_emails.push(email);
    else allowed_emails.push(email);
  }
  return { admin_emails, trigger_emails, allowed_emails };
}

function draftFromCab(cab: AdminCabSummary): CabDraft {
  return {
    name: cab.name || "",
    users: allowlistsToRows(cab),
    dirty: false,
  };
}

function draftFromArcade(arcade: AdminArcadeSettings): ArcadeSettingsDraft {
  return {
    name: arcade.name || "",
    adminText: (arcade.admin_emails || []).join("\n"),
    timezone: arcade.timezone || "UTC",
    titlePrefix: arcade.title_prefix || "Cab Replay",
    dirty: false,
  };
}

function formatUpdatedClock(d: Date): string {
  return d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit", second: "2-digit" });
}

function badgeClasses(kind: "ok" | "warn" | "err" | "info"): { pill: string; dot: string } {
  switch (kind) {
    case "ok":
      return {
        pill: "border-ok/35 bg-ok/12 text-emerald-200",
        dot: "bg-ok",
      };
    case "warn":
      return {
        pill: "border-warn/35 bg-warn/12 text-amber-200",
        dot: "bg-warn",
      };
    case "err":
      return {
        pill: "border-danger/35 bg-danger/12 text-red-200",
        dot: "bg-danger",
      };
    case "info":
      return {
        pill: "border-border-strong bg-elevated text-muted",
        dot: "bg-indigo-400",
      };
  }
}

function HealthBadge({ kind, label }: { kind: "ok" | "warn" | "err" | "info"; label: string }) {
  const cls = badgeClasses(kind);
  return (
    <span
      className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium ${cls.pill}`}
    >
      <span className={`h-1.5 w-1.5 rounded-full ${cls.dot}`} aria-hidden="true" />
      <span>{label}</span>
    </span>
  );
}

function resultBannerClass(kind: "pending" | "ok" | "err"): string {
  if (kind === "ok") return "border-ok/35 bg-ok/10 text-emerald-200";
  if (kind === "err") return "border-danger/35 bg-danger/10 text-red-200";
  return "border-accent/35 bg-accent/10 text-indigo-200";
}

function extractClientIDFromJSON(raw: string): string {
  try {
    const parsed = JSON.parse(raw) as {
      web?: { client_id?: string };
      installed?: { client_id?: string };
      client_id?: string;
    };
    return parsed.web?.client_id || parsed.installed?.client_id || parsed.client_id || "";
  } catch {
    return "";
  }
}

export function AdminView({
  api,
  slug,
  baseUrl,
  githubRepo,
  isArcadeAdmin: initialIsArcadeAdmin,
  onArcadeUpdated,
  onAlert,
  onCabsChanged,
}: AdminViewProps) {
  const [arcade, setArcade] = useState<AdminArcadeSettings | null>(null);
  const [settingsDraft, setSettingsDraft] = useState<ArcadeSettingsDraft | null>(null);
  const [savingSettings, setSavingSettings] = useState(false);
  const [settingsStatus, setSettingsStatus] = useState<StatusMessage | null>(null);

  // Custom YouTube OAuth state
  const [oauthClientID, setOAuthClientID] = useState("");
  const [oauthClientSecret, setOAuthClientSecret] = useState("");
  const [oauthJSON, setOAuthJSON] = useState("");
  const [oauthFileName, setOAuthFileName] = useState("");
  const [oauthDragActive, setOAuthDragActive] = useState(false);
  const [savingOAuth, setSavingOAuth] = useState(false);
  const [oauthStatus, setOAuthStatus] = useState<StatusMessage | null>(null);
  const [redirectCopied, setRedirectCopied] = useState(false);

  const [cabs, setCabs] = useState<AdminCabSummary[]>([]);
  const [drafts, setDrafts] = useState<Record<string, CabDraft>>({});
  const [users, setUsers] = useState<AdminUserSummary[]>([]);
  const [arcadeAdmin, setArcadeAdmin] = useState(initialIsArcadeAdmin);
  const [lastUpdated, setLastUpdated] = useState<string>("Auto-refreshing every 5s");
  const [refreshing, setRefreshing] = useState(false);

  // Compact server status
  const [serverVersion, setServerVersion] = useState("");
  const [desiredDaemonVersion, setDesiredDaemonVersion] = useState("");
  const [publicURL, setPublicURL] = useState("");

  // Copy/reveal state
  const [revealedToken, setRevealedToken] = useState("");
  const [tokenCopied, setTokenCopied] = useState(false);
  const [playerLinkCopied, setPlayerLinkCopied] = useState(false);
  const [installCmdCopied, setInstallCmdCopied] = useState(false);
  const [serverURLCopied, setServerURLCopied] = useState(false);
  const [copiedUserEmail, setCopiedUserEmail] = useState("");

  // Create cab state
  const [newCabID, setNewCabID] = useState("");
  const [newCabName, setNewCabName] = useState("");
  const [creatingCab, setCreatingCab] = useState(false);

  // Per-cab transient UI state
  const [testStates, setTestStates] = useState<Record<string, TestState>>({});
  const [savingCabs, setSavingCabs] = useState<Record<string, "saving" | "saved" | "failed">>({});
  const [deletingCabs, setDeletingCabs] = useState<Record<string, boolean>>({});

  const mountedRef = useRef(true);
  const tokenCardRef = useRef<HTMLDivElement | null>(null);
  const oauthFileInputRef = useRef<HTMLInputElement | null>(null);
  const pendingFocusRowIDRef = useRef<string | null>(null);
  const rowInputRefs = useRef<Record<string, HTMLInputElement | null>>({});

  const timezoneOptions = useMemo(
    () => ensureTimezoneOption(getSortedTimezones(), settingsDraft?.timezone || arcade?.timezone || "UTC"),
    [arcade?.timezone, settingsDraft?.timezone],
  );

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  useEffect(() => {
    const targetID = pendingFocusRowIDRef.current;
    if (!targetID) return;
    const el = rowInputRefs.current[targetID];
    if (el) {
      el.focus();
      pendingFocusRowIDRef.current = null;
    }
  }, [drafts]);

  useEffect(() => {
    setArcadeAdmin((prev) => prev || initialIsArcadeAdmin);
  }, [initialIsArcadeAdmin]);

  const loadOverview = useCallback(
    async (silent: boolean) => {
      if (!silent) setRefreshing(true);
      try {
        const data = await api.getAdminOverview();
        if (!mountedRef.current) return;

        setArcadeAdmin(Boolean(data.is_arcade_admin));
        setServerVersion(data.server_version || "");
        setDesiredDaemonVersion(data.desired_daemon_version || "");
        setPublicURL(trimTrailingSlash(data.public_url || ""));
        setUsers(data.recent_users || []);

        if (data.arcade) {
          setArcade(data.arcade);
          setSettingsDraft((prev) =>
            prev && prev.dirty ? prev : draftFromArcade(data.arcade),
          );
          if (data.arcade.name) {
            onArcadeUpdated?.(data.arcade.name);
          }
        }

        const nextCabs = data.cabs || [];
        setCabs(nextCabs);

        // Preserve unsaved form edits: only initialize/refresh non-dirty drafts.
        setDrafts((prev) => {
          const next: Record<string, CabDraft> = {};
          for (const cab of nextCabs) {
            const existing = prev[cab.id];
            next[cab.id] = existing && existing.dirty ? existing : draftFromCab(cab);
          }
          return next;
        });

        setLastUpdated(`Updated ${formatUpdatedClock(new Date())} · auto-refreshes every 5s`);
      } catch (err) {
        if (!silent && mountedRef.current) {
          onAlert(
            err instanceof Error
              ? `Failed to load admin overview: ${err.message}`
              : "Failed to load admin overview.",
          );
        }
      } finally {
        if (!silent && mountedRef.current) setRefreshing(false);
      }
    },
    [api, onAlert, onArcadeUpdated],
  );

  useEffect(() => {
    void loadOverview(false);
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") {
        void loadOverview(true);
      }
    }, ADMIN_POLL_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [loadOverview]);

  const effectivePublicURL = trimTrailingSlash(publicURL || baseUrl || window.location.origin);
  const shareablePlayerURL = `${effectivePublicURL}/${encodeURIComponent(slug)}`;
  const installCommand = `irm https://raw.githubusercontent.com/${githubRepo || "kevinmost/stream-cab"}/main/scripts/install-daemon.ps1 | iex`;
  const callbackURL = arcade?.callback_url || `${effectivePublicURL}/auth/google/callback`;

  const flashCopy = async (text: string, setFlag: (v: boolean) => void) => {
    if (!text) return;
    if (await copyToClipboard(text)) {
      setFlag(true);
      window.setTimeout(() => {
        if (mountedRef.current) setFlag(false);
      }, 1500);
    }
  };

  const revealToken = (token: string) => {
    setRevealedToken(token);
    setTokenCopied(false);
    window.requestAnimationFrame(() => {
      tokenCardRef.current?.scrollIntoView({ behavior: "smooth", block: "nearest" });
    });
  };

  const handleCopyUserEmail = async (email: string) => {
    if (!email) return;
    const ok = await copyToClipboard(email);
    if (ok) {
      setCopiedUserEmail(email);
      window.setTimeout(() => {
        if (mountedRef.current) {
          setCopiedUserEmail((curr) => (curr === email ? "" : curr));
        }
      }, 1500);
    }
  };

  const updateSettingsField = (
    field: keyof Omit<ArcadeSettingsDraft, "dirty">,
    value: string,
  ) => {
    setSettingsDraft((prev) => {
      const base = prev || (arcade ? draftFromArcade(arcade) : null);
      if (!base) return prev;
      return {
        ...base,
        [field]: value,
        dirty: true,
      };
    });
  };

  const handleSaveSettings = async () => {
    if (!settingsDraft) return;
    setSettingsStatus(null);
    const cleanName = settingsDraft.name.trim();
    if (!cleanName) {
      setSettingsStatus({ kind: "err", text: "Arcade name cannot be empty." });
      return;
    }
    setSavingSettings(true);
    try {
      const adminEmails = parseEmailLines(settingsDraft.adminText);
      const res = await api.updateSettings({
        name: cleanName,
        admin_emails: adminEmails,
        timezone: settingsDraft.timezone,
        title_prefix: settingsDraft.titlePrefix.trim() || "Cab Replay",
      });
      if (!mountedRef.current) return;
      const updated = res.arcade;
      setArcade(updated);
      setSettingsDraft(draftFromArcade(updated));
      onArcadeUpdated?.(updated.name);
      setSettingsStatus({ kind: "ok", text: "✓ Arcade settings saved." });
    } catch (err) {
      if (mountedRef.current) {
        setSettingsStatus({
          kind: "err",
          text: `✗ ${err instanceof Error ? err.message : "Failed to save arcade settings."}`,
        });
      }
    } finally {
      if (mountedRef.current) setSavingSettings(false);
    }
  };

  const readOAuthFile = (file: File) => {
    setOAuthStatus(null);
    const reader = new FileReader();
    reader.onload = () => {
      const content = String(reader.result || "");
      const detectedID = extractClientIDFromJSON(content);
      if (!detectedID) {
        setOAuthStatus({
          kind: "err",
          text: "Could not find client_id inside that JSON file. Upload the OAuth Web Client JSON downloaded from Google Cloud.",
        });
        return;
      }
      setOAuthJSON(content);
      setOAuthFileName(file.name);
      setOAuthClientID(detectedID);
      setOAuthClientSecret("");
      setOAuthStatus({
        kind: "pending",
        text: `Loaded ${file.name} (${detectedID}). Click Save Custom OAuth to apply.`,
      });
    };
    reader.onerror = () => {
      setOAuthStatus({ kind: "err", text: "Failed to read that JSON file." });
    };
    reader.readAsText(file);
  };

  const handleOAuthDrop = (e: DragEvent<HTMLDivElement>) => {
    e.preventDefault();
    setOAuthDragActive(false);
    const file = e.dataTransfer.files?.[0];
    if (file) readOAuthFile(file);
  };

  const handleOAuthFileInput = (e: ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    if (file) readOAuthFile(file);
    e.target.value = "";
  };

  const handleSaveCustomOAuth = async () => {
    if (!arcade) return;
    setOAuthStatus(null);

    const hasJSON = oauthJSON.trim() !== "";
    const hasPair = oauthClientID.trim() !== "" && oauthClientSecret.trim() !== "";
    if (!hasJSON && !hasPair) {
      setOAuthStatus({
        kind: "err",
        text: "Drop a client_secret_*.json file or enter both Client ID and Client Secret.",
      });
      return;
    }

    const activeDraft = settingsDraft || draftFromArcade(arcade);
    setSavingOAuth(true);
    try {
      const res = await api.updateSettings({
        name: activeDraft.name.trim() || arcade.name,
        admin_emails: parseEmailLines(activeDraft.adminText),
        timezone: activeDraft.timezone || arcade.timezone,
        title_prefix: activeDraft.titlePrefix.trim() || arcade.title_prefix || "Cab Replay",
        ...(hasJSON
          ? { oauth_json: oauthJSON }
          : {
              oauth_client_id: oauthClientID.trim(),
              oauth_client_secret: oauthClientSecret.trim(),
            }),
      });
      if (!mountedRef.current) return;
      setArcade(res.arcade);
      setOAuthJSON("");
      setOAuthFileName("");
      setOAuthClientID("");
      setOAuthClientSecret("");
      setOAuthStatus({
        kind: "ok",
        text: "✓ Custom YouTube OAuth client saved (encrypted at rest). Players will reconnect on their next upload.",
      });
    } catch (err) {
      if (mountedRef.current) {
        setOAuthStatus({
          kind: "err",
          text: `✗ ${err instanceof Error ? err.message : "Failed to save custom OAuth client."}`,
        });
      }
    } finally {
      if (mountedRef.current) setSavingOAuth(false);
    }
  };

  const handleResetOAuth = async () => {
    if (!arcade) return;
    if (
      !window.confirm(
        "Reset this arcade back to the shared instance YouTube OAuth client? Custom credentials will be removed.",
      )
    ) {
      return;
    }
    const activeDraft = settingsDraft || draftFromArcade(arcade);
    setOAuthStatus(null);
    setSavingOAuth(true);
    try {
      const res = await api.updateSettings({
        name: activeDraft.name.trim() || arcade.name,
        admin_emails: parseEmailLines(activeDraft.adminText),
        timezone: activeDraft.timezone || arcade.timezone,
        title_prefix: activeDraft.titlePrefix.trim() || arcade.title_prefix || "Cab Replay",
        clear_custom_oauth: true,
      });
      if (!mountedRef.current) return;
      setArcade(res.arcade);
      setOAuthJSON("");
      setOAuthFileName("");
      setOAuthClientID("");
      setOAuthClientSecret("");
      setOAuthStatus({
        kind: "ok",
        text: "✓ Reset to shared instance YouTube OAuth client.",
      });
    } catch (err) {
      if (mountedRef.current) {
        setOAuthStatus({
          kind: "err",
          text: `✗ ${err instanceof Error ? err.message : "Failed to reset OAuth client."}`,
        });
      }
    } finally {
      if (mountedRef.current) setSavingOAuth(false);
    }
  };

  const handleCreateCab = async () => {
    onAlert("");
    const id = newCabID.trim().toLowerCase();
    const name = newCabName.trim();
    if (!id) {
      onAlert("Enter a Cab ID (e.g. main-cab-1).");
      return;
    }
    setCreatingCab(true);
    try {
      const data = await api.createCab(id, name);
      if (!mountedRef.current) return;
      setNewCabID("");
      setNewCabName("");
      const token = data.cab_token || data.daemon_token || "";
      if (token) revealToken(token);
      await loadOverview(true);
      onCabsChanged?.();
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to create cab.");
      }
    } finally {
      if (mountedRef.current) setCreatingCab(false);
    }
  };

  const updateDraftName = (cabID: string, cab: AdminCabSummary, value: string) => {
    setDrafts((prev) => {
      const base = prev[cabID] || draftFromCab(cab);
      return {
        ...prev,
        [cabID]: {
          ...base,
          name: value,
          dirty: true,
        },
      };
    });
  };

  const addDraftUser = (cabID: string, cab: AdminCabSummary) => {
    const row = makeCabUserRow("", "uploader");
    pendingFocusRowIDRef.current = row.id;
    setDrafts((prev) => {
      const base = prev[cabID] || draftFromCab(cab);
      return {
        ...prev,
        [cabID]: {
          ...base,
          users: [...base.users, row],
          dirty: true,
        },
      };
    });
  };

  const updateDraftUser = (
    cabID: string,
    cab: AdminCabSummary,
    rowID: string,
    patch: Partial<Pick<CabUserRow, "email" | "role">>,
  ) => {
    setDrafts((prev) => {
      const base = prev[cabID] || draftFromCab(cab);
      return {
        ...prev,
        [cabID]: {
          ...base,
          users: base.users.map((r) => (r.id === rowID ? { ...r, ...patch } : r)),
          dirty: true,
        },
      };
    });
  };

  const removeDraftUser = (cabID: string, cab: AdminCabSummary, rowID: string) => {
    delete rowInputRefs.current[rowID];
    setDrafts((prev) => {
      const base = prev[cabID] || draftFromCab(cab);
      return {
        ...prev,
        [cabID]: {
          ...base,
          users: base.users.filter((r) => r.id !== rowID),
          dirty: true,
        },
      };
    });
  };

  const handleSaveCab = async (cab: AdminCabSummary) => {
    const draft = drafts[cab.id] || draftFromCab(cab);
    const lists = rowsToAllowlists(draft.users);
    const payload = {
      name: draft.name,
      ...lists,
    };
    onAlert("");
    setSavingCabs((prev) => ({ ...prev, [cab.id]: "saving" }));
    try {
      await api.updateCab(cab.id, payload);
      if (!mountedRef.current) return;
      setDrafts((prev) => ({
        ...prev,
        [cab.id]: {
          name: payload.name,
          users: allowlistsToRows(payload),
          dirty: false,
        },
      }));
      setCabs((prev) => prev.map((c) => (c.id === cab.id ? { ...c, ...payload } : c)));
      setSavingCabs((prev) => ({ ...prev, [cab.id]: "saved" }));
      onCabsChanged?.();
    } catch (err) {
      if (!mountedRef.current) return;
      onAlert(err instanceof Error ? err.message : "Failed to update cab.");
      setSavingCabs((prev) => ({ ...prev, [cab.id]: "failed" }));
    } finally {
      window.setTimeout(() => {
        if (mountedRef.current) {
          setSavingCabs((prev) => {
            const next = { ...prev };
            delete next[cab.id];
            return next;
          });
        }
      }, 1800);
    }
  };

  const handleRotateToken = async (cab: AdminCabSummary) => {
    if (
      !window.confirm(
        `Rotate daemon token for ${cab.id}? The existing cab PC will disconnect until updated.`,
      )
    ) {
      return;
    }
    onAlert("");
    try {
      const data = await api.rotateCabToken(cab.id);
      if (!mountedRef.current) return;
      const token = data.cab_token || data.daemon_token || "";
      if (token) {
        revealToken(token);
      } else {
        onAlert("Failed to rotate token.");
      }
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to rotate token.");
      }
    }
  };

  const handleDeleteCab = async (cab: AdminCabSummary) => {
    const displayName = cab.name || cab.id;
    if (
      !window.confirm(
        `Permanently delete cab "${displayName}" (${cab.id})? Its synced replay metadata will be removed and its daemon token will stop working.`,
      )
    ) {
      return;
    }
    onAlert("");
    setDeletingCabs((prev) => ({ ...prev, [cab.id]: true }));
    try {
      await api.deleteCab(cab.id);
      if (!mountedRef.current) return;
      setCabs((prev) => prev.filter((c) => c.id !== cab.id));
      setDrafts((prev) => {
        const next = { ...prev };
        delete next[cab.id];
        return next;
      });
      await loadOverview(true);
      onCabsChanged?.();
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to delete cab.");
      }
    } finally {
      if (mountedRef.current) {
        setDeletingCabs((prev) => {
          const next = { ...prev };
          delete next[cab.id];
          return next;
        });
      }
    }
  };

  const handleTestTrigger = async (cab: AdminCabSummary) => {
    if (testStates[cab.id]?.testing) return;
    setTestStates((prev) => ({
      ...prev,
      [cab.id]: { testing: true, kind: "pending", message: "Sending save_replay to daemon…" },
    }));

    try {
      const { command } = await api.triggerSave(cab.id);
      if (!command?.id) {
        if (mountedRef.current) {
          setTestStates((prev) => ({
            ...prev,
            [cab.id]: {
              testing: false,
              kind: "err",
              message: "✗ Failed: Server did not return a command ID",
            },
          }));
        }
        return;
      }

      if (mountedRef.current) {
        setTestStates((prev) => ({
          ...prev,
          [cab.id]: {
            testing: true,
            kind: "pending",
            message: command.status_detail || "Queued — waiting for cab daemon…",
          },
        }));
      }

      const deadline = Date.now() + TEST_TIMEOUT_MS;
      let finished = false;
      let transientErrors = 0;
      while (mountedRef.current && Date.now() < deadline) {
        await sleep(TEST_POLL_INTERVAL_MS);
        if (!mountedRef.current) return;
        let cmd;
        try {
          const res = await api.getCommand(command.id);
          cmd = res.command;
          transientErrors = 0;
        } catch (pollErr) {
          const isClientError =
            pollErr instanceof APIError && pollErr.status >= 400 && pollErr.status < 500;
          if (!isClientError && transientErrors < 2) {
            transientErrors += 1;
            continue;
          }
          throw pollErr;
        }
        if (cmd.status === "pending" || cmd.status === "running") {
          setTestStates((prev) => ({
            ...prev,
            [cab.id]: {
              testing: true,
              kind: "pending",
              message:
                cmd.status_detail ||
                (cmd.status === "running"
                  ? "Cab daemon is saving replay…"
                  : "Queued — waiting for cab daemon…"),
            },
          }));
          continue;
        }
        if (cmd.status === "done") {
          const rid = cmd.result_replay_id ? ` ${cmd.result_replay_id}` : "";
          setTestStates((prev) => ({
            ...prev,
            [cab.id]: {
              testing: false,
              kind: "ok",
              message: `✓ ${cmd.status_detail || `Daemon triggered OBS & synced replay${rid}`}`,
            },
          }));
          finished = true;
          void loadOverview(true);
          break;
        }
        if (cmd.status === "failed") {
          setTestStates((prev) => ({
            ...prev,
            [cab.id]: {
              testing: false,
              kind: "err",
              message: `✗ Failed: ${cmd.error_message || "Cab failed to save replay"}`,
            },
          }));
          finished = true;
          break;
        }
      }
      if (!finished && mountedRef.current) {
        setTestStates((prev) => ({
          ...prev,
          [cab.id]: {
            testing: false,
            kind: "err",
            message: "✗ Failed: Timed out waiting for cab daemon",
          },
        }));
      }
    } catch (err) {
      if (mountedRef.current) {
        setTestStates((prev) => ({
          ...prev,
          [cab.id]: {
            testing: false,
            kind: "err",
            message: `✗ Failed: ${err instanceof Error ? err.message : "unknown error"}`,
          },
        }));
      }
    }
  };

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold text-ink">Arcade Management</h2>
          <p className="text-xs text-muted">{lastUpdated}</p>
        </div>
        <button
          type="button"
          disabled={refreshing}
          onClick={() => {
            onAlert("");
            void loadOverview(false);
          }}
          className="rounded-xl border border-border-strong bg-elevated px-3.5 py-1.5 text-xs font-semibold text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-50"
        >
          {refreshing ? "Refreshing…" : "Refresh Status"}
        </button>
      </div>

      {/* Player Link card */}
      <div className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="text-sm font-semibold text-ink">Player Link</div>
          <div className="flex items-center gap-2">
            <a
              href={`/${encodeURIComponent(slug)}`}
              className="rounded-lg border border-border bg-bg px-3 py-1 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
            >
              Open Player View
            </a>
            <button
              type="button"
              onClick={() => void flashCopy(shareablePlayerURL, setPlayerLinkCopied)}
              className="rounded-lg border border-border-strong bg-elevated px-3 py-1 text-xs font-medium text-ink transition hover:bg-border"
            >
              {playerLinkCopied ? "Copied ✓" : "Copy Link"}
            </button>
          </div>
        </div>
        <p className="mt-1 text-xs text-muted">
          Share this unlisted link with players so they can preview &amp; upload their replays.
        </p>
        <a
          href={shareablePlayerURL}
          target="_blank"
          rel="noopener noreferrer"
          className="mt-2.5 block break-all rounded-xl border border-border bg-bg px-3 py-2 font-mono text-xs text-indigo-300 transition hover:border-border-strong hover:text-indigo-200"
        >
          {shareablePlayerURL}
        </a>
      </div>

      {/* Compact Server & Target Daemon Version card */}
      <div className="grid grid-cols-1 gap-3 rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20 sm:grid-cols-2">
        <div>
          <div className="text-[11px] font-medium uppercase tracking-wide text-subtle">
            Server Version
          </div>
          <div className="mt-0.5 font-mono text-sm font-semibold text-ink">
            {serverVersion || "unknown"}
          </div>
        </div>
        <div>
          <div className="text-[11px] font-medium uppercase tracking-wide text-subtle">
            Target Daemon Version
          </div>
          <div className="mt-0.5 font-mono text-sm font-semibold text-ink">
            {desiredDaemonVersion || serverVersion || "latest"}
          </div>
        </div>
      </div>

      {/* Arcade Settings (arcade admin / super-admin only) */}
      {arcadeAdmin && arcade && settingsDraft ? (
        <section className="space-y-4 rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20 sm:p-5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 className="text-sm font-semibold text-ink">Arcade Settings</h3>
              <p className="mt-0.5 text-xs text-muted">
                Configure display name, arcade-level admins, timezone, and YouTube title prefix.
              </p>
            </div>
            {settingsDraft.dirty ? (
              <span className="rounded-full border border-warn/35 bg-warn/12 px-2 py-0.5 text-[11px] font-medium text-amber-200">
                Unsaved changes
              </span>
            ) : null}
          </div>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <label className="block space-y-1">
              <span className="text-xs font-medium text-muted">Arcade Name</span>
              <input
                type="text"
                maxLength={80}
                value={settingsDraft.name}
                onChange={(e) => updateSettingsField("name", e.target.value)}
                className="w-full rounded-xl border border-border bg-bg px-3 py-2 text-sm text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
              />
            </label>

            <label className="block space-y-1">
              <span className="text-xs font-medium text-muted">Replay Title Prefix</span>
              <input
                type="text"
                maxLength={60}
                value={settingsDraft.titlePrefix}
                onChange={(e) => updateSettingsField("titlePrefix", e.target.value)}
                placeholder="Cab Replay"
                className="w-full rounded-xl border border-border bg-bg px-3 py-2 text-sm text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
              />
            </label>
          </div>

          <label className="block space-y-1">
            <span className="text-xs font-medium text-muted">Timezone</span>
            <select
              value={settingsDraft.timezone}
              onChange={(e) => updateSettingsField("timezone", e.target.value)}
              className="w-full rounded-xl border border-border bg-bg px-3 py-2 text-sm text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
            >
              {timezoneOptions.map((tz) => (
                <option key={tz.value} value={tz.value}>
                  {tz.label}
                </option>
              ))}
            </select>
          </label>

          <label className="block space-y-1">
            <span className="text-xs font-medium text-muted">
              Admin Google Emails (one per line or comma-separated)
            </span>
            <textarea
              rows={2}
              value={settingsDraft.adminText}
              onChange={(e) => updateSettingsField("adminText", e.target.value)}
              className="w-full rounded-xl border border-border bg-bg px-3 py-2 font-mono text-xs text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
            />
            {arcade.owner_emails?.length ? (
              <span className="block text-[11px] text-subtle">
                Owners: {arcade.owner_emails.join(", ")}
              </span>
            ) : null}
          </label>

          <div className="flex flex-wrap items-center gap-3">
            <button
              type="button"
              disabled={savingSettings}
              onClick={() => void handleSaveSettings()}
              className="rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-50"
            >
              {savingSettings ? "Saving…" : "Save Arcade Settings"}
            </button>
          </div>

          {settingsStatus ? (
            <div
              role="status"
              className={`rounded-xl border px-3 py-2 text-xs ${resultBannerClass(settingsStatus.kind)}`}
            >
              {settingsStatus.text}
            </div>
          ) : null}

          {/* Collapsible Optional Custom YouTube OAuth Client */}
          <details className="group overflow-hidden rounded-xl border border-border bg-bg/50">
            <summary className="flex cursor-pointer list-none items-center justify-between gap-2 px-4 py-3 text-xs font-semibold text-muted transition hover:text-ink">
              <div className="flex flex-wrap items-center gap-2">
                <span>Custom YouTube OAuth Client (Optional — High-Volume Arcades)</span>
                {arcade.has_custom_oauth ? (
                  <span className="rounded-full border border-ok/35 bg-ok/15 px-2 py-0.5 text-[10px] font-medium text-emerald-200">
                    Custom Active
                  </span>
                ) : (
                  <span className="rounded-full border border-border-strong bg-elevated px-2 py-0.5 text-[10px] font-medium text-muted">
                    Shared Default
                  </span>
                )}
              </div>
              <span className="text-subtle transition group-open:rotate-180">▾</span>
            </summary>

            <div className="space-y-4 border-t border-border px-4 py-4">
              <p className="text-xs leading-relaxed text-muted">
                By default, this arcade uses the shared instance YouTube OAuth client with zero
                setup required. High-volume arcades can optionally attach their own Google Cloud
                OAuth Web Client for dedicated YouTube Data API upload quota.
              </p>

              {arcade.has_custom_oauth && arcade.oauth_client_id ? (
                <div className="rounded-xl border border-ok/30 bg-ok/10 px-3 py-2 text-xs text-emerald-200">
                  Active custom client ID:{" "}
                  <code className="break-all font-mono">{arcade.oauth_client_id}</code>
                </div>
              ) : null}

              <div className="space-y-1.5">
                <div className="text-xs font-medium text-muted">Authorized Redirect URI</div>
                <div className="flex flex-wrap items-center gap-2 rounded-xl border border-border bg-surface px-3 py-2">
                  <code className="min-w-0 flex-1 break-all font-mono text-xs text-ink">
                    {callbackURL}
                  </code>
                  <button
                    type="button"
                    onClick={() => void flashCopy(callbackURL, setRedirectCopied)}
                    className="shrink-0 rounded-lg border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink transition hover:bg-border"
                  >
                    {redirectCopied ? "Copied ✓" : "Copy URI"}
                  </button>
                </div>
              </div>

              <div
                onDragOver={(e) => {
                  e.preventDefault();
                  setOAuthDragActive(true);
                }}
                onDragLeave={() => setOAuthDragActive(false)}
                onDrop={handleOAuthDrop}
                className={`rounded-xl border border-dashed px-4 py-4 text-center transition ${
                  oauthDragActive
                    ? "border-accent bg-accent/10"
                    : "border-border-strong bg-surface/60"
                }`}
              >
                <input
                  ref={oauthFileInputRef}
                  type="file"
                  accept="application/json,.json"
                  onChange={handleOAuthFileInput}
                  className="hidden"
                />
                <p className="text-xs text-muted">
                  Drag and drop your{" "}
                  <code className="rounded bg-bg px-1 py-0.5 font-mono text-[11px] text-ink">
                    client_secret_*.json
                  </code>{" "}
                  file here, or{" "}
                  <button
                    type="button"
                    onClick={() => oauthFileInputRef.current?.click()}
                    className="font-semibold text-indigo-300 hover:text-indigo-200 hover:underline"
                  >
                    browse
                  </button>
                </p>
                {oauthFileName ? (
                  <div className="mt-2 inline-flex items-center gap-2 rounded-lg border border-indigo-400/35 bg-indigo-500/15 px-2.5 py-1 text-[11px] text-indigo-200">
                    <span className="font-mono">{oauthFileName}</span>
                    <button
                      type="button"
                      onClick={() => {
                        setOAuthJSON("");
                        setOAuthFileName("");
                        setOAuthClientID("");
                      }}
                      className="text-indigo-200/80 hover:text-white"
                    >
                      ✕
                    </button>
                  </div>
                ) : null}
              </div>

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <label className="block space-y-1">
                  <span className="text-xs font-medium text-muted">Or Client ID</span>
                  <input
                    type="text"
                    value={oauthClientID}
                    onChange={(e) => {
                      setOAuthJSON("");
                      setOAuthFileName("");
                      setOAuthClientID(e.target.value);
                    }}
                    placeholder="123456.apps.googleusercontent.com"
                    autoComplete="off"
                    className="w-full rounded-xl border border-border bg-surface px-3 py-2 font-mono text-xs text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                  />
                </label>

                <label className="block space-y-1">
                  <span className="text-xs font-medium text-muted">Client Secret</span>
                  <input
                    type="password"
                    value={oauthClientSecret}
                    onChange={(e) => {
                      setOAuthJSON("");
                      setOAuthFileName("");
                      setOAuthClientSecret(e.target.value);
                    }}
                    placeholder={oauthJSON ? "Loaded from JSON file" : "GOCSPX-..."}
                    autoComplete="off"
                    className="w-full rounded-xl border border-border bg-surface px-3 py-2 font-mono text-xs text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                  />
                </label>
              </div>

              <div className="flex flex-wrap items-center gap-2">
                <button
                  type="button"
                  disabled={savingOAuth}
                  onClick={() => void handleSaveCustomOAuth()}
                  className="rounded-xl bg-accent px-4 py-1.5 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {savingOAuth ? "Saving…" : "Save Custom OAuth"}
                </button>
                {arcade.has_custom_oauth ? (
                  <button
                    type="button"
                    disabled={savingOAuth}
                    onClick={() => void handleResetOAuth()}
                    className="rounded-xl border border-danger/40 bg-danger/15 px-3.5 py-1.5 text-xs font-semibold text-red-200 transition hover:bg-danger/25 disabled:cursor-not-allowed disabled:opacity-50"
                  >
                    Reset to Shared OAuth
                  </button>
                ) : null}
              </div>

              {oauthStatus ? (
                <div
                  role="status"
                  className={`rounded-xl border px-3 py-2 text-xs ${resultBannerClass(oauthStatus.kind)}`}
                >
                  {oauthStatus.text}
                </div>
              ) : null}
            </div>
          </details>
        </section>
      ) : null}

      {/* One-time daemon token reveal */}
      {revealedToken ? (
        <div
          ref={tokenCardRef}
          className="rounded-2xl border border-warn/40 bg-warn/10 p-4 shadow-md shadow-black/25"
        >
          <div className="flex items-start justify-between gap-3">
            <div className="text-sm font-semibold text-amber-200">
              Cab Daemon Token (shown once!)
            </div>
            <button
              type="button"
              onClick={() => setRevealedToken("")}
              className="text-xs text-muted hover:text-ink"
            >
              Dismiss
            </button>
          </div>
          <p className="mt-1 text-xs text-amber-100/80">
            Paste this into{" "}
            <code className="rounded bg-black/30 px-1.5 py-0.5 font-mono text-[11px]">
              stream-cab-daemon.exe setup
            </code>{" "}
            on the Windows OBS PC (Server URL:{" "}
            <code className="rounded bg-black/30 px-1 py-0.5 font-mono text-[11px]">
              {effectivePublicURL}
            </code>
            ). It will not be shown again.
          </p>
          <code className="mt-2.5 block break-all rounded-xl border border-warn/30 bg-bg/80 px-3 py-2 font-mono text-xs text-amber-100">
            {revealedToken}
          </code>
          <button
            type="button"
            onClick={() => void flashCopy(revealedToken, setTokenCopied)}
            className="mt-3 rounded-xl border border-warn/35 bg-elevated px-3.5 py-1.5 text-xs font-semibold text-ink transition hover:bg-border"
          >
            {tokenCopied ? "Copied ✓" : "Copy Token"}
          </button>
        </div>
      ) : null}

      {/* Windows Cab Daemon Installer card */}
      <div className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-ink">Windows Cab Daemon Setup</h3>
            <p className="mt-0.5 text-xs text-muted">
              Run in PowerShell on each cabinet&apos;s Windows OBS PC to install and connect the
              daemon.
            </p>
          </div>
        </div>
        <div className="mt-3 space-y-2.5">
          <div className="flex flex-wrap items-center gap-2 rounded-xl border border-border bg-bg px-3 py-2">
            <code className="min-w-0 flex-1 break-all font-mono text-xs text-ink">
              {installCommand}
            </code>
            <button
              type="button"
              onClick={() => void flashCopy(installCommand, setInstallCmdCopied)}
              className="shrink-0 rounded-lg border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink transition hover:bg-border"
            >
              {installCmdCopied ? "Copied ✓" : "Copy Command"}
            </button>
          </div>
          <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
            <span>Server URL when prompted:</span>
            <code className="rounded bg-bg px-1.5 py-0.5 font-mono text-ink">
              {effectivePublicURL}
            </code>
            <button
              type="button"
              onClick={() => void flashCopy(effectivePublicURL, setServerURLCopied)}
              className="rounded-md border border-border bg-elevated px-2 py-0.5 text-[11px] font-medium text-ink transition hover:bg-border"
            >
              {serverURLCopied ? "Copied ✓" : "Copy"}
            </button>
          </div>
        </div>
      </div>

      {/* Add New Cab (arcade admin only) */}
      {arcadeAdmin ? (
        <div className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20">
          <h3 className="text-sm font-semibold text-ink">Add New Cab</h3>
          <div className="mt-3 grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            <input
              type="text"
              value={newCabID}
              onChange={(e) => setNewCabID(e.target.value)}
              placeholder="cab-id (e.g. main-cab-1)"
              className="rounded-xl border border-border bg-bg px-3 py-2 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
            />
            <input
              type="text"
              value={newCabName}
              onChange={(e) => setNewCabName(e.target.value)}
              placeholder="Display name (e.g. Main Arcade Cab #1)"
              className="rounded-xl border border-border bg-bg px-3 py-2 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
            />
          </div>
          <button
            type="button"
            disabled={creatingCab}
            onClick={() => void handleCreateCab()}
            className="mt-3 rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-50"
          >
            {creatingCab ? "Creating…" : "Create Cab & Generate Token"}
          </button>
        </div>
      ) : null}

      {/* Cab cards */}
      {cabs.length === 0 ? (
        <div className="rounded-2xl border border-border bg-surface p-6 text-center text-sm text-muted">
          No cabs configured yet. Create your first cab above to generate a daemon token.
        </div>
      ) : (
        <div className="space-y-4">
          {cabs.map((cab) => {
            const draft = drafts[cab.id] || draftFromCab(cab);
            const testState = testStates[cab.id];
            const saveState = savingCabs[cab.id];
            const isDeleting = Boolean(deletingCabs[cab.id]);
            const canTest = Boolean(
              cab.online && cab.obs_connected && cab.replay_buffer_active && !testState?.testing,
            );

            let testDisabledReason = "";
            if (!cab.online) testDisabledReason = "Daemon is offline";
            else if (!cab.obs_connected) testDisabledReason = "OBS is disconnected";
            else if (!cab.replay_buffer_active) testDisabledReason = "OBS Replay Buffer is OFF";

            const seen = formatSeenAgo(cab.last_seen_at);
            const daemonVer = cab.daemon_version || "";
            const daemonVersionMismatch = Boolean(
              cab.online && desiredDaemonVersion && daemonVer !== desiredDaemonVersion,
            );
            const replayCount = Number(cab.recent_replays_count || 0);

            return (
              <article
                key={cab.id}
                className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <h3 className="text-base font-semibold text-ink">
                    {cab.name || cab.id}{" "}
                    <span className="font-mono text-xs font-normal text-subtle">({cab.id})</span>
                  </h3>
                  {draft.dirty ? (
                    <span className="rounded-full border border-warn/35 bg-warn/12 px-2 py-0.5 text-[11px] font-medium text-amber-200">
                      Unsaved changes
                    </span>
                  ) : null}
                </div>

                {/* Live health badges */}
                <div className="mt-2.5 flex flex-wrap gap-2">
                  {cab.online ? (
                    daemonVersionMismatch ? (
                      <HealthBadge
                        kind="warn"
                        label={`Daemon ${daemonVer || "unknown"} → syncing to ${desiredDaemonVersion} (${seen})`}
                      />
                    ) : (
                      <HealthBadge
                        kind="ok"
                        label={`Daemon Online (seen ${seen}${daemonVer ? ` · ${daemonVer}` : ""})`}
                      />
                    )
                  ) : (
                    <HealthBadge
                      kind="err"
                      label={
                        seen === "never"
                          ? "Daemon Offline (Never connected)"
                          : `Daemon Offline (last seen ${seen})`
                      }
                    />
                  )}

                  {cab.online && cab.obs_connected ? (
                    <HealthBadge
                      kind="ok"
                      label={`OBS Connected${cab.obs_version ? ` (${cab.obs_version})` : ""}`}
                    />
                  ) : (
                    <HealthBadge kind="err" label="OBS Disconnected" />
                  )}

                  {cab.online && cab.obs_connected && cab.replay_buffer_active ? (
                    <HealthBadge kind="ok" label="Replay Buffer Active" />
                  ) : (
                    <HealthBadge kind="warn" label="Replay Buffer OFF" />
                  )}

                  <HealthBadge
                    kind="info"
                    label={`${replayCount} ${replayCount === 1 ? "replay" : "replays"} (48h)`}
                  />
                </div>

                {/* Test trigger */}
                <div className="mt-3 flex flex-wrap items-center gap-2.5">
                  <button
                    type="button"
                    disabled={!canTest}
                    title={
                      testDisabledReason
                        ? `Cannot test trigger: ${testDisabledReason}`
                        : "Send save_replay to daemon and verify OBS saves & syncs a replay"
                    }
                    onClick={() => void handleTestTrigger(cab)}
                    className="rounded-xl border border-border-strong bg-elevated px-3 py-1.5 text-xs font-semibold text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-50"
                  >
                    {testState?.testing ? "Testing…" : "Test Trigger OBS Save"}
                  </button>
                  {testDisabledReason && !testState?.testing ? (
                    <span className="text-xs text-subtle">{testDisabledReason}</span>
                  ) : null}
                </div>

                {testState?.kind && testState.message ? (
                  <div
                    role="status"
                    className={`mt-2.5 flex items-center gap-2 rounded-xl border px-3 py-2 text-xs ${resultBannerClass(testState.kind)}`}
                  >
                    {testState.kind === "pending" ? (
                      <span
                        className="h-2 w-2 shrink-0 animate-pulse rounded-full bg-indigo-400"
                        aria-hidden="true"
                      />
                    ) : null}
                    <span>{testState.message}</span>
                  </div>
                ) : null}

                {/* Editable form fields */}
                <div className="mt-4 space-y-4">
                  <div>
                    <label
                      htmlFor={`cab-name-${cab.id}`}
                      className="mb-1 block text-xs font-medium text-muted"
                    >
                      Display Name
                    </label>
                    <input
                      id={`cab-name-${cab.id}`}
                      type="text"
                      value={draft.name}
                      onChange={(e) => updateDraftName(cab.id, cab, e.target.value)}
                      className="w-full rounded-xl border border-border bg-bg px-3 py-2 text-sm text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                    />
                  </div>

                  <div>
                    <div className="mb-1.5 text-xs font-medium text-muted">Users &amp; Roles</div>
                    <p className="mb-2.5 text-xs leading-relaxed text-subtle">
                      <span className="font-semibold text-muted">Admin</span> — Edit cab users,
                      settings, and daemon token (includes Triggerer &amp; Uploader).{" "}
                      <span className="font-semibold text-muted">Triggerer</span> — Remotely
                      trigger OBS Save Replay Buffer (includes Uploader).{" "}
                      <span className="font-semibold text-muted">Uploader</span> — View saved
                      replays and upload clips to YouTube.
                    </p>

                    <div className="rounded-xl border border-border bg-bg/60">
                      {draft.users.length > 0 ? (
                        <>
                          <div className="flex items-center gap-2 border-b border-border px-3 py-1.5 text-[11px] font-medium uppercase tracking-wide text-subtle">
                            <span className="min-w-0 flex-1">Email</span>
                            <span className="w-32 shrink-0">Role</span>
                            <span className="w-7 shrink-0" aria-hidden="true" />
                          </div>
                          <div className="divide-y divide-border/70">
                            {draft.users.map((row) => (
                              <div key={row.id} className="flex items-center gap-2 px-3 py-2">
                                <input
                                  ref={(el) => {
                                    if (el) {
                                      rowInputRefs.current[row.id] = el;
                                    } else {
                                      delete rowInputRefs.current[row.id];
                                    }
                                  }}
                                  type="email"
                                  list="arcade-recent-users"
                                  aria-label="User email"
                                  placeholder="player@example.com"
                                  value={row.email}
                                  onChange={(e) =>
                                    updateDraftUser(cab.id, cab, row.id, { email: e.target.value })
                                  }
                                  className="min-w-0 flex-1 rounded-lg border border-border bg-bg px-2.5 py-1.5 font-mono text-xs text-ink placeholder:text-subtle/70 focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                                />
                                <div className="flex shrink-0 items-center gap-2">
                                  <select
                                    aria-label="Role"
                                    value={row.role}
                                    onChange={(e) =>
                                      updateDraftUser(cab.id, cab, row.id, {
                                        role: e.target.value as CabUserRole,
                                      })
                                    }
                                    className="w-32 rounded-lg border border-border bg-bg px-2.5 py-1.5 text-xs font-medium text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                                  >
                                    <option value="admin">Admin</option>
                                    <option value="triggerer">Triggerer</option>
                                    <option value="uploader">Uploader</option>
                                  </select>
                                  <button
                                    type="button"
                                    aria-label="Remove user"
                                    title="Remove user"
                                    onClick={() => removeDraftUser(cab.id, cab, row.id)}
                                    className="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg border border-transparent text-sm leading-none text-subtle transition hover:border-danger/35 hover:bg-danger/15 hover:text-red-200"
                                  >
                                    ×
                                  </button>
                                </div>
                              </div>
                            ))}
                          </div>
                        </>
                      ) : (
                        <div className="px-3 py-3 text-xs text-subtle">
                          No cab-specific users yet. Arcade admins always have full access.
                        </div>
                      )}

                      <div className="border-t border-border/80 px-3 py-2">
                        <button
                          type="button"
                          onClick={() => addDraftUser(cab.id, cab)}
                          className="rounded-lg border border-border-strong bg-elevated px-3 py-1 text-xs font-medium text-ink transition hover:bg-border"
                        >
                          + Add User
                        </button>
                      </div>
                    </div>
                  </div>
                </div>

                {/* Actions */}
                <div className="mt-4 flex flex-wrap gap-2">
                  <button
                    type="button"
                    disabled={saveState === "saving"}
                    onClick={() => void handleSaveCab(cab)}
                    className="rounded-xl bg-accent px-4 py-1.5 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-50"
                  >
                    {saveState === "saving"
                      ? "Saving…"
                      : saveState === "saved"
                        ? "Saved ✓"
                        : saveState === "failed"
                          ? "Save Failed"
                          : "Save Changes"}
                  </button>
                  <button
                    type="button"
                    onClick={() => void handleRotateToken(cab)}
                    className="rounded-xl border border-border-strong bg-elevated px-3.5 py-1.5 text-xs font-semibold text-ink transition hover:bg-border"
                  >
                    Rotate Cab Token
                  </button>
                  {cab.can_delete ? (
                    <button
                      type="button"
                      disabled={isDeleting}
                      onClick={() => void handleDeleteCab(cab)}
                      className="rounded-xl border border-danger/40 bg-danger/15 px-3.5 py-1.5 text-xs font-semibold text-red-200 transition hover:bg-danger/25 disabled:cursor-not-allowed disabled:opacity-50"
                    >
                      {isDeleting ? "Deleting…" : "Delete Cab"}
                    </button>
                  ) : null}
                </div>
              </article>
            );
          })}
        </div>
      )}

      <datalist id="arcade-recent-users">
        {users.map((u) => (
          <option key={u.google_sub || u.email} value={u.email} />
        ))}
      </datalist>

      {/* Recently Signed-In Users */}
      <div className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20">
        <h3 className="text-sm font-semibold text-ink">Recently Signed-In Users</h3>
        <p className="mt-1 text-xs text-muted">
          Players associated with this arcade appear here so you can easily copy their Google email
          into a cab allowlist.
        </p>

        {users.length === 0 ? (
          <div className="mt-3 text-xs text-subtle">No users found for this arcade yet.</div>
        ) : (
          <div className="mt-3 divide-y divide-border">
            {users.map((u) => (
              <div
                key={u.google_sub || u.email}
                className="flex items-center justify-between gap-3 py-2.5"
              >
                <div className="min-w-0">
                  <span className="break-all font-mono text-xs text-ink">{u.email}</span>
                  {u.name ? <span className="ml-2 text-xs text-muted">({u.name})</span> : null}
                </div>
                <button
                  type="button"
                  title={`Copy ${u.email}`}
                  onClick={() => void handleCopyUserEmail(u.email)}
                  className="shrink-0 rounded-lg border border-border bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink transition hover:border-border-strong hover:bg-border"
                >
                  {copiedUserEmail === u.email ? "Copied ✓" : "Copy"}
                </button>
              </div>
            ))}
          </div>
        )}
      </div>
    </div>
  );
}
