package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// DVRChunk describes a finalized recording chunk in the local OBS DVR folder.
type DVRChunk struct {
	ID          string    `json:"id"`
	Path        string    `json:"-"`
	Filename    string    `json:"filename"`
	SizeBytes   int64     `json:"size_bytes"`
	DurationSec float64   `json:"duration_sec"`
	StartTime   time.Time `json:"start_time"`
	EndTime     time.Time `json:"end_time"`
}

// DVRStats summarizes the finalized chunks currently available on local SSD.
type DVRStats struct {
	ChunkCount   int     `json:"chunk_count"`
	TotalSpanSec float64 `json:"total_span_sec"`
	TotalBytes   int64   `json:"total_bytes"`
}

// DVRExtractResult describes an extracted MP4 clip written to ClipsDir.
type DVRExtractResult struct {
	Path        string  `json:"path"`
	Filename    string  `json:"filename"`
	ChunkCount  int     `json:"chunk_count"`
	DurationSec float64 `json:"duration_sec"`
	SizeBytes   int64   `json:"size_bytes"`
}

// DVRManager discovers continuous OBS recording chunks, extracts lossless multi-chunk MP4 clips,
// generates timeline sprite sheets, and safely prunes expired chunks and caches.
type DVRManager struct {
	configuredDir string
	dedicatedDir  bool
	retention     time.Duration
	clipsDir      string
	spritesDir    string
	tempDir       string
	trackFile     string
	ffmpegPath    string
	ffprobePath   string
	logger        *slog.Logger

	mu          sync.RWMutex
	detectedDir string
	durCache    map[string]float64
	tracked     map[string]bool

	workMu    sync.Mutex
	workLocks map[string]*sync.Mutex
}

// NewDVRManager constructs a DVRManager. If configuredDir is non-empty, it is treated as a
// dedicated DVR directory and takes precedence over OBS auto-detection.
func NewDVRManager(configuredDir string, retention time.Duration, clipsDir, spritesDir, tempDir, trackFile, ffmpegPath, ffprobePath string, logger *slog.Logger) *DVRManager {
	configuredDir = strings.TrimSpace(configuredDir)
	if retention <= 0 {
		retention = 6 * time.Hour
	}
	if logger == nil {
		logger = slog.Default()
	}
	m := &DVRManager{
		configuredDir: configuredDir,
		dedicatedDir:  configuredDir != "",
		retention:     retention,
		clipsDir:      clipsDir,
		spritesDir:    spritesDir,
		tempDir:       tempDir,
		trackFile:     trackFile,
		ffmpegPath:    ffmpegPath,
		ffprobePath:   ffprobePath,
		logger:        logger,
		durCache:      make(map[string]float64),
		tracked:       make(map[string]bool),
		workLocks:     make(map[string]*sync.Mutex),
	}
	m.loadTracked()
	return m
}

// SetDetectedDir updates the OBS-reported recording directory (used when no explicit directory is configured).
func (m *DVRManager) SetDetectedDir(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	m.mu.Lock()
	m.detectedDir = dir
	m.mu.Unlock()
}

