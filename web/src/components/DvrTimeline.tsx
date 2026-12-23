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
import type { CabView, DVRAnnotationItem, DVRChunkItem, DVRSongItem } from "../types";

export interface SplitBannerStatus {
  kind: "pending" | "ok" | "err";
  message: string;
}

export interface DvrTimelineProps {
  cab: CabView;
  chunks: DVRChunkItem[];
  annotations?: DVRAnnotationItem[];
  songs?: DVRSongItem[];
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

interface WaveformChunk {
  startMs: number;
  endMs: number;
  intervalMs: number;
  peaks: Uint8Array;
}

const MIN_CLIP_MS = 5_000;
const NUDGE_MS = 5_000;
const DEFAULT_SELECTION_MS = 15 * 60_000;
const YOUTUBE_UNVERIFIED_LIMIT_SEC = 895; // 14:55
const FILMSTRIP_TILE_W = 78;
const WAVEFORM_HEIGHT_PX = 48;

function computeAutoZoom(spanMs: number, selectionMs: number, maxZoom: number): number {
  if (spanMs <= 0 || maxZoom <= 1) return 1;
  const effectiveSelMs = Math.max(1000, selectionMs);
  const raw = spanMs / (effectiveSelMs * 2);
  return Math.max(1, Math.min(maxZoom, Math.round(raw * 4) / 4));
}
const TICK_INTERVALS_MS = [
  30_000,
  60_000,
  2 * 60_000,
  5 * 60_000,
  10 * 60_000,
  15 * 60_000,
  30 * 60_000,
  60 * 60_000,
];

function decodeWaveformBase64(b64?: string): Uint8Array | null {
  if (!b64) return null;
  try {
    const bin = window.atob(b64);
    if (bin.length === 0) return null;
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i += 1) {
      out[i] = bin.charCodeAt(i);
    }
    return out;
  } catch {
    return null;
  }
}

function pickTickIntervalMs(spanMs: number, trackWidthPx: number): number {
  if (spanMs <= 0 || trackWidthPx <= 0) return 60_000;
  const maxTicks = Math.max(2, Math.floor(trackWidthPx / 95));
  for (const candidate of TICK_INTERVALS_MS) {
    if (spanMs / candidate <= maxTicks) {
      return candidate;
    }
  }
  return TICK_INTERVALS_MS[TICK_INTERVALS_MS.length - 1];
}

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

