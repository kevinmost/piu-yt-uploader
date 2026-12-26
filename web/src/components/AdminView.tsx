import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { APIError, type ArcadeAPI, platformAPI } from "../lib/api";
import {
  copyToClipboard,
  formatExpiresIn,
  formatRelativeTime,
  formatScoreShort,
  formatSeenAgo,
  formatSpanDuration,
  trimTrailingSlash,
} from "../lib/hub";
import { ensureTimezoneOption, getSortedTimezones } from "../lib/timezones";
import type {
  AdminArcadeSettings,
  AdminCabSummary,
  AdminGameTagMember,
  AdminUnmappedTag,
  ArcadeAdminUser,
  CabMemberView,
  GameProfile,
  InviteCodeItem,
  TestDetectionResult,
} from "../types";
import { useConfirmDialog } from "./ConfirmDialog";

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

interface CabDraft {
  name: string;
  gameType: string;
  obsCaptureSource: string;
  autoSaveDisabled: boolean;
  tunnelEnabled?: boolean; // set only once the super-admin changes the checkbox
  dirty: boolean;
}

interface DetectTestState {
  testing: boolean;
  kind?: "pending" | "ok" | "err";
  message?: string;
  result?: TestDetectionResult | null;
}

interface ArcadeSettingsDraft {
  name: string;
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

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => window.setTimeout(resolve, ms));
}

function draftFromCab(cab: AdminCabSummary): CabDraft {
  return {
    name: cab.name || "",
    gameType: cab.game_type || "",
    obsCaptureSource: cab.obs_capture_source || "",
    autoSaveDisabled: Boolean(cab.auto_save_disabled),
    dirty: false,
  };
}

