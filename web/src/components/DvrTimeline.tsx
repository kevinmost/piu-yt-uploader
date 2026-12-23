import {
  type CSSProperties,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { formatClockTime, formatDuration, formatSpanDuration } from "../lib/hub";
import type { CabView, DVRChunkItem } from "../types";

export interface SplitBannerStatus {
  kind: "pending" | "ok" | "err";
  message: string;
}

export interface DvrTimelineProps {
  cab: CabView;
  chunks: DVRChunkItem[];
  timezone: string;
  loading: boolean;
  extracting: boolean;
  splitting: boolean;
  splitStatus: SplitBannerStatus | null;
  liveSyncSeq?: number;
  onFlushLive: () => void;
  onRefresh: () => void;
  onExtract: (payload: { startTime: string; endTime: string; title: string }) => Promise<boolean>;
}

interface ParsedChunk {
  chunk: DVRChunkItem;
  startMs: number;
  endMs: number;
}

const MIN_CLIP_MS = 5_000;
const NUDGE_MS = 5_000;
const DEFAULT_SELECTION_MS = 5 * 60_000;
const YOUTUBE_UNVERIFIED_LIMIT_SEC = 895; // 14:55

const PRESETS: { label: string; ms: number }[] = [
  { label: "Last 2m", ms: 2 * 60_000 },
  { label: "Last 5m", ms: 5 * 60_000 },
  { label: "Last 15m", ms: 15 * 60_000 },
  { label: "Last 30m", ms: 30 * 60_000 },
];

function parseChunks(chunks: DVRChunkItem[]): ParsedChunk[] {
  const out: ParsedChunk[] = [];
  for (const chunk of chunks) {
    const startMs = Date.parse(chunk.start_time);
    let endMs = Date.parse(chunk.end_time);
    if (Number.isNaN(startMs)) continue;
    if (Number.isNaN(endMs) || endMs <= startMs) {
      const durMs = chunk.duration_sec > 0 ? chunk.duration_sec * 1000 : 1000;
      endMs = startMs + durMs;
    }
    out.push({ chunk, startMs, endMs });
  }
  out.sort((a, b) => a.startMs - b.startMs);
  return out;
}

function findChunkMatch(
  tsMs: number,
  parsed: ParsedChunk[],
): { item: ParsedChunk; inGap: boolean; clampedMs: number } | null {
  if (parsed.length === 0) return null;

  for (const item of parsed) {
    if (tsMs >= item.startMs && tsMs <= item.endMs) {
      return { item, inGap: false, clampedMs: tsMs };
    }
  }

  let best = parsed[0];
  let bestDist = Infinity;
  let bestClamped = parsed[0].startMs;

  for (const item of parsed) {
    const clamped = tsMs < item.startMs ? item.startMs : item.endMs;
    const dist = Math.abs(tsMs - clamped);
    if (dist < bestDist) {
      bestDist = dist;
      best = item;
      bestClamped = clamped;
    }
  }

  const intervalMs = (best.chunk.sprite_interval_sec > 0 ? best.chunk.sprite_interval_sec : 5) * 1000;
  return {
    item: best,
    inGap: bestDist > intervalMs * 1.5,
    clampedMs: bestClamped,
  };
}

/**
 * Returns crisp CSS background-slicing styles for a 16:9 viewport displaying
 * the 5-second sprite tile matching wall-clock timestamp `tsMs`.
 */
export function spriteStyle(tsMs: number, chunks: DVRChunkItem[]): CSSProperties | null {
  const parsed = parseChunks(chunks);
  const match = findChunkMatch(tsMs, parsed);
  if (!match) return null;

  const { chunk } = match.item;
  const cols = chunk.sprite_cols;
  const rows = chunk.sprite_rows;
  const frames = chunk.sprite_frames;
  if (!chunk.sprite_url || cols <= 0 || rows <= 0 || frames <= 0) {
    return null;
  }

  const intervalSec = chunk.sprite_interval_sec > 0 ? chunk.sprite_interval_sec : 5;
  const offsetSec = Math.max(0, (match.clampedMs - match.item.startMs) / 1000);
  const idx = Math.max(0, Math.min(frames - 1, Math.floor(offsetSec / intervalSec)));
  const col = idx % cols;
  const row = Math.floor(idx / cols);
  const posX = cols > 1 ? (col / (cols - 1)) * 100 : 0;
  const posY = rows > 1 ? (row / (rows - 1)) * 100 : 0;
  const safeURL = chunk.sprite_url.replace(/["\\]/g, "\\$&");

  return {
    backgroundImage: `url("${safeURL}")`,
    backgroundSize: `${cols * 100}% ${rows * 100}%`,
    backgroundPosition: `${posX}% ${posY}%`,
    backgroundRepeat: "no-repeat",
  };
}

function clamp(value: number, min: number, max: number): number {
  return Math.max(min, Math.min(max, value));
}

function splitBannerClasses(kind: "pending" | "ok" | "err"): string {
  if (kind === "ok") return "border-ok/35 bg-ok/10 text-emerald-200";
  if (kind === "err") return "border-danger/35 bg-danger/10 text-red-200";
  return "border-accent/35 bg-accent/10 text-indigo-200";
}

export function DvrTimeline({
  cab,
  chunks,
  timezone,
  loading,
  extracting,
  splitting,
  splitStatus,
  liveSyncSeq = 0,
  onFlushLive,
  onRefresh,
  onExtract,
}: DvrTimelineProps) {
  const parsedChunks = useMemo(() => parseChunks(chunks), [chunks]);
  const minStartMs = parsedChunks.length > 0 ? parsedChunks[0].startMs : 0;
  const maxEndMs =
    parsedChunks.length > 0
      ? parsedChunks.reduce((max, item) => Math.max(max, item.endMs), parsedChunks[0].endMs)
      : 0;
  const spanMs = Math.max(0, maxEndMs - minStartMs);
  const minSelectionMs = Math.min(MIN_CLIP_MS, Math.max(1000, spanMs));

  const [startMs, setStartMs] = useState(0);
  const [endMs, setEndMs] = useState(0);
  const [customTitle, setCustomTitle] = useState("");
  const [activeDrag, setActiveDrag] = useState<"start" | "end" | null>(null);
  const [hoverMs, setHoverMs] = useState<number | null>(null);
  const [pinnedPreview, setPinnedPreview] = useState<"start" | "end">("end");
  const [validationError, setValidationError] = useState("");

  const initializedCabRef = useRef<string>("");
  const prevMaxEndMsRef = useRef<number>(0);
  const lastLiveSyncSeqRef = useRef<number>(liveSyncSeq);
  const trackRef = useRef<HTMLDivElement | null>(null);

  // Initialize selection to the last 5 minutes when opening a cab (or when first chunks arrive),
  // snap the end scrubber to the latest captured frame when a live sync completes (or when already
  // parked at the live edge), and clamp existing manual selection safely on other refreshes.
  useEffect(() => {
    if (parsedChunks.length === 0) {
      initializedCabRef.current = "";
      prevMaxEndMsRef.current = 0;
      lastLiveSyncSeqRef.current = liveSyncSeq;
      setStartMs(0);
      setEndMs(0);
      return;
    }

    if (initializedCabRef.current !== cab.id) {
      initializedCabRef.current = cab.id;
      prevMaxEndMsRef.current = maxEndMs;
      lastLiveSyncSeqRef.current = liveSyncSeq;
      const nextEnd = maxEndMs;
      const nextStart = Math.max(minStartMs, nextEnd - DEFAULT_SELECTION_MS);
      setStartMs(nextStart);
      setEndMs(nextEnd);
      setPinnedPreview("end");
      setCustomTitle("");
      setValidationError("");
      return;
    }

    const liveSyncTriggered = liveSyncSeq !== lastLiveSyncSeqRef.current;
    lastLiveSyncSeqRef.current = liveSyncSeq;
    const prevMaxEnd = prevMaxEndMsRef.current;
    prevMaxEndMsRef.current = maxEndMs;

    const maxValidStart = Math.max(minStartMs, maxEndMs - minSelectionMs);
    const minValidEnd = Math.min(maxEndMs, minStartMs + minSelectionMs);
    setStartMs((prev) =>
      prev === 0 ? Math.max(minStartMs, maxEndMs - DEFAULT_SELECTION_MS) : clamp(prev, minStartMs, maxValidStart),
    );
    setEndMs((prev) => {
      if (prev === 0 || liveSyncTriggered) {
        return maxEndMs;
      }
      if (prevMaxEnd > 0 && maxEndMs > prevMaxEnd && prev >= prevMaxEnd - 1000) {
        return maxEndMs;
      }
      return clamp(prev, minValidEnd, maxEndMs);
    });
    if (liveSyncTriggered) {
      setPinnedPreview("end");
    }
  }, [cab.id, liveSyncSeq, maxEndMs, minSelectionMs, minStartMs, parsedChunks.length]);

  const effectiveStartMs =
    parsedChunks.length > 0 ? clamp(startMs, minStartMs, maxEndMs) : 0;
  const effectiveEndMs =
    parsedChunks.length > 0 ? clamp(endMs, effectiveStartMs, maxEndMs) : 0;
  const selectedSec = Math.max(0, (effectiveEndMs - effectiveStartMs) / 1000);
  const exceedsUnverifiedLimit = selectedSec > YOUTUBE_UNVERIFIED_LIMIT_SEC;

  const canSplit =
    cab.online && cab.obs_connected && cab.recording_active && cab.split_supported && !splitting;

  let splitDisabledReason = "";
  if (!cab.online) splitDisabledReason = "Daemon offline";
  else if (!cab.obs_connected) splitDisabledReason = "OBS disconnected";
  else if (!cab.recording_active) splitDisabledReason = "Recording is OFF";
  else if (!cab.split_supported) splitDisabledReason = "Split not supported by OBS setup";

  const previewMode: "start" | "end" | "preview" =
    activeDrag === "start"
      ? "start"
      : activeDrag === "end"
        ? "end"
        : hoverMs !== null
          ? "preview"
          : pinnedPreview;

  const previewTsMs =
    previewMode === "start"
      ? effectiveStartMs
      : previewMode === "end"
        ? effectiveEndMs
        : (hoverMs ?? effectiveEndMs);

  const previewLabel =
    previewMode === "start" ? "Start" : previewMode === "end" ? "End" : "Preview";

  const previewMatch = useMemo(
    () => findChunkMatch(previewTsMs, parsedChunks),
    [parsedChunks, previewTsMs],
  );
  const previewSprite = useMemo(
    () => spriteStyle(previewTsMs, chunks),
    [chunks, previewTsMs],
  );
  const startSprite = useMemo(
    () => spriteStyle(effectiveStartMs, chunks),
    [chunks, effectiveStartMs],
  );
  const endSprite = useMemo(
    () => spriteStyle(effectiveEndMs, chunks),
    [chunks, effectiveEndMs],
  );

  const timeFromClientX = (clientX: number): number => {
    const el = trackRef.current;
    if (!el || spanMs <= 0) return minStartMs;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0) return minStartMs;
    const ratio = clamp((clientX - rect.left) / rect.width, 0, 1);
    return Math.round(minStartMs + ratio * spanMs);
  };

  const applyStart = (next: number) => {
    const clamped = clamp(next, minStartMs, Math.max(minStartMs, effectiveEndMs - minSelectionMs));
    setStartMs(clamped);
    setPinnedPreview("start");
    setValidationError("");
  };

  const applyEnd = (next: number) => {
    const clamped = clamp(next, Math.min(maxEndMs, effectiveStartMs + minSelectionMs), maxEndMs);
    setEndMs(clamped);
    setPinnedPreview("end");
    setValidationError("");
  };

  const handleTrackPointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (parsedChunks.length === 0 || spanMs <= 0) return;
    if (e.button !== 0 && e.pointerType === "mouse") return;
    const target = e.target as HTMLElement | null;
    const handleAttr = target?.closest("[data-handle]")?.getAttribute("data-handle");

    const ts = timeFromClientX(e.clientX);
    let chosen: "start" | "end";
    if (handleAttr === "start" || handleAttr === "end") {
      chosen = handleAttr;
    } else {
      const distStart = Math.abs(ts - effectiveStartMs);
      const distEnd = Math.abs(ts - effectiveEndMs);
      chosen = distStart <= distEnd ? "start" : "end";
      if (chosen === "start") applyStart(ts);
      else applyEnd(ts);
    }

    setActiveDrag(chosen);
    setHoverMs(null);
    e.currentTarget.setPointerCapture(e.pointerId);
  };

  const handleTrackPointerMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (parsedChunks.length === 0 || spanMs <= 0) return;
    const ts = timeFromClientX(e.clientX);
    if (activeDrag === "start") {
      applyStart(ts);
      return;
    }
    if (activeDrag === "end") {
      applyEnd(ts);
      return;
    }
    if (e.pointerType === "mouse") {
      setHoverMs(ts);
    }
  };

  const handleTrackPointerUp = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (activeDrag) {
      setActiveDrag(null);
      try {
        e.currentTarget.releasePointerCapture(e.pointerId);
      } catch {
        // Pointer capture may already be released.
      }
    }
  };

  const handleHandleKeyDown = (which: "start" | "end", e: ReactKeyboardEvent<HTMLDivElement>) => {
    const step = e.shiftKey ? 30_000 : NUDGE_MS;
    if (e.key === "ArrowLeft" || e.key === "ArrowDown") {
      e.preventDefault();
      if (which === "start") applyStart(effectiveStartMs - step);
      else applyEnd(effectiveEndMs - step);
    } else if (e.key === "ArrowRight" || e.key === "ArrowUp") {
      e.preventDefault();
      if (which === "start") applyStart(effectiveStartMs + step);
      else applyEnd(effectiveEndMs + step);
    }
  };

  const applyPreset = (durationMs: number) => {
    if (parsedChunks.length === 0) return;
    const nextEnd = maxEndMs;
    const nextStart = Math.max(minStartMs, nextEnd - durationMs);
    setStartMs(nextStart);
    setEndMs(nextEnd);
    setPinnedPreview("start");
    setValidationError("");
  };

  const handleSubmitExtract = async () => {
    setValidationError("");
    if (parsedChunks.length === 0 || effectiveEndMs <= effectiveStartMs) {
      setValidationError("Select a valid clip range before extracting.");
      return;
    }
    const ok = await onExtract({
      startTime: new Date(effectiveStartMs).toISOString(),
      endTime: new Date(effectiveEndMs).toISOString(),
      title: customTitle.trim(),
    });
    if (ok) {
      setCustomTitle("");
    }
  };

  const startPct = spanMs > 0 ? ((effectiveStartMs - minStartMs) / spanMs) * 100 : 0;
  const endPct = spanMs > 0 ? ((effectiveEndMs - minStartMs) / spanMs) * 100 : 100;
  const hoverPct = hoverMs !== null && spanMs > 0 ? ((hoverMs - minStartMs) / spanMs) * 100 : null;
  const midMs = minStartMs + spanMs / 2;

  const bufferSummary =
    cab.dvr_chunk_count > 0
      ? `${formatSpanDuration(cab.dvr_span_sec)} · ${cab.dvr_chunk_count} ${cab.dvr_chunk_count === 1 ? "chunk" : "chunks"} · ${cab.dvr_retention_hours || 6}h retention`
      : `${cab.dvr_retention_hours || 6}h rolling retention`;

  return (
    <section className="space-y-4 rounded-2xl border border-border bg-surface p-4 shadow-xl shadow-black/25 sm:p-5">
      {/* Header row */}
      <div className="flex flex-wrap items-center justify-between gap-2.5">
        <div className="min-w-0">
          <h2 className="text-base font-semibold text-ink">DVR Timeline · {cab.name}</h2>
          <p className="mt-0.5 text-xs text-muted">{bufferSummary}</p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            disabled={!canSplit}
            title={splitDisabledReason || "Split the active OBS recording so your last set appears immediately"}
            onClick={onFlushLive}
            className="inline-flex items-center gap-1.5 rounded-xl border border-indigo-400/35 bg-indigo-500/15 px-3 py-1.5 text-xs font-semibold text-indigo-100 transition hover:bg-indigo-500/25 disabled:cursor-not-allowed disabled:border-border disabled:bg-elevated disabled:text-subtle"
          >
            {splitting ? (
              <span className="h-2 w-2 animate-pulse rounded-full bg-indigo-300" aria-hidden="true" />
            ) : null}
            <span>{splitting ? "Flushing Live…" : "Flush Live Now"}</span>
          </button>

          <button
            type="button"
            disabled={loading}
            onClick={onRefresh}
            className="rounded-xl border border-border bg-bg px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
          >
            {loading ? "Refreshing…" : "Refresh"}
          </button>
        </div>
      </div>

      {/* Live recording error banner */}
      {cab.recording_error ? (
        <div
          role="alert"
          className="rounded-xl border border-warn/40 bg-warn/12 px-3.5 py-2.5 text-xs leading-relaxed text-amber-200"
        >
          <strong className="font-semibold">Cabinet recording warning:</strong> {cab.recording_error}
        </div>
      ) : null}

      {/* Flush Live Now live status banner */}
      {splitStatus ? (
        <div
          role="status"
          className={`flex items-center gap-2 rounded-xl border px-3.5 py-2 text-xs ${splitBannerClasses(splitStatus.kind)}`}
        >
          {splitStatus.kind === "pending" ? (
            <span
              className="h-2 w-2 shrink-0 animate-pulse-dot rounded-full bg-indigo-400"
              aria-hidden="true"
            />
          ) : null}
          <span>{splitStatus.message}</span>
        </div>
      ) : null}

      {parsedChunks.length === 0 ? (
        <div className="rounded-2xl border border-dashed border-border-strong bg-bg/60 px-5 py-10 text-center">
          <div className="text-sm font-semibold text-ink">
            {loading ? "Loading DVR timeline…" : "No completed DVR chunks synced yet"}
          </div>
          <p className="mx-auto mt-1.5 max-w-md text-xs leading-relaxed text-muted">
            {loading
              ? "Fetching 5-second sprite sheets from the cabinet."
              : "OBS splits recordings automatically on its schedule. Just finished a set? Tap Flush Live Now to finalize the active chunk right away."}
          </p>
          <div className="mt-4 flex flex-wrap items-center justify-center gap-2">
            <button
              type="button"
              disabled={!canSplit}
              title={splitDisabledReason || "Split the active OBS recording immediately"}
              onClick={onFlushLive}
              className="inline-flex items-center gap-2 rounded-xl bg-accent px-4 py-2 text-xs font-semibold text-white shadow-sm transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:bg-elevated disabled:text-subtle"
            >
              {splitting ? (
                <span className="h-2 w-2 animate-pulse rounded-full bg-white" aria-hidden="true" />
              ) : null}
              <span>{splitting ? "Flushing Live…" : "Flush Live Now"}</span>
            </button>
            {splitDisabledReason && !splitting ? (
              <span className="text-xs text-subtle">{splitDisabledReason}</span>
            ) : null}
          </div>
        </div>
      ) : (
        <div className="space-y-4">
          {/* Large 16:9 sprite preview viewport */}
          <div className="overflow-hidden rounded-2xl border border-border-strong bg-black shadow-inner">
            <div className="relative aspect-video w-full overflow-hidden bg-black">
              {previewSprite ? (
                <div
                  role="img"
                  aria-label={`${previewLabel} frame at ${formatClockTime(previewTsMs, timezone, true)}`}
                  className="h-full w-full"
                  style={previewSprite}
                />
              ) : (
                <div className="flex h-full w-full items-center justify-center px-4 text-center text-xs text-muted">
                  Sprite preview unavailable for this timestamp
                </div>
              )}

              <div className="pointer-events-none absolute top-2.5 left-2.5 flex flex-wrap items-center gap-1.5">
                <span
                  className={`rounded-md border px-2 py-0.5 text-[11px] font-semibold backdrop-blur-xs ${
                    previewMode === "start"
                      ? "border-indigo-400/50 bg-indigo-950/80 text-indigo-100"
                      : previewMode === "end"
                        ? "border-emerald-400/50 bg-emerald-950/80 text-emerald-100"
                        : "border-white/20 bg-black/75 text-ink"
                  }`}
                >
                  {previewLabel}
                </span>
                {previewMatch?.inGap ? (
                  <span className="rounded-md border border-warn/45 bg-black/80 px-2 py-0.5 text-[11px] font-medium text-amber-200 backdrop-blur-xs">
                    Nearest frame (gap)
                  </span>
                ) : null}
              </div>

              <div className="pointer-events-none absolute right-2.5 bottom-2.5 rounded-md bg-black/80 px-2.5 py-1 font-mono text-xs font-semibold text-ink backdrop-blur-xs">
                {formatClockTime(previewTsMs, timezone, true)}
              </div>
            </div>
          </div>

          {/* Quick Start/End thumbnail focus toggle */}
          <div className="grid grid-cols-2 gap-2.5">
            <button
              type="button"
              onClick={() => {
                setHoverMs(null);
                setPinnedPreview("start");
              }}
              className={`flex items-center gap-2.5 rounded-xl border p-2 text-left transition ${
                previewMode === "start"
                  ? "border-indigo-400/70 bg-indigo-500/12"
                  : "border-border bg-bg/60 hover:border-border-strong"
              }`}
            >
              <div
                className="aspect-video w-16 shrink-0 overflow-hidden rounded-md border border-white/10 bg-black sm:w-20"
                style={startSprite || undefined}
              />
              <div className="min-w-0">
                <div className="text-[11px] font-semibold uppercase tracking-wide text-indigo-300">
                  Start
                </div>
                <div className="truncate font-mono text-xs font-medium text-ink">
                  {formatClockTime(effectiveStartMs, timezone, true)}
                </div>
              </div>
            </button>

            <button
              type="button"
              onClick={() => {
                setHoverMs(null);
                setPinnedPreview("end");
              }}
              className={`flex items-center gap-2.5 rounded-xl border p-2 text-left transition ${
                previewMode === "end"
                  ? "border-emerald-400/70 bg-emerald-500/12"
                  : "border-border bg-bg/60 hover:border-border-strong"
              }`}
            >
              <div
                className="aspect-video w-16 shrink-0 overflow-hidden rounded-md border border-white/10 bg-black sm:w-20"
                style={endSprite || undefined}
              />
              <div className="min-w-0">
                <div className="text-[11px] font-semibold uppercase tracking-wide text-emerald-300">
                  End
                </div>
                <div className="truncate font-mono text-xs font-medium text-ink">
                  {formatClockTime(effectiveEndMs, timezone, true)}
                </div>
              </div>
            </button>
          </div>

          {/* Interactive dual-range timeline bar */}
          <div className="space-y-1.5 pt-1">
            <div
              ref={trackRef}
              role="group"
              aria-label="DVR timeline range selector"
              onPointerDown={handleTrackPointerDown}
              onPointerMove={handleTrackPointerMove}
              onPointerUp={handleTrackPointerUp}
              onPointerCancel={handleTrackPointerUp}
              onPointerLeave={() => {
                if (!activeDrag) setHoverMs(null);
              }}
              className="relative h-12 touch-none select-none rounded-xl border border-border-strong bg-bg px-0 py-1.5 cursor-crosshair"
            >
              {/* Chunk coverage segments */}
              <div className="pointer-events-none absolute inset-x-0 top-2 bottom-2 overflow-hidden rounded-lg">
                {parsedChunks.map((item) => {
                  const left = spanMs > 0 ? ((item.startMs - minStartMs) / spanMs) * 100 : 0;
                  const width =
                    spanMs > 0 ? Math.max(0.35, ((item.endMs - item.startMs) / spanMs) * 100) : 100;
                  return (
                    <div
                      key={item.chunk.id}
                      className="absolute inset-y-0 border-r border-bg/70 bg-elevated/95"
                      style={{ left: `${left}%`, width: `${width}%` }}
                    />
                  );
                })}
              </div>

              {/* Selected range highlight */}
              <div
                className="pointer-events-none absolute top-1.5 bottom-1.5 border-y-2 border-indigo-400/90 bg-indigo-500/25"
                style={{
                  left: `${startPct}%`,
                  width: `${Math.max(0.5, endPct - startPct)}%`,
                }}
              />

              {/* Hover scrub cursor */}
              {hoverPct !== null && !activeDrag ? (
                <div
                  className="pointer-events-none absolute inset-y-0 w-0.5 bg-white/75"
                  style={{ left: `${hoverPct}%` }}
                />
              ) : null}

              {/* Start handle */}
              <div
                role="slider"
                tabIndex={0}
                data-handle="start"
                aria-label="Clip start time"
                aria-valuemin={minStartMs}
                aria-valuemax={Math.max(minStartMs, effectiveEndMs - minSelectionMs)}
                aria-valuenow={effectiveStartMs}
                aria-valuetext={formatClockTime(effectiveStartMs, timezone, true)}
                onKeyDown={(e) => handleHandleKeyDown("start", e)}
                style={{ left: `${startPct}%` }}
                className="absolute top-0 bottom-0 z-10 flex w-6 -translate-x-1/2 items-center justify-center cursor-ew-resize focus:outline-none group"
              >
                <span className="flex h-full w-2.5 items-center justify-center rounded-full border border-white/80 bg-indigo-500 shadow-md shadow-black/50 transition group-focus-visible:ring-2 group-focus-visible:ring-white">
                  <span className="h-4 w-0.5 rounded-full bg-white/80" aria-hidden="true" />
                </span>
              </div>

              {/* End handle */}
              <div
                role="slider"
                tabIndex={0}
                data-handle="end"
                aria-label="Clip end time"
                aria-valuemin={Math.min(maxEndMs, effectiveStartMs + minSelectionMs)}
                aria-valuemax={maxEndMs}
                aria-valuenow={effectiveEndMs}
                aria-valuetext={formatClockTime(effectiveEndMs, timezone, true)}
                onKeyDown={(e) => handleHandleKeyDown("end", e)}
                style={{ left: `${endPct}%` }}
                className="absolute top-0 bottom-0 z-10 flex w-6 -translate-x-1/2 items-center justify-center cursor-ew-resize focus:outline-none group"
              >
                <span className="flex h-full w-2.5 items-center justify-center rounded-full border border-white/80 bg-emerald-500 shadow-md shadow-black/50 transition group-focus-visible:ring-2 group-focus-visible:ring-white">
                  <span className="h-4 w-0.5 rounded-full bg-white/80" aria-hidden="true" />
                </span>
              </div>
            </div>

            {/* Time axis ticks */}
            <div className="flex items-center justify-between font-mono text-[11px] text-subtle">
              <span>{formatClockTime(minStartMs, timezone, false)}</span>
              <span>{formatClockTime(midMs, timezone, false)}</span>
              <span>{formatClockTime(maxEndMs, timezone, false)}</span>
            </div>
          </div>

          {/* Fine -5s / +5s nudge controls & selected duration badge */}
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border bg-bg/60 p-3">
            <div className="flex items-center gap-1.5">
              <span className="mr-1 text-[11px] font-semibold uppercase tracking-wide text-indigo-300">
                Start
              </span>
              <button
                type="button"
                disabled={effectiveStartMs <= minStartMs}
                onClick={() => applyStart(effectiveStartMs - NUDGE_MS)}
                className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1 font-mono text-xs font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-40"
              >
                -5s
              </button>
              <button
                type="button"
                disabled={effectiveStartMs >= effectiveEndMs - minSelectionMs}
                onClick={() => applyStart(effectiveStartMs + NUDGE_MS)}
                className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1 font-mono text-xs font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-40"
              >
                +5s
              </button>
            </div>

            <span className="rounded-full border border-indigo-400/35 bg-indigo-500/15 px-3 py-1 font-mono text-xs font-semibold text-indigo-100">
              Selected: {formatDuration(selectedSec) || "0:00"}
            </span>

            <div className="flex items-center gap-1.5">
              <span className="mr-1 text-[11px] font-semibold uppercase tracking-wide text-emerald-300">
                End
              </span>
              <button
                type="button"
                disabled={effectiveEndMs <= effectiveStartMs + minSelectionMs}
                onClick={() => applyEnd(effectiveEndMs - NUDGE_MS)}
                className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1 font-mono text-xs font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-40"
              >
                -5s
              </button>
              <button
                type="button"
                disabled={effectiveEndMs >= maxEndMs}
                onClick={() => applyEnd(effectiveEndMs + NUDGE_MS)}
                className="rounded-lg border border-border-strong bg-elevated px-2.5 py-1 font-mono text-xs font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-40"
              >
                +5s
              </button>
            </div>
          </div>

          {/* Quick presets */}
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-[11px] font-medium uppercase tracking-wide text-subtle">
              Quick select
            </span>
            {PRESETS.map((preset) => (
              <button
                key={preset.label}
                type="button"
                onClick={() => applyPreset(preset.ms)}
                className="rounded-lg border border-border bg-elevated px-2.5 py-1 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
              >
                {preset.label}
              </button>
            ))}
          </div>

          {/* Amber warning over 14:55 */}
          {exceedsUnverifiedLimit ? (
            <div
              role="status"
              className="rounded-xl border border-warn/40 bg-warn/12 px-3.5 py-2.5 text-xs leading-relaxed text-amber-200"
            >
              Clips over 15:00 require a verified YouTube account to upload to YouTube (preview
              &amp; MP4 download have no length limit).
            </div>
          ) : null}

          {validationError ? (
            <div
              role="alert"
              className="rounded-xl border border-danger/35 bg-danger/10 px-3.5 py-2 text-xs text-red-200"
            >
              {validationError}
            </div>
          ) : null}

          {/* Optional title + Extract Clip CTA */}
          <div className="flex flex-col gap-2.5 sm:flex-row sm:items-center">
            <input
              type="text"
              maxLength={100}
              value={customTitle}
              onChange={(e) => setCustomTitle(e.target.value)}
              placeholder="Optional clip title (e.g. Tournament Finals Set)"
              aria-label="Clip title"
              className="min-w-0 flex-1 rounded-xl border border-border-strong bg-bg px-3.5 py-2.5 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
            />
            <button
              type="button"
              disabled={extracting || selectedSec <= 0}
              onClick={() => void handleSubmitExtract()}
              className="inline-flex shrink-0 items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
            >
              {extracting ? "Queueing Extract…" : "Extract Clip"}
            </button>
          </div>
        </div>
      )}
    </section>
  );
}
