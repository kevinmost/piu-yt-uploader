import {
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  useCallback,
  useEffect,
  useRef,
  useState,
} from "react";

export interface ClipPlayerProps {
  src: string;
  title?: string;
}

const PLAYBACK_RATES = [0.25, 0.5, 0.75, 1, 1.25, 1.5, 2] as const;
const DEFAULT_FRAME_SEC = 1 / 60;

interface VideoFrameMetadata {
  mediaTime: number;
}

type VideoWithRVFC = HTMLVideoElement & {
  requestVideoFrameCallback?: (
    cb: (now: DOMHighResTimeStamp, metadata: VideoFrameMetadata) => void,
  ) => number;
  cancelVideoFrameCallback?: (id: number) => void;
  webkitEnterFullscreen?: () => void;
};

function clamp(v: number, min: number, max: number): number {
  return Math.max(min, Math.min(max, v));
}

function formatPlayerTime(sec: number): string {
  if (!Number.isFinite(sec) || sec < 0) return "0:00";
  const whole = Math.floor(sec);
  const h = Math.floor(whole / 3600);
  const m = Math.floor((whole % 3600) / 60);
  const s = whole % 60;
  if (h > 0) {
    return `${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
  }
  return `${m}:${String(s).padStart(2, "0")}`;
}

function formatRateLabel(rate: number): string {
  return `${rate}×`;
}

export function ClipPlayer({ src, title }: ClipPlayerProps) {
  const containerRef = useRef<HTMLDivElement | null>(null);
  const videoRef = useRef<VideoWithRVFC | null>(null);
  const seekBarRef = useRef<HTMLDivElement | null>(null);
  const frameSecRef = useRef<number>(DEFAULT_FRAME_SEC);
  const hideTimerRef = useRef<number | null>(null);
  const osdTimerRef = useRef<number | null>(null);

  const [playing, setPlaying] = useState(false);
  const [currentTime, setCurrentTime] = useState(0);
  const [duration, setDuration] = useState(0);
  const [bufferedEnd, setBufferedEnd] = useState(0);
  const [volume, setVolume] = useState(1);
  const [muted, setMuted] = useState(false);
  const [playbackRate, setPlaybackRate] = useState(1);
  const [isFullscreen, setIsFullscreen] = useState(false);
  const [controlsVisible, setControlsVisible] = useState(true);
  const [speedMenuOpen, setSpeedMenuOpen] = useState(false);
  const [draggingSeek, setDraggingSeek] = useState(false);
  const [hoverSeekSec, setHoverSeekSec] = useState<number | null>(null);
  const [hoverSeekPct, setHoverSeekPct] = useState(0);
  const [osdText, setOsdText] = useState("");

  const clearHideTimer = useCallback(() => {
    if (hideTimerRef.current !== null) {
      window.clearTimeout(hideTimerRef.current);
      hideTimerRef.current = null;
    }
  }, []);

  const showOSD = useCallback((text: string) => {
    setOsdText(text);
    if (osdTimerRef.current !== null) {
      window.clearTimeout(osdTimerRef.current);
    }
    osdTimerRef.current = window.setTimeout(() => {
      setOsdText("");
      osdTimerRef.current = null;
    }, 800);
  }, []);

  const scheduleHideControls = useCallback(() => {
    clearHideTimer();
    if (!playing || draggingSeek || speedMenuOpen) return;
    hideTimerRef.current = window.setTimeout(() => {
      setControlsVisible(false);
      hideTimerRef.current = null;
    }, 2500);
  }, [clearHideTimer, draggingSeek, playing, speedMenuOpen]);

  const bumpControls = useCallback(() => {
    setControlsVisible(true);
    scheduleHideControls();
  }, [scheduleHideControls]);

  useEffect(() => {
    if (!playing || draggingSeek || speedMenuOpen) {
      clearHideTimer();
      setControlsVisible(true);
      return;
    }
    scheduleHideControls();
  }, [clearHideTimer, draggingSeek, playing, scheduleHideControls, speedMenuOpen]);

  useEffect(() => {
    return () => {
      clearHideTimer();
      if (osdTimerRef.current !== null) {
        window.clearTimeout(osdTimerRef.current);
      }
    };
  }, [clearHideTimer]);

  // Measure actual frame duration when supported (e.g. 60fps vs 30fps arcade captures).
  useEffect(() => {
    const video = videoRef.current;
    if (!video || !playing || typeof video.requestVideoFrameCallback !== "function") {
      return;
    }
    let active = true;
    let lastMediaTime: number | null = null;
    let cbId = 0;

    const onFrame = (_now: DOMHighResTimeStamp, meta: VideoFrameMetadata) => {
      if (!active) return;
      if (lastMediaTime !== null) {
        const delta = meta.mediaTime - lastMediaTime;
        if (delta >= 1 / 240 && delta <= 1 / 15) {
          frameSecRef.current = delta;
        }
      }
      lastMediaTime = meta.mediaTime;
      cbId = video.requestVideoFrameCallback?.(onFrame) ?? 0;
    };

    cbId = video.requestVideoFrameCallback(onFrame);
    return () => {
      active = false;
      if (cbId && typeof video.cancelVideoFrameCallback === "function") {
        video.cancelVideoFrameCallback(cbId);
      }
    };
  }, [playing]);

  // Track fullscreen transitions across browsers.
  useEffect(() => {
    const handleFS = () => {
      setIsFullscreen(document.fullscreenElement === containerRef.current);
    };
    document.addEventListener("fullscreenchange", handleFS);
    return () => document.removeEventListener("fullscreenchange", handleFS);
  }, []);

  // Close speed menu when clicking outside container.
  useEffect(() => {
    if (!speedMenuOpen) return;
    const onDocDown = (e: MouseEvent) => {
      if (containerRef.current && !containerRef.current.contains(e.target as Node)) {
        setSpeedMenuOpen(false);
      }
    };
    document.addEventListener("mousedown", onDocDown);
    return () => document.removeEventListener("mousedown", onDocDown);
  }, [speedMenuOpen]);

  const updateBuffered = useCallback(() => {
    const video = videoRef.current;
    if (!video || video.buffered.length === 0) return;
    const t = video.currentTime;
    for (let i = 0; i < video.buffered.length; i += 1) {
      if (video.buffered.start(i) <= t + 0.5 && video.buffered.end(i) >= t) {
        setBufferedEnd(video.buffered.end(i));
        return;
      }
    }
    setBufferedEnd(video.buffered.end(video.buffered.length - 1));
  }, []);

  const seekTo = useCallback(
    (nextSec: number) => {
      const video = videoRef.current;
      if (!video) return;
      const dur = Number.isFinite(video.duration) && video.duration > 0 ? video.duration : duration;
      const clamped = dur > 0 ? clamp(nextSec, 0, dur) : Math.max(0, nextSec);
      video.currentTime = clamped;
      setCurrentTime(clamped);
    },
    [duration],
  );

  const seekBy = useCallback(
    (deltaSec: number, label?: string) => {
      const video = videoRef.current;
      const base = video ? video.currentTime : currentTime;
      seekTo(base + deltaSec);
      bumpControls();
      if (label) showOSD(label);
    },
    [bumpControls, currentTime, seekTo, showOSD],
  );

  const togglePlay = useCallback(
    (withOSD = false) => {
      const video = videoRef.current;
      if (!video) return;
      if (video.paused || video.ended) {
        void video.play().catch(() => {
          // Autoplay or transient playback error.
        });
        if (withOSD) showOSD("Play");
      } else {
        video.pause();
        if (withOSD) showOSD("Pause");
      }
      bumpControls();
    },
    [bumpControls, showOSD],
  );

  const stepFrame = useCallback(
    (dir: -1 | 1) => {
      const video = videoRef.current;
      if (!video) return;
      if (!video.paused) {
        video.pause();
      }
      const step = frameSecRef.current || DEFAULT_FRAME_SEC;
      seekTo(video.currentTime + dir * step);
      bumpControls();
      showOSD(dir < 0 ? "-1 frame" : "+1 frame");
    },
    [bumpControls, seekTo, showOSD],
  );

  const setRate = useCallback(
    (rate: number) => {
      const video = videoRef.current;
      if (video) {
        video.playbackRate = rate;
      }
      setPlaybackRate(rate);
      setSpeedMenuOpen(false);
      bumpControls();
      showOSD(formatRateLabel(rate));
    },
    [bumpControls, showOSD],
  );

  const stepRate = useCallback(
    (dir: -1 | 1) => {
      const idx = PLAYBACK_RATES.findIndex((r) => Math.abs(r - playbackRate) < 0.01);
      const currIdx = idx === -1 ? 3 : idx; // default to 1x
      const nextIdx = clamp(currIdx + dir, 0, PLAYBACK_RATES.length - 1);
      setRate(PLAYBACK_RATES[nextIdx]);
    },
    [playbackRate, setRate],
  );

  const setVolumeLevel = useCallback(
    (v: number, withOSD = false) => {
      const clamped = clamp(v, 0, 1);
      const video = videoRef.current;
      if (video) {
        video.volume = clamped;
        video.muted = clamped === 0;
      }
      setVolume(clamped);
      setMuted(clamped === 0);
      bumpControls();
      if (withOSD) showOSD(`Volume ${Math.round(clamped * 100)}%`);
    },
    [bumpControls, showOSD],
  );

  const toggleMute = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    const nextMuted = !video.muted && video.volume > 0;
    video.muted = nextMuted;
    if (!nextMuted && video.volume === 0) {
      video.volume = 1;
      setVolume(1);
    }
    setMuted(nextMuted);
    bumpControls();
    showOSD(nextMuted ? "Muted" : `Volume ${Math.round((video.volume || 1) * 100)}%`);
  }, [bumpControls, showOSD]);

  const toggleFullscreen = useCallback(() => {
    const container = containerRef.current;
    const video = videoRef.current;
    if (!container) return;
    if (document.fullscreenElement === container) {
      void document.exitFullscreen?.();
    } else if (typeof container.requestFullscreen === "function") {
      void container.requestFullscreen().catch(() => {
        video?.webkitEnterFullscreen?.();
      });
    } else {
      video?.webkitEnterFullscreen?.();
    }
    bumpControls();
  }, [bumpControls]);

  const handleKeyDown = (e: ReactKeyboardEvent<HTMLDivElement>) => {
    const target = e.target as HTMLElement | null;
    if (
      target &&
      (target.tagName === "INPUT" ||
        target.tagName === "TEXTAREA" ||
        target.tagName === "SELECT" ||
        target.isContentEditable)
    ) {
      return;
    }
    if (e.ctrlKey || e.metaKey || e.altKey) return;

    if (e.code === "Space" || e.key === "k" || e.key === "K") {
      e.preventDefault();
      togglePlay(true);
    } else if (e.key === "ArrowLeft") {
      e.preventDefault();
      seekBy(-5, "-5s");
    } else if (e.key === "ArrowRight") {
      e.preventDefault();
      seekBy(5, "+5s");
    } else if (e.key === "j" || e.key === "J") {
      e.preventDefault();
      seekBy(-10, "-10s");
    } else if (e.key === "l" || e.key === "L") {
      e.preventDefault();
      seekBy(10, "+10s");
    } else if (e.key === "<" || (e.key === "," && e.shiftKey)) {
      e.preventDefault();
      stepRate(-1);
    } else if (e.key === ">" || (e.key === "." && e.shiftKey)) {
      e.preventDefault();
      stepRate(1);
    } else if (e.key === ",") {
      e.preventDefault();
      stepFrame(-1);
    } else if (e.key === ".") {
      e.preventDefault();
      stepFrame(1);
    } else if (e.key === "m" || e.key === "M") {
      e.preventDefault();
      toggleMute();
    } else if (e.key === "f" || e.key === "F") {
      e.preventDefault();
      toggleFullscreen();
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      setVolumeLevel((muted ? 0 : volume) + 0.1, true);
    } else if (e.key === "ArrowDown") {
      e.preventDefault();
      setVolumeLevel((muted ? 0 : volume) - 0.1, true);
    } else if (e.key >= "0" && e.key <= "9") {
      e.preventDefault();
      const digit = Number(e.key);
      if (duration > 0) {
        seekTo((digit / 10) * duration);
        bumpControls();
        showOSD(`${digit * 10}%`);
      }
    }
  };

  const seekInfoFromClientX = (clientX: number): { pct: number; sec: number } => {
    const el = seekBarRef.current;
    if (!el || duration <= 0) return { pct: 0, sec: 0 };
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0) return { pct: 0, sec: 0 };
    const pct = clamp((clientX - rect.left) / rect.width, 0, 1);
    return { pct, sec: pct * duration };
  };

  const handleSeekPointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (e.button !== 0 && e.pointerType === "mouse") return;
    e.stopPropagation();
    containerRef.current?.focus({ preventScroll: true });
    const { sec } = seekInfoFromClientX(e.clientX);
    seekTo(sec);
    setDraggingSeek(true);
    setControlsVisible(true);
    e.currentTarget.setPointerCapture(e.pointerId);
  };

  const handleSeekPointerMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    const { pct, sec } = seekInfoFromClientX(e.clientX);
    setHoverSeekPct(pct * 100);
    setHoverSeekSec(duration > 0 ? sec : null);
    if (draggingSeek) {
      seekTo(sec);
    }
  };

  const handleSeekPointerUp = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!draggingSeek) return;
    setDraggingSeek(false);
    try {
      e.currentTarget.releasePointerCapture(e.pointerId);
    } catch {
      // Capture may already be released.
    }
  };

  const handleVideoClick = (e: ReactPointerEvent<HTMLVideoElement>) => {
    containerRef.current?.focus({ preventScroll: true });
    if (e.pointerType === "touch" && playing && !controlsVisible) {
      bumpControls();
      return;
    }
    togglePlay(false);
  };

  const playedPct = duration > 0 ? clamp((currentTime / duration) * 100, 0, 100) : 0;
  const bufferedPct = duration > 0 ? clamp((bufferedEnd / duration) * 100, 0, 100) : 0;
  const showControls = controlsVisible || !playing || draggingSeek || speedMenuOpen;
  const effectiveVolume = muted ? 0 : volume;

  return (
    <div
      ref={containerRef}
      tabIndex={0}
      role="region"
      aria-label={title ? `${title} video player` : "Clip video player"}
      onKeyDown={handleKeyDown}
      onPointerMove={() => {
        if (playing) bumpControls();
      }}
      onPointerLeave={() => {
        if (playing && !draggingSeek && !speedMenuOpen) {
          setControlsVisible(false);
        }
      }}
      className="group relative aspect-video w-full overflow-hidden bg-black select-none focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent"
    >
      <video
        ref={videoRef}
        src={src}
        playsInline
        preload="metadata"
        onClick={(e) => {
          // Pointer events handle play/pause cleanly on click/tap.
          e.preventDefault();
        }}
        onPointerUp={handleVideoClick}
        onDoubleClick={(e) => {
          e.preventDefault();
          toggleFullscreen();
        }}
        onPlay={() => setPlaying(true)}
        onPause={() => setPlaying(false)}
        onEnded={() => {
          setPlaying(false);
          setControlsVisible(true);
        }}
        onTimeUpdate={(e) => {
          if (!draggingSeek) {
            setCurrentTime(e.currentTarget.currentTime);
          }
          updateBuffered();
        }}
        onLoadedMetadata={(e) => {
          if (Number.isFinite(e.currentTarget.duration)) {
            setDuration(e.currentTarget.duration);
          }
          e.currentTarget.playbackRate = playbackRate;
          updateBuffered();
        }}
        onDurationChange={(e) => {
          if (Number.isFinite(e.currentTarget.duration)) {
            setDuration(e.currentTarget.duration);
          }
        }}
        onProgress={updateBuffered}
        onVolumeChange={(e) => {
          setVolume(e.currentTarget.volume);
          setMuted(e.currentTarget.muted);
        }}
        onRateChange={(e) => setPlaybackRate(e.currentTarget.playbackRate)}
        className="h-full w-full cursor-pointer bg-black object-contain"
      />

      {/* Center play button when paused */}
      {!playing ? (
        <button
          type="button"
          aria-label="Play clip"
          onClick={(e) => {
            e.stopPropagation();
            containerRef.current?.focus({ preventScroll: true });
            togglePlay(false);
          }}
          className="absolute top-1/2 left-1/2 flex h-14 w-14 -translate-x-1/2 -translate-y-1/2 items-center justify-center rounded-full border border-white/25 bg-black/65 text-white shadow-lg backdrop-blur-xs transition hover:scale-105 hover:bg-black/80"
        >
          <svg className="ml-0.5 h-7 w-7" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
            <path d="M8 5.14v14l11-7-11-7z" />
          </svg>
        </button>
      ) : null}

      {/* On-screen feedback pill (YouTube-style OSD) */}
      {osdText ? (
        <div
          aria-live="polite"
          className="pointer-events-none absolute top-4 left-1/2 -translate-x-1/2 rounded-full border border-white/15 bg-black/75 px-3.5 py-1 font-mono text-xs font-semibold text-white shadow-md backdrop-blur-xs"
        >
          {osdText}
        </div>
      ) : null}

      {/* Bottom YouTube-style control overlay */}
      <div
        className={`absolute inset-x-0 bottom-0 bg-gradient-to-t from-black/90 via-black/55 to-transparent px-3 pt-8 pb-2.5 transition-opacity duration-200 ${
          showControls ? "opacity-100" : "pointer-events-none opacity-0"
        }`}
        onPointerUp={(e) => e.stopPropagation()}
      >
        {/* Interactive seek bar */}
        <div
          ref={seekBarRef}
          role="slider"
          aria-label="Seek clip"
          aria-valuemin={0}
          aria-valuemax={Math.round(duration)}
          aria-valuenow={Math.round(currentTime)}
          aria-valuetext={formatPlayerTime(currentTime)}
          onPointerDown={handleSeekPointerDown}
          onPointerMove={handleSeekPointerMove}
          onPointerUp={handleSeekPointerUp}
          onPointerCancel={handleSeekPointerUp}
          onPointerLeave={() => {
            if (!draggingSeek) setHoverSeekSec(null);
          }}
          className="group/seek relative mb-2 flex h-4 cursor-pointer touch-none items-center"
        >
          {hoverSeekSec !== null ? (
            <div
              className="pointer-events-none absolute -top-7 -translate-x-1/2 rounded bg-black/85 px-1.5 py-0.5 font-mono text-[11px] font-medium text-white shadow"
              style={{ left: `${hoverSeekPct}%` }}
            >
              {formatPlayerTime(hoverSeekSec)}
            </div>
          ) : null}

          <div className="relative h-1 w-full overflow-hidden rounded-full bg-white/25 transition-all group-hover/seek:h-1.5">
            <div
              className="absolute inset-y-0 left-0 bg-white/35"
              style={{ width: `${bufferedPct}%` }}
            />
            <div
              className="absolute inset-y-0 left-0 bg-indigo-400"
              style={{ width: `${playedPct}%` }}
            />
          </div>
          <span
            className={`pointer-events-none absolute h-3 w-3 -translate-x-1/2 rounded-full bg-indigo-400 shadow transition-opacity ${
              draggingSeek ? "scale-110 opacity-100" : "opacity-0 group-hover/seek:opacity-100"
            }`}
            style={{ left: `${playedPct}%` }}
            aria-hidden="true"
          />
        </div>

        {/* Controls row */}
        <div className="flex items-center justify-between gap-2 text-white">
          <div className="flex min-w-0 items-center gap-1 sm:gap-1.5">
            {/* Play / Pause */}
            <button
              type="button"
              aria-label={playing ? "Pause (k)" : "Play (k)"}
              title={playing ? "Pause (k)" : "Play (k)"}
              onClick={() => togglePlay(false)}
              className="flex h-8 w-8 items-center justify-center rounded-md text-white/95 transition hover:bg-white/15 hover:text-white"
            >
              {playing ? (
                <svg className="h-5 w-5" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
                  <path d="M6 5h4v14H6zM14 5h4v14h-4z" />
                </svg>
              ) : (
                <svg className="h-5 w-5" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
                  <path d="M8 5.14v14l11-7-11-7z" />
                </svg>
              )}
            </button>

            {/* Frame back */}
            <button
              type="button"
              aria-label="Previous frame (,)"
              title="Previous frame (,)"
              onClick={() => stepFrame(-1)}
              className="flex h-8 w-8 items-center justify-center rounded-md text-white/90 transition hover:bg-white/15 hover:text-white"
            >
              <svg className="h-4 w-4" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
                <path d="M6 6h2v12H6zm3.5 6l8.5 6V6z" />
              </svg>
            </button>

            {/* Frame forward */}
            <button
              type="button"
              aria-label="Next frame (.)"
              title="Next frame (.)"
              onClick={() => stepFrame(1)}
              className="flex h-8 w-8 items-center justify-center rounded-md text-white/90 transition hover:bg-white/15 hover:text-white"
            >
              <svg className="h-4 w-4" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
                <path d="M16 6h2v12h-2zM6 6l8.5 6L6 18z" />
              </svg>
            </button>

            {/* Mute + compact volume slider */}
            <div className="flex items-center gap-1">
              <button
                type="button"
                aria-label={effectiveVolume === 0 ? "Unmute (m)" : "Mute (m)"}
                title={effectiveVolume === 0 ? "Unmute (m)" : "Mute (m)"}
                onClick={toggleMute}
                className="flex h-8 w-8 items-center justify-center rounded-md text-white/90 transition hover:bg-white/15 hover:text-white"
              >
                {effectiveVolume === 0 ? (
                  <svg className="h-4.5 w-4.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true">
                    <path d="M11 5L6 9H2v6h4l5 4V5z" strokeLinejoin="round" />
                    <path d="M23 9l-6 6M17 9l6 6" strokeLinecap="round" />
                  </svg>
                ) : effectiveVolume < 0.5 ? (
                  <svg className="h-4.5 w-4.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true">
                    <path d="M11 5L6 9H2v6h4l5 4V5z" strokeLinejoin="round" />
                    <path d="M15.54 8.46a5 5 0 0 1 0 7.07" strokeLinecap="round" />
                  </svg>
                ) : (
                  <svg className="h-4.5 w-4.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true">
                    <path d="M11 5L6 9H2v6h4l5 4V5z" strokeLinejoin="round" />
                    <path d="M15.54 8.46a5 5 0 0 1 0 7.07M19.07 4.93a10 10 0 0 1 0 14.14" strokeLinecap="round" />
                  </svg>
                )}
              </button>
              <input
                type="range"
                aria-label="Volume"
                min={0}
                max={1}
                step={0.05}
                value={effectiveVolume}
                onChange={(e) => setVolumeLevel(Number(e.target.value), false)}
                className="hidden h-1 w-16 cursor-pointer accent-white sm:block"
              />
            </div>

            {/* Timestamp */}
            <div className="ml-1 truncate font-mono text-[11px] text-white/90 sm:text-xs">
              {formatPlayerTime(currentTime)}{" "}
              <span className="text-white/55">/ {formatPlayerTime(duration)}</span>
            </div>
          </div>

          <div className="flex shrink-0 items-center gap-1">
            {/* Playback speed selector */}
            <div className="relative">
              <button
                type="button"
                aria-haspopup="menu"
                aria-expanded={speedMenuOpen}
                aria-label="Playback speed"
                title="Playback speed (Shift + < / >)"
                onClick={() => setSpeedMenuOpen((open) => !open)}
                className="flex h-8 min-w-[2.75rem] items-center justify-center rounded-md px-2 font-mono text-xs font-semibold text-white/95 transition hover:bg-white/15 hover:text-white"
              >
                {formatRateLabel(playbackRate)}
              </button>
              {speedMenuOpen ? (
                <div
                  role="menu"
                  aria-label="Playback speed options"
                  className="absolute right-0 bottom-10 z-30 min-w-[7.5rem] rounded-xl border border-white/15 bg-neutral-900/95 p-1 shadow-xl backdrop-blur-md"
                >
                  {PLAYBACK_RATES.map((rate) => {
                    const active = Math.abs(playbackRate - rate) < 0.01;
                    return (
                      <button
                        key={rate}
                        type="button"
                        role="menuitemradio"
                        aria-checked={active}
                        onClick={() => setRate(rate)}
                        className={`flex w-full items-center justify-between rounded-lg px-2.5 py-1.5 font-mono text-xs transition ${
                          active
                            ? "bg-indigo-500/25 font-semibold text-indigo-200"
                            : "text-white/85 hover:bg-white/10 hover:text-white"
                        }`}
                      >
                        <span>{rate === 1 ? "1× (Normal)" : formatRateLabel(rate)}</span>
                        {active ? <span aria-hidden="true">✓</span> : null}
                      </button>
                    );
                  })}
                  <div className="mt-1 border-t border-white/10 px-2.5 pt-1 pb-0.5 text-[10px] text-white/45">
                    Shift + &lt; / &gt;
                  </div>
                </div>
              ) : null}
            </div>

            {/* Fullscreen */}
            <button
              type="button"
              aria-label={isFullscreen ? "Exit fullscreen (f)" : "Fullscreen (f)"}
              title={isFullscreen ? "Exit fullscreen (f)" : "Fullscreen (f)"}
              onClick={toggleFullscreen}
              className="flex h-8 w-8 items-center justify-center rounded-md text-white/90 transition hover:bg-white/15 hover:text-white"
            >
              {isFullscreen ? (
                <svg className="h-4.5 w-4.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true">
                  <path d="M8 3v3a2 2 0 0 1-2 2H3m18 0h-3a2 2 0 0 1-2-2V3m0 18v-3a2 2 0 0 1 2-2h3M3 16h3a2 2 0 0 1 2 2v3" strokeLinecap="round" strokeLinejoin="round" />
                </svg>
              ) : (
                <svg className="h-4.5 w-4.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true">
                  <path d="M3 8V5a2 2 0 0 1 2-2h3m8 0h3a2 2 0 0 1 2 2v3m0 8v3a2 2 0 0 1-2 2h-3M8 21H5a2 2 0 0 1-2-2v-3" strokeLinecap="round" strokeLinejoin="round" />
                </svg>
              )}
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