// Dir returns the active DVR directory (configuredDir if set, else detectedDir).
func (m *DVRManager) Dir() string {
	if m.configuredDir != "" {
		return m.configuredDir
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.detectedDir
}

// Retention returns the configured local SSD retention duration for DVR chunks.
func (m *DVRManager) Retention() time.Duration {
	return m.retention
}

// ClipsDir returns the local directory where extracted MP4 clips are stored.
func (m *DVRManager) ClipsDir() string {
	return m.clipsDir
}

// SpritesDir returns the local directory where cached JPEG storyboard sprite sheets are stored.
func (m *DVRManager) SpritesDir() string {
	return m.spritesDir
}

// TrackChunk records path as a daemon-observed recording chunk eligible for retention pruning
// when operating in an auto-detected (non-dedicated) OBS recording directory.
func (m *DVRManager) TrackChunk(path string) {
	key := normalizeTrackKey(path)
	if key == "" {
		return
	}
	m.mu.Lock()
	already := m.tracked[key]
	m.tracked[key] = true
	if !already {
		m.saveTrackedLocked()
	}
	m.mu.Unlock()
}

// ListChunks returns finalized video chunks in Dir() sorted oldest to newest by EndTime,
// excluding activePath, directories, dotfiles, empty files, and non-video extensions.
func (m *DVRManager) ListChunks(ctx context.Context, activePath string) ([]DVRChunk, error) {
	dir := m.Dir()
	if dir == "" {
		return []DVRChunk{}, nil
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []DVRChunk{}, nil
		}
		return nil, fmt.Errorf("read DVR dir %q: %w", dir, err)
	}

	activeKey := normalizeTrackKey(activePath)
	var cutoff time.Time
	if m.retention > 0 {
		cutoff = time.Now().Add(-m.retention)
	}
	chunks := make([]DVRChunk, 0, len(entries))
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
		if !cutoff.IsZero() && info.ModTime().Before(cutoff) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if activeKey != "" && normalizeTrackKey(fullPath) == activeKey {
			continue
		}
		endTime := info.ModTime().UTC()
		chunks = append(chunks, DVRChunk{
			ID:        chunkID(name, info.Size(), endTime),
			Path:      fullPath,
			Filename:  name,
			SizeBytes: info.Size(),
			EndTime:   endTime,
		})
	}

	sort.Slice(chunks, func(i, j int) bool {
		if !chunks[i].EndTime.Equal(chunks[j].EndTime) {
			return chunks[i].EndTime.Before(chunks[j].EndTime)
		}
		return chunks[i].Filename < chunks[j].Filename
	})

	var ffprobeBin string
	if m.ffprobePath != "" {
		ffprobeBin, _ = exec.LookPath(m.ffprobePath)
	}
	for i := range chunks {
		if ffprobeBin != "" {
			chunks[i].DurationSec = m.cachedDuration(ctx, ffprobeBin, chunks[i])
		}
		if chunks[i].DurationSec > 0 {
			chunks[i].StartTime = chunks[i].EndTime.Add(-time.Duration(chunks[i].DurationSec * float64(time.Second)))
		} else {
			chunks[i].StartTime = chunks[i].EndTime
		}
	}
	return chunks, nil
}

// Stats returns aggregate statistics over finalized chunks currently in Dir().
func (m *DVRManager) Stats(ctx context.Context, activePath string) DVRStats {
	chunks, err := m.ListChunks(ctx, activePath)
	if err != nil || len(chunks) == 0 {
		return DVRStats{}
	}
	var stats DVRStats
	stats.ChunkCount = len(chunks)
	var earliest time.Time
	var latest time.Time
	for i, c := range chunks {
		stats.TotalBytes += c.SizeBytes
		start := c.StartTime
		if start.IsZero() {
			start = c.EndTime
		}
		if i == 0 || start.Before(earliest) {
			earliest = start
		}
		if i == 0 || c.EndTime.After(latest) {
			latest = c.EndTime
		}
	}
	if span := latest.Sub(earliest).Seconds(); span > 0 {
		stats.TotalSpanSec = span
	}
	return stats
}

// SelectChunksForRange finds all chunks overlapping [startTime, endTime], clamps the requested
// window to the covered span, and returns the trim offset from the start of selected[0] and
// the target output duration.
func (m *DVRManager) SelectChunksForRange(chunks []DVRChunk, startTime, endTime time.Time) (selected []DVRChunk, trimStartSec float64, durationSec float64, err error) {
	if !endTime.After(startTime) {
		return nil, 0, 0, errors.New("end time must be after start time")
	}
	if len(chunks) == 0 {
		return nil, 0, 0, errors.New("no DVR chunks available")
	}

	sorted := make([]DVRChunk, len(chunks))
	copy(sorted, chunks)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].EndTime.Equal(sorted[j].EndTime) {
			return sorted[i].EndTime.Before(sorted[j].EndTime)
		}
		return sorted[i].Filename < sorted[j].Filename
	})

	var (
		coveredStart time.Time
		coveredEnd   time.Time
	)
	for i, c := range sorted {
		cs := effectiveChunkStart(sorted, i)
		ce := c.EndTime
		if !ce.After(startTime) || !cs.Before(endTime) {
			continue
		}
		if len(selected) == 0 {
			coveredStart = cs
			coveredEnd = ce
		} else {
			if cs.Before(coveredStart) {
				coveredStart = cs
			}
			if ce.After(coveredEnd) {
				coveredEnd = ce
			}
		}
		selected = append(selected, c)
	}
	if len(selected) == 0 {
		return nil, 0, 0, errors.New("no DVR chunks overlap requested time range")
	}

	clampedStart := startTime
	if clampedStart.Before(coveredStart) {
		clampedStart = coveredStart
	}
	clampedEnd := endTime
	if clampedEnd.After(coveredEnd) {
		clampedEnd = coveredEnd
	}
	if !clampedEnd.After(clampedStart) {
		return nil, 0, 0, errors.New("no overlapping DVR footage in requested range")
	}

	trimStartSec = clampedStart.Sub(coveredStart).Seconds()
	if trimStartSec < 0 {
		trimStartSec = 0
	}
	durationSec = clampedEnd.Sub(clampedStart).Seconds()
	if durationSec <= 0 {
		return nil, 0, 0, errors.New("requested clip duration must be positive")
	}
	return selected, trimStartSec, durationSec, nil
}

