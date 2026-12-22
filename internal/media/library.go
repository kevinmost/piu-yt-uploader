package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrReplayNotFound is returned when a requested replay ID is not in the active replay window.
var ErrReplayNotFound = errors.New("replay not found")

// Replay represents a single saved OBS replay file available for preview & upload.
type Replay struct {
	ID          string    `json:"id"`
	Filename    string    `json:"filename"`
	Path        string    `json:"-"`
	SizeBytes   int64     `json:"size_bytes"`
	DurationSec float64   `json:"duration_sec"`
	RecordedAt  time.Time `json:"recorded_at"`
	HasThumb    bool      `json:"has_thumb"`
}

// Library discovers recent OBS replay files and lazily generates cached thumbnails & mobile-playable previews.
type Library struct {
	configuredDir string
	maxAge        time.Duration
	maxFiles      int
	thumbsDir     string
	previewDir    string
	ffmpegPath    string
	ffprobePath   string
	logger        *slog.Logger

	mu          sync.RWMutex
	detectedDir string
	durCache    map[string]float64

	workMu    sync.Mutex
	workLocks map[string]*sync.Mutex
}

// NewLibrary creates a Replay Library. If configuredDir is non-empty, it takes precedence over OBS auto-detection.
func NewLibrary(configuredDir string, maxAge time.Duration, maxFiles int, thumbsDir, previewDir, ffmpegPath, ffprobePath string, logger *slog.Logger) *Library {
	if maxAge <= 0 {
		maxAge = 48 * time.Hour
	}
	if maxFiles <= 0 {
		maxFiles = 20
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Library{
		configuredDir: strings.TrimSpace(configuredDir),
		maxAge:        maxAge,
		maxFiles:      maxFiles,
		thumbsDir:     thumbsDir,
		previewDir:    previewDir,
		ffmpegPath:    ffmpegPath,
		ffprobePath:   ffprobePath,
		logger:        logger,
		durCache:      make(map[string]float64),
		workLocks:     make(map[string]*sync.Mutex),
	}
}

// SetDetectedDir updates the OBS-reported recording directory (used when no explicit replay_dir is configured).
func (l *Library) SetDetectedDir(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	l.mu.Lock()
	l.detectedDir = dir
	l.mu.Unlock()
}

// Dir returns the currently active replay directory (configuredDir if set, else detectedDir).
func (l *Library) Dir() string {
	if l.configuredDir != "" {
		return l.configuredDir
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.detectedDir
}

// List scans the active replay directory for recent video files (newest first).
func (l *Library) List(ctx context.Context) ([]Replay, error) {
	dir := l.Dir()
	if dir == "" {
		return []Replay{}, nil
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Replay{}, nil
		}
		return nil, fmt.Errorf("read replay dir %q: %w", dir, err)
	}

	cutoff := time.Now().Add(-l.maxAge)
	var items []Replay
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !isVideoExt(filepath.Ext(name)) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		modTime := info.ModTime().UTC()
		if modTime.Before(cutoff) {
			continue
		}
		id := replayID(name, info.Size(), modTime)
		items = append(items, Replay{
			ID:         id,
			Filename:   name,
			Path:       filepath.Join(dir, name),
			SizeBytes:  info.Size(),
			RecordedAt: modTime,
		})
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].RecordedAt.After(items[j].RecordedAt)
	})
	if len(items) > l.maxFiles {
		items = items[:l.maxFiles]
	}

	ffprobeBin, _ := exec.LookPath(l.ffprobePath)
	ffmpegAvailable := false
	if _, err := exec.LookPath(l.ffmpegPath); err == nil {
		ffmpegAvailable = true
	}

	for i := range items {
		items[i].HasThumb = ffmpegAvailable
		if ffprobeBin != "" {
			items[i].DurationSec = l.cachedDuration(ctx, ffprobeBin, items[i])
		}
	}

	return items, nil
}

// Resolve looks up a single Replay by opaque ID strictly within the active replay window.
func (l *Library) Resolve(ctx context.Context, id string) (Replay, error) {
	if id == "" {
		return Replay{}, ErrReplayNotFound
	}
	items, err := l.List(ctx)
	if err != nil {
		return Replay{}, err
	}
	for _, r := range items {
		if r.ID == id {
			return r, nil
		}
	}
	return Replay{}, ErrReplayNotFound
}

// EnsureThumbnail extracts and caches a JPEG frame from ~15 seconds before the end of r
// (where the PIU results screen and player are typically visible).
func (l *Library) EnsureThumbnail(ctx context.Context, r Replay) (string, error) {
	thumbPath := filepath.Join(l.thumbsDir, r.ID+".jpg")
	if info, err := os.Stat(thumbPath); err == nil && info.Size() > 0 {
		return thumbPath, nil
	}

	unlock := l.lockKey("thumb:" + r.ID)
	defer unlock()

	if info, err := os.Stat(thumbPath); err == nil && info.Size() > 0 {
		return thumbPath, nil
	}

	ffmpegBin, err := exec.LookPath(l.ffmpegPath)
	if err != nil {
		return "", fmt.Errorf("ffmpeg not available for thumbnails: %w", err)
	}
	if err := os.MkdirAll(l.thumbsDir, 0o755); err != nil {
		return "", err
	}

	tmpPath := thumbPath + ".tmp.jpg"
	_ = os.Remove(tmpPath)

	// Prefer 15 seconds before the end (shows player + PIU grade/results screen);
	// fall back to near the start for very short clips.
	attempts := [][]string{
		{"-y", "-hide_banner", "-loglevel", "error", "-sseof", "-15", "-i", r.Path, "-frames:v", "1", "-vf", "scale=640:-2", "-q:v", "4", tmpPath},
		{"-y", "-hide_banner", "-loglevel", "error", "-ss", "0.5", "-i", r.Path, "-frames:v", "1", "-vf", "scale=640:-2", "-q:v", "4", tmpPath},
		{"-y", "-hide_banner", "-loglevel", "error", "-i", r.Path, "-frames:v", "1", "-vf", "scale=640:-2", "-q:v", "4", tmpPath},
	}

	var lastErr error
	for _, args := range attempts {
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("ffmpeg thumb: %w (%s)", err, strings.TrimSpace(stderr.String()))
			continue
		}
		if info, statErr := os.Stat(tmpPath); statErr == nil && info.Size() > 0 {
			if err := os.Rename(tmpPath, thumbPath); err != nil {
				_ = os.Remove(tmpPath)
				return "", err
			}
			return thumbPath, nil
		}
	}
	_ = os.Remove(tmpPath)
	if lastErr != nil {
		return "", lastErr
	}
	return "", errors.New("ffmpeg produced an empty thumbnail")
}