function spriteStyleFromParsed(tsMs: number, parsed: ParsedChunk[]): CSSProperties | null {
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

function previewFrameURLFromParsed(tsMs: number, parsed: ParsedChunk[]): string | null {
  const match = findChunkMatch(tsMs, parsed);
  if (!match) return null;

  const { chunk } = match.item;
  if (!chunk.frame_url_template || !chunk.hd_frames || chunk.hd_frames <= 0) {
    return null;
  }

  const intervalSec = chunk.sprite_interval_sec > 0 ? chunk.sprite_interval_sec : 5;
  const offsetSec = Math.max(0, (match.clampedMs - match.item.startMs) / 1000);
  const idx = Math.max(0, Math.min(chunk.hd_frames - 1, Math.floor(offsetSec / intervalSec)));
  return chunk.frame_url_template.replace("{index}", String(idx));
}

/**
 * Returns crisp CSS background-slicing styles for a 16:9 viewport displaying
 * the 5-second sprite tile matching wall-clock timestamp `tsMs`.
 */
export function spriteStyle(tsMs: number, chunks: DVRChunkItem[]): CSSProperties | null {
  return spriteStyleFromParsed(tsMs, parseChunks(chunks));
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
  annotations = [],
  songs = [],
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

  const { sideLanes, mySets } = useMemo(() => {
    const formatScoreK = (score?: number): string =>
      score && score > 0 ? `${Math.round(score / 1000)}k` : "";

    type SidePlayerPill = {
      key: string;
      startMs: number;
      endMs: number;
      leftPct: number;
      widthPct: number;
      isMe: boolean;
      anyMapped: boolean;
      label: string;
    };
    type SideSongPill = {
      key: string;
      startMs: number;
      endMs: number;
      leftPct: number;
      widthPct: number;
      isMe: boolean;
      pillLabel: string;
      clipTitle: string;
      tooltip: string;
    };
    type SideLane = {
      side: 1 | 2;
      label: "P1" | "P2";
      players: SidePlayerPill[];
      songs: SideSongPill[];
    };

    const lanes: SideLane[] = [
      { side: 1, label: "P1", players: [], songs: [] },
      { side: 2, label: "P2", players: [], songs: [] },
    ];
    if (spanMs <= 0) {
      return { sideLanes: lanes, mySets: [] as SidePlayerPill[] };
    }

    const pushPlayer = (
      laneIdx: 0 | 1,
      key: string,
      rawStart: number,
      rawEnd: number,
      p: DVRAnnotationItem["players"][number],
    ) => {
      if (!Number.isFinite(rawStart) || !Number.isFinite(rawEnd)) return;
      if (rawEnd < minStartMs || rawStart > maxEndMs) return;
      const start = clamp(rawStart, minStartMs, maxEndMs);
      const end = clamp(Math.max(rawStart, rawEnd), minStartMs, maxEndMs);
      const leftPct = ((start - minStartMs) / spanMs) * 100;
      const widthPct = Math.max(0.8, ((end - start) / spanMs) * 100);
      lanes[laneIdx].players.push({
        key,
        startMs: start,
        endMs: end,
        leftPct,
        widthPct: Math.min(widthPct, 100 - leftPct),
        isMe: p.is_me,
        anyMapped: p.mapped,
        label: p.label,
      });
    };

    annotations.forEach((ann, idx) => {
      const rawStart = Date.parse(ann.start_time);
      const rawEnd = Date.parse(ann.end_time);
      if (ann.side === 1 || ann.side === 2) {
        const laneIdx: 0 | 1 = ann.side === 1 ? 0 : 1;
        if (ann.players.length > 0) {
          const p = ann.players[0];
          const label = ann.players.map((x) => x.label).join(" · ");
          pushPlayer(laneIdx, `p${ann.side}-${ann.start_time}-${idx}`, rawStart, rawEnd, {
            ...p,
            label,
            is_me: ann.players.some((x) => x.is_me),
            mapped: ann.players.some((x) => x.mapped),
          });
        }
        return;
      }
      // Legacy annotations without explicit side: map players[0] -> P1, players[1] -> P2.
      if (ann.players[0]) {
        pushPlayer(0, `legacy-p1-${ann.start_time}-${idx}`, rawStart, rawEnd, ann.players[0]);
      }
      if (ann.players[1]) {
        pushPlayer(1, `legacy-p2-${ann.start_time}-${idx}`, rawStart, rawEnd, ann.players[1]);
      }
    });

    songs.forEach((song, idx) => {
      const rawStart = Date.parse(song.start_time);
      const rawEnd = Date.parse(song.end_time);
      if (!Number.isFinite(rawStart) || !Number.isFinite(rawEnd)) return;
      if (rawEnd < minStartMs || rawStart > maxEndMs) return;
      const start = clamp(rawStart, minStartMs, maxEndMs);
      const end = clamp(Math.max(rawStart, rawEnd), minStartMs, maxEndMs);
      const leftPct = ((start - minStartMs) / spanMs) * 100;
      const widthPct = Math.min(Math.max(0.8, ((end - start) / spanMs) * 100), 100 - leftPct);
      const baseTitle = song.title?.trim() || "";
      const hasAnySide = song.players.some((p) => p.side === 1 || p.side === 2);

      ([1, 2] as const).forEach((s) => {
        const laneIdx: 0 | 1 = s === 1 ? 0 : 1;
        let p = song.players.find((x) => x.side === s);
        if (!p && !hasAnySide && s === 1 && song.players.length > 0) {
          p = song.players[0];
        }
        const emptyTitleOnly = !p && s === 1 && song.players.length === 0 && Boolean(baseTitle);
        if (!p && !emptyTitleOnly) return;

        const scoreK = formatScoreK(p?.score);
        const statsPart = [p?.chart, scoreK].filter(Boolean).join(" ");
        const clipTitle = [baseTitle, statsPart].filter(Boolean).join(" ").slice(0, 100);
        const pillLabel = clipTitle || baseTitle || "Song";
        const exactScore = p?.score && p.score > 0 ? p.score.toLocaleString() : "";
        const tipDetails = [p?.label, p?.chart, exactScore || scoreK].filter(Boolean).join(" ");
        const tooltip = [baseTitle || "Song", tipDetails].filter(Boolean).join(" — ");

        lanes[laneIdx].songs.push({
          key: `s${s}-song-${song.start_time}-${idx}`,
          startMs: start,
          endMs: end,
          leftPct,
          widthPct,
          isMe: Boolean(p?.is_me),
          pillLabel,
          clipTitle,
          tooltip,
        });
      });
    });

    const visibleLanes = lanes.filter((l) => l.players.length > 0 || l.songs.length > 0);
    const mine = [...lanes[0].players, ...lanes[1].players]
      .filter((p) => p.isMe)
      .sort((a, b) => b.startMs - a.startMs);

    return { sideLanes: visibleLanes, mySets: mine };
  }, [annotations, maxEndMs, minStartMs, songs, spanMs]);
  const [mySetCursor, setMySetCursor] = useState(0);

  const [startMs, setStartMs] = useState(0);
  const [endMs, setEndMs] = useState(0);
  const [customTitle, setCustomTitle] = useState("");
  const lastAutoTitleRef = useRef<string>("");
  const [activeDrag, setActiveDrag] = useState<"start" | "end" | null>(null);
  const [hoverMs, setHoverMs] = useState<number | null>(null);
  const [pinnedPreview, setPinnedPreview] = useState<"start" | "end">("end");
  const [validationError, setValidationError] = useState("");
  const [zoom, setZoom] = useState(1);
  const [viewportWidth, setViewportWidth] = useState(720);
  const [scrollLeft, setScrollLeft] = useState(0);

  const maxZoom = useMemo(
    () => (spanMs > 0 ? clamp(Math.ceil(spanMs / (5 * 60_000)), 1, 48) : 1),
    [spanMs],
  );
  const clampedZoom = clamp(zoom, 1, maxZoom);
  const innerTrackWidthPx = Math.max(viewportWidth, Math.round(viewportWidth * clampedZoom));
  const maxScrollLeft = Math.max(0, innerTrackWidthPx - viewportWidth);
  const effectiveScrollLeft = clamp(scrollLeft, 0, maxScrollLeft);

  const initializedCabRef = useRef<string>("");
  const prevMaxEndMsRef = useRef<number>(0);
  const lastLiveSyncSeqRef = useRef<number>(liveSyncSeq);
  const pendingScrollTargetRef = useRef<{ midMs: number; align: "center" | "end" } | null>(null);
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const trackRef = useRef<HTMLDivElement | null>(null);
  const waveformCanvasRef = useRef<HTMLCanvasElement | null>(null);

  // Observe scroll viewport width for crisp waveform canvas sizing, ruler ticks, and filmstrip tile density.
  useEffect(() => {
    const el = scrollRef.current;
    if (!el) return;
    const measure = () => {
      const w = el.clientWidth;
      if (w > 0) setViewportWidth(w);
    };
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, [parsedChunks.length]);

  const applyPendingScroll = (behavior: ScrollBehavior) => {
    const target = pendingScrollTargetRef.current;
    const el = scrollRef.current;
    if (!target || !el || spanMs <= 0) return false;
    if (clampedZoom <= 1) {
      el.scrollLeft = 0;
      setScrollLeft(0);
      pendingScrollTargetRef.current = null;
      return true;
    }
    const totalW = el.scrollWidth;
    const viewW = el.clientWidth;
    if (totalW <= viewW || viewW <= 0) return false;
    const ratio = clamp((target.midMs - minStartMs) / spanMs, 0, 1);
    const targetX = ratio * totalW;
    const nextLeft = clamp(
      target.align === "end" ? targetX - viewW + 24 : targetX - viewW / 2,
      0,
      totalW - viewW,
    );
    if (behavior === "smooth") {
      el.scrollTo({ left: nextLeft, behavior: "smooth" });
    } else {
      el.scrollLeft = nextLeft;
    }
    setScrollLeft(Math.round(nextLeft));
    pendingScrollTargetRef.current = null;
    return true;
  };

  useEffect(() => {
    if (!pendingScrollTargetRef.current) return;
    const raf = window.requestAnimationFrame(() => {
      applyPendingScroll("auto");
    });
    return () => window.cancelAnimationFrame(raf);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [clampedZoom, innerTrackWidthPx, minStartMs, parsedChunks.length, spanMs, viewportWidth]);

  const scrollToTimestamp = (targetMs: number, align: "center" | "end" = "center") => {
    const el = scrollRef.current;
    if (!el || spanMs <= 0 || clampedZoom <= 1) return;
    const totalW = el.scrollWidth;
    const viewW = el.clientWidth;
    if (totalW <= viewW) return;
    const ratio = clamp((targetMs - minStartMs) / spanMs, 0, 1);
    const targetX = ratio * totalW;
    const nextLeft = clamp(align === "end" ? targetX - viewW + 24 : targetX - viewW / 2, 0, totalW - viewW);
    el.scrollTo({ left: nextLeft, behavior: "smooth" });
    setScrollLeft(Math.round(nextLeft));
  };

  const zoomToSelection = (selStart: number, selEnd: number, smooth = true) => {
    const nextZoom = computeAutoZoom(spanMs, selEnd - selStart, maxZoom);
    pendingScrollTargetRef.current = { midMs: (selStart + selEnd) / 2, align: "center" };
    if (nextZoom === clampedZoom) {
      window.requestAnimationFrame(() => {
        applyPendingScroll(smooth ? "smooth" : "auto");
      });
      return;
    }
    setZoom(nextZoom);
  };

  // Initialize selection to the last 15 minutes (auto-zoomed so it fills ~50% of the viewport)
  // when opening a cab or when first chunks arrive, snap the end scrubber to the latest captured
  // frame when a live sync completes (or when already parked at the live edge), and clamp existing
  // manual selection safely on other refreshes.
  useEffect(() => {
    if (parsedChunks.length === 0) {
      initializedCabRef.current = "";
      prevMaxEndMsRef.current = 0;
      lastLiveSyncSeqRef.current = liveSyncSeq;
      pendingScrollTargetRef.current = null;
      setStartMs(0);
      setEndMs(0);
      setZoom(1);
      setScrollLeft(0);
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
      const initZoom = computeAutoZoom(spanMs, nextEnd - nextStart, maxZoom);
      pendingScrollTargetRef.current = { midMs: (nextStart + nextEnd) / 2, align: "center" };
      setZoom(initZoom);
      if (initZoom <= 1) {
        setScrollLeft(0);
      }
      setPinnedPreview("end");
      setCustomTitle("");
      lastAutoTitleRef.current = "";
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
      window.requestAnimationFrame(() => scrollToTimestamp(maxEndMs, "end"));
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cab.id, liveSyncSeq, maxEndMs, minSelectionMs, minStartMs, parsedChunks.length]);

  const effectiveStartMs =
    parsedChunks.length > 0 ? clamp(startMs, minStartMs, maxEndMs) : 0;
  const effectiveEndMs =
    parsedChunks.length > 0 ? clamp(endMs, effectiveStartMs, maxEndMs) : 0;
  const selectedSec = Math.max(0, (effectiveEndMs - effectiveStartMs) / 1000);
  const exceedsUnverifiedLimit = selectedSec > YOUTUBE_UNVERIFIED_LIMIT_SEC;

  // Decode base64 waveform peaks per chunk once per manifest update.
  const waveformData = useMemo(() => {
    const list: WaveformChunk[] = [];
    let maxPeak = 0;
    for (const item of parsedChunks) {
      const peaks = decodeWaveformBase64(item.chunk.waveform_peaks);
      if (!peaks || peaks.length === 0) continue;
      for (let i = 0; i < peaks.length; i += 1) {
        if (peaks[i] > maxPeak) maxPeak = peaks[i];
      }
      list.push({
        startMs: item.startMs,
        endMs: item.endMs,
        intervalMs:
          item.chunk.waveform_interval_ms && item.chunk.waveform_interval_ms > 0
            ? item.chunk.waveform_interval_ms
            : 500,
        peaks,
      });
    }
    return {
      chunks: list,
      hasAny: list.length > 0,
      normCeiling: Math.max(maxPeak, 64),
    };
  }, [parsedChunks]);

  // Draw mirrored YouTube-style audio waveform onto a viewport-sized canvas (zero stretching at any zoom).
  useEffect(() => {
    const canvas = waveformCanvasRef.current;
    if (!canvas || parsedChunks.length === 0 || spanMs <= 0) return;

    const cssWidth = Math.max(1, viewportWidth);
    const cssHeight = WAVEFORM_HEIGHT_PX;
    const dpr = Math.min(typeof window !== "undefined" ? window.devicePixelRatio || 1 : 1, 2);

    const targetW = Math.round(cssWidth * dpr);
    const targetH = Math.round(cssHeight * dpr);
    if (canvas.width !== targetW || canvas.height !== targetH) {
      canvas.width = targetW;
      canvas.height = targetH;
    }

    const ctx = canvas.getContext("2d");
    if (!ctx) return;

    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, cssWidth, cssHeight);

    const visStartMs = minStartMs + (effectiveScrollLeft / innerTrackWidthPx) * spanMs;
    const visEndMs = minStartMs + ((effectiveScrollLeft + cssWidth) / innerTrackWidthPx) * spanMs;
    const visSpanMs = Math.max(1, visEndMs - visStartMs);

    const midY = cssHeight / 2;
    const maxAmp = midY - 3;

    // Subtle baseline across covered chunk segments intersecting the visible window.
    ctx.fillStyle = "rgba(148, 163, 184, 0.22)";
    for (const item of parsedChunks) {
      if (item.endMs < visStartMs || item.startMs > visEndMs) continue;
      const x0 = ((item.startMs - visStartMs) / visSpanMs) * cssWidth;
      const x1 = ((item.endMs - visStartMs) / visSpanMs) * cssWidth;
      ctx.fillRect(x0, midY - 0.5, Math.max(1, x1 - x0), 1);
    }

    if (!waveformData.hasAny) return;

    const stride = 2;
    const barW = 1;
    let chunkCursor = 0;

    for (let x = 0; x < cssWidth; x += stride) {
      const t0 = visStartMs + (x / cssWidth) * visSpanMs;
      const t1 = visStartMs + ((x + stride) / cssWidth) * visSpanMs;

      while (chunkCursor < waveformData.chunks.length && waveformData.chunks[chunkCursor].endMs < t0) {
        chunkCursor += 1;
      }

      let peak = -1;
      for (let cIdx = chunkCursor; cIdx < waveformData.chunks.length; cIdx += 1) {
        const wc = waveformData.chunks[cIdx];
        if (wc.startMs > t1) break;
        const i0 = Math.max(0, Math.floor((t0 - wc.startMs) / wc.intervalMs));
        const i1 = Math.min(wc.peaks.length - 1, Math.floor((t1 - wc.startMs) / wc.intervalMs));
        for (let i = i0; i <= i1; i += 1) {
          if (wc.peaks[i] > peak) peak = wc.peaks[i];
        }
      }

      if (peak < 0) continue;

      const tMid = (t0 + t1) / 2;
      const inSelection = tMid >= effectiveStartMs && tMid <= effectiveEndMs;
      ctx.fillStyle = inSelection ? "#a5b4fc" : "rgba(148, 163, 184, 0.42)";

      const amp = Math.max(1, (peak / waveformData.normCeiling) * maxAmp);
      ctx.fillRect(x, midY - amp, barW, amp * 2);
    }
  }, [
    effectiveEndMs,
    effectiveScrollLeft,
    effectiveStartMs,
    innerTrackWidthPx,
    minStartMs,
    parsedChunks,
    spanMs,
    viewportWidth,
    waveformData,
  ]);

  // Virtualize fixed ~78px 16:9 filmstrip tiles across the visible viewport so zooming reveals
  // more distinct 5-second frames instead of stretching existing tiles.
  const filmstripTiles = useMemo(() => {
    if (parsedChunks.length === 0 || spanMs <= 0) return [];
    const totalTiles = Math.max(1, Math.ceil(innerTrackWidthPx / FILMSTRIP_TILE_W));
    const tileW = innerTrackWidthPx / totalTiles;
    const firstIdx = Math.max(0, Math.floor(effectiveScrollLeft / tileW) - 2);
    const lastIdx = Math.min(
      totalTiles - 1,
      Math.ceil((effectiveScrollLeft + viewportWidth) / tileW) + 2,
    );
    const tiles: { idx: number; leftPx: number; widthPx: number; style: CSSProperties | undefined }[] = [];
    for (let i = firstIdx; i <= lastIdx; i += 1) {
      const ts = minStartMs + ((i + 0.5) / totalTiles) * spanMs;
      tiles.push({
        idx: i,
        leftPx: i * tileW,
        widthPx: tileW,
        style: spriteStyleFromParsed(ts, parsedChunks) || undefined,
      });
    }
    return tiles;
  }, [effectiveScrollLeft, innerTrackWidthPx, minStartMs, parsedChunks, spanMs, viewportWidth]);

  // Adaptive ruler ticks along the top edge of the inner zoomed track, virtualized to the viewport.
  const rulerTicks = useMemo(() => {
    if (parsedChunks.length === 0 || spanMs <= 0) return [];
    const interval = pickTickIntervalMs(spanMs, innerTrackWidthPx);
    const first = Math.ceil(minStartMs / interval) * interval;
    const minPx = effectiveScrollLeft - 120;
    const maxPx = effectiveScrollLeft + viewportWidth + 120;
    const ticks: { ts: number; pct: number }[] = [];
    for (let ts = first; ts <= maxEndMs; ts += interval) {
      const pct = ((ts - minStartMs) / spanMs) * 100;
      const px = (pct / 100) * innerTrackWidthPx;
      if (px >= minPx && px <= maxPx && pct >= 0 && pct <= 100) {
        ticks.push({ ts, pct });
      }
    }
    return ticks;
  }, [effectiveScrollLeft, innerTrackWidthPx, maxEndMs, minStartMs, parsedChunks.length, spanMs, viewportWidth]);

  const setZoomAnchored = (nextZoomRaw: number, anchorTsOverride?: number) => {
    const nextZoom = clamp(Math.round(nextZoomRaw * 4) / 4, 1, maxZoom);
    if (nextZoom === clampedZoom) return;
    const el = scrollRef.current;
    const anchorMs =
      anchorTsOverride !== undefined
        ? anchorTsOverride
        : pinnedPreview === "start"
          ? effectiveStartMs
          : effectiveEndMs;
    const prevRatio = spanMs > 0 ? clamp((anchorMs - minStartMs) / spanMs, 0, 1) : 0;
    const prevViewportOffset =
      el && el.scrollWidth > 0 ? prevRatio * el.scrollWidth - el.scrollLeft : (el?.clientWidth ?? viewportWidth) / 2;

    setZoom(nextZoom);
    window.requestAnimationFrame(() => {
      const node = scrollRef.current;
      if (!node) return;
      if (nextZoom <= 1) {
        node.scrollLeft = 0;
        setScrollLeft(0);
        return;
      }
      const nextScrollW = node.scrollWidth;
      const nextLeft = clamp(prevRatio * nextScrollW - prevViewportOffset, 0, Math.max(0, nextScrollW - node.clientWidth));
      node.scrollLeft = nextLeft;
      setScrollLeft(Math.round(nextLeft));
    });
  };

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
    () => spriteStyleFromParsed(previewTsMs, parsedChunks),
    [parsedChunks, previewTsMs],
  );
  const desiredHDFrameURL = useMemo(
    () => previewFrameURLFromParsed(previewTsMs, parsedChunks),
    [parsedChunks, previewTsMs],
  );
  const [activeHDFrameURL, setActiveHDFrameURL] = useState<string | null>(null);
  const [loadedHDFrameURL, setLoadedHDFrameURL] = useState<string | null>(null);
  const isScrubbingPreview = activeDrag !== null || hoverMs !== null;

  useEffect(() => {
    if (!desiredHDFrameURL) {
      setActiveHDFrameURL(null);
      return;
    }
    if (!isScrubbingPreview) {
      setActiveHDFrameURL(desiredHDFrameURL);
      return;
    }
    const timer = window.setTimeout(() => {
      setActiveHDFrameURL(desiredHDFrameURL);
    }, 75);
    return () => window.clearTimeout(timer);
  }, [desiredHDFrameURL, isScrubbingPreview]);

  const startSprite = useMemo(
    () => spriteStyleFromParsed(effectiveStartMs, parsedChunks),
    [parsedChunks, effectiveStartMs],
  );
  const endSprite = useMemo(
    () => spriteStyleFromParsed(effectiveEndMs, parsedChunks),
    [parsedChunks, effectiveEndMs],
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

    // When zoomed in on touch, allow single-finger horizontal pan unless grabbing a handle directly.
    if (e.pointerType === "touch" && clampedZoom > 1 && handleAttr !== "start" && handleAttr !== "end") {
      return;
    }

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

  const handleViewportWheel = (e: React.WheelEvent<HTMLDivElement>) => {
    if ((!e.ctrlKey && !e.metaKey) || maxZoom <= 1) return;
    e.preventDefault();
    const anchorTs = timeFromClientX(e.clientX);
    const factor = e.deltaY < 0 ? 1.3 : 1 / 1.3;
    setZoomAnchored(clampedZoom * factor, anchorTs);
  };

  const applyPreset = (durationMs: number) => {
    if (parsedChunks.length === 0) return;
    const nextEnd = maxEndMs;
    const nextStart = Math.max(minStartMs, nextEnd - durationMs);
    setStartMs(nextStart);
    setEndMs(nextEnd);
    setPinnedPreview("start");
    setValidationError("");
    if (clampedZoom > 1) {
      window.requestAnimationFrame(() => scrollToTimestamp(nextEnd, "end"));
    }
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
      lastAutoTitleRef.current = "";
    }
  };

  const startPct = spanMs > 0 ? ((effectiveStartMs - minStartMs) / spanMs) * 100 : 0;
  const endPct = spanMs > 0 ? ((effectiveEndMs - minStartMs) / spanMs) * 100 : 100;
  const hoverPct = hoverMs !== null && spanMs > 0 ? ((hoverMs - minStartMs) / spanMs) * 100 : null;
  const visibleViewSec = spanMs > 0 ? spanMs / clampedZoom / 1000 : 0;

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

              {activeHDFrameURL ? (
                <img
                  src={activeHDFrameURL}
                  alt=""
                  aria-hidden="true"
                  decoding="async"
                  onLoad={() => setLoadedHDFrameURL(activeHDFrameURL)}
                  onError={() => {
                    if (loadedHDFrameURL === activeHDFrameURL) setLoadedHDFrameURL(null);
                  }}
                  className={`pointer-events-none absolute inset-0 h-full w-full object-contain transition-opacity duration-75 ${
                    loadedHDFrameURL === desiredHDFrameURL && activeHDFrameURL === desiredHDFrameURL
                      ? "opacity-100"
                      : "opacity-0"
                  }`}
                />
              ) : null}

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

          {/* YouTube-Studio-style zoomable dual-lane scrubber (audio waveform + inline thumbnail filmstrip) */}
          <div className="space-y-2 pt-1">
            {/* Compact zoom toolbar */}
            <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-muted">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-mono text-ink/90">
                  {clampedZoom <= 1
                    ? `Full ${formatSpanDuration(spanMs / 1000)}`
                    : `Zoom ${clampedZoom.toFixed(clampedZoom % 1 === 0 ? 0 : 1)}× · ~${formatSpanDuration(visibleViewSec)} view`}
                </span>
                {clampedZoom > 1 ? (
                  <button
                    type="button"
                    onClick={() => setZoomAnchored(1)}
                    className="rounded-md border border-border bg-bg px-2 py-0.5 text-[11px] font-medium text-muted transition hover:border-border-strong hover:text-ink"
                  >
                    Reset
                  </button>
                ) : null}
                {mySets.length > 0 ? (
                  <button
                    type="button"
                    onClick={() => {
                      const idx = mySetCursor % mySets.length;
                      const target = mySets[idx];
                      setMySetCursor((idx + 1) % mySets.length);
                      const nextStart = target.startMs;
                      const nextEnd = Math.min(maxEndMs, Math.max(target.endMs, nextStart + minSelectionMs));
                      setStartMs(nextStart);
                      setEndMs(nextEnd);
                      setPinnedPreview("start");
                      setValidationError("");
                      zoomToSelection(nextStart, nextEnd);
                    }}
                    className="rounded-md border border-indigo-400/50 bg-indigo-500/15 px-2 py-0.5 text-[11px] font-semibold text-indigo-200 transition hover:bg-indigo-500/25"
                  >
                    My Sets ({mySets.length})
                  </button>
                ) : null}
              </div>

              {maxZoom > 1 ? (
                <div className="flex items-center gap-1.5">
                  <button
                    type="button"
                    aria-label="Zoom out timeline"
                    disabled={clampedZoom <= 1}
                    onClick={() => setZoomAnchored(clampedZoom / 1.5)}
                    className="flex h-6 w-6 items-center justify-center rounded-md border border-border bg-bg text-ink transition hover:border-border-strong disabled:cursor-not-allowed disabled:opacity-40"
                  >
                    <svg className="h-3.5 w-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true">
                      <circle cx="11" cy="11" r="7" />
                      <path d="M21 21l-4.35-4.35M8 11h6" strokeLinecap="round" />
                    </svg>
                  </button>
                  <input
                    type="range"
                    aria-label="Timeline zoom level"
                    min={1}
                    max={maxZoom}
                    step={0.25}
                    value={clampedZoom}
                    onChange={(e) => setZoomAnchored(Number(e.target.value))}
                    className="h-1.5 w-24 cursor-pointer accent-indigo-400 sm:w-32"
                  />
                  <button
                    type="button"
                    aria-label="Zoom in timeline"
                    disabled={clampedZoom >= maxZoom}
                    onClick={() => setZoomAnchored(Math.max(clampedZoom * 1.5, clampedZoom + 0.5))}
                    className="flex h-6 w-6 items-center justify-center rounded-md border border-border bg-bg text-ink transition hover:border-border-strong disabled:cursor-not-allowed disabled:opacity-40"
                  >
                    <svg className="h-3.5 w-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true">
                      <circle cx="11" cy="11" r="7" />
                      <path d="M21 21l-4.35-4.35M11 8v6M8 11h6" strokeLinecap="round" />
                    </svg>
                  </button>
                  <button
                    type="button"
                    onClick={() => zoomToSelection(effectiveStartMs, effectiveEndMs)}
                    title="Zoom so selected range fills ~50% of the view"
                    className="ml-1 h-6 rounded-md border border-border bg-bg px-2 text-[11px] font-medium text-muted transition hover:border-border-strong hover:text-ink"
                  >
                    Auto
                  </button>
                </div>
              ) : null}
            </div>

            {/* Dual-lane editor container: fixed left icon rail + scrollable zoomed track */}
            <div className="flex overflow-hidden rounded-xl border border-border-strong bg-bg shadow-inner">
              {/* Left fixed lane icon rail */}
              <div
                aria-hidden="true"
                className="flex w-8 shrink-0 flex-col border-r border-border bg-surface/70 select-none"
              >
                <div className="h-5 border-b border-border/60" />
                {sideLanes.map((lane) => {
                  const hasSongs = lane.songs.length > 0;
                  return (
                    <div
                      key={`rail-${lane.side}`}
                      className={`flex ${hasSongs ? "h-12" : "h-7"} items-center justify-center border-b border-border/60 font-mono text-[10px] font-bold tracking-tight text-muted`}
                      title={`${lane.label} player & song annotations`}
                    >
                      {lane.label}
                    </div>
                  );
                })}
                <div
                  className="flex h-12 items-center justify-center border-b border-border/60 text-subtle"
                  title="Audio waveform"
                >
                  <svg className="h-3.5 w-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2">
                    <path d="M9 18V5l12-2v13" strokeLinecap="round" strokeLinejoin="round" />
                    <circle cx="6" cy="18" r="3" />
                    <circle cx="18" cy="16" r="3" />
                  </svg>
                </div>
                <div
                  className="flex h-11 items-center justify-center text-subtle"
                  title="Video thumbnails"
                >
                  <svg className="h-3.5 w-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2">
                    <rect x="2" y="6" width="14" height="12" rx="2" />
                    <path d="M16 10l6-3v10l-6-3v-4z" strokeLinejoin="round" />
                  </svg>
                </div>
              </div>

              {/* Scrollable timeline viewport */}
              <div
                ref={scrollRef}
                onScroll={(e) => setScrollLeft(Math.round(e.currentTarget.scrollLeft))}
                onWheel={handleViewportWheel}
                className={`min-w-0 flex-1 overflow-x-auto overflow-y-hidden ${clampedZoom > 1 ? "touch-pan-x" : ""}`}
              >
                <div
                  style={{ width: `${clampedZoom * 100}%` }}
                  className="min-w-full select-none"
                >
                  {/* Adaptive time axis ruler */}
                  <div className="relative h-5 border-b border-border/60 bg-bg/90 font-mono text-[10px] text-subtle">
                    {rulerTicks.map((tick) => (
                      <div
                        key={tick.ts}
                        className="pointer-events-none absolute top-0 bottom-0 flex items-center"
                        style={{ left: `${tick.pct}%` }}
                      >
                        <span className="h-2 w-px bg-border-strong" aria-hidden="true" />
                        <span className="ml-1 whitespace-nowrap">
                          {formatClockTime(tick.ts, timezone, false)}
                        </span>
                      </div>
                    ))}
                  </div>

                  {/* Per-side P1 / P2 bands (player row on top, song/score row underneath) */}
                  {sideLanes.map((lane) => {
                    const hasSongs = lane.songs.length > 0;
                    const playerRowH = hasSongs ? "h-6" : "h-7";
                    return (
                      <div
                        key={`lane-${lane.side}`}
                        className={`${hasSongs ? "h-12" : "h-7"} flex flex-col border-b border-border/60 bg-surface/40`}
                      >
                        <div className={`relative ${playerRowH}`}>
                          {lane.players.map((ann) => {
                            const cls = ann.isMe
                              ? "border-indigo-400/65 bg-indigo-500/25 text-indigo-100 hover:bg-indigo-500/35"
                              : ann.anyMapped
                                ? "border-emerald-400/50 bg-emerald-500/20 text-emerald-100 hover:bg-emerald-500/30"
                                : "border-border-strong bg-elevated text-muted hover:text-ink";
                            return (
                              <button
                                key={ann.key}
                                type="button"
                                title={`${lane.label} · ${ann.label} (${formatClockTime(ann.startMs, timezone, false)}–${formatClockTime(ann.endMs, timezone, false)}) — click to select`}
                                onClick={() => {
                                  const nextStart = ann.startMs;
                                  const nextEnd = Math.min(maxEndMs, Math.max(ann.endMs, nextStart + minSelectionMs));
                                  setStartMs(nextStart);
                                  setEndMs(nextEnd);
                                  setPinnedPreview("start");
                                  setValidationError("");
                                  zoomToSelection(nextStart, nextEnd);
                                }}
                                style={{ left: `${ann.leftPct}%`, width: `${ann.widthPct}%` }}
                                className={`absolute top-0.5 bottom-0.5 flex items-center overflow-clip rounded-md border px-1.5 text-[10px] font-semibold whitespace-nowrap transition ${cls}`}
                              >
                                <span className="sticky left-1.5 max-w-full truncate">{ann.label}</span>
                              </button>
                            );
                          })}
                        </div>
                        {hasSongs ? (
                          <div className="relative h-6 bg-bg/45">
                            {lane.songs.map((song) => {
                              const cls = song.isMe
                                ? "border-sky-400/65 bg-sky-500/25 text-sky-100 hover:bg-sky-500/35"
                                : "border-amber-400/45 bg-amber-500/15 text-amber-100 hover:bg-amber-500/25";
                              const tip = `${lane.label} · ${song.tooltip} (${formatClockTime(song.startMs, timezone, false)}–${formatClockTime(song.endMs, timezone, false)}) — click to select & fill title`;
                              return (
                                <button
                                  key={song.key}
                                  type="button"
                                  title={tip}
                                  onClick={() => {
                                    const nextStart = song.startMs;
                                    const nextEnd = Math.min(maxEndMs, Math.max(song.endMs, nextStart + minSelectionMs));
                                    setStartMs(nextStart);
                                    setEndMs(nextEnd);
                                    setPinnedPreview("start");
                                    setValidationError("");
                                    if (
                                      song.clipTitle &&
                                      (customTitle.trim() === "" || customTitle === lastAutoTitleRef.current)
                                    ) {
                                      setCustomTitle(song.clipTitle);
                                      lastAutoTitleRef.current = song.clipTitle;
                                    }
                                    zoomToSelection(nextStart, nextEnd);
                                  }}
                                  style={{ left: `${song.leftPct}%`, width: `${song.widthPct}%` }}
                                  className={`absolute top-0.5 bottom-0.5 flex items-center overflow-clip rounded-md border px-1.5 text-[10px] font-medium whitespace-nowrap transition ${cls}`}
                                >
                                  <span className="sticky left-1.5 max-w-full truncate">{song.pillLabel}</span>
                                </button>
                              );
                            })}
                          </div>
                        ) : null}
                      </div>
                    );
                  })}

                  {/* Interactive dual-lane track */}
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
                    className={`relative cursor-crosshair select-none ${clampedZoom > 1 ? "touch-pan-x" : "touch-none"}`}
                  >
                    {/* Lane 1: Audio waveform (viewport-virtualized canvas) */}
                    <div className="relative h-12 w-full overflow-hidden border-b border-border/60 bg-bg">
                      <canvas
                        ref={waveformCanvasRef}
                        aria-hidden="true"
                        className="pointer-events-none absolute top-0 block"
                        style={{
                          left: `${effectiveScrollLeft}px`,
                          width: `${viewportWidth}px`,
                          height: `${WAVEFORM_HEIGHT_PX}px`,
                        }}
                      />
                    </div>

                    {/* Lane 2: Inline thumbnail filmstrip (viewport-virtualized 16:9 tiles) */}
                    <div className="pointer-events-none relative h-11 w-full overflow-hidden bg-black">
                      {filmstripTiles.map((tile) => (
                        <div
                          key={tile.idx}
                          className="absolute inset-y-0 overflow-hidden border-r border-black/40 bg-black"
                          style={{ left: `${tile.leftPx}px`, width: `${tile.widthPx}px` }}
                        >
                          <div className="h-full w-full" style={tile.style} />
                        </div>
                      ))}
                    </div>

                    {/* Dimmed scrims outside selected range */}
                    <div
                      className="pointer-events-none absolute inset-y-0 left-0 bg-black/55"
                      style={{ width: `${startPct}%` }}
                    />
                    <div
                      className="pointer-events-none absolute inset-y-0 right-0 bg-black/55"
                      style={{ width: `${Math.max(0, 100 - endPct)}%` }}
                    />

                    {/* Selected range border frame spanning both lanes */}
                    <div
                      className="pointer-events-none absolute inset-y-0 border-y-2 border-indigo-400/90"
                      style={{
                        left: `${startPct}%`,
                        width: `${Math.max(0.5, endPct - startPct)}%`,
                      }}
                    />

                    {/* Hover scrub cursor spanning both lanes */}
                    {hoverPct !== null && !activeDrag ? (
                      <div
                        className="pointer-events-none absolute inset-y-0 z-10 w-0.5 bg-white/80"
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
                      className="group absolute inset-y-0 z-20 flex w-6 -translate-x-1/2 touch-none cursor-ew-resize items-center justify-center focus:outline-none"
                    >
                      <span className="flex h-full w-2.5 items-center justify-center rounded-sm border border-white/85 bg-indigo-500 shadow-md shadow-black/60 transition group-focus-visible:ring-2 group-focus-visible:ring-white">
                        <span className="h-6 w-0.5 rounded-full bg-white/85" aria-hidden="true" />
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
                      className="group absolute inset-y-0 z-20 flex w-6 -translate-x-1/2 touch-none cursor-ew-resize items-center justify-center focus:outline-none"
                    >
                      <span className="flex h-full w-2.5 items-center justify-center rounded-sm border border-white/85 bg-emerald-500 shadow-md shadow-black/60 transition group-focus-visible:ring-2 group-focus-visible:ring-white">
                        <span className="h-6 w-0.5 rounded-full bg-white/85" aria-hidden="true" />
                      </span>
                    </div>
                  </div>
                </div>
              </div>
            </div>

            {!waveformData.hasAny ? (
              <p className="text-[11px] text-subtle">
                Audio waveform appears automatically as new chunks finish recording.
              </p>
            ) : null}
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
