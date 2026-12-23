package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// SpriteTileWidth is the pixel width of each storyboard thumbnail tile.
	SpriteTileWidth = 240
	// SpriteTileHeight is the pixel height of each storyboard thumbnail tile (even for yuv420p).
	SpriteTileHeight = 136
	// SpriteCols is the fixed number of thumbnail columns per sprite sheet.
	SpriteCols = 10
	// SpriteIntervalSec is the sampling interval in seconds between consecutive tiles.
	SpriteIntervalSec = 5
	// SpriteMaxFrames caps the number of tiles generated for a single chunk sprite sheet.
	SpriteMaxFrames = 180
)

// StoryboardResult describes a cached JPEG sprite sheet generated for a DVR chunk.
type StoryboardResult struct {
	Path        string `json:"path"`
	Cols        int    `json:"cols"`
	Rows        int    `json:"rows"`
	TileW       int    `json:"tile_w"`
	TileH       int    `json:"tile_h"`
	IntervalSec int    `json:"interval_sec"`
	Frames      int    `json:"frames"`
}

// ComputeStoryboardGrid returns the frame count, column count (always SpriteCols), and row count
// for a chunk of durationSec seconds sampled every SpriteIntervalSec seconds.
func ComputeStoryboardGrid(durationSec float64) (frames, cols, rows int) {
	frames = int(math.Ceil(durationSec / float64(SpriteIntervalSec)))
	if frames < 1 {
		frames = 1
	}
	if frames > SpriteMaxFrames {
		frames = SpriteMaxFrames
	}
	cols = SpriteCols
	rows = int(math.Ceil(float64(frames) / float64(cols)))
	if rows < 1 {
		rows = 1
	}
	return frames, cols, rows
}

// EnsureStoryboard generates and caches a JPEG sprite sheet for chunk under SpritesDir.
// It tries fast keyframe-only decoding (-skip_frame nokey) first and falls back once to full
// decoding if the first attempt fails or produces an empty file.
func (m *DVRManager) EnsureStoryboard(ctx context.Context, chunk DVRChunk) (StoryboardResult, error) {
	safeID := safeClipID(chunk.ID)
	if safeID == "" {
		return StoryboardResult{}, errors.New("invalid chunk ID")
	}

	dur := chunk.DurationSec
	if dur <= 0 {
		dur = 300
	}
	frames, cols, rows := ComputeStoryboardGrid(dur)
	cachePath := filepath.Join(m.spritesDir, safeID+".jpg")
	res := StoryboardResult{
		Path:        cachePath,
		Cols:        cols,
		Rows:        rows,
		TileW:       SpriteTileWidth,
		TileH:       SpriteTileHeight,
		IntervalSec: SpriteIntervalSec,
		Frames:      frames,
	}

	if info, err := os.Stat(cachePath); err == nil && info.Size() > 0 {
		return res, nil
	}

	unlock := m.lockKey("sprite:" + safeID)
	defer unlock()

	if info, err := os.Stat(cachePath); err == nil && info.Size() > 0 {
		return res, nil
	}

	ffmpegBin, err := exec.LookPath(m.ffmpegPath)
	if err != nil {
		return StoryboardResult{}, fmt.Errorf("ffmpeg not available for storyboards: %w", err)
	}
	if err := os.MkdirAll(m.spritesDir, 0o755); err != nil {
		return StoryboardResult{}, fmt.Errorf("create sprites dir: %w", err)
	}

	tmpPath := cachePath + ".tmp.jpg"
	_ = os.Remove(tmpPath)

	vf := buildStoryboardFilter(cols, rows)

	attempts := [][]string{
		{"-y", "-hide_banner", "-loglevel", "error", "-skip_frame", "nokey", "-i", chunk.Path, "-vf", vf, "-frames:v", "1", "-q:v", "7", tmpPath},
		{"-y", "-hide_banner", "-loglevel", "error", "-i", chunk.Path, "-vf", vf, "-frames:v", "1", "-q:v", "7", tmpPath},
	}

	var lastErr error
	for _, args := range attempts {
		_ = os.Remove(tmpPath)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("ffmpeg storyboard: %w (%s)", err, strings.TrimSpace(stderr.String()))
			_ = os.Remove(tmpPath)
			continue
		}
		if info, statErr := os.Stat(tmpPath); statErr == nil && info.Size() > 0 {
			if err := os.Rename(tmpPath, cachePath); err != nil {
				_ = os.Remove(tmpPath)
				return StoryboardResult{}, fmt.Errorf("finalize storyboard file: %w", err)
			}
			return res, nil
		}
		lastErr = errors.New("ffmpeg produced an empty storyboard")
	}

	_ = os.Remove(tmpPath)
	return StoryboardResult{}, lastErr
}

func buildStoryboardFilter(cols, rows int) string {
	return fmt.Sprintf(
		"fps=1/%d,scale=w=%d:h=%d:force_original_aspect_ratio=decrease:force_divisible_by=2,setsar=1,pad=w=%d:h=%d:x=(ow-iw)/2:y=(oh-ih)/2:color=black,tile=%dx%d",
		SpriteIntervalSec,
		SpriteTileWidth, SpriteTileHeight,
		SpriteTileWidth, SpriteTileHeight,
		cols, rows,
	)
}