function draftFromArcade(arcade: AdminArcadeSettings): ArcadeSettingsDraft {
  return {
    name: arcade.name || "",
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
      return { pill: "border-ok/35 bg-ok/12 text-emerald-200", dot: "bg-ok" };
    case "warn":
      return { pill: "border-warn/35 bg-warn/12 text-amber-200", dot: "bg-warn" };
    case "err":
      return { pill: "border-danger/35 bg-danger/12 text-red-200", dot: "bg-danger" };
    case "info":
      return { pill: "border-border-strong bg-elevated text-muted", dot: "bg-indigo-400" };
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

function inviteState(inv: InviteCodeItem): { label: string; className: string; active: boolean } {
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

  // Arcade Admins & invites
  const [adminUsers, setAdminUsers] = useState<ArcadeAdminUser[]>([]);
  const [busyAdmins, setBusyAdmins] = useState<Record<string, boolean>>({});
  const [coAdminInvites, setCoAdminInvites] = useState<InviteCodeItem[]>([]);
  const [inviteLabel, setInviteLabel] = useState("");
  const [creatingInvite, setCreatingInvite] = useState(false);
  const [freshInviteCode, setFreshInviteCode] = useState("");
  const [copiedCode, setCopiedCode] = useState("");
  const [revokingCodes, setRevokingCodes] = useState<Record<string, boolean>>({});

  const adminSubSet = useMemo(() => new Set(adminUsers.map((a) => a.user_sub)), [adminUsers]);

  const [cabs, setCabs] = useState<AdminCabSummary[]>([]);
  const [drafts, setDrafts] = useState<Record<string, CabDraft>>({});
  const [arcadeAdmin, setArcadeAdmin] = useState(initialIsArcadeAdmin);
  const [superAdmin, setSuperAdmin] = useState(false);
  const [isArcadeOwner, setIsArcadeOwner] = useState(false);
  const [deletingArcade, setDeletingArcade] = useState(false);
  const [lastUpdated, setLastUpdated] = useState<string>("Auto-refreshing every 5s");
  const [refreshing, setRefreshing] = useState(false);

  // Server & daemon metadata
  const [serverVersion, setServerVersion] = useState("");
  const [desiredDaemonVersion, setDesiredDaemonVersion] = useState("");
  const [publicURL, setPublicURL] = useState("");

  // Copy/reveal state
  const [revealedToken, setRevealedToken] = useState("");
  const [tokenCopied, setTokenCopied] = useState(false);
  const [playerLinkCopied, setPlayerLinkCopied] = useState(false);
  const [installCmdCopied, setInstallCmdCopied] = useState(false);
  const [serverURLCopied, setServerURLCopied] = useState(false);

  // Create cab state
  const [newCabID, setNewCabID] = useState("");
  const [newCabName, setNewCabName] = useState("");
  const [creatingCab, setCreatingCab] = useState(false);

  // Game detection & AMPass tag mappings
  const [supportedGames, setSupportedGames] = useState<GameProfile[]>([]);
  const [gameTagMembers, setGameTagMembers] = useState<AdminGameTagMember[]>([]);
  const [recentUnmappedTags, setRecentUnmappedTags] = useState<AdminUnmappedTag[]>([]);
  const [activeGameTab, setActiveGameTab] = useState("piu_phoenix_2");
  const [tagDrafts, setTagDrafts] = useState<Record<string, string>>({});
  const [unmappedSelects, setUnmappedSelects] = useState<Record<string, string>>({});
  const [busyGameTags, setBusyGameTags] = useState<Record<string, boolean>>({});
  const [detectTestStates, setDetectTestStates] = useState<Record<string, DetectTestState>>({});

  // Per-cab transient UI state
  const [testStates, setTestStates] = useState<Record<string, TestState>>({});
  const [savingCabs, setSavingCabs] = useState<Record<string, "saving" | "saved" | "failed">>({});
  const [deletingCabs, setDeletingCabs] = useState<Record<string, boolean>>({});
  const [busyMembers, setBusyMembers] = useState<Record<string, boolean>>({});

  const { confirm, dialog: confirmDialog } = useConfirmDialog();
  const mountedRef = useRef(true);
  const tokenCardRef = useRef<HTMLDivElement | null>(null);

  const timezoneOptions = useMemo(
    () =>
      ensureTimezoneOption(getSortedTimezones(), settingsDraft?.timezone || arcade?.timezone || "UTC"),
    [arcade?.timezone, settingsDraft?.timezone],
  );

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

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
        setSuperAdmin(Boolean(data.is_super_admin));
        setIsArcadeOwner(Boolean(data.is_arcade_owner));
        setAdminUsers(data.admin_users || []);
        setCoAdminInvites(data.coadmin_invites || []);
        setSupportedGames(data.supported_games || []);
        setGameTagMembers(data.game_tag_members || []);
        setRecentUnmappedTags(data.recent_unmapped_tags || []);
        setServerVersion(data.server_version || "");
        setDesiredDaemonVersion(data.desired_daemon_version || "");
        setPublicURL(trimTrailingSlash(data.public_url || ""));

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
  const shareablePlayerURL = `${effectivePublicURL}/a/${encodeURIComponent(slug)}`;
  const installCommand = `irm https://raw.githubusercontent.com/${githubRepo || "kevinmost/stream-cab"}/main/scripts/install-daemon.ps1 | iex`;

  const flashCopy = async (text: string, setFlag: (v: boolean) => void) => {
    if (!text) return;
    if (await copyToClipboard(text)) {
      setFlag(true);
      window.setTimeout(() => {
        if (mountedRef.current) setFlag(false);
      }, 1500);
    }
  };

  const handleCopyInvite = async (code: string) => {
    if (!code) return;
    if (await copyToClipboard(code)) {
      setCopiedCode(code);
      window.setTimeout(() => {
        if (mountedRef.current) {
          setCopiedCode((curr) => (curr === code ? "" : curr));
        }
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
      const res = await api.updateSettings({
        name: cleanName,
        timezone: settingsDraft.timezone,
        title_prefix: settingsDraft.titlePrefix.trim() || "Cab Replay",
      });
      if (!mountedRef.current) return;
      setArcade(res.arcade);
      setSettingsDraft(draftFromArcade(res.arcade));
      onArcadeUpdated?.(res.arcade.name);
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

  const handleCreateCoAdminInvite = async () => {
    onAlert("");
    setCreatingInvite(true);
    try {
      const { invite } = await api.createCoAdminInvite(inviteLabel.trim());
      if (!mountedRef.current) return;
      setInviteLabel("");
      setFreshInviteCode(invite.code);
      setCoAdminInvites((prev) => [invite, ...prev]);
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to generate Co-Admin invite.");
      }
    } finally {
      if (mountedRef.current) setCreatingInvite(false);
    }
  };

  const handleRevokeCoAdminInvite = async (code: string) => {
    onAlert("");
    setRevokingCodes((prev) => ({ ...prev, [code]: true }));
    try {
      await api.deleteCoAdminInvite(code);
      if (!mountedRef.current) return;
      setCoAdminInvites((prev) => prev.filter((inv) => inv.code !== code));
      if (freshInviteCode === code) setFreshInviteCode("");
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to revoke invite code.");
      }
    } finally {
      if (mountedRef.current) {
        setRevokingCodes((prev) => {
          const next = { ...prev };
          delete next[code];
          return next;
        });
      }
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
      const data = await api.createCab({
        id,
        name: name || id,
      });
      if (!mountedRef.current) return;
      setNewCabID("");
      setNewCabName("");
      if (data.cab_token) revealToken(data.cab_token);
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

  const updateCabDraft = (cabID: string, cab: AdminCabSummary, patch: Partial<CabDraft>) => {
    setDrafts((prev) => {
      const base = prev[cabID] || draftFromCab(cab);
      return {
        ...prev,
        [cabID]: {
          ...base,
          ...patch,
          dirty: true,
        },
      };
    });
  };

  const handleSaveCab = async (cab: AdminCabSummary) => {
    const draft = drafts[cab.id] || draftFromCab(cab);
    onAlert("");
    setSavingCabs((prev) => ({ ...prev, [cab.id]: "saving" }));
    try {
      const res = await api.updateCab(cab.id, {
        name: draft.name.trim() || cab.id,
        game_type: draft.gameType,
        obs_capture_source: draft.obsCaptureSource.trim(),
        auto_save_disabled: draft.autoSaveDisabled,
        // Sent only when changed, so an out-of-date page cannot undo someone else's change.
        // The server rejects this field from anyone but a super-admin.
        ...(superAdmin && draft.tunnelEnabled !== undefined
          ? { tunnel_enabled: draft.tunnelEnabled }
          : {}),
      });
      if (!mountedRef.current) return;
      const merged: AdminCabSummary = {
        ...cab,
        name: res.cab.name || cab.name,
        game_type: res.cab.game_type ?? draft.gameType,
        obs_capture_source: res.cab.obs_capture_source ?? draft.obsCaptureSource.trim(),
        auto_save_disabled: Boolean(res.cab.auto_save_disabled),
        tunnel_enabled: Boolean(res.cab.tunnel_enabled),
      };
      setCabs((prev) => prev.map((c) => (c.id === cab.id ? merged : c)));
      setDrafts((prev) => {
        const current = prev[cab.id];
        // Keep edits made while the save was in flight. The tunnel checkbox is disabled during a
        // save, so its value has just been saved.
        if (current?.dirty && current !== draft) {
          return { ...prev, [cab.id]: { ...current, tunnelEnabled: undefined } };
        }
        return { ...prev, [cab.id]: draftFromCab(merged) };
      });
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

  const handleTestDetection = async (cab: AdminCabSummary) => {
    onAlert("");
    setDetectTestStates((prev) => ({
      ...prev,
      [cab.id]: { testing: true, kind: "pending", message: "Queueing OBS source snapshot…", result: null },
    }));
    try {
      const { command } = await api.testCabDetection(cab.id);
      const deadline = Date.now() + 45_000;
      let latest = command;
      while (Date.now() < deadline && mountedRef.current) {
        if (latest.status === "done" || latest.status === "failed") {
          break;
        }
        setDetectTestStates((prev) => ({
          ...prev,
          [cab.id]: {
            testing: true,
            kind: "pending",
            message: latest.status_detail || "Waiting for cab daemon…",
          },
        }));
        await sleep(TEST_POLL_INTERVAL_MS);
        if (!mountedRef.current) return;
        const polled = await api.getCommand(latest.id);
        latest = polled.command;
      }
      if (!mountedRef.current) return;
      if (latest.status === "done") {
        let parsed: TestDetectionResult | null = null;
        if (latest.result_json) {
          try {
            parsed = JSON.parse(latest.result_json) as TestDetectionResult;
          } catch {
            parsed = null;
          }
        }
        setDetectTestStates((prev) => ({
          ...prev,
          [cab.id]: {
            testing: false,
            kind: "ok",
            message: latest.status_detail || "Detection test finished.",
            result: parsed,
          },
        }));
      } else if (latest.status === "failed") {
        setDetectTestStates((prev) => ({
          ...prev,
          [cab.id]: {
            testing: false,
            kind: "err",
            message: latest.error_message || latest.status_detail || "Detection test failed.",
          },
        }));
      } else {
        setDetectTestStates((prev) => ({
          ...prev,
          [cab.id]: {
            testing: false,
            kind: "err",
            message: "Timed out waiting for cab daemon.",
          },
        }));
      }
    } catch (err) {
      if (!mountedRef.current) return;
      setDetectTestStates((prev) => ({
        ...prev,
        [cab.id]: {
          testing: false,
          kind: "err",
          message: err instanceof Error ? err.message : "Detection test failed.",
        },
      }));
    }
  };

  const handleSaveGameTag = async (userSub: string, gameType: string, tag: string) => {
    const busyKey = `${gameType}:${userSub}`;
    onAlert("");
    setBusyGameTags((prev) => ({ ...prev, [busyKey]: true }));
    try {
      await api.setMemberGameTag(userSub, gameType, tag);
      if (!mountedRef.current) return;
      setTagDrafts((prev) => {
        const next = { ...prev };
        delete next[busyKey];
        return next;
      });
      await loadOverview(true);
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to save game tag mapping.");
      }
    } finally {
      if (mountedRef.current) {
        setBusyGameTags((prev) => {
          const next = { ...prev };
          delete next[busyKey];
          return next;
        });
      }
    }
  };

  const handleUpdateMember = async (
    cabID: string,
    member: CabMemberView,
    status: "approved" | "blocked",
  ) => {
    const key = `${cabID}:${member.user_sub}`;
    onAlert("");
    setBusyMembers((prev) => ({ ...prev, [key]: true }));
    try {
      const { membership: updated } = await api.updateMember(cabID, member.user_sub, { status });
      if (!mountedRef.current) return;
      setCabs((prev) =>
        prev.map((c) =>
          c.id === cabID
            ? {
                ...c,
                members: (c.members || []).map((m) =>
                  m.user_sub === member.user_sub ? updated : m,
                ),
              }
            : c,
        ),
      );
      onCabsChanged?.();
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to update member.");
      }
    } finally {
      if (mountedRef.current) {
        setBusyMembers((prev) => {
          const next = { ...prev };
          delete next[key];
          return next;
        });
      }
    }
  };

  const handlePromoteToArcadeAdmin = async (
    userSub: string,
    approveCabID?: string,
    pendingMember?: CabMemberView,
  ) => {
    const busyKey = approveCabID ? `${approveCabID}:${userSub}` : userSub;
    onAlert("");
    setBusyAdmins((prev) => ({ ...prev, [userSub]: true }));
    if (approveCabID) {
      setBusyMembers((prev) => ({ ...prev, [busyKey]: true }));
    }
    try {
      if (approveCabID && pendingMember) {
        await api.updateMember(approveCabID, userSub, { status: "approved" });
      }
      const { admin_users: nextAdmins } = await api.addArcadeAdmin(userSub);
      if (!mountedRef.current) return;
      setAdminUsers(nextAdmins || []);
      await loadOverview(true);
      onCabsChanged?.();
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to promote user to Arcade Admin.");
      }
    } finally {
      if (mountedRef.current) {
        setBusyAdmins((prev) => {
          const next = { ...prev };
          delete next[userSub];
          return next;
        });
        if (approveCabID) {
          setBusyMembers((prev) => {
            const next = { ...prev };
            delete next[busyKey];
            return next;
          });
        }
      }
    }
  };

  const handleRemoveArcadeAdmin = async (admin: ArcadeAdminUser) => {
    const confirmed = await confirm({
      title: "Remove Arcade Admin?",
      message: `Remove ${admin.display_name} as an Arcade Admin? They will lose admin access to all cabs in this arcade.`,
      confirmLabel: "Remove Admin",
    });
    if (!confirmed) {
      return;
    }
    onAlert("");
    setBusyAdmins((prev) => ({ ...prev, [admin.user_sub]: true }));
    try {
      const { admin_users: nextAdmins } = await api.removeArcadeAdmin(admin.user_sub);
      if (!mountedRef.current) return;
      setAdminUsers(nextAdmins || []);
      await loadOverview(true);
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to remove Arcade Admin.");
      }
    } finally {
      if (mountedRef.current) {
        setBusyAdmins((prev) => {
          const next = { ...prev };
          delete next[admin.user_sub];
          return next;
        });
      }
    }
  };

  const handleDeleteMember = async (cabID: string, member: CabMemberView, actionLabel: string) => {
    const key = `${cabID}:${member.user_sub}`;
    onAlert("");
    setBusyMembers((prev) => ({ ...prev, [key]: true }));
    try {
      await api.deleteMember(cabID, member.user_sub);
      if (!mountedRef.current) return;
      setCabs((prev) =>
        prev.map((c) =>
          c.id === cabID
            ? {
                ...c,
                members: (c.members || []).filter((m) => m.user_sub !== member.user_sub),
              }
            : c,
        ),
      );
      onCabsChanged?.();
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : `Failed to ${actionLabel} member.`);
      }
    } finally {
      if (mountedRef.current) {
        setBusyMembers((prev) => {
          const next = { ...prev };
          delete next[key];
          return next;
        });
      }
    }
  };

  const handleRotateToken = async (cab: AdminCabSummary) => {
    const confirmed = await confirm({
      title: "Rotate daemon token?",
      message: `Rotate daemon token for ${cab.id}? The existing cab PC will disconnect until updated.`,
      confirmLabel: "Rotate Token",
      tone: "warn",
    });
    if (!confirmed) {
      return;
    }
    onAlert("");
    try {
      const data = await api.rotateCabToken(cab.id);
      if (!mountedRef.current) return;
      if (data.cab_token) {
        revealToken(data.cab_token);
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
    const confirmed = await confirm({
      title: `Delete cab "${displayName}"?`,
      message: `Permanently delete cab "${displayName}" (${cab.id})? Its timeline, memberships, and daemon token will stop working.`,
      confirmLabel: "Delete Cab",
    });
    if (!confirmed) {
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

  const handleDeleteArcade = async () => {
    const displayName = arcade?.name || slug;
    const confirmed = await confirm({
      title: `Delete arcade "${displayName}"?`,
      message: `Permanently delete arcade "${displayName}" (${slug}) and all of its cabs? Players will no longer be able to open /a/${slug}.`,
      confirmLabel: "Delete Arcade",
    });
    if (!confirmed) {
      return;
    }
    onAlert("");
    setDeletingArcade(true);
    try {
      await platformAPI.deleteArcade(slug);
      window.location.href = "/admin";
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to delete arcade.");
        setDeletingArcade(false);
      }
    }
  };

  const handleTestSplit = async (cab: AdminCabSummary) => {
    if (testStates[cab.id]?.testing) return;
    setTestStates((prev) => ({
      ...prev,
      [cab.id]: { testing: true, kind: "pending", message: "Requesting DVR split…" },
    }));

    try {
      const { command } = await api.splitDVR(cab.id);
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
                  ? "Splitting OBS MKV recording & generating sprite sheet…"
                  : "Queued — waiting for cab daemon…"),
            },
          }));
          continue;
        }
        if (cmd.status === "done") {
          setTestStates((prev) => ({
            ...prev,
            [cab.id]: {
              testing: false,
              kind: "ok",
              message: `✓ ${cmd.status_detail || "OBS split the recording and synced the new DVR chunk!"}`,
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
              message: `✗ Failed: ${cmd.error_message || "Cab failed to split recording"}`,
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
              href={`/a/${encodeURIComponent(slug)}`}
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
          Share this unlisted link with players so they can request access, scrub the DVR timeline,
          and extract private 24h clips.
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

      {/* Arcade Settings (arcade admin only) */}
      {arcadeAdmin && arcade && settingsDraft ? (
        <section className="space-y-4 rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20 sm:p-5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 className="text-sm font-semibold text-ink">Arcade Settings</h3>
              <p className="mt-0.5 text-xs text-muted">
                Configure display name, IANA timezone, and default clip/YouTube title prefix.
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
              <span className="text-xs font-medium text-muted">Default Title Prefix</span>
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
            <span className="text-xs font-medium text-muted">IANA Timezone</span>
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
        </section>
      ) : null}

      {/* Arcade Admins (arcade admin only) */}
      {arcadeAdmin && arcade ? (
        <section className="space-y-4 rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20 sm:p-5">
          <div className="flex flex-wrap items-baseline justify-between gap-2">
            <div>
              <h3 className="text-sm font-semibold text-ink">Arcade Admins</h3>
              <p className="mt-0.5 text-xs text-muted">
                Arcade Admins automatically have full access to every cab in this arcade — no
                per-cab approval needed. Promote approved members below, or pre-authorize someone
                with a one-time <code className="font-mono text-ink">CO-XXXX-XXXX</code> code.
              </p>
            </div>
            <span className="rounded-full border border-border-strong bg-elevated px-2.5 py-0.5 text-[11px] font-medium text-muted">
              {adminUsers.length || 1 + arcade.coadmin_count}{" "}
              {(adminUsers.length || 1 + arcade.coadmin_count) === 1 ? "admin" : "admins"}
            </span>
          </div>

          {adminUsers.length > 0 ? (
            <ul className="divide-y divide-border rounded-xl border border-border bg-bg/50">
              {adminUsers.map((admin) => {
                const busy = Boolean(busyAdmins[admin.user_sub]);
                return (
                  <li
                    key={admin.user_sub}
                    className="flex flex-wrap items-center justify-between gap-2.5 px-3 py-2.5"
                  >
                    <div className="flex min-w-0 flex-wrap items-center gap-2">
                      <span className="truncate text-sm font-medium text-ink">
                        {admin.display_name}
                      </span>
                      <span
                        className={`rounded-full border px-2 py-0.5 text-[10px] font-medium ${
                          admin.is_owner
                            ? "border-accent/40 bg-accent/15 text-indigo-200"
                            : "border-border-strong bg-elevated text-muted"
                        }`}
                      >
                        {admin.is_owner ? "Owner" : "Arcade Admin"}
                      </span>
                    </div>
                    {!admin.is_owner ? (
                      <button
                        type="button"
                        disabled={busy}
                        onClick={() => void handleRemoveArcadeAdmin(admin)}
                        className="rounded-lg border border-danger/40 bg-danger/15 px-2.5 py-1 text-[11px] font-semibold text-red-200 transition hover:bg-danger/25 disabled:cursor-not-allowed disabled:opacity-50"
                      >
                        {busy ? "Removing…" : "Remove Admin"}
                      </button>
                    ) : null}
                  </li>
                );
              })}
            </ul>
          ) : null}

          <div className="space-y-3 border-t border-border/60 pt-3">
            <div className="text-xs font-medium text-muted">
              Invite a new admin (redeemed at <span className="font-mono text-ink">/admin</span>)
            </div>
            <div className="flex flex-col gap-2 sm:flex-row">
              <input
                type="text"
                maxLength={60}
                value={inviteLabel}
                onChange={(e) => setInviteLabel(e.target.value)}
                placeholder="Optional label (e.g. Friday TO)"
                className="min-w-0 flex-1 rounded-xl border border-border bg-bg px-3 py-2 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
              />
              <button
                type="button"
                disabled={creatingInvite}
                onClick={() => void handleCreateCoAdminInvite()}
                className="shrink-0 rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-50"
              >
                {creatingInvite ? "Generating…" : "Generate Co-Admin Invite"}
              </button>
            </div>
          </div>

          {freshInviteCode ? (
            <div className="flex flex-wrap items-center gap-2 rounded-xl border border-ok/35 bg-ok/10 px-3.5 py-2.5">
              <span className="text-xs text-emerald-200">New code:</span>
              <code className="flex-1 font-mono text-sm font-semibold tracking-wider text-white">
                {freshInviteCode}
              </code>
              <button
                type="button"
                onClick={() => void handleCopyInvite(freshInviteCode)}
                className="rounded-lg border border-ok/40 bg-elevated px-3 py-1 text-xs font-medium text-ink transition hover:bg-border"
              >
                {copiedCode === freshInviteCode ? "Copied ✓" : "Copy Code"}
              </button>
            </div>
          ) : null}

          {coAdminInvites.length > 0 ? (
            <ul className="divide-y divide-border rounded-xl border border-border bg-bg/50">
              {coAdminInvites.map((inv) => {
                const st = inviteState(inv);
                const revoking = Boolean(revokingCodes[inv.code]);
                return (
                  <li
                    key={inv.code}
                    className="flex flex-wrap items-center justify-between gap-2.5 px-3 py-2.5"
                  >
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-2">
                        <code className="font-mono text-xs font-semibold text-ink">{inv.code}</code>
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
                          onClick={() => void handleCopyInvite(inv.code)}
                          className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink transition hover:bg-border"
                        >
                          {copiedCode === inv.code ? "Copied ✓" : "Copy"}
                        </button>
                        <button
                          type="button"
                          disabled={revoking}
                          onClick={() => void handleRevokeCoAdminInvite(inv.code)}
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
          ) : (
            <p className="text-xs text-subtle">No Co-Admin invite codes generated yet.</p>
          )}
        </section>
      ) : null}

      {/* One-time cab token reveal */}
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

      {/* OBS MKV DVR Setup Checklist + Windows Cab Daemon Setup */}
      <div className="space-y-4 rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20 sm:p-5">
        <div>
          <h3 className="text-sm font-semibold text-ink">
            Windows Cab Daemon &amp; Automatic OBS Setup
          </h3>
          <p className="mt-0.5 text-xs text-muted">
            Run the PowerShell installer on each cabinet PC. Its setup wizard automatically detects
            or enables OBS WebSocket and configures your active OBS profile for continuous{" "}
            <code className="rounded bg-elevated px-1 py-0.5 font-mono text-[11px] text-ink">
              .mkv
            </code>{" "}
            recording with Automatic File Splitting.
          </p>
        </div>

        <div className="space-y-2.5">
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
          <p className="text-xs text-muted">
            Already installed or switched OBS profiles? Re-run anytime:{" "}
            <code className="rounded bg-bg px-1.5 py-0.5 font-mono text-[11px] text-ink">
              stream-cab-daemon.exe configure-obs
            </code>
          </p>
        </div>

        <details className="rounded-xl border border-border bg-bg/60 px-3.5 py-2.5 text-xs text-muted">
          <summary className="cursor-pointer font-medium text-ink select-none">
            Manual OBS settings reference
          </summary>
          <ol className="mt-2 list-decimal space-y-1.5 pr-2 pl-5 leading-relaxed">
            <li>
              In OBS: <strong className="font-semibold text-ink">Settings → Output</strong> → Output
              Mode: <strong className="font-semibold text-ink">Advanced</strong> → Recording tab.
            </li>
            <li>
              Set <strong className="font-semibold text-ink">Recording Format</strong> to{" "}
              <code className="rounded bg-elevated px-1.5 py-0.5 font-mono text-[11px] text-ink">
                Matroska Video (.mkv)
              </code>{" "}
              <span className="text-subtle">
                (avoid Hybrid MP4 — OBS has a known time-splitting bug)
              </span>
              .
            </li>
            <li>
              If already streaming, choose{" "}
              <code className="rounded bg-elevated px-1.5 py-0.5 font-mono text-[11px] text-ink">
                (Use stream encoder)
              </code>{" "}
              for zero extra GPU/CPU encoding overhead.
            </li>
            <li>
              Enable <strong className="font-semibold text-ink">Automatic File Splitting</strong>{" "}
              (Split by Time: 5 min) and turn on{" "}
              <strong className="font-semibold text-ink">Tools → WebSocket Server Settings</strong>.
            </li>
          </ol>
        </details>
      </div>

      {/* Create Cab (arcade admin only) */}
      {arcadeAdmin ? (
        <div className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20 sm:p-5">
          <h3 className="text-sm font-semibold text-ink">Add New Cab</h3>
          <div className="mt-3 grid grid-cols-1 gap-2.5 sm:grid-cols-3">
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
              placeholder="Display name (e.g. Cab #1)"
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
            const canTestSplit = Boolean(
              cab.online &&
                cab.obs_connected &&
                cab.recording_active &&
                cab.split_supported &&
                !testState?.testing,
            );

            let testDisabledReason = "";
            if (!cab.online) testDisabledReason = "Daemon is offline";
            else if (!cab.obs_connected) testDisabledReason = "OBS is disconnected";
            else if (!cab.recording_active) testDisabledReason = "DVR Recording is OFF";
            else if (!cab.split_supported) testDisabledReason = "OBS split is unavailable";

            const seen = formatSeenAgo(cab.last_seen_at);
            const daemonVer = cab.daemon_version || "";
            const daemonVersionMismatch = Boolean(
              cab.online && desiredDaemonVersion && daemonVer !== desiredDaemonVersion,
            );

            const members = cab.members || [];
            const pendingMembers = members.filter((m) => m.status === "pending");
            const approvedMembers = members
              .filter((m) => m.status === "approved")
              .sort((a, b) => {
                const aAdmin = adminSubSet.has(a.user_sub);
                const bAdmin = adminSubSet.has(b.user_sub);
                if (aAdmin !== bAdmin) return aAdmin ? -1 : 1;
                return a.display_name.localeCompare(b.display_name);
              });
            const blockedMembers = members.filter((m) => m.status === "blocked");

            const bufferSummary = `${formatSpanDuration(cab.dvr_span_sec)} · ${cab.dvr_chunk_count} ${cab.dvr_chunk_count === 1 ? "chunk" : "chunks"} · retention ${cab.dvr_retention_hours || 6}h`;

            return (
              <article
                key={cab.id}
                className="space-y-4 rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20 sm:p-5"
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
                <div className="flex flex-wrap gap-2">
                  {cab.online ? (
                    daemonVersionMismatch ? (
                      <HealthBadge
                        kind="warn"
                        label={`Daemon ${daemonVer || "unknown"} → ${desiredDaemonVersion} (${seen})`}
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

                  {cab.online && cab.obs_connected && cab.recording_active ? (
                    <HealthBadge kind="ok" label="DVR Recording Active" />
                  ) : (
                    <HealthBadge kind="warn" label="DVR Recording OFF" />
                  )}

                  {cab.online && cab.obs_connected && cab.recording_error ? (
                    <HealthBadge kind="warn" label="OBS Config Warning" />
                  ) : null}

                  <HealthBadge kind="info" label={bufferSummary} />

                </div>

                {/* Prominent recording error warning */}
                {cab.recording_error ? (
                  <div
                    role="alert"
                    className="rounded-xl border border-warn/45 bg-warn/12 px-3.5 py-2.5 text-xs leading-relaxed text-amber-200"
                  >
                    <strong className="font-semibold">Recording warning:</strong>{" "}
                    {cab.recording_error}
                  </div>
                ) : null}

                {/* Test DVR Split */}
                <div className="space-y-2">
                  <div className="flex flex-wrap items-center gap-2.5">
                    <button
                      type="button"
                      disabled={!canTestSplit}
                      title={
                        testDisabledReason
                          ? `Cannot test DVR split: ${testDisabledReason}`
                          : "Ask OBS to split the active recording and verify a new DVR chunk syncs"
                      }
                      onClick={() => void handleTestSplit(cab)}
                      className="rounded-xl border border-border-strong bg-elevated px-3 py-1.5 text-xs font-semibold text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-50"
                    >
                      {testState?.testing ? "Splitting…" : "Test DVR Split"}
                    </button>
                    {testDisabledReason && !testState?.testing ? (
                      <span className="text-xs text-subtle">{testDisabledReason}</span>
                    ) : null}
                  </div>

                  {testState?.kind && testState.message ? (
                    <div
                      role="status"
                      className={`flex items-center gap-2 rounded-xl border px-3 py-2 text-xs ${resultBannerClass(testState.kind)}`}
                    >
                      {testState.kind === "pending" ? (
                        <span
                          className="h-2 w-2 shrink-0 animate-pulse-dot rounded-full bg-indigo-400"
                          aria-hidden="true"
                        />
                      ) : null}
                      <span>{testState.message}</span>
                    </div>
                  ) : null}
                </div>

                {/* Editable cab name */}
                <div className="flex flex-col gap-3 rounded-xl border border-border bg-bg/50 p-3.5 sm:flex-row sm:items-end">
                  <label className="block min-w-0 flex-1 space-y-1">
                    <span className="text-xs font-medium text-muted">Display Name</span>
                    <input
                      type="text"
                      value={draft.name}
                      onChange={(e) => updateCabDraft(cab.id, cab, { name: e.target.value })}
                      className="w-full rounded-xl border border-border bg-surface px-3 py-2 text-sm text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                    />
                  </label>

                  <div className="flex flex-wrap gap-2">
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
                  </div>
                </div>

                {/* Per-Cab Game Detection (e.g. Pump It Up Phoenix 2 AMPass OCR) */}
                {(() => {
                  const detectState = detectTestStates[cab.id];
                  const sources = cab.obs_sources || [];
                  const sourceOptions =
                    draft.obsCaptureSource && !sources.includes(draft.obsCaptureSource)
                      ? [draft.obsCaptureSource, ...sources]
                      : sources;
                  const canTestDetect =
                    cab.online &&
                    cab.obs_connected &&
                    Boolean(cab.game_type) &&
                    Boolean(cab.obs_capture_source) &&
                    !detectState?.testing;
                  const needsSaveForTest =
                    draft.gameType !== (cab.game_type || "") ||
                    draft.obsCaptureSource.trim() !== (cab.obs_capture_source || "");
                  return (
                    <div className="space-y-3 rounded-xl border border-border bg-bg/50 p-3.5">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div>
                          <h4 className="text-xs font-semibold uppercase tracking-wide text-muted">
                            Game Detection (Optional)
                          </h4>
                          <p className="mt-0.5 text-[11px] text-subtle">
                            Reads player tags directly from a raw OBS capture source (layout-independent) during Song Select &amp; Play Result.
                          </p>
                        </div>
                        <button
                          type="button"
                          disabled={!canTestDetect || needsSaveForTest}
                          title={
                            needsSaveForTest
                              ? "Save Changes first before testing"
                              : !cab.online || !cab.obs_connected
                                ? "Cab daemon and OBS must be online"
                                : !cab.game_type || !cab.obs_capture_source
                                  ? "Select a game profile and OBS capture source first"
                                  : "Capture one frame from the OBS source and run OCR"
                          }
                          onClick={() => void handleTestDetection(cab)}
                          className="rounded-xl border border-border-strong bg-elevated px-3 py-1.5 text-xs font-semibold text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-45"
                        >
                          {detectState?.testing ? "Testing…" : "Test Detection"}
                        </button>
                      </div>

                      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                        <label className="block space-y-1">
                          <span className="text-[11px] font-medium text-muted">Game Profile</span>
                          <select
                            value={draft.gameType}
                            onChange={(e) =>
                              updateCabDraft(cab.id, cab, { gameType: e.target.value })
                            }
                            className="w-full rounded-xl border border-border-strong bg-elevated px-3 py-2 text-xs text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                          >
                            <option value="">Disabled</option>
                            {supportedGames.map((g) => (
                              <option key={g.id} value={g.id}>
                                {g.name}
                              </option>
                            ))}
                          </select>
                        </label>

                        <label className="block space-y-1">
                          <span className="text-[11px] font-medium text-muted">
                            OBS Capture Source
                          </span>
                          {sources.length > 0 ? (
                            <select
                              value={draft.obsCaptureSource}
                              onChange={(e) =>
                                updateCabDraft(cab.id, cab, { obsCaptureSource: e.target.value })
                              }
                              className="w-full rounded-xl border border-border-strong bg-elevated px-3 py-2 text-xs text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                            >
                              <option value="">Select source…</option>
                              {sourceOptions.map((src) => (
                                <option key={src} value={src}>
                                  {src}
                                </option>
                              ))}
                            </select>
                          ) : (
                            <input
                              type="text"
                              value={draft.obsCaptureSource}
                              onChange={(e) =>
                                updateCabDraft(cab.id, cab, { obsCaptureSource: e.target.value })
                              }
                              placeholder="e.g. Capture Card (connect OBS for list)"
                              className="w-full rounded-xl border border-border-strong bg-elevated px-3 py-2 text-xs text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25"
                            />
                          )}
                        </label>
                      </div>

                      {draft.gameType ? (
                        <label className="flex cursor-pointer items-start gap-2.5 rounded-xl border border-border/80 bg-surface/60 px-3 py-2.5">
                          <input
                            type="checkbox"
                            checked={!draft.autoSaveDisabled}
                            onChange={(e) =>
                              updateCabDraft(cab.id, cab, {
                                autoSaveDisabled: !e.target.checked,
                              })
                            }
                            className="mt-0.5 h-4 w-4 shrink-0 cursor-pointer rounded border-border-strong bg-elevated accent-accent"
                          />
                          <span className="min-w-0 text-xs">
                            <span className="block font-medium text-ink">
                              Allow player auto-save on this cab
                            </span>
                            <span className="mt-0.5 block text-[11px] text-subtle">
                              Approved players with a linked game tag can opt in to automatically save 1 clip per song (24h retention) after each recording chunk finishes.
                            </span>
                          </span>
                        </label>
                      ) : null}

                      {superAdmin ? (
                        <label className="flex cursor-pointer items-start gap-2.5 rounded-xl border border-border/80 bg-surface/60 px-3 py-2.5">
                          <input
                            type="checkbox"
                            checked={draft.tunnelEnabled ?? Boolean(cab.tunnel_enabled)}
                            disabled={saveState === "saving"}
                            onChange={(e) =>
                              updateCabDraft(cab.id, cab, {
                                // Changing it back counts as unchanged, so it is not sent.
                                tunnelEnabled:
                                  e.target.checked === Boolean(cab.tunnel_enabled)
                                    ? undefined
                                    : e.target.checked,
                              })
                            }
                            className="mt-0.5 h-4 w-4 shrink-0 cursor-pointer rounded border-border-strong bg-elevated accent-accent"
                          />
                          <span className="min-w-0 text-xs">
                            <span className="block font-medium text-ink">
                              Keep a live connection to this cab
                            </span>
                            <span className="mt-0.5 block text-[11px] text-subtle">
                              Super-admins only. Lets the server read recordings, clips and previews
                              from the cab on demand. An open connection can add hosting cost.
                            </span>
                          </span>
                        </label>
                      ) : null}

                      {detectState?.message ? (
                        <div
                          className={`rounded-xl border px-3 py-2 text-xs ${
                            detectState.kind === "ok"
                              ? "border-ok/35 bg-ok/10 text-emerald-200"
                              : detectState.kind === "err"
                                ? "border-danger/35 bg-danger/10 text-red-200"
                                : "border-accent/35 bg-accent/10 text-indigo-200"
                          }`}
                        >
                          {detectState.message}
                          {detectState.result?.ignored_rivals &&
                          detectState.result.ignored_rivals.length > 0 ? (
                            <div className="mt-1 text-[11px] text-muted">
                              Ignored rivals: {detectState.result.ignored_rivals.join(", ")}
                            </div>
                          ) : null}
                          {detectState.result?.song &&
                          (detectState.result.song.title ||
                            (detectState.result.song.players &&
                              detectState.result.song.players.length > 0)) ? (
                            <div className="mt-1 text-[11px] text-sky-200/90">
                              Song: {detectState.result.song.title || "(untitled)"}
                              {detectState.result.song.players &&
                              detectState.result.song.players.length > 0
                                ? ` · ${detectState.result.song.players
                                    .map((p) => {
                                      const parts: string[] = [];
                                      if (p.chart) parts.push(p.chart);
                                      if (p.score && p.score > 0) {
                                        parts.push(formatScoreShort(p.score));
                                      }
                                      return parts.join(" ");
                                    })
                                    .filter(Boolean)
                                    .join(" / ")}`
                                : ""}
                            </div>
                          ) : null}
                        </div>
                      ) : null}

                      {detectState?.result?.frame_data_url ? (
                        <div className="space-y-1.5">
                          <div className="relative overflow-hidden rounded-lg border border-border bg-black">
                            <img
                              src={detectState.result.frame_data_url}
                              alt="Captured frame used for this detection test"
                              className="block w-full"
                            />
                            {detectState.result.regions?.map((reg, i) => (
                              <div
                                key={reg.key}
                                title={`${reg.label}: ${reg.ocr_text || "(empty)"}`}
                                className="absolute border border-fuchsia-400"
                                style={{
                                  left: `${(reg.x ?? 0) * 100}%`,
                                  top: `${(reg.y ?? 0) * 100}%`,
                                  width: `${(reg.w ?? 0) * 100}%`,
                                  height: `${(reg.h ?? 0) * 100}%`,
                                }}
                              >
                                <span className="absolute left-0 top-0 bg-fuchsia-600 px-1 text-[9px] leading-3 text-white">
                                  {i + 1}
                                </span>
                              </div>
                            ))}
                          </div>
                          <a
                            href={detectState.result.frame_data_url}
                            download="detection-frame.jpg"
                            className="inline-block text-[11px] font-semibold text-accent hover:underline"
                          >
                            Save frame
                          </a>
                        </div>
                      ) : null}

                      {detectState?.result?.regions && detectState.result.regions.length > 0 ? (
                        <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                          {detectState.result.regions.map((reg, i) => (
                            <div
                              key={reg.key}
                              className="space-y-1 rounded-lg border border-border bg-surface p-2"
                            >
                              <div className="flex items-center justify-between gap-2 text-[10px]">
                                <span className="font-semibold uppercase tracking-wide text-muted">
                                  {i + 1}. {reg.label}
                                </span>
                                <code className="truncate font-mono text-ink">
                                  {reg.ocr_text || "(empty)"}
                                </code>
                              </div>
                              {reg.image_data_url ? (
                                <img
                                  src={reg.image_data_url}
                                  alt={reg.label}
                                  className="w-full rounded border border-white/10 bg-black object-contain"
                                />
                              ) : null}
                            </div>
                          ))}
                        </div>
                      ) : null}
                    </div>
                  );
                })()}

                {/* Pending Join Requests (ZERO PII: display_name + relative time only) */}
                {pendingMembers.length > 0 ? (
                  <div className="space-y-2 rounded-xl border border-warn/35 bg-warn/8 p-3.5">
                    <div className="flex items-center justify-between gap-2">
                      <h4 className="text-xs font-semibold uppercase tracking-wide text-amber-200">
                        Pending Join Requests ({pendingMembers.length})
                      </h4>
                    </div>
                    <ul className="divide-y divide-warn/20">
                      {pendingMembers.map((member) => {
                        const busy = Boolean(busyMembers[`${cab.id}:${member.user_sub}`]);
                        return (
                          <li
                            key={member.user_sub}
                            className="flex flex-col gap-2.5 py-2.5 first:pt-1 last:pb-0 sm:flex-row sm:items-center sm:justify-between"
                          >
                            <div className="min-w-0">
                              <div className="truncate text-sm font-semibold text-ink">
                                {member.display_name}
                              </div>
                              <div className="text-[11px] text-amber-100/75">
                                Requested {formatRelativeTime(member.created_at)}
                              </div>
                            </div>
                            <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                              <button
                                type="button"
                                disabled={busy}
                                onClick={() =>
                                  void handleUpdateMember(cab.id, member, "approved")
                                }
                                className="rounded-lg bg-ok/20 px-2.5 py-1 text-[11px] font-semibold text-emerald-200 ring-1 ring-ok/40 transition hover:bg-ok/30 disabled:opacity-50"
                              >
                                Approve
                              </button>
                              <button
                                type="button"
                                disabled={busy}
                                onClick={() =>
                                  void handlePromoteToArcadeAdmin(
                                    member.user_sub,
                                    cab.id,
                                    member,
                                  )
                                }
                                className="rounded-lg bg-accent/20 px-2.5 py-1 text-[11px] font-semibold text-indigo-200 ring-1 ring-accent/40 transition hover:bg-accent/30 disabled:opacity-50"
                              >
                                Approve as Arcade Admin
                              </button>
                              <button
                                type="button"
                                disabled={busy}
                                onClick={() => void handleDeleteMember(cab.id, member, "deny")}
                                className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-muted transition hover:text-ink disabled:opacity-50"
                              >
                                Deny
                              </button>
                              <button
                                type="button"
                                disabled={busy}
                                onClick={() =>
                                  void handleUpdateMember(cab.id, member, "blocked")
                                }
                                className="rounded-lg border border-danger/40 bg-danger/15 px-2.5 py-1 text-[11px] font-semibold text-red-200 transition hover:bg-danger/25 disabled:opacity-50"
                              >
                                Block
                              </button>
                            </div>
                          </li>
                        );
                      })}
                    </ul>
                  </div>
                ) : null}

                {/* Approved Cab Members 2-column table */}
                <div className="space-y-2">
                  <div className="text-xs font-medium text-muted">
                    Approved Cab Members ({approvedMembers.length})
                  </div>
                  <div className="overflow-hidden rounded-xl border border-border bg-bg/60">
                    {approvedMembers.length === 0 ? (
                      <div className="px-3 py-3 text-xs text-subtle">
                        No approved cabinet members yet. Arcade Admins always have full access to
                        every cab automatically.
                      </div>
                    ) : (
                      <table className="w-full text-left text-xs">
                        <thead className="border-b border-border text-[11px] font-medium uppercase tracking-wide text-subtle">
                          <tr>
                            <th className="px-3 py-2">Display Name</th>
                            <th className="px-3 py-2 text-right">Actions</th>
                          </tr>
                        </thead>
                        <tbody className="divide-y divide-border/70">
                          {approvedMembers.map((member) => {
                            const busy =
                              Boolean(busyMembers[`${cab.id}:${member.user_sub}`]) ||
                              Boolean(busyAdmins[member.user_sub]);
                            const isArcAdmin = adminSubSet.has(member.user_sub);
                            return (
                              <tr key={member.user_sub}>
                                <td className="px-3 py-2.5 font-medium text-ink">
                                  <div className="flex flex-wrap items-center gap-2">
                                    <span>{member.display_name}</span>
                                    {isArcAdmin ? (
                                      <span className="rounded-full border border-accent/40 bg-accent/15 px-2 py-0.5 text-[10px] font-medium text-indigo-200">
                                        Arcade Admin
                                      </span>
                                    ) : null}
                                  </div>
                                </td>
                                <td className="px-3 py-2.5">
                                  <div className="flex flex-wrap items-center justify-end gap-2">
                                    {!isArcAdmin ? (
                                      <button
                                        type="button"
                                        disabled={busy}
                                        onClick={() =>
                                          void handlePromoteToArcadeAdmin(member.user_sub)
                                        }
                                        className="rounded-lg bg-accent/20 px-2.5 py-1 text-[11px] font-semibold text-indigo-200 ring-1 ring-accent/40 transition hover:bg-accent/30 disabled:opacity-50"
                                      >
                                        Make Arcade Admin
                                      </button>
                                    ) : null}
                                    <button
                                      type="button"
                                      disabled={busy}
                                      onClick={() =>
                                        void handleDeleteMember(cab.id, member, "remove")
                                      }
                                      className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-muted transition hover:text-ink disabled:opacity-50"
                                    >
                                      Remove
                                    </button>
                                    <button
                                      type="button"
                                      disabled={busy}
                                      onClick={() =>
                                        void handleUpdateMember(cab.id, member, "blocked")
                                      }
                                      className="rounded-lg border border-danger/40 bg-danger/15 px-2.5 py-1 text-[11px] font-semibold text-red-200 transition hover:bg-danger/25 disabled:opacity-50"
                                    >
                                      Block
                                    </button>
                                  </div>
                                </td>
                              </tr>
                            );
                          })}
                        </tbody>
                      </table>
                    )}
                  </div>
                </div>

                {/* Collapsible Blocked Users */}
                {blockedMembers.length > 0 ? (
                  <details className="group overflow-hidden rounded-xl border border-border bg-bg/40">
                    <summary className="flex cursor-pointer list-none items-center justify-between gap-2 px-3 py-2 text-xs font-medium text-muted transition hover:text-ink">
                      <span>Blocked Users ({blockedMembers.length})</span>
                      <span className="text-subtle transition group-open:rotate-180">▾</span>
                    </summary>
                    <ul className="divide-y divide-border/70 border-t border-border">
                      {blockedMembers.map((member) => {
                        const busy = Boolean(busyMembers[`${cab.id}:${member.user_sub}`]);
                        return (
                          <li
                            key={member.user_sub}
                            className="flex items-center justify-between gap-2 px-3 py-2"
                          >
                            <span className="truncate text-xs text-muted">
                              {member.display_name}
                            </span>
                            <button
                              type="button"
                              disabled={busy}
                              onClick={() =>
                                void handleUpdateMember(cab.id, member, "approved")
                              }
                              className="shrink-0 rounded-lg border border-border-strong bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink transition hover:bg-border disabled:opacity-50"
                            >
                              Unblock
                            </button>
                          </li>
                        );
                      })}
                    </ul>
                  </details>
                ) : null}

                {/* Footer cab token / delete actions */}
                <div className="flex flex-wrap gap-2 border-t border-border/60 pt-3">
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

      {/* Arcade-wide Game Tag Mappings (admin-only to prevent spoofing) */}
      {arcadeAdmin && supportedGames.length > 0 ? (() => {
        const activeGame =
          supportedGames.find((g) => g.id === activeGameTab) || supportedGames[0];
        const gameID = activeGame.id;
        const unmappedForGame = recentUnmappedTags.filter((u) => u.game_type === gameID);
        return (
          <section className="space-y-4 rounded-2xl border border-border bg-surface p-5 shadow-lg shadow-black/20">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div>
                <h2 className="text-base font-semibold text-ink">
                  Game Tag Mappings (AMPass)
                </h2>
                <p className="mt-0.5 text-xs text-muted">
                  Admin-only mappings link detected in-game tags to arcade members so the timeline annotates their sets retroactively.
                </p>
              </div>
              {supportedGames.length > 1 ? (
                <select
                  value={gameID}
                  onChange={(e) => setActiveGameTab(e.target.value)}
                  className="rounded-xl border border-border-strong bg-elevated px-3 py-1.5 text-xs text-ink"
                >
                  {supportedGames.map((g) => (
                    <option key={g.id} value={g.id}>
                      {g.name}
                    </option>
                  ))}
                </select>
              ) : (
                <span className="rounded-full border border-border bg-bg px-2.5 py-0.5 text-[11px] font-medium text-muted">
                  {activeGame.name}
                </span>
              )}
            </div>

            {unmappedForGame.length > 0 ? (
              <div className="space-y-2 rounded-xl border border-warn/35 bg-warn/8 p-3.5">
                <h3 className="text-xs font-semibold uppercase tracking-wide text-amber-200">
                  Recently Seen Unmapped Tags ({unmappedForGame.length})
                </h3>
                <ul className="divide-y divide-warn/20">
                  {unmappedForGame.map((item) => {
                    const key = `${item.game_type}|${item.tag}`;
                    const selectedSub = unmappedSelects[key] || "";
                    const busy = Boolean(busyGameTags[`${item.game_type}:${selectedSub}`]);
                    return (
                      <li
                        key={key}
                        className="flex flex-col gap-2 py-2.5 first:pt-1 last:pb-0 sm:flex-row sm:items-center sm:justify-between"
                      >
                        <div className="min-w-0">
                          <code className="font-mono text-xs font-semibold text-ink">
                            {item.tag}
                          </code>
                          <div className="text-[11px] text-amber-100/75">
                            {item.cab_name} · seen {formatRelativeTime(item.last_seen_at)}
                          </div>
                        </div>
                        <div className="flex flex-wrap items-center gap-2">
                          <select
                            value={selectedSub}
                            onChange={(e) =>
                              setUnmappedSelects((prev) => ({ ...prev, [key]: e.target.value }))
                            }
                            className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1.5 text-xs text-ink"
                          >
                            <option value="">Choose member…</option>
                            {gameTagMembers.map((m) => (
                              <option key={m.user_sub} value={m.user_sub}>
                                {m.display_name}
                              </option>
                            ))}
                          </select>
                          <button
                            type="button"
                            disabled={!selectedSub || busy}
                            onClick={() =>
                              void handleSaveGameTag(selectedSub, item.game_type, item.tag)
                            }
                            className="rounded-lg bg-accent px-3 py-1.5 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-45"
                          >
                            Link
                          </button>
                        </div>
                      </li>
                    );
                  })}
                </ul>
              </div>
            ) : null}

            {gameTagMembers.length > 0 ? (
              <div className="overflow-x-auto">
                <table className="w-full text-left text-xs">
                  <thead>
                    <tr className="border-b border-border text-[10px] uppercase tracking-wide text-subtle">
                      <th className="py-2 pr-3 font-semibold">Member</th>
                      <th className="py-2 pr-3 font-semibold">Tag (e.g. OCTANE#5357)</th>
                      <th className="py-2 text-right font-semibold">Action</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-border/60">
                    {gameTagMembers.map((m) => {
                      const busyKey = `${gameID}:${m.user_sub}`;
                      const currentTag = m.game_tags?.[gameID] || "";
                      const draftVal = tagDrafts[busyKey] ?? currentTag;
                      const busy = Boolean(busyGameTags[busyKey]);
                      return (
                        <tr key={m.user_sub}>
                          <td className="py-2.5 pr-3 font-medium text-ink">
                            {m.display_name}
                          </td>
                          <td className="py-2.5 pr-3">
                            <input
                              type="text"
                              value={draftVal}
                              onChange={(e) =>
                                setTagDrafts((prev) => ({ ...prev, [busyKey]: e.target.value }))
                              }
                              placeholder="NAME#1234"
                              className="w-full max-w-[200px] rounded-lg border border-border-strong bg-elevated px-2.5 py-1.5 font-mono text-xs uppercase text-ink placeholder:text-subtle focus:border-accent focus:outline-none"
                            />
                          </td>
                          <td className="py-2.5 text-right whitespace-nowrap">
                            <div className="inline-flex items-center gap-1.5">
                              <button
                                type="button"
                                disabled={busy || draftVal.trim() === currentTag}
                                onClick={() =>
                                  void handleSaveGameTag(m.user_sub, gameID, draftVal.trim())
                                }
                                className="rounded-lg bg-accent px-2.5 py-1 text-[11px] font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-45"
                              >
                                Save
                              </button>
                              {currentTag ? (
                                <button
                                  type="button"
                                  disabled={busy}
                                  onClick={() => void handleSaveGameTag(m.user_sub, gameID, "")}
                                  className="rounded-lg border border-border bg-bg px-2.5 py-1 text-[11px] font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-45"
                                >
                                  Clear
                                </button>
                              ) : null}
                            </div>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            ) : (
              <p className="text-xs text-subtle">No arcade members yet.</p>
            )}
          </section>
        );
      })() : null}

      {isArcadeOwner ? (
        <section className="rounded-2xl border border-danger/35 bg-surface p-5 shadow-lg shadow-black/20">
          <div className="flex flex-wrap items-center justify-between gap-4">
            <div className="min-w-0 space-y-1">
              <h2 className="text-base font-semibold text-red-200">Delete Arcade</h2>
              <p className="text-xs leading-relaxed text-muted">
                Permanently delete <strong className="font-semibold text-ink">{arcade?.name || slug}</strong>{" "}
                (<code className="font-mono text-[11px] text-subtle">/a/{slug}</code>) and all of its cabs.
                Players will no longer be able to access this arcade, and daemon tokens will stop working.
              </p>
            </div>
            <button
              type="button"
              disabled={deletingArcade}
              onClick={() => void handleDeleteArcade()}
              className="shrink-0 rounded-xl border border-danger/45 bg-danger/15 px-4 py-2 text-xs font-semibold text-red-200 transition hover:bg-danger/25 disabled:cursor-not-allowed disabled:opacity-50"
            >
              {deletingArcade ? "Deleting…" : "Delete Arcade"}
            </button>
          </div>
        </section>
      ) : null}

      {confirmDialog}
    </div>
  );
}
