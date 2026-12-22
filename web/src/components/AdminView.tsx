import { useCallback, useEffect, useRef, useState } from "react";
import type { ArcadeAPI } from "../lib/api";
import { copyToClipboard, formatSeenAgo, playerArcadeURL } from "../lib/hub";
import type { AdminCabSummary, AdminUserSummary, HubArcadeMeta } from "../types";

export interface AdminViewProps {
  api: ArcadeAPI;
  meta: HubArcadeMeta;
  isGlobalAdmin: boolean;
  onAlert: (msg: string) => void;
  onCabsChanged?: () => void;
}

interface CabDraft {
  name: string;
  allowedText: string;
  triggerText: string;
  adminText: string;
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
const TEST_POLL_INTERVAL_MS = 1500;
const TEST_TIMEOUT_MS = 65_000;

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => window.setTimeout(resolve, ms));
}

function parseEmailLines(raw: string): string[] {
  return raw
    .split(/[\r\n,]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function draftFromCab(cab: AdminCabSummary): CabDraft {
  return {
    name: cab.name || "",
    allowedText: (cab.allowed_emails || []).join("\n"),
    triggerText: (cab.trigger_emails || []).join("\n"),
    adminText: (cab.admin_emails || []).join("\n"),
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

export function AdminView({
  api,
  meta,
  isGlobalAdmin,
  onAlert,
  onCabsChanged,
}: AdminViewProps) {
  const [cabs, setCabs] = useState<AdminCabSummary[]>([]);
  const [drafts, setDrafts] = useState<Record<string, CabDraft>>({});
  const [users, setUsers] = useState<AdminUserSummary[]>([]);
  const [globalAdmin, setGlobalAdmin] = useState(isGlobalAdmin);
  const [lastUpdated, setLastUpdated] = useState<string>("Auto-refreshing every 5s");
  const [refreshing, setRefreshing] = useState(false);

  // Version / self-update state
  const [serverVersion, setServerVersion] = useState("");
  const [desiredDaemonVersion, setDesiredDaemonVersion] = useState("");
  const [latestVersion, setLatestVersion] = useState("");
  const [updateAvailable, setUpdateAvailable] = useState(false);
  const [canSelfUpdate, setCanSelfUpdate] = useState(false);
  const [checkingUpdates, setCheckingUpdates] = useState(false);
  const [updatingServer, setUpdatingServer] = useState(false);
  const [updateStatus, setUpdateStatus] = useState<StatusMessage | null>(null);

  // Token reveal state
  const [revealedToken, setRevealedToken] = useState("");
  const [tokenCopied, setTokenCopied] = useState(false);
  const [playerLinkCopied, setPlayerLinkCopied] = useState(false);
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
  const versionCheckedRef = useRef(false);
  const tokenCardRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  useEffect(() => {
    setGlobalAdmin((prev) => prev || isGlobalAdmin);
  }, [isGlobalAdmin]);

  const checkServerVersion = useCallback(
    async (force: boolean) => {
      setCheckingUpdates(true);
      if (force) setUpdateStatus(null);
      try {
        const data = await api.getAdminVersion(force);
        if (!mountedRef.current) return;
        setServerVersion(data.server_version || "");
        setDesiredDaemonVersion(data.desired_daemon_version || "");
        setLatestVersion(data.latest_version || "");
        setUpdateAvailable(Boolean(data.update_available));
        setCanSelfUpdate(Boolean(data.can_self_update));

        if (data.check_error) {
          if (force) {
            setUpdateStatus({ kind: "err", text: `✗ Version check failed: ${data.check_error}` });
          }
        } else if (force) {
          if (data.update_available) {
            setUpdateStatus({
              kind: "pending",
              text: data.can_self_update
                ? `Update available: ${data.latest_version} — click Update Server to roll out.`
                : `Update available: ${data.latest_version} — ask a global admin to update.`,
            });
          } else {
            setUpdateStatus({
              kind: "ok",
              text: `✓ Server is up to date (${data.server_version || "unknown"}).`,
            });
          }
        }
      } catch (err) {
        if (force && mountedRef.current) {
          setUpdateStatus({
            kind: "err",
            text: `✗ Could not check updates: ${err instanceof Error ? err.message : "unknown error"}`,
          });
        }
      } finally {
        if (mountedRef.current) setCheckingUpdates(false);
      }
    },
    [api],
  );

  const loadOverview = useCallback(
    async (silent: boolean) => {
      if (!silent) setRefreshing(true);
      try {
        const data = await api.getAdminOverview();
        if (!mountedRef.current) return;

        setGlobalAdmin(Boolean(data.is_global_admin));
        setServerVersion(data.server_version || "");
        setDesiredDaemonVersion(data.desired_daemon_version || "");
        setCanSelfUpdate(Boolean(data.can_self_update));
        setUsers(data.recent_users || []);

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

        if (!versionCheckedRef.current) {
          versionCheckedRef.current = true;
          void checkServerVersion(false);
        }
      } catch (err) {
        if (!silent && mountedRef.current) {
          onAlert(err instanceof Error ? `Failed to load admin overview: ${err.message}` : "Failed to load admin overview.");
        }
      } finally {
        if (!silent && mountedRef.current) setRefreshing(false);
      }
    },
    [api, checkServerVersion, onAlert],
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

  const revealToken = (token: string) => {
    setRevealedToken(token);
    setTokenCopied(false);
    window.requestAnimationFrame(() => {
      tokenCardRef.current?.scrollIntoView({ behavior: "smooth", block: "nearest" });
    });
  };

  const handleCopyToken = async () => {
    if (!revealedToken) return;
    const ok = await copyToClipboard(revealedToken);
    if (ok) {
      setTokenCopied(true);
      window.setTimeout(() => {
        if (mountedRef.current) setTokenCopied(false);
      }, 1500);
    }
  };

  const shareablePlayerURL = meta.mode === "admin" ? playerArcadeURL(meta) || meta.api_base : "";

  const handleCopyPlayerLink = async () => {
    if (!shareablePlayerURL) return;
    const ok = await copyToClipboard(shareablePlayerURL);
    if (ok) {
      setPlayerLinkCopied(true);
      window.setTimeout(() => {
        if (mountedRef.current) setPlayerLinkCopied(false);
      }, 1500);
    }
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

  const handleTriggerServerUpdate = async () => {
    if (!latestVersion) return;
    if (
      !window.confirm(
        `Update Cloud Run server from ${serverVersion || "current"} to ${latestVersion}? Connected cab daemons will automatically sync to ${latestVersion} after the new revision is live.`,
      )
    ) {
      return;
    }
    setUpdatingServer(true);
    setUpdateStatus({ kind: "pending", text: `Rolling Cloud Run to ${latestVersion}…` });
    try {
      const data = await api.triggerServerUpdate(latestVersion);
      if (!mountedRef.current) return;
      if (!data.updated) {
        setUpdateStatus({ kind: "ok", text: `✓ Already running ${data.to_version || latestVersion}.` });
      } else {
        setUpdateStatus({
          kind: "ok",
          text: `✓ Rollout started for ${data.to_version}. Refresh in ~30 seconds; cab daemons will sync automatically once it is live.`,
        });
      }
    } catch (err) {
      if (mountedRef.current) {
        setUpdateStatus({
          kind: "err",
          text: `✗ Update failed: ${err instanceof Error ? err.message : "unknown error"}`,
        });
      }
    } finally {
      if (mountedRef.current) setUpdatingServer(false);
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

  const updateDraftField = (cabID: string, cab: AdminCabSummary, field: keyof Omit<CabDraft, "dirty">, value: string) => {
    setDrafts((prev) => {
      const base = prev[cabID] || draftFromCab(cab);
      return {
        ...prev,
        [cabID]: {
          ...base,
          [field]: value,
          dirty: true,
        },
      };
    });
  };

  const handleSaveCab = async (cab: AdminCabSummary) => {
    const draft = drafts[cab.id] || draftFromCab(cab);
    const payload = {
      name: draft.name,
      allowed_emails: parseEmailLines(draft.allowedText),
      trigger_emails: parseEmailLines(draft.triggerText),
      admin_emails: parseEmailLines(draft.adminText),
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
          allowedText: payload.allowed_emails.join("\n"),
          triggerText: payload.trigger_emails.join("\n"),
          adminText: payload.admin_emails.join("\n"),
          dirty: false,
        },
      }));
      setCabs((prev) =>
        prev.map((c) => (c.id === cab.id ? { ...c, ...payload } : c)),
      );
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

      const deadline = Date.now() + TEST_TIMEOUT_MS;
      let finished = false;
      while (mountedRef.current && Date.now() < deadline) {
        await sleep(TEST_POLL_INTERVAL_MS);
        if (!mountedRef.current) return;
        const { command: cmd } = await api.getCommand(command.id);
        if (cmd.status === "done") {
          const rid = cmd.result_replay_id ? ` ${cmd.result_replay_id}` : "";
          setTestStates((prev) => ({
            ...prev,
            [cab.id]: {
              testing: false,
              kind: "ok",
              message: `✓ Daemon triggered OBS & synced replay${rid}`,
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

  const versionSummaryParts = [`Running ${serverVersion || "unknown"}`];
  if (latestVersion) {
    versionSummaryParts.push(
      latestVersion === serverVersion ? "up to date" : `latest release: ${latestVersion}`,
    );
  }
  if (desiredDaemonVersion) {
    versionSummaryParts.push(`daemons sync to ${desiredDaemonVersion}`);
  }
  const showUpdateButton = Boolean(
    canSelfUpdate && (updateAvailable || (latestVersion && latestVersion !== serverVersion)),
  );

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold text-ink">Cab Management</h2>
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

      {/* Shareable Player Link card (federated admin mode) */}
      {meta.mode === "admin" && shareablePlayerURL ? (
        <div className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20">
          <div className="flex items-center justify-between gap-3">
            <div className="text-sm font-semibold text-ink">Player Link</div>
            <button
              type="button"
              onClick={() => void handleCopyPlayerLink()}
              className="rounded-lg border border-border-strong bg-elevated px-3 py-1 text-xs font-medium text-ink transition hover:bg-border"
            >
              {playerLinkCopied ? "Copied ✓" : "Copy Link"}
            </button>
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
          {meta.api_base && meta.api_base !== shareablePlayerURL ? (
            <div className="mt-2 break-all text-[11px] text-subtle">
              Cloud Run backend: <span className="font-mono">{meta.api_base}</span>
            </div>
          ) : null}
        </div>
      ) : null}

      {/* Server Version card */}
      <div className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="min-w-0">
            <div className="text-sm font-semibold text-ink">Server Version</div>
            <div className="mt-0.5 text-xs text-muted">{versionSummaryParts.join(" · ")}</div>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              disabled={checkingUpdates}
              onClick={() => void checkServerVersion(true)}
              className="rounded-xl border border-border-strong bg-elevated px-3 py-1.5 text-xs font-semibold text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-50"
            >
              {checkingUpdates ? "Checking…" : "Check for Updates"}
            </button>
            {showUpdateButton ? (
              <button
                type="button"
                disabled={updatingServer}
                onClick={() => void handleTriggerServerUpdate()}
                className="rounded-xl bg-accent px-3 py-1.5 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-50"
              >
                {updatingServer ? "Updating…" : `Update Server to ${latestVersion}`}
              </button>
            ) : null}
          </div>
        </div>
        {updateStatus ? (
          <div
            role="status"
            className={`mt-3 rounded-xl border px-3 py-2 text-xs ${resultBannerClass(updateStatus.kind)}`}
          >
            {updateStatus.text}
          </div>
        ) : null}
      </div>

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
            on the Windows OBS PC. It will not be shown again.
          </p>
          <code className="mt-2.5 block break-all rounded-xl border border-warn/30 bg-bg/80 px-3 py-2 font-mono text-xs text-amber-100">
            {revealedToken}
          </code>
          <button
            type="button"
            onClick={() => void handleCopyToken()}
            className="mt-3 rounded-xl border border-warn/35 bg-elevated px-3.5 py-1.5 text-xs font-semibold text-ink transition hover:bg-border"
          >
            {tokenCopied ? "Copied ✓" : "Copy Token"}
          </button>
        </div>
      ) : null}

      {/* Add New Cab (global admin only) */}
      {globalAdmin ? (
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
                    className={`mt-2.5 rounded-xl border px-3 py-2 text-xs ${resultBannerClass(testState.kind)}`}
                  >
                    {testState.message}
                  </div>
                ) : null}

                {/* Editable form fields */}
                <div className="mt-4 space-y-3">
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
                      onChange={(e) => updateDraftField(cab.id, cab, "name", e.target.value)}
                      className="w-full rounded-xl border border-border bg-bg px-3 py-2 text-sm text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                    />
                  </div>

                  <div>
                    <label
                      htmlFor={`cab-allow-${cab.id}`}
                      className="mb-1 block text-xs font-medium text-muted"
                    >
                      View &amp; Upload Allowlist (one Google email per line)
                    </label>
                    <textarea
                      id={`cab-allow-${cab.id}`}
                      rows={3}
                      value={draft.allowedText}
                      onChange={(e) => updateDraftField(cab.id, cab, "allowedText", e.target.value)}
                      className="w-full rounded-xl border border-border bg-bg px-3 py-2 font-mono text-xs text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                    />
                  </div>

                  <div>
                    <label
                      htmlFor={`cab-trigger-${cab.id}`}
                      className="mb-1 block text-xs font-medium text-muted"
                    >
                      Remote Trigger Save Allowlist (can trigger OBS SaveReplayBuffer)
                    </label>
                    <textarea
                      id={`cab-trigger-${cab.id}`}
                      rows={2}
                      value={draft.triggerText}
                      onChange={(e) => updateDraftField(cab.id, cab, "triggerText", e.target.value)}
                      className="w-full rounded-xl border border-border bg-bg px-3 py-2 font-mono text-xs text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                    />
                  </div>

                  <div>
                    <label
                      htmlFor={`cab-admins-${cab.id}`}
                      className="mb-1 block text-xs font-medium text-muted"
                    >
                      Cab Admins (can edit allowlists &amp; rotate token)
                    </label>
                    <textarea
                      id={`cab-admins-${cab.id}`}
                      rows={2}
                      value={draft.adminText}
                      onChange={(e) => updateDraftField(cab.id, cab, "adminText", e.target.value)}
                      className="w-full rounded-xl border border-border bg-bg px-3 py-2 font-mono text-xs text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                    />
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
                          : "Save Allowlists"}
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

      {/* Recently Signed-In Users */}
      <div className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20">
        <h3 className="text-sm font-semibold text-ink">Recently Signed-In Users</h3>
        <p className="mt-1 text-xs text-muted">
          Players who signed in appear here so you can easily copy their Google email into a cab allowlist.
        </p>

        {users.length === 0 ? (
          <div className="mt-3 text-xs text-subtle">No users have signed in yet.</div>
        ) : (
          <div className="mt-3 divide-y divide-border">
            {users.map((u) => (
              <div
                key={u.google_sub || u.email}
                className="flex items-center justify-between gap-3 py-2.5"
              >
                <div className="min-w-0">
                  <span className="break-all font-mono text-xs text-ink">{u.email}</span>
                  {u.name ? (
                    <span className="ml-2 text-xs text-muted">({u.name})</span>
                  ) : null}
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