// EnsurePreviewVideo returns a browser-playable video file path and MIME type for r.
// Native .mp4/.m4v/.webm files are served straight from OBS's folder (zero copy).
// Container formats like .mkv are losslessly remuxed into a cached faststart .mp4 for Safari/Chrome compatibility.
func (l *Library) EnsurePreviewVideo(ctx context.Context, r Replay) (string, string, error) {
	ext := strings.ToLower(filepath.Ext(r.Path))
	switch ext {
	case ".mp4", ".m4v":
		return r.Path, "video/mp4", nil
	case ".webm":
		return r.Path, "video/webm", nil
	}

	// Non-native container (most commonly OBS .mkv): remux losslessly to faststart MP4 once and cache.
	previewPath := filepath.Join(l.previewDir, r.ID+".mp4")
	if info, err := os.Stat(previewPath); err == nil && info.Size() > 0 {
		return previewPath, "video/mp4", nil
	}

	ffmpegBin, err := exec.LookPath(l.ffmpegPath)
	if err != nil {
		// Fallback to raw file if ffmpeg isn't installed.
		return r.Path, "video/x-matroska", nil
	}

	unlock := l.lockKey("preview:" + r.ID)
	defer unlock()

	if info, err := os.Stat(previewPath); err == nil && info.Size() > 0 {
		return previewPath, "video/mp4", nil
	}

	if err := os.MkdirAll(l.previewDir, 0o755); err != nil {
		return "", "", err
	}
	tmpPath := previewPath + ".tmp.mp4"
	_ = os.Remove(tmpPath)

	// Try pure stream copy first (takes ~1-2s on SSD); if audio codec isn't MP4-compatible, copy video + AAC audio.
	attempts := [][]string{
		{"-y", "-hide_banner", "-loglevel", "error", "-i", r.Path, "-map", "0:v:0", "-map", "0:a:0?", "-c", "copy", "-movflags", "+faststart", tmpPath},
		{"-y", "-hide_banner", "-loglevel", "error", "-i", r.Path, "-map", "0:v:0", "-map", "0:a:0?", "-c:v", "copy", "-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", tmpPath},
	}

	var lastErr error
	for _, args := range attempts {
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("ffmpeg preview remux: %w (%s)", err, strings.TrimSpace(stderr.String()))
			_ = os.Remove(tmpPath)
			continue
		}
		if info, statErr := os.Stat(tmpPath); statErr == nil && info.Size() > 0 {
			if err := os.Rename(tmpPath, previewPath); err != nil {
				_ = os.Remove(tmpPath)
				return "", "", err
			}
			return previewPath, "video/mp4", nil
		}
	}
	_ = os.Remove(tmpPath)
	l.logger.Warn("Preview remux failed; falling back to original file", "path", r.Path, "err", lastErr)
	return r.Path, "application/octet-stream", nil
}

// PruneCaches removes cached thumbnails and remuxed previews older than maxAge + 2h.
func (l *Library) PruneCaches() {
	cutoff := time.Now().Add(-(l.maxAge + 2*time.Hour))
	for _, dir := range []string{l.thumbsDir, l.previewDir} {
		if dir == "" {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
}

func (l *Library) cachedDuration(ctx context.Context, ffprobeBin string, r Replay) float64 {
	l.mu.RLock()
	dur, ok := l.durCache[r.ID]
	l.mu.RUnlock()
	if ok {
		return dur
	}

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probed, err := probeDuration(probeCtx, ffprobeBin, r.Path)
	if err != nil {
		return 0
	}

	l.mu.Lock()
	// Prevent unbounded cache growth.
	if len(l.durCache) > 256 {
		l.durCache = make(map[string]float64)
	}
	l.durCache[r.ID] = probed
	l.mu.Unlock()
	return probed
}

func (l *Library) lockKey(key string) func() {
	l.workMu.Lock()
	m, ok := l.workLocks[key]
	if !ok {
		m = &sync.Mutex{}
		l.workLocks[key] = m
	}
	l.workMu.Unlock()

	m.Lock()
	return m.Unlock
}

func replayID(name string, size int64, modTime time.Time) string {
	raw := fmt.Sprintf("%s|%d|%d", name, size, modTime.UnixNano())
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

func isVideoExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".mp4", ".mkv", ".mov", ".webm", ".flv", ".ts", ".m4v":
		return true
	default:
		return false
	}
}
