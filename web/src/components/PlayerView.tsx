import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { APIError, type ArcadeAPI } from "../lib/api";
import {
  arcadeLoginURL,
  formatBytes,
  formatDuration,
  formatRecordedAt,
  formatRelativeTime,
} from "../lib/hub";
import type { CabView, JobItem, ReplayItem } from "../types";

export interface PlayerViewProps {
  api: ArcadeAPI;
  slug: string;
  cabs: CabView[];
  jobs: JobItem[];
  youtubeConnected: boolean;
  needsReconnect?: boolean;
  onJobsUpdated: (updater: JobItem[] | ((prev: JobItem[]) => JobItem[])) => void;
  onCabsUpdated?: (updater: (prev: CabView[]) => CabView[]) => void;
  onNeedsReconnect: () => void;
  onAlert: (msg: string) => void;
}

const TRIGGER_POLL_INTERVAL_MS = 750;
const TRIGGER_TIMEOUT_MS = 90_000;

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

function upsertJob(list: JobItem[], next: JobItem): JobItem[] {
  const idx = list.findIndex((j) => j.id === next.id);
  if (idx === -1) return [next, ...list];
  const copy = list.slice();
  copy[idx] = next;
  return copy;
}

function jobBadge(job: JobItem): { label: string; className: string } {
  switch (job.status) {
    case "queued":
      return {
        label: "Queued",
        className: "border-border-strong bg-elevated text-muted",
      };
    case "trimming":
      return {
        label: "Trimming",
        className: "border-warn/35 bg-warn/15 text-amber-200",
      };
    case "uploading": {
      const pct =
        job.bytes_total > 0
          ? ` ${Math.min(99, Math.round((job.bytes_uploaded / job.bytes_total) * 100))}%`
          : "";
      return {
        label: `Uploading${pct}`,
        className: "border-accent/40 bg-accent/15 text-indigo-200",
      };
    }
    case "done":
      return {
        label: "Unlisted ✓",
        className: "border-ok/35 bg-ok/15 text-emerald-200",
      };
    case "failed":
      return {
        label: "Failed",
        className: "border-danger/35 bg-danger/15 text-red-200",
      };
    default:
      return {
        label: job.status,
        className: "border-border-strong bg-elevated text-muted",
      };
  }
}