// ExtractRange losslessly extracts [startTime, endTime] across one or more DVR chunks into
// <clipsDir>/<clipID>.mp4 using stream copy (falling back once to AAC audio if needed).
func (m *DVRManager) ExtractRange(ctx context.Context, activePath string, startTime, endTime time.Time, clipID string) (DVRExtractResult, error) {
	safeID := safeClipID(clipID)
	if safeID == "" {
		return DVRExtractResult{}, errors.New("invalid clip ID")
	}

	ffmpegBin, err := exec.LookPath(m.ffmpegPath)
	if err != nil {
		return DVRExtractResult{}, fmt.Errorf("ffmpeg not available for clip extraction: %w", err)
	}

	chunks, err := m.ListChunks(ctx, activePath)
	if err != nil {
		return DVRExtractResult{}, err
	}
	selected, trimStartSec, durationSec, err := m.SelectChunksForRange(chunks, startTime, endTime)
	if err != nil {
		return DVRExtractResult{}, err
	}

	if err := os.MkdirAll(m.clipsDir, 0o755); err != nil {
		return DVRExtractResult{}, fmt.Errorf("create clips dir: %w", err)
	}
	if err := os.MkdirAll(m.tempDir, 0o755); err != nil {
		return DVRExtractResult{}, fmt.Errorf("create temp dir: %w", err)
	}

	outPath := filepath.Join(m.clipsDir, safeID+".mp4")
	tmpPath := outPath + ".tmp.mp4"
	_ = os.Remove(tmpPath)

	var baseArgs []string
	if len(selected) == 1 {
		baseArgs = []string{"-y", "-hide_banner", "-loglevel", "error"}
		if trimStartSec > 0.001 {
			baseArgs = append(baseArgs, "-ss", fmt.Sprintf("%.3f", trimStartSec))
		}
		baseArgs = append(baseArgs, "-i", selected[0].Path)
		if durationSec > 0 {
			baseArgs = append(baseArgs, "-t", fmt.Sprintf("%.3f", durationSec))
		}
		baseArgs = append(baseArgs, "-map", "0:v:0", "-map", "0:a:0?")
	} else {
		listPath := filepath.Join(m.tempDir, "concat-"+safeID+".txt")
		if err := writeConcatList(listPath, selected); err != nil {
			return DVRExtractResult{}, fmt.Errorf("write concat list: %w", err)
		}
		defer os.Remove(listPath)

		baseArgs = []string{"-y", "-hide_banner", "-loglevel", "error", "-f", "concat", "-safe", "0", "-i", listPath}
		if trimStartSec > 0.001 {
			baseArgs = append(baseArgs, "-ss", fmt.Sprintf("%.3f", trimStartSec))
		}
		if durationSec > 0 {
			baseArgs = append(baseArgs, "-t", fmt.Sprintf("%.3f", durationSec))
		}
		baseArgs = append(baseArgs, "-map", "0:v:0", "-map", "0:a:0?")
	}

	codecAttempts := [][]string{
		{"-c", "copy", "-avoid_negative_ts", "make_zero", "-movflags", "+faststart", tmpPath},
		{"-c:v", "copy", "-c:a", "aac", "-b:a", "192k", "-avoid_negative_ts", "make_zero", "-movflags", "+faststart", tmpPath},
	}

	var lastErr error
	var outSize int64
	for _, codecArgs := range codecAttempts {
		_ = os.Remove(tmpPath)
		args := append(append([]string(nil), baseArgs...), codecArgs...)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("ffmpeg extract: %w (%s)", err, strings.TrimSpace(stderr.String()))
			_ = os.Remove(tmpPath)
			continue
		}
		if info, statErr := os.Stat(tmpPath); statErr == nil && info.Size() > 0 {
			outSize = info.Size()
			lastErr = nil
			break
		}
		lastErr = errors.New("ffmpeg produced an empty clip")
	}
	if lastErr != nil {
		_ = os.Remove(tmpPath)
		return DVRExtractResult{}, lastErr
	}

	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return DVRExtractResult{}, fmt.Errorf("finalize clip file: %w", err)
	}

	outDur := durationSec
	if m.ffprobePath != "" {
		if ffprobeBin, err := exec.LookPath(m.ffprobePath); err == nil {
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if probed, probeErr := probeDuration(probeCtx, ffprobeBin, outPath); probeErr == nil {
				outDur = probed
			}
			cancel()
		}
	}

	return DVRExtractResult{
		Path:        outPath,
		Filename:    filepath.Base(outPath),
		ChunkCount:  len(selected),
		DurationSec: outDur,
		SizeBytes:   outSize,
	}, nil
}

