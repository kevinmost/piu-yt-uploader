import { type FormEvent, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { APIError, type ArcadeAPI } from "../lib/api";
import {
  arcadeLoginURL,
  formatBytes,
  formatClockTime,
  formatDuration,
  formatExpiresIn,
  formatSpanDuration,
} from "../lib/hub";
import type {
  CabView,
  ClipItem,
  CommandStatus,
  DVRAnnotationItem,
  DVRChunkItem,
  DVRSongItem,
  GameProfile,
  JobItem,
} from "../types";
import { ClipPlayer } from "./ClipPlayer";
import { useConfirmDialog } from "./ConfirmDialog";
import { DvrTimeline, type SplitBannerStatus } from "./DvrTimeline";

export interface PlayerViewProps {
  api: ArcadeAPI;
  slug: string;
  timezone: string;
  arcadeDisplayName?: string;
  cabs: CabView[];
  clips: ClipItem[];
  jobs: JobItem[];
  youtubeConnected: boolean;
  needsReconnect?: boolean;
  autoSaveSessions?: boolean;
  gameTags?: Record<string, string>;
  supportedGames?: GameProfile[];
  onClipsUpdated: (updater: ClipItem[] | ((prev: ClipItem[]) => ClipItem[])) => void;
  onJobsUpdated: (updater: JobItem[] | ((prev: JobItem[]) => JobItem[])) => void;
  onCabsUpdated?: (updater: (prev: CabView[]) => CabView[]) => void;
  onNeedsReconnect: () => void;
  onRefreshMe: () => Promise<void>;
  onAlert: (msg: string) => void;
}

const TIMELINE_POLL_INTERVAL_MS = 30_000;
const SPLIT_POLL_INTERVAL_MS = 750;
const SPLIT_TIMEOUT_MS = 90_000;
const YOUTUBE_UNVERIFIED_LIMIT_SEC = 895;

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => window.setTimeout(resolve, ms));
}

function getSelectedCabStorageKey(slug: string): string {
  return slug ? `stream_cab_selected_cab::${slug}` : "stream_cab_selected_cab";
}

function readStoredCabID(slug: string): string {
  try {
    return window.localStorage.getItem(getSelectedCabStorageKey(slug)) || "";
  } catch {
    return "";
  }
}

function writeStoredCabID(slug: string, cabID: string): void {
  try {
    window.localStorage.setItem(getSelectedCabStorageKey(slug), cabID);
  } catch {
    // Ignore storage errors (private browsing, quota exceeded).
  }
}

function upsertByID<T extends { id: string }>(list: T[], next: T): T[] {
  const idx = list.findIndex((item) => item.id === next.id);
  if (idx === -1) return [next, ...list];
  const copy = list.slice();
  copy[idx] = next;
  return copy;
}

function isCabApproved(cab: CabView): boolean {
  return cab.membership_status === "approved" || cab.can_admin;
}

function cabOptionSuffix(cab: CabView): string {
  if (cab.can_admin) return " · Admin";
  switch (cab.membership_status) {
    case "approved":
      return " · Approved";
    case "pending":
      return " · Pending";
    case "blocked":
      return " · Blocked";
    default:
      return " · Request Access";
  }
}

function cabStatusDisplay(cab: CabView): {
  label: string;
  pillClass: string;
  dotClass: string;
} {
  if (!cab.online) {
    return {
      label: "Cab Offline",
      pillClass: "border-border bg-elevated text-muted",
      dotClass: "bg-subtle",
    };
  }
  if (!cab.obs_connected) {
    return {
      label: "Cab Online · OBS disconnected",
      pillClass: "border-warn/35 bg-warn/12 text-amber-200",
      dotClass: "bg-warn",
    };
  }
  if (!cab.recording_active) {
    return {
      label: "Cab Online · Recording OFF",
      pillClass: "border-warn/35 bg-warn/12 text-amber-200",
      dotClass: "bg-warn",
    };
  }
  const spanLabel = cab.dvr_span_sec > 0 ? ` · ${formatSpanDuration(cab.dvr_span_sec)} buffered` : "";
  return {
    label: `Cab Online · Recording Active${spanLabel}`,
    pillClass: "border-ok/35 bg-ok/12 text-emerald-200",
    dotClass: "bg-ok animate-pulse-dot",
  };
}

function clipBadge(clip: ClipItem): { label: string; className: string } {
  switch (clip.status) {
    case "queued":
      return { label: "Queued", className: "border-border-strong bg-elevated text-muted" };
    case "extracting":
      return { label: "Extracting", className: "border-warn/35 bg-warn/15 text-amber-200" };
    case "uploading": {
      const pct =
        clip.size_bytes > 0
          ? ` ${Math.min(99, Math.round((clip.bytes_uploaded / clip.size_bytes) * 100))}%`
          : "";
      return { label: `Uploading${pct}`, className: "border-accent/40 bg-accent/15 text-indigo-200" };
    }
    case "ready":
      return { label: "Ready · 24h", className: "border-ok/35 bg-ok/15 text-emerald-200" };
    case "failed":
      return { label: "Failed", className: "border-danger/35 bg-danger/15 text-red-200" };
    default:
      return { label: clip.status, className: "border-border-strong bg-elevated text-muted" };
  }
}

function jobBadge(job: JobItem): { label: string; className: string } {
  switch (job.status) {
    case "queued":
      return { label: "Queued", className: "border-border-strong bg-elevated text-muted" };
    case "uploading": {
      const pct =
        job.bytes_total > 0
          ? ` ${Math.min(99, Math.round((job.bytes_uploaded / job.bytes_total) * 100))}%`
          : "";
      return { label: `Uploading${pct}`, className: "border-accent/40 bg-accent/15 text-indigo-200" };
    }
    case "done":
      return { label: "Unlisted ✓", className: "border-ok/35 bg-ok/15 text-emerald-200" };
    case "failed":
      return { label: "Failed", className: "border-danger/35 bg-danger/15 text-red-200" };
    default:
      return { label: job.status, className: "border-border-strong bg-elevated text-muted" };
  }
}