function cabStatusDisplay(cab: CabView): {
  label: string;
  pillClass: string;
  dotClass: string;
} {
  if (!cab.online) {
    return {
      label: "Cab Offline · Showing synced replays",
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
  if (!cab.replay_buffer_active) {
    return {
      label: "Cab Online · OBS Replay Buffer OFF",
      pillClass: "border-warn/35 bg-warn/12 text-amber-200",
      dotClass: "bg-warn",
    };
  }
  return {
    label: "Cab Online · OBS Replay Buffer Ready",
    pillClass: "border-ok/35 bg-ok/12 text-emerald-200",
    dotClass: "bg-ok animate-pulse-dot",
  };
}

interface ReplayCardProps {
  slug: string;
  cabID: string;
  replay: ReplayItem;
  busy: boolean;
  uploadDisabled: boolean;
  onUpload: (cabID: string, replayID: string) => void;
  /** Optional slot for future in-browser trim controls. */
  extraActions?: React.ReactNode;
}

function ReplayCard({
  slug,
  cabID,
  replay,
  busy,
  uploadDisabled,
  onUpload,
  extraActions,
}: ReplayCardProps) {
  const [playing, setPlaying] = useState(false);

  const fallbackBase = `/api/arcades/${encodeURIComponent(slug)}/cabs/${encodeURIComponent(cabID)}/replays/${encodeURIComponent(replay.id)}`;
  const thumbSrc = replay.thumb_url || `${fallbackBase}/thumb`;
  const timelapseSrc = replay.timelapse_url || `${fallbackBase}/timelapse`;

  return (
    <article className="overflow-hidden rounded-2xl border border-border bg-surface shadow-lg shadow-black/25 transition hover:border-border-strong">
      <div className="relative aspect-video w-full overflow-hidden bg-black/70">
        {playing && replay.has_timelapse ? (
          <video
            className="h-full w-full bg-black object-contain"
            src={timelapseSrc}
            poster={replay.has_thumb ? thumbSrc : undefined}
            controls
            playsInline
            muted
            loop
            autoPlay
            preload="auto"
          />
        ) : replay.has_timelapse ? (
          <button
            type="button"
            onClick={() => setPlaying(true)}
            aria-label={`Play 5-minute time-lapse from ${formatRecordedAt(replay.recorded_at)}`}
            className="group relative block h-full w-full text-left focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
          >
            {replay.has_thumb ? (
              <img
                src={thumbSrc}
                alt="Replay thumbnail"
                loading="lazy"
                className="h-full w-full object-cover transition duration-300 group-hover:scale-[1.02]"
              />
            ) : (
              <div className="flex h-full w-full items-center justify-center px-4 text-center text-sm text-muted">
                Tap to play 5-min time-lapse
              </div>
            )}
            <div className="absolute inset-0 flex items-center justify-center bg-black/25 transition group-hover:bg-black/35">
              <div className="flex h-12 w-12 items-center justify-center rounded-full border border-white/30 bg-black/60 shadow-lg backdrop-blur-xs transition group-hover:scale-105 group-hover:bg-accent/85">
                <svg viewBox="0 0 24 24" width="22" height="22" aria-hidden="true">
                  <polygon points="6,4 20,12 6,20" fill="#ffffff" />
                </svg>
              </div>
            </div>
            <span className="pointer-events-none absolute top-2.5 left-2.5 rounded-md border border-white/15 bg-black/70 px-2 py-0.5 text-[11px] font-medium text-ink backdrop-blur-xs">
              5-min time-lapse
            </span>
            {replay.duration_sec > 0 ? (
              <span className="pointer-events-none absolute right-2.5 bottom-2.5 rounded-md bg-black/75 px-2 py-0.5 font-mono text-[11px] font-medium text-ink">
                {formatDuration(replay.duration_sec)}
              </span>
            ) : null}
          </button>
        ) : (
          <div className="relative h-full w-full">
            {replay.has_thumb ? (
              <img
                src={thumbSrc}
                alt="Replay thumbnail"
                loading="lazy"
                className="h-full w-full object-cover"
              />
            ) : (
              <div className="flex h-full w-full items-center justify-center text-sm text-muted">
                Saved replay
              </div>
            )}
            {replay.duration_sec > 0 ? (
              <span className="pointer-events-none absolute right-2.5 bottom-2.5 rounded-md bg-black/75 px-2 py-0.5 font-mono text-[11px] font-medium text-ink">
                {formatDuration(replay.duration_sec)}
              </span>
            ) : null}
          </div>
        )}
      </div>

      <div className="flex flex-col gap-3 p-4">
        <div className="min-w-0">
          <div className="truncate text-sm font-semibold text-ink">
            {formatRecordedAt(replay.recorded_at)}
          </div>
          <div className="mt-0.5 text-xs text-muted">
            {formatRelativeTime(replay.recorded_at)} · {formatBytes(replay.size_bytes)}
          </div>
        </div>

        <div className="flex flex-col gap-2">
          <button
            type="button"
            disabled={uploadDisabled || busy}
            onClick={() => onUpload(cabID, replay.id)}
            className="w-full rounded-xl bg-accent px-4 py-2.5 text-sm font-semibold text-white shadow-sm transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-50"
          >
            {busy ? "Queueing Upload…" : "Upload to YouTube"}
          </button>
          {extraActions}
        </div>
      </div>
    </article>
  );
}

export function PlayerView({
  api,
  slug,
  cabs,
  jobs,
  youtubeConnected,
  needsReconnect = false,
  onJobsUpdated,
  onCabsUpdated,
  onNeedsReconnect,
  onAlert,
}: PlayerViewProps) {
  const [selectedCabID, setSelectedCabID] = useState<string>(() => {
    const saved = readStoredCabID(slug);
    if (saved && cabs.some((c) => c.id === saved)) return saved;
    return cabs[0]?.id || "";
  });
  const [replays, setReplays] = useState<ReplayItem[]>([]);
  const [loadingReplays, setLoadingReplays] = useState(false);
  const [triggerBusy, setTriggerBusy] = useState(false);
  const [triggerStatus, setTriggerStatus] = useState<{
    kind: "pending" | "ok";
    message: string;
  } | null>(null);
  const [uploadingIDs, setUploadingIDs] = useState<Set<string>>(() => new Set());
  const [retryingIDs, setRetryingIDs] = useState<Set<string>>(() => new Set());

  const mountedRef = useRef(true);
  const replayReqSeqRef = useRef(0);
  const uploadsSectionRef = useRef<HTMLElement | null>(null);
  const triggerResetTimerRef = useRef<number | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (triggerResetTimerRef.current !== null) {
        window.clearTimeout(triggerResetTimerRef.current);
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

  const sortedJobs = useMemo(
    () =>
      jobs
        .slice()
        .sort((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime()),
    [jobs],
  );

  const loadReplays = useCallback(
    async (cabID: string) => {
      if (!cabID) return;
      const reqID = ++replayReqSeqRef.current;
      setLoadingReplays(true);
      try {
        const data = await api.getReplays(cabID);
        if (!mountedRef.current || reqID !== replayReqSeqRef.current) return;
        setReplays(data.replays || []);
        if (data.cab && onCabsUpdated) {
          onCabsUpdated((prev) => prev.map((c) => (c.id === data.cab.id ? data.cab : c)));
        }
      } catch (err) {
        if (!mountedRef.current || reqID !== replayReqSeqRef.current) return;
        onAlert(err instanceof Error ? err.message : "Could not load replays.");
      } finally {
        if (mountedRef.current && reqID === replayReqSeqRef.current) {
          setLoadingReplays(false);
        }
      }
    },
    [api, onAlert, onCabsUpdated],
  );

  useEffect(() => {
    if (!selectedCab?.id) {
      setReplays([]);
      return;
    }
    void loadReplays(selectedCab.id);
  }, [selectedCab?.id, loadReplays]);

  const handleCabChange = (cabID: string) => {
    if (triggerResetTimerRef.current !== null) {
      window.clearTimeout(triggerResetTimerRef.current);
      triggerResetTimerRef.current = null;
    }
    setTriggerStatus(null);
    setSelectedCabID(cabID);
    writeStoredCabID(slug, cabID);
  };

  const handleTriggerSave = async () => {
    if (!selectedCab || triggerBusy) return;
    if (triggerResetTimerRef.current !== null) {
      window.clearTimeout(triggerResetTimerRef.current);
      triggerResetTimerRef.current = null;
    }
    onAlert("");
    setTriggerBusy(true);
    setTriggerStatus({ kind: "pending", message: "Sending save command…" });
    try {
      const { command } = await api.triggerSave(selectedCab.id);
      if (!command?.id) {
        setTriggerStatus(null);
        return;
      }

      if (mountedRef.current) {
        setTriggerStatus({
          kind: "pending",
          message: command.status_detail || "Queued — waiting for cab daemon…",
        });
      }

      const deadline = Date.now() + TRIGGER_TIMEOUT_MS;
      let finished = false;
      let transientErrors = 0;
      while (mountedRef.current && Date.now() < deadline) {
        await sleep(TRIGGER_POLL_INTERVAL_MS);
        if (!mountedRef.current) return;
        let updated;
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
          setTriggerStatus({
            kind: "pending",
            message:
              updated.status_detail ||
              (updated.status === "running"
                ? "Cab daemon is saving replay…"
                : "Queued — waiting for cab daemon…"),
          });
          continue;
        }
        if (updated.status === "done") {
          finished = true;
          setTriggerStatus({
            kind: "ok",
            message: updated.status_detail || "Replay saved & synced!",
          });
          triggerResetTimerRef.current = window.setTimeout(() => {
            if (mountedRef.current) setTriggerStatus(null);
          }, 8000);
          await loadReplays(selectedCab.id);
          break;
        }
        if (updated.status === "failed") {
          finished = true;
          setTriggerStatus(null);
          onAlert(updated.error_message || "Cab failed to save replay.");
          break;
        }
      }
      if (!finished && mountedRef.current) {
        setTriggerStatus(null);
        onAlert("Timed out waiting for cab to save the replay.");
      }
    } catch (err) {
      if (mountedRef.current) {
        setTriggerStatus(null);
        onAlert(err instanceof Error ? err.message : "Could not trigger replay save.");
      }
    } finally {
      if (mountedRef.current) setTriggerBusy(false);
    }
  };

  const handleUploadReplay = async (cabID: string, replayID: string) => {
    onAlert("");
    setUploadingIDs((prev) => new Set(prev).add(replayID));
    try {
      const { job } = await api.uploadReplay(cabID, replayID);
      if (!mountedRef.current) return;
      if (job) {
        onJobsUpdated((prev) => upsertJob(prev, job));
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
      onAlert(err instanceof Error ? err.message : "Failed to queue upload.");
    } finally {
      if (mountedRef.current) {
        setUploadingIDs((prev) => {
          const next = new Set(prev);
          next.delete(replayID);
          return next;
        });
      }
    }
  };

  const handleRetryJob = async (jobID: string) => {
    onAlert("");
    setRetryingIDs((prev) => new Set(prev).add(jobID));
    try {
      const { job } = await api.retryJob(jobID);
      if (!mountedRef.current) return;
      if (job) {
        onJobsUpdated((prev) => upsertJob(prev, job));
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
        setRetryingIDs((prev) => {
          const next = new Set(prev);
          next.delete(jobID);
          return next;
        });
      }
    }
  };

  if (!selectedCab) return null;

  const status = cabStatusDisplay(selectedCab);
  const canTriggerNow =
    selectedCab.online &&
    selectedCab.obs_connected &&
    selectedCab.replay_buffer_active &&
    !triggerBusy;
  const connectYouTubeRequired = !youtubeConnected || needsReconnect;
  const connectHref = arcadeLoginURL(slug, `/${encodeURIComponent(slug)}`, "youtube");

  return (
    <div className="space-y-6">
      {/* YouTube connection CTA banner */}
      {connectYouTubeRequired ? (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-warn/35 bg-warn/10 px-4 py-3.5 text-sm text-amber-200">
          <span>
            {needsReconnect
              ? "Your Google YouTube upload permission needs to be refreshed before uploading."
              : "Connect your YouTube channel once to upload replays as unlisted videos."}
          </span>
          <a
            href={connectHref}
            className="shrink-0 rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white shadow-sm transition hover:bg-accent-hover"
          >
            Connect YouTube to Upload
          </a>
        </div>
      ) : null}

      {/* Cab selector & live status */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        {cabs.length > 1 ? (
          <select
            aria-label="Select cab"
            value={selectedCab.id}
            onChange={(e) => handleCabChange(e.target.value)}
            className="rounded-xl border border-border bg-surface px-3.5 py-2 text-sm font-medium text-ink shadow-sm focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
          >
            {cabs.map((c) => (
              <option key={c.id} value={c.id}>
                {c.name}
              </option>
            ))}
          </select>
        ) : null}

        <div
          role="status"
          className={`inline-flex items-center gap-2 rounded-full border px-3.5 py-1.5 text-xs font-medium ${status.pillClass}`}
        >
          <span className={`h-2 w-2 rounded-full ${status.dotClass}`} aria-hidden="true" />
          <span>{status.label}</span>
        </div>
      </div>

      {/* Gated remote trigger */}
      {selectedCab.can_trigger ? (
        <div className="space-y-2.5">
          <button
            type="button"
            disabled={!canTriggerNow}
            onClick={() => void handleTriggerSave()}
            className="flex w-full flex-col items-center justify-center rounded-2xl border border-indigo-400/35 bg-gradient-to-r from-indigo-600 to-indigo-500 px-5 py-4 text-center text-white shadow-lg shadow-indigo-950/50 transition hover:from-indigo-500 hover:to-indigo-400 disabled:cursor-not-allowed disabled:border-border disabled:from-surface disabled:to-surface disabled:text-muted disabled:shadow-none"
          >
            <span className="text-base font-bold">
              {triggerBusy ? "Saving Replay on Cab…" : "Save Replay Now"}
            </span>
            <span
              className={`mt-0.5 text-xs ${
                canTriggerNow || triggerBusy ? "text-indigo-100/85" : "text-subtle"
              }`}
            >
              {triggerBusy
                ? triggerStatus?.message || "Waiting for OBS + 5-min time-lapse generation"
                : canTriggerNow
                  ? `Triggers OBS Replay Buffer on ${selectedCab.name}`
                  : "Waiting for cab daemon & OBS Replay Buffer"}
            </span>
          </button>
          {triggerStatus ? (
            <div
              role="status"
              className={`flex items-center gap-2 rounded-xl border px-3.5 py-2 text-xs ${
                triggerStatus.kind === "ok"
                  ? "border-ok/35 bg-ok/10 text-emerald-200"
                  : "border-accent/35 bg-accent/10 text-indigo-200"
              }`}
            >
              {triggerStatus.kind === "pending" ? (
                <span className="h-2 w-2 shrink-0 animate-pulse rounded-full bg-indigo-400" aria-hidden="true" />
              ) : null}
              <span>{triggerStatus.kind === "ok" ? `✓ ${triggerStatus.message}` : triggerStatus.message}</span>
            </div>
          ) : null}
        </div>
      ) : null}

      {/* Recent uploads */}
      {sortedJobs.length > 0 ? (
        <section ref={uploadsSectionRef} className="space-y-3">
          <h2 className="text-base font-semibold text-ink">Your Recent Uploads</h2>
          <div className="space-y-3">
            {sortedJobs.map((job) => {
              const badge = jobBadge(job);
              const isActive =
                job.status === "queued" ||
                job.status === "trimming" ||
                job.status === "uploading";
              const pct =
                job.bytes_total > 0
                  ? Math.min(100, Math.round((job.bytes_uploaded / job.bytes_total) * 100))
                  : 0;
              const metaParts = [
                job.cab_name || "",
                job.duration_sec > 0 ? formatDuration(job.duration_sec) : "",
                job.trimmed ? "start-trimmed" : "",
                job.bytes_total > 0 ? formatBytes(job.bytes_total) : "",
              ].filter(Boolean);
              const needsReauth =
                job.error_code === "reauth_required" ||
                job.error_code === "youtube_not_connected" ||
                job.error_code === "authError" ||
                job.error_code === "forbidden";
              const isRetrying = retryingIDs.has(job.id);

              return (
                <article
                  key={job.id}
                  className="rounded-2xl border border-border bg-surface p-4 shadow-md shadow-black/20"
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
                    <div className="mt-3 flex flex-wrap gap-2">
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
                    </div>
                  ) : null}

                  {job.status === "failed" ? (
                    <div className="mt-3 space-y-2.5">
                      <div className="rounded-xl border border-danger/30 bg-danger/10 px-3 py-2 text-xs text-red-200">
                        {job.error_message || "Upload failed."}
                      </div>
                      {needsReauth || job.can_retry ? (
                        <div className="flex flex-wrap gap-2">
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
            })}
          </div>
        </section>
      ) : null}

      {/* Saved Replays */}
      <section className="space-y-3">
        <div className="flex items-center justify-between gap-3">
          <h2 className="text-base font-semibold text-ink">Saved Replays</h2>
          <button
            type="button"
            disabled={loadingReplays}
            onClick={() => void loadReplays(selectedCab.id)}
            className="rounded-lg border border-border bg-surface px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
          >
            {loadingReplays ? "Refreshing…" : "Refresh"}
          </button>
        </div>

        {replays.length === 0 ? (
          <div className="rounded-2xl border border-border bg-surface p-6 text-center text-sm text-muted">
            {loadingReplays
              ? "Loading saved replays…"
              : `No saved replays from the last 48 hours for ${selectedCab.name}. Press the cab's replay button after your set and it will sync here automatically.`}
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            {replays.map((replay) => (
              <ReplayCard
                key={`${selectedCab.id}:${replay.id}`}
                slug={slug}
                cabID={selectedCab.id}
                replay={replay}
                busy={uploadingIDs.has(replay.id)}
                uploadDisabled={connectYouTubeRequired}
                onUpload={(cabID, replayID) => void handleUploadReplay(cabID, replayID)}
              />
            ))}
          </div>
        )}
      </section>
    </div>
  );
}