// ClipPath returns the expected local path for clipID inside ClipsDir, or "" if clipID is invalid.
func (m *DVRManager) ClipPath(clipID string) string {
	safeID := safeClipID(clipID)
	if safeID == "" {
		return ""
	}
	return filepath.Join(m.clipsDir, safeID+".mp4")
}

// PruneOldChunks removes finalized video chunks older than Retention().
// It never removes activePath or any file modified within the last 2 minutes.
// When operating in an auto-detected (non-dedicated) directory, only files registered via
// TrackChunk are eligible for deletion.
func (m *DVRManager) PruneOldChunks(activePath string) int {
	dir := m.Dir()
	if dir == "" {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}

	now := time.Now()
	cutoff := now.Add(-m.retention)
	minSafeMod := now.Add(-2 * time.Minute)
	activeKey := normalizeTrackKey(activePath)

	var trackedSnapshot map[string]bool
	if !m.dedicatedDir {
		m.mu.RLock()
		trackedSnapshot = make(map[string]bool, len(m.tracked))
		for k, v := range m.tracked {
			trackedSnapshot[k] = v
		}
		m.mu.RUnlock()
	}

	deleted := 0
	var removedKeys []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !isVideoExt(filepath.Ext(name)) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		fullPath := filepath.Join(dir, name)
		key := normalizeTrackKey(fullPath)
		if activeKey != "" && key == activeKey {
			continue
		}
		if !m.dedicatedDir && !trackedSnapshot[key] && !isOBSRecordingChunkName(name) {
			continue
		}
		modTime := info.ModTime()
		if modTime.After(minSafeMod) || !modTime.Before(cutoff) {
			continue
		}
		if err := os.Remove(fullPath); err == nil {
			deleted++
			removedKeys = append(removedKeys, key)
		}
	}

	if len(removedKeys) > 0 {
		m.mu.Lock()
		changed := false
		for _, k := range removedKeys {
			if m.tracked[k] {
				delete(m.tracked, k)
				changed = true
			}
		}
		if changed {
			m.saveTrackedLocked()
		}
		m.mu.Unlock()
	}
	return deleted
}

// PruneCaches removes expired extracted clips, cached storyboard sprite sheets, and stale concat lists.
func (m *DVRManager) PruneCaches(maxClipAge time.Duration) {
	if maxClipAge <= 0 {
		maxClipAge = 26 * time.Hour
	}
	now := time.Now()
	pruneMatchingFiles(m.clipsDir, now.Add(-maxClipAge), func(name string) bool {
		return strings.HasSuffix(strings.ToLower(name), ".mp4")
	})
	pruneMatchingFiles(m.spritesDir, now.Add(-(m.retention + 2*time.Hour)), func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasSuffix(lower, ".jpg") ||
			strings.HasSuffix(lower, ".wave") ||
			strings.HasSuffix(lower, ".pack") ||
			strings.HasSuffix(lower, ".pack.json")
	})
	pruneMatchingFiles(m.tempDir, now.Add(-1*time.Hour), func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasPrefix(lower, "concat-") && strings.HasSuffix(lower, ".txt")
	})
}