export function PlayerView({
  api,
  slug,
  timezone,
  arcadeDisplayName = "",
  cabs,
  clips,
  jobs,
  youtubeConnected,
  needsReconnect = false,
  autoSaveSessions = false,
  gameTags,
  supportedGames = [],
  onClipsUpdated,
  onJobsUpdated,
  onCabsUpdated,
  onNeedsReconnect,
  onRefreshMe,
  onAlert,
}: PlayerViewProps) {
  const { confirm, dialog: confirmDialog } = useConfirmDialog();
  const [savingAutoSave, setSavingAutoSave] = useState(false);
  const [selectedCabID, setSelectedCabID] = useState<string>(() => {
    const saved = readStoredCabID(slug);
    if (saved && cabs.some((c) => c.id === saved)) return saved;
    return cabs[0]?.id || "";
  });

  // Join request form state
  const [displayName, setDisplayName] = useState(() => arcadeDisplayName);
  const displayNameEditedRef = useRef(false);
  const [joining, setJoining] = useState(false);
  const [joinError, setJoinError] = useState("");

  useEffect(() => {
    if (!displayNameEditedRef.current && arcadeDisplayName) {
      setDisplayName(arcadeDisplayName);
    }
  }, [arcadeDisplayName]);

  // Timeline state
  const [chunks, setChunks] = useState<DVRChunkItem[]>([]);
  const [annotations, setAnnotations] = useState<DVRAnnotationItem[]>([]);
  const [songs, setSongs] = useState<DVRSongItem[]>([]);
  const [loadingTimeline, setLoadingTimeline] = useState(false);
  const [extracting, setExtracting] = useState(false);
  const [splitting, setSplitting] = useState(false);
  const [splitStatus, setSplitStatus] = useState<SplitBannerStatus | null>(null);
  const [liveSyncSeq, setLiveSyncSeq] = useState(0);

  // Clip / job action state
  const [uploadingClipIDs, setUploadingClipIDs] = useState<Set<string>>(() => new Set());
  const [deletingClipIDs, setDeletingClipIDs] = useState<Set<string>>(() => new Set());
  const [retryingJobIDs, setRetryingJobIDs] = useState<Set<string>>(() => new Set());
  const [archivingJobIDs, setArchivingJobIDs] = useState<Set<string>>(() => new Set());
  const [archivingAllJobs, setArchivingAllJobs] = useState(false);
  const [showArchivedJobs, setShowArchivedJobs] = useState(false);
  const [disconnectingYT, setDisconnectingYT] = useState(false);

  const mountedRef = useRef(true);
  const splittingRef = useRef(false);
  const timelineReqSeqRef = useRef(0);
  const selectedCabIDRef = useRef<string>("");
  const clipsSectionRef = useRef<HTMLElement | null>(null);
  const uploadsSectionRef = useRef<HTMLElement | null>(null);
  const splitResetTimerRef = useRef<number | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (splitResetTimerRef.current !== null) {
        window.clearTimeout(splitResetTimerRef.current);
      }
    };
  }, []);

  useEffect(() => {
    if (cabs.length === 0) {
      setSelectedCabID("");
      return;
    }
    if (!cabs.some((c) => c.id === selectedCabID)) {
      const saved = readStoredCabID(slug);
      const next = saved && cabs.some((c) => c.id === saved) ? saved : cabs[0].id;
      setSelectedCabID(next);
    }
  }, [cabs, slug, selectedCabID]);

  const selectedCab = useMemo(
    () => cabs.find((c) => c.id === selectedCabID) || cabs[0] || null,
    [cabs, selectedCabID],
  );
  const approvedForSelected = selectedCab ? isCabApproved(selectedCab) : false;

  useEffect(() => {
    selectedCabIDRef.current = selectedCab?.id || "";
  }, [selectedCab?.id]);

  const sortedClips = useMemo(
    () =>
      clips
        .slice()
        .sort((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime()),
    [clips],
  );

  const sortedJobs = useMemo(
    () =>
      jobs
        .slice()
        .sort((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime()),
    [jobs],
  );

  const loadTimelineRef = useRef<
    ((cabID: string, opts?: { silent?: boolean; autoFlush?: boolean }) => Promise<void>) | null
  >(null);

  const watchSplitCommand = useCallback(
    async (cabID: string, command: CommandStatus, opts?: { auto?: boolean }) => {
      const isAuto = Boolean(opts?.auto);
      const isSameCab = () => mountedRef.current && selectedCabIDRef.current === cabID;
      if (!command?.id) {
        if (!isAuto && isSameCab()) {
          setSplitStatus({ kind: "err", message: "Server did not return a command ID." });
        }
        return;
      }
      if (splittingRef.current) return;
      splittingRef.current = true;
      setSplitting(true);

      if (splitResetTimerRef.current !== null) {
        window.clearTimeout(splitResetTimerRef.current);
        splitResetTimerRef.current = null;
      }
      if (isSameCab()) {
        setSplitStatus({
          kind: "pending",
          message:
            command.status_detail ||
            (isAuto ? "Syncing latest live footage…" : "Queued — waiting for cab daemon…"),
        });
      }

      try {
        const deadline = Date.now() + SPLIT_TIMEOUT_MS;
        let finished = false;
        let transientErrors = 0;

        while (mountedRef.current && Date.now() < deadline) {
          await sleep(SPLIT_POLL_INTERVAL_MS);
          if (!mountedRef.current) return;
          let updated: CommandStatus;
          try {
            const res = await api.getCommand(command.id);
            updated = res.command;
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

          if (updated.status === "pending" || updated.status === "running") {
            if (isSameCab()) {
              setSplitStatus({
                kind: "pending",
                message:
                  updated.status_detail ||
                  (updated.status === "running"
                    ? "Splitting OBS recording and generating sprite sheet…"
                    : isAuto
                      ? "Syncing latest live footage…"
                      : "Queued — waiting for cab daemon…"),
              });
            }
            continue;
          }

          if (updated.status === "done") {
            finished = true;
            if (isSameCab()) {
              setSplitStatus({
                kind: "ok",
                message: isAuto
                  ? "Timeline synced to live!"
                  : updated.status_detail || "Live chunk flushed & synced to timeline!",
              });
              splitResetTimerRef.current = window.setTimeout(
                () => {
                  if (isSameCab()) setSplitStatus(null);
                },
                isAuto ? 5000 : 8000,
              );
              await loadTimelineRef.current?.(cabID, { silent: isAuto, autoFlush: false });
              if (isSameCab()) {
                setLiveSyncSeq((n) => n + 1);
              }
            }
            break;
          }

          if (updated.status === "failed") {
            finished = true;
            if (isSameCab()) {
              if (isAuto) {
                setSplitStatus(null);
              } else {
                setSplitStatus({
                  kind: "err",
                  message: updated.error_message || "Failed to flush live recording chunk.",
                });
              }
            }
            break;
          }
        }

        if (!finished && isSameCab()) {
          if (isAuto) {
            setSplitStatus(null);
          } else {
            setSplitStatus({
              kind: "err",
              message: "Timed out waiting for cab daemon to flush live recording.",
            });
          }
        }
      } catch (err) {
        if (isSameCab()) {
          if (isAuto) {
            setSplitStatus(null);
          } else {
            const message =
              err instanceof APIError && err.status === 429
                ? err.message || "Cooldown active — please wait a moment before flushing again."
                : err instanceof Error
                  ? err.message
                  : "Could not flush live recording.";
            setSplitStatus({ kind: "err", message });
          }
        }
      } finally {
        splittingRef.current = false;
        if (mountedRef.current) setSplitting(false);
      }
    },
    [api],
  );

  const loadTimeline = useCallback(
    async (cabID: string, opts?: { silent?: boolean; autoFlush?: boolean }) => {
      if (!cabID) return;
      const silent = Boolean(opts?.silent);
      const autoFlush = Boolean(opts?.autoFlush);
      const reqID = ++timelineReqSeqRef.current;
      if (!silent) setLoadingTimeline(true);
      try {
        const data = await api.getTimeline(cabID, { autoFlush });
        if (!mountedRef.current || reqID !== timelineReqSeqRef.current) return;
        if (selectedCabIDRef.current === cabID) {
          setChunks(data.chunks || []);
          setAnnotations(data.annotations || []);
          setSongs(data.songs || []);
        }
        if (data.cab && onCabsUpdated) {
          onCabsUpdated((prev) => prev.map((c) => (c.id === data.cab.id ? data.cab : c)));
        }
        if (data.auto_flush_command?.id && selectedCabIDRef.current === cabID && !splittingRef.current) {
          void watchSplitCommand(cabID, data.auto_flush_command, { auto: true });
        }
      } catch (err) {
        if (!mountedRef.current || reqID !== timelineReqSeqRef.current) return;
        if (!silent && selectedCabIDRef.current === cabID) {
          onAlert(err instanceof Error ? err.message : "Could not load DVR timeline.");
        }
      } finally {
        if (mountedRef.current && reqID === timelineReqSeqRef.current && !silent) {
          setLoadingTimeline(false);
        }
      }
    },
    [api, onAlert, onCabsUpdated, watchSplitCommand],
  );

  useEffect(() => {
    loadTimelineRef.current = loadTimeline;
  }, [loadTimeline]);

  // Fetch timeline on cab switch (with rate-limited auto-flush), and poll silently every 30s.
  useEffect(() => {
    if (!selectedCab?.id || !approvedForSelected) {
      setChunks([]);
      setAnnotations([]);
      setSongs([]);
      return;
    }
    void loadTimeline(selectedCab.id, { silent: false, autoFlush: true });
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") {
        void loadTimeline(selectedCab.id, { silent: true, autoFlush: false });
      }
    }, TIMELINE_POLL_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [approvedForSelected, loadTimeline, selectedCab?.id]);

  const handleCabChange = (cabID: string) => {
    if (splitResetTimerRef.current !== null) {
      window.clearTimeout(splitResetTimerRef.current);
      splitResetTimerRef.current = null;
    }
    setSplitStatus(null);
    setJoinError("");
    setSelectedCabID(cabID);
    writeStoredCabID(slug, cabID);
  };

  const handleJoinCab = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (!selectedCab || joining) return;
    setJoinError("");
    const cleanName = displayName.trim();
    if (!cleanName) {
      setJoinError("Enter a display name (1–40 characters).");
      return;
    }
    setJoining(true);
    try {
      const { membership } = await api.joinCab(selectedCab.id, {
        display_name: cleanName,
      });
      if (!mountedRef.current) return;
      if (onCabsUpdated && membership) {
        onCabsUpdated((prev) =>
          prev.map((c) =>
            c.id === selectedCab.id
              ? {
                  ...c,
                  membership_status: membership.status,
                  membership_role: membership.role,
                  display_name: membership.display_name,
                }
              : c,
          ),
        );
      }
      await onRefreshMe();
    } catch (err) {
      if (mountedRef.current) {
        setJoinError(err instanceof Error ? err.message : "Could not submit access request.");
      }
    } finally {
      if (mountedRef.current) setJoining(false);
    }
  };

  const handleFlushLive = async () => {
    if (!selectedCab || splittingRef.current) return;
    const cabID = selectedCab.id;
    const isSameCab = () => mountedRef.current && selectedCabIDRef.current === cabID;
    if (splitResetTimerRef.current !== null) {
      window.clearTimeout(splitResetTimerRef.current);
      splitResetTimerRef.current = null;
    }
    setSplitStatus({ kind: "pending", message: "Requesting live recording split…" });
    try {
      const { command } = await api.splitDVR(cabID);
      await watchSplitCommand(cabID, command, { auto: false });
    } catch (err) {
      if (isSameCab()) {
        // Cleanly display HTTP 429 cooldown or any API error inline on the timeline card.
        const message =
          err instanceof APIError && err.status === 429
            ? err.message || "Cooldown active — please wait a moment before flushing again."
            : err instanceof Error
              ? err.message
              : "Could not flush live recording.";
        setSplitStatus({ kind: "err", message });
      }
    }
  };

  const handleExtractClip = async (payload: {
    startTime: string;
    endTime: string;
    title: string;
  }): Promise<boolean> => {
    if (!selectedCab || extracting) return false;
    onAlert("");
    setExtracting(true);
    try {
      const { clip } = await api.extractClip(selectedCab.id, {
        start_time: payload.startTime,
        end_time: payload.endTime,
        title: payload.title,
      });
      if (!mountedRef.current) return false;
      if (clip) {
        onClipsUpdated((prev) => upsertByID(prev, clip));
        window.requestAnimationFrame(() => {
          clipsSectionRef.current?.scrollIntoView({ behavior: "smooth", block: "nearest" });
        });
      }
      return true;
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to queue clip extraction.");
      }
      return false;
    } finally {
      if (mountedRef.current) setExtracting(false);
    }
  };

  const handleUploadClip = async (clip: ClipItem) => {
    onAlert("");
    setUploadingClipIDs((prev) => new Set(prev).add(clip.id));
    try {
      const { job } = await api.uploadClip(clip.id, clip.title || undefined);
      if (!mountedRef.current) return;
      if (job) {
        onJobsUpdated((prev) => upsertByID(prev, job));
        window.requestAnimationFrame(() => {
          uploadsSectionRef.current?.scrollIntoView({ behavior: "smooth", block: "nearest" });
        });
      }
    } catch (err) {
      if (!mountedRef.current) return;
      if (
        err instanceof APIError &&
        (err.code === "reauth_required" || err.code === "youtube_not_connected")
      ) {
        onNeedsReconnect();
      }
      onAlert(err instanceof Error ? err.message : "Failed to queue YouTube upload.");
    } finally {
      if (mountedRef.current) {
        setUploadingClipIDs((prev) => {
          const next = new Set(prev);
          next.delete(clip.id);
          return next;
        });
      }
    }
  };

  const handleDeleteClip = async (clip: ClipItem) => {
    const title = clip.title || "this clip";
    const confirmed = await confirm({
      title: "Delete clip?",
      message: `Delete "${title}"? The extracted MP4 will be removed immediately.`,
      confirmLabel: "Delete Clip",
    });
    if (!confirmed) {
      return;
    }
    onAlert("");
    setDeletingClipIDs((prev) => new Set(prev).add(clip.id));
    try {
      await api.deleteClip(clip.id);
      if (!mountedRef.current) return;
      onClipsUpdated((prev) => prev.filter((c) => c.id !== clip.id));
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to delete clip.");
      }
    } finally {
      if (mountedRef.current) {
        setDeletingClipIDs((prev) => {
          const next = new Set(prev);
          next.delete(clip.id);
          return next;
        });
      }
    }
  };

  const handleRetryJob = async (jobID: string) => {
    onAlert("");
    setRetryingJobIDs((prev) => new Set(prev).add(jobID));
    try {
      const { job } = await api.retryJob(jobID);
      if (!mountedRef.current) return;
      if (job) {
        onJobsUpdated((prev) => upsertByID(prev, job));
      }
    } catch (err) {
      if (!mountedRef.current) return;
      if (
        err instanceof APIError &&
        (err.code === "reauth_required" || err.code === "youtube_not_connected")
      ) {
        onNeedsReconnect();
      }
      onAlert(err instanceof Error ? err.message : "Retry failed.");
    } finally {
      if (mountedRef.current) {
        setRetryingJobIDs((prev) => {
          const next = new Set(prev);
          next.delete(jobID);
          return next;
        });
      }
    }
  };

  const handleSetJobArchived = async (jobID: string, archived: boolean) => {
    onAlert("");
    setArchivingJobIDs((prev) => new Set(prev).add(jobID));
    try {
      const { job } = await api.setJobArchived(jobID, archived);
      if (!mountedRef.current) return;
      if (job) {
        onJobsUpdated((prev) => upsertByID(prev, job));
      }
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to update archive status.");
      }
    } finally {
      if (mountedRef.current) {
        setArchivingJobIDs((prev) => {
          const next = new Set(prev);
          next.delete(jobID);
          return next;
        });
      }
    }
  };

  const handleArchiveAllJobs = async () => {
    onAlert("");
    setArchivingAllJobs(true);
    try {
      await api.archiveAllJobs();
      if (!mountedRef.current) return;
      onJobsUpdated((prev) =>
        prev.map((j) => (j.status === "done" && !j.archived ? { ...j, archived: true } : j)),
      );
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to archive uploads.");
      }
    } finally {
      if (mountedRef.current) {
        setArchivingAllJobs(false);
      }
    }
  };

  const handleDisconnectYouTube = async () => {
    if (disconnectingYT) return;
    onAlert("");
    setDisconnectingYT(true);
    try {
      await api.disconnectYouTube();
      await onRefreshMe();
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Could not disconnect YouTube.");
      }
    } finally {
      if (mountedRef.current) setDisconnectingYT(false);
    }
  };

  const handleToggleAutoSave = async (next: boolean) => {
    if (savingAutoSave) return;
    onAlert("");
    setSavingAutoSave(true);
    try {
      await api.updateProfile({ auto_save_sessions: next });
      await onRefreshMe();
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Could not update auto-save setting.");
      }
    } finally {
      if (mountedRef.current) setSavingAutoSave(false);
    }
  };

  if (!selectedCab) return null;

  const status = cabStatusDisplay(selectedCab);
  const connectYouTubeRequired = !youtubeConnected || needsReconnect;
  const connectHref = arcadeLoginURL(
    slug,
    window.location.pathname || `/a/${encodeURIComponent(slug)}`,
    "youtube",
  );
  const gameNameByID = new Map(supportedGames.map((g) => [g.id, g.name]));
  const linkedTags = Object.entries(gameTags || {}).filter(([, tag]) => Boolean(tag?.trim()));
  const activeGameType = selectedCab.game_type?.trim() || "";
  const hasLinkedTagForSelected = activeGameType
    ? Boolean(gameTags?.[activeGameType]?.trim())
    : linkedTags.length > 0;
  const arcadeHasGameDetection = cabs.some((c) => Boolean(c.game_type?.trim()));

  return (
    <div className="space-y-6">
      {/* Cab selector & live status */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        {cabs.length > 1 ? (
          <select
            aria-label="Select cab"
            value={selectedCab.id}
            onChange={(e) => handleCabChange(e.target.value)}
            className="rounded-xl border border-border-strong bg-surface px-3.5 py-2 text-sm font-medium text-ink shadow-sm focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
          >
            {cabs.map((c) => (
              <option key={c.id} value={c.id}>
                {c.name}
                {cabOptionSuffix(c)}
              </option>
            ))}
          </select>
        ) : (
          <div className="flex items-center gap-2">
            <span className="text-sm font-semibold text-ink">{selectedCab.name}</span>
          </div>
        )}

        <div
          role="status"
          className={`inline-flex items-center gap-2 rounded-full border px-3.5 py-1.5 text-xs font-medium ${status.pillClass}`}
        >
          <span className={`h-2 w-2 rounded-full ${status.dotClass}`} aria-hidden="true" />
          <span>{status.label}</span>
        </div>
      </div>

      {/* Per-cab membership gate */}
      {!approvedForSelected && selectedCab.membership_status === "none" ? (
        <section className="rounded-2xl border border-border bg-surface p-5 shadow-xl shadow-black/25 sm:p-6">
          <h2 className="text-lg font-semibold text-ink">
            Request Access to {selectedCab.name}
          </h2>
          <p className="mt-1.5 text-sm leading-relaxed text-muted">
            Choose a display name for this arcade (shared across all cabinets here and visible only
            to admins — Stream Cab never shares your Google email, name, or photo).
          </p>

          {joinError ? (
            <div
              role="alert"
              className="mt-4 rounded-xl border border-danger/35 bg-danger/10 px-3.5 py-2.5 text-xs text-red-200"
            >
              {joinError}
            </div>
          ) : null}

          <form onSubmit={(e) => void handleJoinCab(e)} className="mt-4 max-w-md space-y-4">
            <label className="block space-y-1.5">
              <span className="text-xs font-medium text-muted">Display Name</span>
              <input
                type="text"
                required
                minLength={1}
                maxLength={40}
                value={displayName}
                onChange={(e) => {
                  displayNameEditedRef.current = true;
                  setDisplayName(e.target.value);
                }}
                placeholder="Your handle or nickname (1–40 chars)"
                autoComplete="nickname"
                className="w-full rounded-xl border border-border-strong bg-bg px-3.5 py-2.5 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
              />
            </label>

            <button
              type="submit"
              disabled={joining}
              className="inline-flex items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
            >
              {joining ? "Submitting…" : "Request Access"}
            </button>
          </form>
        </section>
      ) : !approvedForSelected && selectedCab.membership_status === "pending" ? (
        <section className="rounded-2xl border border-warn/35 bg-warn/10 p-5 shadow-lg shadow-black/20 sm:p-6">
          <div className="flex items-start justify-between gap-3">
            <div>
              <h2 className="text-base font-semibold text-amber-100">Access Request Pending</h2>
              <p className="mt-1.5 text-sm text-amber-100/85">
                Your request for{" "}
                <strong className="font-semibold text-white">{selectedCab.name}</strong>
                {selectedCab.display_name ? (
                  <>
                    {" "}
                    as{" "}
                    <strong className="font-semibold text-white">
                      {selectedCab.display_name}
                    </strong>
                  </>
                ) : null}{" "}
                is waiting for an arcade admin to approve it. This page auto-refreshes every 3 seconds.
              </p>
            </div>
            <span
              className="mt-1 h-2.5 w-2.5 shrink-0 animate-pulse-dot rounded-full bg-warn"
              aria-hidden="true"
            />
          </div>
          <button
            type="button"
            onClick={() => void onRefreshMe()}
            className="mt-4 rounded-xl border border-warn/40 bg-bg/50 px-3.5 py-1.5 text-xs font-semibold text-amber-100 transition hover:bg-bg/80"
          >
            Check Status Now
          </button>
        </section>
      ) : !approvedForSelected && selectedCab.membership_status === "blocked" ? (
        <section className="rounded-2xl border border-danger/35 bg-danger/10 p-5 shadow-lg shadow-black/20 sm:p-6">
          <h2 className="text-base font-semibold text-red-100">Access Blocked</h2>
          <p className="mt-1.5 text-sm text-red-100/85">
            Your access to <strong className="font-semibold text-white">{selectedCab.name}</strong>{" "}
            has been blocked by a cabinet administrator. Contact the arcade operator if you believe
            this is a mistake.
          </p>
        </section>
      ) : (
        /* Approved or Admin: Interactive DVR Timeline */
        <DvrTimeline
          cab={selectedCab}
          chunks={chunks}
          annotations={annotations}
          songs={songs}
          timezone={timezone}
          loading={loadingTimeline}
          extracting={extracting}
          splitting={splitting}
          splitStatus={splitStatus}
          liveSyncSeq={liveSyncSeq}
          onFlushLive={() => void handleFlushLive()}
          onRefresh={() => void loadTimeline(selectedCab.id, { silent: false, autoFlush: false })}
          onExtract={handleExtractClip}
        />
      )}

      {/* Your Clips (Private · 24h) */}
      {approvedForSelected || sortedClips.length > 0 ? (
        <section ref={clipsSectionRef} className="space-y-3">
          <div className="flex flex-wrap items-baseline justify-between gap-2">
            <h2 className="text-base font-semibold text-ink">Your Clips (Private · 24h)</h2>
            <span className="text-xs text-subtle">
              Only visible to you · automatically deleted after 24 hours
            </span>
          </div>

          <div className="space-y-2.5">
            {!connectYouTubeRequired ? (
              <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-border bg-surface/80 px-3.5 py-2 text-xs">
                <div className="flex items-center gap-2 text-muted">
                  <span className="h-2 w-2 rounded-full bg-ok" aria-hidden="true" />
                  <span>YouTube connected for this arcade</span>
                </div>
                <div className="flex flex-wrap items-center gap-2">
                  <a
                    href={connectHref}
                    className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1 font-medium text-ink transition hover:bg-border"
                  >
                    Switch channel
                  </a>
                  <button
                    type="button"
                    disabled={disconnectingYT}
                    onClick={() => void handleDisconnectYouTube()}
                    className="rounded-lg border border-border bg-bg px-2.5 py-1 font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-55"
                  >
                    {disconnectingYT ? "Disconnecting…" : "Disconnect"}
                  </button>
                </div>
              </div>
            ) : (
              <p className="text-xs text-subtle">
                Connecting YouTube applies only to this arcade — you can pick any Google account or
                YouTube Brand Account without changing your Stream Cab sign-in.
              </p>
            )}

            <div className="flex flex-col gap-2 rounded-xl border border-border bg-surface/80 px-3.5 py-2.5 text-xs sm:flex-row sm:items-center sm:justify-between">
              <label className="flex cursor-pointer items-start gap-2.5">
                <input
                  type="checkbox"
                  checked={autoSaveSessions}
                  disabled={savingAutoSave}
                  onChange={(e) => void handleToggleAutoSave(e.target.checked)}
                  className="mt-0.5 h-4 w-4 shrink-0 cursor-pointer rounded border-border-strong bg-elevated accent-accent disabled:cursor-not-allowed disabled:opacity-55"
                />
                <span className="min-w-0">
                  <span className="block font-semibold text-ink">Auto-save my sessions</span>
                  <span className="mt-0.5 block text-[11px] text-subtle">
                    1 clip per song · 24h retention · up to 50 active auto-clips
                  </span>
                  {selectedCab.auto_save_disabled ? (
                    <span className="mt-1 block text-[11px] text-amber-200/90">
                      Auto-save is currently disabled by an admin on {selectedCab.name}.
                    </span>
                  ) : !activeGameType ? (
                    <span className="mt-1 block text-[11px] text-muted">
                      {selectedCab.name} does not have game detection enabled.
                    </span>
                  ) : null}
                </span>
              </label>

              <div className="flex flex-wrap items-center gap-1.5 pl-6.5 sm:justify-end sm:pl-0">
                {linkedTags.length > 0
                  ? linkedTags.map(([gameID, tag]) => (
                      <span
                        key={gameID}
                        className="inline-flex items-center gap-1 rounded-full border border-border-strong bg-elevated px-2.5 py-0.5 text-[11px] font-medium text-ink"
                      >
                        <span className="text-muted">
                          {gameNameByID.get(gameID) || gameID}:
                        </span>
                        <span className="font-mono">{tag}</span>
                      </span>
                    ))
                  : null}
                {!hasLinkedTagForSelected && (arcadeHasGameDetection || autoSaveSessions) ? (
                  <span className="text-[11px] text-amber-200/90">
                    Ask an arcade admin to link your game tag (e.g. AMPass) so we can match your
                    songs.
                  </span>
                ) : null}
              </div>
            </div>
          </div>

          {sortedClips.length === 0 ? (
            <div className="rounded-2xl border border-border bg-surface p-6 text-center text-sm text-muted">
              No extracted clips yet. Select a window on the timeline above and click{" "}
              <strong className="font-semibold text-ink">Extract Clip</strong> to preview or
              download a private MP4.
            </div>
          ) : (
            <div className="space-y-4">
              {sortedClips.map((clip) => {
                const badge = clipBadge(clip);
                const isActive =
                  clip.status === "queued" ||
                  clip.status === "extracting" ||
                  clip.status === "uploading";
                const pct =
                  clip.size_bytes > 0
                    ? Math.min(100, Math.round((clip.bytes_uploaded / clip.size_bytes) * 100))
                    : 0;
                const expiryLabel = formatExpiresIn(clip.expires_at);
                const isUploadingToYT = uploadingClipIDs.has(clip.id);
                const isDeletingClip = deletingClipIDs.has(clip.id);
                const windowLabel = `${formatClockTime(clip.start_time, timezone, true)} – ${formatClockTime(clip.end_time, timezone, true)}`;
                const metaParts = [
                  clip.cab_name || "",
                  windowLabel,
                  clip.duration_sec > 0 ? formatDuration(clip.duration_sec) : "",
                  clip.size_bytes > 0 ? formatBytes(clip.size_bytes) : "",
                  expiryLabel ? (expiryLabel === "Expired" ? "Expired" : `Expires ${expiryLabel}`) : "",
                ].filter(Boolean);
                const clipOverLimit = clip.duration_sec > YOUTUBE_UNVERIFIED_LIMIT_SEC;

                return (
                  <article
                    key={clip.id}
                    className="overflow-hidden rounded-2xl border border-border bg-surface shadow-lg shadow-black/20"
                  >
                    {clip.status === "ready" && clip.video_url ? (
                      <ClipPlayer src={clip.video_url} title={clip.title || "Clip preview"} />
                    ) : null}

                    <div className="space-y-3 p-4">
                      <div className="flex items-start justify-between gap-3">
                        <div className="min-w-0">
                          <div className="truncate text-sm font-semibold text-ink">
                            {clip.title || "Untitled Clip"}
                          </div>
                          {metaParts.length > 0 ? (
                            <div className="mt-0.5 text-xs text-muted">{metaParts.join(" · ")}</div>
                          ) : null}
                        </div>
                        <div className="flex shrink-0 items-center gap-1.5">
                          {clip.auto_saved ? (
                            <span className="rounded-full border border-sky-400/35 bg-sky-500/15 px-2 py-0.5 text-[11px] font-semibold text-sky-200">
                              Auto
                            </span>
                          ) : null}
                          <span
                            className={`rounded-full border px-2.5 py-0.5 text-xs font-medium ${badge.className}`}
                          >
                            {badge.label}
                          </span>
                        </div>
                      </div>

                      {isActive ? (
                        <div className="space-y-1.5">
                          <div className="h-2 w-full overflow-hidden rounded-full bg-elevated">
                            {clip.status === "uploading" && clip.size_bytes > 0 ? (
                              <div
                                className="h-full rounded-full bg-accent transition-all duration-300"
                                style={{ width: `${pct}%` }}
                              />
                            ) : (
                              <div className="h-full w-2/5 animate-pulse rounded-full bg-accent/80" />
                            )}
                          </div>
                          <div className="text-xs text-muted">
                            {clip.status === "uploading" && clip.size_bytes > 0
                              ? `${pct}% · ${formatBytes(clip.bytes_uploaded)} / ${formatBytes(clip.size_bytes)} — ${clip.status_detail || "Uploading clip…"}`
                              : clip.status_detail || "Working…"}
                          </div>
                        </div>
                      ) : null}

                      {clip.status === "ready" ? (
                        <div className="space-y-2">
                          <div className="flex flex-wrap items-center gap-2">
                            {clip.download_url ? (
                              <a
                                href={clip.download_url}
                                download
                                className="inline-flex items-center rounded-xl border border-border-strong bg-elevated px-4 py-2 text-xs font-semibold text-ink transition hover:bg-border"
                              >
                                Download MP4
                              </a>
                            ) : null}

                            {connectYouTubeRequired ? (
                              <a
                                href={connectHref}
                                className="inline-flex items-center rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white shadow-sm transition hover:bg-accent-hover"
                              >
                                Connect YouTube to Upload
                              </a>
                            ) : (
                              <button
                                type="button"
                                disabled={isUploadingToYT || isDeletingClip}
                                onClick={() => void handleUploadClip(clip)}
                                className="inline-flex items-center rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white shadow-sm transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
                              >
                                {isUploadingToYT ? "Queueing Upload…" : "Upload to YouTube"}
                              </button>
                            )}

                            <button
                              type="button"
                              disabled={isDeletingClip || isUploadingToYT}
                              onClick={() => void handleDeleteClip(clip)}
                              className="inline-flex items-center rounded-xl border border-danger/35 bg-danger/10 px-3.5 py-2 text-xs font-semibold text-red-200 transition hover:bg-danger/20 disabled:cursor-not-allowed disabled:opacity-55 sm:ml-auto"
                            >
                              {isDeletingClip ? "Deleting…" : "Delete"}
                            </button>
                          </div>

                          {clipOverLimit ? (
                            <p className="text-[11px] text-amber-200/90">
                              Over 15:00 — uploading to YouTube requires a verified channel (
                              <a
                                href="https://www.youtube.com/verify"
                                target="_blank"
                                rel="noopener noreferrer"
                                className="underline hover:text-white"
                              >
                                youtube.com/verify
                              </a>
                              ).
                            </p>
                          ) : null}
                        </div>
                      ) : null}

                      {clip.status === "failed" ? (
                        <div className="space-y-2">
                          <div className="rounded-xl border border-danger/30 bg-danger/10 px-3 py-2 text-xs text-red-200">
                            {clip.error_message || "Clip extraction failed."}
                          </div>
                          <div className="flex justify-end">
                            <button
                              type="button"
                              disabled={isDeletingClip}
                              onClick={() => void handleDeleteClip(clip)}
                              className="inline-flex items-center rounded-xl border border-danger/35 bg-danger/10 px-3.5 py-1.5 text-xs font-semibold text-red-200 transition hover:bg-danger/20 disabled:cursor-not-allowed disabled:opacity-55"
                            >
                              {isDeletingClip ? "Deleting…" : "Delete"}
                            </button>
                          </div>
                        </div>
                      ) : null}

                      {isActive ? (
                        <div className="flex justify-end">
                          <button
                            type="button"
                            disabled={isDeletingClip}
                            onClick={() => void handleDeleteClip(clip)}
                            className="inline-flex items-center rounded-xl border border-border bg-bg/70 px-3 py-1.5 text-xs font-medium text-muted transition hover:border-danger/40 hover:bg-danger/10 hover:text-red-200 disabled:cursor-not-allowed disabled:opacity-55"
                          >
                            {isDeletingClip ? "Deleting…" : "Remove"}
                          </button>
                        </div>
                      ) : null}
                    </div>
                  </article>
                );
              })}
            </div>
          )}
        </section>
      ) : null}

      {/* Your YouTube Uploads */}
      {sortedJobs.length > 0 ? (() => {
        const activeJobs = sortedJobs.filter((j) => !j.archived);
        const archivedJobs = sortedJobs.filter((j) => Boolean(j.archived));
        const archivableCount = activeJobs.filter((j) => j.status === "done").length;

        const renderJobCard = (job: (typeof sortedJobs)[number], muted = false) => {
          const badge = jobBadge(job);
          const isActive = job.status === "queued" || job.status === "uploading";
          const pct =
            job.bytes_total > 0
              ? Math.min(100, Math.round((job.bytes_uploaded / job.bytes_total) * 100))
              : 0;
          const metaParts = [
            job.cab_name || "",
            job.duration_sec > 0 ? formatDuration(job.duration_sec) : "",
            job.bytes_total > 0 ? formatBytes(job.bytes_total) : "",
          ].filter(Boolean);
          const needsReauth =
            job.error_code === "reauth_required" ||
            job.error_code === "youtube_not_connected" ||
            job.error_code === "authError" ||
            job.error_code === "forbidden";
          const isVideoTooLong = job.error_code === "videoTooLong";
          const isRetrying = retryingJobIDs.has(job.id);
          const isArchiving = archivingJobIDs.has(job.id) || archivingAllJobs;

          return (
            <article
              key={job.id}
              className={`rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20 ${
                muted ? "opacity-80" : ""
              }`}
            >
              <div className="flex items-start justify-between gap-3">
                <div className="min-w-0">
                  <div className="truncate text-sm font-semibold text-ink">{job.title}</div>
                  {metaParts.length > 0 ? (
                    <div className="mt-0.5 text-xs text-muted">{metaParts.join(" · ")}</div>
                  ) : null}
                </div>
                <span
                  className={`shrink-0 rounded-full border px-2.5 py-0.5 text-xs font-medium ${badge.className}`}
                >
                  {badge.label}
                </span>
              </div>

              {isActive ? (
                <div className="mt-3 space-y-1.5">
                  <div className="h-2 w-full overflow-hidden rounded-full bg-elevated">
                    {job.status === "uploading" && job.bytes_total > 0 ? (
                      <div
                        className="h-full rounded-full bg-accent transition-all duration-300"
                        style={{ width: `${pct}%` }}
                      />
                    ) : (
                      <div className="h-full w-2/5 animate-pulse rounded-full bg-accent/80" />
                    )}
                  </div>
                  <div className="text-xs text-muted">
                    {job.status === "uploading" && job.bytes_total > 0
                      ? `${pct}% · ${formatBytes(job.bytes_uploaded)} / ${formatBytes(job.bytes_total)} — ${job.status_detail || "Uploading…"}`
                      : job.status_detail || "Working…"}
                  </div>
                </div>
              ) : null}

              {job.status === "done" && job.youtube_video_id ? (
                <div className="mt-3 flex flex-wrap items-center gap-2">
                  <a
                    href={`https://studio.youtube.com/video/${encodeURIComponent(job.youtube_video_id)}/edit`}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="inline-flex items-center rounded-xl bg-accent px-3.5 py-1.5 text-xs font-semibold text-white transition hover:bg-accent-hover"
                  >
                    Edit in YouTube Studio
                  </a>
                  <a
                    href={`https://youtu.be/${encodeURIComponent(job.youtube_video_id)}`}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="inline-flex items-center rounded-xl border border-border-strong bg-elevated px-3.5 py-1.5 text-xs font-semibold text-ink transition hover:bg-border"
                  >
                    Watch Unlisted
                  </a>
                  <button
                    type="button"
                    disabled={isArchiving}
                    onClick={() => void handleSetJobArchived(job.id, !job.archived)}
                    className="ml-auto inline-flex items-center rounded-xl border border-border bg-bg px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
                  >
                    {archivingJobIDs.has(job.id)
                      ? job.archived
                        ? "Restoring…"
                        : "Archiving…"
                      : job.archived
                        ? "Unarchive"
                        : "Archive"}
                  </button>
                </div>
              ) : null}

              {job.status === "failed" ? (
                <div className="mt-3 space-y-2.5">
                  <div className="rounded-xl border border-danger/30 bg-danger/10 px-3 py-2 text-xs text-red-200">
                    {job.error_message || "Upload failed."}
                  </div>
                  {needsReauth || isVideoTooLong || job.can_retry ? (
                    <div className="flex flex-wrap gap-2">
                      {isVideoTooLong ? (
                        <a
                          href="https://www.youtube.com/verify"
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center rounded-xl border border-warn/40 bg-warn/15 px-3.5 py-1.5 text-xs font-semibold text-amber-100 transition hover:bg-warn/25"
                        >
                          Verify YouTube Account →
                        </a>
                      ) : null}
                      {needsReauth ? (
                        <a
                          href={connectHref}
                          className="inline-flex items-center rounded-xl bg-accent px-3.5 py-1.5 text-xs font-semibold text-white transition hover:bg-accent-hover"
                        >
                          Connect YouTube to Upload
                        </a>
                      ) : null}
                      {job.can_retry ? (
                        <button
                          type="button"
                          disabled={isRetrying}
                          onClick={() => void handleRetryJob(job.id)}
                          className="inline-flex items-center rounded-xl border border-border-strong bg-elevated px-3.5 py-1.5 text-xs font-semibold text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-50"
                        >
                          {isRetrying ? "Retrying…" : "Retry Upload"}
                        </button>
                      ) : null}
                    </div>
                  ) : null}
                </div>
              ) : null}
            </article>
          );
        };

        return (
          <section ref={uploadsSectionRef} className="space-y-3">
            <div className="flex items-center justify-between gap-3">
              <h2 className="text-base font-semibold text-ink">Your YouTube Uploads</h2>
              {archivableCount > 0 ? (
                <button
                  type="button"
                  disabled={archivingAllJobs}
                  onClick={() => void handleArchiveAllJobs()}
                  className="rounded-xl border border-border bg-bg px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {archivingAllJobs ? "Archiving…" : "Archive All"}
                </button>
              ) : null}
            </div>

            {activeJobs.length > 0 ? (
              <div className="space-y-3">{activeJobs.map((job) => renderJobCard(job))}</div>
            ) : null}

            {archivedJobs.length > 0 ? (
              <div className="pt-1">
                <button
                  type="button"
                  aria-expanded={showArchivedJobs}
                  onClick={() => setShowArchivedJobs((prev) => !prev)}
                  className="inline-flex items-center gap-2 rounded-xl border border-border bg-surface/60 px-3.5 py-2 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
                >
                  <svg
                    viewBox="0 0 20 20"
                    fill="currentColor"
                    aria-hidden="true"
                    className={`h-4 w-4 transition-transform ${showArchivedJobs ? "rotate-90" : ""}`}
                  >
                    <path
                      fillRule="evenodd"
                      d="M7.21 14.77a.75.75 0 0 1 .02-1.06L11.168 10 7.23 6.29a.75.75 0 1 1 1.04-1.08l4.5 4.25a.75.75 0 0 1 0 1.08l-4.5 4.25a.75.75 0 0 1-1.06-.02Z"
                      clipRule="evenodd"
                    />
                  </svg>
                  <span>Archived ({archivedJobs.length})</span>
                </button>

                {showArchivedJobs ? (
                  <div className="mt-3 space-y-3">
                    {archivedJobs.map((job) => renderJobCard(job, true))}
                  </div>
                ) : null}
              </div>
            ) : null}
          </section>
        );
      })() : null}

      {confirmDialog}
    </div>
  );
}