func pruneMatchingFiles(dir string, cutoff time.Time, match func(name string) bool) {
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !match(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func (m *DVRManager) cachedDuration(ctx context.Context, ffprobeBin string, c DVRChunk) float64 {
	m.mu.RLock()
	dur, ok := m.durCache[c.ID]
	m.mu.RUnlock()
	if ok {
		return dur
	}

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probed, err := probeDuration(probeCtx, ffprobeBin, c.Path)
	if err != nil {
		return 0
	}

	m.mu.Lock()
	if len(m.durCache) > 512 {
		m.durCache = make(map[string]float64)
	}
	m.durCache[c.ID] = probed
	m.mu.Unlock()
	return probed
}

func (m *DVRManager) lockKey(key string) func() {
	m.workMu.Lock()
	mu, ok := m.workLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		m.workLocks[key] = mu
	}
	m.workMu.Unlock()

	mu.Lock()
	return mu.Unlock
}

func (m *DVRManager) loadTracked() {
	if m.trackFile == "" {
		return
	}
	data, err := os.ReadFile(m.trackFile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.logger.Warn("Failed to read DVR track file", "path", m.trackFile, "err", err)
		}
		return
	}
	var keys []string
	if err := json.Unmarshal(data, &keys); err != nil {
		m.logger.Warn("Failed to parse DVR track file", "path", m.trackFile, "err", err)
		return
	}
	for _, k := range keys {
		if norm := strings.ToLower(strings.TrimSpace(k)); norm != "" {
			m.tracked[norm] = true
		}
	}
}

func (m *DVRManager) saveTrackedLocked() {
	if m.trackFile == "" {
		return
	}
	keys := make([]string, 0, len(m.tracked))
	for k := range m.tracked {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	data, err := json.Marshal(keys)
	if err != nil {
		m.logger.Warn("Failed to encode DVR track file", "path", m.trackFile, "err", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(m.trackFile), 0o755); err != nil {
		m.logger.Warn("Failed to create DVR track file directory", "path", m.trackFile, "err", err)
		return
	}
	tmpPath := m.trackFile + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		m.logger.Warn("Failed to write DVR track file", "path", m.trackFile, "err", err)
		return
	}
	if err := os.Rename(tmpPath, m.trackFile); err != nil {
		_ = os.Remove(tmpPath)
		m.logger.Warn("Failed to replace DVR track file", "path", m.trackFile, "err", err)
	}
}

func effectiveChunkStart(chunks []DVRChunk, idx int) time.Time {
	c := chunks[idx]
	if c.DurationSec > 0 {
		if !c.StartTime.IsZero() && c.StartTime.Before(c.EndTime) {
			return c.StartTime
		}
		return c.EndTime.Add(-time.Duration(c.DurationSec * float64(time.Second)))
	}
	if idx > 0 && chunks[idx-1].EndTime.Before(c.EndTime) {
		return chunks[idx-1].EndTime
	}
	return c.EndTime.Add(-5 * time.Minute)
}

func writeConcatList(listPath string, chunks []DVRChunk) error {
	var b strings.Builder
	for _, c := range chunks {
		abs, err := filepath.Abs(c.Path)
		if err != nil {
			abs = c.Path
		}
		slashed := filepath.ToSlash(abs)
		escaped := strings.ReplaceAll(slashed, "'", `'\''`)
		fmt.Fprintf(&b, "file '%s'\n", escaped)
	}
	return os.WriteFile(listPath, []byte(b.String()), 0o644)
}

func chunkID(name string, size int64, modTime time.Time) string {
	raw := fmt.Sprintf("%s|%d|%d", name, size, modTime.UnixNano())
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

var obsTimestampChunkRe = regexp.MustCompile(`(?i)^\d{4}-\d{2}-\d{2}[ _]\d{2}-\d{2}-\d{2}\.(mkv|mp4|flv|mov|ts)$`)

func isOBSRecordingChunkName(name string) bool {
	return obsTimestampChunkRe.MatchString(strings.TrimSpace(name))
}

func normalizeTrackKey(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	return strings.ToLower(p)
}

func safeClipID(clipID string) string {
	trimmed := strings.TrimSpace(clipID)
	if trimmed == "" || strings.ContainsAny(trimmed, `/\`) || strings.Contains(trimmed, "..") {
		return ""
	}
	return sanitizeFileStem(trimmed)
}

func sanitizeFileStem(stem string) string {
	var b strings.Builder
	b.Grow(len(stem))
	for _, r := range stem {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '_':
			b.WriteRune(r)
		case r == '.', r == ' ':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-_")
}
